package tenancy_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Roostly-Family/go-tenancy"
)

const benchTenant = "bench-tenant"

// benchDB returns a warmed DB on its own pool. Connections are established
// up front so the benchmarks measure transactions, not handshakes.
func benchDB(b *testing.B) (*tenancy.DB, *pgxpool.Pool) {
	b.Helper()
	if !dbAvailable {
		b.Skip("no test database available: set TEST_DATABASE_URL or start Docker")
	}
	cfg, err := pgxpool.ParseConfig(appDSN)
	if err != nil {
		b.Fatalf("parse app DSN: %v", err)
	}
	cfg.MinConns = 4
	cfg.MaxConns = 8
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		b.Fatalf("connect pool: %v", err)
	}
	b.Cleanup(pool.Close)

	db := tenancy.New(pool, tenancy.Config{})
	tctx := tenancy.WithTenant(context.Background(), "bench-warm")
	if err := db.Tx(tctx, func(tx tenancy.Tx) error { return nil }); err != nil {
		b.Fatalf("warm transaction: %v", err)
	}
	return db, pool
}

// BenchmarkTxEmpty is the floor of tenant work: begin, switch role, set
// the tenant, commit — no user statement.
func BenchmarkTxEmpty(b *testing.B) {
	db, _ := benchDB(b)
	ctx := context.Background()
	tctx := tenancy.WithTenant(ctx, benchTenant)
	for b.Loop() {
		if err := db.Tx(tctx, func(tx tenancy.Tx) error { return nil }); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkTxEmptyCombinedScope hand-rolls the same single-statement scope
// DB.applyScope now uses. The gap to BenchmarkTxEmpty is the library's own
// overhead per transaction — it should hover near zero — and the benchmark
// stays as the control for any future change to the scope statements.
func BenchmarkTxEmptyCombinedScope(b *testing.B) {
	_, pool := benchDB(b)
	ctx := context.Background()
	for b.Loop() {
		tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			b.Fatal(err)
		}
		if _, err := tx.Exec(ctx,
			`SELECT set_config('role', $1, true), set_config($2, $3, true)`,
			"tenant_app", "app.tenant_id", benchTenant); err != nil {
			_ = tx.Rollback(ctx)
			b.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

// benchSeek is the statement used by the query benchmarks: a real index
// plan over the tenant index that matches nothing but always returns one
// row, so its cost is independent of how many rows the insert benchmarks
// accumulated.
const benchSeek = `SELECT count(*) FROM widgets WHERE tenant_id = $1 AND id = $2`

// BenchmarkTxQuery is the shape of a small read: full scope plus one
// indexed statement inside the transaction.
func BenchmarkTxQuery(b *testing.B) {
	db, _ := benchDB(b)
	ctx := context.Background()
	tctx := tenancy.WithTenant(ctx, benchTenant)
	for b.Loop() {
		var n int64
		err := db.Tx(tctx, func(tx tenancy.Tx) error {
			return tx.QueryRow(ctx, benchSeek, benchTenant, 0).Scan(&n)
		})
		if err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkRawTxQuery is BenchmarkTxQuery without the scope statements:
// the difference is the total cost of the tenancy machinery (one scope
// round trip plus any plan-cache effects of switching roles every
// transaction).
func BenchmarkRawTxQuery(b *testing.B) {
	_, pool := benchDB(b)
	ctx := context.Background()
	for b.Loop() {
		tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			b.Fatal(err)
		}
		var n int64
		if err := tx.QueryRow(ctx, benchSeek, benchTenant, 0).Scan(&n); err != nil {
			_ = tx.Rollback(ctx)
			b.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTxInsert(b *testing.B) {
	db, _ := benchDB(b)
	ctx := context.Background()
	tctx := tenancy.WithTenant(ctx, benchTenant)
	for b.Loop() {
		err := db.Tx(tctx, func(tx tenancy.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO widgets (tenant_id, name) VALUES ($1, 'bench')`, benchTenant)
			return err
		})
		if err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkCentralQuery measures the central path: the role switch with no
// tenant setting, plus one statement.
func BenchmarkCentralQuery(b *testing.B) {
	db, _ := benchDB(b)
	ctx := context.Background()
	for b.Loop() {
		var n int64
		err := db.Central(ctx, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, benchSeek, benchTenant, 0).Scan(&n)
		})
		if err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkPoolDirectQuery is the baseline: one statement straight off the
// pool with no transaction and no scope. The gap between this and
// BenchmarkTxQuery is the price of a tenanted unit of work.
func BenchmarkPoolDirectQuery(b *testing.B) {
	_, pool := benchDB(b)
	ctx := context.Background()
	for b.Loop() {
		var n int64
		if err := pool.QueryRow(ctx, benchSeek, benchTenant, 0).Scan(&n); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkParallelTenants drives concurrent tenants against the shared
// pool: representative load for throughput, and a soak test that never
// observes another tenant's rows (the correctness side is asserted by the
// leak tests; this measures what that safety costs under contention).
func BenchmarkParallelTenants(b *testing.B) {
	db, _ := benchDB(b)
	var seq atomic.Int64
	b.RunParallel(func(pb *testing.PB) {
		ten := tenancy.TenantID(benchTenant)
		if seq.Add(1)%2 == 0 {
			ten = benchTenant + "-b"
		}
		ctx := context.Background()
		tctx := tenancy.WithTenant(ctx, ten)
		for pb.Next() {
			if err := db.Tx(tctx, func(tx tenancy.Tx) error {
				_, err := tx.Exec(ctx, `INSERT INTO widgets (tenant_id, name) VALUES ($1, 'bench')`, string(ten))
				return err
			}); err != nil {
				b.Error(err)
				return
			}
		}
	})
}
