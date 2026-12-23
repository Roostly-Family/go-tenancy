package tenancy_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Roostly-Family/go-tenancy"
)

// TestTenantQueryUsesIndexCond proves on a skewed dataset (small tenant vs
// large tenant) that the reference policy compiles to an Index Cond on
// widgets_tenant_idx rather than a post-scan Filter containing current_setting.
func TestTenantQueryUsesIndexCond(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	small, large := uniqueTenant(t, "plan-small"), uniqueTenant(t, "plan-large")

	if err := db.Tx(tenancy.WithTenant(ctx, small), func(tx tenancy.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO widgets (tenant_id, name) SELECT $1, 's' || g FROM generate_series(1, 5) g`, string(small))
		return err
	}); err != nil {
		t.Fatalf("seed small tenant: %v", err)
	}
	if err := db.Tx(tenancy.WithTenant(ctx, large), func(tx tenancy.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO widgets (tenant_id, name) SELECT $1, 'l' || g FROM generate_series(1, 5000) g`, string(large))
		return err
	}); err != nil {
		t.Fatalf("seed large tenant: %v", err)
	}
	if _, err := superPool.Exec(ctx, `ANALYZE widgets`); err != nil {
		t.Fatalf("ANALYZE widgets: %v", err)
	}

	var planJSON []byte
	if err := db.Tx(tenancy.WithTenant(ctx, small), func(tx tenancy.Tx) error {
		return tx.QueryRow(ctx, `EXPLAIN (FORMAT JSON) SELECT id, name FROM widgets WHERE tenant_id = $1 ORDER BY id LIMIT 20`, string(small)).Scan(&planJSON)
	}); err != nil {
		t.Fatalf("EXPLAIN: %v", err)
	}

	var decoded []struct {
		Plan map[string]any `json:"Plan"`
	}
	if err := json.Unmarshal(planJSON, &decoded); err != nil || len(decoded) == 0 {
		t.Fatalf("decode EXPLAIN JSON (%v): %s", err, planJSON)
	}

	var usedIndex, sawIndexCond, badFilter bool
	var walk func(node map[string]any)
	walk = func(node map[string]any) {
		if idx, _ := node["Index Name"].(string); idx == "widgets_tenant_idx" {
			usedIndex = true
		}
		if cond, _ := node["Index Cond"].(string); strings.Contains(cond, "tenant_id") {
			sawIndexCond = true
		}
		if filt, _ := node["Filter"].(string); strings.Contains(filt, "current_setting") {
			badFilter = true
		}
		if plans, ok := node["Plans"].([]any); ok {
			for _, p := range plans {
				if m, ok := p.(map[string]any); ok {
					walk(m)
				}
			}
		}
	}
	walk(decoded[0].Plan)

	if !usedIndex || !sawIndexCond {
		t.Fatalf("expected Index Cond on widgets_tenant_idx, got plan:\n%s", planJSON)
	}
	if badFilter {
		t.Fatalf("unexpected post-scan Filter containing current_setting in plan:\n%s", planJSON)
	}
}

// BenchmarkAlternatingRoleQuery alternates a shared query between tenant
// and central roles so replanning cost under CVE-2024-10976 fixes is
// measurable with benchstat.
func BenchmarkAlternatingRoleQuery(b *testing.B) {
	bdb, _ := benchDB(b)
	ctx := context.Background()
	tctx := tenancy.WithTenant(ctx, benchTenant)
	const q = `SELECT count(*) FROM widgets`
	for b.Loop() {
		var n int64
		if err := bdb.Tx(tctx, func(tx tenancy.Tx) error { return tx.QueryRow(ctx, q).Scan(&n) }); err != nil {
			b.Fatal(err)
		}
		if err := bdb.Central(ctx, func(tx pgx.Tx) error { return tx.QueryRow(ctx, q).Scan(&n) }); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkTxGuard measures a no-op WithTenantGuard against BenchmarkTxEmpty.
func BenchmarkTxGuard(b *testing.B) {
	_, pool := benchDB(b)
	guarded := tenancy.New(pool, tenancy.Config{}, tenancy.WithTenantGuard(func(context.Context, tenancy.TenantID) error {
		return nil
	}))
	ctx := context.Background()
	tctx := tenancy.WithTenant(ctx, benchTenant)
	for b.Loop() {
		if err := guarded.Tx(tctx, func(tx tenancy.Tx) error { return nil }); err != nil {
			b.Fatal(err)
		}
	}
}
