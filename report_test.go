package tenancy

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The fixtures here script, on the fake, runs in which nearly every
// fault Verify and VerifyAll can find is present at once. Between them
// they produce every line either error can carry, and in the orders the
// code joins them; the golden texts in report_golden_test.go were
// recorded from them before Findings existed, and the same fixtures say
// which finding each fault leaves.

// errBoom fails one scripted read.
var errBoom = errors.New("boom")

// lookup scripts a table's lookup: its kind, the schema the name
// resolved to, both flags, the owner, and what the roles hold on it.
func lookup(kind, schema string, rls, forced bool, owner string, h roleHolds) []any {
	return append([]any{kind, schema, rls, forced}, heldColumns(owner, h)...)
}

// answers scripts the five reads that follow a table's lookup: the
// policies for the tenant role, for the central role, those bound to
// PUBLIC, the restrictive ones that apply to the login role, and the row
// count.
func answers(tenant, central, public, restrictive int, total int64) []rowResult {
	return []rowResult{
		{values: []any{tenant}},
		{values: []any{central}},
		{values: []any{public}},
		{values: []any{restrictive}},
		{values: []any{total}},
	}
}

// faultyVerify scripts Verify over five tables, each with its own fault,
// under a server below the floor and roles that fail three of their own
// checks: the tenant role is not granted, the central role has BYPASSRLS
// and reaches the tenant role. The login can switch into the central
// role, or the tables would never be read.
//
//   - ghost does not exist, and peek is a view;
//   - events is a partitioned table with neither flag, whose tenant role
//     can TRUNCATE it and whose login role holds its owner's privileges;
//     one partition has no ENABLE, another no FORCE and an owner among the
//     roles; it has no policy for the central role, one bound to PUBLIC,
//     and no restrictive policy; holding rows, it fails both probes;
//   - countless holds rows that cannot be counted;
//   - nocolumn holds one row and has no tenant_id column.
func faultyVerify() (*fakeTx, []string) {
	rows := []rowResult{
		{values: []any{"app_user", false, false, "app_user", 160000}}, // PostgreSQL 16.0: below the floor
		{values: []any{false, false, "tenant_app"}},                   // the tenant role is not granted
		{values: []any{true, true, "tenant_admin"}},                   // the central role: a member, may switch into it
		{values: []any{false, false, "tenant_app"}},                   // the tenant role stands under the policies
		{values: []any{false, true, "tenant_admin"}},                  // the central role has BYPASSRLS
		{values: []any{true}},                                         // and reaches the tenant role

		{err: pgx.ErrNoRows}, // ghost
		{values: lookup("v", "public", true, true, "postgres", roleHolds{})}, // peek
		{values: lookup("p", "public", false, false, "postgres", roleHolds{ // events
			tenant: holds{truncate: true},
			login:  holds{owns: true},
		})},
	}
	rows = append(rows, answers(1, 0, 1, 0, 2)...)
	rows = append(rows, rowResult{values: lookup("r", "public", true, true, "postgres", roleHolds{})}) // countless
	rows = append(rows, answers(1, 1, 0, 1, 0)...)
	rows[len(rows)-1] = rowResult{err: errBoom}
	rows = append(rows, rowResult{values: lookup("r", "public", true, true, "postgres", roleHolds{})}) // nocolumn
	rows = append(rows, answers(1, 1, 0, 1, 1)...)

	// The probes, for each table that holds rows in turn. The tenant
	// role sees one of the existing tenant's two rows, and three as an
	// unknown tenant.
	rows = append(rows,
		rowResult{values: []any{"acme"}},
		rowResult{values: []any{int64(2)}},
		rowResult{values: []any{int64(1)}},
		rowResult{values: []any{int64(3)}},
		// nocolumn has no tenant_id column.
		rowResult{err: &pgconn.PgError{Code: "42703"}},
	)
	queries := []queryResult{{rows: [][]any{
		append([]any{"public.events_a", false, true}, heldColumns("migrator", roleHolds{})...),
		append([]any{"public.events_b", true, false}, heldColumns("tenant_app", roleHolds{tenant: holds{owns: true}})...),
		append([]any{"public.events_c", true, true}, heldColumns("postgres", roleHolds{})...),
	}}}
	return &fakeTx{rows: rows, queries: queries}, []string{"ghost", "peek", "events", "countless", "nocolumn"}
}

// faultyVerifyAll scripts VerifyAll over three schemas, one of which does
// not exist, on a server with no fixed release at all, logged in as a
// superuser with BYPASSRLS, with a superuser tenant role that the central
// role reaches. In the schemas:
//
//   - plans is a table in two of them, and Shared names it plain, so it
//     exempts neither; memberz matches nothing; tenants is shared, and the
//     central role can TRUNCATE it;
//   - invoices is a tenant table with neither flag, no policy for either
//     role, one bound to PUBLIC and no restrictive policy;
//   - invoice_names is a view the tenant role reads, owned by the central
//     role, without security_invoker, built on invoices;
//   - invoice_snapshot is a materialized view the tenant role reads.
func faultyVerifyAll() (*fakeTx, VerifyOptions) {
	rows := []rowResult{
		{values: []any{"app_user", true, true, "app_user", 110022}}, // PostgreSQL 11.22; a superuser with BYPASSRLS
		{values: []any{true, true, "tenant_app"}},                   // the tenant role: a member, may switch into it
		{values: []any{true, true, "tenant_admin"}},                 // the central role: the same
		{values: []any{true, false, "tenant_app"}},                  // the tenant role is a superuser
		{values: []any{false, false, "tenant_admin"}},               // the central role stands under the policies
		{values: []any{true}},                                       // and reaches the tenant role

		// The tenant tables in name order, each with the reads of its own.
		rowResult{values: lookup("r", "billing", true, true, "postgres", roleHolds{})}, // plans
	}
	rows = append(rows, answers(1, 1, 0, 1, 0)...)
	rows = append(rows, rowResult{values: lookup("r", "public", false, false, "postgres", roleHolds{})}) // invoices
	rows = append(rows, answers(0, 0, 1, 0, 0)...)
	rows = append(rows, rowResult{values: lookup("r", "public", true, true, "postgres", roleHolds{})}) // plans again
	rows = append(rows, answers(1, 1, 0, 1, 0)...)
	queries := []queryResult{
		{rows: [][]any{{"billing"}, {"public"}}},
		{rows: [][]any{
			tableRow(11, "billing", "plans", "r"),
			relationHeld(12, "public", "invoice_names", "v", "tenant_admin", roleHolds{central: holds{owns: true}}, true),
			matviewRow(13, "public", "invoice_snapshot", true),
			tableRow(14, "public", "invoices", "r"),
			tableRow(15, "public", "plans", "r"),
			relationHeld(16, "public", "tenants", "r", "postgres", roleHolds{central: holds{truncate: true}}, false),
		}},
		// What the view reaches: itself and the tenant table.
		{rows: [][]any{{uint32(12), uint32(12)}, {uint32(12), uint32(14)}}},
	}
	return &fakeTx{rows: rows, queries: queries}, VerifyOptions{
		Schemas: []string{"audit", "billing", "public"},
		Shared:  []string{"tenants", "memberz", "plans"},
	}
}

// faultyProbes scripts four healthy runs in each of which one read of the
// probes fails: the probe tenant, its count, the tenant role's probe and
// the unknown tenant's.
func faultyProbes() [][]rowResult {
	var runs [][]rowResult
	for _, fails := range []int{12, 13, 14, 15} {
		rows := healthyRows()
		rows[fails] = rowResult{err: errBoom}
		runs = append(runs, rows)
	}
	return runs
}

// noCentralSwitch scripts a healthy server and healthy roles, except
// that the login cannot switch into the central role: notGranted leaves
// the login out of the role, and without it the membership is there
// without the SET option. The answers end with the roles: a run that
// asks for more finds no answer scripted.
func noCentralSwitch(notGranted bool) *fakeTx {
	rows := healthyRows()[:6]
	rows[2] = rowResult{values: []any{!notGranted, false, "tenant_admin"}}
	return &fakeTx{rows: rows}
}

// TestVerifyErrorText: one run with nearly every fault Verify can report,
// and the error whole — every finding on its own line, in the order the
// checks ran, exactly as it was before findings were structured.
func TestVerifyErrorText(t *testing.T) {
	fake, tables := faultyVerify()
	err := New(&fakePool{tx: fake}, Config{}).Verify(t.Context(), tables...)
	if err == nil || err.Error() != verifyErrorText {
		t.Fatalf("Verify returned:\n%s\nwant, line for line:\n%s", err, verifyErrorText)
	}
	requireSpent(t, fake)
}

// TestVerifyAllErrorText: the same for VerifyAll.
func TestVerifyAllErrorText(t *testing.T) {
	fake, opts := faultyVerifyAll()
	err := New(&fakePool{tx: fake}, Config{}).VerifyAll(t.Context(), opts)
	if err == nil || err.Error() != verifyAllErrorText {
		t.Fatalf("VerifyAll returned:\n%s\nwant, line for line:\n%s", err, verifyAllErrorText)
	}
	requireSpent(t, fake)
}

// TestVerifyProbeErrorText: each read of the probes fails in turn, and
// the error is that one line: nothing after the read that failed runs.
func TestVerifyProbeErrorText(t *testing.T) {
	for i, rows := range faultyProbes() {
		fails := 12 + i // the position that fails, per healthyRows
		fake := &fakeTx{rows: rows}
		err := New(&fakePool{tx: fake}, Config{}).Verify(t.Context(), "widgets")
		if err == nil || err.Error() != probeErrorTexts[i] {
			t.Fatalf("probe read %d failed; Verify returned %q, want %q", i, err, probeErrorTexts[i])
		}
		if got := len(fake.rows); got != 15-fails || len(fake.queries) != 0 {
			t.Fatalf("probe read %d failed; %d answers left unread, want %d: the probes ran on", i, got, 15-fails)
		}
	}
}

// TestVerifyAllErrorTextWithOneRoleForBoth: the tenant role and the
// central role are the same, and the finding says so without a revoke.
func TestVerifyAllErrorTextWithOneRoleForBoth(t *testing.T) {
	rows := healthyRows()[:6]
	rows[5] = rowResult{values: []any{true}}
	fake := &fakeTx{rows: rows, queries: []queryResult{{rows: [][]any{{"public"}}}, {rows: nil}}}
	err := New(&fakePool{tx: fake}, Config{TenantRole: "shared", CentralRole: "shared"}).VerifyAll(t.Context(), VerifyOptions{})
	if err == nil || err.Error() != oneRoleErrorText {
		t.Fatalf("VerifyAll returned %q, want %q", err, oneRoleErrorText)
	}
	requireSpent(t, fake)
}

// TestVerifyStopsWhenTheLoginCannotSwitchIntoTheCentralRole: the roles
// are read before any switch, so the fault that stops the run is
// reported with its fix, where the switch itself answered with its
// refusal. Nothing else is read, since every other check runs as the
// central role.
func TestVerifyStopsWhenTheLoginCannotSwitchIntoTheCentralRole(t *testing.T) {
	for _, tc := range []struct {
		name       string
		notGranted bool
		text       string
		check      Check
	}{
		{"not granted", true, noCentralGrantText, CheckRoleMembership},
		{"granted without the SET option", false, noCentralSetText, CheckRoleSetOption},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The other checks on the roles passed, and are recorded: a
			// fault takes the place of its pass.
			findings := len(rolePasses())
			if tc.notGranted {
				findings-- // the right to switch is not judged of a non-member
			}

			fake := noCentralSwitch(tc.notGranted)
			pool := &fakePool{tx: fake}
			err := New(pool, Config{}).Verify(t.Context(), "widgets")
			if err == nil || err.Error() != tc.text {
				t.Fatalf("Verify returned %q, want %q", err, tc.text)
			}
			if got := scopes(t, pool); len(got) != 1 || got[0] != nil {
				t.Fatalf("Verify sent %d batches, want the one that reads the roles, with no scope", len(got))
			}
			requireSpent(t, fake)

			fake = noCentralSwitch(tc.notGranted)
			pool = &fakePool{tx: fake}
			report, err := New(pool, Config{}).VerifyAllWithReport(t.Context(), VerifyOptions{})
			if report == nil {
				t.Fatalf("VerifyAllWithReport returned no report with %v", err)
			}
			requireReported(t, report, err, tc.text, []Finding{fault(tc.check, "", RoleCentral, OutcomeFail)})
			if len(report.Findings) != findings {
				t.Fatalf("the report holds %d findings, want the %d checks on the roles", len(report.Findings), findings)
			}
			if got := scopes(t, pool); len(got) != 1 || got[0] != nil {
				t.Fatalf("VerifyAll sent %d batches, want the one that reads the roles, with no scope", len(got))
			}
			requireSpent(t, fake)
		})
	}
}

// pass is a finding for a check that held.
func pass(check Check, object string, role Role) Finding {
	return Finding{Check: check, Object: object, Role: role, Outcome: OutcomePass}
}

// fault is a finding for a check that did not, with the outcome it had.
func fault(check Check, object string, role Role, outcome Outcome) Finding {
	return Finding{Check: check, Object: object, Role: role, Outcome: outcome}
}

// reported returns the findings that are not passes.
func reported(findings []Finding) []Finding {
	var out []Finding
	for _, f := range findings {
		if f.Outcome != OutcomePass {
			out = append(out, f)
		}
	}
	return out
}

// requireFindings fails unless got is want, finding for finding.
func requireFindings(t *testing.T, got, want []Finding) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d findings, want %d:\ngot  %s\nwant %s", len(got), len(want), describe(got), describe(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("finding %d is %s, want %s", i, describe([]Finding{got[i]}), describe([]Finding{want[i]}))
		}
	}
}

// describe lists findings, one per line and without their messages.
func describe(findings []Finding) string {
	var b strings.Builder
	for _, f := range findings {
		fmt.Fprintf(&b, "\n\t%s %q %s %s", f.Check, f.Object, f.Role, f.Outcome)
	}
	return b.String()
}

// size is how many findings a report holds, -1 when there is no report.
func size(report *Report) int {
	if report == nil {
		return -1
	}
	return len(report.Findings)
}

// rolePasses is what a healthy run records for the server and the roles.
func rolePasses() []Finding {
	return []Finding{
		pass(CheckServerFloor, "", ""),
		pass(CheckRoleSuperuser, "", RoleLogin),
		pass(CheckRoleBypassRLS, "", RoleLogin),
		pass(CheckRoleMembership, "", RoleTenant),
		pass(CheckRoleSetOption, "", RoleTenant),
		pass(CheckRoleMembership, "", RoleCentral),
		pass(CheckRoleSetOption, "", RoleCentral),
		pass(CheckRoleSuperuser, "", RoleTenant),
		pass(CheckRoleBypassRLS, "", RoleTenant),
		pass(CheckRoleSuperuser, "", RoleCentral),
		pass(CheckRoleBypassRLS, "", RoleCentral),
		pass(CheckTenantInheritsCentral, "", RoleTenant),
	}
}

// heldPasses is what a healthy run records for what the roles hold on
// one relation.
func heldPasses(object string) []Finding {
	return []Finding{
		pass(CheckPrivilegeTruncate, object, RoleTenant),
		pass(CheckPrivilegeOwner, object, RoleTenant),
		pass(CheckPrivilegeTruncate, object, RoleCentral),
		pass(CheckPrivilegeOwner, object, RoleCentral),
		pass(CheckPrivilegeTruncate, object, RoleLogin),
		pass(CheckPrivilegeOwner, object, RoleLogin),
	}
}

// tablePasses is what a healthy run records for one protected table: its
// lookup, what the roles hold on it, its flags and its policies.
func tablePasses(object string) []Finding {
	return append([]Finding{
		pass(CheckTableExists, object, ""),
		pass(CheckTableKind, object, ""),
	}, heldPasses(object)...)
}

// probePasses is what a healthy run records for the probes on a table
// that holds rows.
func probePasses(object string) []Finding {
	return []Finding{
		pass(CheckTenantIDColumn, object, ""),
		pass(CheckProbeExisting, object, RoleTenant),
		pass(CheckProbeUnknown, object, RoleTenant),
	}
}

// TestVerifyWithReportRecordsEveryCheck: on a healthy schema the error is
// nil and the report holds one passing finding for each check that ran.
// The list is whole, so a check that quietly stopped running fails here.
// The header names what was asked and what was read.
func TestVerifyWithReportRecordsEveryCheck(t *testing.T) {
	fake := &fakeTx{rows: healthyRows()}
	before := time.Now()
	report, err := New(&fakePool{tx: fake}, Config{}).VerifyWithReport(t.Context(), "widgets")
	if err != nil {
		t.Fatalf("VerifyWithReport on a healthy schema: %v", err)
	}
	requireSpent(t, fake)

	want := append(rolePasses(), tablePasses("widgets")...)
	want = append(want,
		pass(CheckRLSEnabled, "widgets", ""),
		pass(CheckRLSForced, "widgets", ""),
		pass(CheckPolicy, "widgets", RoleTenant),
		pass(CheckPolicy, "widgets", RoleCentral),
		pass(CheckPolicyPublic, "widgets", ""),
		pass(CheckRestrictivePolicy, "widgets", RoleLogin),
	)
	want = append(want, probePasses("widgets")...)
	requireFindings(t, report.Findings, want)

	if header := (Report{
		Time:        report.Time,
		Server:      "17.12",
		Login:       "app_user",
		TenantRole:  DefaultTenantRole,
		CentralRole: DefaultCentralRole,
		Setting:     DefaultSetting,
		Tables:      []string{"widgets"},
		Findings:    report.Findings,
	}); !reflect.DeepEqual(*report, header) {
		t.Fatalf("the header is %+v", *report)
	}
	if report.Time.Location() != time.UTC || report.Time.Before(before) {
		t.Fatalf("the report is dated %s, want the start of the run in UTC, at or after %s", report.Time, before)
	}
}

// TestVerifyAllWithReportRecordsEveryCheck: the same for VerifyAll, whose
// report says which schemas it verified, the default one included, and
// which entries were shared.
func TestVerifyAllWithReportRecordsEveryCheck(t *testing.T) {
	fake := &fakeTx{rows: healthyAllRows(), queries: healthyAllQueries()}
	report, err := New(&fakePool{tx: fake}, Config{}).VerifyAllWithReport(t.Context(), VerifyOptions{Shared: []string{"tenants"}})
	if err != nil {
		t.Fatalf("VerifyAllWithReport on a healthy schema: %v", err)
	}
	requireSpent(t, fake)

	want := append(rolePasses(),
		pass(CheckSchemaExists, "public", ""),
		pass(CheckSharedEntry, "tenants", ""))
	want = append(want, heldPasses("public.tenants")...) // shared: the tenant checks do not reach it
	want = append(want, tablePasses("public.widgets")...)
	want = append(want,
		pass(CheckRLSEnabled, "public.widgets", ""),
		pass(CheckRLSForced, "public.widgets", ""),
		pass(CheckPolicy, "public.widgets", RoleTenant),
		pass(CheckPolicy, "public.widgets", RoleCentral),
		pass(CheckPolicyPublic, "public.widgets", ""),
		pass(CheckRestrictivePolicy, "public.widgets", RoleLogin),
	)
	want = append(want, probePasses("public.widgets")...)
	requireFindings(t, report.Findings, want)

	if header := (Report{
		Time:        report.Time,
		Server:      "17.12",
		Login:       "app_user",
		TenantRole:  DefaultTenantRole,
		CentralRole: DefaultCentralRole,
		Setting:     DefaultSetting,
		Schemas:     []string{"public"},
		Shared:      []string{"tenants"},
		Findings:    report.Findings,
	}); !reflect.DeepEqual(*report, header) {
		t.Fatalf("the header is %+v", *report)
	}
}

// verifyFaults names, in the error's order, the fault behind each line of
// verifyErrorText.
func verifyFaults() []Finding {
	return []Finding{
		fault(CheckServerFloor, "", "", OutcomeFail),
		fault(CheckRoleMembership, "", RoleTenant, OutcomeFail),
		fault(CheckRoleBypassRLS, "", RoleCentral, OutcomeFail),
		fault(CheckTenantInheritsCentral, "", RoleTenant, OutcomeFail),
		fault(CheckTableExists, "ghost", "", OutcomeFail),
		fault(CheckTableKind, "peek", "", OutcomeFail),
		fault(CheckPrivilegeTruncate, "events", RoleTenant, OutcomeFail),
		fault(CheckPrivilegeOwner, "events", RoleLogin, OutcomeFail),
		fault(CheckRLSEnabled, "events", "", OutcomeFail),
		fault(CheckRLSForced, "events", "", OutcomeFail),
		fault(CheckRLSEnabled, "public.events_a", "", OutcomeFail),
		fault(CheckPrivilegeOwner, "public.events_b", RoleTenant, OutcomeFail),
		fault(CheckRLSForced, "public.events_b", "", OutcomeFail),
		fault(CheckPolicy, "events", RoleCentral, OutcomeFail),
		fault(CheckPolicyPublic, "events", "", OutcomeFail),
		fault(CheckRestrictivePolicy, "events", RoleLogin, OutcomeFail),
		// The count is not a check of the schema: it could not decide.
		fault(CheckRowCount, "countless", "", OutcomeError),
		fault(CheckProbeExisting, "events", RoleTenant, OutcomeFail),
		fault(CheckProbeUnknown, "events", RoleTenant, OutcomeFail),
		fault(CheckTenantIDColumn, "nocolumn", "", OutcomeFail),
	}
}

// verifyAllFaults names, in the error's order, the fault behind each line
// of verifyAllErrorText.
func verifyAllFaults() []Finding {
	return []Finding{
		fault(CheckServerFloor, "", "", OutcomeFail),
		fault(CheckRoleSuperuser, "", RoleLogin, OutcomeFail),
		fault(CheckRoleBypassRLS, "", RoleLogin, OutcomeFail),
		fault(CheckRoleSuperuser, "", RoleTenant, OutcomeFail),
		fault(CheckTenantInheritsCentral, "", RoleTenant, OutcomeFail),
		fault(CheckSchemaExists, "audit", "", OutcomeFail),
		fault(CheckSharedEntry, "memberz", "", OutcomeFail),
		fault(CheckSharedEntry, "plans", "", OutcomeFail),
		fault(CheckPrivilegeOwner, "public.invoice_names", RoleCentral, OutcomeFail),
		fault(CheckRLSEnabled, "public.invoices", "", OutcomeFail),
		fault(CheckRLSForced, "public.invoices", "", OutcomeFail),
		fault(CheckPolicy, "public.invoices", RoleTenant, OutcomeFail),
		fault(CheckPolicy, "public.invoices", RoleCentral, OutcomeFail),
		fault(CheckPolicyPublic, "public.invoices", "", OutcomeFail),
		fault(CheckRestrictivePolicy, "public.invoices", RoleLogin, OutcomeFail),
		fault(CheckPrivilegeTruncate, "public.tenants", RoleCentral, OutcomeFail),
		fault(CheckViewInvoker, "public.invoice_names", RoleTenant, OutcomeFail),
		fault(CheckMatviewGrant, "public.invoice_snapshot", RoleTenant, OutcomeFail),
	}
}

// requireReported fails unless err is text and the findings that are not
// passes are want, each carrying the line of the error at its place: one
// entry per fault, and no fault outside them.
func requireReported(t *testing.T, report *Report, err error, text string, want []Finding) {
	t.Helper()
	if err == nil || err.Error() != text {
		t.Fatalf("the error is %q, want %q", err, text)
	}
	lines := strings.Split(text, "\n")
	if len(lines) != len(want) {
		t.Fatalf("%d lines in the error and %d faults listed", len(lines), len(want))
	}
	for i := range want {
		want[i].Message = lines[i]
	}
	requireFindings(t, reported(report.Findings), want)
}

// TestVerifyReportNamesEveryFault: on the faulty run, every line of the
// error is one finding in the report, in the same order, named by its
// check, its object and its role. What passed is recorded beside them.
func TestVerifyReportNamesEveryFault(t *testing.T) {
	fake, tables := faultyVerify()
	report, err := New(&fakePool{tx: fake}, Config{}).VerifyWithReport(t.Context(), tables...)
	if report == nil {
		t.Fatalf("VerifyWithReport returned no report with %v", err)
	}
	requireReported(t, report, err, verifyErrorText, verifyFaults())
	requireSpent(t, fake)

	// The read that failed is still reachable through the error.
	if !errors.Is(err, errBoom) {
		t.Fatalf("the cause of the row count's error is not reachable through %v", err)
	}
	// A partition in order is recorded on its own, and a role that stands
	// under the policies while another does not is recorded as well.
	for _, want := range []Finding{
		pass(CheckRLSEnabled, "public.events_c", ""),
		pass(CheckPrivilegeOwner, "public.events_c", RoleLogin),
		pass(CheckRoleSuperuser, "", RoleTenant),
		pass(CheckTableExists, "countless", ""),
		pass(CheckTenantIDColumn, "events", ""),
	} {
		if !slices.Contains(report.Findings, want) {
			t.Fatalf("the report does not record %s", describe([]Finding{want}))
		}
	}
	// The central role stands above the policies: it is not judged on any
	// relation, since every revoke would be a lie.
	for _, f := range report.Findings {
		if (f.Check == CheckPrivilegeTruncate || f.Check == CheckPrivilegeOwner) && f.Role == RoleCentral {
			t.Fatalf("the central role, which has BYPASSRLS, was judged on %q", f.Object)
		}
	}
	if report.Server != "16.0" || !reflect.DeepEqual(report.Tables, tables) {
		t.Fatalf("the header says %q and %v", report.Server, report.Tables)
	}
}

// TestVerifyAllReportNamesEveryFault: the same for VerifyAll.
func TestVerifyAllReportNamesEveryFault(t *testing.T) {
	fake, opts := faultyVerifyAll()
	report, err := New(&fakePool{tx: fake}, Config{}).VerifyAllWithReport(t.Context(), opts)
	if report == nil {
		t.Fatalf("VerifyAllWithReport returned no report with %v", err)
	}
	requireReported(t, report, err, verifyAllErrorText, verifyAllFaults())
	requireSpent(t, fake)

	// The view that reached no tenant table is not in this fixture; what
	// is recorded beside the faults is the schema that exists, the shared
	// entry that exempts, and the tables that passed.
	for _, want := range []Finding{
		pass(CheckSchemaExists, "billing", ""),
		pass(CheckSharedEntry, "tenants", ""),
		pass(CheckRLSEnabled, "billing.plans", ""),
		pass(CheckPrivilegeOwner, "public.invoice_snapshot", RoleCentral),
		pass(CheckPolicy, "public.plans", RoleTenant),
	} {
		if !slices.Contains(report.Findings, want) {
			t.Fatalf("the report does not record %s", describe([]Finding{want}))
		}
	}
	// The login and the tenant role are superusers: neither is judged on
	// any relation.
	for _, f := range report.Findings {
		if (f.Check == CheckPrivilegeTruncate || f.Check == CheckPrivilegeOwner) && (f.Role == RoleLogin || f.Role == RoleTenant) {
			t.Fatalf("%s, which stands above the policies, was judged on %q", f.Role, f.Object)
		}
	}
	if report.Server != "11.22" || !reflect.DeepEqual(report.Schemas, opts.Schemas) || !reflect.DeepEqual(report.Shared, opts.Shared) {
		t.Fatalf("the header says %q, %v and %v", report.Server, report.Schemas, report.Shared)
	}
}

// TestReportProbeErrors: a probe whose read fails is one finding that
// could not decide, and the checks that ran before it pass. Nothing after
// the read is recorded, so the probe never reads as one that passed.
func TestReportProbeErrors(t *testing.T) {
	for i, rows := range faultyProbes() {
		fake := &fakeTx{rows: rows}
		report, err := New(&fakePool{tx: fake}, Config{}).VerifyWithReport(t.Context(), "widgets")
		if report == nil {
			t.Fatalf("probe read %d failed and VerifyWithReport returned no report, with %v", i, err)
		}
		want := []Finding{fault(CheckProbeExisting, "widgets", RoleTenant, OutcomeError)}
		if i == 3 {
			want[0].Check = CheckProbeUnknown
		}
		requireReported(t, report, err, probeErrorTexts[i], want)
		if !errors.Is(err, errBoom) {
			t.Fatalf("probe read %d: its cause is not reachable through %v", i, err)
		}
	}
}

// TestVerifyAllReportWithOneRoleForBoth: the finding is the tenant
// role's, and the header shows both places filled by one name.
func TestVerifyAllReportWithOneRoleForBoth(t *testing.T) {
	rows := healthyRows()[:6]
	rows[5] = rowResult{values: []any{true}}
	fake := &fakeTx{rows: rows, queries: []queryResult{{rows: [][]any{{"public"}}}, {rows: nil}}}
	report, err := New(&fakePool{tx: fake}, Config{TenantRole: "shared", CentralRole: "shared"}).VerifyAllWithReport(t.Context(), VerifyOptions{})
	if report == nil {
		t.Fatalf("VerifyAllWithReport returned no report with %v", err)
	}
	requireReported(t, report, err, oneRoleErrorText, []Finding{fault(CheckTenantInheritsCentral, "", RoleTenant, OutcomeFail)})
	if report.TenantRole != "shared" || report.CentralRole != "shared" {
		t.Fatalf("the header names %q and %q", report.TenantRole, report.CentralRole)
	}
}

// TestWithReportReturnsNoReportWhenAReadFails: a run that stops on a read
// that failed returns no report. An unfinished one would carry passes for
// checks that never ran. The error is the one the call without a report
// returns.
func TestWithReportReturnsNoReportWhenAReadFails(t *testing.T) {
	// Every read of Verify that ends the run when it fails: the six on
	// the roles and the first five on the table.
	for fails := 1; fails <= 11; fails++ {
		rows := healthyRows()
		rows[fails-1] = rowResult{err: errBoom}
		report, err := New(&fakePool{tx: &fakeTx{rows: rows}}, Config{}).VerifyWithReport(t.Context(), "widgets")
		if err == nil || !errors.Is(err, errBoom) || report != nil {
			t.Fatalf("read %d failed: VerifyWithReport returned a report of %d findings and %v, want no report and the cause", fails, size(report), err)
		}
	}
	// The same reads under VerifyAll, and the catalog's own.
	breaks := map[string]func(rows []rowResult, queries []queryResult){
		"the tenant role's attributes":              func(r []rowResult, _ []queryResult) { r[3] = rowResult{err: errBoom} },
		"the central role reaching the tenant role": func(r []rowResult, _ []queryResult) { r[5] = rowResult{err: errBoom} },
		"the schemas":                     func(_ []rowResult, q []queryResult) { q[0].err = errBoom },
		"the relations":                   func(_ []rowResult, q []queryResult) { q[1].err = errBoom },
		"the table's lookup":              func(r []rowResult, _ []queryResult) { r[6] = rowResult{err: errBoom} },
		"the policies for the login role": func(r []rowResult, _ []queryResult) { r[10] = rowResult{err: errBoom} },
	}
	for name, breakIt := range breaks {
		rows, queries := healthyAllRows(), healthyAllQueries()
		breakIt(rows, queries)
		report, err := New(&fakePool{tx: &fakeTx{rows: rows, queries: queries}}, Config{}).VerifyAllWithReport(t.Context(), VerifyOptions{Shared: []string{"tenants"}})
		if err == nil || !errors.Is(err, errBoom) || report != nil {
			t.Fatalf("%s failed: VerifyAllWithReport returned a report of %d findings and %v, want no report and the cause", name, size(report), err)
		}
	}
	// A transaction that cannot begin.
	for _, run := range []func(db *DB) (*Report, error){
		func(db *DB) (*Report, error) { return db.VerifyWithReport(t.Context(), "widgets") },
		func(db *DB) (*Report, error) { return db.VerifyAllWithReport(t.Context(), VerifyOptions{}) },
	} {
		report, err := run(New(&fakePool{err: errBoom}, Config{}))
		if err == nil || !errors.Is(err, errBoom) || report != nil {
			t.Fatalf("with a pool that cannot begin: a report of %d findings and %v, want no report and the cause", size(report), err)
		}
	}
	// No tables named is no run at all.
	if report, err := New(&fakePool{}, Config{}).VerifyWithReport(t.Context()); err == nil || err.Error() != "tenancy: verify: no tables given" || report != nil {
		t.Fatalf("VerifyWithReport with no tables returned a report and %v", err)
	}
}

// TestReportEncodesToJSON: the report of the faulty run encodes, and what
// comes back names every fault once, with the check, the object, the
// role and the outcome a pipeline keys on. A pass carries no message.
func TestReportEncodesToJSON(t *testing.T) {
	fake, tables := faultyVerify()
	report, err := New(&fakePool{tx: fake}, Config{}).VerifyWithReport(t.Context(), tables...)
	if report == nil {
		t.Fatalf("VerifyWithReport returned no report with %v", err)
	}
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("encoding the report: %v", err)
	}
	var back Report
	if err := json.Unmarshal(encoded, &back); err != nil {
		t.Fatalf("decoding the report: %v", err)
	}
	// The time comes back as the same instant; everything else is the
	// same value.
	same := *report
	same.Time = back.Time
	if !back.Time.Equal(report.Time) || !reflect.DeepEqual(back, same) {
		t.Fatalf("the report does not survive its encoding:\n%s", encoded)
	}

	// The keys, as a pipeline reads them.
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
	var findings []map[string]json.RawMessage
	if err := json.Unmarshal(shape["findings"], &findings); err != nil {
		t.Fatalf("decoding the findings: %v", err)
	}
	if len(findings) != len(report.Findings) {
		t.Fatalf("%d findings encoded, want %d", len(findings), len(report.Findings))
	}
	var faults int
	for i, f := range findings {
		want := []string{"check", "object", "role", "outcome"}
		if report.Findings[i].Outcome != OutcomePass {
			want = append(want, "message")
			faults++
		}
		var keys []string
		for key := range f {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		slices.Sort(want)
		if !slices.Equal(keys, want) {
			t.Fatalf("finding %d encodes as %s, with keys %v, want %v", i, f, keys, want)
		}
	}
	if want := len(verifyFaults()); faults != want {
		t.Fatalf("%d faults encoded, want one entry per fault, %d", faults, want)
	}

	// The time is RFC 3339 in UTC, and the findings are a list.
	var when time.Time
	if err := json.Unmarshal(shape["time"], &when); err != nil || when.Location() != time.UTC || !when.Equal(report.Time) {
		t.Fatalf("the time encodes as %s (%v)", shape["time"], err)
	}
	if !strings.HasPrefix(string(shape["findings"]), "[") {
		t.Fatalf("the findings encode as %s", shape["findings"])
	}
}
