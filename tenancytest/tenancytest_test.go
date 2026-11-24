package tenancytest_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Roostly-Family/go-tenancy"
	"github.com/Roostly-Family/go-tenancy/tenancytest"
)

// itemsMigration is the reference-schema migration an application would
// run through Super: one tenant table with RLS, the per-role policies, and
// the restrictive bare-login deny.
var itemsMigration = []string{
	`CREATE TABLE items (
		id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		tenant_id text NOT NULL,
		name text NOT NULL
	)`,
	`CREATE INDEX items_tenant_idx ON items (tenant_id, id)`,
	`GRANT SELECT, INSERT, UPDATE, DELETE ON items TO tenant_app`,
	`GRANT SELECT ON items TO tenant_admin`,
	`ALTER TABLE items ENABLE ROW LEVEL SECURITY`,
	`ALTER TABLE items FORCE ROW LEVEL SECURITY`,
	`CREATE POLICY tenant_isolation ON items TO tenant_app
		USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
		WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))`,
	`CREATE POLICY central_access ON items TO tenant_admin USING (true)`,
	`CREATE POLICY bare_login_deny ON items AS RESTRICTIVE TO app_user USING (false)`,
}

func migrateItems(tb testing.TB, h *tenancytest.DB) {
	tb.Helper()
	for _, stmt := range itemsMigration {
		if _, err := h.Super.Exec(context.Background(), stmt); err != nil {
			tb.Fatalf("migration %.40q...: %v", stmt, err)
		}
	}
}

func TestNewProvidesWorkingHarness(t *testing.T) {
	h := tenancytest.New(t)
	migrateItems(t, h)
	ctx := context.Background()

	// The harness's schema passes the package's own startup check.
	if err := h.Verify(ctx, "items"); err != nil {
		t.Fatalf("Verify on the migrated schema: %v", err)
	}

	// Tenant writes are isolated by real RLS.
	ten := tenancy.TenantID("acme")
	if err := h.Tx(tenancy.WithTenant(ctx, ten), func(tx tenancy.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO items (tenant_id, name) VALUES ($1, 'wrench')`, string(ten))
		return err
	}); err != nil {
		t.Fatalf("tenant insert: %v", err)
	}

	var n int64
	if err := h.Tx(tenancy.WithTenant(ctx, "globex"), func(tx tenancy.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM items`).Scan(&n)
	}); err != nil || n != 0 {
		t.Fatalf("another tenant sees %d items (err %v), want 0", n, err)
	}

	if err := h.Central(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM items`).Scan(&n)
	}); err != nil || n != 1 {
		t.Fatalf("central sees %d items (err %v), want 1", n, err)
	}
}

func TestRollbackIsolatesWrites(t *testing.T) {
	h := tenancytest.New(t)
	migrateItems(t, h)

	t.Run("bubble", func(t *testing.T) {
		db := h.Rollback(t)
		ctx := context.Background()

		if err := db.Tx(tenancy.WithTenant(ctx, "acme"), func(tx tenancy.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO items (tenant_id, name) VALUES ($1, 'wrench')`, "acme")
			return err
		}); err != nil {
			t.Fatalf("insert inside the rollback bubble: %v", err)
		}

		// Writes are visible inside the bubble, under real RLS.
		var n int64
		if err := db.Tx(tenancy.WithTenant(ctx, "acme"), func(tx tenancy.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM items`).Scan(&n)
		}); err != nil || n != 1 {
			t.Fatalf("bubble sees %d items (err %v), want 1", n, err)
		}
		if err := db.Central(ctx, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM items`).Scan(&n)
		}); err != nil || n != 1 {
			t.Fatalf("central inside the bubble sees %d items (err %v), want 1", n, err)
		}
	})

	// The bubble rolled back with the subtest: the outer harness sees
	// nothing. That is the per-test transaction isolation.
	var n int64
	if err := h.Central(context.Background(), func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT count(*) FROM items`).Scan(&n)
	}); err != nil || n != 0 {
		t.Fatalf("after the rollback bubble %d items remain (err %v), want 0", n, err)
	}
}

func TestFreshDatabasePerCall(t *testing.T) {
	h1 := tenancytest.New(t)
	migrateItems(t, h1)

	// A second harness is a fresh database: the first's schema is absent.
	h2 := tenancytest.New(t)
	if err := h2.Tx(tenancy.WithTenant(context.Background(), "acme"), func(tx tenancy.Tx) error {
		var n int64
		return tx.QueryRow(context.Background(), `SELECT count(*) FROM items`).Scan(&n)
	}); err == nil {
		t.Fatal("the second harness must not see the first's schema: every New is a fresh database")
	}
}
