package tenancy_test

import (
	"context"
	"testing"

	"github.com/Roostly-Family/go-tenancy"
)

// BenchmarkScope is the price of scoping a transaction the caller began:
// BEGIN, then Scope as a round trip of its own, then COMMIT — three round
// trips, where Tx sends the scope with the BEGIN and takes two.
//
// Empty is the floor of that shape, with no user statement, and stands
// against TxEmpty. Query adds the one indexed read TxQuery runs, so the
// gap between the two benchmarks is the round trip the batched begin saves.
// Query against RawTxQuery is the same claim from the other side: both
// begin and commit a bare transaction around one read, and only this one
// scopes it in between.
func BenchmarkScope(b *testing.B) {
	db, pool := benchDB(b)
	ctx := context.Background()
	tctx := tenancy.WithTenant(ctx, benchTenant)

	// beginAndScope begins a transaction on the pool and scopes it: the two
	// round trips a caller of Scope spends before its own work starts.
	beginAndScope := func(b *testing.B) tenancy.Tx {
		b.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			b.Fatal(err)
		}
		stx, err := db.Scope(tctx, tx)
		if err != nil {
			_ = tx.Rollback(ctx)
			b.Fatal(err)
		}
		return stx
	}

	b.Run("Empty", func(b *testing.B) {
		for b.Loop() {
			stx := beginAndScope(b)
			if err := stx.Commit(ctx); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("Query", func(b *testing.B) {
		for b.Loop() {
			stx := beginAndScope(b)
			var n int64
			if err := stx.QueryRow(ctx, benchSeek, benchTenant, 0).Scan(&n); err != nil {
				_ = stx.Rollback(ctx)
				b.Fatal(err)
			}
			if err := stx.Commit(ctx); err != nil {
				b.Fatal(err)
			}
		}
	})
}
