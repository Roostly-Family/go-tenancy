package tenancy_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Roostly-Family/go-tenancy"
)

// These tests run the report against a real catalog: what Verify and
// VerifyAll record on a schema built the way the README's setup builds
// it, with a fault of each kind, and what that encodes to.

// jsonFinding is a finding as the report's JSON carries it.
type jsonFinding struct {
	Check   string `json:"check"`
	Object  string `json:"object"`
	Role    string `json:"role"`
	Outcome string `json:"outcome"`
	Message string `json:"message"`
}

// jsonReport is a report as its JSON carries it.
type jsonReport struct {
	Time        time.Time     `json:"time"`
	Server      string        `json:"server"`
	Login       string        `json:"login"`
	TenantRole  string        `json:"tenant_role"`
	CentralRole string        `json:"central_role"`
	Setting     string        `json:"setting"`
	Tables      []string      `json:"tables"`
	Schemas     []string      `json:"schemas"`
	Shared      []string      `json:"shared"`
	Findings    []jsonFinding `json:"findings"`
}

// encodeReport fails unless the report encodes and comes back whole.
func encodeReport(t *testing.T, report *tenancy.Report) jsonReport {
	t.Helper()
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("encoding the report: %v", err)
	}
	var back jsonReport
	if err := json.Unmarshal(encoded, &back); err != nil {
		t.Fatalf("decoding the report %s: %v", encoded, err)
	}
	if len(back.Findings) != len(report.Findings) {
		t.Fatalf("%d findings encoded and %d recorded", len(back.Findings), len(report.Findings))
	}
	return back
}

// faults are the findings of back that are not passes.
func faults(back jsonReport) []jsonFinding {
	var out []jsonFinding
	for _, f := range back.Findings {
		if f.Outcome != "pass" {
			out = append(out, f)
		}
	}
	return out
}

// headerOf is the report without its findings and its time, which no two
// runs share.
func headerOf(back jsonReport) jsonReport {
	back.Findings, back.Time = nil, time.Time{}
	return back
}

// serverRelease is the release the test server runs, as a report names it.
func serverRelease(t *testing.T) string {
	t.Helper()
	var version int
	if err := superPool.QueryRow(t.Context(), `SELECT current_setting('server_version_num')::int`).Scan(&version); err != nil {
		t.Fatalf("reading the server's version: %v", err)
	}
	return fmt.Sprintf("%d.%d", version/10000, version%10000)
}

// requireFaults fails unless back holds want as its findings that are not
// passes, one entry per fault, each carrying the line of err at its place.
func requireFaults(t *testing.T, back jsonReport, err error, want []jsonFinding) {
	t.Helper()
	got := faults(back)
	if len(got) != len(want) {
		t.Fatalf("%d entries that are not passes, want %d:\n%s", len(got), len(want), describeJSON(got))
	}
	lines := strings.Split(err.Error(), "\n")
	if len(lines) != len(want) {
		t.Fatalf("%d lines in the error and %d faults listed:\n%v", len(lines), len(want), err)
	}
	for i := range want {
		if got[i].Message != lines[i] {
			t.Fatalf("entry %d carries %q, want the error's line %q", i, got[i].Message, lines[i])
		}
		got[i].Message = ""
		if got[i] != want[i] {
			t.Fatalf("entry %d is %+v, want %+v", i, got[i], want[i])
		}
	}
}

// describeJSON lists findings, one per line and without their messages.
func describeJSON(findings []jsonFinding) string {
	var b strings.Builder
	for _, f := range findings {
		fmt.Fprintf(&b, "\n\t%s %q %s %s", f.Check, f.Object, f.Role, f.Outcome)
	}
	return b.String()
}

// TestVerifyReportEncodesEveryFault: on a real catalog, the report of
// Verify on an unprotected table carries one entry per fault, each named
// by its check, its object and its role, and the entries are the lines of
// the error.
func TestVerifyReportEncodesEveryFault(t *testing.T) {
	requireDB(t)
	const schema = "verify_report_list"
	scratchSchema(t, schema)
	execSchema(t, nil, []string{
		`CREATE TABLE verify_report_list.notes (id bigint, tenant_id text NOT NULL, name text NOT NULL)`,
	})
	table := schema + ".notes"

	report, err := db.VerifyWithReport(t.Context(), table)
	if err == nil || report == nil {
		t.Fatalf("Verify returned %v and a report of %d findings, want the faults", err, len(report.Findings))
	}
	back := encodeReport(t, report)
	requireFaults(t, back, err, []jsonFinding{
		{"rls_enabled", table, "", "fail", ""},
		{"rls_forced", table, "", "fail", ""},
		{"policy", table, "tenant", "fail", ""},
		{"policy", table, "central", "fail", ""},
		{"restrictive_policy", table, "login", "fail", ""},
	})

	// The header names the login, the roles and the table as it was named.
	if want := (jsonReport{Server: serverRelease(t), Login: "tenancytest_login", TenantRole: "tenant_app", CentralRole: "tenant_admin", Setting: "app.tenant_id", Tables: []string{table}}); !reflect.DeepEqual(headerOf(back), want) {
		t.Fatalf("the header is %+v, want %+v", headerOf(back), want)
	}

	// Protected, the same table passes every check, and the report says
	// so with nothing but passes.
	execSchema(t, nil, tenantTableDDL(schema, "notes"))
	report, err = db.VerifyWithReport(t.Context(), table)
	if err != nil {
		t.Fatalf("Verify on the protected table: %v", err)
	}
	back = encodeReport(t, report)
	if got := faults(back); len(got) != 0 {
		t.Fatalf("the protected table still reports %s", describeJSON(got))
	}
	for _, want := range []jsonFinding{
		{"rls_enabled", table, "", "pass", ""},
		{"policy", table, "central", "pass", ""},
	} {
		if !slices.Contains(back.Findings, want) {
			t.Fatalf("the report does not record %+v", want)
		}
	}
}

// TestVerifyAllReportEncodesEveryFault: the faults of a whole schema — a
// tenant table nobody protected, a view that runs as its owner, a
// materialized view the tenant role reads, a shared entry that matches
// nothing and a schema nobody created — are one entry each in the JSON,
// and gone once each is fixed. The header says what was verified and on
// which server.
func TestVerifyAllReportEncodesEveryFault(t *testing.T) {
	requireDB(t)
	requireServer(t, 150000, "the fixture has a security_invoker view")
	ctx := t.Context()
	const schema = "verify_report"
	scratchSchema(t, schema)
	createTable(t, schema, "widgets")
	insertRow(t, schema, "widgets", uniqueTenant(t, "a"), "a1")

	execSchema(t, nil, []string{
		`CREATE TABLE verify_report.notes (id bigint, tenant_id text NOT NULL, name text NOT NULL)`,
		`CREATE VIEW verify_report.widget_names AS SELECT tenant_id, name FROM verify_report.widgets`,
		`CREATE MATERIALIZED VIEW verify_report.widget_snapshot AS SELECT tenant_id, name FROM verify_report.widgets`,
	})
	opts := tenancy.VerifyOptions{Schemas: []string{schema, "verify_report_missing"}, Shared: []string{"memberz"}}

	report, err := db.VerifyAllWithReport(ctx, opts)
	if err == nil || report == nil {
		t.Fatalf("VerifyAll returned %v and a report of %d findings, want the faults", err, len(report.Findings))
	}
	back := encodeReport(t, report)
	requireFaults(t, back, err, []jsonFinding{
		{"schema_exists", "verify_report_missing", "", "fail", ""},
		{"shared_entry", "memberz", "", "fail", ""},
		{"rls_enabled", "verify_report.notes", "", "fail", ""},
		{"rls_forced", "verify_report.notes", "", "fail", ""},
		{"policy", "verify_report.notes", "tenant", "fail", ""},
		{"policy", "verify_report.notes", "central", "fail", ""},
		{"restrictive_policy", "verify_report.notes", "login", "fail", ""},
		{"view_invoker", "verify_report.widget_names", "tenant", "fail", ""},
		{"matview_grant", "verify_report.widget_snapshot", "tenant", "fail", ""},
	})

	// The header: the server's release, the roles, and what was asked.
	if want := (jsonReport{
		Server:      serverRelease(t),
		Login:       "tenancytest_login",
		TenantRole:  "tenant_app",
		CentralRole: "tenant_admin",
		Setting:     "app.tenant_id",
		Schemas:     opts.Schemas,
		Shared:      opts.Shared,
	}); !reflect.DeepEqual(headerOf(back), want) {
		t.Fatalf("the header is %+v, want %+v", headerOf(back), want)
	}
	if back.Time.IsZero() || back.Time.Location() != time.UTC {
		t.Fatalf("the report is dated %s", back.Time)
	}
	// The healthy table's probes ran, and passed.
	for _, want := range []jsonFinding{
		{"probe_existing_tenant", "verify_report.widgets", "tenant", "pass", ""},
		{"probe_unknown_tenant", "verify_report.widgets", "tenant", "pass", ""},
	} {
		if !slices.Contains(back.Findings, want) {
			t.Fatalf("the report does not record %+v in %s", want, describeJSON(back.Findings))
		}
	}

	// Every fault fixed: the entry that matched nothing is dropped, the
	// missing schema is no longer asked for, the table is protected, the
	// view runs as its reader and the tenant role reads no snapshot.
	execSchema(t, nil, append([]string{
		`ALTER VIEW verify_report.widget_names SET (security_invoker = true)`,
		`REVOKE SELECT ON verify_report.widget_snapshot FROM tenant_app`,
	}, tenantTableDDL(schema, "notes")...))
	opts.Schemas, opts.Shared = []string{schema}, nil

	report, err = db.VerifyAllWithReport(ctx, opts)
	if err != nil {
		t.Fatalf("VerifyAll after the fixes: %v", err)
	}
	back = encodeReport(t, report)
	if got := faults(back); len(got) != 0 {
		t.Fatalf("VerifyAll still reports %s", describeJSON(got))
	}
	if !reflect.DeepEqual(back.Schemas, []string{schema}) || len(back.Shared) != 0 {
		t.Fatalf("after the fixes the header says %v and %v", back.Schemas, back.Shared)
	}
}
