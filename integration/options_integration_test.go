package tenancy_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Roostly-Family/go-tenancy"
)

// TestSettingsAndHooksOnARealServer: the extra settings are visible to
// the callback and to the hooks, under the scope, and gone from the
// connection once the transaction ends. One connection carries every
// transaction here, so "gone" is measured where it matters.
func TestSettingsAndHooksOnARealServer(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, appDSN)
	if err != nil {
		t.Fatalf("connect as the login: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	read := func(tx pgx.Tx, name string) string {
		t.Helper()
		var v string
		if err := tx.QueryRow(ctx, `SELECT coalesce(current_setting($1, true), '')`, name).Scan(&v); err != nil {
			t.Fatalf("reading %s: %v", name, err)
		}
		return v
	}
	var afterBegin, beforeCommit [2]string
	var done []tenancy.Scope
	d := tenancy.New(conn, tenancy.Config{},
		tenancy.WithSettings(func(context.Context) []tenancy.Setting {
			return []tenancy.Setting{{Name: "app.user_id", Value: "alice"}}
		}),
		tenancy.WithHooks(tenancy.Hooks{
			AfterBegin: func(_ context.Context, tx pgx.Tx, _ tenancy.Scope) error {
				afterBegin = [2]string{read(tx, "app.user_id"), read(tx, "role")}
				return nil
			},
			BeforeCommit: func(_ context.Context, tx pgx.Tx, _ tenancy.Scope) error {
				beforeCommit = [2]string{read(tx, "app.user_id"), read(tx, "app.tenant_id")}
				return nil
			},
			Done: func(_ context.Context, s tenancy.Scope, _ error) { done = append(done, s) },
		}))

	tenant := uniqueTenant(t, "a")
	if err := d.Tx(tenancy.WithTenant(ctx, tenant), func(tx tenancy.Tx) error {
		if got := read(tx, "app.user_id"); got != "alice" {
			t.Fatalf("the callback reads app.user_id %q, want alice", got)
		}
		return nil
	}); err != nil {
		t.Fatalf("Tx: %v", err)
	}
	if afterBegin != [2]string{"alice", "tenant_app"} || beforeCommit != [2]string{"alice", string(tenant)} {
		t.Fatalf("AfterBegin read %v and BeforeCommit %v", afterBegin, beforeCommit)
	}
	if len(done) != 1 || done[0] != (tenancy.Scope{Tenant: tenant, Role: "tenant_app"}) {
		t.Fatalf("Done saw %v", done)
	}

	// Gone with the transaction: the connection is the login again, with
	// neither setting.
	var user, role string
	if err := conn.QueryRow(ctx, `SELECT coalesce(current_setting('app.user_id', true), ''), current_user`).Scan(&user, &role); err != nil {
		t.Fatalf("reading the connection after the transaction: %v", err)
	}
	if user != "" || role != loginRole {
		t.Fatalf("after the transaction app.user_id is %q and the role %q, want empty and %s", user, role, loginRole)
	}
}

// TestManagedTxOnARealServer: a Commit in the callback is refused, the
// callback goes on inside the transaction, and the package commits the
// write once.
func TestManagedTxOnARealServer(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	tenant := uniqueTenant(t, "a")
	err := db.Tx(tenancy.WithTenant(ctx, tenant), func(tx tenancy.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO widgets (tenant_id, name) VALUES ($1, 'managed')`, string(tenant)); err != nil {
			return err
		}
		if err := tx.Commit(ctx); !errors.Is(err, tenancy.ErrManagedTx) {
			t.Fatalf("Commit in the callback: %v, want ErrManagedTx", err)
		}
		// Still the tenant's transaction.
		var n int
		return tx.QueryRow(ctx, `SELECT count(*) FROM widgets`).Scan(&n)
	})
	if err != nil {
		t.Fatalf("Tx: %v", err)
	}
	if got := centralCount(ctx, t, tenant); got != 1 {
		t.Fatalf("the tenant holds %d widgets, want 1", got)
	}
}

// TestCustomRuleOnARealServer: a rule reads the catalog and, through the
// central transaction, the database, and its finding fails the run.
func TestCustomRuleOnARealServer(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	rule := tenancy.Rule{
		Check: "has_name_column",
		Run: func(ctx context.Context, c *tenancy.Catalog, tx pgx.Tx, emit func(tenancy.Finding)) error {
			for _, r := range c.Relations {
				var has bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM information_schema.columns WHERE table_schema = $1 AND table_name = $2 AND column_name = 'nickname')`, r.Schema, r.Table).Scan(&has); err != nil {
					return err
				}
				f := tenancy.Finding{Object: r.Name, Outcome: tenancy.OutcomePass}
				if !has {
					f.Outcome, f.Message = tenancy.OutcomeFail, "table "+r.Name+" has no nickname column"
				}
				emit(f)
			}
			return nil
		},
	}
	report, err := db.VerifyAllWithReport(ctx, tenancy.VerifyOptions{Tables: []string{"widgets"}, Rules: []tenancy.Rule{rule}})
	if err == nil || err.Error() != "tenancy: verify: table widgets has no nickname column" {
		t.Fatalf("Verify with the rule: %v", err)
	}
	last := report.Findings[len(report.Findings)-1]
	if last.Check != "has_name_column" || last.Object != "widgets" || last.Outcome != tenancy.OutcomeFail {
		t.Fatalf("the rule's finding is %+v", last)
	}
}
