package tenancy

import (
	"context"
	"fmt"
	"maps"
	"slices"
)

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

// checkLogin verifies the connection's login role: neither superuser nor
// BYPASSRLS, and able to switch into both configured roles. It then
// verifies the configured roles themselves: neither superuser nor
// BYPASSRLS, and the tenant role without the privileges of the central
// one. Each answer is recorded as the outcome of its check, for the
// report.
//
// It is the first read of every verification, and it runs in a
// transaction that switches into no role: it must be answered for the
// login that can switch into neither configured role, since it is what
// says so.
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
	v.verdict(CheckServerFloor, "", "", serverFloorFinding(version))
	v.login = roleName{name: sessionUser, quoted: quoted}
	v.roles = map[string]roleInfo{sessionUser: {quoted: quoted, above: super || bypass}}
	v.verdict(CheckRoleSuperuser, "", RoleLogin, when(super, "tenancy: verify: role %q is a superuser, which bypasses every row-level security policy; connect as a non-superuser role", sessionUser))
	v.verdict(CheckRoleBypassRLS, "", RoleLogin, when(bypass, "tenancy: verify: role %q has BYPASSRLS, which bypasses every row-level security policy", sessionUser))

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
	for _, role := range v.switchedInto() {
		var member, canSet bool
		var quotedRole string
		if err := v.tx.QueryRow(ctx, `SELECT pg_has_role(session_user, $1, 'MEMBER'), pg_has_role(session_user, $1, $2), quote_ident($1::name)`, role.name, switchPrivilege).Scan(&member, &canSet, &quotedRole); err != nil {
			return fmt.Errorf("tenancy: verify: %w", err)
		}
		v.verdict(CheckRoleMembership, "", role.position, when(!member, "tenancy: verify: role %q is not granted to %q; SET ROLE will fail at runtime", role.name, sessionUser))
		if member {
			// The right to switch is judged of a member only: of a role
			// the login does not hold, it would be the same fault said
			// twice.
			v.verdict(CheckRoleSetOption, "", role.position, when(!canSet, "tenancy: verify: role %q is granted to %q without the SET option; SET ROLE will fail at runtime (GRANT %s TO %s WITH SET TRUE)", role.name, sessionUser, quotedRole, v.login.quoted))
		}
		if role.position == RoleCentral {
			// Whether the rest of the verification can run at all: every
			// catalog check reads as the central role.
			v.centralSwitch = member && canSet
		}
	}

	// A transaction runs as the role it switches into, and the server
	// then decides what a policy lets through as that role. An attribute
	// on it is worth what it would be on the login role: every row.
	for _, role := range v.switchedInto() {
		var super, bypass bool
		var quoted string
		if err := v.tx.QueryRow(ctx, `SELECT rolsuper, rolbypassrls, quote_ident(rolname) FROM pg_roles WHERE rolname = $1`, role.name).Scan(&super, &bypass, &quoted); err != nil {
			return fmt.Errorf("tenancy: verify: %w", err)
		}
		v.roles[role.name] = roleInfo{quoted: quoted, above: super || bypass}
		v.verdict(CheckRoleSuperuser, "", role.position, when(super, "tenancy: verify: role %q is a superuser, which bypasses every row-level security policy in each transaction that switches into it (ALTER ROLE %s NOSUPERUSER)", role.name, quoted))
		v.verdict(CheckRoleBypassRLS, "", role.position, when(bypass, "tenancy: verify: role %q has BYPASSRLS, which bypasses every row-level security policy in each transaction that switches into it (ALTER ROLE %s NOBYPASSRLS)", role.name, quoted))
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
		v.fail(CheckTenantInheritsCentral, "", RoleTenant, v.centralReachesTenant())
	} else {
		v.pass(CheckTenantInheritsCentral, "", RoleTenant)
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

// actingRole is one of the roles the application acts as: by name, and by
// its place in a report.
type actingRole struct {
	name     string
	position Role
}

// switchedInto are the two roles the transactions switch into — the
// tenant role and the central role, in that order — as the checks walk
// them.
func (v *verifier) switchedInto() []actingRole {
	return []actingRole{{v.cfg.TenantRole, RoleTenant}, {v.cfg.CentralRole, RoleCentral}}
}
