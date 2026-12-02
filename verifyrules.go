package tenancy

import (
	"fmt"
	"maps"
	"slices"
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
}

// tableRules run on each tenant table, in order.
var tableRules = []func(*evaluation, *relation){
	ruleTablePrivileges,
	ruleRLSEnabled,
	ruleRLSForced,
	rulePartitions,
	rulePolicyPerRole,
	rulePolicyPublic,
	ruleRestrictivePolicy,
	ruleRowCount,
}

// partitionRules run on each partition of a partitioned tenant table, in
// order, as part of that table.
var partitionRules = []func(*evaluation, *relation, *relation){
	func(e *evaluation, _ *relation, p *relation) { e.privileges(p) },
	rulePartitionRLSEnabled,
	rulePartitionRLSForced,
}

// probeRules run on each tenant table that holds rows, once the catalog
// rules have run on every object.
var probeRules = []func(*evaluation, *relation){
	ruleProbes,
}

// evaluate judges a snapshot: the roles, then — when the catalog was read
// — every object in it, then the probes.
func evaluate(s *snapshot) *evaluation {
	e := &evaluation{s: s, findings: findings{list: []Finding{}}}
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
	if len(c.existing) == 0 {
		return
	}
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
			// A shared table is exempt from the tenant checks only: the
			// roles must still hold nothing on it.
			e.privileges(r)
		case e.s.isTenantRoot(r):
			e.table(r)
		}
	}
	e.views()
	e.materializedViews()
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
	for _, role := range r.switched {
		e.verdict(CheckRoleMembership, "", role.position, when(!role.member, "role %q is not granted to %q; SET ROLE will fail at runtime", role.name, r.login.name))
		if role.member {
			// The right to switch is judged of a member only: of a role
			// the login does not hold, it would be the same fault said
			// twice.
			e.verdict(CheckRoleSetOption, "", role.position, when(!role.canSet, "role %q is granted to %q without the SET option; SET ROLE will fail at runtime (GRANT %s TO %s WITH SET TRUE)", role.name, r.login.name, role.quoted, r.login.quoted))
		}
	}
}

// ruleSwitchedAttributes: neither configured role is superuser or
// BYPASSRLS. A transaction runs as the role it switches into, and an
// attribute on it is worth what it would be on the login: every row.
func ruleSwitchedAttributes(e *evaluation) {
	for _, role := range e.s.roles.switched {
		e.verdict(CheckRoleSuperuser, "", role.position, when(role.super, "role %q is a superuser, which bypasses every row-level security policy in each transaction that switches into it (ALTER ROLE %s NOSUPERUSER)", role.name, role.quoted))
		e.verdict(CheckRoleBypassRLS, "", role.position, when(role.bypass, "role %q has BYPASSRLS, which bypasses every row-level security policy in each transaction that switches into it (ALTER ROLE %s NOBYPASSRLS)", role.name, role.quoted))
	}
}

// ruleTenantInheritsCentral: the tenant role does not hold the central
// role's privileges, which would carry the central policies into every
// tenant transaction.
func ruleTenantInheritsCentral(e *evaluation) {
	r := &e.s.roles
	tenant, central := r.switched[0], r.switched[1]
	e.verdict(CheckTenantInheritsCentral, "", RoleTenant, when(r.tenantReachesCentral,
		"the central role %q reaches the tenant role %q, so the central policies apply inside every tenant transaction and a tenant reads every row (REVOKE %s FROM %s)",
		central.name, tenant.name, central.quoted, tenant.quoted))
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

// rulePolicyPerRole: each configured role has at least one policy, by
// name: without one the role sees nothing.
func rulePolicyPerRole(e *evaluation, t *relation) {
	for _, role := range e.s.switchedInto() {
		n := countPolicies(t, func(p policy) bool { return slices.Contains(p.roles, role.name) })
		e.verdict(CheckPolicy, t.display, role.position, when(n == 0, "table %q has no policy for role %q, so the role sees nothing (CREATE POLICY ... TO %s)", t.display, role.name, role.name))
	}
}

// rulePolicyPublic: no policy applies to PUBLIC, which is every role.
func rulePolicyPublic(e *evaluation, t *relation) {
	n := countPolicies(t, func(p policy) bool { return slices.Contains(p.roles, "public") })
	e.verdict(CheckPolicyPublic, t.display, "", when(n > 0, "table %q has a policy bound TO PUBLIC, which applies to every role and defeats tenant isolation", t.display))
}

// ruleRestrictivePolicy: a restrictive policy applies to the login. With
// the default INHERIT the login matches the permissive policies through
// its memberships, so the restrictive policy written for it is all that
// leaves a query which skips the role switch nothing. A policy applies to
// a role through membership, so one written for a role the login
// inherits, or for PUBLIC, is read the way the server applies it.
func ruleRestrictivePolicy(e *evaluation, t *relation) {
	login := e.s.roles.login
	n := countPolicies(t, func(p policy) bool { return !p.permissive && p.reachesLogin })
	e.verdict(CheckRestrictivePolicy, t.display, RoleLogin, when(n == 0, "table %q has no restrictive policy for the login role %q: a query that skips the role switch matches the permissive policies through membership and reads every row (CREATE POLICY bare_login_deny ON %s AS RESTRICTIVE TO %s USING (false))", t.display, login.name, t.display, login.quoted))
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
	for _, role := range []struct {
		actingRole
		quoted string
		above  bool
		holds  holds
	}{
		{roles.switched[0].actingRole, roles.switched[0].quoted, roles.switched[0].above(), r.held.tenant},
		{roles.switched[1].actingRole, roles.switched[1].quoted, roles.switched[1].above(), r.held.central},
		{actingRole{roles.login.name, RoleLogin}, roles.login.quoted, roles.loginSuper || roles.loginBypass, r.held.login},
	} {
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
	// itself and each of its partitions.
	tenant := make(map[uint32]bool)
	for _, r := range c.rels {
		if r.isTable() && !c.exempt[c.rootOf(r).oid] {
			tenant[r.oid] = true
		}
	}
	var suspect []*relation
	for _, r := range c.rels {
		if r.kind != kindView || !r.readable {
			continue
		}
		if securityInvoker(r.options) {
			e.pass(CheckViewInvoker, r.display, RoleTenant)
			continue
		}
		suspect = append(suspect, r)
	}
	for _, view := range suspect {
		e.verdict(CheckViewInvoker, view.display, RoleTenant, when(slices.ContainsFunc(c.reaches[view.oid], func(dep uint32) bool { return tenant[dep] }),
			"view %q is readable by the tenant role but runs under its owner's rights, above the row-level security of the tenant tables it reads (ALTER VIEW %s SET (security_invoker = true))",
			view.display, view.display))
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
			r.display, r.display, e.s.cfg.TenantRole))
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

// --- The probes. ---

// ruleProbes judges what the probes measured on a table that holds rows:
// the tenant_id column the reference schema has, an existing tenant
// seeing exactly its own rows, and an unknown tenant seeing none. A probe
// whose read failed is a check that could not decide, never one that
// passed.
func ruleProbes(e *evaluation, t *relation) {
	p := t.probe
	switch {
	case p.noColumn:
		e.fail(CheckTenantIDColumn, t.display, "", problem("table %q has no tenant_id column; Verify assumes the reference schema", t.display))
		return
	case p.tenantErr != nil:
		e.errored(CheckProbeExisting, t.display, RoleTenant, problem("table %q: reading a probe tenant: %w", t.display, p.tenantErr))
		return
	}
	e.pass(CheckTenantIDColumn, t.display, "")
	switch {
	case p.centralErr != nil:
		e.errored(CheckProbeExisting, t.display, RoleTenant, problem("table %q: counting the probe tenant: %w", t.display, p.centralErr))
		return
	case p.seenErr != nil:
		e.errored(CheckProbeExisting, t.display, RoleTenant, problem("table %q: probing as the tenant role: %w", t.display, p.seenErr))
		return
	}
	e.verdict(CheckProbeExisting, t.display, RoleTenant, when(p.seen != p.central, "table %q: the tenant role sees %d of %d rows for an existing tenant; the policy does not match the configured setting %q", t.display, p.seen, p.central, e.s.cfg.Setting))
	if p.leakedErr != nil {
		e.errored(CheckProbeUnknown, t.display, RoleTenant, problem("table %q: probing as an unknown tenant: %w", t.display, p.leakedErr))
		return
	}
	e.verdict(CheckProbeUnknown, t.display, RoleTenant, when(p.leaked != 0, "table %q: the tenant role sees %d rows for an unknown tenant", t.display, p.leaked))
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

// splitName splits a table argument at its last dot into the schema it
// names and the plain table name; a plain name has an empty schema.
func splitName(name string) (schema, plain string) {
	schema, plain = "", name
	if dot := strings.LastIndex(name, "."); dot >= 0 {
		schema, plain = name[:dot], name[dot+1:]
	}
	return schema, plain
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
}

// pass records a check that held on object, as far as role is concerned.
func (f *findings) pass(check Check, object string, role Role) {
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
	f.problems = append(f.problems, problem)
	f.list = append(f.list, Finding{Check: check, Object: object, Role: role, Outcome: outcome, Message: problem.Error()})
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
