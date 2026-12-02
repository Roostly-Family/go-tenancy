package tenancy_test

import (
	"strings"
	"testing"

	"github.com/Roostly-Family/go-tenancy"
)

// This test is one of the two ways a run lost its findings (roadmap
// 0.2.15), reproduced before it is fixed: a read the central role cannot
// make. The other, a login that cannot switch into the central role, is
// with the other findings on the roles.

// TestVerifyKeepsEveryFindingWhenACountFails: the central role may hold
// no SELECT on a table. The row count then failed inside the central
// transaction, which aborted it: the commit reported a rollback, and
// every finding was lost, on that table and on every other. The count now
// runs inside a savepoint, and its failure costs that one finding.
func TestVerifyKeepsEveryFindingWhenACountFails(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	roles, d, table := scratchTenantTable(t, "verify_failed_count")
	schema := strings.SplitN(table, ".", 2)[0]
	secret := schema + ".secret"
	createScratchTable(t, roles, schema, "secret")
	opts := tenancy.VerifyOptions{Schemas: []string{schema}}
	if err := d.VerifyAll(ctx, opts); err != nil {
		t.Fatalf("VerifyAll before the faults: %v", err)
	}

	// The faults: the central role cannot read one table, and the other
	// has lost the deny for the bare login.
	execSchema(t, nil, []string{
		`REVOKE SELECT ON ` + secret + ` FROM ` + roles.q(roles.central),
		`DROP POLICY bare_login_deny ON ` + table,
	})
	countFailed := `tenancy: verify: reading rows of table "` + secret + `": ERROR: permission denied for table secret (SQLSTATE 42501)`
	deny := `tenancy: verify: table "` + table + `" has no restrictive policy that denies the login role "` + roles.login + `" every command: a query that skips the role switch matches the permissive policies through membership and reads every row (CREATE POLICY bare_login_deny ON ` + table + ` AS RESTRICTIVE TO ` + roles.login + ` USING (false) WITH CHECK (false))`

	// The table that cannot be counted is checked first, so the second
	// line shows that the run went on after the failure.
	for name, run := range map[string]func() error{
		"Verify":    func() error { return d.Verify(ctx, secret, table) },
		"VerifyAll": func() error { return d.VerifyAll(ctx, opts) },
	} {
		if got := run(); got == nil || got.Error() != countFailed+"\n"+deny {
			t.Fatalf("%s must report the failed count and the finding after it, got:\n%v", name, got)
		}
	}
	report, err := d.VerifyAllWithReport(ctx, opts)
	if err == nil || report == nil {
		t.Fatalf("VerifyAllWithReport must return a report beside %v", err)
	}
	var faults []tenancy.Finding
	for _, f := range report.Findings {
		if f.Outcome != tenancy.OutcomePass {
			faults = append(faults, f)
		}
	}
	want := []tenancy.Finding{
		{Check: tenancy.CheckRowCount, Object: secret, Outcome: tenancy.OutcomeError, Message: countFailed},
		{Check: tenancy.CheckRestrictivePolicy, Object: table, Role: tenancy.RoleLogin, Outcome: tenancy.OutcomeFail, Message: deny},
	}
	if len(faults) != len(want) {
		t.Fatalf("the report holds %d findings that are not passes, want %d: %v", len(faults), len(want), faults)
	}
	for i := range want {
		if faults[i] != want[i] {
			t.Fatalf("finding %d is %+v, want %+v", i, faults[i], want[i])
		}
	}

	// The fixes clear both.
	execSchema(t, []string{`DROP POLICY bare_login_deny ON ` + table},
		[]string{
			`GRANT SELECT ON ` + secret + ` TO ` + roles.q(roles.central),
			`CREATE POLICY bare_login_deny ON ` + table + ` AS RESTRICTIVE TO ` + roles.q(roles.login) + ` USING (false)`,
		})
	if err := d.Verify(ctx, secret, table); err != nil {
		t.Fatalf("Verify after the fixes: %v", err)
	}
	if err := d.VerifyAll(ctx, opts); err != nil {
		t.Fatalf("VerifyAll after the fixes: %v", err)
	}
}
