package tenancy_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Roostly-Family/go-tenancy"
)

// TestStaffActsInsideOneTenantWithAudit demonstrates TEN-6: support staff
// enter a single tenant through WithActor + WithTenant + db.Tx (never
// Central), cannot see another tenant's rows, and emit one audit event.
func TestStaffActsInsideOneTenantWithAudit(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	a, b := uniqueTenant(t, "staff-a"), uniqueTenant(t, "staff-b")
	insertWidget(ctx, t, a, "a-doc")
	insertWidget(ctx, t, b, "b-secret")

	type auditEvent struct {
		actor  string
		tenant tenancy.TenantID
	}
	var events []auditEvent
	adb := tenancy.New(appPool, tenancy.Config{}, tenancy.WithHooks(tenancy.Hooks{
		Done: func(ctx context.Context, s tenancy.Scope, err error) {
			if actor, ok := tenancy.ActorFromContext(ctx); ok && err == nil {
				events = append(events, auditEvent{actor: actor, tenant: s.Tenant})
			}
		},
	}))

	staffCtx := tenancy.WithActor(tenancy.WithTenant(ctx, a), "staff-42")
	var names []string
	if err := adb.Tx(staffCtx, func(tx tenancy.Tx) error {
		rows, err := tx.Query(staffCtx, `SELECT name FROM widgets WHERE tenant_id IN ($1, $2)`, string(a), string(b))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				return err
			}
			names = append(names, n)
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("staff-scoped Tx: %v", err)
	}
	if len(names) != 1 || names[0] != "a-doc" {
		t.Fatalf("staff acting in tenant a saw %v, want [a-doc]", names)
	}
	if len(events) != 1 || events[0] != (auditEvent{actor: "staff-42", tenant: a}) {
		t.Fatalf("audit events = %+v, want [{staff-42 %s}]", events, a)
	}
}

// TestTenantScopedExportAndCascadeDelete proves TEN-19: a read-only export
// inside db.Tx contains only the tenant's rows, and an ON DELETE CASCADE
// inside db.Tx removes only that tenant's child rows.
func TestTenantScopedExportAndCascadeDelete(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	execSchema(t,
		[]string{`DROP TABLE IF EXISTS op_items`, `DROP TABLE IF EXISTS op_orders`},
		append([]string{
			`CREATE TABLE op_orders (
				tenant_id text NOT NULL,
				id bigint NOT NULL,
				PRIMARY KEY (tenant_id, id)
			)`,
			`CREATE TABLE op_items (
				tenant_id text NOT NULL,
				id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
				order_id bigint NOT NULL,
				name text NOT NULL,
				FOREIGN KEY (tenant_id, order_id) REFERENCES op_orders (tenant_id, id) ON DELETE CASCADE
			)`,
			`GRANT SELECT, INSERT, UPDATE, DELETE ON op_orders, op_items TO tenant_app`,
			`GRANT SELECT ON op_orders, op_items TO tenant_admin`,
		}, append(
			tenancy.ProtectTableSQL(tenancy.Config{}, loginRole, "op_orders"),
			tenancy.ProtectTableSQL(tenancy.Config{}, loginRole, "op_items")...,
		)...))

	a, b := uniqueTenant(t, "exp-a"), uniqueTenant(t, "exp-b")
	for _, ten := range []tenancy.TenantID{a, b} {
		if err := db.Tx(tenancy.WithTenant(ctx, ten), func(tx tenancy.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO op_orders (tenant_id, id) VALUES ($1, 1)`, string(ten)); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO op_items (tenant_id, order_id, name) VALUES ($1, 1, $2)`, string(ten), string(ten)+"-item")
			return err
		}); err != nil {
			t.Fatalf("seed %q: %v", ten, err)
		}
	}

	// Read-only export sees only tenant a's row.
	var exported []string
	if err := db.TxWithOptions(tenancy.WithTenant(ctx, a), pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx tenancy.Tx) error {
		rows, err := tx.Query(ctx, `SELECT name FROM op_items`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				return err
			}
			exported = append(exported, n)
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("export tenant a: %v", err)
	}
	if len(exported) != 1 || exported[0] != string(a)+"-item" {
		t.Fatalf("export = %v, want [%s-item]", exported, a)
	}

	// Cascade delete inside tenant a touches only tenant a's child rows.
	if err := db.Tx(tenancy.WithTenant(ctx, a), func(tx tenancy.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM op_orders WHERE id = 1`)
		return err
	}); err != nil {
		t.Fatalf("delete order for tenant a: %v", err)
	}
	var aCount, bCount int64
	if err := db.Central(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE tenant_id = $1), count(*) FILTER (WHERE tenant_id = $2) FROM op_items`, string(a), string(b)).Scan(&aCount, &bCount)
	}); err != nil || aCount != 0 || bCount != 1 {
		t.Fatalf("after cascade delete: a=%d b=%d (err %v), want a=0 b=1", aCount, bCount, err)
	}
}
