package tenancy

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The package's Pool interface is satisfied by the real things.
var (
	_ Pool = (*pgxpool.Pool)(nil)
	_ Pool = (*pgx.Conn)(nil)
)

// batchResult is one scripted answer to a queued query: the command tag
// Exec returns, or the error.
type batchResult struct {
	tag pgconn.CommandTag
	err error
}

// healthyBegin is what PostgreSQL answers the batch the package sends:
// BEGIN, then the scope statement's SELECT.
func healthyBegin() []batchResult {
	return []batchResult{{tag: pgconn.NewCommandTag(beginTag)}, {tag: pgconn.NewCommandTag("SELECT 1")}}
}

// errScriptExhausted answers a read the test did not script.
var errScriptExhausted = errors.New("fake: script exhausted")

// fakePool implements Pool. It records every batch sent — so tests can
// assert exactly what would reach the database — and answers each with
// script (healthyBegin when nil), handing out tx as the transaction. When
// err is set, the batch fails before it is sent, the way a pool that cannot
// acquire a connection fails.
type fakePool struct {
	tx       *fakeTx
	script   []batchResult
	err      error
	closeErr error
	batches  []*pgx.Batch
}

func (p *fakePool) SendBatch(_ context.Context, b *pgx.Batch) pgx.BatchResults {
	p.batches = append(p.batches, b)
	if p.err != nil {
		return pgx.FailedBatchResults(b, p.err)
	}
	script := p.script
	if script == nil {
		script = healthyBegin()
	}
	return &fakeBatchResults{tx: p.tx, script: script, closeErr: p.closeErr}
}

// fakeBatchResults answers the queued queries in order from script. Once
// it is exhausted, every read fails with errScriptExhausted, so a query the
// test did not expect fails loudly instead of passing silently.
type fakeBatchResults struct {
	tx       *fakeTx
	script   []batchResult
	closeErr error
	closed   bool
}

// Exec implements pgx.BatchResults.
func (br *fakeBatchResults) Exec() (pgconn.CommandTag, error) {
	if br.closed {
		return pgconn.CommandTag{}, errors.New("fakeBatchResults: batch already closed")
	}
	if len(br.script) == 0 {
		return pgconn.CommandTag{}, errScriptExhausted
	}
	res := br.script[0]
	br.script = br.script[1:]
	return res.tag, res.err
}

// Query implements pgx.BatchResults.
func (br *fakeBatchResults) Query() (pgx.Rows, error) {
	return nil, errors.New("fakeBatchResults: Query is not scripted")
}

// QueryRow implements pgx.BatchResults.
func (br *fakeBatchResults) QueryRow() pgx.Row {
	return fakeRow{rowResult{err: errors.New("fakeBatchResults: QueryRow is not scripted")}}
}

// Close implements pgx.BatchResults.
func (br *fakeBatchResults) Close() error {
	if br.closed {
		return br.closeErr
	}
	br.closed = true
	if br.tx != nil {
		br.tx.log("close")
	}
	return br.closeErr
}

// Tx implements pgx.BatchResults: the transaction the batch began, or nil
// when the pool has none.
func (br *fakeBatchResults) Tx() pgx.Tx {
	if br.tx == nil {
		return nil
	}
	return br.tx
}

// fakeTx implements just the pgx.Tx methods the package uses. The embedded
// nil pgx.Tx panics if any other method is called, which fails the test.
type fakeTx struct {
	pgx.Tx

	commitErr error

	rollbackHadDeadline bool // a rollback ran with a live, bounded context
	committed           bool
	rolledBack          bool

	// ops, when set, records what happened to the transaction and to the
	// batch that began it, in order, so tests can pin the sequencing.
	ops *[]string

	// rows scripts QueryRow in call order. Once exhausted, every row
	// fails to scan with errScriptExhausted, so a query the test did not
	// expect fails loudly instead of passing silently.
	rows   []rowResult
	rowSQL []string
	// rowArgs holds the arguments of each QueryRow, in call order: a
	// value the package binds is not in its SQL, so only the arguments
	// show which value it asked for.
	rowArgs [][]any

	// queries scripts Query in call order, and queryCalls records what
	// was asked. Exhausted, a query fails with errScriptExhausted for
	// the same reason as above.
	queries    []queryResult
	queryCalls []queryCall

	// execs scripts Exec in call order, one error per call. An Exec with
	// none left succeeds. execSQL records what each asked.
	execs   []error
	execSQL []string
}

// queryResult is one scripted answer to Query: the rows it returns, or
// the error. scanErr and rowsErr fail the rows while they are read.
type queryResult struct {
	rows    [][]any
	err     error
	scanErr error
	rowsErr error
}

// queryCall is a Query the package made, with its arguments.
type queryCall struct {
	sql  string
	args []any
}

// fakeRows implements the pgx.Rows methods the package uses. The
// embedded nil pgx.Rows panics if any other method is called.
type fakeRows struct {
	pgx.Rows

	res  queryResult
	next int // the row the next Scan reads; -1 once the rows are spent
}

// Next implements pgx.Rows.
func (r *fakeRows) Next() bool {
	r.next++
	return r.next < len(r.res.rows)
}

// Scan implements pgx.Rows.
func (r *fakeRows) Scan(dest ...any) error {
	if r.next < 0 || r.next >= len(r.res.rows) {
		return fmt.Errorf("fakeRows: Scan with no row to read")
	}
	if r.res.scanErr != nil {
		return r.res.scanErr
	}
	return scanScripted(dest, r.res.rows[r.next])
}

// Close implements pgx.Rows.
func (r *fakeRows) Close() {
	r.next = len(r.res.rows)
}

// Err implements pgx.Rows.
func (r *fakeRows) Err() error { return r.res.rowsErr }

// log records op in the shared timeline.
func (f *fakeTx) log(op string) {
	if f.ops != nil {
		*f.ops = append(*f.ops, op)
	}
}

// rowResult is one scripted answer to QueryRow: the values Scan copies
// into dest, or the error Scan returns.
type rowResult struct {
	values []any
	err    error
}

// fakeRow implements pgx.Row.
type fakeRow struct{ res rowResult }

func (r fakeRow) Scan(dest ...any) error {
	if r.res.err != nil {
		return r.res.err
	}
	return scanScripted(dest, r.res.values)
}

// scanScripted copies the scripted values into dest for the types the
// package reads back.
func scanScripted(dest []any, values []any) error {
	if len(dest) != len(values) {
		return fmt.Errorf("fakeRow: Scan into %d destinations, scripted %d values", len(dest), len(values))
	}
	for i, v := range values {
		switch d := dest[i].(type) {
		case *string:
			s, ok := v.(string)
			if !ok {
				return fmt.Errorf("fakeRow: destination %d is *string, scripted %T", i, v)
			}
			*d = s
		case *bool:
			b, ok := v.(bool)
			if !ok {
				return fmt.Errorf("fakeRow: destination %d is *bool, scripted %T", i, v)
			}
			*d = b
		case *int:
			n, ok := v.(int)
			if !ok {
				return fmt.Errorf("fakeRow: destination %d is *int, scripted %T", i, v)
			}
			*d = n
		case *int64:
			n, ok := v.(int64)
			if !ok {
				return fmt.Errorf("fakeRow: destination %d is *int64, scripted %T", i, v)
			}
			*d = n
		case *uint32:
			n, ok := v.(uint32)
			if !ok {
				return fmt.Errorf("fakeRow: destination %d is *uint32, scripted %T", i, v)
			}
			*d = n
		case *[]string:
			s, ok := v.([]string)
			if !ok {
				return fmt.Errorf("fakeRow: destination %d is *[]string, scripted %T", i, v)
			}
			*d = s
		default:
			return fmt.Errorf("fakeRow: unsupported destination %T", dest[i])
		}
	}
	return nil
}

func (f *fakeTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	f.rowSQL = append(f.rowSQL, sql)
	f.rowArgs = append(f.rowArgs, args)
	if len(f.rows) == 0 {
		return fakeRow{rowResult{err: errScriptExhausted}}
	}
	res := f.rows[0]
	f.rows = f.rows[1:]
	return fakeRow{res}
}

func (f *fakeTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	f.queryCalls = append(f.queryCalls, queryCall{sql: sql, args: args})
	if len(f.queries) == 0 {
		return nil, errScriptExhausted
	}
	res := f.queries[0]
	f.queries = f.queries[1:]
	if res.err != nil {
		return nil, res.err
	}
	return &fakeRows{res: res, next: -1}, nil
}

func (f *fakeTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	f.execSQL = append(f.execSQL, sql)
	if len(f.execs) > 0 {
		err := f.execs[0]
		f.execs = f.execs[1:]
		return pgconn.CommandTag{}, err
	}
	return pgconn.NewCommandTag("SAVEPOINT"), nil
}

func (f *fakeTx) Commit(context.Context) error {
	f.log("commit")
	f.committed = true
	return f.commitErr
}

// Rollback is a no-op after a commit, as it is in pgx: the package defers
// one to every transaction, including the ones that commit.
func (f *fakeTx) Rollback(ctx context.Context) error {
	if _, ok := ctx.Deadline(); ok && ctx.Err() == nil {
		f.rollbackHadDeadline = true
	}
	if f.committed {
		return pgx.ErrTxClosed
	}
	f.log("rollback")
	f.rolledBack = true
	return nil
}

// scopes returns the scope statement of every batch the pool sent. A
// batch is a BEGIN — plain or with transaction options — followed by that
// one statement; or it is the BEGIN alone, for the transaction that reads
// the roles before any switch, and its place here is nil.
func scopes(t *testing.T, pool *fakePool) []*pgx.QueuedQuery {
	t.Helper()
	var out []*pgx.QueuedQuery
	for _, b := range pool.batches {
		q := b.QueuedQueries
		if (len(q) != 1 && len(q) != 2) || !strings.HasPrefix(strings.ToLower(q[0].SQL), "begin") {
			var sqls []string
			for _, qq := range q {
				sqls = append(sqls, qq.SQL)
			}
			t.Fatalf("a batch sent to the pool is %v, want [begin] or [begin <scope statement>]", sqls)
		}
		if len(q) == 1 {
			out = append(out, nil)
			continue
		}
		out = append(out, q[1])
	}
	return out
}

// scope returns the scope statement of the only batch the pool sent.
func scope(t *testing.T, pool *fakePool) *pgx.QueuedQuery {
	t.Helper()
	got := scopes(t, pool)
	if len(got) != 1 || got[0] == nil {
		t.Fatalf("the pool received %d batches, want 1 with a scope statement", len(got))
	}
	return got[0]
}

func TestTxSetsScopeBeforeFn(t *testing.T) {
	var ops []string
	pool := &fakePool{tx: &fakeTx{ops: &ops}}
	db := New(pool, Config{})

	err := db.Tx(WithTenant(context.Background(), "acme"), func(tx Tx) error {
		tx.pgxTx.(*fakeTx).log("fn")
		return nil
	})
	if err != nil {
		t.Fatalf("Tx: %v", err)
	}

	// One statement: the role switch and the tenant setting share a single
	// query, every value is a bind parameter, and the query rides in the
	// same batch as the BEGIN.
	got := scope(t, pool)
	if want := "SELECT set_config('role', $1, true), set_config($2, $3, true)"; got.SQL != want {
		t.Fatalf("scope statement = %q, want %q", got.SQL, want)
	}
	if want := []any{DefaultTenantRole, DefaultSetting, "acme"}; !reflect.DeepEqual(got.Arguments, want) {
		t.Fatalf("scope args = %v, want %v", got.Arguments, want)
	}
	// The scope is applied, and its batch closed, before fn runs.
	if got := strings.Join(ops, " "); got != "close fn commit" {
		t.Fatalf("transaction timeline = %q, want %q", got, "close fn commit")
	}
}

func TestTxHonorsConfig(t *testing.T) {
	pool := &fakePool{tx: &fakeTx{}}
	db := New(pool, Config{Setting: "my.tenant", TenantRole: "r1", CentralRole: "r2"})

	err := db.Tx(WithTenant(context.Background(), "acme"), func(Tx) error { return nil })
	if err != nil {
		t.Fatalf("Tx: %v", err)
	}
	if got := scope(t, pool).Arguments; !reflect.DeepEqual(got, []any{"r1", "my.tenant", "acme"}) {
		t.Fatalf("Tx scope args = %v, want [r1 my.tenant acme]", got)
	}

	central := &fakePool{tx: &fakeTx{}}
	db = New(central, Config{Setting: "my.tenant", TenantRole: "r1", CentralRole: "r2"})
	if err := db.Central(context.Background(), func(pgx.Tx) error { return nil }); err != nil {
		t.Fatalf("Central: %v", err)
	}
	got := scope(t, central)
	if want := "SELECT set_config('role', $1, true)"; got.SQL != want {
		t.Fatalf("Central scope statement = %q, want %q", got.SQL, want)
	}
	if !reflect.DeepEqual(got.Arguments, []any{"r2"}) {
		t.Fatalf("Central scope args = %v, want [r2]", got.Arguments)
	}
}

func TestTxFnErrorRollsBack(t *testing.T) {
	tx := &fakeTx{}
	db := New(&fakePool{tx: tx}, Config{})

	err := db.Tx(WithTenant(context.Background(), "acme"), func(Tx) error { return errors.New("boom") })
	if err == nil || err.Error() != "boom" {
		t.Fatalf("Tx should return fn's error unchanged, got %v", err)
	}
	if tx.committed {
		t.Fatal("transaction must not commit when fn fails")
	}
	if !tx.rolledBack {
		t.Fatal("transaction must roll back when fn fails")
	}
}

func TestTxCommitErrorPropagates(t *testing.T) {
	tx := &fakeTx{commitErr: errors.New("commit boom")}
	db := New(&fakePool{tx: tx}, Config{})

	err := db.Tx(WithTenant(context.Background(), "acme"), func(Tx) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "commit") {
		t.Fatalf("expected wrapped commit error, got %v", err)
	}
}

// TestTxBeginErrorPropagates covers both ways a begin fails: the pool
// cannot acquire a connection, so nothing is sent, or the server rejects
// the BEGIN itself.
func TestTxBeginErrorPropagates(t *testing.T) {
	sentinel := errors.New("begin rejected")
	for _, tc := range []struct {
		name string
		pool *fakePool
	}{
		{"no connection", &fakePool{tx: &fakeTx{}, err: sentinel}},
		{"BEGIN rejected", &fakePool{tx: &fakeTx{}, script: []batchResult{{err: sentinel}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := New(tc.pool, Config{})

			var ran bool
			err := db.Tx(WithTenant(context.Background(), "acme"), func(Tx) error {
				ran = true
				return nil
			})
			if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "begin transaction") {
				t.Fatalf("expected wrapped begin error, got %v", err)
			}
			if ran {
				t.Fatal("fn must not run when the transaction could not begin")
			}
		})
	}
}

// TestTxBatchCloseErrorPropagates: the package closes the batch before it
// trusts the transaction, so a close that fails is a begin that failed.
func TestTxBatchCloseErrorPropagates(t *testing.T) {
	sentinel := errors.New("conn closed")
	tx := &fakeTx{}
	db := New(&fakePool{tx: tx, closeErr: sentinel}, Config{})

	var ran bool
	err := db.Tx(WithTenant(context.Background(), "acme"), func(Tx) error {
		ran = true
		return nil
	})
	if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "begin transaction") {
		t.Fatalf("expected wrapped begin error, got %v", err)
	}
	if ran || tx.committed || !tx.rolledBack {
		t.Fatalf("after a failed close: ran=%v committed=%v rolledBack=%v, want fn skipped and a rollback", ran, tx.committed, tx.rolledBack)
	}
}

// TestTxScopeErrorRollsBackBeforeFn: a scope statement that fails — a role
// the login user is not a member of — surfaces with its own context before
// fn runs, and leaves nothing open behind it.
func TestTxScopeErrorRollsBackBeforeFn(t *testing.T) {
	sentinel := errors.New(`permission denied to set role "tenant_app"`)
	var ops []string
	tx := &fakeTx{ops: &ops}
	db := New(&fakePool{tx: tx, script: []batchResult{{tag: pgconn.NewCommandTag(beginTag)}, {err: sentinel}}}, Config{})

	var ran bool
	err := db.Tx(WithTenant(context.Background(), "acme"), func(Tx) error {
		ran = true
		return nil
	})
	if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), `set tenant scope (role "tenant_app")`) {
		t.Fatalf("Tx returned %v, want the scope failure wrapped with its context", err)
	}
	if ran {
		t.Fatal("fn must not run when the scope could not be applied")
	}
	// pgx needs the batch closed before the transaction is touched.
	if got := strings.Join(ops, " "); got != "close rollback" {
		t.Fatalf("transaction timeline = %q, want the batch closed, then the rollback", got)
	}
}

// TestTxRejectsBatchThatDidNotBegin: a Pool whose first result is not
// BEGIN did not run the batch this package sent, so nothing it hands back
// can be trusted to be scoped.
func TestTxRejectsBatchThatDidNotBegin(t *testing.T) {
	tx := &fakeTx{}
	db := New(&fakePool{tx: tx, script: []batchResult{{tag: pgconn.NewCommandTag("SELECT 1")}, {tag: pgconn.NewCommandTag("SELECT 1")}}}, Config{})

	var ran bool
	err := db.Tx(WithTenant(context.Background(), "acme"), func(Tx) error {
		ran = true
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), `"SELECT 1", want BEGIN`) {
		t.Fatalf("Tx returned %v, want the batch rejected for not beginning with BEGIN", err)
	}
	if ran || tx.committed || !tx.rolledBack {
		t.Fatalf("after a rejected batch: ran=%v committed=%v rolledBack=%v, want fn skipped and a rollback", ran, tx.committed, tx.rolledBack)
	}
}

// TestTxRejectsPoolWithoutTransaction: BatchResults.Tx is nil when a Pool
// ran the batch without beginning the transaction it asked for — there
// would be nothing to commit or roll back.
func TestTxRejectsPoolWithoutTransaction(t *testing.T) {
	db := New(&fakePool{}, Config{})

	err := db.Tx(WithTenant(context.Background(), "acme"), func(Tx) error {
		t.Error("fn must not run without a transaction")
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "no transaction") {
		t.Fatalf("Tx returned %v, want the missing transaction reported", err)
	}
}

func TestTxMissingTenantNeverTouchesDatabase(t *testing.T) {
	// The pool is rigged to fail: if the missing-tenant check ever lets a
	// batch through, this test fails with the pool error instead of
	// ErrNoTenant.
	pool := &fakePool{err: errors.New("database was touched")}
	db := New(pool, Config{})

	err := db.Tx(context.Background(), func(Tx) error { return nil })
	if !errors.Is(err, ErrNoTenant) {
		t.Fatalf("got %v, want ErrNoTenant and no database access", err)
	}
	if len(pool.batches) != 0 {
		t.Fatalf("a missing tenant sent %d batches", len(pool.batches))
	}
}

func TestCentralSetsRoleWithoutTenant(t *testing.T) {
	tx := &fakeTx{}
	pool := &fakePool{tx: tx}
	db := New(pool, Config{})

	err := db.Central(context.Background(), func(pgx.Tx) error { return nil })
	if err != nil {
		t.Fatalf("Central: %v", err)
	}
	// Central must set only the role.
	got := scope(t, pool)
	if want := "SELECT set_config('role', $1, true)"; got.SQL != want {
		t.Fatalf("Central scope statement = %q, want %q", got.SQL, want)
	}
	if !reflect.DeepEqual(got.Arguments, []any{DefaultCentralRole}) {
		t.Fatalf("Central scope args = %v, want [tenant_admin]", got.Arguments)
	}
	if !tx.committed {
		t.Fatal("Central transaction was not committed")
	}
}

// TestUnscopedBeginsATransactionAndQueuesNothingAfterIt: the batch is the
// BEGIN alone, its one result is all that is read, and fn runs in the
// transaction the pool handed back, which commits when fn returns nil.
func TestUnscopedBeginsATransactionAndQueuesNothingAfterIt(t *testing.T) {
	var ops []string
	tx := &fakeTx{ops: &ops}
	// A second result is scripted. It must never be read.
	pool := &fakePool{tx: tx, script: []batchResult{{tag: pgconn.NewCommandTag(beginTag)}, {err: errors.New("read past the BEGIN")}}}
	db := New(pool, Config{})

	var ran bool
	err := db.unscoped(context.Background(), func(got pgx.Tx) error {
		ran = true
		if got != pgx.Tx(tx) {
			return errors.New("fn did not get the transaction the batch began")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("unscoped: %v", err)
	}
	if !ran || !tx.committed {
		t.Fatalf("ran=%v committed=%v, want fn to run in the transaction and the transaction to commit", ran, tx.committed)
	}
	if len(pool.batches) != 1 || len(pool.batches[0].QueuedQueries) != 1 {
		t.Fatalf("the pool received %d batches, want one of the BEGIN alone", len(pool.batches))
	}
	// The batch is closed before the transaction is used.
	if got := strings.Join(ops, " "); got != "close commit" {
		t.Fatalf("transaction timeline = %q, want %q", got, "close commit")
	}
}

// TestUnscopedGivesFnItsOwnErrorAndRollsBack: as for Tx, what fn returns
// is what unscoped returns, and the transaction does not commit.
func TestUnscopedGivesFnItsOwnErrorAndRollsBack(t *testing.T) {
	tx := &fakeTx{}
	db := New(&fakePool{tx: tx}, Config{})

	err := db.unscoped(context.Background(), func(pgx.Tx) error { return errors.New("boom") })
	if err == nil || err.Error() != "boom" {
		t.Fatalf("unscoped should return fn's error unchanged, got %v", err)
	}
	if tx.committed || !tx.rolledBack {
		t.Fatalf("committed=%v rolledBack=%v, want a rollback", tx.committed, tx.rolledBack)
	}
}

// TestUnscopedSurfacesWhatThePoolAnswers: a pool that cannot begin, one
// whose first result is not BEGIN, one that hands back no transaction and
// one whose batch will not close each fail the run before fn, with the
// cause wrapped as a begin.
func TestUnscopedSurfacesWhatThePoolAnswers(t *testing.T) {
	sentinel := errors.New("the pool's answer")
	for _, tc := range []struct {
		name string
		pool *fakePool
		want string // text the error carries
	}{
		{"no connection", &fakePool{tx: &fakeTx{}, err: sentinel}, "begin transaction"},
		{"BEGIN rejected", &fakePool{tx: &fakeTx{}, script: []batchResult{{err: sentinel}}}, "begin transaction"},
		{"first result not BEGIN", &fakePool{tx: &fakeTx{}, script: []batchResult{{tag: pgconn.NewCommandTag("SELECT 1")}}}, `"SELECT 1", want BEGIN`},
		{"no transaction", &fakePool{}, "no transaction"},
		{"batch will not close", &fakePool{tx: &fakeTx{}, closeErr: sentinel}, "begin transaction"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := New(tc.pool, Config{})

			var ran bool
			err := db.unscoped(context.Background(), func(pgx.Tx) error {
				ran = true
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("unscoped returned %v, want it to carry %q", err, tc.want)
			}
			switch tc.name {
			case "no connection", "BEGIN rejected", "batch will not close":
				if !errors.Is(err, sentinel) {
					t.Fatalf("unscoped returned %v, want the cause wrapped", err)
				}
			}
			if ran {
				t.Fatal("fn must not run when the transaction could not be begun")
			}
		})
	}
}

func TestTxCallbackReceivesTenant(t *testing.T) {
	tx := &fakeTx{}
	db := New(&fakePool{tx: tx}, Config{})

	var got TenantID
	err := db.Tx(WithTenant(context.Background(), "acme"), func(tx Tx) error {
		got = tx.Tenant()
		return nil
	})
	if err != nil {
		t.Fatalf("Tx: %v", err)
	}
	if got != TenantID("acme") {
		t.Fatalf("Tx.Tenant() = %q, want acme", got)
	}
}

func TestForEachTenantVisitsAllInOrder(t *testing.T) {
	db := New(&fakePool{tx: &fakeTx{}}, Config{})

	var visited []TenantID
	err := db.ForEachTenant(context.Background(), []TenantID{"a", "b", "c"}, func(ctx context.Context, tx Tx) error {
		id, err := FromContext(ctx)
		if err != nil {
			return err
		}
		visited = append(visited, id)
		if tx.Tenant() != id {
			return fmt.Errorf("callback tenant %q does not match context tenant %q", tx.Tenant(), id)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("ForEachTenant: %v", err)
	}
	if fmt.Sprint(visited) != "[a b c]" {
		t.Fatalf("visited %v, want [a b c]", visited)
	}
}

func TestForEachTenantStopsAtFirstError(t *testing.T) {
	db := New(&fakePool{tx: &fakeTx{}}, Config{})

	var visited []TenantID
	err := db.ForEachTenant(context.Background(), []TenantID{"a", "b", "c"}, func(ctx context.Context, tx Tx) error {
		visited = append(visited, tx.Tenant())
		if tx.Tenant() == "b" {
			return errors.New("boom")
		}
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), `"b"`) || !errors.Is(err, err) {
		t.Fatalf("expected error wrapped with tenant b, got %v", err)
	}
	if fmt.Sprint(visited) != "[a b]" {
		t.Fatalf("visited %v, want [a b]: iteration must stop after the failure", visited)
	}
}
