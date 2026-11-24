package tenancy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The package's Pool interface is satisfied by the real thing.
var _ Pool = (*pgxpool.Pool)(nil)

// fakePool implements Pool. When err is set, BeginTx fails; tests that
// expect BeginTx to never be called set err to a marker error. It records
// the TxOptions of every begin so option passthrough can be asserted.
type fakePool struct {
	tx   *fakeTx
	err  error
	opts []pgx.TxOptions
}

func (p *fakePool) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	p.opts = append(p.opts, opts)
	if p.err != nil {
		return nil, p.err
	}
	return p.tx, nil
}

// fakeTx implements just the pgx.Tx methods the package uses. The embedded
// nil pgx.Tx panics if any other method is called, which fails the test.
type fakeTx struct {
	pgx.Tx

	execSQL    []string
	execArgs   [][]any
	fnErr      error
	commitErr  error
	committed  bool
	rolledBack bool

	// rows scripts QueryRow in call order. Once exhausted, every row
	// fails to scan with errScriptExhausted, so a query the test did not
	// expect fails loudly instead of passing silently.
	rows   []rowResult
	rowSQL []string
}

// errScriptExhausted answers a QueryRow the test did not script.
var errScriptExhausted = errors.New("fakeTx: QueryRow script exhausted")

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
	if len(dest) != len(r.res.values) {
		return fmt.Errorf("fakeRow: Scan into %d destinations, scripted %d values", len(dest), len(r.res.values))
	}
	for i, v := range r.res.values {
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
		default:
			return fmt.Errorf("fakeRow: unsupported destination %T", dest[i])
		}
	}
	return nil
}

func (f *fakeTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	f.execSQL = append(f.execSQL, sql)
	f.execArgs = append(f.execArgs, append([]any(nil), args...))
	return pgconn.CommandTag{}, nil
}

func (f *fakeTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	f.rowSQL = append(f.rowSQL, sql)
	if len(f.rows) == 0 {
		return fakeRow{rowResult{err: errScriptExhausted}}
	}
	res := f.rows[0]
	f.rows = f.rows[1:]
	return fakeRow{res}
}

func (f *fakeTx) Commit(context.Context) error {
	f.committed = true
	return f.commitErr
}

func (f *fakeTx) Rollback(context.Context) error {
	f.rolledBack = true
	return nil
}

func TestTxSetsScopeBeforeFn(t *testing.T) {
	tx := &fakeTx{}
	db := New(&fakePool{tx: tx}, Config{})

	err := db.Tx(WithTenant(context.Background(), "acme"), func(Tx) error { return nil })
	if err != nil {
		t.Fatalf("Tx: %v", err)
	}

	// One statement: the role switch and the tenant setting share a single
	// round trip, and both values are bind parameters.
	if len(tx.execSQL) != 1 {
		t.Fatalf("expected a single scope statement, got %v", tx.execSQL)
	}
	if want := "SELECT set_config('role', $1, true), set_config($2, $3, true)"; tx.execSQL[0] != want {
		t.Fatalf("scope statement = %q, want %q", tx.execSQL[0], want)
	}
	if got := tx.execArgs[0]; len(got) != 3 || got[0] != DefaultTenantRole || got[1] != DefaultSetting || got[2] != "acme" {
		t.Fatalf("scope args = %v, want [tenant_app %s acme]", got, DefaultSetting)
	}
	if !tx.committed {
		t.Fatal("transaction was not committed")
	}
}

func TestTxHonorsConfig(t *testing.T) {
	tx := &fakeTx{}
	db := New(&fakePool{tx: tx}, Config{Setting: "my.tenant", TenantRole: "r1", CentralRole: "r2"})

	err := db.Tx(WithTenant(context.Background(), "acme"), func(Tx) error { return nil })
	if err != nil {
		t.Fatalf("Tx: %v", err)
	}
	if got := tx.execArgs[0]; len(got) != 3 || got[0] != "r1" || got[1] != "my.tenant" || got[2] != "acme" {
		t.Fatalf("Tx scope args = %v, want [r1 my.tenant acme]", got)
	}

	central := &fakeTx{}
	db = New(&fakePool{tx: central}, Config{Setting: "my.tenant", TenantRole: "r1", CentralRole: "r2"})
	if err := db.Central(context.Background(), func(pgx.Tx) error { return nil }); err != nil {
		t.Fatalf("Central: %v", err)
	}
	if want := "SELECT set_config('role', $1, true)"; central.execSQL[0] != want {
		t.Fatalf("Central scope statement = %q, want %q", central.execSQL[0], want)
	}
	if got := central.execArgs[0]; len(got) != 1 || got[0] != "r2" {
		t.Fatalf("Central scope args = %v, want [r2]", got)
	}
}

func TestTxFnErrorRollsBack(t *testing.T) {
	tx := &fakeTx{fnErr: errors.New("boom")}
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

func TestTxBeginErrorPropagates(t *testing.T) {
	sentinel := errors.New("pool exhausted")
	db := New(&fakePool{err: sentinel}, Config{})

	err := db.Tx(WithTenant(context.Background(), "acme"), func(Tx) error { return nil })
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected wrapped begin error, got %v", err)
	}
}

func TestTxMissingTenantNeverTouchesDatabase(t *testing.T) {
	// BeginTx is rigged to fail: if the missing-tenant check ever lets a
	// query through, this test fails with the pool error instead of
	// ErrNoTenant.
	db := New(&fakePool{err: errors.New("database was touched")}, Config{})

	err := db.Tx(context.Background(), func(Tx) error { return nil })
	if !errors.Is(err, ErrNoTenant) {
		t.Fatalf("got %v, want ErrNoTenant and no database access", err)
	}
}

func TestCentralSetsRoleWithoutTenant(t *testing.T) {
	tx := &fakeTx{}
	db := New(&fakePool{tx: tx}, Config{})

	var got pgx.Tx
	err := db.Central(context.Background(), func(pgx.Tx) error { got = tx; return nil })
	if err != nil {
		t.Fatalf("Central: %v", err)
	}
	if got == nil {
		t.Fatal("Central callback did not receive the transaction")
	}
	if len(tx.execSQL) != 1 {
		t.Fatalf("Central must set only the role, got statements %v", tx.execSQL)
	}
	if want := "SELECT set_config('role', $1, true)"; tx.execSQL[0] != want {
		t.Fatalf("Central scope statement = %q, want %q", tx.execSQL[0], want)
	}
	if got := tx.execArgs[0]; len(got) != 1 || got[0] != DefaultCentralRole {
		t.Fatalf("Central scope args = %v, want [tenant_admin]", got)
	}
	if !tx.committed {
		t.Fatal("Central transaction was not committed")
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
	tx := &fakeTx{}
	db := New(&fakePool{tx: tx}, Config{})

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
	tx := &fakeTx{}
	db := New(&fakePool{tx: tx}, Config{})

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
