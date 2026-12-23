package tenancy_test

import (
	"context"
	"fmt"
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
	requireDB(b)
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

// benchRawPool is a pool for the baselines that run without the package:
// the owner of the schema, sized like benchDB's. The login is NOINHERIT and
// reaches no table outside a transaction the package scoped, so a baseline
// on its pool measures a refusal; on this one it measures the query, with
// no policy in the way.
func benchRawPool(b *testing.B) *pgxpool.Pool {
	b.Helper()
	requireDB(b)
	cfg, err := pgxpool.ParseConfig(superDSN)
	if err != nil {
		b.Fatalf("parse super DSN: %v", err)
	}
	cfg.MinConns = 4
	cfg.MaxConns = 8
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		b.Fatalf("connect pool: %v", err)
	}
	b.Cleanup(pool.Close)
	if _, err := pool.Exec(context.Background(), `SELECT 1`); err != nil {
		b.Fatalf("warm the pool: %v", err)
	}
	return pool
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

// queueScope queues the scope statement DB.beginScoped sends: the role
// switch and the tenant setting as one query with bind parameters.
func queueScope(batch *pgx.Batch) {
	batch.Queue(`SELECT set_config('role', $1, true), set_config($2, $3, true)`,
		"tenant_app", "app.tenant_id", benchTenant)
}

// failBatch reports a hand-rolled transaction whose batch failed.
func failBatch(b *testing.B, ctx context.Context, br pgx.BatchResults, tx pgx.Tx, err error) {
	b.Helper()
	_ = br.Close()
	_ = tx.Rollback(ctx)
	b.Fatal(err)
}

// BenchmarkTxEmptyCombinedScope hand-rolls the begin DB.beginScoped uses:
// BEGIN and the single-statement scope as two queries of one batch, then
// commit. The gap to BenchmarkTxEmpty is the library's own overhead per
// transaction — it should hover near zero — and the benchmark stays as the
// control for any future change to the begin or the scope statements.
func BenchmarkTxEmptyCombinedScope(b *testing.B) {
	_, pool := benchDB(b)
	ctx := context.Background()
	for b.Loop() {
		batch := &pgx.Batch{}
		batch.BeginTx(pgx.TxOptions{})
		queueScope(batch)

		br := pool.SendBatch(ctx, batch)
		tx := br.Tx()
		if _, err := br.Exec(); err != nil {
			failBatch(b, ctx, br, tx, err)
		}
		if _, err := br.Exec(); err != nil {
			failBatch(b, ctx, br, tx, err)
		}
		if err := br.Close(); err != nil {
			failBatch(b, ctx, br, tx, err)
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

// BenchmarkRawTxQuery is BenchmarkTxQuery without the scope statement:
// the difference is the total cost of the tenancy machinery (the scope —
// which shares BEGIN's round trip — plus any plan-cache effects of
// switching roles every transaction).
func BenchmarkRawTxQuery(b *testing.B) {
	pool := benchRawPool(b)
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
	pool := benchRawPool(b)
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

// BenchmarkTxQueries measures how the fixed scope overhead amortizes: the
// same transaction holding 1, 10, then 50 identical reads. The gap between
// the per-query costs is what batching reads into one unit of work saves.
func BenchmarkTxQueries(b *testing.B) {
	db, _ := benchDB(b)
	ctx := context.Background()
	tctx := tenancy.WithTenant(ctx, benchTenant)

	for _, n := range []int{1, 10, 50} {
		b.Run(fmt.Sprintf("n=%d", n), func(b *testing.B) {
			for b.Loop() {
				err := db.Tx(tctx, func(tx tenancy.Tx) error {
					var count int64
					for range n {
						if err := tx.QueryRow(ctx, benchSeek, benchTenant, 0).Scan(&count); err != nil {
							return err
						}
					}
					return nil
				})
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkTxQueriesStickyRole is the control for switching roles every
// transaction: it pins every pool connection to the tenant role for its
// session, so the scope statement's set_config('role', ...) changes
// nothing, and the transactions differ from BenchmarkTxQueries in that
// alone.
//
// The control was built to price plan invalidation, and there is none
// here to price. Postgres compares a cached plan's role with the role
// executing it — in plancache.c (REL_17_STABLE) a plan is revalidated
// when plansource->rewriteRoleId differs from GetUserId() (line 637) and
// redone when plan->planRoleId does (line 849) — and nothing is keyed to
// the role having changed in between. A statement planned under
// tenant_app and run again under tenant_app in a later transaction keeps
// its plan, though the connection returned to the login role after the
// first. Only a statement that runs under both the tenant and the
// central role is redone.
//
// Measured: indistinguishable from BenchmarkTxQueries/n=50 — the cost of
// the per-transaction role switch is effectively zero, and no
// optimization is warranted. The control stays so the claim can be
// re-verified against future Postgres releases.
func BenchmarkTxQueriesStickyRole(b *testing.B) {
	db, pool := benchDB(b)
	pinPoolRole(b, pool, "tenant_app")
	ctx := context.Background()
	tctx := tenancy.WithTenant(ctx, benchTenant)

	for b.Loop() {
		err := db.Tx(tctx, func(tx tenancy.Tx) error {
			var count int64
			for range 50 {
				if err := tx.QueryRow(ctx, benchSeek, benchTenant, 0).Scan(&count); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			b.Fatal(err)
		}
	}
}

// pinPoolRole sets a session-level role on every connection in the pool,
// so later transaction-local set_config('role', ...) statements with the
// same value change nothing.
func pinPoolRole(b *testing.B, pool *pgxpool.Pool, role string) {
	b.Helper()
	ctx := context.Background()
	var conns []*pgxpool.Conn
	for pool.Stat().TotalConns() < pool.Config().MaxConns {
		c, err := pool.Acquire(ctx)
		if err != nil {
			b.Fatalf("pin role: acquire: %v", err)
		}
		if _, err := c.Exec(ctx, "SET ROLE "+pgx.Identifier{role}.Sanitize()); err != nil {
			c.Release()
			b.Fatalf("pin role: %v", err)
		}
		conns = append(conns, c)
	}
	for _, c := range conns {
		c.Release()
	}
}

// BenchmarkTxQueryFloor is the fewest round trips a single-statement
// transaction can take with pgx: begin, scope and the query in one batch
// (pgx.Batch.BeginTx), then commit — two, where BenchmarkTxQuery takes
// three. It is hand-rolled against the pool: DB cannot offer it without
// deferring the begin until fn's first statement. The benchmark stays to
// keep that remaining gap measured.
func BenchmarkTxQueryFloor(b *testing.B) {
	_, pool := benchDB(b)
	ctx := context.Background()
	for b.Loop() {
		batch := &pgx.Batch{}
		batch.BeginTx(pgx.TxOptions{})
		queueScope(batch)
		batch.Queue(benchSeek, benchTenant, 0)

		br := pool.SendBatch(ctx, batch)
		tx := br.Tx()
		if _, err := br.Exec(); err != nil {
			failBatch(b, ctx, br, tx, err)
		}
		var sinkA, sinkB string
		if err := br.QueryRow().Scan(&sinkA, &sinkB); err != nil {
			failBatch(b, ctx, br, tx, err)
		}
		var count int64
		if err := br.QueryRow().Scan(&count); err != nil {
			failBatch(b, ctx, br, tx, err)
		}
		if err := br.Close(); err != nil {
			failBatch(b, ctx, br, tx, err)
		}
		if err := tx.Commit(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkTenReads shows the batching win available to applications
// inside one unit of work: ten reads one at a time, versus the same ten
// pipelined through a single SendBatch.
// BenchmarkBatchQuery is the read of BenchmarkTxQuery through DB.Batch:
// the scope and the query in one pipeline, one round trip.
func BenchmarkBatchQuery(b *testing.B) {
	db, _ := benchDB(b)
	ctx := context.Background()
	tctx := tenancy.WithTenant(ctx, benchTenant)
	for b.Loop() {
		var n int64
		batch := &pgx.Batch{}
		batch.Queue(benchSeek, benchTenant, 0).QueryRow(func(row pgx.Row) error { return row.Scan(&n) })
		if err := db.Batch(tctx, batch).Close(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTenReads(b *testing.B) {
	db, _ := benchDB(b)
	ctx := context.Background()
	tctx := tenancy.WithTenant(ctx, benchTenant)

	b.Run("sequenced", func(b *testing.B) {
		for b.Loop() {
			err := db.Tx(tctx, func(tx tenancy.Tx) error {
				var count int64
				for range 10 {
					if err := tx.QueryRow(ctx, benchSeek, benchTenant, 0).Scan(&count); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("batched", func(b *testing.B) {
		for b.Loop() {
			err := db.Tx(tctx, func(tx tenancy.Tx) error {
				batch := &pgx.Batch{}
				for range 10 {
					batch.Queue(benchSeek, benchTenant, 0)
				}
				br := tx.SendBatch(ctx, batch)
				var count int64
				for range 10 {
					if err := br.QueryRow().Scan(&count); err != nil {
						_ = br.Close()
						return err
					}
				}
				return br.Close()
			})
			if err != nil {
				b.Fatal(err)
			}
		}
	})
}
