package tenancy_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Roostly-Family/go-tenancy"
)

// These tests seed what Verify could not see in the roles themselves: a
// switched-to role that stands above the policies or carries the central
// ones, a role that can empty a relation or owns it, a tenant table
// without the deny for the bare login, and a membership the login cannot
// switch into. Each one confirms the exposure first, then the finding,
// then that the fix clears it.

// scratchRoles is a tenant role, a central role and a login that is a
// member of both, apart from the reference ones. Roles are cluster-global
// and every test on the server shares tenant_app, tenant_admin and
// tenancytest_login, so a test that changes what a role is — its attributes, its
// memberships — works on its own.
type scratchRoles struct {
	tenant, central, login string
	pool                   *pgxpool.Pool // connected as the login
	cfg                    tenancy.Config
}

// newScratchRoles creates the roles prefix_app, prefix_admin and
// prefix_login, the last a member of both, and returns them with a pool
// connected as the login. Create them before anything that will give them
// something to own: they are dropped when the test ends, after everything
// created later, and a role that still owns a table cannot be.
func newScratchRoles(t *testing.T, prefix string) scratchRoles {
	t.Helper()
	r := scratchRoles{
		tenant:  prefix + "_app",
		central: prefix + "_admin",
		login:   prefix + "_login",
	}
	r.cfg = tenancy.Config{TenantRole: r.tenant, CentralRole: r.central}
	drop := []string{
		`DROP ROLE IF EXISTS ` + r.q(r.login),
		`DROP ROLE IF EXISTS ` + r.q(r.tenant),
		`DROP ROLE IF EXISTS ` + r.q(r.central),
	}
	create := []string{
		`CREATE ROLE ` + r.q(r.tenant) + ` NOLOGIN`,
		`CREATE ROLE ` + r.q(r.central) + ` NOLOGIN`,
		// NOINHERIT, as the reference login is: the login switches into
		// the roles and holds none of their privileges without switching.
		`CREATE ROLE ` + r.q(r.login) + ` LOGIN NOINHERIT PASSWORD '` + r.login + `'`,
		`GRANT ` + r.q(r.tenant) + `, ` + r.q(r.central) + ` TO ` + r.q(r.login),
	}
	// The drop runs first too, so a run that died before its cleanup
	// leaves nothing for this one to trip over.
	execSchema(t, drop, append(append([]string{}, drop...), create...))
	pool, err := pgxpool.New(t.Context(), withCredentials(superDSN, r.login, r.login))
	if err != nil {
		t.Fatalf("connect pool as %s: %v", r.login, err)
	}
	t.Cleanup(pool.Close)
	r.pool = pool
	return r
}

// inheriting makes the scratch login hold the privileges of both roles
// without switching, as a login created with the default INHERIT does:
// the attribute, and from PostgreSQL 16 the grants themselves.
func inheriting(t *testing.T, r scratchRoles) {
	t.Helper()
	stmts := []string{`ALTER ROLE ` + r.q(r.login) + ` INHERIT`}
	if serverVersion(t) >= 160000 {
		stmts = append(stmts, `GRANT `+r.q(r.tenant)+`, `+r.q(r.central)+` TO `+r.q(r.login)+` WITH INHERIT TRUE`)
	}
	execSchema(t, nil, stmts)
}

// q quotes a role's name where SQL needs it.
func (scratchRoles) q(name string) string { return pgx.Identifier{name}.Sanitize() }

// grants gives these roles what the README gives the reference ones on a
// tenant table: the schema's use, and the table.
func (r scratchRoles) grants(schema, table string) []string {
	q := pgx.Identifier{schema, table}.Sanitize()
	return []string{
		// The login too: NOINHERIT, it resolves no name in the schema
		// without USAGE of its own, which reaches no row by itself.
		`GRANT USAGE ON SCHEMA ` + pgx.Identifier{schema}.Sanitize() + ` TO ` + r.q(r.tenant) + `, ` + r.q(r.central) + `, ` + r.q(r.login),
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ` + q + ` TO ` + r.q(r.tenant),
		`GRANT SELECT ON ` + q + ` TO ` + r.q(r.central),
	}
}

// tableDDL protects a tenant table for these roles the way the README
// protects one for the reference roles: the grants, ENABLE, FORCE, a policy
// per role, and the restrictive deny for the login.
func (r scratchRoles) tableDDL(schema, table string) []string {
	q := pgx.Identifier{schema, table}.Sanitize()
	isolation := `tenant_id = NULLIF(current_setting('app.tenant_id', true), '')`
	return append(r.grants(schema, table),
		`ALTER TABLE `+q+` ENABLE ROW LEVEL SECURITY`,
		`ALTER TABLE `+q+` FORCE ROW LEVEL SECURITY`,
		`CREATE POLICY tenant_isolation ON `+q+` TO `+r.q(r.tenant)+
			` USING (`+isolation+`) WITH CHECK (`+isolation+`)`,
		`CREATE POLICY central_access ON `+q+` TO `+r.q(r.central)+` USING (true)`,
		`CREATE POLICY bare_login_deny ON `+q+` AS RESTRICTIVE TO `+r.q(r.login)+` USING (false)`,
	)
}

// scratchTenantTable makes a schema holding a tenant table for a fresh set
// of scratch roles, with one row for each of two tenants. It returns the
// roles, the tenancy.DB logged in as their login, and the table's name.
func scratchTenantTable(t *testing.T, schema string) (scratchRoles, *tenancy.DB, string) {
	t.Helper()
	roles := newScratchRoles(t, schema)
	newSchema(t, schema)
	table := schema + ".widgets"
	createScratchTable(t, roles, schema, "widgets")

	d := tenancy.New(roles.pool, roles.cfg)
	for _, prefix := range []string{"a", "b"} {
		insertThrough(t, d, table, uniqueTenant(t, prefix), prefix+"1")
	}
	return roles, d, table
}

// createScratchTable makes a tenant table with the reference columns and
// protects it for a set of scratch roles.
func createScratchTable(t *testing.T, r scratchRoles, schema, table string) {
	t.Helper()
	execSchema(t, nil, append([]string{
		`CREATE TABLE ` + pgx.Identifier{schema, table}.Sanitize() + ` (
			id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			tenant_id text NOT NULL,
			name text NOT NULL
		)`,
	}, r.tableDDL(schema, table)...))
}

// scratchPolicy is the one statement of a scratch table's DDL that
// creates the policy named name, so that a test can drop the policy and
// put back exactly what it dropped.
func scratchPolicy(t *testing.T, r scratchRoles, schema, table, name string) string {
	t.Helper()
	for _, stmt := range r.tableDDL(schema, table) {
		if strings.Contains(stmt, `CREATE POLICY `+name+` ON `) {
			return stmt
		}
	}
	t.Fatalf("no policy %s in the DDL of %s.%s", name, schema, table)
	return ""
}

// insertThrough is insertRow for any DB: the insert runs as the tenant
// itself and passes the table's policies, or fails loudly.
func insertThrough(t *testing.T, d *tenancy.DB, table string, tenant tenancy.TenantID, name string) {
	t.Helper()
	if err := d.Tx(tenancy.WithTenant(t.Context(), tenant), func(tx tenancy.Tx) error {
		_, err := tx.Exec(t.Context(), `INSERT INTO `+table+` (tenant_id, name) VALUES ($1, $2)`, string(tenant), name)
		return err
	}); err != nil {
		t.Fatalf("insert into %s as tenant %q: %v", table, tenant, err)
	}
}

// countAs is tenantSees for any DB: the rows in table as the tenant role,
// scoped to tenant. The error is the caller's to assert on.
func countAs(t *testing.T, d *tenancy.DB, tenant tenancy.TenantID, table string) (int64, error) {
	t.Helper()
	var n int64
	// The simple protocol plans the count afresh each time: a statement
	// cached on the connection can keep a plan made before the fault the
	// test introduces, and on older servers a role's changed attributes
	// do not invalidate it.
	err := d.Tx(tenancy.WithTenant(t.Context(), tenant), func(tx tenancy.Tx) error {
		return tx.QueryRow(t.Context(), `SELECT count(*) FROM `+table, pgx.QueryExecModeSimpleProtocol).Scan(&n)
	})
	return n, err
}

// bareSees counts the rows in table on a connection that switched into no
// role: what code that bypasses the package gets.
func bareSees(t *testing.T, pool *pgxpool.Pool, table string) int64 {
	t.Helper()
	var n int64
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM `+table).Scan(&n); err != nil {
		t.Fatalf("the bare login reading %s: %v", table, err)
	}
	return n
}

// superCount counts the rows in table as the superuser: what it holds,
// whoever is allowed to see them.
func superCount(t *testing.T, table string) int64 {
	t.Helper()
	var n int64
	if err := superPool.QueryRow(t.Context(), `SELECT count(*) FROM `+table).Scan(&n); err != nil {
		t.Fatalf("the superuser counting %s: %v", table, err)
	}
	return n
}

// truncateAs runs TRUNCATE on table inside one tenant transaction through
// d. A nil error means the statement went through.
func truncateAs(t *testing.T, d *tenancy.DB, tenant tenancy.TenantID, table string) error {
	t.Helper()
	return d.Tx(tenancy.WithTenant(t.Context(), tenant), func(tx tenancy.Tx) error {
		_, err := tx.Exec(t.Context(), `TRUNCATE `+table)
		return err
	})
}

// ownerOf returns the role that owns relation.
func ownerOf(t *testing.T, relation string) string {
	t.Helper()
	var owner string
	if err := superPool.QueryRow(t.Context(),
		`SELECT pg_get_userbyid(relowner) FROM pg_class WHERE oid = to_regclass($1)`, relation).Scan(&owner); err != nil {
		t.Fatalf("reading the owner of %s: %v", relation, err)
	}
	return owner
}

// ownerIs transfers relation to role.
func ownerIs(relation, role string) string {
	return `ALTER TABLE ` + relation + ` OWNER TO ` + pgx.Identifier{role}.Sanitize()
}

// errRollback ends a transaction without committing what it changed.
var errRollback = errors.New("rolled back on purpose")

// rowsAfter runs statement inside one tenant transaction through d, then
// counts the table's rows, and rolls everything back. The error is the
// statement's: nil means the role was allowed to run it.
func rowsAfter(t *testing.T, d *tenancy.DB, tenant tenancy.TenantID, table, statement string) (int64, error) {
	t.Helper()
	var n int64
	err := d.Tx(tenancy.WithTenant(t.Context(), tenant), func(tx tenancy.Tx) error {
		if _, err := tx.Exec(t.Context(), statement); err != nil {
			return err
		}
		if err := tx.QueryRow(t.Context(), `SELECT count(*) FROM `+table).Scan(&n); err != nil {
			return err
		}
		return errRollback
	})
	if errors.Is(err, errRollback) {
		return n, nil
	}
	return 0, err
}

// bareRowsAfter is rowsAfter for a connection that switches into no role.
func bareRowsAfter(t *testing.T, pool *pgxpool.Pool, table, statement string) (int64, error) {
	t.Helper()
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("the bare login beginning a transaction: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // nothing it changed is kept
	if _, err := tx.Exec(ctx, statement); err != nil {
		return 0, err
	}
	var n int64
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// TestVerifyRejectsARoleThatInheritsTheCentralOne: a policy applies to a
// role through membership, so a tenant role that is a member of the
// central one gets the central policy inside every tenant transaction.
// Verify read only the login role's memberships, and passed.
func TestVerifyRejectsARoleThatInheritsTheCentralOne(t *testing.T) {
	requireDB(t)
	roles, d, table := scratchTenantTable(t, "verify_inherit")
	schema := strings.SplitN(table, ".", 2)[0]
	// An empty table gives the end-to-end probes nothing to measure.
	createScratchTable(t, roles, schema, "empty")
	empty := schema + ".empty"
	opts := tenancy.VerifyOptions{Schemas: []string{schema}}
	a := uniqueTenant(t, "a")

	if got, err := countAs(t, d, a, table); err != nil || got != 1 {
		t.Fatalf("tenant a sees %d rows (err %v), want 1", got, err)
	}
	if err := d.VerifyAll(t.Context(), opts); err != nil {
		t.Fatalf("VerifyAll before the fault: %v", err)
	}

	// The fault: the tenant role inherits the central one, and with it
	// the central policy.
	execSchema(t, []string{`REVOKE ` + roles.q(roles.central) + ` FROM ` + roles.q(roles.tenant)},
		[]string{`GRANT ` + roles.q(roles.central) + ` TO ` + roles.q(roles.tenant)})
	if got, err := countAs(t, d, a, table); err != nil || got != 2 {
		t.Fatalf("tenant a sees %d rows (err %v), want 2: the exposure this test is about", got, err)
	}
	const fix = `(REVOKE verify_inherit_admin FROM verify_inherit_app)`
	if err := d.VerifyAll(t.Context(), opts); err == nil || !strings.Contains(err.Error(), fix) {
		t.Fatalf("VerifyAll must report the membership with its fix, got %v", err)
	}
	if err := d.Verify(t.Context(), table); err == nil || !strings.Contains(err.Error(), fix) {
		t.Fatalf("Verify must report the membership with its fix, got %v", err)
	}
	// On the empty table the probes have nothing to measure, so this
	// finding is the only report: before the check, Verify passed here.
	if err := d.Verify(t.Context(), empty); err == nil || !strings.Contains(err.Error(), fix) {
		t.Fatalf("Verify must report the membership on an empty table, got %v", err)
	}

	// The fix clears it.
	execSchema(t, nil, []string{`REVOKE ` + roles.q(roles.central) + ` FROM ` + roles.q(roles.tenant)})
	if got, err := countAs(t, d, a, table); err != nil || got != 1 {
		t.Fatalf("tenant a sees %d rows after the fix (err %v), want 1", got, err)
	}
	if err := d.VerifyAll(t.Context(), opts); err != nil {
		t.Fatalf("VerifyAll after the fix: %v", err)
	}

	if serverVersion(t) < 160000 {
		return // the INHERIT option of a membership arrived in PostgreSQL 16
	}
	// A membership granted without INHERIT gives the tenant role none of
	// the central role's privileges, so the central policy does not
	// apply. That is a decision, pinned: only what a role can use without
	// SET ROLE is read as reaching it.
	execSchema(t, []string{`REVOKE ` + roles.q(roles.central) + ` FROM ` + roles.q(roles.tenant)},
		[]string{`GRANT ` + roles.q(roles.central) + ` TO ` + roles.q(roles.tenant) + ` WITH INHERIT FALSE, SET TRUE`})
	if got, err := countAs(t, d, a, table); err != nil || got != 1 {
		t.Fatalf("tenant a sees %d rows through a membership without INHERIT (err %v), want 1", got, err)
	}
	if err := d.VerifyAll(t.Context(), opts); err != nil {
		t.Fatalf("VerifyAll on a membership without INHERIT: %v", err)
	}
}

// TestVerifyRejectsAMembershipWithoutSet: a transaction switches into the
// tenant role with set_config('role'), and from PostgreSQL 16 the server
// refuses that for a membership granted without the SET option. Verify
// asked whether the login was a member, which such a grant still makes it,
// and passed; the service failed at its first transaction instead.
func TestVerifyRejectsAMembershipWithoutSet(t *testing.T) {
	requireDB(t)
	requireServer(t, 160000, "the SET option of a membership")
	roles, d, table := scratchTenantTable(t, "verify_set_option")
	schema := strings.SplitN(table, ".", 2)[0]
	// An empty table gives the end-to-end probes nothing to measure, so
	// on it the membership is the whole report.
	createScratchTable(t, roles, schema, "empty")
	empty := schema + ".empty"
	opts := tenancy.VerifyOptions{Schemas: []string{schema}}
	a := uniqueTenant(t, "a")
	grant := func(option string) string {
		return `GRANT ` + roles.q(roles.tenant) + ` TO ` + roles.q(roles.login) + option
	}
	finding := `tenancy: verify: role "` + roles.tenant + `" is granted to "` + roles.login + `" without the SET option; SET ROLE will fail at runtime (GRANT ` + roles.tenant + ` TO ` + roles.login + ` WITH SET TRUE)`

	if got, err := countAs(t, d, a, table); err != nil || got != 1 {
		t.Fatalf("tenant a sees %d rows (err %v), want 1", got, err)
	}
	if err := d.VerifyAll(t.Context(), opts); err != nil {
		t.Fatalf("VerifyAll before the fault: %v", err)
	}

	// The fault: the membership stays, the right to switch into it goes.
	execSchema(t, nil, []string{grant(` WITH SET FALSE`)})
	if _, err := countAs(t, d, a, table); err == nil || !strings.Contains(err.Error(), `permission denied to set role "`+roles.tenant+`"`) {
		t.Fatalf("a tenant transaction through a membership without SET: %v, want the refusal", err)
	}
	if err := d.VerifyAll(t.Context(), opts); err == nil || !strings.Contains(err.Error(), finding) {
		t.Fatalf("VerifyAll must report the membership with its fix, got %v", err)
	}
	if err := d.Verify(t.Context(), table); err == nil || !strings.Contains(err.Error(), finding) {
		t.Fatalf("Verify must report the membership with its fix, got %v", err)
	}
	if err := d.Verify(t.Context(), empty); err == nil || err.Error() != finding {
		t.Fatalf("Verify on an empty table must report the membership alone, got %v", err)
	}

	// Running the README's GRANT again is not the fix: a grant that omits
	// the option leaves an existing membership as it is.
	execSchema(t, nil, []string{grant(``)})
	if err := d.Verify(t.Context(), empty); err == nil || err.Error() != finding {
		t.Fatalf("Verify after a plain GRANT, want the membership still reported, got %v", err)
	}

	// The fix clears it.
	execSchema(t, nil, []string{grant(` WITH SET TRUE`)})
	if got, err := countAs(t, d, a, table); err != nil || got != 1 {
		t.Fatalf("tenant a sees %d rows after the fix (err %v), want 1", got, err)
	}
	if err := d.Verify(t.Context(), empty); err != nil {
		t.Fatalf("Verify after the fix: %v", err)
	}
	if err := d.VerifyAll(t.Context(), opts); err != nil {
		t.Fatalf("VerifyAll after the fix: %v", err)
	}

	// A membership without INHERIT is not reported. That is a decision,
	// pinned: the right to switch is what a transaction needs, and SET is
	// what the server asks for it.
	execSchema(t, []string{`REVOKE ` + roles.q(roles.tenant) + ` FROM ` + roles.q(roles.login)},
		[]string{grant(` WITH INHERIT FALSE, SET TRUE`)})
	if got, err := countAs(t, d, a, table); err != nil || got != 1 {
		t.Fatalf("tenant a sees %d rows through a membership without INHERIT (err %v), want 1", got, err)
	}
	if err := d.VerifyAll(t.Context(), opts); err != nil {
		t.Fatalf("VerifyAll on a membership without INHERIT: %v", err)
	}
}

// TestVerifyRejectsATruncateGrant: TRUNCATE is not subject to row-level
// security. With the privilege, one statement inside a tenant transaction
// empties the table of every tenant's rows, and the restrictive policy
// that denies the bare login does not reach it either. A grant on one
// partition alone is enough for that partition, and a shared table is
// still a table the roles must not empty.
func TestVerifyRejectsATruncateGrant(t *testing.T) {
	requireDB(t)

	t.Run("granted to the tenant role", func(t *testing.T) {
		roles, d, table := scratchTenantTable(t, "verify_truncate_tenant")
		schema := strings.SplitN(table, ".", 2)[0]
		opts := tenancy.VerifyOptions{Schemas: []string{schema}}
		a := uniqueTenant(t, "a")
		const fix = `(REVOKE TRUNCATE ON verify_truncate_tenant.widgets FROM verify_truncate_tenant_app)`

		if err := truncateAs(t, d, a, table); err == nil {
			t.Fatal("the tenant role truncated the table without the grant")
		}
		execSchema(t, nil, []string{`GRANT TRUNCATE ON ` + table + ` TO ` + roles.q(roles.tenant)})
		if err := truncateAs(t, d, a, table); err != nil {
			t.Fatalf("the tenant role could not truncate with the grant: %v", err)
		}
		if got := superCount(t, table); got != 0 {
			t.Fatalf("the table holds %d rows after the tenant role truncated it, want 0", got)
		}
		if err := d.VerifyAll(t.Context(), opts); err == nil || !strings.Contains(err.Error(), fix) {
			t.Fatalf("VerifyAll must report the grant with its fix, got %v", err)
		}
		if err := d.Verify(t.Context(), table); err == nil || !strings.Contains(err.Error(), fix) {
			t.Fatalf("Verify must report the grant with its fix, got %v", err)
		}

		// The fix clears it.
		execSchema(t, nil, []string{`REVOKE TRUNCATE ON ` + table + ` FROM ` + roles.q(roles.tenant)})
		for _, prefix := range []string{"a", "b"} {
			insertThrough(t, d, table, uniqueTenant(t, prefix), prefix+"1")
		}
		if err := truncateAs(t, d, a, table); err == nil {
			t.Fatal("the tenant role truncated the table after the REVOKE")
		}
		if err := d.VerifyAll(t.Context(), opts); err != nil {
			t.Fatalf("VerifyAll after the fix: %v", err)
		}
	})

	t.Run("granted to the central role", func(t *testing.T) {
		roles, d, table := scratchTenantTable(t, "verify_truncate_central")
		schema := strings.SplitN(table, ".", 2)[0]
		execSchema(t, nil, []string{`GRANT TRUNCATE ON ` + table + ` TO ` + roles.q(roles.central)})
		const fix = `(REVOKE TRUNCATE ON verify_truncate_central.widgets FROM verify_truncate_central_admin)`
		if err := d.VerifyAll(t.Context(), tenancy.VerifyOptions{Schemas: []string{schema}}); err == nil || !strings.Contains(err.Error(), fix) {
			t.Fatalf("VerifyAll must report the central role's grant with its fix, got %v", err)
		}
	})

	t.Run("granted to the login role", func(t *testing.T) {
		// The bare login gets no protection from the deny, or from
		// holding no SELECT: TRUNCATE consults neither a policy nor any
		// privilege but its own.
		roles, d, table := scratchTenantTable(t, "verify_truncate_login")
		schema := strings.SplitN(table, ".", 2)[0]
		opts := tenancy.VerifyOptions{Schemas: []string{schema}}
		const fix = `(REVOKE TRUNCATE ON verify_truncate_login.widgets FROM verify_truncate_login_login)`

		if _, err := roles.pool.Exec(t.Context(), `SELECT 1 FROM `+table); err == nil || !strings.Contains(err.Error(), "SQLSTATE 42501") {
			t.Fatalf("the NOINHERIT bare login reading %s: %v, want the refusal", table, err)
		}
		execSchema(t, nil, []string{`GRANT TRUNCATE ON ` + table + ` TO ` + roles.q(roles.login)})
		if _, err := roles.pool.Exec(t.Context(), `TRUNCATE `+table); err != nil {
			t.Fatalf("the bare login could not truncate with the grant: %v", err)
		}
		if got := superCount(t, table); got != 0 {
			t.Fatalf("the table holds %d rows after the bare login truncated it, want 0", got)
		}
		if err := d.VerifyAll(t.Context(), opts); err == nil || !strings.Contains(err.Error(), fix) {
			t.Fatalf("VerifyAll must report the login role's grant with its fix, got %v", err)
		}
	})

	t.Run("granted on one partition", func(t *testing.T) {
		roles := newScratchRoles(t, "verify_truncate_partition")
		const schema = "verify_truncate_partition"
		newSchema(t, schema)
		a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
		createPartitionedTableWith(t, schema, "events", map[string][]string{"events_a": {string(a)}, "events_b": {string(b)}}, roles.tableDDL)
		// The partitions carry their own flags, as the reference setup
		// requires, so that only the grant is wrong here.
		execSchema(t, nil, []string{
			`ALTER TABLE verify_truncate_partition.events_a ENABLE ROW LEVEL SECURITY`,
			`ALTER TABLE verify_truncate_partition.events_a FORCE ROW LEVEL SECURITY`,
			`ALTER TABLE verify_truncate_partition.events_b ENABLE ROW LEVEL SECURITY`,
			`ALTER TABLE verify_truncate_partition.events_b FORCE ROW LEVEL SECURITY`,
		})
		d := tenancy.New(roles.pool, roles.cfg)
		const table = schema + ".events"
		insertThrough(t, d, table, a, "a1")
		insertThrough(t, d, table, b, "b1")
		opts := tenancy.VerifyOptions{Schemas: []string{schema}}
		const fix = `(REVOKE TRUNCATE ON verify_truncate_partition.events_a FROM verify_truncate_partition_app)`

		if err := d.VerifyAll(t.Context(), opts); err != nil {
			t.Fatalf("VerifyAll before the fault: %v", err)
		}
		execSchema(t, nil, []string{`GRANT TRUNCATE ON ` + schema + `.events_a TO ` + roles.q(roles.tenant)})
		if err := truncateAs(t, d, a, schema+".events_a"); err != nil {
			t.Fatalf("the tenant role could not truncate the partition by name with a grant on it alone: %v", err)
		}
		if got := superCount(t, table); got != 1 {
			t.Fatalf("the partitioned table holds %d rows after its partition was truncated, want 1", got)
		}
		if err := d.VerifyAll(t.Context(), opts); err == nil || !strings.Contains(err.Error(), fix) {
			t.Fatalf("VerifyAll must report the partition's grant with its fix, got %v", err)
		}
		if err := d.Verify(t.Context(), table); err == nil || !strings.Contains(err.Error(), fix) {
			t.Fatalf("Verify must report the partition's grant with its fix, got %v", err)
		}
	})

	t.Run("granted on a shared table", func(t *testing.T) {
		const schema = "verify_truncate_shared"
		scratchSchema(t, schema)
		execSchema(t, nil, []string{
			`CREATE TABLE verify_truncate_shared.countries (id text PRIMARY KEY)`,
			`GRANT TRUNCATE ON verify_truncate_shared.countries TO tenant_app`,
		})
		opts := tenancy.VerifyOptions{Schemas: []string{schema}, Shared: []string{"countries"}}
		const fix = `(REVOKE TRUNCATE ON verify_truncate_shared.countries FROM tenant_app)`

		if err := truncateAs(t, db, uniqueTenant(t, "a"), schema+".countries"); err != nil {
			t.Fatalf("the tenant role could not truncate the shared table with the grant: %v", err)
		}
		if err := db.VerifyAll(t.Context(), opts); err == nil || !strings.Contains(err.Error(), fix) {
			t.Fatalf("VerifyAll must report the grant on the shared table with its fix, got %v", err)
		}
	})
}

// TestVerifyRejectsABypassRole: under SET ROLE the server decides what a
// policy lets through as the switched-to role. A tenant role with
// BYPASSRLS, or made a superuser, reads every tenant's rows while the
// login role passes every check Verify made on it.
func TestVerifyRejectsABypassRole(t *testing.T) {
	requireDB(t)

	for _, tc := range []struct {
		name, key, fault, fix string
	}{
		{"BYPASSRLS", "bypassrls", ` BYPASSRLS`, ` NOBYPASSRLS`},
		{"superuser", "superuser", ` SUPERUSER`, ` NOSUPERUSER`},
	} {
		t.Run(tc.name+" on the tenant role", func(t *testing.T) {
			roles, d, table := scratchTenantTable(t, "verify_bypass_"+tc.key)
			schema := strings.SplitN(table, ".", 2)[0]
			// An empty table gives the end-to-end probes nothing to
			// measure, so only this check reports the attribute on it.
			createScratchTable(t, roles, schema, "empty")
			empty := schema + ".empty"
			opts := tenancy.VerifyOptions{Schemas: []string{schema}}
			a := uniqueTenant(t, "a")
			fix := `(ALTER ROLE ` + roles.tenant + tc.fix + `)`

			if got, err := countAs(t, d, a, table); err != nil || got != 1 {
				t.Fatalf("tenant a sees %d rows (err %v), want 1", got, err)
			}
			execSchema(t,
				[]string{`ALTER ROLE ` + roles.q(roles.tenant) + tc.fix},
				[]string{`ALTER ROLE ` + roles.q(roles.tenant) + tc.fault})
			if got, err := countAs(t, d, a, table); err != nil || got != 2 {
				t.Fatalf("tenant a sees %d rows (err %v), want 2: the exposure this test is about", got, err)
			}
			if err := d.VerifyAll(t.Context(), opts); err == nil || !strings.Contains(err.Error(), fix) {
				t.Fatalf("VerifyAll must report the role with its fix, got %v", err)
			}
			if err := d.Verify(t.Context(), table); err == nil || !strings.Contains(err.Error(), fix) {
				t.Fatalf("Verify must report the role with its fix, got %v", err)
			}
			if err := d.Verify(t.Context(), empty); err == nil || !strings.Contains(err.Error(), fix) {
				t.Fatalf("Verify must report the role on an empty table, got %v", err)
			}

			// The fix clears it.
			execSchema(t, nil, []string{`ALTER ROLE ` + roles.q(roles.tenant) + tc.fix})
			if got, err := countAs(t, d, a, table); err != nil || got != 1 {
				t.Fatalf("tenant a sees %d rows after the fix (err %v), want 1", got, err)
			}
			if err := d.VerifyAll(t.Context(), opts); err != nil {
				t.Fatalf("VerifyAll after the fix: %v", err)
			}
		})
	}

	t.Run("BYPASSRLS on the central role", func(t *testing.T) {
		// The central role reads every row through its own policy, so
		// the attribute changes nothing that a count can show; it is
		// reported all the same, because it stops the policy from being
		// what stands between a central transaction and the rows.
		roles, d, table := scratchTenantTable(t, "verify_bypass_central")
		schema := strings.SplitN(table, ".", 2)[0]
		execSchema(t,
			[]string{`ALTER ROLE ` + roles.q(roles.central) + ` NOBYPASSRLS`},
			[]string{`ALTER ROLE ` + roles.q(roles.central) + ` BYPASSRLS`})
		const fix = `(ALTER ROLE verify_bypass_central_admin NOBYPASSRLS)`
		if err := d.VerifyAll(t.Context(), tenancy.VerifyOptions{Schemas: []string{schema}}); err == nil || !strings.Contains(err.Error(), fix) {
			t.Fatalf("VerifyAll must report the central role with its fix, got %v", err)
		}
	})
}

// TestVerifyRejectsAnOwner: only an owner may switch row-level security
// off or drop its policies, and a role that holds the owner's privileges
// is an owner for that. Inside the transaction that then reads the table,
// a tenant role that owns it — or is a member of the role that does, with
// INHERIT — turns the protection off and reads every row, FORCE
// notwithstanding. A member without INHERIT holds none of those
// privileges and is refused.
func TestVerifyRejectsAnOwner(t *testing.T) {
	requireDB(t)

	t.Run("the tenant role", func(t *testing.T) {
		roles, d, table := scratchTenantTable(t, "verify_owner_tenant")
		schema := strings.SplitN(table, ".", 2)[0]
		opts := tenancy.VerifyOptions{Schemas: []string{schema}}
		a := uniqueTenant(t, "a")
		owner := ownerOf(t, table)
		finding := `role "` + roles.tenant + `" owns ` + table

		// With FORCE still on, the owner is subject to the policies.
		execSchema(t, []string{ownerIs(table, owner)}, []string{ownerIs(table, roles.tenant)})
		if got, err := rowsAfter(t, d, a, table, `SELECT 1`); err != nil || got != 1 {
			t.Fatalf("the owner sees %d rows with FORCE on (err %v), want 1", got, err)
		}
		got, err := rowsAfter(t, d, a, table, `ALTER TABLE `+table+` NO FORCE ROW LEVEL SECURITY`)
		if err != nil || got != 2 {
			t.Fatalf("the owner sees %d rows after switching FORCE off (err %v), want 2: the exposure this test is about", got, err)
		}
		if err := d.VerifyAll(t.Context(), opts); err == nil || !strings.Contains(err.Error(), finding) {
			t.Fatalf("VerifyAll must report the owner, got %v", err)
		}
		if err := d.Verify(t.Context(), table); err == nil || !strings.Contains(err.Error(), finding) {
			t.Fatalf("Verify must report the owner, got %v", err)
		}

		// The fix clears it. A transfer of ownership carries the grants
		// made to the owner along with it, so the tenant role's grant
		// left with the ownership and is given back.
		execSchema(t, nil, append([]string{ownerIs(table, owner)}, roles.grants(schema, "widgets")...))
		if _, err := rowsAfter(t, d, a, table, `ALTER TABLE `+table+` NO FORCE ROW LEVEL SECURITY`); err == nil {
			t.Fatal("the tenant role switched FORCE off on a table it no longer owns")
		}
		if err := d.VerifyAll(t.Context(), opts); err != nil {
			t.Fatalf("VerifyAll after the fix: %v", err)
		}
	})

	t.Run("a member of the owner", func(t *testing.T) {
		requireServer(t, 160000, "the INHERIT option of a membership")
		roles, d, table := scratchTenantTable(t, "verify_owner_member")
		schema := strings.SplitN(table, ".", 2)[0]
		opts := tenancy.VerifyOptions{Schemas: []string{schema}}
		a := uniqueTenant(t, "a")
		owner := ownerOf(t, table)
		migration := "verify_owner_member_migrator"
		switchOff := `ALTER TABLE ` + table + ` DISABLE ROW LEVEL SECURITY`

		execSchema(t,
			[]string{ownerIs(table, owner), `REVOKE ` + roles.q(migration) + ` FROM ` + roles.q(roles.tenant), `DROP ROLE IF EXISTS ` + roles.q(migration)},
			[]string{`CREATE ROLE ` + roles.q(migration) + ` NOLOGIN`, ownerIs(table, migration),
				`GRANT ` + roles.q(migration) + ` TO ` + roles.q(roles.tenant)})
		if got, err := rowsAfter(t, d, a, table, switchOff); err != nil || got != 2 {
			t.Fatalf("a member of the owner sees %d rows after disabling row-level security (err %v), want 2: the exposure this test is about", got, err)
		}
		fix := `(REVOKE ` + migration + ` FROM ` + roles.tenant + `)`
		if err := d.VerifyAll(t.Context(), opts); err == nil || !strings.Contains(err.Error(), fix) {
			t.Fatalf("VerifyAll must report the membership in the owner with its fix, got %v", err)
		}
		if err := d.Verify(t.Context(), table); err == nil || !strings.Contains(err.Error(), fix) {
			t.Fatalf("Verify must report the membership in the owner with its fix, got %v", err)
		}

		// The fix clears it.
		execSchema(t, nil, []string{`REVOKE ` + roles.q(migration) + ` FROM ` + roles.q(roles.tenant)})
		if _, err := rowsAfter(t, d, a, table, switchOff); err == nil {
			t.Fatal("the tenant role disabled row-level security on a table whose owner it left")
		}
		if err := d.VerifyAll(t.Context(), opts); err != nil {
			t.Fatalf("VerifyAll after the fix: %v", err)
		}

		// A membership without INHERIT holds none of the owner's
		// privileges: the server refuses the statement, and nothing is
		// reported. That is a decision, pinned: a role owns a relation
		// when the owner's privileges are its own without SET ROLE, which
		// is how the server itself decides ownership.
		execSchema(t, []string{`REVOKE ` + roles.q(migration) + ` FROM ` + roles.q(roles.tenant)},
			[]string{`GRANT ` + roles.q(migration) + ` TO ` + roles.q(roles.tenant) + ` WITH INHERIT FALSE, SET TRUE`})
		if _, err := rowsAfter(t, d, a, table, switchOff); err == nil {
			t.Fatal("a member without INHERIT disabled row-level security")
		}
		if err := d.VerifyAll(t.Context(), opts); err != nil {
			t.Fatalf("VerifyAll on a membership without INHERIT: %v", err)
		}
	})

	t.Run("the login role", func(t *testing.T) {
		roles, d, table := scratchTenantTable(t, "verify_owner_login")
		schema := strings.SplitN(table, ".", 2)[0]
		opts := tenancy.VerifyOptions{Schemas: []string{schema}}
		owner := ownerOf(t, table)
		finding := `role "` + roles.login + `" owns ` + table

		execSchema(t, []string{ownerIs(table, owner)}, []string{ownerIs(table, roles.login)})
		// On a connection that switched into no role, where the deny is
		// the only protection.
		got, err := bareRowsAfter(t, roles.pool, table, `ALTER TABLE `+table+` NO FORCE ROW LEVEL SECURITY`)
		if err != nil || got != 2 {
			t.Fatalf("the bare login sees %d rows after switching FORCE off (err %v), want 2: the exposure this test is about", got, err)
		}
		if err := d.VerifyAll(t.Context(), opts); err == nil || !strings.Contains(err.Error(), finding) {
			t.Fatalf("VerifyAll must report the owner, got %v", err)
		}
		if err := d.Verify(t.Context(), table); err == nil || !strings.Contains(err.Error(), finding) {
			t.Fatalf("Verify must report the owner, got %v", err)
		}

		// The fix clears it, grants included, as for the tenant role.
		execSchema(t, nil, append([]string{ownerIs(table, owner)}, roles.grants(schema, "widgets")...))
		if _, err := bareRowsAfter(t, roles.pool, table, `ALTER TABLE `+table+` NO FORCE ROW LEVEL SECURITY`); err == nil {
			t.Fatal("the bare login switched FORCE off on a table it no longer owns")
		}
		if err := d.VerifyAll(t.Context(), opts); err != nil {
			t.Fatalf("VerifyAll after the fix: %v", err)
		}
	})

	t.Run("a view", func(t *testing.T) {
		requireServer(t, 150000, "security_invoker views")
		// Ownership of a view gives no rows away: made a non-invoker
		// view, it would run as its owner, the tenant role, which the
		// policies still bind. It is reported all the same — the roles
		// that run request code own nothing in the verified schemas. The
		// view is an invoker view, so that the owner is all it reports.
		const schema = "verify_owner_view"
		scratchSchema(t, schema)
		createTable(t, schema, "widgets")
		execSchema(t, nil, []string{
			`CREATE VIEW verify_owner_view.names WITH (security_invoker = true) AS SELECT tenant_id, name FROM verify_owner_view.widgets`,
			`ALTER TABLE verify_owner_view.names OWNER TO tenant_app`,
		})
		err := db.VerifyAll(t.Context(), tenancy.VerifyOptions{Schemas: []string{schema}})
		if err == nil || !strings.Contains(err.Error(), `role "tenant_app" owns verify_owner_view.names`) {
			t.Fatalf("VerifyAll must report the view's owner, got %v", err)
		}
	})
}

// TestVerifyRejectsATableWithoutTheBareLoginDeny: a login created with the
// default INHERIT matches the permissive policies through its memberships,
// and the restrictive policy written for it is the only thing between a
// query that skips the role switch and every row. Dropping it fails open.
// A deny written for a role the login inherits does the same work, and
// passes. The reference login is NOINHERIT and reaches no table at all, so
// the case is built on scratch roles whose login is made to inherit, and
// login_inherits, which reports exactly that, is skipped.
func TestVerifyRejectsATableWithoutTheBareLoginDeny(t *testing.T) {
	requireDB(t)
	const schema = "verify_deny"
	roles, d, table := scratchTenantTable(t, schema)
	inheriting(t, roles)
	skip := []tenancy.Check{tenancy.CheckLoginInherits}
	opts := tenancy.VerifyOptions{Schemas: []string{schema}, Skip: skip}

	if got := bareSees(t, roles.pool, table); got != 0 {
		t.Fatalf("the bare login sees %d rows through the deny, want 0", got)
	}
	if err := d.VerifyAll(t.Context(), opts); err != nil {
		t.Fatalf("VerifyAll before the fault: %v", err)
	}

	// The fault: the deny is dropped.
	deny := scratchPolicy(t, roles, schema, "widgets", "bare_login_deny")
	execSchema(t, nil, []string{`DROP POLICY bare_login_deny ON ` + table})
	if got := bareSees(t, roles.pool, table); got != 2 {
		t.Fatalf("the bare login sees %d rows without the deny, want 2: the exposure this test is about", got)
	}
	const fix = `AS RESTRICTIVE TO verify_deny_login USING (false)`
	if err := d.VerifyAll(t.Context(), opts); err == nil || !strings.Contains(err.Error(), fix) {
		t.Fatalf("VerifyAll must report the missing deny with its fix, got %v", err)
	}
	if err := d.VerifyAll(t.Context(), tenancy.VerifyOptions{Tables: []string{table}, Skip: skip}); err == nil || !strings.Contains(err.Error(), fix) {
		t.Fatalf("Verify must report the missing deny with its fix, got %v", err)
	}

	// The fix closes it again.
	execSchema(t, nil, []string{deny})
	if got := bareSees(t, roles.pool, table); got != 0 {
		t.Fatalf("the bare login sees %d rows after the fix, want 0", got)
	}
	if err := d.VerifyAll(t.Context(), opts); err != nil {
		t.Fatalf("VerifyAll after the fix: %v", err)
	}

	// A policy applies to a role through membership, so a deny written
	// for a group the login belongs to keeps the login out as well. The
	// check reads it the way the server applies it.
	group := "verify_deny_logins"
	execSchema(t,
		[]string{`DROP POLICY IF EXISTS group_deny ON ` + table, `DROP ROLE IF EXISTS ` + group},
		[]string{
			`CREATE ROLE ` + group + ` NOLOGIN`,
			`GRANT ` + group + ` TO ` + roles.login,
			`DROP POLICY bare_login_deny ON ` + table,
			`CREATE POLICY group_deny ON ` + table + ` AS RESTRICTIVE TO ` + group + ` USING (false)`,
		})
	if got := bareSees(t, roles.pool, table); got != 0 {
		t.Fatalf("the bare login sees %d rows through a deny written for a group it belongs to, want 0", got)
	}
	if err := d.VerifyAll(t.Context(), opts); err != nil {
		t.Fatalf("VerifyAll on a deny written for a group the login belongs to: %v", err)
	}
}

// TestVerifyReadsPoliciesInTheResolvedSchema: a plain table name is
// resolved through the login's search_path, and the policies were then
// read by table name alone, in every schema at once. A same-named table
// elsewhere that carried the policy the resolved table lacked satisfied
// the check: Verify passed on the bare name while the table it named
// failed open. The schema-qualified name was always answered rightly, and
// so was VerifyAll. Each case confirms the exposure, requires the finding
// under the bare name as under the qualified one, and requires the fix to
// clear it.
func TestVerifyReadsPoliciesInTheResolvedSchema(t *testing.T) {
	requireDB(t)

	for _, tc := range []struct {
		name   string
		policy string // dropped from the table the bare name resolves to; the other table keeps it
		// reads measures the exposure: what the role at risk sees of the
		// table the bare name resolves to.
		reads           func(t *testing.T, roles scratchRoles, d *tenancy.DB, schema string, tenant tenancy.TenantID) int64
		exposed, closed int64 // what it reads without the policy, and with it back
		// finding is how the finding reads from " has" on, written for
		// the roles of this case.
		finding func(roles scratchRoles) string
	}{
		{
			// No deny for the bare login on the resolved table: code that
			// skips the role switch reads every row of it.
			name:   "without the bare-login deny",
			policy: "bare_login_deny",
			reads: func(t *testing.T, roles scratchRoles, _ *tenancy.DB, _ string, _ tenancy.TenantID) int64 {
				return bareSees(t, roles.pool, "widgets")
			},
			exposed: 2,
			closed:  0,
			finding: func(r scratchRoles) string {
				return ` has no restrictive policy that denies the login role "` + r.login + `" every command: a query that skips the role switch matches`
			},
		},
		{
			// No tenant policy on the resolved table: the tenant role sees
			// nothing of it, and the finding that says so was answered by
			// the other table's policy.
			name:   "without the tenant policy",
			policy: "tenant_isolation",
			reads: func(t *testing.T, _ scratchRoles, d *tenancy.DB, schema string, tenant tenancy.TenantID) int64 {
				n, err := countAs(t, d, tenant, schema+".widgets")
				if err != nil {
					t.Fatalf("the tenant role reading %s.widgets: %v", schema, err)
				}
				return n
			},
			exposed: 0,
			closed:  1,
			finding: func(r scratchRoles) string {
				return ` has no policy for role "` + r.tenant + `", so the role sees nothing (CREATE POLICY ... TO ` + r.tenant + `)`
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := "verify_scope_" + tc.policy
			roles := newScratchRoles(t, prefix)
			// The bare login reaches the table only through what it
			// inherits, which login_inherits reports on its own.
			var skip []tenancy.Check
			if tc.policy == "bare_login_deny" {
				inheriting(t, roles)
				skip = []tenancy.Check{tenancy.CheckLoginInherits}
			}
			a, b := prefix+"_a", prefix+"_b"
			newSchema(t, a)
			newSchema(t, b)
			createScratchTable(t, roles, a, "widgets")
			createScratchTable(t, roles, b, "widgets")
			// The login's search_path settles which table a bare name is,
			// for Verify and for code that bypasses the package alike. The
			// setting goes with the role, and the role with the test.
			execSchema(t, nil, []string{`ALTER ROLE ` + roles.q(roles.login) + ` SET search_path TO ` + a})

			d := tenancy.New(roles.pool, roles.cfg)
			tenant, other := uniqueTenant(t, "a"), uniqueTenant(t, "b")
			for _, schema := range []string{a, b} {
				insertThrough(t, d, schema+".widgets", tenant, "a1")
				insertThrough(t, d, schema+".widgets", other, "b1")
			}
			// A bare name is the table in a, on the login's connections.
			var resolves string
			if err := roles.pool.QueryRow(t.Context(), `SELECT n.nspname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.oid = to_regclass($1)`, "widgets").Scan(&resolves); err != nil || resolves != a {
				t.Fatalf("the bare name widgets resolves to schema %q (err %v), want %s", resolves, err, a)
			}

			resolved, elsewhere := a+".widgets", b+".widgets"
			opts := tenancy.VerifyOptions{Schemas: []string{a}, Skip: skip}
			verify := func(name string) error {
				return d.VerifyAll(t.Context(), tenancy.VerifyOptions{Tables: []string{name}, Skip: skip})
			}
			for _, name := range []string{"widgets", resolved, elsewhere} {
				if err := verify(name); err != nil {
					t.Fatalf("Verify on %s before the fault: %v", name, err)
				}
			}

			// The fault: the policy leaves the table the bare name resolves
			// to, and stays on the other one.
			execSchema(t, nil, []string{`DROP POLICY ` + tc.policy + ` ON ` + resolved})
			if got := tc.reads(t, roles, d, a, tenant); got != tc.exposed {
				t.Fatalf("with %s dropped the role at risk reads %d rows, want %d: the exposure this test is about", tc.policy, got, tc.exposed)
			}

			// Every way of naming the table reports it, the bare name
			// included.
			if err := verify("widgets"); err == nil || !strings.Contains(err.Error(), `table "widgets"`+tc.finding(roles)) {
				t.Fatalf("Verify on the bare name must report the missing %s, got %v", tc.policy, err)
			}
			if err := verify(resolved); err == nil || !strings.Contains(err.Error(), `table "`+resolved+`"`+tc.finding(roles)) {
				t.Fatalf("Verify on the qualified name must report the missing %s, got %v", tc.policy, err)
			}
			if err := d.VerifyAll(t.Context(), opts); err == nil || !strings.Contains(err.Error(), `table "`+resolved+`"`+tc.finding(roles)) {
				t.Fatalf("VerifyAll must report the missing %s, got %v", tc.policy, err)
			}
			// The other table keeps every policy, and is not reported.
			if err := verify(elsewhere); err != nil {
				t.Fatalf("Verify on %s, which keeps every policy: %v", elsewhere, err)
			}

			// The fix clears it.
			execSchema(t, nil, []string{scratchPolicy(t, roles, a, "widgets", tc.policy)})
			if got := tc.reads(t, roles, d, a, tenant); got != tc.closed {
				t.Fatalf("with %s back the role at risk reads %d rows, want %d", tc.policy, got, tc.closed)
			}
			for _, name := range []string{"widgets", resolved, elsewhere} {
				if err := verify(name); err != nil {
					t.Fatalf("Verify on %s after the fix: %v", name, err)
				}
			}
			if err := d.VerifyAll(t.Context(), opts); err != nil {
				t.Fatalf("VerifyAll after the fix: %v", err)
			}
		})
	}
}

// TestVerifyDoesNotReportAnotherSchemasPolicies is the same lookup seen
// from the other side. By table name alone, a policy bound TO PUBLIC on
// the same-named table elsewhere was counted against the table a bare
// name resolved to, which carried none: Verify failed a table that was in
// order and prescribed a fix for a policy it did not have. The table that
// does have it is reported when it is named.
func TestVerifyDoesNotReportAnotherSchemasPolicies(t *testing.T) {
	requireDB(t)
	roles := newScratchRoles(t, "verify_scope_public")
	a, b := "verify_scope_public_a", "verify_scope_public_b"
	newSchema(t, a)
	newSchema(t, b)
	createScratchTable(t, roles, a, "widgets")
	createScratchTable(t, roles, b, "widgets")
	// The bare name is the table in a, as in the test above.
	execSchema(t, nil, []string{`ALTER ROLE ` + roles.q(roles.login) + ` SET search_path TO ` + a})

	d := tenancy.New(roles.pool, roles.cfg)
	tenant, other := uniqueTenant(t, "a"), uniqueTenant(t, "b")
	for _, schema := range []string{a, b} {
		insertThrough(t, d, schema+".widgets", tenant, "a1")
		insertThrough(t, d, schema+".widgets", other, "b1")
	}

	// The fault, on the table the bare name does not resolve to: a policy
	// bound TO PUBLIC applies to every role, the tenant role included.
	execSchema(t,
		[]string{`DROP POLICY IF EXISTS anyone ON ` + b + `.widgets`},
		[]string{`CREATE POLICY anyone ON ` + b + `.widgets TO PUBLIC USING (true)`})
	if got, err := countAs(t, d, tenant, b+".widgets"); err != nil || got != 2 {
		t.Fatalf("tenant a reads %d rows of %s.widgets through a policy bound TO PUBLIC (err %v), want 2: the exposure this test is about", got, b, err)
	}
	if err := d.Verify(t.Context(), b+".widgets"); err == nil || !strings.Contains(err.Error(), `table "`+b+`.widgets" has a policy bound TO PUBLIC`) {
		t.Fatalf("Verify must report the policy bound TO PUBLIC on the table that carries it, got %v", err)
	}
	if err := d.Verify(t.Context(), "widgets"); err != nil {
		t.Fatalf("Verify on the bare name must pass, since %s.widgets carries no policy bound TO PUBLIC, got %v", a, err)
	}

	// The fix clears it.
	execSchema(t, nil, []string{`DROP POLICY anyone ON ` + b + `.widgets`})
	if got, err := countAs(t, d, tenant, b+".widgets"); err != nil || got != 1 {
		t.Fatalf("tenant a reads %d rows of %s.widgets after the fix (err %v), want 1", got, b, err)
	}
	for _, name := range []string{"widgets", a + ".widgets", b + ".widgets"} {
		if err := d.Verify(t.Context(), name); err != nil {
			t.Fatalf("Verify on %s after the fix: %v", name, err)
		}
	}
}

// TestVerifyReportsACentralMembershipWithoutSet: every check ran inside a
// central transaction, so a login that could not switch into the central
// role got the scope error and none of the findings that say why. The
// roles are read first now, in a transaction that switches into no role,
// and the run stops there with what it found.
func TestVerifyReportsACentralMembershipWithoutSet(t *testing.T) {
	requireDB(t)
	requireServer(t, 160000, "the SET option of a membership")
	ctx := t.Context()
	roles, d, table := scratchTenantTable(t, "verify_central_set")
	schema := strings.SplitN(table, ".", 2)[0]
	// An empty table gives the end-to-end probes nothing to measure.
	createScratchTable(t, roles, schema, "empty")
	empty := schema + ".empty"
	opts := tenancy.VerifyOptions{Schemas: []string{schema}}
	grant := func(option string) string {
		return `GRANT ` + roles.q(roles.central) + ` TO ` + roles.q(roles.login) + option
	}
	finding := `tenancy: verify: role "` + roles.central + `" is granted to "` + roles.login + `" without the SET option; SET ROLE will fail at runtime (GRANT ` + roles.central + ` TO ` + roles.login + ` WITH SET TRUE)`

	centralWorks := func() error {
		var one int
		return d.Central(ctx, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT 1`).Scan(&one)
		})
	}
	if err := centralWorks(); err != nil {
		t.Fatalf("a central transaction before the fault: %v", err)
	}
	if err := d.VerifyAll(ctx, opts); err != nil {
		t.Fatalf("VerifyAll before the fault: %v", err)
	}

	// The fault: the membership stays, the right to switch into it goes.
	execSchema(t, nil, []string{grant(` WITH SET FALSE`)})
	if err := centralWorks(); err == nil || !strings.Contains(err.Error(), `permission denied to set role "`+roles.central+`"`) {
		t.Fatalf("a central transaction through a membership without SET: %v, want the refusal", err)
	}

	// The finding, with its fix, and nothing else: there is nothing a
	// central transaction could add but the refusal itself.
	if err := d.VerifyAll(ctx, opts); err == nil || err.Error() != finding {
		t.Fatalf("VerifyAll must report the membership alone, with its fix, got %v", err)
	}
	for _, named := range []string{table, empty} {
		if err := d.Verify(ctx, named); err == nil || err.Error() != finding {
			t.Fatalf("Verify on %s must report the membership alone, with its fix, got %v", named, err)
		}
	}
	report, err := d.VerifyAllWithReport(ctx, opts)
	if err == nil || err.Error() != finding || report == nil {
		t.Fatalf("VerifyAllWithReport must report the membership and return a report, got %v", err)
	}
	want := tenancy.Finding{Check: tenancy.CheckRoleSetOption, Role: tenancy.RoleCentral, Outcome: tenancy.OutcomeFail, Message: finding}
	var faults []tenancy.Finding
	for _, f := range report.Findings {
		if f.Object != "" {
			t.Fatalf("the run went past the roles and judged %q", f.Object)
		}
		if f.Outcome != tenancy.OutcomePass {
			faults = append(faults, f)
		}
	}
	if len(faults) != 1 || faults[0] != want {
		t.Fatalf("the report holds %+v, want the one finding %+v", faults, want)
	}

	// Running the README's GRANT again is not the fix: a grant that omits
	// the option leaves an existing membership as it is.
	execSchema(t, nil, []string{grant(``)})
	if err := d.Verify(ctx, empty); err == nil || err.Error() != finding {
		t.Fatalf("Verify after a plain GRANT, want the membership still reported, got %v", err)
	}

	// The fix clears it.
	execSchema(t, nil, []string{grant(` WITH SET TRUE`)})
	if err := centralWorks(); err != nil {
		t.Fatalf("a central transaction after the fix: %v", err)
	}
	if err := d.Verify(ctx, table); err != nil {
		t.Fatalf("Verify after the fix: %v", err)
	}
	if err := d.VerifyAll(ctx, opts); err != nil {
		t.Fatalf("VerifyAll after the fix: %v", err)
	}
}
