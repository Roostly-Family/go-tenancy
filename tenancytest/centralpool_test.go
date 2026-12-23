package tenancytest_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Roostly-Family/go-tenancy"
	"github.com/Roostly-Family/go-tenancy/tenancytest"
)

func TestNewWithCentralPoolAndVerifyAll(t *testing.T) {
	h := tenancytest.NewWithCentralPool(t, tenancy.Config{})
	h.ExecSuper(t,
		`CREATE TABLE cp_widgets (
			id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			tenant_id text NOT NULL,
			name text NOT NULL
		)`,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON cp_widgets TO `+tenancy.DefaultTenantRole,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON cp_widgets TO `+tenancytest.CentralLogin,
		`ALTER TABLE cp_widgets ENABLE ROW LEVEL SECURITY`,
		`ALTER TABLE cp_widgets FORCE ROW LEVEL SECURITY`,
		`CREATE POLICY tenant_iso ON cp_widgets TO `+tenancy.DefaultTenantRole+`
			USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
			WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))`,
		`CREATE POLICY bare_deny ON cp_widgets AS RESTRICTIVE TO `+tenancytest.Login+` USING (false) WITH CHECK (false)`,
	)

	ctx := context.Background()
	if err := h.Central(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO cp_widgets (tenant_id, name) VALUES ('a', 'one'), ('b', 'two')`)
		return err
	}); err != nil {
		t.Fatalf("Central insert: %v", err)
	}

	var seen int64
	if err := h.Tx(tenancy.WithTenant(ctx, "a"), func(tx tenancy.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM cp_widgets`).Scan(&seen)
	}); err != nil || seen != 1 {
		t.Fatalf("tenant a saw %d rows (err %v), want 1", seen, err)
	}

	if err := h.VerifyAll(ctx, tenancy.VerifyOptions{Schemas: []string{"public"}}); err != nil {
		t.Fatalf("VerifyAll on NewWithCentralPool harness failed:\n%v", err)
	}
}
