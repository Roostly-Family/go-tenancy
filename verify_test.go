package tenancy

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// The rules judge a snapshot and touch no database, so the tests here
// build snapshots by hand: a healthy one, and fixtures in which nearly
// every fault is present at once. The fixtures reproduce the runs the
// golden texts in report_golden_test.go were recorded from, so the texts
// still hold the rules to every line, in order.

// errBoom fails one read.
var errBoom = errors.New("boom")

// healthyRoles is a server above the floor, a login that is neither
// superuser nor BYPASSRLS, and two configured roles it can switch into.
func healthyRoles() roleSnapshot {
	return roleSnapshot{
		server: 170002,
		login:  roleName{"app_user", "app_user"},
		switched: [2]switchedRole{
			{actingRole: actingRole{"tenant_app", RoleTenant}, quoted: "tenant_app", member: true, canSet: true},
			{actingRole: actingRole{"tenant_admin", RoleCentral}, quoted: "tenant_admin", member: true, canSet: true},
		},
	}
}

// The reference policies of a tenant table.
var (
	// matchTenant is the reference policy's expression as the server
	// prints it.
	matchTenant   = `(tenant_id = NULLIF(current_setting('app.tenant_id'::text, true), ''::text))`
	tenantPolicy  = policy{name: "tenant_isolation", permissive: true, cmd: "*", roles: []string{"tenant_app"}, reachesTenant: true, using: matchTenant, withCheck: matchTenant}
	centralPolicy = policy{name: "central_access", permissive: true, cmd: "r", roles: []string{"tenant_admin"}, reachesCentral: true, using: "true"}
	denyPolicy    = policy{name: "bare_login_deny", permissive: false, cmd: "*", roles: []string{"app_user"}, reachesLogin: true, using: "false", withCheck: "false"}
	publicPolicy  = policy{name: "anyone", permissive: true, cmd: "*", roles: []string{"public"}, reachesLogin: true, reachesTenant: true, reachesCentral: true, using: "true"}
)

// healthyTable is a protected table that holds rows and passes both
// probes.
func healthyTable(oid uint32, schema, name, display string) *relation {
	return &relation{
		oid: oid, display: display, qualified: schema + "." + name, schema: schema, name: name,
		kind: kindTable, rls: true, forced: true,
		owner:    roleName{"postgres", "postgres"},
		policies: []policy{centralPolicy, denyPolicy, tenantPolicy},
		rows:     true,
		probe:    &probeResult{seenOwn: true},
	}
}

// named is a Verify snapshot over tables, each named by its display.
func named(roles roleSnapshot, tables ...*relation) *snapshot {
	c := &catalogSnapshot{byOID: map[uint32]*relation{}}
	for _, t := range tables {
		c.named = append(c.named, namedTable{name: t.display, rel: t})
		c.rels = append(c.rels, t)
		c.byOID[t.oid] = t
		if t.isTable() && t.rows {
			c.held = append(c.held, t)
		}
	}
	return &snapshot{cfg: Config{}.withDefaults(), column: defaultTenantColumn, roles: roles, catalog: c}
}

// judge evaluates a snapshot and returns its findings and its error.
func judge(s *snapshot) ([]Finding, error) {
	e := evaluate(s, VerifyOptions{})
	return e.list, errors.Join(e.problems...)
}

// faultyVerify is the Verify fixture: five tables, each with its own
// fault, under a server below the floor and roles that fail three of
// their own checks — the tenant role is not granted, the central role has
// BYPASSRLS and reaches the tenant role.
//
//   - ghost does not exist, and peek is a view;
//   - events is a partitioned table with neither flag, whose tenant role
//     can TRUNCATE it and whose login role holds its owner's privileges;
//     one partition has no ENABLE, another no FORCE and an owner among the
//     roles; it has no policy for the central role, one bound to PUBLIC,
//     and no restrictive policy; holding rows, it fails both probes;
//   - countless holds rows that cannot be counted;
//   - nocolumn holds a row and has no tenant_id column.
func faultyVerify() *snapshot {
	roles := healthyRoles()
	roles.server = 160000
	roles.switched[0].member, roles.switched[0].canSet = false, false
	roles.switched[1].bypass = true
	roles.tenantReachesCentral = true

	partition := func(oid uint32, name string, rls, forced bool, owner string, h roleHolds) *relation {
		return &relation{oid: oid, display: "public." + name, qualified: "public." + name, schema: "public", name: name,
			kind: kindTable, partition: true, parent: 3, rls: rls, forced: forced, owner: roleName{owner, owner}, held: h}
	}
	events := &relation{
		oid: 3, display: "events", qualified: "public.events", schema: "public", name: "events",
		kind: kindPartitioned, owner: roleName{"postgres", "postgres"},
		held:     roleHolds{tenant: holds{truncate: true}, login: holds{owns: true}},
		policies: []policy{publicPolicy, tenantPolicy},
		partitions: []*relation{
			partition(31, "events_a", false, true, "migrator", roleHolds{}),
			partition(32, "events_b", true, false, "tenant_app", roleHolds{tenant: holds{owns: true}}),
			partition(33, "events_c", true, true, "postgres", roleHolds{}),
		},
		rows:  true,
		probe: &probeResult{seenOwn: true, seenOther: true, leaked: true},
	}
	countless := healthyTable(4, "public", "countless", "countless")
	countless.rows, countless.probe = false, nil
	countless.rowsErr = problem("reading rows of table %q: %w", "countless", errBoom)
	nocolumn := healthyTable(5, "public", "nocolumn", "nocolumn")
	nocolumn.probe = &probeResult{noColumn: true}

	s := named(roles, events, countless, nocolumn)
	peek := &relation{oid: 2, display: "peek", qualified: "public.peek", kind: kindView}
	s.catalog.named = append([]namedTable{{name: "ghost"}, {name: "peek", rel: peek}}, s.catalog.named...)
	return s
}

// faultyVerifyAll is the VerifyAll fixture: three schemas, one of which
// does not exist, on a server with no fixed release at all, logged in as
// a superuser with BYPASSRLS, with a superuser tenant role that the
// central role reaches. In the schemas:
//
//   - plans is a table in two of them, and Shared names it plain, so it
//     exempts neither; memberz matches nothing; tenants is shared, and the
//     central role can TRUNCATE it;
//   - invoices is a tenant table with neither flag, no policy for either
//     role, one bound to PUBLIC and no restrictive policy;
//   - invoice_names is a view the tenant role reads, owned by the central
//     role, without security_invoker, built on invoices;
//   - invoice_snapshot is a materialized view the tenant role reads.
func faultyVerifyAll() *snapshot {
	roles := healthyRoles()
	roles.server = 110022
	roles.loginSuper, roles.loginBypass = true, true
	roles.switched[0].super = true
	roles.tenantReachesCentral = true

	quiet := func(t *relation) *relation { t.rows, t.probe = false, nil; return t }
	rels := []*relation{
		quiet(healthyTable(11, "billing", "plans", "billing.plans")),
		{oid: 12, display: "public.invoice_names", qualified: "public.invoice_names", schema: "public", name: "invoice_names",
			kind: kindView, readable: true, owner: roleName{"tenant_admin", "tenant_admin"}, held: roleHolds{central: holds{owns: true}}},
		{oid: 13, display: "public.invoice_snapshot", qualified: "public.invoice_snapshot", schema: "public", name: "invoice_snapshot",
			kind: kindMatview, readable: true, owner: roleName{"postgres", "postgres"}},
		{oid: 14, display: "public.invoices", qualified: "public.invoices", schema: "public", name: "invoices",
			kind: kindTable, owner: roleName{"postgres", "postgres"}, policies: []policy{publicPolicy}},
		quiet(healthyTable(15, "public", "plans", "public.plans")),
		{oid: 16, display: "public.tenants", qualified: "public.tenants", schema: "public", name: "tenants",
			kind: kindTable, rls: true, forced: true, owner: roleName{"postgres", "postgres"}, held: roleHolds{central: holds{truncate: true}}},
	}
	c := &catalogSnapshot{
		all:      true,
		schemas:  []string{"audit", "billing", "public"},
		existing: []string{"billing", "public"},
		shared:   []string{"tenants", "memberz", "plans"},
		rels:     rels,
		byOID:    map[uint32]*relation{},
		reaches:  map[uint32][]uint32{12: {12, 14}},
	}
	for _, r := range rels {
		c.byOID[r.oid] = r
	}
	c.exempt, c.entries = sharedTables(rels, c.shared)
	return &snapshot{cfg: Config{}.withDefaults(), column: defaultTenantColumn, roles: roles, catalog: c}
}

// TestVerifyErrorText: one run with nearly every fault Verify can report,
// and the error whole — every finding on its own line, in the order the
// checks ran.
func TestVerifyErrorText(t *testing.T) {
	_, err := judge(faultyVerify())
	if err == nil || err.Error() != verifyErrorText {
		t.Fatalf("Verify returned:\n%s\nwant, line for line:\n%s", err, verifyErrorText)
	}
}

// TestVerifyAllErrorText: the same for VerifyAll.
func TestVerifyAllErrorText(t *testing.T) {
	_, err := judge(faultyVerifyAll())
	if err == nil || err.Error() != verifyAllErrorText {
		t.Fatalf("VerifyAll returned:\n%s\nwant, line for line:\n%s", err, verifyAllErrorText)
	}
}

// TestVerifyProbeErrorText: each read of the probes fails in turn, and
// the error is that one line: nothing after the read that failed is
// judged.
func TestVerifyProbeErrorText(t *testing.T) {
	for i, probe := range []probeResult{
		{tenantErr: errBoom},
		{seenErr: errBoom},
		{seenOwn: true, leakedErr: errBoom},
	} {
		table := healthyTable(1, "public", "widgets", "widgets")
		table.probe = &probe
		findings, err := judge(named(healthyRoles(), table))
		if err == nil || err.Error() != probeErrorTexts[i] {
			t.Fatalf("probe read %d failed; Verify returned %q, want %q", i, err, probeErrorTexts[i])
		}
		if last := findings[len(findings)-1]; last.Outcome != OutcomeError {
			t.Fatalf("probe read %d failed; the last finding is %+v, want the read's error", i, last)
		}
	}
}

// TestVerifyStopsWhenTheLoginCannotSwitchIntoTheCentralRole: the roles
// are read before any switch, so the fault that stops the run is reported
// with its fix, and no catalog finding follows: every other check runs as
// the central role.
func TestVerifyStopsWhenTheLoginCannotSwitchIntoTheCentralRole(t *testing.T) {
	for _, tc := range []struct {
		name   string
		member bool
		want   string
	}{
		{"not granted", false, noCentralGrantText},
		{"granted without SET", true, noCentralSetText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roles := healthyRoles()
			roles.switched[1].member, roles.switched[1].canSet = tc.member, false
			findings, err := judge(&snapshot{cfg: Config{}.withDefaults(), roles: roles})
			if err == nil || err.Error() != tc.want {
				t.Fatalf("Verify returned %q, want %q", err, tc.want)
			}
			for _, f := range findings {
				if f.Object != "" {
					t.Fatalf("a run that ends at the roles reported on %q: %+v", f.Object, f)
				}
			}
		})
	}
}

// TestVerifyOnHealthySchema: every check passes, and each is recorded.
func TestVerifyOnHealthySchema(t *testing.T) {
	findings, err := judge(named(healthyRoles(), healthyTable(1, "public", "widgets", "widgets")))
	if err != nil {
		t.Fatalf("Verify on a healthy schema: %v", err)
	}
	var got []Check
	for _, f := range findings {
		if f.Outcome != OutcomePass {
			t.Fatalf("finding %+v on a healthy schema", f)
		}
		got = append(got, f.Check)
	}
	want := []Check{
		CheckServerFloor, CheckRoleSuperuser, CheckRoleBypassRLS,
		CheckRoleMembership, CheckRoleSetOption, CheckRoleMembership, CheckRoleSetOption,
		CheckRoleSuperuser, CheckRoleBypassRLS, CheckRoleSuperuser, CheckRoleBypassRLS,
		CheckTenantInheritsCentral, CheckLoginDefaultRole, CheckLoginInherits, CheckLoginInherits,
		CheckTableExists, CheckTableKind,
		CheckPrivilegeTruncate, CheckPrivilegeOwner, CheckPrivilegeTruncate, CheckPrivilegeOwner, CheckPrivilegeTruncate, CheckPrivilegeOwner,
		CheckRLSEnabled, CheckRLSForced, CheckPolicy, CheckPolicy, CheckPolicyPublic, CheckPolicyUsing, CheckPolicyWithCheck, CheckRestrictivePolicy,
		CheckTenantIDColumn, CheckProbeExisting, CheckProbeUnknown,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("checks recorded:\n%v\nwant:\n%v", got, want)
	}
}

// TestVerifyJudgesEachRoleOnItsOwn: a role that stands above the policies
// is reported for that, and not again for what it holds on a table; a
// name that needs quoting is quoted in the fix.
func TestVerifyJudgesEachRoleOnItsOwn(t *testing.T) {
	for _, tc := range []struct {
		name   string
		breaks func(*roleSnapshot, *relation)
		want   []string
		absent []string
	}{
		{
			name: "a superuser login is not reported against the table",
			breaks: func(r *roleSnapshot, t *relation) {
				r.loginSuper = true
				t.held.login = holds{truncate: true, owns: true}
			},
			want:   []string{`role "app_user" is a superuser`},
			absent: []string{`"app_user" can TRUNCATE`, `"app_user" holds the privileges`},
		},
		{
			name:   "the tenant role can TRUNCATE the table",
			breaks: func(_ *roleSnapshot, t *relation) { t.held.tenant.truncate = true },
			want:   []string{`role "tenant_app" can TRUNCATE widgets, which no row-level security policy filters: one statement empties it of every tenant's rows (REVOKE TRUNCATE ON widgets FROM tenant_app)`},
		},
		{
			name: "the tenant role owns the table",
			breaks: func(_ *roleSnapshot, t *relation) {
				t.owner = roleName{"tenant_app", "tenant_app"}
				t.held.tenant.owns = true
			},
			want: []string{`role "tenant_app" owns widgets, and an owner can switch its protection off (ALTER TABLE widgets OWNER TO a role that runs no request code)`},
		},
		{
			name: "a login role whose name needs quoting",
			breaks: func(r *roleSnapshot, t *relation) {
				r.login = roleName{"App User", `"App User"`}
				r.switched[0].canSet = false
				t.held.login.owns = true
			},
			want: []string{
				`role "tenant_app" is granted to "App User" without the SET option; SET ROLE will fail at runtime (GRANT tenant_app TO "App User" WITH SET TRUE)`,
				`role "App User" holds the privileges of the owner of widgets, "postgres", and an owner can switch its protection off (REVOKE postgres FROM "App User")`,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roles := healthyRoles()
			table := healthyTable(1, "public", "widgets", "widgets")
			tc.breaks(&roles, table)
			_, err := judge(named(roles, table))
			if err == nil {
				t.Fatal("Verify passed")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("Verify returned:\n%s\nwant it to carry %q", err, want)
				}
			}
			for _, absent := range tc.absent {
				if strings.Contains(err.Error(), absent) {
					t.Fatalf("Verify returned:\n%s\nwant it without %q", err, absent)
				}
			}
		})
	}
}

// TestServerFloor: the floor is the release that fixed CVE-2024-10976 on
// each branch, and a branch that never got it is told the oldest that
// did.
func TestServerFloor(t *testing.T) {
	const why = `: on it a query planned under one role and reused under another can keep the first role's policies; this package switches roles in every transaction on connections that cache plans, so a tenant transaction can run under the central policies and read every row (upgrade to `
	for _, tc := range []struct {
		version int
		want    string
	}{
		{90624, `the server is PostgreSQL 9.6.24, and no release of its major version fixes CVE-2024-10976` + why + `12.21 or newer, the oldest release that has the fix)`},
		{110022, `the server is PostgreSQL 11.22, and no release of its major version fixes CVE-2024-10976` + why + `12.21 or newer, the oldest release that has the fix)`},
		{120020, `the server is PostgreSQL 12.20, older than 12.21, the release that fixed CVE-2024-10976` + why + `12.21 or newer)`},
		{120021, ""},
		{130016, `the server is PostgreSQL 13.16, older than 13.17, the release that fixed CVE-2024-10976` + why + `13.17 or newer)`},
		{130017, ""},
		{140013, `the server is PostgreSQL 14.13, older than 14.14, the release that fixed CVE-2024-10976` + why + `14.14 or newer)`},
		{140014, ""},
		{150008, `the server is PostgreSQL 15.8, older than 15.9, the release that fixed CVE-2024-10976` + why + `15.9 or newer)`},
		{150009, ""},
		{160004, `the server is PostgreSQL 16.4, older than 16.5, the release that fixed CVE-2024-10976` + why + `16.5 or newer)`},
		{160005, ""},
		{170000, `the server is PostgreSQL 17.0, older than 17.1, the release that fixed CVE-2024-10976` + why + `17.1 or newer)`},
		{170001, ""},
		{180000, ""},
		{190000, ""},
	} {
		got := serverFloorFinding(tc.version)
		switch {
		case tc.want == "" && got != nil:
			t.Fatalf("server %d: %v, want none", tc.version, got)
		case tc.want != "" && (got == nil || got.Error() != "tenancy: verify: "+tc.want):
			t.Fatalf("server %d: %v, want %q", tc.version, got, tc.want)
		}
	}
}

// TestReportLinesAreTheError: the findings that are not passes are the
// lines of the error, in its order, each carrying its line as Message.
func TestReportLinesAreTheError(t *testing.T) {
	for name, s := range map[string]*snapshot{"Verify": faultyVerify(), "VerifyAll": faultyVerifyAll()} {
		findings, err := judge(s)
		lines := strings.Split(err.Error(), "\n")
		var faults []Finding
		for _, f := range findings {
			if f.Outcome != OutcomePass {
				faults = append(faults, f)
			}
		}
		if len(faults) != len(lines) {
			t.Fatalf("%s: %d findings that are not passes, %d lines in the error", name, len(faults), len(lines))
		}
		for i, f := range faults {
			if f.Message != lines[i] {
				t.Fatalf("%s: finding %d says %q, line %d says %q", name, i, f.Message, i, lines[i])
			}
		}
	}
}

// TestReportEncodesToJSON: the report survives its encoding, with the
// keys a pipeline reads.
func TestReportEncodesToJSON(t *testing.T) {
	s := faultyVerify()
	findings, _ := judge(s)
	report := verifyRun{started: time.Now(), tables: []string{"ghost", "peek", "events", "countless", "nocolumn"}}.report(s, findings)
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("encoding the report: %v", err)
	}
	var back Report
	if err := json.Unmarshal(encoded, &back); err != nil {
		t.Fatalf("decoding the report: %v", err)
	}
	same := *report
	same.Time = back.Time
	if !back.Time.Equal(report.Time) || !reflect.DeepEqual(back, same) {
		t.Fatalf("the report does not survive its encoding:\n%s", encoded)
	}
	var shape map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &shape); err != nil {
		t.Fatalf("decoding the report: %v", err)
	}
	for _, key := range []string{"time", "server", "login", "tenant_role", "central_role", "setting", "tables", "findings"} {
		if _, ok := shape[key]; !ok {
			t.Fatalf("the report has no %q:\n%s", key, encoded)
		}
	}
	for _, key := range []string{"schemas", "shared"} {
		if _, ok := shape[key]; ok {
			t.Fatalf("a Verify report carries %q:\n%s", key, encoded)
		}
	}
}

// TestWithReportReturnsNoReportWhenAReadFails: a read that fails stops
// the run before anything is judged: no report, and the read's error.
func TestWithReportReturnsNoReportWhenAReadFails(t *testing.T) {
	fake := &fakeTx{rows: []rowResult{{err: errBoom}}}
	report, err := New(&fakePool{tx: fake}, Config{}).VerifyWithReport(t.Context(), "widgets")
	if report != nil || !errors.Is(err, errBoom) || !strings.HasPrefix(err.Error(), "tenancy: verify: ") {
		t.Fatalf("VerifyWithReport returned %v, %v; want no report and the read's error", report, err)
	}
}

// TestVerifyReadsNoCatalogWithoutTheCentralRole: a login that cannot
// switch into the central role is answered from the roles alone; nothing
// else is read.
func TestVerifyReadsNoCatalogWithoutTheCentralRole(t *testing.T) {
	fake := &fakeTx{rows: []rowResult{
		{values: []any{"app_user", "app_user", false, false, 170002}},
		{values: []any{"app_user", "app_user", false, false}},
		{values: []any{true, true, false, "tenant_app", false, false}},
		{values: []any{false, false, false, "tenant_admin", false, false}},
		{values: []any{false}},
	}}
	report, err := New(&fakePool{tx: fake}, Config{}).VerifyWithReport(t.Context(), "widgets")
	if report == nil || err == nil || err.Error() != noCentralGrantText {
		t.Fatalf("VerifyWithReport returned %v, %v; want the report and %q", report, err, noCentralGrantText)
	}
	if len(fake.rows) != 0 || len(fake.queryCalls) != 0 {
		t.Fatalf("%d answers left unread, %d queries made: the run did not end at the roles", len(fake.rows), len(fake.queryCalls))
	}
}

// TestSharedTables: how each entry of Shared classifies.
func TestSharedTables(t *testing.T) {
	rel := func(oid uint32, schema, name, kind string, partition bool, parent uint32) *relation {
		return &relation{oid: oid, qualified: schema + "." + name, schema: schema, name: name, kind: kind, partition: partition, parent: parent}
	}
	rels := []*relation{
		rel(1, "public", "tenants", "r", false, 0),
		rel(2, "public", "members", "r", false, 0),
		rel(3, "billing", "members", "r", false, 0),
		rel(4, "public", "widgets", "r", false, 0),
		rel(5, "public", "events", "p", false, 0),
		rel(6, "public", "events_a", "r", true, 5),
		rel(7, "public", "widget_names", "v", false, 0),
	}
	const noTable = ` is listed as shared but matches no table in the verified schemas`
	for _, tc := range []struct {
		name    string
		shared  []string
		exempt  []uint32
		problem string
	}{
		{"nothing shared", nil, nil, ""},
		{"plain name", []string{"tenants"}, []uint32{1}, ""},
		{"qualified name", []string{"public.members"}, []uint32{2}, ""},
		{"several entries", []string{"tenants", "billing.members"}, []uint32{1, 3}, ""},
		{"a table that does not exist", []string{"tenents"}, nil, `"tenents"` + noTable},
		{"a view", []string{"widget_names"}, nil, `"widget_names"` + noTable},
		{"a partition", []string{"events_a"}, nil, `"events_a"` + noTable},
		{"a plain name in two schemas", []string{"members"}, nil, `"members" is listed as shared and names a table in 2 schemas (billing, public); qualify it as schema.table`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exempt, entries := sharedTables(rels, tc.shared)
			if len(exempt) != len(tc.exempt) {
				t.Fatalf("Shared %v exempted %d relations, want %d", tc.shared, len(exempt), len(tc.exempt))
			}
			for _, oid := range tc.exempt {
				if !exempt[oid] {
					t.Fatalf("Shared %v did not exempt relation %d", tc.shared, oid)
				}
			}
			var problems []string
			for _, e := range entries {
				if e.problem != nil {
					problems = append(problems, e.problem.Error())
				}
			}
			switch {
			case tc.problem == "" && len(problems) != 0:
				t.Fatalf("Shared %v reported %v, want nothing", tc.shared, problems)
			case tc.problem != "" && (len(problems) != 1 || !strings.Contains(problems[0], tc.problem)):
				t.Fatalf("Shared %v reported %v, want one entry naming %q", tc.shared, problems, tc.problem)
			}
		})
	}
}

// TestVerifyRules: each new rule on a healthy snapshot broken in one way,
// by check, role and the words of its finding.
func TestVerifyRules(t *testing.T) {
	for _, tc := range []struct {
		name   string
		breaks func(*roleSnapshot, *relation)
		check  Check
		role   Role
		says   string
	}{
		{
			name: "a connection that starts as another role",
			breaks: func(r *roleSnapshot, _ *relation) {
				r.current, r.currentBypass = roleName{"tenant_admin", "tenant_admin"}, true
			},
			check: CheckLoginDefaultRole, role: RoleLogin,
			says: `starts every connection as "tenant_admin", which stands above every row-level security policy`,
		},
		{
			name:   "a login that inherits the tenant role, on 16",
			breaks: func(r *roleSnapshot, _ *relation) { r.switched[0].inherited = true },
			check:  CheckLoginInherits, role: RoleTenant,
			says: `(GRANT tenant_app TO app_user WITH INHERIT FALSE)`,
		},
		{
			name: "a login that inherits the central role, on 15",
			breaks: func(r *roleSnapshot, _ *relation) {
				r.server, r.switched[1].inherited = 150012, true
			},
			check: CheckLoginInherits, role: RoleCentral,
			says: `(ALTER ROLE app_user NOINHERIT)`,
		},
		{
			name: "a deny for SELECT only",
			breaks: func(_ *roleSnapshot, t *relation) {
				t.policies = []policy{centralPolicy, tenantPolicy, {name: "bare_login_deny", cmd: "r", roles: []string{"app_user"}, reachesLogin: true, using: "false"}}
			},
			check: CheckRestrictivePolicy, role: RoleLogin,
			says: `no restrictive policy that denies the login role "app_user" every command`,
		},
		{
			name: "a deny that filters rather than denies",
			breaks: func(_ *roleSnapshot, t *relation) {
				t.policies = []policy{centralPolicy, tenantPolicy, {name: "bare_login_deny", cmd: "*", roles: []string{"app_user"}, reachesLogin: true, using: "(id > 0)"}}
			},
			check: CheckRestrictivePolicy, role: RoleLogin,
			says: `no restrictive policy that denies`,
		},
		{
			name: "a second tenant policy USING (true)",
			breaks: func(_ *roleSnapshot, t *relation) {
				t.policies = append(t.policies, policy{name: "open_read", permissive: true, cmd: "r", roles: []string{"tenant_app"}, reachesTenant: true, using: "true"})
			},
			check: CheckPolicyUsing, role: RoleTenant,
			says: `policy "open_read" lets the tenant role read rows its USING does not limit to the tenant`,
		},
		{
			name: "a tenant policy WITH CHECK (true)",
			breaks: func(_ *roleSnapshot, t *relation) {
				t.policies = []policy{centralPolicy, denyPolicy, {name: "tenant_isolation", permissive: true, cmd: "*", roles: []string{"tenant_app"}, reachesTenant: true, using: matchTenant, withCheck: "true"}}
			},
			check: CheckPolicyWithCheck, role: RoleTenant,
			says: `policy "tenant_isolation" lets the tenant role write rows its WITH CHECK does not limit to the tenant`,
		},
		{
			name: "an INSERT policy with no tenant in its WITH CHECK",
			breaks: func(_ *roleSnapshot, t *relation) {
				t.policies = append(t.policies, policy{name: "inserts", permissive: true, cmd: "a", roles: []string{"tenant_app"}, reachesTenant: true, withCheck: "(id > 0)"})
			},
			check: CheckPolicyWithCheck, role: RoleTenant,
			says: `policy "inserts" lets the tenant role write rows`,
		},
		{
			name: "a tenant policy only through a group",
			breaks: func(_ *roleSnapshot, t *relation) {
				// Written for a group: it reaches the tenant role, and counts.
				t.policies = []policy{centralPolicy, denyPolicy, {name: "tenant_isolation", permissive: true, cmd: "*", roles: []string{"tenants"}, reachesTenant: true, using: matchTenant}}
				t.held.tenant.truncate = true // the one fault, so the run fails on something else
			},
			check: CheckPrivilegeTruncate, role: RoleTenant,
			says: `can TRUNCATE`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roles := healthyRoles()
			table := healthyTable(1, "public", "widgets", "widgets")
			tc.breaks(&roles, table)
			findings, err := judge(named(roles, table))
			if err == nil {
				t.Fatal("Verify passed")
			}
			var faults []Finding
			for _, f := range findings {
				if f.Outcome != OutcomePass {
					faults = append(faults, f)
				}
			}
			if len(faults) != 1 || faults[0].Check != tc.check || faults[0].Role != tc.role || !strings.Contains(faults[0].Message, tc.says) {
				t.Fatalf("faults %+v, want one %s for %q saying %q", faults, tc.check, tc.role, tc.says)
			}
		})
	}
}

// TestVerifyPartitionPolicies: a partition's own policies are held to
// what the table's are.
func TestVerifyPartitionPolicies(t *testing.T) {
	table := healthyTable(1, "public", "events", "events")
	table.kind = kindPartitioned
	part := &relation{oid: 2, display: "public.events_a", qualified: "public.events_a", schema: "public", name: "events_a",
		kind: kindTable, partition: true, parent: 1, rls: true, forced: true, owner: roleName{"postgres", "postgres"},
		policies: []policy{publicPolicy, {name: "open_read", permissive: true, cmd: "r", roles: []string{"tenant_app"}, reachesTenant: true, using: "true"}}}
	table.partitions = []*relation{part}
	findings, _ := judge(named(healthyRoles(), table))
	var got []Check
	for _, f := range findings {
		if f.Outcome != OutcomePass && f.Object == "public.events_a" {
			got = append(got, f.Check)
		}
	}
	if want := []Check{CheckPolicyPublic, CheckRestrictivePolicy, CheckPolicyUsing}; !slices.Equal(got, want) {
		t.Fatalf("faults on the partition %v, want %v", got, want)
	}
}

// TestVerifyRoleSetOptionBefore16: before PostgreSQL 16 membership is the
// right to switch, and the SET option is not recorded at all.
func TestVerifyRoleSetOptionBefore16(t *testing.T) {
	roles := healthyRoles()
	roles.server = 150012
	findings, err := judge(named(roles, healthyTable(1, "public", "widgets", "widgets")))
	if err != nil {
		t.Fatalf("Verify on 15: %v", err)
	}
	if slices.ContainsFunc(findings, func(f Finding) bool { return f.Check == CheckRoleSetOption }) {
		t.Fatal("role_set_option recorded on a server that has no SET option")
	}
}

// TestVerifySkipAndSeverity: a skipped check records nothing; a check
// downgraded to a warning is recorded as one, and stays out of the error.
func TestVerifySkipAndSeverity(t *testing.T) {
	broken := func() *snapshot {
		roles := healthyRoles()
		roles.switched[0].inherited = true
		table := healthyTable(1, "public", "widgets", "widgets")
		table.held.tenant.truncate = true
		return named(roles, table)
	}

	e := evaluate(broken(), VerifyOptions{Skip: []Check{CheckLoginInherits}})
	if slices.ContainsFunc(e.list, func(f Finding) bool { return f.Check == CheckLoginInherits }) {
		t.Fatal("a skipped check was recorded")
	}
	if err := errors.Join(e.problems...); err == nil || !strings.Contains(err.Error(), "can TRUNCATE") || strings.Contains(err.Error(), "inherits") {
		t.Fatalf("with login_inherits skipped: %v", err)
	}

	e = evaluate(broken(), VerifyOptions{Severity: map[Check]Severity{CheckLoginInherits: SeverityWarning, CheckPrivilegeTruncate: SeverityWarning}})
	if err := errors.Join(e.problems...); err != nil {
		t.Fatalf("with both faults downgraded the error is %v, want none", err)
	}
	var warned []Check
	for _, f := range e.list {
		if f.Outcome == OutcomeWarn {
			warned = append(warned, f.Check)
			if f.Message == "" {
				t.Fatalf("warning %+v carries no message", f)
			}
		}
	}
	if !slices.Contains(warned, CheckLoginInherits) || !slices.Contains(warned, CheckPrivilegeTruncate) {
		t.Fatalf("warnings %v, want login_inherits and privilege_truncate", warned)
	}
}

// TestUnknownTenant: the sentinel parses as the column's type, and a type
// with no known foreign value is an error, not a guess.
func TestUnknownTenant(t *testing.T) {
	for typ, want := range map[string]func(string) bool{
		"text":    func(s string) bool { return strings.HasPrefix(s, "tenancy-verify-") },
		"varchar": func(s string) bool { return strings.HasPrefix(s, "tenancy-verify-") },
		"uuid": func(s string) bool {
			return len(s) == 36 && s[14] == '4' && strings.Count(s, "-") == 4
		},
		"int2": func(s string) bool { return s == "-32768" },
		"int4": func(s string) bool { return s == "-2147483648" },
		"int8": func(s string) bool { return s == "-9223372036854775808" },
	} {
		got, err := unknownTenant(typ)
		if err != nil || !want(string(got)) {
			t.Fatalf("unknownTenant(%s) = %q, %v", typ, got, err)
		}
	}
	if _, err := unknownTenant("jsonb"); err == nil {
		t.Fatal("unknownTenant(jsonb) built a value")
	}
}

// TestFindingErrors: the error joins one FindingError per line, each
// carrying its finding, and a failed read's own error is still reachable.
func TestFindingErrors(t *testing.T) {
	_, err := judge(faultyVerify())
	var fe FindingError
	if !errors.As(err, &fe) || fe.Finding.Check != CheckServerFloor || fe.Error() != fe.Finding.Message {
		t.Fatalf("errors.As found %+v, want the server floor's finding first", fe)
	}
	if !errors.Is(err, errBoom) {
		t.Fatal("the failed read's error is not reachable through the joined error")
	}
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok || len(joined.Unwrap()) != len(strings.Split(verifyErrorText, "\n")) {
		t.Fatal("the error does not join one FindingError per line")
	}
}

// TestReportSummary: the summary counts the findings, and OK is the run
// whose error is nil, warnings and all.
func TestReportSummary(t *testing.T) {
	s := named(healthyRoles(), healthyTable(1, "public", "widgets", "widgets"))
	s.roles.switched[0].inherited = true
	e := evaluate(s, VerifyOptions{Severity: map[Check]Severity{CheckLoginInherits: SeverityWarning}})
	report := verifyRun{}.report(s, e.list)
	if report.Version != ReportVersion || report.Summary.Warn != 1 || report.Summary.Fail != 0 || report.Summary.Pass != len(e.list)-1 || !report.OK() {
		t.Fatalf("report %+v with one warning, want version %d and OK", report.Summary, ReportVersion)
	}
	report = verifyRun{}.report(faultyVerify(), mustJudge(faultyVerify()))
	if report.OK() || report.Summary.Fail == 0 || report.Summary.Error != 1 {
		t.Fatalf("summary %+v of the faulty run", report.Summary)
	}
}

func mustJudge(s *snapshot) []Finding { f, _ := judge(s); return f }

// TestCustomRules: a rule sees the catalog, its findings follow the
// package's and obey Skip and Severity, and its error is recorded.
func TestCustomRules(t *testing.T) {
	table := healthyTable(1, "public", "widgets", "widgets")
	var seen *Catalog
	rules := []Rule{
		{Check: "has_created_at", Run: func(_ context.Context, c *Catalog, _ pgx.Tx, emit func(Finding)) error {
			seen = c
			for _, r := range c.Relations {
				emit(Finding{Object: r.Name, Outcome: OutcomeFail, Message: "table " + r.Name + " has no created_at"})
			}
			emit(Finding{Check: "naming", Object: "widgets", Outcome: OutcomePass})
			return nil
		}},
		{Check: "broken", Run: func(context.Context, *Catalog, pgx.Tx, func(Finding)) error { return errBoom }},
	}
	s := named(healthyRoles(), table)
	s.runRules(context.Background(), nil, rules)

	if seen == nil || len(seen.Relations) != 1 || seen.Relations[0].Kind != "table" || len(seen.Relations[0].Policies) != 3 || seen.Login != "app_user" {
		t.Fatalf("the rule saw %+v", seen)
	}
	e := evaluate(s, VerifyOptions{})
	err := errors.Join(e.problems...)
	if err == nil || err.Error() != "tenancy: verify: table widgets has no created_at\ntenancy: verify: rule broken: boom" || !errors.Is(err, errBoom) {
		t.Fatalf("custom rules returned %v", err)
	}
	last := e.list[len(e.list)-3:]
	if last[0].Check != "has_created_at" || last[1].Check != "naming" || last[1].Outcome != OutcomePass || last[2].Outcome != OutcomeError {
		t.Fatalf("the custom findings are %+v", last)
	}

	e = evaluate(s, VerifyOptions{Skip: []Check{"broken"}, Severity: map[Check]Severity{"has_created_at": SeverityWarning}})
	if err := errors.Join(e.problems...); err != nil {
		t.Fatalf("with the rules skipped and downgraded: %v", err)
	}
}

// TestVerifyReportsWhatItReadWhenTheCatalogFails: the roles were read and
// the catalog was not; the report carries the role checks and a
// catalog_read finding, and OnFinding sees every finding.
func TestVerifyReportsWhatItReadWhenTheCatalogFails(t *testing.T) {
	fake := &fakeTx{rows: []rowResult{
		{values: []any{"app_user", "app_user", false, false, 170002}},
		{values: []any{"app_user", "app_user", false, false}},
		{values: []any{true, true, false, "tenant_app", false, false}},
		{values: []any{true, true, false, "tenant_admin", false, false}},
		{values: []any{false}},
		{err: errBoom},
	}}
	var heard []Check
	report, err := New(&fakePool{tx: fake}, Config{}).VerifyAllWithReport(t.Context(), VerifyOptions{
		Tables:    []string{"widgets"},
		OnFinding: func(f Finding) { heard = append(heard, f.Check) },
	})
	if report == nil || !errors.Is(err, errBoom) {
		t.Fatalf("VerifyAllWithReport returned %v, %v; want a report and the read's error", report, err)
	}
	last := report.Findings[len(report.Findings)-1]
	if last.Check != CheckCatalogRead || last.Outcome != OutcomeError || report.Summary.Error != 1 || report.OK() {
		t.Fatalf("the last finding is %+v, summary %+v", last, report.Summary)
	}
	if len(heard) != len(report.Findings) {
		t.Fatalf("OnFinding heard %d findings, the report has %d", len(heard), len(report.Findings))
	}
}
