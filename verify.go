package tenancy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// defaultSchema is what an empty VerifyOptions.Schemas means: the
// reference schema.
const defaultSchema = "public"

// firstVersionWithSetOption is the server_version_num of PostgreSQL 16,
// the first release whose pg_has_role accepts 'SET'; before it the server
// rejects the string. Nothing is lost by asking for membership instead
// there: no grant can withhold SET ROLE before 16. Confirmed on 15.20,
// 16.0, 16.16, 17.12, 18.6 and 19.0, and in the manuals of 15 and 16.
const firstVersionWithSetOption = 160000

// cve202410976FixedMinor maps each PostgreSQL major version that received
// a fix for CVE-2024-10976 to the first minor release that carries it.
// On an older release a query planned under one role can keep that role's
// policies when it is reused under another — "a common user and query is
// planned initially and then re-used across multiple SET ROLEs", in the
// advisory's words — which is how this package's statements run: one
// login role, the tenant role in one transaction and the central role in
// the next, and a statement cache on each connection.
var cve202410976FixedMinor = map[int]int{12: 21, 13: 17, 14: 14, 15: 9, 16: 5, 17: 1}

// The oldest major version with a fixed release, and the newest whose
// floor is listed: PostgreSQL 11 and older never received the fix, and
// every major version after 17 begins above 17.1.
var (
	fixedMajors      = slices.Sorted(maps.Keys(cve202410976FixedMinor))
	oldestFixedMajor = fixedMajors[0]
	newestFixedMajor = fixedMajors[len(fixedMajors)-1]
)

// serverFloorFinding is the finding for a server whose server_version_num
// is version when it is older than the release that fixed CVE-2024-10976
// on its branch, and nil for a server that carries the fix. The floors
// are data, one per major version that has one: a server below the oldest
// of them is told to upgrade to the oldest fixed release, and a major
// version newer than every listed one is above every floor.
func serverFloorFinding(version int) error {
	const why = `: on it a query planned under one role and reused under another can keep the first role's policies; this package switches roles in every transaction on connections that cache plans, so a tenant transaction can run under the central policies and read every row (upgrade to `
	major, minor := version/10000, version%10000
	fixed, hasFix := cve202410976FixedMinor[major]
	switch {
	case hasFix && minor >= fixed, major > newestFixedMajor:
		return nil
	case hasFix:
		return fmt.Errorf("tenancy: verify: the server is PostgreSQL %s, older than %s, the release that fixed CVE-2024-10976%s%s or newer)",
			serverRelease(version), serverRelease(major*10000+fixed), why, serverRelease(major*10000+fixed))
	default:
		oldest := oldestFixedMajor*10000 + cve202410976FixedMinor[oldestFixedMajor]
		return fmt.Errorf("tenancy: verify: the server is PostgreSQL %s, and no release of its major version fixes CVE-2024-10976%s%s or newer, the oldest release that has the fix)",
			serverRelease(version), why, serverRelease(oldest))
	}
}

// serverRelease names the release a server_version_num stands for: two
// numbers from PostgreSQL 10 on, and three before, when the second number
// was part of the major version.
func serverRelease(version int) string {
	major, minor := version/10000, version%10000
	if major < 10 {
		return fmt.Sprintf("%d.%d.%d", major, minor/100, minor%100)
	}
	return fmt.Sprintf("%d.%d", major, minor)
}

// Verify checks that the database actually enforces tenancy, and reports
// every problem it finds in a single error. Run it at startup or from a
// health check: it turns the silent failure modes of row-level security
// into loud ones — a superuser or BYPASSRLS connection, a table without
// ENABLE or FORCE ROW LEVEL SECURITY, a policy bound to PUBLIC, roles that
// were never granted to the login user, a policy expression that does
// not read the configured session setting, or a server release that
// predates the CVE-2024-10976 fixes.
//
// For each named table (plain or schema-qualified) it checks that the table
// exists, that row-level security is enabled and forced — on a partitioned
// table, on every partition of it as well, since the flags on the table do
// not reach them — that the tenant and central roles each have at least one
// policy, that no policy applies to PUBLIC, and that a restrictive policy
// applies to the login role: without one, a query that skips the role
// switch matches the permissive policies through membership and reads every
// row. It also checks that the login role is neither a superuser nor
// BYPASSRLS and can switch into both configured roles — a membership
// granted without the SET option is reported on PostgreSQL 16 and newer,
// where the server refuses the switch; that neither configured role is a
// superuser or BYPASSRLS, since a transaction runs as the role it switches
// into; that the tenant role does not hold the central role's privileges,
// which would carry the central policies into every tenant transaction;
// and that the login role and both configured roles neither hold TRUNCATE
// on the table — no policy filters it — nor own it or hold the privileges
// of its owner, which can switch its protection off.
// On a partitioned table the last two are required of every partition too.
// The server itself must carry the fixes for CVE-2024-10976 — 17.1, 16.5,
// 15.9, 14.14, 13.17 or 12.21 — since every transaction here switches
// roles on a connection that caches plans; PostgreSQL 11 and older, which
// never received the fix, are reported as well.
// Finally, for tables that contain rows it proves the wiring end to end:
// under the tenant role with an existing tenant's identifier set, the
// visible row count must equal the central count, and with an unknown
// tenant identifier it must be zero. Empty tables skip the dynamic probe:
// there is nothing to prove against.
//
// Verify assumes the reference schema's tenant_id column, and it only
// reads: it never writes to your tables.
//
// Verify examines only the tables it is named; one that no call names is
// not examined at all, and neither is any view. VerifyAll takes the list
// from the catalog instead and checks every table, view and materialized
// view in a schema.
func (db *DB) Verify(ctx context.Context, tables ...string) error {
	if len(tables) == 0 {
		return errors.New("tenancy: verify: no tables given")
	}

	var v verifier
	err := db.Central(ctx, func(tx pgx.Tx) error {
		v = verifier{tx: tx, cfg: db.cfg}
		if err := v.checkLogin(ctx); err != nil {
			return err
		}
		for _, table := range tables {
			t := parseTable(table)
			total, err := v.checkTable(ctx, t)
			if err != nil {
				return err
			}
			if total > 0 {
				v.held = append(v.held, t)
			}
		}
		return nil
	})
	if err != nil {
		// The catalog checks prefix their own failures with
		// "tenancy: verify"; a transaction that could not begin, scope or
		// commit carries its own "tenancy:" context. Wrapping here would
		// prefix either a second time.
		return err
	}
	return db.report(ctx, &v)
}

// VerifyOptions configures VerifyAll.
type VerifyOptions struct {
	// Schemas lists the schemas to verify: every table, view and
	// materialized view in them is examined. Empty means public, the
	// reference schema.
	Schemas []string

	// Shared lists the tables in those schemas that hold no tenant rows —
	// a tenants directory, a members table, feature flags — and so carry
	// no tenant policies. They are exempt from the tenant checks;
	// everything else in Schemas is held to them.
	//
	// A name is plain or schema-qualified, as for Verify. A plain name
	// exempts the table of that name. When more than one verified schema
	// has a table of that name, the entry exempts neither and is
	// reported, so it can be qualified. An entry that matches no table is
	// reported too: a list that exempts nothing has drifted.
	Shared []string
}

// VerifyAll checks that the database enforces tenancy on every table in
// the configured schemas, not only on the ones a call remembers to name.
//
// Verify takes a list, and a list drifts. A tenant table that is missing
// from its migration and from the call is readable by every tenant
// through the tenant role — under the reference grants, which are
// schema-wide with default privileges, that is every table a later
// migration adds — and nothing reports it. VerifyAll reads the list from
// the catalog instead. Each table in Schemas is either listed in Shared
// or is checked exactly as Verify checks it, the end-to-end probes
// included, and every problem is reported in a single error.
//
// A partition is part of the table it belongs to, not a table of its own:
// it is shared when that table is shared, and a shared entry naming only
// a partition matches no table. The checks on the table still reach it.
// ENABLE and FORCE ROW LEVEL SECURITY on a partitioned table do not reach
// its partitions, and a partition queried by name answers with its own
// flags alone, so every partition must carry them too. What a tenant
// reads through the table stays the table's policies.
//
// A view runs under its owner's rights unless it is a security invoker
// view, so a view over tenant tables owned by a superuser — the usual
// migration role — hands their rows to anyone granted SELECT on it, and
// the reference grants that to the tenant role. Every view the tenant
// role can read that is built on a tenant table, directly or through
// other views, must therefore carry security_invoker = true. A view over
// shared tables is not affected, whoever owns it.
//
// A materialized view is a snapshot taken under its owner's rights, and
// no policy filters it afterwards: on PostgreSQL 17 it cannot even be
// given row-level security of its own. The tenant role must therefore
// hold no SELECT on any materialized view in Schemas, whatever it is
// built on. The finding names the REVOKE.
//
// The roles are checked as Verify checks them, and the server must carry
// the fixes for CVE-2024-10976 just as it must there. Beyond that, every
// relation in Schemas must leave the login role and both configured roles
// with nothing its policies do not allow: none may hold TRUNCATE on it,
// own it, or hold the privileges of its owner. That reaches the shared
// tables, the partitions — a partition can be named, so it counts on its
// own — the views and the materialized views.
//
// Like Verify, VerifyAll assumes the reference schema's tenant_id column
// and only reads. It does not examine foreign tables, or anything outside
// Schemas.
func (db *DB) VerifyAll(ctx context.Context, opts VerifyOptions) error {
	schemas := opts.Schemas
	if len(schemas) == 0 {
		schemas = []string{defaultSchema}
	}

	var v verifier
	err := db.Central(ctx, func(tx pgx.Tx) error {
		v = verifier{tx: tx, cfg: db.cfg}
		if err := v.checkLogin(ctx); err != nil {
			return err
		}
		return v.checkCatalog(ctx, schemas, opts.Shared)
	})
	if err != nil {
		// Not wrapped, for the reason Verify gives.
		return err
	}
	return db.report(ctx, &v)
}

// verifier carries one verification's state: the central transaction the
// catalog checks read through, the configured roles, the role the
// connection logged in as, and what has been found so far.
type verifier struct {
	tx  pgx.Tx
	cfg Config

	// login is the role the connection logged in as. Switching roles
	// leaves it unchanged.
	login roleName

	// roles maps each of the three roles' names to what the catalog says
	// of it: the name as SQL needs it, and whether it stands above every
	// policy.
	roles map[string]roleInfo

	// serverVersionNum is the server's version as server_version_num
	// reports it: the major version times 10000, plus the minor release.
	serverVersionNum int

	problems []error
	// held are the tenant tables that hold rows. The probes that prove
	// them follow the catalog checks, each in its own transaction.
	held []tableRef
}

// report proves the tables that hold rows and joins everything the
// verification found into the error it returns.
func (db *DB) report(ctx context.Context, v *verifier) error {
	sentinel := TenantID(fmt.Sprintf("tenancy-verify-%d", time.Now().UnixNano()))
	problems := v.problems
	for _, t := range v.held {
		problems = append(problems, db.probeTable(ctx, t, sentinel)...)
	}
	return errors.Join(problems...)
}

// checkLogin verifies the connection's login role: neither superuser nor
// BYPASSRLS, and able to switch into both configured roles. It then
// verifies the configured roles themselves: neither superuser nor
// BYPASSRLS, and the tenant role without the privileges of the central
// one.
func (v *verifier) checkLogin(ctx context.Context) error {
	// Catalog checks read session_user, which SET ROLE cannot change:
	// is_superuser would report the switched-into role instead. The
	// server's version rides the same read, the first of every
	// verification: it decides what the catalog can be asked.
	var sessionUser, quoted string
	var super, bypass bool
	var version int
	if err := v.tx.QueryRow(ctx, `SELECT session_user, rolsuper, rolbypassrls, quote_ident(session_user), current_setting('server_version_num')::int FROM pg_roles WHERE rolname = session_user`).Scan(&sessionUser, &super, &bypass, &quoted, &version); err != nil {
		return fmt.Errorf("tenancy: verify: %w", err)
	}
	v.serverVersionNum = version
	// A server below the floor is reported, not stopped for: the rest of
	// the catalog is no less true, and an operator upgrading anyway wants
	// every other finding in the same report.
	if finding := serverFloorFinding(version); finding != nil {
		v.problems = append(v.problems, finding)
	}
	v.login = roleName{name: sessionUser, quoted: quoted}
	v.roles = map[string]roleInfo{sessionUser: {quoted: quoted, above: super || bypass}}
	if super {
		v.problems = append(v.problems, fmt.Errorf("tenancy: verify: role %q is a superuser, which bypasses every row-level security policy; connect as a non-superuser role", sessionUser))
	}
	if bypass {
		v.problems = append(v.problems, fmt.Errorf("tenancy: verify: role %q has BYPASSRLS, which bypasses every row-level security policy", sessionUser))
	}

	// A transaction switches into a role with set_config('role'), which
	// the server answers by the rule it applies to SET ROLE. From
	// PostgreSQL 16 a membership granted without the SET option does not
	// allow it while MEMBER still holds, so membership alone passed a
	// grant that fails at the first transaction: SET is what the server
	// asks there. Before 16 no grant can withhold the switch, membership
	// being the right to SET ROLE, and the server rejects the string
	// 'SET': MEMBER answers both.
	switchPrivilege := "MEMBER"
	if version >= firstVersionWithSetOption {
		switchPrivilege = "SET"
	}
	for _, role := range []string{v.cfg.TenantRole, v.cfg.CentralRole} {
		var member, canSet bool
		var quotedRole string
		if err := v.tx.QueryRow(ctx, `SELECT pg_has_role(session_user, $1, 'MEMBER'), pg_has_role(session_user, $1, $2), quote_ident($1::name)`, role, switchPrivilege).Scan(&member, &canSet, &quotedRole); err != nil {
			return fmt.Errorf("tenancy: verify: %w", err)
		}
		switch {
		case !member:
			v.problems = append(v.problems, fmt.Errorf("tenancy: verify: role %q is not granted to %q; SET ROLE will fail at runtime", role, sessionUser))
		case !canSet:
			v.problems = append(v.problems, fmt.Errorf("tenancy: verify: role %q is granted to %q without the SET option; SET ROLE will fail at runtime (GRANT %s TO %s WITH SET TRUE)", role, sessionUser, quotedRole, v.login.quoted))
		}
	}

	// A transaction runs as the role it switches into, and the server
	// then decides what a policy lets through as that role. An attribute
	// on it is worth what it would be on the login role: every row.
	for _, role := range []string{v.cfg.TenantRole, v.cfg.CentralRole} {
		var super, bypass bool
		var quoted string
		if err := v.tx.QueryRow(ctx, `SELECT rolsuper, rolbypassrls, quote_ident(rolname) FROM pg_roles WHERE rolname = $1`, role).Scan(&super, &bypass, &quoted); err != nil {
			return fmt.Errorf("tenancy: verify: %w", err)
		}
		v.roles[role] = roleInfo{quoted: quoted, above: super || bypass}
		if super {
			v.problems = append(v.problems, fmt.Errorf("tenancy: verify: role %q is a superuser, which bypasses every row-level security policy in each transaction that switches into it (ALTER ROLE %s NOSUPERUSER)", role, quoted))
		}
		if bypass {
			v.problems = append(v.problems, fmt.Errorf("tenancy: verify: role %q has BYPASSRLS, which bypasses every row-level security policy in each transaction that switches into it (ALTER ROLE %s NOBYPASSRLS)", role, quoted))
		}
	}

	// A policy applies to a role that holds the privileges of the role it
	// was written for. A tenant role with the central role's privileges
	// gets the central policy inside every tenant transaction, and reads
	// every row. USAGE is what the server asks when it applies a policy;
	// a membership granted without INHERIT gives none.
	var reaches bool
	if err := v.tx.QueryRow(ctx, `SELECT pg_has_role($1::name, $2::name, 'USAGE')`, v.cfg.TenantRole, v.cfg.CentralRole).Scan(&reaches); err != nil {
		return fmt.Errorf("tenancy: verify: %w", err)
	}
	if reaches {
		v.problems = append(v.problems, v.centralReachesTenant())
	}
	return nil
}

// centralReachesTenant is the finding for a tenant role that holds the
// central role's privileges, with what ends it.
func (v *verifier) centralReachesTenant() error {
	// One role for both leaves nothing to revoke — and nothing between a
	// tenant transaction and the central policies.
	if v.cfg.TenantRole == v.cfg.CentralRole {
		return fmt.Errorf("tenancy: verify: the tenant role and the central role are both %q, so the central policies apply inside every tenant transaction and a tenant reads every row (configure a distinct role for each)", v.cfg.TenantRole)
	}
	return fmt.Errorf("tenancy: verify: the central role %q reaches the tenant role %q, so the central policies apply inside every tenant transaction and a tenant reads every row (REVOKE %s FROM %s)",
		v.cfg.CentralRole, v.cfg.TenantRole, v.roles[v.cfg.CentralRole].quoted, v.roles[v.cfg.TenantRole].quoted)
}

// roleName is a role as the catalog names it, and the same name as SQL
// needs it.
type roleName struct {
	name   string
	quoted string
}

// roleInfo is what the catalog says of a role: its name as SQL needs it —
// the server writes it, so keywords are quoted — and whether it stands
// above every policy, as a superuser or with BYPASSRLS.
type roleInfo struct {
	quoted string
	above  bool
}

// holds is what a relation gives a role beyond what its policies allow.
type holds struct {
	truncate bool // the role can TRUNCATE the relation
	owns     bool // the role holds the privileges of its owner
}

// roleHolds is holds for each role the application acts as: the two the
// transactions switch into, and the one they start from.
type roleHolds struct {
	tenant, central, login holds
}

// roleColumns is what the three roles hold on a relation aliased c: the
// owner as the catalog names it and as SQL needs it, then for the tenant
// role ($2), the central role ($3) and the login role, whether each can
// TRUNCATE it and whether each holds the privileges of its owner. It is
// the tail of the three reads that reach a relation, so they cannot drift
// apart.
const roleColumns = `pg_get_userbyid(c.relowner), quote_ident(pg_get_userbyid(c.relowner)),
		       has_table_privilege($2::name, c.oid, 'TRUNCATE'), pg_has_role($2::name, c.relowner, 'USAGE'),
		       has_table_privilege($3::name, c.oid, 'TRUNCATE'), pg_has_role($3::name, c.relowner, 'USAGE'),
		       has_table_privilege(session_user, c.oid, 'TRUNCATE'), pg_has_role(session_user, c.relowner, 'USAGE')`

// scanner is what pgx.Row and pgx.Rows have in common.
type scanner interface {
	Scan(dest ...any) error
}

// scanRoleColumns reads the columns roleColumns adds, after leading.
func scanRoleColumns(row scanner, leading []any, owner *roleName, h *roleHolds) error {
	return row.Scan(append(leading, &owner.name, &owner.quoted,
		&h.tenant.truncate, &h.tenant.owns,
		&h.central.truncate, &h.central.owns,
		&h.login.truncate, &h.login.owns)...)
}

// checkPrivileges requires that no role the application acts as can empty
// relation or switch off its protection.
//
// TRUNCATE is not subject to row-level security: with it, one statement
// inside a tenant transaction removes every tenant's rows, and the
// restrictive policy that denies the bare login does not reach it either.
// The privileges of the owner let a role do what only an owner may —
// DISABLE and NO FORCE ROW LEVEL SECURITY, DROP POLICY — inside the same
// transaction that then reads every row, FORCE notwithstanding.
//
// Both are read the way the server decides them. has_table_privilege
// counts what a role inherits, and pg_has_role(role, owner, 'USAGE') is
// the ownership check itself, which asks has_privs_of_role: a role that is
// a member of the owner with INHERIT is an owner for that, and a member
// without it is not. A role that is the owner itself is told so, since
// there is no membership to revoke.
func (v *verifier) checkPrivileges(relation string, owner roleName, h roleHolds) {
	seen := make(map[string]bool, 3)
	for _, role := range []struct {
		name  string
		holds holds
	}{
		{v.cfg.TenantRole, h.tenant},
		{v.cfg.CentralRole, h.central},
		{v.login.name, h.login},
	} {
		// A name two of them share is reported once, and a role already
		// reported as standing above the policies holds everything on
		// every relation by definition: said again here, it would only
		// suggest a revoke that does not exist.
		if seen[role.name] || v.roles[role.name].above {
			continue
		}
		seen[role.name] = true
		quoted := v.roles[role.name].quoted

		if role.holds.truncate {
			v.problems = append(v.problems, fmt.Errorf("tenancy: verify: role %q can TRUNCATE %s, which no row-level security policy filters: one statement empties it of every tenant's rows (REVOKE TRUNCATE ON %s FROM %s)", role.name, relation, relation, quoted))
		}
		switch {
		case !role.holds.owns:
		case role.name == owner.name:
			v.problems = append(v.problems, fmt.Errorf("tenancy: verify: role %q owns %s, and an owner can switch its protection off (ALTER TABLE %s OWNER TO a role that runs no request code)", role.name, relation, relation))
		default:
			v.problems = append(v.problems, fmt.Errorf("tenancy: verify: role %q holds the privileges of the owner of %s, %q, and an owner can switch its protection off (REVOKE %s FROM %s)", role.name, relation, owner.name, owner.quoted, quoted))
		}
	}
}

// tableRef is one table as the checks address it. The fields are separate
// because a name read from the catalog is not a string to parse again:
// plain matches the table's policies once the lookup has said which
// schema they are in, ident is the SQL identifier its rows are counted
// through, lookup is what to_regclass resolves, and name is how findings
// refer to it.
type tableRef struct {
	name   string
	plain  string
	ident  string
	lookup string
}

// splitName splits a table argument at its last dot into the schema it
// names and the plain table name; a plain name has an empty schema.
func splitName(name string) (schema, plain string) {
	schema, plain = "", name
	if dot := strings.LastIndex(name, "."); dot >= 0 {
		schema, plain = name[:dot], name[dot+1:]
	}
	return schema, plain
}

// parseTable reads a table argument the way Verify always has: plain or
// schema-qualified, split at the last dot.
func parseTable(table string) tableRef {
	_, plain := splitName(table)
	return tableRef{
		name:   table,
		plain:  plain,
		ident:  pgx.Identifier(strings.Split(table, ".")).Sanitize(),
		lookup: table,
	}
}

// checkTable runs the catalog checks for one table and returns its row
// count, 0 when there are none to count. The error is a read that
// failed: the caller stops there, because a check that could not run must
// never read as a check that passed.
func (v *verifier) checkTable(ctx context.Context, t tableRef) (int64, error) {
	var kind, schema string
	var rls, forced bool
	var owner roleName
	var held roleHolds
	err := scanRoleColumns(v.tx.QueryRow(ctx, `
		SELECT c.relkind, n.nspname, c.relrowsecurity, c.relforcerowsecurity, `+roleColumns+`
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.oid = to_regclass($1)`,
		t.lookup, v.cfg.TenantRole, v.cfg.CentralRole),
		[]any{&kind, &schema, &rls, &forced}, &owner, &held)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		v.problems = append(v.problems, fmt.Errorf("tenancy: verify: table %q does not exist", t.name))
		return 0, nil
	case err != nil:
		return 0, fmt.Errorf("tenancy: verify: table %q: %w", t.name, err)
	}

	if kind != "r" && kind != "p" {
		v.problems = append(v.problems, fmt.Errorf("tenancy: verify: %q is not a table", t.name))
		return 0, nil
	}
	v.checkPrivileges(t.name, owner, held)
	if !rls {
		v.problems = append(v.problems, fmt.Errorf("tenancy: verify: row level security is not enabled on table %q (ALTER TABLE %s ENABLE ROW LEVEL SECURITY)", t.name, t.name))
	}
	if !forced {
		v.problems = append(v.problems, fmt.Errorf("tenancy: verify: row level security is not forced on table %q (ALTER TABLE %s FORCE ROW LEVEL SECURITY)", t.name, t.name))
	}
	if kind == "p" {
		if err := v.checkPartitions(ctx, t); err != nil {
			return 0, err
		}
	}

	// The policies are read where the table is, in the schema the lookup
	// resolved it to, for a plain name as for a qualified one. By table
	// name alone a same-named table in any other schema answered for this
	// one: its policies passed a table that had none, and its faults were
	// reported against a table that was in order.
	for _, role := range []string{v.cfg.TenantRole, v.cfg.CentralRole} {
		var n int
		if err := v.tx.QueryRow(ctx, `SELECT count(*) FROM pg_policies WHERE schemaname = $3 AND tablename = $1 AND $2::name = ANY(roles)`,
			t.plain, role, schema).Scan(&n); err != nil {
			return 0, fmt.Errorf("tenancy: verify: table %q: %w", t.name, err)
		}
		if n == 0 {
			v.problems = append(v.problems, fmt.Errorf("tenancy: verify: table %q has no policy for role %q, so the role sees nothing (CREATE POLICY ... TO %s)", t.name, role, role))
		}
	}

	var public int
	q := `SELECT count(*) FROM pg_policies WHERE schemaname = $2 AND tablename = $1 AND 'public' = ANY(roles)`
	args := []any{t.plain, schema}
	if err := v.tx.QueryRow(ctx, q, args...).Scan(&public); err != nil {
		return 0, fmt.Errorf("tenancy: verify: table %q: %w", t.name, err)
	}
	if public > 0 {
		v.problems = append(v.problems, fmt.Errorf("tenancy: verify: table %q has a policy bound TO PUBLIC, which applies to every role and defeats tenant isolation", t.name))
	}

	// The deny for the bare login. With the default INHERIT the login
	// matches the permissive policies through its memberships, so the
	// restrictive policy written for it is all that leaves a query which
	// skips the role switch nothing; dropped, the table fails open. A
	// policy applies to a role through membership, so one written for a
	// role the login inherits, or for PUBLIC, is read the way the server
	// applies it.
	var restrictive int
	q = `SELECT count(*) FROM pg_policies p
		WHERE p.schemaname = $2 AND p.tablename = $1 AND p.permissive = 'RESTRICTIVE'
		  AND EXISTS (SELECT 1 FROM unnest(p.roles) AS policy_role(name)
		              WHERE policy_role.name = 'public' OR pg_has_role(session_user, policy_role.name, 'USAGE'))`
	args = []any{t.plain, schema}
	if err := v.tx.QueryRow(ctx, q, args...).Scan(&restrictive); err != nil {
		return 0, fmt.Errorf("tenancy: verify: table %q: %w", t.name, err)
	}
	if restrictive == 0 {
		v.problems = append(v.problems, fmt.Errorf("tenancy: verify: table %q has no restrictive policy for the login role %q: a query that skips the role switch matches the permissive policies through membership and reads every row (CREATE POLICY bare_login_deny ON %s AS RESTRICTIVE TO %s USING (false))", t.name, v.login.name, t.name, v.login.quoted))
	}

	var total int64
	if err := v.tx.QueryRow(ctx, `SELECT count(*) FROM `+t.ident).Scan(&total); err != nil {
		v.problems = append(v.problems, fmt.Errorf("tenancy: verify: counting rows in table %q: %w", t.name, err))
	}
	return total, nil
}

// checkPartitions requires ENABLE and FORCE ROW LEVEL SECURITY on every
// partition of a partitioned table, at every level. The flags on the table
// do not reach its partitions, and a partition has only its own to answer
// with: queried by name, one without them hands every tenant every row in
// it. Under the reference grants the tenant role can name it — GRANT ...
// ON ALL TABLES IN SCHEMA and the default privileges both reach
// partitions.
//
// The partitions are not checked as tables of their own. What a tenant
// reads through the table is the table's business; the flags are what
// keep a partition from answering a query that names it. Being nameable
// is also why each partition is asked, on its own, what the roles hold on
// it: a grant on one partition lets it be truncated by name.
func (v *verifier) checkPartitions(ctx context.Context, t tableRef) error {
	type partition struct {
		name        string
		rls, forced bool
		owner       roleName
		held        roleHolds
	}
	// pg_inherits lists each partition under its table, a partition that
	// is partitioned again included, so a recursive walk reaches every
	// level. UNION keeps a cycle from looping.
	partitions, err := queryAll(ctx, v.tx, `
		WITH RECURSIVE parts AS (
			SELECT inhrelid FROM pg_inherits WHERE inhparent = to_regclass($1)
			UNION
			SELECT i.inhrelid FROM pg_inherits i JOIN parts p ON i.inhparent = p.inhrelid
		)
		SELECT quote_ident(n.nspname) || '.' || quote_ident(c.relname),
		       c.relrowsecurity,
		       c.relforcerowsecurity,
		       `+roleColumns+`
		FROM parts
		JOIN pg_class c ON c.oid = parts.inhrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		ORDER BY 1`,
		func(rows pgx.Rows) (partition, error) {
			var p partition
			err := scanRoleColumns(rows, []any{&p.name, &p.rls, &p.forced}, &p.owner, &p.held)
			return p, err
		}, t.lookup, v.cfg.TenantRole, v.cfg.CentralRole)
	if err != nil {
		return err
	}
	for _, p := range partitions {
		v.checkPrivileges(p.name, p.owner, p.held)
		if !p.rls {
			v.problems = append(v.problems, fmt.Errorf("tenancy: verify: row level security is not enabled on partition %q of table %q (ALTER TABLE %s ENABLE ROW LEVEL SECURITY)", p.name, t.name, p.name))
		}
		if !p.forced {
			v.problems = append(v.problems, fmt.Errorf("tenancy: verify: row level security is not forced on partition %q of table %q (ALTER TABLE %s FORCE ROW LEVEL SECURITY)", p.name, t.name, p.name))
		}
	}
	return nil
}

// probeTable proves the wiring end to end on a table that holds rows:
// under the tenant role, an existing tenant sees exactly its own rows and
// an unknown tenant sees none.
func (db *DB) probeTable(ctx context.Context, t tableRef, sentinel TenantID) []error {
	var problems []error

	var probeTenant string
	err := db.Central(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT tenant_id FROM `+t.ident+` LIMIT 1`).Scan(&probeTenant)
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42703" {
			problems = append(problems, fmt.Errorf("tenancy: verify: table %q has no tenant_id column; Verify assumes the reference schema", t.name))
		} else {
			problems = append(problems, fmt.Errorf("tenancy: verify: table %q: reading a probe tenant: %w", t.name, err))
		}
		return problems
	}

	var centralCount int64
	if err := db.Central(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM `+t.ident+` WHERE tenant_id = $1`, probeTenant).Scan(&centralCount)
	}); err != nil {
		problems = append(problems, fmt.Errorf("tenancy: verify: table %q: counting the probe tenant: %w", t.name, err))
		return problems
	}

	// Positive probe: the real tenant must see exactly its own rows.
	// A policy expression that reads a different session setting
	// filters everything out and fails here.
	var seen int64
	if err := db.begin(ctx, pgx.TxOptions{}, TenantID(probeTenant), db.cfg.TenantRole, func(tx Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM `+t.ident).Scan(&seen)
	}); err != nil {
		problems = append(problems, fmt.Errorf("tenancy: verify: table %q: probing as the tenant role: %w", t.name, err))
		return problems
	}
	if seen != centralCount {
		problems = append(problems, fmt.Errorf("tenancy: verify: table %q: the tenant role sees %d of %d rows for an existing tenant; the policy does not match the configured setting %q", t.name, seen, centralCount, db.cfg.Setting))
	}

	// Negative probe: an unknown tenant must see nothing.
	var leaked int64
	if err := db.begin(ctx, pgx.TxOptions{}, sentinel, db.cfg.TenantRole, func(tx Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM `+t.ident).Scan(&leaked)
	}); err != nil {
		problems = append(problems, fmt.Errorf("tenancy: verify: table %q: probing as an unknown tenant: %w", t.name, err))
		return problems
	}
	if leaked != 0 {
		problems = append(problems, fmt.Errorf("tenancy: verify: table %q: the tenant role sees %d rows for an unknown tenant", t.name, leaked))
	}
	return problems
}

// relation is one table, view or materialized view as the catalog lists
// it for a verified schema.
type relation struct {
	oid       uint32
	qualified string // schema and name, quoted only where SQL needs it
	schema    string
	name      string
	kind      string // r, p, v or m
	partition bool   // attached to a partitioned table
	parent    uint32 // that table's oid; 0 when this is not a partition
	options   []string
	readable  bool     // the tenant role holds SELECT on it, if only a column's
	owner     roleName // the role that owns it
	held      roleHolds
}

// isTable reports whether the relation is a table: plain or partitioned,
// a partition included. Views and materialized views are not.
func (r relation) isTable() bool { return r.kind == "r" || r.kind == "p" }

// ref is the table as the checks address it.
func (r relation) ref() tableRef {
	return tableRef{name: r.qualified, plain: r.name, ident: r.qualified, lookup: r.qualified}
}

// checkCatalog verifies every table in schemas — each is listed in shared
// or checked as a tenant table — and every view and materialized view in
// them.
func (v *verifier) checkCatalog(ctx context.Context, schemas, shared []string) error {
	existing, err := v.existingSchemas(ctx, schemas)
	if err != nil {
		return err
	}
	if len(existing) == 0 {
		return nil
	}
	rels, err := v.relations(ctx, existing)
	if err != nil {
		return err
	}

	exempt, problems := sharedTables(rels, shared)
	v.problems = append(v.problems, problems...)

	byOID := make(map[uint32]relation, len(rels))
	for _, r := range rels {
		byOID[r.oid] = r
	}
	// tenant holds every table that belongs to a tenant table: the table
	// itself and each of its partitions.
	tenant := make(map[uint32]bool)
	for _, r := range rels {
		if !r.isTable() {
			// A view or a materialized view is judged by the view
			// rules, but the roles must hold nothing on it.
			v.checkPrivileges(r.qualified, r.owner, r.held)
			continue
		}
		root := rootOf(r, byOID)
		// A shared table's partitions are shared with it, and a tenant
		// table's partitions belong to that table rather than standing
		// as tables of their own.
		if exempt[root.oid] {
			// A shared table is exempt from the tenant checks only:
			// the roles must still hold nothing on it.
			v.checkPrivileges(r.qualified, r.owner, r.held)
			continue
		}
		tenant[r.oid] = true
		if r.partition && root.oid != r.oid {
			continue
		}
		total, err := v.checkTable(ctx, r.ref())
		if err != nil {
			return err
		}
		if total > 0 {
			v.held = append(v.held, r.ref())
		}
	}
	if err := v.checkViews(ctx, schemas, rels, tenant); err != nil {
		return err
	}
	v.checkMaterializedViews(rels)
	return nil
}

// checkMaterializedViews requires that the tenant role hold no SELECT on
// any materialized view in the verified schemas. A materialized view
// stores the rows its owner's query returned when it was refreshed —
// above the policies, when the owner is the migration role — and nothing
// filters them afterwards. Unlike a view it cannot be made to run as its
// reader, and on PostgreSQL 17 the server refuses to give it row-level
// security of its own: one that keeps a tenant_id column still returns
// every tenant's rows to every tenant. There is no protected form to look
// for, so the only safe reading is none.
func (v *verifier) checkMaterializedViews(rels []relation) {
	for _, r := range rels {
		if r.kind != "m" || !r.readable {
			continue
		}
		v.problems = append(v.problems, fmt.Errorf(
			"tenancy: verify: materialized view %q is readable by the tenant role; it stores a snapshot taken under its owner's rights, which no policy filters (REVOKE SELECT ON %s FROM %s)",
			r.qualified, r.qualified, v.cfg.TenantRole))
	}
}

// securityInvoker reports whether a view's options turn on
// security_invoker. PostgreSQL stores the value as written — true, on, 1
// and yes all mean on — so everything but an explicit false counts: a
// value the server accepted as on must not be read here as off.
func securityInvoker(options []string) bool {
	for _, option := range options {
		key, value, _ := strings.Cut(option, "=")
		if !strings.EqualFold(strings.TrimSpace(key), "security_invoker") {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "false", "off", "0", "no":
			return false
		default:
			return true
		}
	}
	return false
}

// checkViews requires security_invoker on every view the tenant role can
// read that reaches a tenant table. Without it a view runs under its
// owner's rights: an owner above the base tables' policies — a superuser
// or a role with BYPASSRLS, which is what migrations usually run as —
// reads every tenant's rows, and the view hands them to anyone it grants
// SELECT to. Under the reference grants that is the tenant role, on every
// view in the schema. With security_invoker the view is evaluated as its
// reader, and the policies apply.
//
// A view over shared tables is not affected, whoever owns it, nor is one
// the tenant role cannot read.
func (v *verifier) checkViews(ctx context.Context, schemas []string, rels []relation, tenant map[uint32]bool) error {
	// Only a view that is readable, and not an invoker already, needs
	// the walk through what it is built on.
	var suspect []relation
	for _, r := range rels {
		if r.kind == "v" && r.readable && !securityInvoker(r.options) {
			suspect = append(suspect, r)
		}
	}
	if len(suspect) == 0 {
		return nil
	}

	reaches, err := v.viewReaches(ctx, schemas)
	if err != nil {
		return err
	}
	for _, view := range suspect {
		for _, dep := range reaches[view.oid] {
			if tenant[dep] {
				v.problems = append(v.problems, fmt.Errorf("tenancy: verify: view %q is readable by the tenant role but runs under its owner's rights, above the row-level security of the tenant tables it reads (ALTER VIEW %s SET (security_invoker = true))", view.qualified, view.qualified))
				break
			}
		}
	}
	return nil
}

// viewReaches returns, for every view in schemas, the relations its
// definition reaches: the tables it reads, directly or through other
// views and materialized views, in any schema.
func (v *verifier) viewReaches(ctx context.Context, schemas []string) (map[uint32][]uint32, error) {
	type edge struct{ view, dep uint32 }
	// A view's _RETURN rule depends, through pg_depend, on every relation
	// its definition reads. Following those edges from view to view —
	// UNION keeps a cycle from looping — reaches everything a view is
	// built on.
	edges, err := queryAll(ctx, v.tx, `
		WITH RECURSIVE deps AS (
			SELECT r.ev_class, d.refobjid
			FROM pg_class v
			JOIN pg_namespace n ON n.oid = v.relnamespace
			JOIN pg_rewrite r ON r.ev_class = v.oid AND r.rulename = '_RETURN'
			JOIN pg_depend d ON d.classid = 'pg_rewrite'::regclass AND d.objid = r.oid AND d.refclassid = 'pg_class'::regclass
			WHERE n.nspname = ANY($1::text[]) AND v.relkind = 'v'
			UNION
			SELECT deps.ev_class, d.refobjid
			FROM deps
			JOIN pg_rewrite r ON r.ev_class = deps.refobjid AND r.rulename = '_RETURN'
			JOIN pg_depend d ON d.classid = 'pg_rewrite'::regclass AND d.objid = r.oid AND d.refclassid = 'pg_class'::regclass
		)
		SELECT ev_class, refobjid FROM deps`,
		func(rows pgx.Rows) (edge, error) {
			var e edge
			err := rows.Scan(&e.view, &e.dep)
			return e, err
		}, schemas)
	if err != nil {
		return nil, err
	}

	reaches := make(map[uint32][]uint32)
	for _, e := range edges {
		reaches[e.view] = append(reaches[e.view], e.dep)
	}
	return reaches, nil
}

// existingSchemas returns those of names the catalog has, by name, and
// reports the rest: a schema nobody created must not read as a clean one.
func (v *verifier) existingSchemas(ctx context.Context, names []string) ([]string, error) {
	existing, err := queryAll(ctx, v.tx, `SELECT nspname FROM pg_namespace WHERE nspname = ANY($1::text[]) ORDER BY nspname`,
		func(rows pgx.Rows) (string, error) {
			var name string
			err := rows.Scan(&name)
			return name, err
		}, names)
	if err != nil {
		return nil, err
	}

	found := make(map[string]bool, len(existing))
	for _, name := range existing {
		found[name] = true
	}
	for _, name := range names {
		if !found[name] {
			v.problems = append(v.problems, fmt.Errorf("tenancy: verify: schema %q does not exist", name))
		}
	}
	return existing, nil
}

// relations lists the tables, views and materialized views in schemas, by
// name, each with the table a partition belongs to, its options, whether
// the tenant role can read it, and what the roles hold on it.
func (v *verifier) relations(ctx context.Context, schemas []string) ([]relation, error) {
	return queryAll(ctx, v.tx, `
		SELECT c.oid,
		       quote_ident(n.nspname) || '.' || quote_ident(c.relname),
		       n.nspname,
		       c.relname,
		       c.relkind,
		       c.relispartition,
		       COALESCE((SELECT i.inhparent FROM pg_inherits i WHERE i.inhrelid = c.oid), 0),
		       COALESCE(c.reloptions, '{}'),
		       has_any_column_privilege($2, c.oid, 'SELECT'),
		       `+roleColumns+`
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = ANY($1::text[]) AND c.relkind IN ('r', 'p', 'v', 'm')
		ORDER BY n.nspname, c.relname`,
		func(rows pgx.Rows) (relation, error) {
			var r relation
			err := scanRoleColumns(rows,
				[]any{&r.oid, &r.qualified, &r.schema, &r.name, &r.kind, &r.partition, &r.parent, &r.options, &r.readable},
				&r.owner, &r.held)
			return r, err
		}, schemas, v.cfg.TenantRole, v.cfg.CentralRole)
}

// rootOf returns the table a relation belongs to: itself when it is not
// a partition, and otherwise the relation at the top of its chain of
// parents. A partition whose parent is not among rels — it lives in a
// schema that is not verified — stands on its own.
func rootOf(r relation, rels map[uint32]relation) relation {
	for r.partition {
		parent, ok := rels[r.parent]
		if !ok {
			break
		}
		r = parent
	}
	return r
}

// sharedTables returns the relations that shared exempts from the tenant
// checks, and the entries that exempt nothing.
func sharedTables(rels []relation, shared []string) (map[uint32]bool, []error) {
	exempt := make(map[uint32]bool)
	var problems []error
	for _, entry := range shared {
		schema, plain := splitName(entry)

		var matched []uint32
		schemas := map[string]bool{}
		for _, r := range rels {
			// Only a table is classified: a view, a materialized view,
			// or a partition that belongs to a table cannot be shared on
			// its own.
			if !r.isTable() || r.partition || r.name != plain || (schema != "" && r.schema != schema) {
				continue
			}
			matched = append(matched, r.oid)
			schemas[r.schema] = true
		}

		switch {
		case len(matched) == 0:
			problems = append(problems, fmt.Errorf("tenancy: verify: %q is listed as shared but matches no table in the verified schemas", entry))
		case len(schemas) > 1:
			problems = append(problems, fmt.Errorf("tenancy: verify: %q is listed as shared and names a table in %d schemas (%s); qualify it as schema.table", entry, len(schemas), strings.Join(slices.Sorted(maps.Keys(schemas)), ", ")))
		default:
			for _, oid := range matched {
				exempt[oid] = true
			}
		}
	}
	return exempt, problems
}

// queryAll collects one value per row of query, scanning each with scan.
// Any failure — the query's, a row's, or the driver's after the last row —
// returns with the verify prefix, so it is never mistaken for an empty
// answer.
func queryAll[T any](ctx context.Context, tx pgx.Tx, sql string, scan func(pgx.Rows) (T, error), args ...any) ([]T, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("tenancy: verify: %w", err)
	}
	defer rows.Close()

	var out []T
	for rows.Next() {
		value, err := scan(rows)
		if err != nil {
			return nil, fmt.Errorf("tenancy: verify: %w", err)
		}
		out = append(out, value)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("tenancy: verify: %w", err)
	}
	return out, nil
}
