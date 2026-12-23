package tenancy

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// The rules judge a snapshot and touch no database. Each is one check on
// one kind of object, and the rules for a kind run in the order they are
// listed, object by object, so a table's findings stay together in the
// error and in the report. Adding a check is adding a rule to its list.

// evaluation is one judgment of a snapshot: the snapshot, and the
// findings it has produced so far.
type evaluation struct {
	s *snapshot
	findings
}

// loginRules run once, on the roles.
var loginRules = []func(*evaluation){
	ruleServerFloor,
	ruleLoginAttributes,
	ruleRoleMembership,
	ruleSwitchedAttributes,
	ruleTenantInheritsCentral,
	ruleLoginDefaultRole,
	ruleLoginInherits,
}

// tableRules run on each tenant table, in order.
var tableRules = []func(*evaluation, *relation){
	ruleTablePrivileges,
	ruleRLSEnabled,
	ruleRLSForced,
	rulePartitions,
	rulePolicyPerRole,
	rulePolicyPublic,
	rulePolicyUsing,
	rulePolicyWithCheck,
	ruleRestrictivePolicy,
	ruleRowCount,
}

// partitionRules run on each partition of a partitioned tenant table, in
// order, as part of that table.
var partitionRules = []func(*evaluation, *relation, *relation){
	func(e *evaluation, _ *relation, p *relation) { e.privileges(p) },
	rulePartitionRLSEnabled,
	rulePartitionRLSForced,
	// A partition queried by name answers with its own policies, so
	// they are held to what the table's are.
	func(e *evaluation, _ *relation, p *relation) { rulePolicyPublic(e, p) },
	func(e *evaluation, _ *relation, p *relation) {
		if countPolicies(p, func(pol policy) bool { return pol.permissive }) > 0 {
			ruleRestrictivePolicy(e, p)
		}
	},
	func(e *evaluation, _ *relation, p *relation) { rulePolicyUsing(e, p) },
	func(e *evaluation, _ *relation, p *relation) { rulePolicyWithCheck(e, p) },
}

// sharedRules run on each table Shared exempts from the tenant checks.
var sharedRules = []func(*evaluation, *relation){
	func(e *evaluation, t *relation) { e.privileges(t) },
	ruleSharedWrite,
}

// probeRules run on each tenant table that holds rows, once the catalog
// rules have run on every object.
var probeRules = []func(*evaluation, *relation){
	ruleProbes,
}

// evaluate judges a snapshot: the roles, then — when the catalog was read
// — every object in it, then the probes.
func evaluate(s *snapshot, opts VerifyOptions) *evaluation {
	e := &evaluation{s: s, findings: findings{list: []Finding{}, skip: opts.Skip, severity: opts.Severity}}
	for _, rule := range loginRules {
		rule(e)
	}
	c := s.catalog
	if c == nil {
		return e
	}
	if c.all {
		e.evaluateSchemas()
	} else {
		e.evaluateNamed()
	}
	for _, t := range c.held {
		for _, rule := range probeRules {
			rule(e, t)
		}
	}
	// The caller's rules come last, as they reported.
	for _, f := range s.custom {
		switch {
		case f.err != nil:
			e.errored(f.Check, f.Object, f.Role, f.err)
		case f.Outcome == OutcomePass:
			e.pass(f.Check, f.Object, f.Role)
		case f.Outcome == OutcomeWarn:
			e.record(f.Check, f.Object, f.Role, OutcomeWarn, f.problem())
		case f.Outcome == OutcomeError:
			e.errored(f.Check, f.Object, f.Role, f.problem())
		default:
			e.fail(f.Check, f.Object, f.Role, f.problem())
		}
	}
	return e
}

// evaluateNamed judges the tables Verify was named, in order.
func (e *evaluation) evaluateNamed() {
	for _, n := range e.s.catalog.named {
		if n.rel == nil {
			e.fail(CheckTableExists, n.name, "", problem("table %q does not exist", n.name))
			continue
		}
		e.table(n.rel)
	}
}

// evaluateSchemas judges every relation in the verified schemas: each
// table is shared or a tenant table, and the views and materialized views
// follow.
func (e *evaluation) evaluateSchemas() {
	c := e.s.catalog
	found := make(map[string]bool, len(c.existing))
	for _, name := range c.existing {
		found[name] = true
	}
	for _, name := range c.schemas {
		e.verdict(CheckSchemaExists, name, "", when(!found[name], "schema %q does not exist", name))
	}
	if len(c.existing) > 0 {
		for _, entry := range c.entries {
			e.verdict(CheckSharedEntry, entry.name, "", entry.problem)
		}

		for _, r := range c.rels {
			switch {
			case !r.isTable():
				// A view or a materialized view is judged by the view rules,
				// but the roles must hold nothing on it.
				e.privileges(r)
			case c.exempt[c.rootOf(r).oid]:
				// A shared table — and each of its partitions, since REVOKE on
				// a parent does not cascade — is exempt from tenant checks only:
				// the roles must still hold nothing on it, and a tenant
				// transaction must not write it.
				for _, rule := range sharedRules {
					rule(e, r)
				}
			case e.s.isTenantRoot(r):
				e.table(r)
			}
		}
		e.views()
		e.materializedViews()
	}
	ruleLargeObjects(e)
}

// maxLargeObjectSamples caps the OIDs listed in a grouped
// large_object_privilege finding so a database with thousands of objects
// produces a readable error instead of one line per object.
const maxLargeObjectSamples = 5

// ruleLargeObjects requires that the tenant role and the login role reach
// no large object in the database. Large objects belong to no schema, so
// the rule runs whether or not a verified schema exists.
func ruleLargeObjects(e *evaluation) {
	tenantRole := e.s.cfg.TenantRole
	loginRole := e.s.roles.login.name
	roles := []actingRole{{tenantRole, RoleTenant}}
	if loginRole != tenantRole {
		roles = append(roles, actingRole{loginRole, RoleLogin})
	}

	type loBucketKey struct {
		kind     string // "own", "grant", "public"
		position Role
		role     string
		target   string // owner name or grantee name
		quoted   string
	}
	type loBucket struct {
		key  loBucketKey
		oids []string
	}
	var order []loBucketKey
	buckets := make(map[loBucketKey]*loBucket)
	add := func(k loBucketKey, oid string) {
		b, ok := buckets[k]
		if !ok {
			b = &loBucket{key: k}
			buckets[k] = b
			order = append(order, k)
		}
		b.oids = append(b.oids, oid)
	}

	// A role that reaches no object passes, so a check that ran is
	// recorded whatever it found.
	reached := make(map[string]bool, 2)
	for _, o := range e.s.catalog.largeObjects {
		oid := strconv.FormatUint(uint64(o.oid), 10)
		for _, r := range []struct {
			actingRole
			owns    bool
			grantee roleName
		}{
			{actingRole{tenantRole, RoleTenant}, o.tenantOwns, o.tenantGrantee},
			{actingRole{loginRole, RoleLogin}, o.loginOwns, o.loginGrantee},
		} {
			// One name for both roles is judged once.
			if r.position == RoleLogin && r.name == tenantRole {
				continue
			}
			// A right the login and the tenant role both reach by is the
			// tenant role's finding: the same statement ends both. It is
			// no pass for the login either, and what a role reaches is
			// kept across objects so a later object never undoes an
			// earlier one.
			if r.owns || r.grantee.name != "" {
				reached[r.name] = true
			}
			if r.owns && !(r.position == RoleLogin && o.tenantOwns) {
				add(loBucketKey{kind: "own", position: r.position, role: r.name, target: o.owner.name, quoted: o.owner.quoted}, oid)
			}
			if r.grantee.name != "" && !(r.position == RoleLogin && r.grantee.name == o.tenantGrantee.name) {
				add(loBucketKey{kind: "grant", position: r.position, role: r.name, target: r.grantee.name, quoted: r.grantee.quoted}, oid)
			}
		}
		if o.public {
			add(loBucketKey{kind: "public", target: "PUBLIC", quoted: "PUBLIC"}, oid)
			for _, role := range roles {
				reached[role.name] = true
			}
		}
	}
	for _, k := range order {
		b := buckets[k]
		if len(b.oids) == 1 {
			oid := b.oids[0]
			switch k.kind {
			case "own":
				e.fail(CheckLargeObjectPrivilege, oid, k.position, largeObjectOwnership(k.role, oid, roleName{name: k.target, quoted: k.quoted}, largeObjectReaches(k.position)))
			case "grant":
				e.fail(CheckLargeObjectPrivilege, oid, k.position, largeObjectGrant(oid, fmt.Sprintf("role %q", k.target), k.quoted, largeObjectReaches(k.position)))
			case "public":
				e.fail(CheckLargeObjectPrivilege, oid, "", largeObjectGrant(oid, "PUBLIC", "PUBLIC", largeObjectReaches("")))
			}
			continue
		}
		sample := formatSampleOIDs(b.oids)
		obj := fmt.Sprintf("%d large objects", len(b.oids))
		switch k.kind {
		case "own":
			if k.role == k.target {
				e.fail(CheckLargeObjectPrivilege, obj, k.position, problem("role %q owns %d large objects (%s): no row-level security policy filters a large object, so %s (ALTER LARGE OBJECT <oid> OWNER TO a role that runs no request code)", k.role, len(b.oids), sample, largeObjectReaches(k.position)))
			} else {
				e.fail(CheckLargeObjectPrivilege, obj, k.position, problem("role %q holds the privileges of the owner of %d large objects, %q (%s): no row-level security policy filters a large object, so %s (ALTER LARGE OBJECT <oid> OWNER TO a role that runs no request code)", k.role, len(b.oids), k.target, sample, largeObjectReaches(k.position)))
			}
		case "grant":
			e.fail(CheckLargeObjectPrivilege, obj, k.position, problem("%d large objects (%s) are granted to role %q: no row-level security policy filters a large object, so %s (REVOKE SELECT, UPDATE ON LARGE OBJECT <oid> FROM %s)", len(b.oids), sample, k.target, largeObjectReaches(k.position), k.quoted))
		case "public":
			e.fail(CheckLargeObjectPrivilege, obj, "", problem("%d large objects (%s) are granted to PUBLIC: no row-level security policy filters a large object, so %s (REVOKE SELECT, UPDATE ON LARGE OBJECT <oid> FROM PUBLIC)", len(b.oids), sample, largeObjectReaches("")))
		}
	}
	for _, role := range roles {
		if !reached[role.name] {
			e.pass(CheckLargeObjectPrivilege, "", role.position)
		}
	}
}

func formatSampleOIDs(oids []string) string {
	if len(oids) <= maxLargeObjectSamples {
		return "oids " + strings.Join(oids, ", ")
	}
	return fmt.Sprintf("e.g. oids %s, ...", strings.Join(oids[:maxLargeObjectSamples], ", "))
}

func largeObjectReaches(role Role) string {
	switch role {
	case RoleTenant:
		return "every tenant's transaction reads and rewrites it, whoever wrote it"
	case RoleLogin:
		return "any connection outside db.Tx reads and rewrites it"
	default:
		return "every tenant's transaction and any connection outside db.Tx read and rewrite it"
	}
}

func largeObjectOwnership(role, oid string, owner roleName, reaches string) error {
	if role == owner.name {
		return problem("role %q owns large object %s: no row-level security policy filters a large object, so %s (ALTER LARGE OBJECT %s OWNER TO a role that runs no request code)", role, oid, reaches, oid)
	}
	return problem("role %q holds the privileges of the owner of large object %s, %q: no row-level security policy filters a large object, so %s (ALTER LARGE OBJECT %s OWNER TO a role that runs no request code)", role, oid, owner.name, reaches, oid)
}

func largeObjectGrant(oid, to, quoted, reaches string) error {
	return problem("large object %s is granted to %s: no row-level security policy filters a large object, so %s (REVOKE SELECT, UPDATE ON LARGE OBJECT %s FROM %s)", oid, to, reaches, oid, quoted)
}

// table judges one tenant table: that it is a table, then every rule for
// tables.
func (e *evaluation) table(t *relation) {
	e.pass(CheckTableExists, t.display, "")
	if !t.isTable() {
		e.fail(CheckTableKind, t.display, "", problem("%q is not a table", t.display))
		return
	}
	e.pass(CheckTableKind, t.display, "")
	for _, rule := range tableRules {
		rule(e, t)
	}
}

// --- The roles. ---

// ruleServerFloor: the server carries the fixes for CVE-2024-10976. A
// server below the floor is reported, not stopped for: the rest of the
// catalog is no less true.
func ruleServerFloor(e *evaluation) {
	e.verdict(CheckServerFloor, "", "", serverFloorFinding(e.s.roles.server))
}

// ruleLoginAttributes: the login is neither superuser nor BYPASSRLS.
func ruleLoginAttributes(e *evaluation) {
	r := &e.s.roles
	e.verdict(CheckRoleSuperuser, "", RoleLogin, when(r.loginSuper, "role %q is a superuser, which bypasses every row-level security policy; connect as a non-superuser role", r.login.name))
	e.verdict(CheckRoleBypassRLS, "", RoleLogin, when(r.loginBypass, "role %q has BYPASSRLS, which bypasses every row-level security policy", r.login.name))
}

// ruleRoleMembership: the login can switch into both roles — a member,
// and from PostgreSQL 16 with the SET option.
func ruleRoleMembership(e *evaluation) {
	r := &e.s.roles
	for _, role := range e.s.switchedRoles() {
		e.verdict(CheckRoleMembership, "", role.position, when(!role.member, "role %q is not granted to %q; SET ROLE will fail at runtime", role.name, r.login.name))
		if role.member && r.server >= firstVersionWithSetOption {
			// The right to switch is judged of a member only: of a role
			// the login does not hold, it would be the same fault said
			// twice. Before PostgreSQL 16 there is no SET option, and
			// membership is the right to switch.
			e.verdict(CheckRoleSetOption, "", role.position, when(!role.canSet, "role %q is granted to %q without the SET option; SET ROLE will fail at runtime (GRANT %s TO %s WITH SET TRUE)", role.name, r.login.name, role.quoted, r.login.quoted))
		}
	}
}

// ruleSwitchedAttributes: neither configured role is superuser or
// BYPASSRLS. A transaction runs as the role it switches into, and an
// attribute on it is worth what it would be on the login: every row.
func ruleSwitchedAttributes(e *evaluation) {
	for _, role := range e.s.switchedRoles() {
		e.verdict(CheckRoleSuperuser, "", role.position, when(role.super, "role %q is a superuser, which bypasses every row-level security policy in each transaction that switches into it (ALTER ROLE %s NOSUPERUSER)", role.name, role.quoted))
		e.verdict(CheckRoleBypassRLS, "", role.position, when(role.bypass, "role %q has BYPASSRLS, which bypasses every row-level security policy in each transaction that switches into it (ALTER ROLE %s NOBYPASSRLS)", role.name, role.quoted))
	}
}

// ruleTenantInheritsCentral: the tenant role does not hold the central
// role's privileges, which would carry the central policies into every
// tenant transaction.
func ruleTenantInheritsCentral(e *evaluation) {
	r := &e.s.roles
	if e.s.centralPool {
		if r.centralLogin.name == "" {
			return
		}
		tenant := r.switched[0]
		e.verdict(CheckTenantInheritsCentral, "", RoleLogin, when(r.loginReachesCentral,
			"the tenant login %q is a member of the central pool login %q, so a tenant connection can switch into it (REVOKE %s FROM %s)",
			r.login.name, r.centralLogin.name, r.centralLogin.quoted, r.login.quoted))
		e.verdict(CheckTenantInheritsCentral, "", RoleTenant, when(r.tenantReachesCentralLogin,
			"the tenant role %q is a member of the central pool login %q, so tenant transactions can reach it (REVOKE %s FROM %s)",
			tenant.name, r.centralLogin.name, r.centralLogin.quoted, tenant.quoted))
		return
	}
	tenant, central := r.switched[0], r.switched[1]
	e.verdict(CheckTenantInheritsCentral, "", RoleTenant, when(r.tenantReachesCentral,
		"the central role %q reaches the tenant role %q, so the central policies apply inside every tenant transaction and a tenant reads every row (REVOKE %s FROM %s)",
		central.name, tenant.name, central.quoted, tenant.quoted))
}

// ruleLoginDefaultRole: a connection starts as the login itself. A role
// default (ALTER ROLE ... SET role) or a role option in the connection
// string makes every connection start as another role, and a query that
// skips the package then runs as that role — outside the restrictive
// policy written for the login, and above every policy when the role is
// a superuser or has BYPASSRLS.
func ruleLoginDefaultRole(e *evaluation) {
	r := &e.s.roles
	if r.current.name == "" || r.current.name == r.login.name {
		e.pass(CheckLoginDefaultRole, "", RoleLogin)
		return
	}
	above := ""
	if r.currentSuper || r.currentBypass {
		above = ", which stands above every row-level security policy"
	}
	e.fail(CheckLoginDefaultRole, "", RoleLogin, problem(
		"the login role %q starts every connection as %q%s, so a query that skips the package runs as that role and outside the policies written for the login (ALTER ROLE %s RESET role, and drop any role option from the connection string)",
		r.login.name, r.current.name, above, r.login.quoted))
}

// ruleLoginInherits: the login holds none of the configured roles'
// privileges without switching into them. A login that inherits them can
// read and write, outside any transaction the package began, every table
// they were granted — every shared table without a policy, every
// materialized view — and only the restrictive policy keeps it out of
// the tenant tables.
func ruleLoginInherits(e *evaluation) {
	r := &e.s.roles
	for _, role := range e.s.switchedRoles() {
		if !role.member {
			continue
		}
		fix := fmt.Sprintf("ALTER ROLE %s NOINHERIT", r.login.quoted)
		if r.server >= firstVersionWithSetOption {
			// From 16 the attribute only sets the default for new
			// grants; the grant itself carries the option.
			fix = fmt.Sprintf("GRANT %s TO %s WITH INHERIT FALSE", role.quoted, r.login.quoted)
		}
		e.verdict(CheckLoginInherits, "", role.position, when(role.inherited,
			"the login role %q inherits the privileges of %q, so a query that skips the package reaches every table %q was granted (%s)",
			r.login.name, role.name, role.name, fix))
	}
}

// --- Tables and partitions. ---

// ruleTablePrivileges: no role the application acts as can empty the
// table or switch its protection off.
func ruleTablePrivileges(e *evaluation, t *relation) { e.privileges(t) }

// ruleRLSEnabled: ENABLE ROW LEVEL SECURITY.
func ruleRLSEnabled(e *evaluation, t *relation) {
	e.verdict(CheckRLSEnabled, t.display, "", when(!t.rls, "row level security is not enabled on table %q (ALTER TABLE %s ENABLE ROW LEVEL SECURITY)", t.display, t.display))
}

// ruleRLSForced: FORCE ROW LEVEL SECURITY, without which the owner stands
// above the policies.
func ruleRLSForced(e *evaluation, t *relation) {
	e.verdict(CheckRLSForced, t.display, "", when(!t.forced, "row level security is not forced on table %q (ALTER TABLE %s FORCE ROW LEVEL SECURITY)", t.display, t.display))
}

// rulePartitions runs the partition rules on every partition of a
// partitioned table. ENABLE and FORCE on a partitioned table do not reach
// its partitions, and a partition queried by name answers with its own
// flags alone; being nameable is also why each partition is asked, on its
// own, what the roles hold on it.
func rulePartitions(e *evaluation, t *relation) {
	if t.kind != kindPartitioned {
		return
	}
	for _, p := range t.partitions {
		for _, rule := range partitionRules {
			rule(e, t, p)
		}
	}
}

func rulePartitionRLSEnabled(e *evaluation, t, p *relation) {
	e.verdict(CheckRLSEnabled, p.display, "", when(!p.rls, "row level security is not enabled on partition %q of table %q (ALTER TABLE %s ENABLE ROW LEVEL SECURITY)", p.display, t.display, p.display))
}

func rulePartitionRLSForced(e *evaluation, t, p *relation) {
	e.verdict(CheckRLSForced, p.display, "", when(!p.forced, "row level security is not forced on partition %q of table %q (ALTER TABLE %s FORCE ROW LEVEL SECURITY)", p.display, t.display, p.display))
}

// rulePolicyPerRole: each configured role has at least one permissive
// policy that applies to it — written for it, or for a role whose
// privileges it holds: without one the role sees nothing. A policy bound
// to PUBLIC is not counted; rulePolicyPublic reports it.
func rulePolicyPerRole(e *evaluation, t *relation) {
	for _, role := range e.s.switchedRoles() {
		n := countPolicies(t, func(p policy) bool {
			reaches := p.reachesTenant
			if role.position == RoleCentral {
				reaches = p.reachesCentral
			}
			return p.permissive && reaches && !slices.Contains(p.roles, "public")
		})
		quoted := role.quoted
		if quoted == "" {
			quoted = role.name
		}
		e.verdict(CheckPolicy, t.display, role.position, when(n == 0, "table %q has no policy for role %q, so the role sees nothing (CREATE POLICY ... TO %s)", t.display, role.name, quoted))
	}
}

// rulePolicyPublic: no permissive policy applies to PUBLIC, which is
// every role. A restrictive one only narrows what the others allow, as a
// deny for every role does.
func rulePolicyPublic(e *evaluation, t *relation) {
	n := countPolicies(t, func(p policy) bool { return p.permissive && slices.Contains(p.roles, "public") })
	e.verdict(CheckPolicyPublic, t.display, "", when(n > 0, "table %q has a policy bound TO PUBLIC, which applies to every role and defeats tenant isolation", t.display))
}

// ruleRestrictivePolicy: a restrictive policy applies to the login. With
// the default INHERIT the login matches the permissive policies through
// its memberships, so the restrictive policy written for it is all that
// leaves a query which skips the role switch nothing. A policy applies to
// a role through membership, so one written for a role the login
// inherits, or for PUBLIC, is read the way the server applies it.
//
// Only a deny counts: a restrictive policy for every command whose USING
// is false and whose WITH CHECK, when it has one, is false too. One that
// covers SELECT alone leaves UPDATE and DELETE to the permissive
// policies, and one that filters on anything else leaves what it lets
// through.
func ruleRestrictivePolicy(e *evaluation, t *relation) {
	login := e.s.roles.login
	n := countPolicies(t, func(p policy) bool {
		return !p.permissive && p.reachesLogin && p.cmd == "*" && p.using == "false" && (p.withCheck == "" || p.withCheck == "false")
	})
	e.verdict(CheckRestrictivePolicy, t.display, RoleLogin, when(n == 0, "table %q has no restrictive policy that denies the login role %q every command: a query that skips the role switch matches the permissive policies through membership and reads every row (CREATE POLICY bare_login_deny ON %s AS RESTRICTIVE TO %s USING (false) WITH CHECK (false))", t.display, login.name, t.display, login.quoted))
}

// rulePolicyUsing: every permissive policy that applies to the tenant
// role limits what it reads to the tenant: its USING reads the configured
// setting. Permissive policies are OR'ed, so one that does not — USING
// (true), or a filter on anything else — hands the tenant role every row
// it lets through, whatever the others say. A table that holds no rows
// gives the probes nothing to measure; this is what catches it there.
func rulePolicyUsing(e *evaluation, t *relation) {
	for _, p := range tenantPolicies(t) {
		if p.cmd == "a" {
			continue // an INSERT policy has no USING; rulePolicyWithCheck judges it
		}
		e.verdict(CheckPolicyUsing, t.display, RoleTenant, when(!e.readsSetting(p.using),
			"table %q: policy %q lets the tenant role read rows its USING does not limit to the tenant, since it does not read the setting %q (ALTER POLICY %s ON %s USING (... current_setting(%s, true) ...))",
			t.display, p.name, e.s.cfg.Setting, quoteIdent(p.name), t.display, quoteLiteral(e.s.cfg.Setting)))
	}
}

// rulePolicyWithCheck: every permissive policy that lets the tenant role
// write limits what it writes to the tenant. A WITH CHECK that does not
// read the setting — WITH CHECK (true) — lets a tenant insert rows for
// another tenant, or move its own rows to one. A policy for every command
// or for UPDATE without a WITH CHECK falls back to its USING, which
// rulePolicyUsing judges.
func rulePolicyWithCheck(e *evaluation, t *relation) {
	for _, p := range tenantPolicies(t) {
		if p.cmd != "a" && p.cmd != "w" && p.cmd != "*" {
			continue
		}
		if p.withCheck == "" && p.cmd != "a" {
			continue
		}
		e.verdict(CheckPolicyWithCheck, t.display, RoleTenant, when(!e.readsSetting(p.withCheck),
			"table %q: policy %q lets the tenant role write rows its WITH CHECK does not limit to the tenant, since it does not read the setting %q (ALTER POLICY %s ON %s WITH CHECK (... current_setting(%s, true) ...))",
			t.display, p.name, e.s.cfg.Setting, quoteIdent(p.name), t.display, quoteLiteral(e.s.cfg.Setting)))
	}
}

// tenantPolicies are a table's permissive policies that apply to the
// tenant role, other than those bound to PUBLIC, which rulePolicyPublic
// reports already.
func tenantPolicies(t *relation) []policy {
	var out []policy
	for _, p := range t.policies {
		if p.permissive && p.reachesTenant && !slices.Contains(p.roles, "public") {
			out = append(out, p)
		}
	}
	return out
}

// readsSetting reports whether a policy expression, as the server prints
// it, reads the configured setting. The server prints the call as
// current_setting('name'::text ...), so the name's literal is what is
// looked for. A policy that reaches the setting only through a function
// of its own is not seen: downgrade or skip the check for it.
func (e *evaluation) readsSetting(expr string) bool {
	return strings.Contains(strings.ToLower(expr), "current_setting("+strings.ToLower(quoteLiteral(e.s.cfg.Setting)))
}

// ruleSharedWrite: a shared table holds no tenant rows and carries no
// tenant policy, so nothing keeps a write inside one tenant: the tenant
// role must not be able to write it. One SQL injection in a tenant
// transaction could otherwise add its user to another tenant's members.
func ruleSharedWrite(e *evaluation, t *relation) {
	e.verdict(CheckSharedWrite, t.display, RoleTenant, when(t.writable,
		"shared table %q can be written by the tenant role, and no policy keeps a write there inside one tenant (REVOKE INSERT, UPDATE, DELETE ON %s FROM %s)",
		t.display, t.display, e.s.roles.switched[0].quoted))
}

// ruleRowCount: the count that decides whether the probes run is reported
// when it fails, as a check that could not decide.
func ruleRowCount(e *evaluation, t *relation) {
	if t.rowsErr != nil {
		e.errored(CheckRowCount, t.display, "", t.rowsErr)
	}
}

// countPolicies counts a table's policies that match.
func countPolicies(t *relation, match func(policy) bool) int {
	n := 0
	for _, p := range t.policies {
		if match(p) {
			n++
		}
	}
	return n
}

// privileges requires that no role the application acts as can empty a
// relation or switch off its protection.
//
// TRUNCATE is not subject to row-level security: with it, one statement
// inside a tenant transaction removes every tenant's rows, and the
// restrictive policy that denies the bare login does not reach it either.
// The privileges of the owner let a role do what only an owner may —
// DISABLE and NO FORCE ROW LEVEL SECURITY, DROP POLICY — inside the same
// transaction that then reads every row, FORCE notwithstanding. A role
// that is the owner itself is told so, since there is no membership to
// revoke.
func (e *evaluation) privileges(r *relation) {
	roles := &e.s.roles
	seen := make(map[string]bool, 3)
	type privRole struct {
		actingRole
		quoted string
		above  bool
		holds  holds
	}
	checkRoles := make([]privRole, 0, 3)
	checkRoles = append(checkRoles, privRole{roles.switched[0].actingRole, roles.switched[0].quoted, roles.switched[0].above(), r.held.tenant})
	if !e.s.centralPool {
		checkRoles = append(checkRoles, privRole{roles.switched[1].actingRole, roles.switched[1].quoted, roles.switched[1].above(), r.held.central})
	}
	checkRoles = append(checkRoles, privRole{actingRole{roles.login.name, RoleLogin}, roles.login.quoted, roles.loginSuper || roles.loginBypass, r.held.login})
	for _, role := range checkRoles {
		// A name two of them share is judged once, and a role already
		// reported as standing above the policies holds everything on
		// every relation by definition: said again here, it would only
		// suggest a revoke that does not exist.
		if seen[role.name] || role.above {
			continue
		}
		seen[role.name] = true
		e.verdict(CheckPrivilegeTruncate, r.display, role.position, when(role.holds.truncate, "role %q can TRUNCATE %s, which no row-level security policy filters: one statement empties it of every tenant's rows (REVOKE TRUNCATE ON %s FROM %s)", role.name, r.display, r.display, role.quoted))
		e.verdict(CheckPrivilegeOwner, r.display, role.position, ownership(role.name, r.display, r.owner, role.quoted, role.holds.owns))
	}
}

// ownership is the finding for a role that holds the privileges of a
// relation's owner — as the owner itself, or through a membership — and
// nil when it holds none.
func ownership(role, relation string, owner roleName, quoted string, owns bool) error {
	switch {
	case !owns:
		return nil
	case role == owner.name:
		return problem("role %q owns %s, and an owner can switch its protection off (ALTER TABLE %s OWNER TO a role that runs no request code)", role, relation, relation)
	default:
		return problem("role %q holds the privileges of the owner of %s, %q, and an owner can switch its protection off (REVOKE %s FROM %s)", role, relation, owner.name, owner.quoted, quoted)
	}
}

// --- Views and materialized views. ---

// views requires security_invoker on every view the tenant role can read
// that reaches a tenant table. Without it a view runs under its owner's
// rights: an owner above the base tables' policies — a superuser or a
// role with BYPASSRLS, which is what migrations usually run as — reads
// every tenant's rows, and the view hands them to anyone it grants SELECT
// to. A view over shared tables is not affected, whoever owns it, nor is
// one the tenant role cannot read.
func (e *evaluation) views() {
	c := e.s.catalog
	// tenant holds every table that belongs to a tenant table: the table
	// itself and each of its partitions (including partitions in schemas
	// outside the verified set).
	tenant := make(map[uint32]bool)
	for _, r := range c.byOID {
		if r.isTable() && !c.exempt[c.rootOf(r).oid] {
			tenant[r.oid] = true
		}
	}
	var suspect []*relation
	for _, r := range c.rels {
		if r.kind != kindView || (!r.readable && !r.loginReadable) {
			continue
		}
		if r.invoker {
			if r.readable {
				e.pass(CheckViewInvoker, r.display, RoleTenant)
			}
			if r.loginReadable && !r.readable {
				e.pass(CheckViewInvoker, r.display, RoleLogin)
			}
			continue
		}
		suspect = append(suspect, r)
	}
	for _, view := range suspect {
		readsTenant := slices.ContainsFunc(c.reaches[view.oid], func(dep uint32) bool { return tenant[dep] })
		if view.readable {
			// security_invoker arrived in PostgreSQL 15; before it the only
			// fix is that the tenant role cannot read the view.
			fix := fmt.Sprintf("ALTER VIEW %s SET (security_invoker = true)", view.display)
			if e.s.roles.server < 150000 {
				fix = fmt.Sprintf("REVOKE SELECT ON %s FROM %s", view.display, e.s.roles.switched[0].quoted)
			}
			e.verdict(CheckViewInvoker, view.display, RoleTenant, when(readsTenant,
				"view %q is readable by the tenant role but runs under its owner's rights, above the row-level security of the tenant tables it reads (%s)",
				view.display, fix))
		}
		if view.loginReadable && !view.readable {
			fix := fmt.Sprintf("ALTER VIEW %s SET (security_invoker = true)", view.display)
			if e.s.roles.server < 150000 {
				fix = fmt.Sprintf("make the login NOINHERIT, or REVOKE SELECT ON %s FROM %s and the roles it inherits", view.display, e.s.roles.login.quoted)
			}
			e.verdict(CheckViewInvoker, view.display, RoleLogin, when(readsTenant,
				"view %q is readable by the login role %q outside any tenant transaction and runs under its owner's rights, above the row-level security of the tenant tables it reads (%s)",
				view.display, e.s.roles.login.name, fix))
		}
	}
}

// materializedViews requires that the tenant role hold no SELECT on any
// materialized view in the verified schemas. A materialized view stores
// the rows its owner's query returned when it was refreshed — above the
// policies, when the owner is the migration role — and nothing filters
// them afterwards. There is no protected form to look for, so the only
// safe reading is none.
func (e *evaluation) materializedViews() {
	for _, r := range e.s.catalog.rels {
		if r.kind != kindMatview {
			continue
		}
		e.verdict(CheckMatviewGrant, r.display, RoleTenant, when(r.readable,
			"materialized view %q is readable by the tenant role; it stores a snapshot taken under its owner's rights, which no policy filters (REVOKE SELECT ON %s FROM %s)",
			r.display, r.display, e.s.roles.switched[0].quoted))
		// The login reads it outside any transaction the package began,
		// as itself or through what it inherits.
		login := e.s.roles.login
		e.verdict(CheckMatviewGrant, r.display, RoleLogin, when(r.loginReadable,
			"materialized view %q is readable by the login role %q outside any tenant transaction; it stores a snapshot taken under its owner's rights, which no policy filters (make the login NOINHERIT, or REVOKE SELECT ON %s FROM the roles it inherits)",
			r.display, login.name, r.display))
	}
}

// --- The probes. ---

// ruleProbes judges what the probes measured on a table that holds rows:
// the tenant column, an existing tenant seeing its own rows and no other
// tenant's, and an unknown tenant seeing none. A probe whose read failed
// is a check that could not decide, never one that passed.
func ruleProbes(e *evaluation, t *relation) {
	p, column := t.probe, e.s.column
	switch {
	case p.noColumn:
		e.fail(CheckTenantIDColumn, t.display, "", problem("table %q has no %s column; Verify assumes the reference schema (VerifyOptions.TenantColumn names another)", t.display, column))
		return
	case p.tenantErr != nil:
		e.errored(CheckProbeExisting, t.display, RoleTenant, problem("table %q: reading a probe tenant: %w", t.display, p.tenantErr))
		return
	}
	e.pass(CheckTenantIDColumn, t.display, "")
	if p.seenErr != nil {
		e.errored(CheckProbeExisting, t.display, RoleTenant, problem("table %q: probing as the tenant role: %w", t.display, p.seenErr))
		return
	}
	switch {
	case !p.seenOwn:
		e.fail(CheckProbeExisting, t.display, RoleTenant, problem("table %q: the tenant role sees none of an existing tenant's rows; the policy does not match the configured setting %q", t.display, e.s.cfg.Setting))
	case p.seenOther:
		e.fail(CheckProbeExisting, t.display, RoleTenant, problem("table %q: the tenant role sees other tenants' rows as an existing tenant; a policy does not limit it to the tenant", t.display))
	default:
		e.pass(CheckProbeExisting, t.display, RoleTenant)
	}
	switch {
	case p.sentinelErr != nil:
		e.errored(CheckProbeUnknown, t.display, RoleTenant, problem("table %q: building an unknown tenant: %w", t.display, p.sentinelErr))
		return
	case p.leakedErr != nil:
		e.errored(CheckProbeUnknown, t.display, RoleTenant, problem("table %q: probing as an unknown tenant: %w", t.display, p.leakedErr))
		return
	}
	e.verdict(CheckProbeUnknown, t.display, RoleTenant, when(p.leaked, "table %q: the tenant role sees rows for an unknown tenant", t.display))
}

// --- Shared tables. ---

// sharedEntry is how one entry of Shared classified: the tables it
// matches, and the finding when it exempts none or matches tables in more
// than one schema.
type sharedEntry struct {
	name    string
	matched []uint32
	problem error // nil when the entry exempts the tables it matches
}

// sharedTables returns the relations that shared exempts from the tenant
// checks, and each entry with what came of it.
func sharedTables(rels []*relation, shared []string) (map[uint32]bool, []sharedEntry) {
	exempt := make(map[uint32]bool)
	var entries []sharedEntry
	for _, entry := range shared {
		schema, plain := splitTableName(entry)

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

		e := sharedEntry{name: entry, matched: matched}
		switch {
		case len(matched) == 0:
			e.problem = problem("%q is listed as shared but matches no table in the verified schemas", entry)
		case len(schemas) > 1:
			e.problem = problem("%q is listed as shared and names a table in %d schemas (%s); qualify it as schema.table", entry, len(schemas), strings.Join(slices.Sorted(maps.Keys(schemas)), ", "))
		default:
			for _, oid := range matched {
				exempt[oid] = true
			}
		}
		entries = append(entries, e)
	}
	return exempt, entries
}

// --- The server floor. ---

// firstVersionWithSetOption is the server_version_num of PostgreSQL 16,
// the first release whose pg_has_role accepts 'SET'; before it the server
// rejects the string. Nothing is lost by asking for membership instead
// there: no grant can withhold SET ROLE before 16.
const firstVersionWithSetOption = 160000

// cve202410976FixedMinor maps each PostgreSQL major version that received
// a fix for CVE-2024-10976 to the first minor release that carries it.
// On an older release a query planned under one role can keep that role's
// policies when it is reused under another — which is how this package's
// statements run: one login role, the tenant role in one transaction and
// the central role in the next, and a statement cache on each connection.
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
// on its branch, and nil for a server that carries the fix.
func serverFloorFinding(version int) error {
	const why = `: on it a query planned under one role and reused under another can keep the first role's policies; this package switches roles in every transaction on connections that cache plans, so a tenant transaction can run under the central policies and read every row (upgrade to `
	major, minor := version/10000, version%10000
	fixed, hasFix := cve202410976FixedMinor[major]
	switch {
	case hasFix && minor >= fixed, major > newestFixedMajor:
		return nil
	case hasFix:
		return problem("the server is PostgreSQL %s, older than %s, the release that fixed CVE-2024-10976%s%s or newer)",
			serverRelease(version), serverRelease(major*10000+fixed), why, serverRelease(major*10000+fixed))
	default:
		oldest := oldestFixedMajor*10000 + cve202410976FixedMinor[oldestFixedMajor]
		return problem("the server is PostgreSQL %s, and no release of its major version fixes CVE-2024-10976%s%s or newer, the oldest release that has the fix)",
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

// --- Findings. ---

// findings accumulates what an evaluation found: every check with its
// outcome, and the faults and the checks that could not decide in the
// order the error joins them. fail and errored add to both, so the error
// and the report cannot disagree.
type findings struct {
	problems []error
	list     []Finding

	// skip and severity are VerifyOptions': a skipped check records
	// nothing, and a fault of a check downgraded to a warning is recorded
	// as one and left out of the error.
	skip     []Check
	severity map[Check]Severity
}

// pass records a check that held on object, as far as role is concerned.
func (f *findings) pass(check Check, object string, role Role) {
	if slices.Contains(f.skip, check) {
		return
	}
	f.list = append(f.list, Finding{Check: check, Object: object, Role: role, Outcome: OutcomePass})
}

// fail records a check that found a fault. problem is the finding's line
// of the error, and its Message.
func (f *findings) fail(check Check, object string, role Role, problem error) {
	f.record(check, object, role, OutcomeFail, problem)
}

// errored records a check that could not decide, with the read's error:
// one that could not run never reads as one that passed.
func (f *findings) errored(check Check, object string, role Role, problem error) {
	f.record(check, object, role, OutcomeError, problem)
}

func (f *findings) record(check Check, object string, role Role, outcome Outcome, problem error) {
	if slices.Contains(f.skip, check) {
		return
	}
	if outcome == OutcomeWarn || (outcome == OutcomeFail && f.severity[check] == SeverityWarning) {
		f.list = append(f.list, Finding{Check: check, Object: object, Role: role, Outcome: OutcomeWarn, Message: problem.Error()})
		return
	}
	finding := Finding{Check: check, Object: object, Role: role, Outcome: outcome, Message: problem.Error()}
	f.problems = append(f.problems, FindingError{Finding: finding, err: problem})
	f.list = append(f.list, finding)
}

// verdict records the outcome of one check: a pass when problem is nil,
// and the fault otherwise.
func (f *findings) verdict(check Check, object string, role Role, problem error) {
	if problem == nil {
		f.pass(check, object, role)
		return
	}
	f.fail(check, object, role, problem)
}

// when is the finding for a check whose fault is present — a superuser,
// a TRUNCATE grant — and nil when it is not.
func when(present bool, format string, args ...any) error {
	if !present {
		return nil
	}
	return problem(format, args...)
}
