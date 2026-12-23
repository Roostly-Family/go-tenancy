package tenancy

import (
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// The reference schema as SQL, generated from a Config so the roles and
// the setting are written once. The README, the tenancytest harness, the
// examples and the package's own tests all build their schema from these
// functions: a security-relevant statement has one source, not one copy
// per place that needs it.
//
// Every function returns statements that are safe to run again, one per
// element, since pgx's extended protocol runs one statement per Exec.
// Identifiers are quoted with pgx.Identifier and literals escaped, so a
// configured name cannot inject SQL.

// ReferenceRolesSQL returns the statements that create the reference
// roles: the tenant role and the central role, both NOLOGIN, and login, the
// role the service connects as, granted both.
//
// login is created NOINHERIT. It can switch into either role, which is
// all the package asks of it, but holds none of their privileges while it
// has not: a query that skips the package then reaches no table at all,
// rather than every table the configured roles were granted. The login is
// created without a password; set one, or use another authentication
// method, outside this SQL.
func ReferenceRolesSQL(cfg Config, login string) []string {
	cfg = cfg.withDefaults()
	tenant, central, user := quoteIdent(cfg.TenantRole), quoteIdent(cfg.CentralRole), quoteIdent(login)
	createBody := `
BEGIN
	IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = ` + quoteLiteral(cfg.TenantRole) + `) THEN
		CREATE ROLE ` + tenant + ` NOLOGIN;
	END IF;
	IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = ` + quoteLiteral(cfg.CentralRole) + `) THEN
		CREATE ROLE ` + central + ` NOLOGIN;
	END IF;
	IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = ` + quoteLiteral(login) + `) THEN
		CREATE ROLE ` + user + ` LOGIN NOINHERIT;
	END IF;
END
`
	grantBody := `
BEGIN
	IF current_setting('server_version_num')::int >= 160000 THEN
		EXECUTE ` + quoteLiteral(`GRANT `+tenant+`, `+central+` TO `+user+` WITH INHERIT FALSE, SET TRUE`) + `;
	ELSE
		EXECUTE ` + quoteLiteral(`GRANT `+tenant+`, `+central+` TO `+user) + `;
	END IF;
END
`
	return []string{
		`DO ` + dollarQuote(createBody),
		`ALTER ROLE ` + user + ` NOINHERIT`,
		// From PostgreSQL 16 the INHERIT attribute only sets the default
		// for new grants: a grant made before the login became NOINHERIT
		// keeps inheriting, and the plain GRANT changes nothing on it. The
		// grant there says INHERIT FALSE itself; before 16 the attribute
		// decides, and the option does not exist.
		`DO ` + dollarQuote(grantBody),
	}
}

// ReferenceRolesSeparateCentralSQL returns the statements that create the
// roles for WithCentralPool: the tenant role (NOLOGIN), login (LOGIN
// NOINHERIT, granted only the tenant role — never centralLogin), and
// centralLogin (LOGIN BYPASSRLS), which runs central transactions on its
// own pool without a role switch.
//
// cfg.CentralRole is ignored (leave it empty when calling New with
// WithCentralPool). Both logins are created without passwords; set
// credentials outside this SQL.
func ReferenceRolesSeparateCentralSQL(cfg Config, login, centralLogin string) []string {
	tenantName := cfg.TenantRole
	if tenantName == "" {
		tenantName = DefaultTenantRole
	}
	tenant, user, central := quoteIdent(tenantName), quoteIdent(login), quoteIdent(centralLogin)
	createBody := `
BEGIN
	IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = ` + quoteLiteral(tenantName) + `) THEN
		CREATE ROLE ` + tenant + ` NOLOGIN;
	END IF;
	IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = ` + quoteLiteral(login) + `) THEN
		CREATE ROLE ` + user + ` LOGIN NOINHERIT;
	END IF;
	IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = ` + quoteLiteral(centralLogin) + `) THEN
		CREATE ROLE ` + central + ` LOGIN BYPASSRLS;
	END IF;
END
`
	grantBody := `
BEGIN
	IF current_setting('server_version_num')::int >= 160000 THEN
		EXECUTE ` + quoteLiteral(`GRANT `+tenant+` TO `+user+` WITH INHERIT FALSE, SET TRUE`) + `;
	ELSE
		EXECUTE ` + quoteLiteral(`GRANT `+tenant+` TO `+user) + `;
	END IF;
END
`
	return []string{
		`DO ` + dollarQuote(createBody),
		`ALTER ROLE ` + user + ` NOINHERIT`,
		`DO ` + dollarQuote(grantBody),
	}
}

// dollarQuote wraps body in a dollar-quote tag that does not appear in body,
// preventing identifier values containing "$do$" from breaking out of DO blocks.
func dollarQuote(body string) string {
	tag := "$do$"
	for i := 1; strings.Contains(body, tag); i++ {
		tag = fmt.Sprintf("$do%d$", i)
	}
	return tag + body + tag
}

// ReferenceGrantsSQL returns the reference grants on schema: USAGE for
// both roles, read and write for the tenant role and read for the central
// role on every table, and default privileges that extend the same to
// every table created later. Tables that hold no tenant rows are then
// narrowed with SharedTableSQL.
func ReferenceGrantsSQL(cfg Config, schema string) []string {
	cfg = cfg.withDefaults()
	s, tenant, central := quoteIdent(schema), quoteIdent(cfg.TenantRole), quoteIdent(cfg.CentralRole)
	return []string{
		`GRANT USAGE ON SCHEMA ` + s + ` TO ` + tenant + `, ` + central,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA ` + s + ` TO ` + tenant,
		`GRANT SELECT ON ALL TABLES IN SCHEMA ` + s + ` TO ` + central,
		`ALTER DEFAULT PRIVILEGES IN SCHEMA ` + s + ` GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO ` + tenant,
		`ALTER DEFAULT PRIVILEGES IN SCHEMA ` + s + ` GRANT SELECT ON TABLES TO ` + central,
	}
}

// SharedTableSQL narrows the reference grants on a table that holds no
// tenant rows — a tenants directory, a members table — to reading: a
// tenant transaction may look such a table up but not write it, since no
// policy keeps a write there inside one tenant. table is plain or
// schema-qualified.
func SharedTableSQL(cfg Config, table string) []string {
	cfg = cfg.withDefaults()
	return []string{
		`REVOKE INSERT, UPDATE, DELETE, TRUNCATE ON ` + quoteTable(table) + ` FROM ` + quoteIdent(cfg.TenantRole),
	}
}

// ProtectTableSQL returns the statements that make table a tenant table:
// row-level security enabled and forced, a policy that limits the tenant
// role to the rows whose tenant_id matches the configured setting — for
// reads and writes alike — a policy that lets the central role read every
// row, and a restrictive policy that leaves login, the bare login role,
// nothing. table is plain or schema-qualified, and its tenant_id column is
// compared as text; cast the setting in your own policy when the column
// has another type.
func ProtectTableSQL(cfg Config, login, table string) []string {
	cfg = cfg.withDefaults()
	t := quoteTable(table)
	match := `tenant_id = NULLIF(current_setting(` + quoteLiteral(cfg.Setting) + `, true), '')`
	return append(ProtectPartitionSQL(table),
		`DROP POLICY IF EXISTS tenant_isolation ON `+t,
		`CREATE POLICY tenant_isolation ON `+t+` TO `+quoteIdent(cfg.TenantRole)+`
	USING (`+match+`)
	WITH CHECK (`+match+`)`,
		`DROP POLICY IF EXISTS central_access ON `+t,
		`CREATE POLICY central_access ON `+t+` FOR SELECT TO `+quoteIdent(cfg.CentralRole)+` USING (true)`,
		`DROP POLICY IF EXISTS bare_login_deny ON `+t,
		`CREATE POLICY bare_login_deny ON `+t+` AS RESTRICTIVE TO `+quoteIdent(login)+` USING (false) WITH CHECK (false)`,
	)
}

// ProtectPartitionSQL returns the flags every partition of a tenant table
// needs on its own: ENABLE and FORCE ROW LEVEL SECURITY. The flags on a
// partitioned table do not reach its partitions, and a partition queried
// by name answers with its own flags and its own policies alone — with
// both flags and no policy of its own, that answer is nothing.
func ProtectPartitionSQL(table string) []string {
	t := quoteTable(table)
	return []string{
		`ALTER TABLE ` + t + ` ENABLE ROW LEVEL SECURITY`,
		`ALTER TABLE ` + t + ` FORCE ROW LEVEL SECURITY`,
	}
}

// quoteIdent quotes one identifier.
func quoteIdent(name string) string { return pgx.Identifier{name}.Sanitize() }

// splitTableName splits a plain or schema-qualified table name at its first
// dot. A plain name has an empty schema.
func splitTableName(table string) (schema, plain string) {
	if s, p, ok := strings.Cut(table, "."); ok {
		return s, p
	}
	return "", table
}

// quoteTable quotes a plain or schema-qualified table name, split at its
// first dot.
func quoteTable(table string) string {
	schema, name := splitTableName(table)
	if schema != "" {
		return pgx.Identifier{schema, name}.Sanitize()
	}
	return quoteIdent(name)
}

// quoteLiteral quotes a string literal for standard_conforming_strings,
// the default since PostgreSQL 9.1.
func quoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}
