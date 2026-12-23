package tenancy_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/Roostly-Family/go-tenancy"
)

// scopeSpyTx is a pgx.Tx that records the statements run on it and does
// nothing else. Its embedded nil pgx.Tx panics on any other method, so a
// Scope that touched the transaction in any other way fails here.
type scopeSpyTx struct {
	pgx.Tx

	statements []scopeSpyStatement
}

// scopeSpyStatement is one statement scopeSpyTx was asked to run.
type scopeSpyStatement struct {
	sql  string
	args []any
}

// Exec implements pgx.Tx.
func (tx *scopeSpyTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tx.statements = append(tx.statements, scopeSpyStatement{sql: sql, args: args})
	return pgconn.NewCommandTag("SELECT 1"), nil
}

// scopeSpyPool is a tenancy.Pool that records every batch sent and answers
// none: a batch is all a test wants from it.
type scopeSpyPool struct {
	batches []*pgx.Batch
}

// SendBatch implements tenancy.Pool.
func (p *scopeSpyPool) SendBatch(_ context.Context, b *pgx.Batch) pgx.BatchResults {
	p.batches = append(p.batches, b)
	return pgx.FailedBatchResults(b, errors.New("scopeSpyPool: records the batch, answers nothing"))
}

// TestScopeWithANilTransactionPanics: a nil transaction is a programming
// error, and Scope says so, as New does for a nil Pool, instead of
// dereferencing nil.
func TestScopeWithANilTransactionPanics(t *testing.T) {
	db := tenancy.New(&scopeSpyPool{}, tenancy.Config{})
	ctx := tenancy.WithTenant(t.Context(), "acme")
	defer func() {
		if recover() == nil {
			t.Fatalf("Scope with a nil transaction returned, want a panic")
		}
	}()
	_, _ = db.Scope(ctx, nil)
}

// TestScopeWithoutTenantIssuesNoStatement: a context with no tenant, or an
// empty one, is refused before anything is touched. No statement reaches
// the transaction and no batch reaches the pool, exactly as for Tx.
func TestScopeWithoutTenantIssuesNoStatement(t *testing.T) {
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"no tenant", context.Background()},
		{"empty tenant", tenancy.WithTenant(context.Background(), "")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The pool is rigged to fail if it is ever reached.
			pool := &scopeSpyPool{}
			tx := &scopeSpyTx{}

			stx, err := tenancy.New(pool, tenancy.Config{}).Scope(tc.ctx, tx)
			if !errors.Is(err, tenancy.ErrNoTenant) {
				t.Fatalf("Scope without a tenant returned %v, want ErrNoTenant", err)
			}
			if len(tx.statements) != 0 {
				t.Fatalf("Scope without a tenant sent %d statements (%v), want none", len(tx.statements), tx.statements)
			}
			if len(pool.batches) != 0 {
				t.Fatalf("Scope without a tenant sent %d batches to the pool, want none", len(pool.batches))
			}
			if stx != (tenancy.Tx{}) {
				t.Fatalf("Scope returned %+v with its error, want the zero Tx", stx)
			}
		})
	}
}

// TestScopeSendsTheStatementTxSends: Scope sends the transaction exactly
// one statement, and it is the one Tx queues behind its BEGIN — the same
// SQL and the same bind parameters — and sends the pool nothing.
func TestScopeSendsTheStatementTxSends(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  tenancy.Config
		args []any
	}{
		{"defaults", tenancy.Config{}, []any{tenancy.DefaultTenantRole, tenancy.DefaultSetting, "acme"}},
		{"configured", tenancy.Config{Setting: "my.tenant", TenantRole: "r1", CentralRole: "r2"}, []any{"r1", "my.tenant", "acme"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tenancy.WithTenant(context.Background(), "acme")

			pool := &scopeSpyPool{}
			db := tenancy.New(pool, tc.cfg)

			// Tx fails on the spy pool; the batch it sent is what matters.
			_ = db.Tx(ctx, func(tenancy.Tx) error { return nil })
			if len(pool.batches) != 1 || len(pool.batches[0].QueuedQueries) != 2 {
				t.Fatalf("Tx sent %d batches, want one of BEGIN and the scope statement", len(pool.batches))
			}
			queued := pool.batches[0].QueuedQueries[1]

			tx := &scopeSpyTx{}
			stx, err := db.Scope(ctx, tx)
			if err != nil {
				t.Fatalf("Scope: %v", err)
			}

			if len(tx.statements) != 1 {
				t.Fatalf("Scope sent %d statements (%v), want 1", len(tx.statements), tx.statements)
			}
			sent := tx.statements[0]
			if want := "SELECT set_config('role', $1, true), set_config($2, $3, true)"; sent.sql != want {
				t.Fatalf("Scope sent %q, want %q", sent.sql, want)
			}
			if !reflect.DeepEqual(sent.args, tc.args) {
				t.Fatalf("Scope bound %v, want %v (role, setting, tenant)", sent.args, tc.args)
			}
			if sent.sql != queued.SQL || !reflect.DeepEqual(sent.args, queued.Arguments) {
				t.Fatalf("Scope sent %q %v, but Tx queues %q %v: it must be the same statement", sent.sql, sent.args, queued.SQL, queued.Arguments)
			}

			// Scope hands back the caller's own transaction, carrying the
			// tenant, and begins nothing on the pool.
			if _, err := stx.Exec(ctx, "SELECT 1"); err != nil {
				t.Fatalf("Exec on scoped transaction: %v", err)
			}
			if len(tx.statements) != 2 || tx.statements[1].sql != "SELECT 1" {
				t.Fatalf("Scope returned a transaction other than the one it was given: statements=%v", tx.statements)
			}
			if stx.Tenant() != "acme" {
				t.Fatalf("the scoped transaction reports tenant %q, want acme", stx.Tenant())
			}
			if len(pool.batches) != 1 {
				t.Fatalf("the pool received %d batches, want the one Tx sent: Scope must begin nothing", len(pool.batches))
			}
		})
	}
}

// TestScopeScopesTheCallersTransaction: a transaction begun by hand sees
// nothing until Scope runs — its statements go out as the bare login,
// which the reference schema leaves with no rows — and from Scope on sees
// its own tenant's rows and none of another's.
func TestScopeScopesTheCallersTransaction(t *testing.T) {
	requireDB(t)
	ctx := t.Context()

	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
	insertWidget(ctx, t, a, "a1")
	insertWidget(ctx, t, a, "a2")
	insertWidget(ctx, t, b, "b1")

	tx, err := appPool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx)

	// Before the scope: the caller's own statement, unscoped. Run inside a
	// savepoint because the bare login has no grant on widgets (SQLSTATE 42501),
	// which would otherwise abort the transaction before Scope runs.
	sp, err := tx.Begin(ctx)
	if err != nil {
		t.Fatalf("savepoint before the scope: %v", err)
	}
	var before int64
	err = sp.QueryRow(ctx, `SELECT count(*) FROM widgets`).Scan(&before)
	var beforePgErr *pgconn.PgError
	switch {
	case errors.As(err, &beforePgErr) && beforePgErr.Code == "42501":
		// Expected on a hardened bare login with no table grants.
	case err != nil:
		t.Fatalf("count before the scope: %v", err)
	case before != 0:
		t.Fatalf("the transaction saw %d widgets before the scope, want 0: an unscoped statement must read no tenant's rows", before)
	}
	if err := sp.Rollback(ctx); err != nil {
		t.Fatalf("rollback savepoint before the scope: %v", err)
	}

	stx, err := db.Scope(tenancy.WithTenant(ctx, a), tx)
	if err != nil {
		t.Fatalf("Scope: %v", err)
	}
	if stx.Tenant() != a {
		t.Fatalf("the scoped transaction reports tenant %q, want %q", stx.Tenant(), a)
	}

	// After the scope: its own rows, and none of the other tenant's.
	var own, other int64
	if err := stx.QueryRow(ctx, `SELECT count(*) FROM widgets`).Scan(&own); err != nil {
		t.Fatalf("count after the scope: %v", err)
	}
	if err := stx.QueryRow(ctx, `SELECT count(*) FROM widgets WHERE tenant_id = $1`, string(b)).Scan(&other); err != nil {
		t.Fatalf("cross-tenant count after the scope: %v", err)
	}
	if own != 2 || other != 0 {
		t.Fatalf("after the scope tenant a sees %d widgets of its own and %d of tenant b's, want 2 and 0", own, other)
	}
}

// TestScopeRefusesCrossTenantInsert: inside a scoped transaction a forged
// row is refused by the database — SQLSTATE 42501 — and nothing lands. The
// tenant's own row goes in first in the same transaction: the refusal is
// the tenant policy rejecting the forged tenant, not a transaction shut
// out of the table altogether, which the bare login is.
func TestScopeRefusesCrossTenantInsert(t *testing.T) {
	requireDB(t)
	ctx := t.Context()

	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")

	tx, err := appPool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx)

	stx, err := db.Scope(tenancy.WithTenant(ctx, b), tx)
	if err != nil {
		t.Fatalf("Scope: %v", err)
	}
	if _, err := stx.Exec(ctx, `INSERT INTO widgets (tenant_id, name) VALUES ($1, 'own')`, string(b)); err != nil {
		t.Fatalf("tenant b inserting its own row through Scope: %v", err)
	}
	_, err = stx.Exec(ctx, `INSERT INTO widgets (tenant_id, name) VALUES ($1, 'forged')`, string(a))
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("cross-tenant insert through Scope: got %v, want RLS policy violation 42501", err)
	}
	if centralCount(ctx, t, a) != 0 {
		t.Fatal("a forged row landed in tenant a's data")
	}
}

// TestScopeLeavesTheTransactionToTheCaller: a write made through a scoped
// transaction is the caller's to keep or to discard. It is invisible to
// every other connection until the caller commits, and gone when the
// caller rolls back: Scope does neither.
func TestScopeLeavesTheTransactionToTheCaller(t *testing.T) {
	requireDB(t)
	ctx := t.Context()

	committed, discarded := uniqueTenant(t, "committed"), uniqueTenant(t, "discarded")

	// insertScoped writes one widget as id, in a transaction the test
	// begins and Scope scopes, and returns that transaction still open.
	// Whatever goes wrong after the begin, the connection goes back.
	insertScoped := func(id tenancy.TenantID) tenancy.Tx {
		t.Helper()
		tx, err := appPool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }) // a no-op once committed or rolled back
		stx, err := db.Scope(tenancy.WithTenant(ctx, id), tx)
		if err != nil {
			t.Fatalf("Scope: %v", err)
		}
		if _, err := stx.Exec(ctx, `INSERT INTO widgets (tenant_id, name) VALUES ($1, 'scoped')`, string(id)); err != nil {
			t.Fatalf("insert through Scope: %v", err)
		}
		return stx
	}

	kept := insertScoped(committed)
	if got := centralCount(ctx, t, committed); got != 0 {
		t.Fatalf("the tenant has %d widgets before the caller committed, want 0: Scope must not commit", got)
	}
	if err := kept.Commit(ctx); err != nil {
		t.Fatalf("the caller's commit: %v", err)
	}
	if got := centralCount(ctx, t, committed); got != 1 {
		t.Fatalf("the tenant has %d widgets after the caller committed, want 1", got)
	}

	lost := insertScoped(discarded)
	if err := lost.Rollback(ctx); err != nil {
		t.Fatalf("the caller's rollback: %v", err)
	}
	if got := centralCount(ctx, t, discarded); got != 0 {
		t.Fatalf("the tenant has %d widgets after the caller rolled back, want 0", got)
	}
}

// TestScopeRunsInTheCallersTransaction: Scope adds the tenant scope to the
// transaction it is given and begins none of its own. Begun read-only by
// the caller, the transaction stays read-only — it reads its tenant's rows
// and refuses a write with SQLSTATE 25006 — where a transaction of Scope's
// own would have let the write through.
func TestScopeRunsInTheCallersTransaction(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	tenant := uniqueTenant(t, "a")
	insertWidget(ctx, t, tenant, "seed")

	tx, err := appPool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatalf("begin read-only: %v", err)
	}
	defer tx.Rollback(ctx)

	stx, err := db.Scope(tenancy.WithTenant(ctx, tenant), tx)
	if err != nil {
		t.Fatalf("Scope: %v", err)
	}
	var n int64
	if err := stx.QueryRow(ctx, `SELECT count(*) FROM widgets`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("read-only select through Scope: count=%d err=%v, want 1 and nil", n, err)
	}
	_, err = stx.Exec(ctx, `INSERT INTO widgets (tenant_id, name) VALUES ($1, 'x')`, string(tenant))
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "25006" {
		t.Fatalf("read-only insert through Scope: got %v, want SQLSTATE 25006", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if got := centralCount(ctx, t, tenant); got != 1 {
		t.Fatalf("the tenant has %d widgets, want 1: the rejected write must leave nothing behind", got)
	}
}

// sqlTxAsPgx presents a database/sql transaction to Scope. It is a pgx.Tx
// whose only working method is Exec, forwarded to the *sql.Tx; the
// embedded nil pgx.Tx panics on any other, which is the point: the scope
// is one statement on the transaction's own connection and needs no more.
type sqlTxAsPgx struct {
	pgx.Tx

	tx *sql.Tx
}

// Exec implements pgx.Tx.
func (s sqlTxAsPgx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	res, err := s.tx.ExecContext(ctx, sql, args...)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	n, _ := res.RowsAffected()
	return pgconn.NewCommandTag(fmt.Sprintf("SELECT %d", n)), nil
}

// TestScopeScopesADatabaseSQLTransaction: the ORMs built on database/sql —
// GORM, ent, sqlx — hold a *sql.Tx, not a pgx.Tx, and pgx's stdlib exports
// no way to turn one into the other. Scope still reaches them: a pgx.Tx
// whose Exec forwards to the *sql.Tx is enough. Before the scope the
// transaction reads no rows; after it, it sees its tenant's rows through
// database/sql alone, and a forged insert is refused with SQLSTATE 42501.
func TestScopeScopesADatabaseSQLTransaction(t *testing.T) {
	requireDB(t)
	ctx := t.Context()

	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
	insertWidget(ctx, t, a, "a1")
	insertWidget(ctx, t, a, "a2")
	insertWidget(ctx, t, b, "b1")

	sqlDB := stdlib.OpenDBFromPool(appPool)
	t.Cleanup(func() { _ = sqlDB.Close() })

	sqlTx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin a database/sql transaction: %v", err)
	}
	defer sqlTx.Rollback()

	// Before the scope, run inside a savepoint because the bare login has no
	// grant on widgets (SQLSTATE 42501).
	if _, err := sqlTx.ExecContext(ctx, `SAVEPOINT before_scope`); err != nil {
		t.Fatalf("savepoint before the scope: %v", err)
	}
	var before int64
	err = sqlTx.QueryRowContext(ctx, `SELECT count(*) FROM widgets`).Scan(&before)
	var beforePgErr *pgconn.PgError
	switch {
	case errors.As(err, &beforePgErr) && beforePgErr.Code == "42501":
		// Expected on a hardened bare login with no table grants.
	case err != nil:
		t.Fatalf("count before the scope: %v", err)
	case before != 0:
		t.Fatalf("the database/sql transaction saw %d widgets before the scope, want 0", before)
	}
	if _, err := sqlTx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT before_scope`); err != nil {
		t.Fatalf("rollback savepoint before the scope: %v", err)
	}

	stx, err := db.Scope(tenancy.WithTenant(ctx, a), sqlTxAsPgx{tx: sqlTx})
	if err != nil {
		t.Fatalf("Scope on a database/sql transaction: %v", err)
	}
	if stx.Tenant() != a {
		t.Fatalf("the scoped transaction reports tenant %q, want %q", stx.Tenant(), a)
	}

	// Everything from here on goes through database/sql, as an ORM would.
	var own, other int64
	if err := sqlTx.QueryRowContext(ctx, `SELECT count(*) FROM widgets`).Scan(&own); err != nil {
		t.Fatalf("count after the scope: %v", err)
	}
	if err := sqlTx.QueryRowContext(ctx, `SELECT count(*) FROM widgets WHERE tenant_id = $1`, string(b)).Scan(&other); err != nil {
		t.Fatalf("cross-tenant count after the scope: %v", err)
	}
	if own != 2 || other != 0 {
		t.Fatalf("after the scope tenant a sees %d widgets of its own and %d of tenant b's, want 2 and 0", own, other)
	}
	_, err = sqlTx.ExecContext(ctx, `INSERT INTO widgets (tenant_id, name) VALUES ($1, 'forged')`, string(b))
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("cross-tenant insert through the scoped database/sql transaction: got %v, want RLS policy violation 42501", err)
	}
}

// TestScopeFailureLeavesTheRollbackToCaller: when the scope statement fails
// — a role the login user is not a member of — Scope reports it exactly as
// Tx does and leaves the transaction as it found it: open, aborted, and the
// caller's to roll back. The failure costs no connection.
func TestScopeFailureLeavesTheRollbackToCaller(t *testing.T) {
	requireDB(t)
	ctx := t.Context()

	execSchema(t,
		[]string{`DROP ROLE IF EXISTS scope_ungranted_role`},
		[]string{`CREATE ROLE scope_ungranted_role NOLOGIN`},
	)

	pool := singleConnPool(t)
	badDB := tenancy.New(pool, tenancy.Config{TenantRole: "scope_ungranted_role"})
	tenant := uniqueTenant(t, "a")

	// The pool holds one connection, and the test below holds it: anything
	// that waited for another would block for good, so the context is
	// bounded.
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	// The same fault through Tx, to hold Scope's error against.
	txErr := badDB.Tx(tenancy.WithTenant(ctx, tenant), func(tenancy.Tx) error { return nil })
	if txErr == nil {
		t.Fatal("Tx into a role the login user is not a member of must fail")
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx)

	stx, err := badDB.Scope(tenancy.WithTenant(ctx, tenant), tx)
	if err == nil {
		t.Fatal("Scope into a role the login user is not a member of must fail")
	}
	if err.Error() != txErr.Error() {
		t.Fatalf("Scope and Tx report one fault two ways:\n  Scope: %v\n  Tx:    %v", err, txErr)
	}
	if !strings.Contains(err.Error(), `set tenant scope (role "scope_ungranted_role")`) {
		t.Fatalf("Scope returned %v, want the scope failure with its context", err)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("Scope returned %v, want the cause reachable: SQLSTATE 42501", err)
	}
	if stx != (tenancy.Tx{}) {
		t.Fatalf("Scope returned a transaction (%v) with its error, want the zero Tx", stx)
	}

	// Neither committed nor rolled back: the transaction is still open and
	// aborted, so every statement is refused until the caller rolls back.
	_, err = tx.Exec(ctx, `SELECT 1`)
	if !errors.As(err, &pgErr) || pgErr.Code != "25P02" {
		t.Fatalf("a statement after the failed scope: got %v, want SQLSTATE 25P02 (aborted, and still open)", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("the caller's rollback after a failed Scope: %v", err)
	}

	// The failed scope cost no connection: the same one keeps serving.
	waitForReleasedConnections(t, pool)
	goodDB := tenancy.New(pool, tenancy.Config{})
	if err := goodDB.Tx(tenancy.WithTenant(ctx, tenant), func(tx tenancy.Tx) error { return nil }); err != nil {
		t.Fatalf("transaction after a failed Scope: %v", err)
	}
	if got := pool.Stat().NewConnsCount(); got != 1 {
		t.Fatalf("the pool created %d connections, want 1: the failed Scope cost a connection", got)
	}
}

type scopeCommitSpyTx struct {
	scopeSpyTx
	committed  int
	rolledBack int
}

func (tx *scopeCommitSpyTx) Commit(context.Context) error {
	tx.committed++
	return nil
}

func (tx *scopeCommitSpyTx) Rollback(context.Context) error {
	tx.rolledBack++
	return nil
}

func TestScopeForwardsCommitRollbackAndAppliesSettings(t *testing.T) {
	ctx := tenancy.WithTenant(context.Background(), "acme")

	pool := &scopeSpyPool{}
	db := tenancy.New(pool, tenancy.Config{}, tenancy.WithSettings(func(context.Context) []tenancy.Setting {
		return []tenancy.Setting{{Name: "app.user_id", Value: "u1"}}
	}))

	tx := &scopeCommitSpyTx{}
	stx, err := db.Scope(ctx, tx)
	if err != nil {
		t.Fatalf("Scope with settings: %v", err)
	}
	if len(tx.statements) != 1 {
		t.Fatalf("Scope sent %d statements, want 1", len(tx.statements))
	}
	wantSQL := "SELECT set_config('role', $1, true), set_config($2, $3, true), set_config($4, $5, true)"
	wantArgs := []any{tenancy.DefaultTenantRole, tenancy.DefaultSetting, "acme", "app.user_id", "u1"}
	if tx.statements[0].sql != wantSQL || !reflect.DeepEqual(tx.statements[0].args, wantArgs) {
		t.Fatalf("Scope sent %q %v, want %q %v", tx.statements[0].sql, tx.statements[0].args, wantSQL, wantArgs)
	}
	if tx.committed != 0 || tx.rolledBack != 0 {
		t.Fatalf("Scope committed=%d rolledBack=%d, want 0 and 0", tx.committed, tx.rolledBack)
	}
	if err := stx.Commit(ctx); err != nil {
		t.Fatalf("stx.Commit: %v", err)
	}
	if err := stx.Rollback(ctx); err != nil {
		t.Fatalf("stx.Rollback: %v", err)
	}
	if tx.committed != 1 || tx.rolledBack != 1 {
		t.Fatalf("forwarded committed=%d rolledBack=%d, want 1 and 1", tx.committed, tx.rolledBack)
	}

	// Invalid setting fails before tx is touched.
	badDB := tenancy.New(pool, tenancy.Config{}, tenancy.WithSettings(func(context.Context) []tenancy.Setting {
		return []tenancy.Setting{{Name: "role", Value: "postgres"}}
	}))
	badTx := &scopeSpyTx{}
	stx, err = badDB.Scope(ctx, badTx)
	if err == nil {
		t.Fatal("Scope with invalid setting returned nil, want error")
	}
	if len(badTx.statements) != 0 {
		t.Fatalf("Scope with invalid setting touched tx: %v", badTx.statements)
	}
	if stx != (tenancy.Tx{}) {
		t.Fatalf("Scope with invalid setting returned %+v, want zero Tx", stx)
	}
}

func TestScopeRefusesLifecycleHooksAndNestedTx(t *testing.T) {
	pool := &scopeSpyPool{}
	ctx := tenancy.WithTenant(t.Context(), "acme")

	for _, tc := range []struct {
		name  string
		hooks tenancy.Hooks
	}{
		{"AfterBegin", tenancy.Hooks{AfterBegin: func(context.Context, pgx.Tx, tenancy.Scope) error { return nil }}},
		{"BeforeCommit", tenancy.Hooks{BeforeCommit: func(context.Context, pgx.Tx, tenancy.Scope) error { return nil }}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := &scopeSpyTx{}
			db := tenancy.New(pool, tenancy.Config{}, tenancy.WithHooks(tc.hooks))
			if _, err := db.Scope(ctx, tx); err == nil {
				t.Fatalf("Scope with %s hook returned nil, want error", tc.name)
			}
			if len(tx.statements) != 0 {
				t.Fatalf("Scope with %s hook touched tx: %v", tc.name, tx.statements)
			}
		})
	}

	t.Run("Done hook allowed and not called", func(t *testing.T) {
		called := false
		tx := &scopeSpyTx{}
		db := tenancy.New(pool, tenancy.Config{}, tenancy.WithHooks(tenancy.Hooks{
			Done: func(context.Context, tenancy.Scope, error) { called = true },
		}))
		if _, err := db.Scope(ctx, tx); err != nil {
			t.Fatalf("Scope with Done hook failed: %v", err)
		}
		if called {
			t.Fatal("Hooks.Done must not run for Scope")
		}
	})

	t.Run("nested Scope refused", func(t *testing.T) {
		raw := &scopeSpyTx{}
		db := tenancy.New(pool, tenancy.Config{})
		first, err := db.Scope(ctx, raw)
		if err != nil {
			t.Fatalf("first Scope failed: %v", err)
		}
		if _, err := db.Scope(tenancy.WithTenant(t.Context(), "globex"), first); err == nil {
			t.Fatal("second Scope on tenancy.Tx returned nil, want error")
		}
		if len(raw.statements) != 1 {
			t.Fatalf("nested Scope sent %d statements, want only the first 1", len(raw.statements))
		}
	})
}
