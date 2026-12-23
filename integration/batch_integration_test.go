package tenancy_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Roostly-Family/go-tenancy"
)

// singleConnDB is a DB on a pool of one connection of the harness login,
// so a test can look at the connection a batch has just used. The pool's
// round trips are counted: batches and statements sent outside one.
func singleConnDB(t *testing.T, opts ...tenancy.Option) (*tenancy.DB, *pgxpool.Pool, *roundTrips) {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(appDSN)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	rt := &roundTrips{}
	cfg.ConnConfig.Tracer = rt
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return tenancy.New(pool, tenancy.Config{}, opts...), pool, rt
}

// roundTrips counts what a connection sends: each batch once, and each
// query sent on its own.
type roundTrips struct{ batches, queries atomic.Int64 }

func (r *roundTrips) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	r.queries.Add(1)
	return ctx
}
func (*roundTrips) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
func (r *roundTrips) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	r.batches.Add(1)
	return ctx
}
func (*roundTrips) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}
func (*roundTrips) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData)     {}

// scopeOf reads the role and tenant setting the next statement runs with.
const scopeOf = `SELECT current_user, COALESCE(current_setting('app.tenant_id', true), '')`

func TestBatchRunsInTheTenantScope(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
	insertWidget(ctx, t, a, "a1")
	insertWidget(ctx, t, b, "b1")
	tdb, _, rt := singleConnDB(t)

	var user, tenant string
	var own, other int64
	batch := &pgx.Batch{}
	batch.Queue(scopeOf).QueryRow(func(row pgx.Row) error { return row.Scan(&user, &tenant) })
	batch.Queue(`SELECT count(*) FROM widgets`).QueryRow(func(row pgx.Row) error { return row.Scan(&own) })
	batch.Queue(`SELECT count(*) FROM widgets WHERE tenant_id = $1`, string(b)).QueryRow(func(row pgx.Row) error { return row.Scan(&other) })
	if err := tdb.Batch(tenancy.WithTenant(ctx, a), batch).Close(); err != nil {
		t.Fatalf("Batch: %v", err)
	}
	if user != "tenant_app" || tenant != string(a) {
		t.Fatalf("the batch ran as %q for tenant %q, want tenant_app for %q", user, tenant, a)
	}
	if own != 1 || other != 0 {
		t.Fatalf("tenant a counted %d of its own widgets and %d of b's, want 1 and 0", own, other)
	}
	if n, q := rt.batches.Load(), rt.queries.Load(); n != 1 || q != 0 {
		t.Fatalf("the batch took %d batches and %d lone queries, want one round trip", n, q)
	}
}

func TestBatchScopeEndsWithTheBatch(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	tdb, pool, _ := singleConnDB(t)

	if err := tdb.Batch(tenancy.WithTenant(ctx, uniqueTenant(t, "a")), &pgx.Batch{}).Close(); err != nil {
		t.Fatalf("Batch: %v", err)
	}
	var user, tenant string
	if err := pool.QueryRow(ctx, scopeOf).Scan(&user, &tenant); err != nil {
		t.Fatal(err)
	}
	if user != loginRole || tenant != "" {
		t.Fatalf("after the batch its connection runs as %q with tenant %q, want the bare login and none", user, tenant)
	}
}

func TestBatchCommitsWritesAndRollsBackOnFailure(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	a := uniqueTenant(t, "a")
	tdb, pool, _ := singleConnDB(t)
	tctx := tenancy.WithTenant(ctx, a)

	ok := &pgx.Batch{}
	ok.Queue(`INSERT INTO widgets (tenant_id, name) VALUES ($1, 'kept')`, string(a))
	if err := tdb.Batch(tctx, ok).Close(); err != nil {
		t.Fatalf("Batch: %v", err)
	}
	failing := &pgx.Batch{}
	failing.Queue(`INSERT INTO widgets (tenant_id, name) VALUES ($1, 'lost')`, string(a))
	failing.Queue(`SELECT 1/0`)
	if err := tdb.Batch(tctx, failing).Close(); err == nil {
		t.Fatal("a batch with a failing statement closed without an error")
	}
	if got := centralCount(ctx, t, a); got != 1 {
		t.Fatalf("tenant has %d widgets, want 1: the first batch commits, the failed one leaves nothing", got)
	}

	// The failed batch left its connection idle and unscoped.
	var user, tenant string
	if err := pool.QueryRow(ctx, scopeOf).Scan(&user, &tenant); err != nil {
		t.Fatal(err)
	}
	if user != loginRole || tenant != "" {
		t.Fatalf("after a failed batch its connection runs as %q with tenant %q", user, tenant)
	}
}

func TestBatchRefusesACrossTenantInsert(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
	batch := &pgx.Batch{}
	batch.Queue(`INSERT INTO widgets (tenant_id, name) VALUES ($1, 'stolen')`, string(b))
	requirePermissionDenied(t, db.Batch(tenancy.WithTenant(ctx, a), batch).Close(), "cross-tenant insert in a batch")
}

func TestBatchResultsReadInOrder(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	a := uniqueTenant(t, "a")
	insertWidget(ctx, t, a, "a1")

	batch := &pgx.Batch{}
	batch.Queue(`SELECT count(*) FROM widgets`)
	batch.Queue(`SELECT current_setting('app.tenant_id')`)
	br := db.Batch(tenancy.WithTenant(ctx, a), batch)
	var n int64
	var tenant string
	if err := br.QueryRow().Scan(&n); err != nil {
		t.Fatal(err)
	}
	if err := br.QueryRow().Scan(&tenant); err != nil {
		t.Fatal(err)
	}
	if err := br.Close(); err != nil {
		t.Fatal(err)
	}
	if n != 1 || tenant != string(a) {
		t.Fatalf("read %d widgets for tenant %q, want 1 for %q: the first result is the caller's first query", n, tenant, a)
	}
}

func TestCentralBatchSeesEveryTenant(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
	insertWidget(ctx, t, a, "a1")
	insertWidget(ctx, t, b, "b1")

	var user string
	var n int64
	batch := &pgx.Batch{}
	batch.Queue(`SELECT current_user`).QueryRow(func(row pgx.Row) error { return row.Scan(&user) })
	batch.Queue(`SELECT count(*) FROM widgets WHERE tenant_id IN ($1, $2)`, string(a), string(b)).
		QueryRow(func(row pgx.Row) error { return row.Scan(&n) })
	if err := db.CentralBatch(ctx, batch).Close(); err != nil {
		t.Fatalf("CentralBatch: %v", err)
	}
	if user != "tenant_admin" || n != 2 {
		t.Fatalf("CentralBatch ran as %q and saw %d widgets, want tenant_admin and 2", user, n)
	}
}

func TestCentralBatchOnTheCentralPool(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	cdb := tenancy.New(appPool, tenancy.Config{}, tenancy.WithCentralPool(centralPool(t)))

	var user string
	batch := &pgx.Batch{}
	batch.Queue(`SELECT current_user`).QueryRow(func(row pgx.Row) error { return row.Scan(&user) })
	if err := cdb.CentralBatch(ctx, batch).Close(); err != nil {
		t.Fatalf("CentralBatch: %v", err)
	}
	if user != centralLogin {
		t.Fatalf("CentralBatch ran as %q, want the central pool's login %q", user, centralLogin)
	}
}

func TestBatchCarriesSettingsAndCallsDone(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	var calls atomic.Int64
	var scope tenancy.Scope
	tdb, _, _ := singleConnDB(t,
		tenancy.WithSettings(func(context.Context) []tenancy.Setting {
			return []tenancy.Setting{{Name: "app.user_id", Value: "u1"}}
		}),
		tenancy.WithHooks(tenancy.Hooks{Done: func(_ context.Context, s tenancy.Scope, err error) {
			calls.Add(1)
			scope = s
			if err != nil {
				t.Errorf("Done got %v", err)
			}
		}}))

	a := uniqueTenant(t, "a")
	var user string
	batch := &pgx.Batch{}
	batch.Queue(`SELECT current_setting('app.user_id')`).QueryRow(func(row pgx.Row) error { return row.Scan(&user) })
	br := tdb.Batch(tenancy.WithTenant(ctx, a), batch)
	if err := br.Close(); err != nil {
		t.Fatal(err)
	}
	_ = br.Close()
	if user != "u1" {
		t.Fatalf("app.user_id = %q in the batch, want u1", user)
	}
	if calls.Load() != 1 || scope.Tenant != a || scope.Role != "tenant_app" {
		t.Fatalf("Done ran %d times with %+v, want once for tenant %q", calls.Load(), scope, a)
	}
}

func TestBatchRefusals(t *testing.T) {
	ctx := t.Context()
	plain := tenancy.New(bombPool{}, tenancy.Config{})
	tctx := tenancy.WithTenant(ctx, "a")

	if err := plain.Batch(ctx, &pgx.Batch{}).Close(); !errors.Is(err, tenancy.ErrNoTenant) {
		t.Errorf("Batch without a tenant: %v, want ErrNoTenant", err)
	}

	if err := plain.ReadOnlyBatch(ctx, &pgx.Batch{}).Close(); !errors.Is(err, tenancy.ErrNoTenant) {
		t.Errorf("ReadOnlyBatch without a tenant: %v, want ErrNoTenant", err)
	}

	begun := &pgx.Batch{}
	begun.BeginTx(pgx.TxOptions{})
	if err := plain.Batch(tctx, begun).Close(); err == nil || errors.Is(err, errBomb) {
		t.Errorf("a batch that begins its own transaction: %v, want a refusal before the database", err)
	}

	var done atomic.Int64
	hooked := tenancy.New(bombPool{}, tenancy.Config{}, tenancy.WithHooks(tenancy.Hooks{
		AfterBegin: func(context.Context, pgx.Tx, tenancy.Scope) error { return nil },
		Done:       func(context.Context, tenancy.Scope, error) { done.Add(1) },
	}))
	if err := hooked.CentralBatch(ctx, &pgx.Batch{}).Close(); err == nil || errors.Is(err, errBomb) {
		t.Errorf("a batch on a DB with AfterBegin: %v, want a refusal before the database", err)
	}
	if done.Load() != 1 {
		t.Errorf("Done ran %d times for a refused batch, want 1", done.Load())
	}
}
