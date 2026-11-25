package tenancy

import "fmt"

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
