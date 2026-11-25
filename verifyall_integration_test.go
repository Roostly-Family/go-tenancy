package tenancy_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Roostly-Family/go-tenancy"
)

// These tests run the catalog-wide check, VerifyAll, against schemas
// built the way the README's setup builds them: USAGE, the schema-wide
// GRANT and the default privileges. Under those, every table a migration
// adds is readable by the tenant role from birth — which is what makes a
// table nobody names a leak rather than a dead table.

// newSchema creates an empty schema and drops it when the test ends.
func newSchema(t *testing.T, name string) {
	t.Helper()
	id := pgx.Identifier{name}.Sanitize()
	execSchema(t,
		[]string{`DROP SCHEMA IF EXISTS ` + id + ` CASCADE`},
		[]string{
			`DROP SCHEMA IF EXISTS ` + id + ` CASCADE`,
			`CREATE SCHEMA ` + id,
		})
}

// referenceGrants gives a schema the README's grants: USAGE, the
// schema-wide GRANT and the default privileges. From then on every table,
// view or partition the superuser creates in it is readable by tenant_app
// and tenant_admin from birth, exactly as in the reference deployment.
func referenceGrants(t *testing.T, name string) {
	t.Helper()
	id := pgx.Identifier{name}.Sanitize()
	execSchema(t, nil, []string{
		`GRANT USAGE ON SCHEMA ` + id + ` TO tenant_app, tenant_admin`,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA ` + id + ` TO tenant_app`,
		`GRANT SELECT ON ALL TABLES IN SCHEMA ` + id + ` TO tenant_admin`,
		`ALTER DEFAULT PRIVILEGES IN SCHEMA ` + id + ` GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO tenant_app`,
		`ALTER DEFAULT PRIVILEGES IN SCHEMA ` + id + ` GRANT SELECT ON TABLES TO tenant_admin`,
	})
}

// scratchSchema creates a schema under the reference grants: newSchema,
// then referenceGrants.
func scratchSchema(t *testing.T, name string) {
	t.Helper()
	newSchema(t, name)
	referenceGrants(t, name)
}

// tenantTableDDL protects a table the way the README does: ENABLE, FORCE,
// the tenant and central policies, and the restrictive deny for the bare
// login. table is the bare name, quoted where SQL needs it.
func tenantTableDDL(schema, table string) []string {
	q := pgx.Identifier{schema, table}.Sanitize()
	return []string{
		`ALTER TABLE ` + q + ` ENABLE ROW LEVEL SECURITY`,
		`ALTER TABLE ` + q + ` FORCE ROW LEVEL SECURITY`,
		`CREATE POLICY tenant_isolation ON ` + q + ` TO tenant_app
			USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
			WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))`,
		`CREATE POLICY central_access ON ` + q + ` TO tenant_admin USING (true)`,
		`CREATE POLICY bare_login_deny ON ` + q + ` AS RESTRICTIVE TO app_user USING (false)`,
	}
}

// createTable makes a tenant table with the reference columns and
// protects it.
func createTable(t *testing.T, schema, table string) {
	t.Helper()
	execSchema(t, nil, append([]string{
		`CREATE TABLE ` + pgx.Identifier{schema, table}.Sanitize() + ` (
			id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			tenant_id text NOT NULL,
			name text NOT NULL
		)`,
	}, tenantTableDDL(schema, table)...))
}

// insertRow inserts one row for tenant into schema.table as the tenant
// itself, through the package: the insert passes the table's policies or
// fails loudly.
func insertRow(t *testing.T, schema, table string, tenant tenancy.TenantID, name string) {
	t.Helper()
	if err := db.Tx(tenancy.WithTenant(t.Context(), tenant), func(tx tenancy.Tx) error {
		_, err := tx.Exec(t.Context(),
			`INSERT INTO `+pgx.Identifier{schema, table}.Sanitize()+` (tenant_id, name) VALUES ($1, $2)`,
			string(tenant), name)
		return err
	}); err != nil {
		t.Fatalf("insert into %s as tenant %q: %v", table, tenant, err)
	}
}

// tenantSees counts the rows in relation as the tenant role, scoped to
// tenant. The error is the caller's to assert on: a relation the tenant
// role cannot read fails with a privilege error, which is a result too.
func tenantSees(t *testing.T, tenant tenancy.TenantID, relation string) (int64, error) {
	t.Helper()
	var n int64
	err := db.Tx(tenancy.WithTenant(t.Context(), tenant), func(tx tenancy.Tx) error {
		return tx.QueryRow(t.Context(), `SELECT count(*) FROM `+relation).Scan(&n)
	})
	return n, err
}

// TestVerifyAllCatchesTableNoCallNames is the hole VerifyAll exists for.
// The application's startup call names its tables; a later migration adds
// a tenant table and forgets both its policies and the call. Verify
// passes, the tenant role reads the other tenant's rows through the
// table nobody named, and nothing reports it. VerifyAll takes the list
// from the catalog instead and finds the table.
func TestVerifyAllCatchesTableNoCallNames(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	const schema = "verify_all"
	scratchSchema(t, schema)
	createTable(t, schema, "widgets")

	// The migration that forgot its policies, and the call it never
	// reached. The default privileges made it writable at once.
	execSchema(t, nil, []string{
		`CREATE TABLE verify_all.notes (id bigint, tenant_id text NOT NULL, name text NOT NULL)`,
	})

	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
	for _, row := range []struct {
		tenant tenancy.TenantID
		table  string
		name   string
	}{{a, "widgets", "a1"}, {b, "notes", "b1"}} {
		if err := db.Tx(tenancy.WithTenant(ctx, row.tenant), func(tx tenancy.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.`+row.table+` (tenant_id, name) VALUES ($1, $2)`, string(row.tenant), row.name)
			return err
		}); err != nil {
			t.Fatalf("insert into %s as tenant %q: %v", row.table, row.tenant, err)
		}
	}

	// The list-named call passes on the table it names...
	if err := db.Verify(ctx, "verify_all.widgets"); err != nil {
		t.Fatalf("Verify on the table the call names: %v", err)
	}
	// ...while tenant a reads tenant b's note through the one it does not.
	if got, err := tenantSees(t, a, "verify_all.notes"); err != nil || got != 1 {
		t.Fatalf("tenant a sees %d notes (err %v), want 1: the exposure this test is about", got, err)
	}

	err := db.VerifyAll(ctx, tenancy.VerifyOptions{Schemas: []string{schema}})
	if err == nil || !strings.Contains(err.Error(), `row level security is not enabled on table "verify_all.notes"`) {
		t.Fatalf("VerifyAll must report the table no call names, got %v", err)
	}
	if strings.Contains(err.Error(), "widgets") {
		t.Fatalf("VerifyAll reported the healthy table too: %v", err)
	}
}

// TestVerifyAllSharedTablesPass: tenants and members are central tables
// with rows and no policies — members even carries a tenant_id column,
// since it says who belongs where. Listed as shared they pass; unlisted
// they are unclassified tables and fail.
func TestVerifyAllSharedTablesPass(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	const schema = "verify_shared"
	scratchSchema(t, schema)
	execSchema(t, nil, []string{
		`CREATE TABLE verify_shared.tenants (id text PRIMARY KEY, name text NOT NULL)`,
		`CREATE TABLE verify_shared.members (
			tenant_id text NOT NULL REFERENCES verify_shared.tenants (id),
			user_id text NOT NULL,
			PRIMARY KEY (tenant_id, user_id)
		)`,
		`INSERT INTO verify_shared.tenants VALUES ('acme', 'Acme'), ('globex', 'Globex')`,
		`INSERT INTO verify_shared.members VALUES ('acme', 'alice'), ('globex', 'bob')`,
	})
	opts := tenancy.VerifyOptions{Schemas: []string{schema}}

	// Unlisted, neither is a protected tenant table.
	for _, table := range []string{"tenants", "members"} {
		err := db.VerifyAll(ctx, opts)
		if err == nil || !strings.Contains(err.Error(), `row level security is not enabled on table "verify_shared.`+table+`"`) {
			t.Fatalf("VerifyAll must report %s when it is not listed as shared, got %v", table, err)
		}
	}

	// Listed as shared, they pass.
	opts.Shared = []string{"tenants", "members"}
	if err := db.VerifyAll(ctx, opts); err != nil {
		t.Fatalf("VerifyAll with tenants and members listed as shared: %v", err)
	}

	// An unclassified table still fails, and alone.
	execSchema(t, nil, []string{
		`CREATE TABLE verify_shared.plans (id text PRIMARY KEY, seats int NOT NULL)`,
		`INSERT INTO verify_shared.plans VALUES ('free', 1)`,
	})
	err := db.VerifyAll(ctx, opts)
	if err == nil || !strings.Contains(err.Error(), `row level security is not enabled on table "verify_shared.plans"`) {
		t.Fatalf("VerifyAll must report the unclassified table, got %v", err)
	}
	for _, shared := range opts.Shared {
		if strings.Contains(err.Error(), `"`+shared+`"`) {
			t.Fatalf("VerifyAll reported the shared table %s: %v", shared, err)
		}
	}

	// A shared entry that matches no table has drifted, and is said so.
	opts.Shared = append(opts.Shared, "memberz")
	err = db.VerifyAll(ctx, opts)
	if err == nil || !strings.Contains(err.Error(), `"memberz" is listed as shared but matches no table in the verified schemas`) {
		t.Fatalf("VerifyAll must report a shared entry that matches no table, got %v", err)
	}
}

// TestVerifyAllPassesWhenEveryTableIsProtected is the control: with every
// table protected and holding rows, VerifyAll passes, probes included.
func TestVerifyAllPassesWhenEveryTableIsProtected(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	const schema = "verify_all_healthy"
	scratchSchema(t, schema)
	createTable(t, schema, "widgets")
	createTable(t, schema, "invoices")

	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
	for _, table := range []string{"widgets", "invoices"} {
		for _, tenant := range []tenancy.TenantID{a, b} {
			if err := db.Tx(tenancy.WithTenant(ctx, tenant), func(tx tenancy.Tx) error {
				_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.`+table+` (tenant_id, name) VALUES ($1, 'x')`, string(tenant))
				return err
			}); err != nil {
				t.Fatalf("insert into %s as tenant %q: %v", table, tenant, err)
			}
		}
	}

	if err := db.VerifyAll(ctx, tenancy.VerifyOptions{Schemas: []string{schema}}); err != nil {
		t.Fatalf("VerifyAll on a schema where every table is protected: %v", err)
	}
}

// TestVerifyAllDefaultsToPublicSchema: the zero options verify public, as
// the reference schema — a broken table in another schema is not theirs
// to report.
func TestVerifyAllDefaultsToPublicSchema(t *testing.T) {
	requireDB(t)
	const schema = "verify_default"
	scratchSchema(t, schema)
	execSchema(t, nil, []string{
		`CREATE TABLE verify_default.notes (id bigint, tenant_id text NOT NULL)`,
	})

	err := db.VerifyAll(t.Context(), tenancy.VerifyOptions{})
	if err != nil && strings.Contains(err.Error(), schema) {
		t.Fatalf("the zero options verified %s: %v", schema, err)
	}
	if err != nil {
		t.Fatalf("VerifyAll on the reference schema: %v", err)
	}
}

// createPartitionedTable makes a tenant table partitioned by tenant_id
// and protects the parent the way the README does. Each name in
// partitions becomes a partition bound FOR VALUES IN its tenants, or the
// DEFAULT partition when the list is empty. The primary key leads with
// tenant_id, as a unique constraint on a partitioned table must.
func createPartitionedTable(t *testing.T, schema, table string, partitions map[string][]string) {
	t.Helper()
	createPartitionedTableWith(t, schema, table, partitions, tenantTableDDL)
}

// createPartitionedTableWith is createPartitionedTable with the
// statements that protect the parent given by the caller: the reference
// ones, or ones written for other roles.
func createPartitionedTableWith(t *testing.T, schema, table string, partitions map[string][]string, protect func(schema, table string) []string) {
	t.Helper()
	parent := pgx.Identifier{schema, table}.Sanitize()
	stmts := []string{
		`CREATE TABLE ` + parent + ` (
			id bigint GENERATED ALWAYS AS IDENTITY,
			tenant_id text NOT NULL,
			name text NOT NULL,
			PRIMARY KEY (tenant_id, id)
		) PARTITION BY LIST (tenant_id)`,
	}
	for name, tenants := range partitions {
		bound := `DEFAULT`
		if len(tenants) > 0 {
			quoted := make([]string, len(tenants))
			for i, tenant := range tenants {
				quoted[i] = `'` + tenant + `'`
			}
			bound = `FOR VALUES IN (` + strings.Join(quoted, ", ") + `)`
		}
		stmts = append(stmts, `CREATE TABLE `+pgx.Identifier{schema, name}.Sanitize()+` PARTITION OF `+parent+` `+bound)
	}
	execSchema(t, nil, append(stmts, protect(schema, table)...))
}

// TestVerifyAllRequiresSecurityInvokerOnViews is the audit's case. A view
// over a tenant table, owned by the role that ran the migration — a
// superuser here, as it usually is — hands the table's rows to anyone
// granted SELECT on the view: it runs under its owner's rights, above the
// table's policies. With security_invoker it is evaluated as its reader
// instead, and the policies apply.
//
// It also answers what the roadmap carried as unconfirmed: do the
// reference grants reach views? Both halves do. A view that existed when
// GRANT ... ON ALL TABLES IN SCHEMA ran is covered by it, and one created
// afterwards is covered by the default privileges.
func TestVerifyAllRequiresSecurityInvokerOnViews(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	const schema = "verify_views"
	newSchema(t, schema)
	createTable(t, schema, "invoices")
	execSchema(t, nil, []string{
		`CREATE VIEW verify_views.before_grant AS SELECT tenant_id, name FROM verify_views.invoices`,
	})
	referenceGrants(t, schema)
	execSchema(t, nil, []string{
		`CREATE VIEW verify_views.after_grant AS SELECT tenant_id, name FROM verify_views.invoices`,
	})

	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
	insertRow(t, schema, "invoices", a, "a1")
	insertRow(t, schema, "invoices", b, "b1")

	// The grants reach both views, and through either the tenant role
	// reads both tenants' rows.
	for _, view := range []string{"before_grant", "after_grant"} {
		if got, err := tenantSees(t, a, schema+"."+view); err != nil || got != 2 {
			t.Fatalf("tenant a sees %d rows through %s (err %v), want 2: the reference grants do not reach it", got, view, err)
		}
	}

	err := db.VerifyAll(ctx, tenancy.VerifyOptions{Schemas: []string{schema}})
	for _, view := range []string{"before_grant", "after_grant"} {
		if err == nil || !strings.Contains(err.Error(), `(ALTER VIEW verify_views.`+view+` SET (security_invoker = true))`) {
			t.Fatalf("VerifyAll must report %s with its fix, got %v", view, err)
		}
	}

	// The fix: each view is evaluated as its reader, and the policy applies.
	execSchema(t, nil, []string{
		`ALTER VIEW verify_views.before_grant SET (security_invoker = true)`,
		`ALTER VIEW verify_views.after_grant SET (security_invoker = true)`,
	})
	for _, view := range []string{"before_grant", "after_grant"} {
		if got, err := tenantSees(t, a, schema+"."+view); err != nil || got != 1 {
			t.Fatalf("through %s tenant a sees %d rows (err %v), want 1 with security_invoker", view, got, err)
		}
	}
	if err := db.VerifyAll(ctx, tenancy.VerifyOptions{Schemas: []string{schema}}); err != nil {
		t.Fatalf("VerifyAll with security_invoker on every view: %v", err)
	}

	// PostgreSQL stores the option as written. For every spelling it
	// accepts, what the server does and what VerifyAll reports must
	// agree: one that isolates passes, one that leaks is reported.
	for _, tc := range []struct {
		value    string
		isolates bool
	}{
		{"on", true}, {"1", true}, {"yes", true},
		{"false", false}, {"off", false}, {"0", false}, {"no", false},
	} {
		execSchema(t, nil, []string{
			`ALTER VIEW verify_views.after_grant SET (security_invoker = ` + tc.value + `)`,
		})
		got, err := tenantSees(t, a, schema+".after_grant")
		if err != nil {
			t.Fatalf("security_invoker = %s: reading through the view: %v", tc.value, err)
		}
		reported := db.VerifyAll(ctx, tenancy.VerifyOptions{Schemas: []string{schema}})
		if tc.isolates && (got != 1 || reported != nil) {
			t.Fatalf("security_invoker = %s isolates: tenant a sees %d rows and VerifyAll returned %v; want 1 row and a pass", tc.value, got, reported)
		}
		if !tc.isolates && (got != 2 || reported == nil || !strings.Contains(reported.Error(), `ALTER VIEW verify_views.after_grant`)) {
			t.Fatalf("security_invoker = %s leaks: tenant a sees %d rows and VerifyAll returned %v; want 2 rows and the view reported", tc.value, got, reported)
		}
	}
}

// TestVerifyAllLeavesViewsOverSharedTablesAlone: the rule reaches views
// that depend on a tenant table. A view over shared reference tables is
// not affected, whoever owns it — here the superuser — nor is one that
// reads no table at all.
func TestVerifyAllLeavesViewsOverSharedTablesAlone(t *testing.T) {
	requireDB(t)
	const schema = "verify_views_shared"
	scratchSchema(t, schema)
	createTable(t, schema, "invoices")
	execSchema(t, nil, []string{
		`CREATE TABLE verify_views_shared.countries (code text PRIMARY KEY, name text NOT NULL)`,
		`INSERT INTO verify_views_shared.countries VALUES ('nl', 'The Netherlands')`,
		`CREATE VIEW verify_views_shared.country_labels AS SELECT code || ': ' || name AS label FROM verify_views_shared.countries`,
		`CREATE VIEW verify_views_shared.answer AS SELECT 42 AS answer`,
	})

	// Readable by the tenant role, owned by the superuser, no
	// security_invoker — and nothing in them is a tenant's.
	if got, err := tenantSees(t, uniqueTenant(t, "a"), schema+".country_labels"); err != nil || got != 1 {
		t.Fatalf("the tenant role reads %d rows through the view over the shared table (err %v), want 1", got, err)
	}
	if err := db.VerifyAll(t.Context(), tenancy.VerifyOptions{Schemas: []string{schema}, Shared: []string{"countries"}}); err != nil {
		t.Fatalf("VerifyAll reported a view over a shared table: %v", err)
	}
}

// TestVerifyAllRejectsMaterializedViewsTheTenantRoleReads is the audit's
// case. A materialized view stores the rows its owner's query returned
// when it was refreshed, and nothing filters them afterwards: through one
// over a tenant table, owned by the superuser, tenant a reads both
// tenants' rows.
func TestVerifyAllRejectsMaterializedViewsTheTenantRoleReads(t *testing.T) {
	requireDB(t)
	const schema = "verify_matviews"
	scratchSchema(t, schema)
	createTable(t, schema, "invoices")
	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
	insertRow(t, schema, "invoices", a, "a1")
	insertRow(t, schema, "invoices", b, "b1")
	// The reference grants reach materialized views as they do views.
	execSchema(t, nil, []string{
		`CREATE MATERIALIZED VIEW verify_matviews.invoice_snapshot AS
			SELECT tenant_id, name FROM verify_matviews.invoices`,
		// A plain view over it, which runs as its owner.
		`CREATE VIEW verify_matviews.invoice_snapshot_now AS SELECT * FROM verify_matviews.invoice_snapshot`,
	})

	if got, err := tenantSees(t, a, schema+".invoice_snapshot"); err != nil || got != 2 {
		t.Fatalf("tenant a sees %d rows through the materialized view (err %v), want 2: the reference grants do not reach it", got, err)
	}

	err := db.VerifyAll(t.Context(), tenancy.VerifyOptions{Schemas: []string{schema}})
	for _, want := range []string{
		`(REVOKE SELECT ON verify_matviews.invoice_snapshot FROM tenant_app)`,
		`(ALTER VIEW verify_matviews.invoice_snapshot_now SET (security_invoker = true))`,
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("VerifyAll must report %s with its fix, got %v", want, err)
		}
	}

	// The fix for the materialized view. The tenant role no longer reads
	// it — but still reads it through the view, which runs as its owner.
	execSchema(t, nil, []string{`REVOKE SELECT ON verify_matviews.invoice_snapshot FROM tenant_app`})
	if got, err := tenantSees(t, a, schema+".invoice_snapshot"); err == nil {
		t.Fatalf("the tenant role still reads %d rows through the materialized view after the REVOKE", got)
	}
	if got, err := tenantSees(t, a, schema+".invoice_snapshot_now"); err != nil || got != 2 {
		t.Fatalf("after the REVOKE tenant a sees %d rows through the view over the materialized view (err %v), want 2: a view is its owner's", got, err)
	}
	// So the view is still reported, and it alone.
	err = db.VerifyAll(t.Context(), tenancy.VerifyOptions{Schemas: []string{schema}})
	if err == nil || !strings.Contains(err.Error(), `view "verify_matviews.invoice_snapshot_now"`) {
		t.Fatalf("VerifyAll must keep reporting the view over the materialized view, got %v", err)
	}
	if strings.Contains(err.Error(), `materialized view "verify_matviews.invoice_snapshot"`) {
		t.Fatalf("VerifyAll reported the materialized view after the REVOKE: %v", err)
	}

	// The fix for the view: evaluated as its reader, it now needs what
	// the reader lacks, so nothing is left to report and nothing leaks.
	execSchema(t, nil, []string{`ALTER VIEW verify_matviews.invoice_snapshot_now SET (security_invoker = true)`})
	if _, err := tenantSees(t, a, schema+".invoice_snapshot_now"); err == nil {
		t.Fatal("tenant a reads the view over the materialized view as an invoker, with no SELECT on what it reads")
	}
	if err := db.VerifyAll(t.Context(), tenancy.VerifyOptions{Schemas: []string{schema}}); err != nil {
		t.Fatalf("VerifyAll after both fixes: %v", err)
	}
}

// TestVerifyAllHasNoProtectedMaterializedView is the case the roadmap
// carried as untested: a materialized view that carries its own tenant_id
// and policies. On PostgreSQL 17 there is no such thing. The server
// refuses both ENABLE ROW LEVEL SECURITY and CREATE POLICY on a
// materialized view (SQLSTATE 42809), so one that keeps a tenant_id
// column still returns every tenant's rows to every tenant. That is why
// the rule admits no protected form: none exists to exempt.
//
// The refusals are pinned so that a server which grows the feature
// becomes a deliberate decision rather than a silent assumption.
func TestVerifyAllHasNoProtectedMaterializedView(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	const schema = "verify_matviews_policy"
	scratchSchema(t, schema)
	createTable(t, schema, "invoices")
	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
	insertRow(t, schema, "invoices", a, "a1")
	insertRow(t, schema, "invoices", b, "b1")
	const view = "verify_matviews_policy.per_tenant"
	// Its own tenant_id — and a value computed over every tenant's rows
	// before any policy could run.
	execSchema(t, nil, []string{
		`CREATE MATERIALIZED VIEW ` + view + ` AS
			SELECT tenant_id, name, count(*) OVER () AS rows_in_every_tenant FROM verify_matviews_policy.invoices`,
	})

	// The server refuses to protect it, both ways.
	for _, stmt := range []string{
		`ALTER MATERIALIZED VIEW ` + view + ` ENABLE ROW LEVEL SECURITY`,
		`CREATE POLICY tenant_isolation ON ` + view + ` TO tenant_app
			USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))`,
	} {
		_, err := superPool.Exec(ctx, stmt)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42809" {
			t.Fatalf("statement %.60q...: got %v, want the server to refuse it with 42809", stmt, err)
		}
	}

	// So the tenant_id column filters nothing: tenant a reads both
	// tenants' rows, and so does a tenant that does not exist.
	for _, tenant := range []tenancy.TenantID{a, tenancy.TenantID("nobody-" + string(a))} {
		if got, err := tenantSees(t, tenant, view); err != nil || got != 2 {
			t.Fatalf("tenant %q sees %d rows through the materialized view (err %v), want 2", tenant, got, err)
		}
	}
	var across int64
	if err := db.Tx(tenancy.WithTenant(ctx, a), func(tx tenancy.Tx) error {
		return tx.QueryRow(ctx, `SELECT rows_in_every_tenant FROM `+view+` LIMIT 1`).Scan(&across)
	}); err != nil {
		t.Fatalf("reading the derived column as tenant %q: %v", a, err)
	}
	if across != 2 {
		t.Fatalf("the derived column says %d; it was computed over every tenant's rows", across)
	}

	err := db.VerifyAll(ctx, tenancy.VerifyOptions{Schemas: []string{schema}})
	if err == nil || !strings.Contains(err.Error(), `materialized view "`+view+`"`) {
		t.Fatalf("VerifyAll must report the materialized view with a tenant_id column, got %v", err)
	}
}

// TestVerifyAllReportsEveryMaterializedViewTheTenantRoleReads pins the
// rule's scope. For views, one over shared tables is out of scope; for
// materialized views the rule is "any", and it has to be, since no
// protected form exists. A materialized view of shared reference data is
// reported too: tenant code that needs the data reads the tables, and
// Shared classifies tables, not what is built on them.
func TestVerifyAllReportsEveryMaterializedViewTheTenantRoleReads(t *testing.T) {
	requireDB(t)
	const schema = "verify_matviews_shared"
	scratchSchema(t, schema)
	execSchema(t, nil, []string{
		`CREATE TABLE verify_matviews_shared.countries (code text PRIMARY KEY, name text NOT NULL)`,
		`INSERT INTO verify_matviews_shared.countries VALUES ('nl', 'The Netherlands')`,
		`CREATE MATERIALIZED VIEW verify_matviews_shared.country_count AS SELECT count(*) AS countries FROM verify_matviews_shared.countries`,
	})

	opts := tenancy.VerifyOptions{Schemas: []string{schema}, Shared: []string{"countries"}}
	err := db.VerifyAll(t.Context(), opts)
	if err == nil || !strings.Contains(err.Error(), `materialized view "verify_matviews_shared.country_count"`) {
		t.Fatalf("VerifyAll must report every materialized view the tenant role reads, got %v", err)
	}

	// The same data through a view is left alone: a view is evaluated as
	// its reader, and there is nothing of a tenant's in it.
	execSchema(t, nil, []string{
		`REVOKE SELECT ON verify_matviews_shared.country_count FROM tenant_app`,
		`CREATE VIEW verify_matviews_shared.country_count_now AS SELECT count(*) AS countries FROM verify_matviews_shared.countries`,
	})
	if err := db.VerifyAll(t.Context(), opts); err != nil {
		t.Fatalf("VerifyAll after the REVOKE, with a plain view over the same shared table: %v", err)
	}
}

// partitionHolding returns the name of the partition of schema.table that
// holds tenant's row.
func partitionHolding(t *testing.T, schema, table string, tenant tenancy.TenantID) string {
	t.Helper()
	var name string
	err := superPool.QueryRow(t.Context(),
		`SELECT c.relname FROM `+pgx.Identifier{schema, table}.Sanitize()+` r JOIN pg_class c ON c.oid = r.tableoid WHERE r.tenant_id = $1`,
		string(tenant)).Scan(&name)
	if err != nil {
		t.Fatalf("finding the partition of %s that holds tenant %q's row: %v", table, tenant, err)
	}
	return name
}

// partitionFindings is what an unprotected partition is reported with:
// both flags, each with the ALTER TABLE that sets it.
func partitionFindings(schema, table, partition string) []string {
	name := schema + "." + partition
	return []string{
		`row level security is not enabled on partition "` + name + `" of table "` + schema + "." + table + `" (ALTER TABLE ` + name + ` ENABLE ROW LEVEL SECURITY)`,
		`row level security is not forced on partition "` + name + `" of table "` + schema + "." + table + `" (ALTER TABLE ` + name + ` FORCE ROW LEVEL SECURITY)`,
	}
}

// TestVerifyAllRequiresRowSecurityOnEveryPartition is the audit's case.
// ENABLE and FORCE ROW LEVEL SECURITY on a partitioned table do not reach
// its partitions, and the reference grants do: created after them, a
// partition is readable by the tenant role from birth. So tenant a reads
// tenant b's row from b's partition, by name, while the parent it hangs
// off is protected.
//
// The tenants are fixed because the partitions are bound to them; the
// table is this test's own.
func TestVerifyAllRequiresRowSecurityOnEveryPartition(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	const schema = "verify_partitions"
	scratchSchema(t, schema)
	createPartitionedTable(t, schema, "events", map[string][]string{
		"events_a":    {"a"},
		"events_rest": nil,
	})
	a, b := tenancy.TenantID("a"), tenancy.TenantID("b")
	insertRow(t, schema, "events", a, "a1")
	insertRow(t, schema, "events", b, "b1")

	if got, err := tenantSees(t, a, schema+".events"); err != nil || got != 1 {
		t.Fatalf("through the parent tenant a sees %d rows (err %v), want 1", got, err)
	}
	if got, err := tenantSees(t, a, schema+".events_rest"); err != nil || got != 1 {
		t.Fatalf("tenant a sees %d rows from the partition holding tenant b's (err %v), want 1: the exposure this test is about", got, err)
	}

	// Every partition, both flags, each with its fix.
	err := db.VerifyAll(ctx, tenancy.VerifyOptions{Schemas: []string{schema}})
	for _, partition := range []string{"events_a", "events_rest"} {
		for _, want := range partitionFindings(schema, "events", partition) {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("VerifyAll must report %q, got %v", want, err)
			}
		}
	}
	if err != nil && strings.Contains(err.Error(), `table "`+schema+`.events_a"`) {
		t.Fatalf("VerifyAll reported a partition as a table of its own: %v", err)
	}

	// Verify reaches the same partitions from the parent it is named.
	err = db.Verify(ctx, schema+".events")
	for _, partition := range []string{"events_a", "events_rest"} {
		for _, want := range partitionFindings(schema, "events", partition) {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("Verify must report %q, got %v", want, err)
			}
		}
	}

	// The fix: each partition carries the flags itself. With no policy of
	// its own a partition then fails closed — named directly it shows a
	// tenant nothing — while the parent still serves the tenant its rows.
	for _, stmt := range tenantTableDDL(schema, "events_a")[:2] {
		execSchema(t, nil, []string{stmt})
	}
	execSchema(t, nil, tenantTableDDL(schema, "events_rest")[:2])
	if got, err := tenantSees(t, a, schema+".events_rest"); err != nil || got != 0 {
		t.Fatalf("after the fix tenant a sees %d rows from tenant b's partition (err %v), want 0", got, err)
	}
	if got, err := tenantSees(t, a, schema+".events"); err != nil || got != 1 {
		t.Fatalf("through the parent tenant a still sees %d rows (err %v), want 1", got, err)
	}
	if err := db.VerifyAll(ctx, tenancy.VerifyOptions{Schemas: []string{schema}}); err != nil {
		t.Fatalf("VerifyAll after the fix: %v", err)
	}
	if err := db.Verify(ctx, schema+".events"); err != nil {
		t.Fatalf("Verify after the fix: %v", err)
	}
}

// TestVerifyAllWalksEveryLevelOfPartitioning: the flags reach neither a
// leaf nor a partition that is partitioned itself. Each level is
// reported, and under the reference grants each is readable.
//
// The second level partitions on another key, as a real scheme would: a
// partition bound to one tenant_id has nothing left to split by
// tenant_id.
func TestVerifyAllWalksEveryLevelOfPartitioning(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	const schema = "verify_partitions_levels"
	scratchSchema(t, schema)
	in := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }
	execSchema(t, nil, append([]string{
		`CREATE TABLE ` + in("audit") + ` (
			id bigint GENERATED ALWAYS AS IDENTITY,
			tenant_id text NOT NULL,
			name text NOT NULL,
			PRIMARY KEY (tenant_id, id)
		) PARTITION BY LIST (tenant_id)`,
		`CREATE TABLE ` + in("audit_mid") + ` PARTITION OF ` + in("audit") + ` FOR VALUES IN ('m')
			PARTITION BY HASH (id)`,
		`CREATE TABLE ` + in("audit_leaf_1") + ` PARTITION OF ` + in("audit_mid") + ` FOR VALUES WITH (MODULUS 2, REMAINDER 1)`,
		`CREATE TABLE ` + in("audit_leaf_0") + ` PARTITION OF ` + in("audit_mid") + ` FOR VALUES WITH (MODULUS 2, REMAINDER 0)`,
		`CREATE TABLE ` + in("audit_rest") + ` PARTITION OF ` + in("audit") + ` DEFAULT`,
	}, tenantTableDDL(schema, "audit")...))
	insertRow(t, schema, "audit", "m", "m-row")
	insertRow(t, schema, "audit", "r", "r-row")

	// Tenant m's row sits in one of the leaves under the partition that
	// is partitioned again; which one is the hash's business.
	leaf := partitionHolding(t, schema, "audit", "m")
	if leaf != "audit_leaf_0" && leaf != "audit_leaf_1" {
		t.Fatalf("tenant m's row landed in %s, want a leaf under audit_mid", leaf)
	}
	for _, partition := range []string{leaf, "audit_rest"} {
		if got, err := tenantSees(t, "nobody", schema+"."+partition); err != nil || got != 1 {
			t.Fatalf("a stranger sees %d rows from %s (err %v), want 1: the reference grants reach it", got, partition, err)
		}
	}

	err := db.VerifyAll(ctx, tenancy.VerifyOptions{Schemas: []string{schema}})
	for _, partition := range []string{"audit_mid", "audit_leaf_0", "audit_leaf_1", "audit_rest"} {
		for _, want := range partitionFindings(schema, "audit", partition) {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("VerifyAll must report %q, got %v", want, err)
			}
		}
	}
}

// TestVerifyAllPartitionsWithoutDirectGrants answers what the roadmap
// carried as untested: does leaving the direct grants off a partition
// close the exposure? On PostgreSQL 17 it closes the one path. Named
// directly, the partition answers "permission denied" to the tenant role,
// and the parent still serves the tenant its rows.
//
// The flags stay the requirement all the same, because nothing in the
// reference setup keeps that privilege off: both the schema-wide GRANT
// and the default privileges reach partitions. The test hands the
// privilege back the way the README's setup would, by rerunning the GRANT,
// and the path is open again.
func TestVerifyAllPartitionsWithoutDirectGrants(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	const schema = "verify_partitions_revoked"
	scratchSchema(t, schema)
	createPartitionedTable(t, schema, "events", map[string][]string{
		"events_a":    {"a"},
		"events_rest": nil,
	})
	a, b := tenancy.TenantID("a"), tenancy.TenantID("b")
	insertRow(t, schema, "events", a, "a1")
	insertRow(t, schema, "events", b, "b1")
	execSchema(t, nil, []string{`REVOKE ALL ON verify_partitions_revoked.events_rest FROM tenant_app`})

	if _, err := tenantSees(t, a, schema+".events_rest"); err == nil {
		t.Fatal("tenant a reads tenant b's partition after the REVOKE: omitting the grant does not close the path")
	}
	if got, err := tenantSees(t, a, schema+".events"); err != nil || got != 1 {
		t.Fatalf("through the parent tenant a sees %d rows (err %v), want 1: the parent needs no grant on its partitions", got, err)
	}
	// Reported regardless: the flags are what is required.
	err := db.VerifyAll(ctx, tenancy.VerifyOptions{Schemas: []string{schema}})
	for _, want := range partitionFindings(schema, "events", "events_rest") {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("VerifyAll must report %q without the direct grant, got %v", want, err)
		}
	}

	// The reference setup hands the privilege back.
	execSchema(t, nil, []string{`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA verify_partitions_revoked TO tenant_app`})
	if got, err := tenantSees(t, a, schema+".events_rest"); err != nil || got != 1 {
		t.Fatalf("after the schema-wide GRANT tenant a sees %d rows from tenant b's partition (err %v), want 1", got, err)
	}
}

// TestVerifyAllReportsANonLeakingViewToo pins a deliberate consequence of
// the rule. A view owned by a plain role that owns the table is held to
// the table's FORCE and, having no policy, returns nothing to anyone —
// the audit measured 0 of 2 rows. It is reported all the same: its safety
// rests on two facts about other objects, the owner and FORCE, and
// either can change without the view changing. security_invoker rests on
// nothing.
func TestVerifyAllReportsANonLeakingViewToo(t *testing.T) {
	requireDB(t)
	const schema = "verify_views_owner"
	const owner = "verify_views_owner_role"
	// Created before the schema, so its cleanup runs after the schema's
	// and finds the role owning nothing.
	execSchema(t,
		[]string{`DROP ROLE IF EXISTS verify_views_owner_role`},
		[]string{`DO $do$ BEGIN
			IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'verify_views_owner_role') THEN
				CREATE ROLE verify_views_owner_role NOLOGIN;
			END IF;
		END $do$`})
	scratchSchema(t, schema)
	createTable(t, schema, "invoices")
	execSchema(t, nil, []string{
		`CREATE VIEW verify_views_owner.owned AS SELECT tenant_id, name FROM verify_views_owner.invoices`,
		`ALTER TABLE verify_views_owner.invoices OWNER TO verify_views_owner_role`,
		`ALTER VIEW verify_views_owner.owned OWNER TO verify_views_owner_role`,
	})
	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
	insertRow(t, schema, "invoices", a, "a1")
	insertRow(t, schema, "invoices", b, "b1")

	if got, err := tenantSees(t, a, schema+".owned"); err != nil || got != 0 {
		t.Fatalf("tenant a sees %d rows through the view its owner is held on (err %v), want 0", got, err)
	}
	err := db.VerifyAll(t.Context(), tenancy.VerifyOptions{Schemas: []string{schema}})
	if err == nil || !strings.Contains(err.Error(), `(ALTER VIEW verify_views_owner.owned SET (security_invoker = true))`) {
		t.Fatalf("VerifyAll must hold the view to security_invoker whatever its owner, got %v", err)
	}
}

// TestVerifyAllFollowsViewsThroughViews: a view over a view over a tenant
// table reads the same rows, so the rule follows the dependency however
// deep it goes — through a view in a schema that is not verified, or the
// same rows would come back by another door — and it reaches a partition
// of a tenant table read directly. A view the tenant role cannot read is
// not reported: nobody reads tenant rows through it. The tenants are
// fixed here because the partitions are bound to them; the table is this
// test's own.
func TestVerifyAllFollowsViewsThroughViews(t *testing.T) {
	requireDB(t)
	const schema = "verify_views_nested"
	const other = "verify_views_elsewhere"
	scratchSchema(t, schema)
	newSchema(t, other) // no reference grants: not a verified schema
	createTable(t, schema, "invoices")
	createPartitionedTable(t, schema, "events", map[string][]string{
		"events_a":    {"a"},
		"events_rest": nil,
	})
	a, b := tenancy.TenantID("a"), tenancy.TenantID("b")
	insertRow(t, schema, "invoices", a, "a1")
	insertRow(t, schema, "invoices", b, "b1")
	insertRow(t, schema, "events", a, "a1")
	insertRow(t, schema, "events", b, "b1")
	execSchema(t, nil, []string{
		`CREATE VIEW verify_views_nested.hidden AS SELECT * FROM verify_views_nested.invoices`,
		`REVOKE SELECT ON verify_views_nested.hidden FROM tenant_app`,
		`CREATE VIEW verify_views_nested.wrapped AS SELECT * FROM verify_views_nested.hidden`,
		`CREATE VIEW verify_views_nested.rest AS SELECT * FROM verify_views_nested.events_rest`,
		// A detour: the verified view reads a view nobody verifies.
		`CREATE VIEW verify_views_elsewhere.elsewhere AS SELECT * FROM verify_views_nested.invoices`,
		`CREATE VIEW verify_views_nested.through_elsewhere AS SELECT * FROM verify_views_elsewhere.elsewhere`,
	})

	// Through the wrapped view, whose hidden view it cannot read itself,
	// the tenant role still reads both tenants' rows; so through the
	// detour; and through the view on the partition it reads tenant b's.
	for _, tc := range []struct {
		view string
		want int64
	}{
		{"wrapped", 2}, {"through_elsewhere", 2}, {"rest", 1},
	} {
		if got, err := tenantSees(t, a, schema+"."+tc.view); err != nil || got != tc.want {
			t.Fatalf("tenant a sees %d rows through %s (err %v), want %d", got, tc.view, err, tc.want)
		}
	}

	err := db.VerifyAll(t.Context(), tenancy.VerifyOptions{Schemas: []string{schema}})
	for _, view := range []string{"wrapped", "through_elsewhere", "rest"} {
		if err == nil || !strings.Contains(err.Error(), `(ALTER VIEW verify_views_nested.`+view+` SET (security_invoker = true))`) {
			t.Fatalf("VerifyAll must report %s, got %v", view, err)
		}
	}
	if err != nil && strings.Contains(err.Error(), `"verify_views_nested.hidden"`) {
		t.Fatalf("VerifyAll reported a view the tenant role cannot read: %v", err)
	}
}

// TestVerifyAllExaminesNamesThatNeedQuoting: the catalog holds names
// that are not plain identifiers, and a catalog-wide check meets them.
// A protected table with a dot in its name must pass without a false
// finding, and an unprotected one must be reported with a fix that is
// valid SQL.
func TestVerifyAllExaminesNamesThatNeedQuoting(t *testing.T) {
	requireDB(t)
	const schema = "verify_odd_names"
	scratchSchema(t, schema)
	createTable(t, schema, `Odd.Table`)
	execSchema(t, nil, []string{
		`CREATE TABLE verify_odd_names."Mixed Case" (id bigint, tenant_id text NOT NULL)`,
	})

	err := db.VerifyAll(t.Context(), tenancy.VerifyOptions{Schemas: []string{schema}})
	if err == nil || !strings.Contains(err.Error(), `(ALTER TABLE verify_odd_names."Mixed Case" ENABLE ROW LEVEL SECURITY)`) {
		t.Fatalf("VerifyAll must report the unprotected table with a fix that is valid SQL, got %v", err)
	}
	if strings.Contains(err.Error(), "Odd.Table") {
		t.Fatalf("VerifyAll reported the protected table: %v", err)
	}
}
