package tenancy_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Roostly-Family/go-tenancy"
)

// centralLogin is a login of its own that bypasses row-level security and
// may write: the shape of a central connection an existing application
// already runs, which the tenant login must never reach.
const centralLogin = "centralpool_login"

// centralPool creates centralLogin, with read and write on widgets, and
// returns a pool that logs in as it.
func centralPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	execSchema(t,
		[]string{
			`REVOKE ALL ON widgets FROM ` + centralLogin,
			`REVOKE ALL ON SCHEMA public FROM ` + centralLogin,
			`DROP ROLE IF EXISTS ` + centralLogin,
		},
		[]string{
			`DO $do$ BEGIN
				IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '` + centralLogin + `') THEN
					CREATE ROLE ` + centralLogin + ` LOGIN PASSWORD '` + centralLogin + `' BYPASSRLS;
				END IF;
			END $do$`,
			`GRANT USAGE ON SCHEMA public TO ` + centralLogin,
			`GRANT SELECT, INSERT, UPDATE, DELETE ON widgets TO ` + centralLogin,
		})
	central, err := pgxpool.New(t.Context(), withCredentials(superDSN, centralLogin, centralLogin))
	if err != nil {
		t.Fatalf("connect central pool: %v", err)
	}
	t.Cleanup(central.Close)
	return central
}

func TestCentralPoolReadsAndWritesAcrossTenants(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	cdb := tenancy.New(appPool, tenancy.Config{}, tenancy.WithCentralPool(centralPool(t)))

	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
	insertWidget(ctx, t, a, "a1")
	insertWidget(ctx, t, b, "b1")

	var user string
	var total int64
	err := cdb.Central(ctx, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT current_user`).Scan(&user); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO widgets (tenant_id, name) VALUES ($1, 'a2'), ($2, 'b2')`, string(a), string(b)); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM widgets WHERE tenant_id IN ($1, $2)`, string(a), string(b)).Scan(&total)
	})
	if err != nil {
		t.Fatalf("Central on the central pool: %v", err)
	}
	if user != centralLogin {
		t.Fatalf("Central ran as %q, want the central pool's login %q", user, centralLogin)
	}
	if total != 4 {
		t.Fatalf("Central saw %d widgets across both tenants, want 4", total)
	}

	// Tenant transactions on the same DB still see their own rows only.
	var own int64
	if err := cdb.Tx(tenancy.WithTenant(ctx, a), func(tx tenancy.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM widgets WHERE tenant_id IN ($1, $2)`, string(a), string(b)).Scan(&own)
	}); err != nil {
		t.Fatalf("Tx: %v", err)
	}
	if own != 2 {
		t.Fatalf("tenant a saw %d widgets, want its own 2", own)
	}
}

func TestCentralPoolCarriesSettingsAndHooks(t *testing.T) {
	requireDB(t)
	ctx := t.Context()

	var scope tenancy.Scope
	var setting string
	cdb := tenancy.New(appPool, tenancy.Config{}, tenancy.WithCentralPool(centralPool(t)),
		tenancy.WithSettings(func(context.Context) []tenancy.Setting {
			return []tenancy.Setting{{Name: "app.request_id", Value: "r-1"}}
		}),
		tenancy.WithHooks(tenancy.Hooks{AfterBegin: func(ctx context.Context, tx pgx.Tx, s tenancy.Scope) error {
			scope = s
			return tx.QueryRow(ctx, `SELECT current_setting('app.request_id')`).Scan(&setting)
		}}))
	if err := cdb.Central(ctx, func(pgx.Tx) error { return nil }); err != nil {
		t.Fatalf("Central: %v", err)
	}
	if want := (tenancy.Scope{Central: true}); scope != want {
		t.Fatalf("AfterBegin saw scope %+v, want %+v", scope, want)
	}
	if setting != "r-1" {
		t.Fatalf("app.request_id inside Central = %q, want %q", setting, "r-1")
	}
}

func TestTenantLoginCannotReachTheCentralLogin(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	centralPool(t)

	conn, err := appPool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SET LOCAL ROLE `+centralLogin)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("the tenant login switching into %s: %v, want 42501", centralLogin, err)
	}
}

func TestCentralPoolVerifyAllPassesAndCatchesReachableCentralLogin(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	const schema = "verify_centralpool"
	const cLogin = "verify_cp_central"
	const tLogin = "verify_cp_login"
	const tRole = "verify_cp_tenant"
	cfg := tenancy.Config{TenantRole: tRole, Setting: "app.tenant_id"}

	execSchema(t,
		[]string{
			`DROP SCHEMA IF EXISTS ` + schema + ` CASCADE`,
			`DROP ROLE IF EXISTS ` + cLogin,
			`DROP ROLE IF EXISTS ` + tLogin,
			`DROP ROLE IF EXISTS ` + tRole,
		},
		append(tenancy.ReferenceRolesSeparateCentralSQL(cfg, tLogin, cLogin),
			`ALTER ROLE `+tLogin+` PASSWORD '`+tLogin+`'`,
			`ALTER ROLE `+cLogin+` PASSWORD '`+cLogin+`'`,
			`DROP SCHEMA IF EXISTS `+schema+` CASCADE`,
			`CREATE SCHEMA `+schema,
			`GRANT USAGE ON SCHEMA `+schema+` TO `+tRole+`, `+cLogin,
			`CREATE TABLE `+schema+`.items (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, tenant_id text NOT NULL, name text NOT NULL)`,
			`GRANT SELECT, INSERT, UPDATE, DELETE ON `+schema+`.items TO `+tRole,
			`GRANT SELECT, INSERT, UPDATE, DELETE ON `+schema+`.items TO `+cLogin,
			`ALTER TABLE `+schema+`.items ENABLE ROW LEVEL SECURITY`,
			`ALTER TABLE `+schema+`.items FORCE ROW LEVEL SECURITY`,
			`CREATE POLICY tenant_iso ON `+schema+`.items TO `+tRole+` USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')) WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))`,
			`CREATE POLICY bare_deny ON `+schema+`.items AS RESTRICTIVE TO `+tLogin+` USING (false) WITH CHECK (false)`,
		))

	tPool, err := pgxpool.New(ctx, withCredentials(superDSN, tLogin, tLogin))
	if err != nil {
		t.Fatalf("connect tenant pool: %v", err)
	}
	t.Cleanup(tPool.Close)
	cPool, err := pgxpool.New(ctx, withCredentials(superDSN, cLogin, cLogin))
	if err != nil {
		t.Fatalf("connect central pool: %v", err)
	}
	t.Cleanup(cPool.Close)

	cdb := tenancy.New(tPool, cfg, tenancy.WithCentralPool(cPool))
	// Seed rows so the end-to-end probes execute too.
	if err := cdb.Central(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.items (tenant_id, name) VALUES ('t1', 'one'), ('t2', 'two')`)
		return err
	}); err != nil {
		t.Fatalf("seed central pool rows: %v", err)
	}

	if err := cdb.VerifyAll(ctx, tenancy.VerifyOptions{Schemas: []string{schema}}); err != nil {
		t.Fatalf("VerifyAll on clean WithCentralPool schema failed:\n%v", err)
	}

	// Granting central login to tenant login must fail VerifyAll.
	execSchema(t, nil, []string{`GRANT ` + cLogin + ` TO ` + tLogin})
	err = cdb.VerifyAll(ctx, tenancy.VerifyOptions{Schemas: []string{schema}})
	if err == nil {
		t.Fatal("VerifyAll passed when tenant login could reach central login")
	}
	if !strings.Contains(err.Error(), `tenant login "`+tLogin+`" is a member of the central pool login "`+cLogin+`"`) {
		t.Fatalf("unexpected VerifyAll error:\n%v", err)
	}
	execSchema(t, nil, []string{`REVOKE ` + cLogin + ` FROM ` + tLogin})
}
