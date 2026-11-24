package tenancy_test

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Roostly-Family/go-tenancy"
)

// These tests run the catalog-wide check, VerifyAll, against schemas
// built the way the README's setup builds them: USAGE, the schema-wide
// GRANT and the default privileges. Under those, every table a migration
// adds is readable by the tenant role from birth — which is what makes a
// table nobody names a leak rather than a dead table.

// scratchSchema creates a schema under the reference grants and drops it
// when the test ends. Objects the superuser creates in it are readable by
// tenant_app and tenant_admin from birth, exactly as in the reference
// deployment.
func scratchSchema(t *testing.T, name string) {
	t.Helper()
	id := pgx.Identifier{name}.Sanitize()
	execSchema(t,
		[]string{`DROP SCHEMA IF EXISTS ` + id + ` CASCADE`},
		[]string{
			`DROP SCHEMA IF EXISTS ` + id + ` CASCADE`,
			`CREATE SCHEMA ` + id,
			`GRANT USAGE ON SCHEMA ` + id + ` TO tenant_app, tenant_admin`,
			`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA ` + id + ` TO tenant_app`,
			`GRANT SELECT ON ALL TABLES IN SCHEMA ` + id + ` TO tenant_admin`,
			`ALTER DEFAULT PRIVILEGES IN SCHEMA ` + id + ` GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO tenant_app`,
			`ALTER DEFAULT PRIVILEGES IN SCHEMA ` + id + ` GRANT SELECT ON TABLES TO tenant_admin`,
		})
}

// tenantTableDDL protects a table the way the README does: ENABLE, FORCE,
// and the tenant and central policies. table is the bare name, quoted
// where SQL needs it.
func tenantTableDDL(schema, table string) []string {
	q := pgx.Identifier{schema, table}.Sanitize()
	return []string{
		`ALTER TABLE ` + q + ` ENABLE ROW LEVEL SECURITY`,
		`ALTER TABLE ` + q + ` FORCE ROW LEVEL SECURITY`,
		`CREATE POLICY tenant_isolation ON ` + q + ` TO tenant_app
			USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
			WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))`,
		`CREATE POLICY central_access ON ` + q + ` TO tenant_admin USING (true)`,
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
