//lint:file-ignore U1000 README snippets are compiled and matched verbatim, not called.
package tenancy_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Roostly-Family/go-tenancy"
	"github.com/Roostly-Family/go-tenancy/tenancytest"
)

func snippetHarness(t *testing.T) {
	h := tenancytest.New(t) // real Postgres, reference roles, fresh database
	migrate(t, h.Super)     // your tables + policies, once
	// h embeds the *tenancy.DB: h.Tx, h.Central and h.VerifyAll work as in
	// production. h.Super owns the schema; h.Pool is the login's pool.
}

func snippetRollback(t *testing.T, h *tenancytest.DB) {
	db := h.Rollback(t) // nothing this test writes persists
	err := db.Tx(tenancy.WithTenant(t.Context(), "acme"), func(tx tenancy.Tx) error {
		_, err := tx.Exec(t.Context(), `INSERT INTO invoices (tenant_id, number) VALUES ('acme', 'A-1')`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func newHarness(t *testing.T) *tenancytest.DB {
	return tenancytest.NewFromTemplate(t, tenancytest.Template{
		Name: "myapp " + migrationsHash, // a new name builds a new template
		Build: func(ctx context.Context, d *tenancytest.DB) error {
			return applyMigrations(ctx, d.Super)
		},
	}, tenancy.Config{})
}

func snippetAssertIsolated(t *testing.T, h *tenancytest.DB) {
	tenancytest.AssertIsolated(t, h, "invoices", "acme", "globex", map[string]any{
		"customer_id": 7,
		"number":      "INV-001",
	})
}

func migrate(testing.TB, *pgxpool.Pool)                    {}
func applyMigrations(context.Context, *pgxpool.Pool) error { return nil }

const migrationsHash = ""
