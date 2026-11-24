package tenancy

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// The VerifyAll tests script the two kinds of read it makes: QueryRow,
// answered from rows, and the catalog's multi-row Query, answered from
// queries. Positions matter, as in the Verify tests.

// healthyAllRows scripts the QueryRow answers for one healthy schema: a
// tenant table with rows, and the login checks and probes around it.
func healthyAllRows() []rowResult {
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

// relationRow is one answer from the catalog enumeration, in column
// order: oid, qualified name, schema, name, relkind, is a partition,
// parent's oid.
func relationRow(oid uint32, schema, name, kind string, partition bool, parent uint32) []any {
	return []any{oid, schema + "." + name, schema, name, kind, partition, parent}
}

// healthyAllQueries scripts the two catalog reads: the schemas that
// exist, then the relations in them — a shared table and a tenant table.
func healthyAllQueries() []queryResult {
	return []queryResult{
		{rows: [][]any{{"public"}}},
		{rows: [][]any{
			relationRow(1, "public", "tenants", "r", false, 0),
			relationRow(2, "public", "widgets", "r", false, 0),
		}},
	}
}

// requireSpent fails when a script has answers left: VerifyAll made
// fewer reads than the test expected.
func requireSpent(t *testing.T, fake *fakeTx) {
	t.Helper()
	if len(fake.rows) != 0 || len(fake.queries) != 0 {
		t.Fatalf("VerifyAll left %d row answers and %d query answers unused: it made fewer reads than scripted", len(fake.rows), len(fake.queries))
	}
}

// TestVerifyAllOnHealthySchema is the control for the script: with every
// answer correct, VerifyAll passes, consumes both scripts, asks about
// the default schema and the configured tenant role, and probes the one
// tenant table the way Verify does.
func TestVerifyAllOnHealthySchema(t *testing.T) {
	fake := &fakeTx{rows: healthyAllRows(), queries: healthyAllQueries()}
	pool := &fakePool{tx: fake}
	db := New(pool, Config{})

	if err := db.VerifyAll(t.Context(), VerifyOptions{Shared: []string{"tenants"}}); err != nil {
		t.Fatalf("VerifyAll on a healthy schema: %v", err)
	}
	requireSpent(t, fake)

	// The zero Schemas is the reference schema.
	calls := fake.queryCalls
	if len(calls) != 2 {
		t.Fatalf("VerifyAll made %d catalog queries, want 2", len(calls))
	}
	if want := []any{[]string{"public"}}; !reflect.DeepEqual(calls[0].args, want) {
		t.Fatalf("the schema lookup asked for %v, want %v", calls[0].args, want)
	}
	if want := []any{[]string{"public"}}; !reflect.DeepEqual(calls[1].args, want) {
		t.Fatalf("the enumeration asked for %v, want %v", calls[1].args, want)
	}

	// Five scoped transactions, as for Verify: one for the catalog
	// checks, two central for the probe tenant, one per tenant probe.
	got := scopes(t, pool)
	if len(got) != 5 {
		t.Fatalf("VerifyAll ran %d scoped transactions, want 5", len(got))
	}
	if tenantScope := []any{DefaultTenantRole, DefaultSetting, "acme"}; !reflect.DeepEqual(got[3].Arguments, tenantScope) {
		t.Fatalf("the tenant probe scoped to %v, want %v", got[3].Arguments, tenantScope)
	}
	if args := got[4].Arguments; args[2] == "acme" || !strings.HasPrefix(args[2].(string), "tenancy-verify-") {
		t.Fatalf("the unknown-tenant probe scoped to %v, want a fresh sentinel", args)
	}
}

// TestVerifyAllHonorsOptions passes Schemas and the configured roles
// through to the catalog reads.
func TestVerifyAllHonorsOptions(t *testing.T) {
	fake := &fakeTx{
		rows:    healthyAllRows()[:3],
		queries: []queryResult{{rows: [][]any{{"public"}, {"billing"}}}, {rows: nil}},
	}
	pool := &fakePool{tx: fake}
	db := New(pool, Config{TenantRole: "r1", CentralRole: "r2"})

	if err := db.VerifyAll(t.Context(), VerifyOptions{Schemas: []string{"billing", "public"}}); err != nil {
		t.Fatalf("VerifyAll on empty schemas: %v", err)
	}
	requireSpent(t, fake)

	// Only the schemas that exist are enumerated, in name order.
	calls := fake.queryCalls
	if want := []any{[]string{"billing", "public"}}; !reflect.DeepEqual(calls[0].args, want) {
		t.Fatalf("the schema lookup asked for %v, want %v", calls[0].args, want)
	}
	if want := []any{[]string{"public", "billing"}}; !reflect.DeepEqual(calls[1].args, want) {
		t.Fatalf("the enumeration asked for %v, want %v", calls[1].args, want)
	}
	if got := scopes(t, pool); len(got) != 1 || got[0].Arguments[0] != "r2" {
		t.Fatalf("VerifyAll ran %d scoped transactions (first scoped to %v), want one under the configured central role", len(got), got)
	}
}

// TestVerifyAllPropagatesQueryFailures fails each read VerifyAll makes,
// one position at a time, and requires the failure to surface: wrapped,
// named, never swallowed into a pass.
func TestVerifyAllPropagatesQueryFailures(t *testing.T) {
	errBoom := errors.New("boom")
	cases := []struct {
		name    string
		breaks  func(rows []rowResult, queries []queryResult)
		want    string
		unspent int // catalog queries left unread when VerifyAll stopped
	}{
		{"login role lookup", func(r []rowResult, _ []queryResult) { r[0] = rowResult{err: errBoom} }, "tenancy: verify: boom", 2},
		{"schema lookup", func(_ []rowResult, q []queryResult) { q[0].err = errBoom }, "tenancy: verify: boom", 1},
		{"schema row scan", func(_ []rowResult, q []queryResult) { q[0].scanErr = errBoom }, "tenancy: verify: boom", 1},
		{"schema rows", func(_ []rowResult, q []queryResult) { q[0].rowsErr = errBoom }, "tenancy: verify: boom", 1},
		{"relation lookup", func(_ []rowResult, q []queryResult) { q[1].err = errBoom }, "tenancy: verify: boom", 0},
		{"relation row scan", func(_ []rowResult, q []queryResult) { q[1].scanErr = errBoom }, "tenancy: verify: boom", 0},
		{"relation rows", func(_ []rowResult, q []queryResult) { q[1].rowsErr = errBoom }, "tenancy: verify: boom", 0},
		{"table lookup", func(r []rowResult, _ []queryResult) { r[3] = rowResult{err: errBoom} }, `table "public.widgets": boom`, 0},
		{"row count", func(r []rowResult, _ []queryResult) { r[7] = rowResult{err: errBoom} }, `counting rows in table "public.widgets": boom`, 0},
		{"probe tenant read", func(r []rowResult, _ []queryResult) { r[8] = rowResult{err: errBoom} }, "reading a probe tenant: boom", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, queries := healthyAllRows(), healthyAllQueries()
			tc.breaks(rows, queries)
			fake := &fakeTx{rows: rows, queries: queries}
			db := New(&fakePool{tx: fake}, Config{})

			err := db.VerifyAll(t.Context(), VerifyOptions{Shared: []string{"tenants"}})
			if !errors.Is(err, errBoom) {
				t.Fatalf("VerifyAll returned %v, want the cause wrapped", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("VerifyAll returned %q, want it to name the failure: %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "tenancy: verify: tenancy:") {
				t.Fatalf("VerifyAll prefixed the failure twice: %q", err)
			}
			// A read that failed ends the catalog pass: nothing after it
			// runs, so a check that could not run never reads as passed.
			if got := len(fake.queries); got != tc.unspent {
				t.Fatalf("%d catalog queries left unread, want %d", got, tc.unspent)
			}
		})
	}
}

// TestVerifyAllReportsMissingSchema: a schema nobody created — a typo in
// Schemas — must not read as a schema with nothing wrong in it.
func TestVerifyAllReportsMissingSchema(t *testing.T) {
	fake := &fakeTx{rows: healthyAllRows()[:3], queries: []queryResult{{rows: [][]any{}}, {rows: nil}}}
	pool := &fakePool{tx: fake}
	db := New(pool, Config{})

	err := db.VerifyAll(t.Context(), VerifyOptions{Schemas: []string{"publlic"}})
	if err == nil || !strings.Contains(err.Error(), `schema "publlic" does not exist`) {
		t.Fatalf("VerifyAll on a schema that does not exist: got %v, want it reported", err)
	}
	// Nothing is enumerated and no table is checked for a schema that
	// is not there.
	if got := len(fake.queries); got != 1 {
		t.Fatalf("%d catalog queries left unread, want 1: the enumeration must not run", got)
	}
	if got := scopes(t, pool); len(got) != 1 {
		t.Fatalf("VerifyAll ran %d scoped transactions, want only the catalog check", len(got))
	}
}

// TestVerifyAllOnEmptySchema: a schema with no relations has nothing to
// report and nothing to probe.
func TestVerifyAllOnEmptySchema(t *testing.T) {
	fake := &fakeTx{rows: healthyAllRows()[:3], queries: []queryResult{{rows: [][]any{{"public"}}}, {rows: nil}}}
	pool := &fakePool{tx: fake}
	db := New(pool, Config{})

	if err := db.VerifyAll(t.Context(), VerifyOptions{}); err != nil {
		t.Fatalf("VerifyAll on an empty schema: %v", err)
	}
	requireSpent(t, fake)
	if got := scopes(t, pool); len(got) != 1 {
		t.Fatalf("VerifyAll ran %d scoped transactions, want only the catalog check", len(got))
	}
}

// TestVerifyAllPropagatesTransactionFailures: as for Verify, a catalog
// pass that cannot even begin comes back with its cause reachable and its
// own context intact — once. It must never read as a clean schema.
func TestVerifyAllPropagatesTransactionFailures(t *testing.T) {
	errBoom := errors.New("boom")
	db := New(&fakePool{err: errBoom}, Config{})

	err := db.VerifyAll(t.Context(), VerifyOptions{})
	if !errors.Is(err, errBoom) {
		t.Fatalf("VerifyAll with a pool that cannot begin: returned %v, want the cause wrapped", err)
	}
	if !strings.Contains(err.Error(), "begin transaction") {
		t.Fatalf("VerifyAll returned %q, want it to keep the begin failure's context", err)
	}
	if strings.Contains(err.Error(), "tenancy: verify: tenancy:") {
		t.Fatalf("VerifyAll prefixed the begin failure twice: %q", err)
	}
}

// TestVerifyAllChecksPartitionsWithTheirTable: a partition of a table in
// the verified schemas is part of that table, so it is not checked as a
// table of its own; a partition whose table is not there — it lives in
// another schema — stands alone and is checked.
func TestVerifyAllChecksPartitionsWithTheirTable(t *testing.T) {
	// The login checks, then one lookup and four catalog answers per
	// table — the parent's, then the standalone partition's — then four
	// probes for each, since both hold rows. The partition that belongs
	// to the parent gets no reads of its own.
	oneTable := []rowResult{{values: []any{"r", true, true}}}
	oneTable = append(oneTable, healthyAllRows()[4:8]...)
	probes := healthyAllRows()[8:]
	rows := append(healthyAllRows()[:3:3], rowResult{values: []any{"p", true, true}})
	rows = append(rows, oneTable[1:]...)
	rows = append(rows, oneTable...)
	rows = append(rows, probes...)
	rows = append(rows, probes...)
	fake := &fakeTx{rows: rows, queries: []queryResult{
		{rows: [][]any{{"public"}}},
		{rows: [][]any{
			relationRow(1, "public", "events", "p", false, 0),
			relationRow(2, "public", "events_a", "r", true, 1),
			relationRow(3, "public", "orphan", "r", true, 99),
		}},
	}}
	pool := &fakePool{tx: fake}
	db := New(pool, Config{})

	if err := db.VerifyAll(t.Context(), VerifyOptions{}); err != nil {
		t.Fatalf("VerifyAll: %v", err)
	}
	requireSpent(t, fake)
	if got := scopes(t, pool); len(got) != 9 {
		t.Fatalf("VerifyAll ran %d scoped transactions, want 9: the catalog check and four probes for each table that holds rows", len(got))
	}
}

func rel(oid uint32, schema, name, kind string, partition bool, parent uint32) relation {
	return relation{oid: oid, qualified: schema + "." + name, schema: schema, name: name, kind: kind, partition: partition, parent: parent}
}

// TestSharedTables pins how Shared classifies: by plain or qualified
// name, never reaching a view or a partition, and reporting every entry
// that exempts nothing.
func TestSharedTables(t *testing.T) {
	rels := []relation{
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
		problem string // "" when the entries are all clean
	}{
		{"nothing shared", nil, nil, ""},
		{"plain name", []string{"tenants"}, []uint32{1}, ""},
		{"qualified name", []string{"public.members"}, []uint32{2}, ""},
		{"qualified name in the other schema", []string{"billing.members"}, []uint32{3}, ""},
		{"several entries", []string{"tenants", "billing.members"}, []uint32{1, 3}, ""},
		{"a table that does not exist", []string{"tenents"}, nil, `"tenents"` + noTable},
		{"a table in a schema that is not verified", []string{"audit.members"}, nil, `"audit.members"` + noTable},
		{"a view", []string{"widget_names"}, nil, `"widget_names"` + noTable},
		{"a partition", []string{"events_a"}, nil, `"events_a"` + noTable},
		{"a plain name in two schemas", []string{"members"}, nil, `"members" is listed as shared and names a table in 2 schemas (billing, public); qualify it as schema.table`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exempt, problems := sharedTables(rels, tc.shared)

			if len(exempt) != len(tc.exempt) {
				t.Fatalf("Shared %v exempted %d relations, want %d", tc.shared, len(exempt), len(tc.exempt))
			}
			for _, oid := range tc.exempt {
				if !exempt[oid] {
					t.Fatalf("Shared %v did not exempt relation %d", tc.shared, oid)
				}
			}
			switch {
			case tc.problem == "" && len(problems) != 0:
				t.Fatalf("Shared %v reported %v, want nothing", tc.shared, problems)
			case tc.problem != "" && (len(problems) != 1 || !strings.Contains(problems[0].Error(), tc.problem)):
				t.Fatalf("Shared %v reported %v, want one entry naming: %q", tc.shared, problems, tc.problem)
			}
		})
	}
}
