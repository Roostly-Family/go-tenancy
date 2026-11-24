package tenancy

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// healthyRows scripts the QueryRow answers Verify receives for one
// correct table that holds rows: the login-role and membership checks,
// the per-table catalog checks, the row count, and then the four dynamic
// probes. Positions matter: the failure table below fails one at a time.
func healthyRows() []rowResult {
	return []rowResult{
		{values: []any{"app_user", false, false}}, // session_user, rolsuper, rolbypassrls
		{values: []any{true}},                     // member of the tenant role
		{values: []any{true}},                     // member of the central role
		{values: []any{"r", true, true}},          // relkind, row security, forced
		{values: []any{1}},                        // policies for the tenant role
		{values: []any{1}},                        // policies for the central role
		{values: []any{0}},                        // policies bound to PUBLIC
		{values: []any{int64(2)}},                 // total rows
		{values: []any{"acme"}},                   // a tenant to probe with
		{values: []any{int64(2)}},                 // rows the central role counts for it
		{values: []any{int64(2)}},                 // rows the tenant role sees
		{values: []any{int64(0)}},                 // rows an unknown tenant sees
	}
}

// TestVerifyOnHealthySchema is the control for the script: with every
// answer correct, Verify passes, consumes the whole script (so a query it
// did not expect would fail loudly), and wires the probes to the tenant
// it read and to a fresh unknown tenant.
func TestVerifyOnHealthySchema(t *testing.T) {
	fake := &fakeTx{rows: healthyRows()}
	pool := &fakePool{tx: fake}
	db := New(pool, Config{})

	if err := db.Verify(t.Context(), "widgets"); err != nil {
		t.Fatalf("Verify on a healthy schema: %v", err)
	}
	if len(fake.rows) != 0 {
		t.Fatalf("Verify made %d fewer queries than scripted", len(fake.rows))
	}

	// Three central transactions (catalog checks, probe read, probe
	// count) then one per tenant probe.
	got := scopes(t, pool)
	if len(got) != 5 {
		t.Fatalf("Verify ran %d scoped transactions, want 5", len(got))
	}
	tenantScope := []any{DefaultTenantRole, DefaultSetting, "acme"}
	if !reflect.DeepEqual(got[3].Arguments, tenantScope) {
		t.Fatalf("the tenant probe scoped to %v, want %v", got[3].Arguments, tenantScope)
	}
	if args := got[4].Arguments; args[2] == "acme" || !strings.HasPrefix(args[2].(string), "tenancy-verify-") {
		t.Fatalf("the unknown-tenant probe scoped to %v, want a fresh sentinel", args)
	}
}

// TestVerifyPropagatesQueryFailures fails each query Verify makes, one
// position at a time, and requires the failure to surface: wrapped (so
// errors.Is reaches the cause) and named, never swallowed into a pass.
func TestVerifyPropagatesQueryFailures(t *testing.T) {
	errBoom := errors.New("boom")
	cases := []struct {
		name string
		fail int // 1-based position, per healthyRows
		want string
	}{
		{"login role lookup", 1, "tenancy: verify: boom"},
		{"tenant role membership", 2, "tenancy: verify: boom"},
		{"central role membership", 3, "tenancy: verify: boom"},
		{"table lookup", 4, `table "widgets": boom`},
		{"tenant role policies", 5, `table "widgets": boom`},
		{"central role policies", 6, `table "widgets": boom`},
		{"public policies", 7, `table "widgets": boom`},
		{"row count", 8, `counting rows in table "widgets": boom`},
		{"probe tenant read", 9, "reading a probe tenant: boom"},
		{"probe tenant count", 10, "counting the probe tenant: boom"},
		{"tenant role probe", 11, "probing as the tenant role: boom"},
		{"unknown tenant probe", 12, "probing as an unknown tenant: boom"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows := healthyRows()
			rows[tc.fail-1] = rowResult{err: errBoom}
			db := New(&fakePool{tx: &fakeTx{rows: rows}}, Config{})

			err := db.Verify(t.Context(), "widgets")
			if !errors.Is(err, errBoom) {
				t.Fatalf("query %d failed: Verify returned %v, want the cause wrapped", tc.fail, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("query %d failed: Verify returned %q, want it to name the failure: %q", tc.fail, err, tc.want)
			}
			if strings.Contains(err.Error(), "tenancy: verify: tenancy:") {
				t.Fatalf("query %d failed: Verify prefixed the failure twice: %q", tc.fail, err)
			}
		})
	}
}

// TestVerifyPropagatesTransactionFailures covers the failures outside
// the queries: a transaction that cannot even begin must still come back
// with its cause reachable and its own context intact — once.
func TestVerifyPropagatesTransactionFailures(t *testing.T) {
	errBoom := errors.New("boom")
	db := New(&fakePool{err: errBoom}, Config{})

	err := db.Verify(t.Context(), "widgets")
	if !errors.Is(err, errBoom) {
		t.Fatalf("Verify with a pool that cannot begin: returned %v, want the cause wrapped", err)
	}
	if !strings.Contains(err.Error(), "begin transaction") {
		t.Fatalf("Verify returned %q, want it to keep the begin failure's context", err)
	}
	if strings.Contains(err.Error(), "tenancy: verify: tenancy:") {
		t.Fatalf("Verify prefixed the begin failure twice: %q", err)
	}
}
