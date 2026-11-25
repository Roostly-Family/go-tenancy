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
// tenant table with rows, and the role checks and probes around it. They
// are the answers Verify reads for that one table.
func healthyAllRows() []rowResult {
	return healthyRows()
}

// relationRow is one answer from the catalog enumeration, in column
// order: oid, qualified name, schema, name, relkind, is a partition,
// parent's oid, options, readable by the tenant role, then what the
// catalog says the roles hold on it — here nothing, on a relation the
// superuser owns.
func relationRow(oid uint32, schema, name, kind string, partition bool, parent uint32, options []string, readable bool) []any {
	return append([]any{oid, schema + "." + name, schema, name, kind, partition, parent, options, readable},
		heldColumns("postgres", roleHolds{})...)
}

// relationHeld is relationRow for a relation owned by owner, on which the
// roles hold h. It is not a partition and holds no options.
func relationHeld(oid uint32, schema, name, kind, owner string, h roleHolds, readable bool) []any {
	return append([]any{oid, schema + "." + name, schema, name, kind, false, uint32(0), []string{}, readable},
		heldColumns(owner, h)...)
}

// tableRow is relationRow for a table that is not a partition.
func tableRow(oid uint32, schema, name, kind string) []any {
	return relationRow(oid, schema, name, kind, false, 0, []string{}, false)
}

// viewRow is relationRow for a view.
func viewRow(oid uint32, schema, name string, options []string, readable bool) []any {
	return relationRow(oid, schema, name, "v", false, 0, options, readable)
}

// matviewRow is relationRow for a materialized view.
func matviewRow(oid uint32, schema, name string, readable bool) []any {
	return relationRow(oid, schema, name, "m", false, 0, []string{}, readable)
}

// healthyAllQueries scripts the two catalog reads: the schemas that
// exist, then the relations in them — a shared table and a tenant table.
func healthyAllQueries() []queryResult {
	return []queryResult{
		{rows: [][]any{{"public"}}},
		{rows: [][]any{
			tableRow(1, "public", "tenants", "r"),
			tableRow(2, "public", "widgets", "r"),
		}},
	}
}

// requireSpent fails when a script has answers left: the check made
// fewer reads than the test expected.
func requireSpent(t *testing.T, fake *fakeTx) {
	t.Helper()
	if len(fake.rows) != 0 || len(fake.queries) != 0 {
		t.Fatalf("%s left %d row answers and %d query answers unused", t.Name(), len(fake.rows), len(fake.queries))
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

	// The zero Schemas is the reference schema, and it is the configured
	// tenant and central roles the catalog is asked about.
	calls := fake.queryCalls
	if len(calls) != 2 {
		t.Fatalf("VerifyAll made %d catalog queries, want 2", len(calls))
	}
	if want := []any{[]string{"public"}}; !reflect.DeepEqual(calls[0].args, want) {
		t.Fatalf("the schema lookup asked for %v, want %v", calls[0].args, want)
	}
	if want := []any{[]string{"public"}, DefaultTenantRole, DefaultCentralRole}; !reflect.DeepEqual(calls[1].args, want) {
		t.Fatalf("the enumeration asked for %v, want %v", calls[1].args, want)
	}

	// Six transactions, as for Verify: the roles are read in one that
	// switches into none, then one for the catalog checks, two central for
	// the probe tenant, and one per tenant probe.
	got := scopes(t, pool)
	if len(got) != 6 || got[0] != nil {
		t.Fatalf("VerifyAll ran %d transactions, want 6 with the first scoped to nothing", len(got))
	}
	if tenantScope := []any{DefaultTenantRole, DefaultSetting, "acme"}; !reflect.DeepEqual(got[4].Arguments, tenantScope) {
		t.Fatalf("the tenant probe scoped to %v, want %v", got[4].Arguments, tenantScope)
	}
	if args := got[5].Arguments; args[2] == "acme" || !strings.HasPrefix(args[2].(string), "tenancy-verify-") {
		t.Fatalf("the unknown-tenant probe scoped to %v, want a fresh sentinel", args)
	}
}

// TestVerifyAllHonorsOptions passes Schemas and the configured roles
// through to the catalog reads.
func TestVerifyAllHonorsOptions(t *testing.T) {
	fake := &fakeTx{
		rows:    healthyAllRows()[:6],
		queries: []queryResult{{rows: [][]any{{"public"}, {"billing"}}}, {rows: nil}},
	}
	pool := &fakePool{tx: fake}
	db := New(pool, Config{TenantRole: "r1", CentralRole: "r2"})

	if err := db.VerifyAll(t.Context(), VerifyOptions{Schemas: []string{"billing", "public"}}); err != nil {
		t.Fatalf("VerifyAll on empty schemas: %v", err)
	}
	requireSpent(t, fake)

	// Only the schemas that exist are enumerated, in name order, and it
	// is the configured roles the catalog is asked about.
	calls := fake.queryCalls
	if want := []any{[]string{"billing", "public"}}; !reflect.DeepEqual(calls[0].args, want) {
		t.Fatalf("the schema lookup asked for %v, want %v", calls[0].args, want)
	}
	if want := []any{[]string{"public", "billing"}, "r1", "r2"}; !reflect.DeepEqual(calls[1].args, want) {
		t.Fatalf("the enumeration asked for %v, want %v", calls[1].args, want)
	}
	if got := scopes(t, pool); len(got) != 2 || got[0] != nil || got[1].Arguments[0] != "r2" {
		t.Fatalf("VerifyAll ran %d scoped transactions (second scoped to %v), want the roles read in one with no scope, then one under the configured central role", len(got), got[1])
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
		{"tenant role attributes", func(r []rowResult, _ []queryResult) { r[3] = rowResult{err: errBoom} }, "tenancy: verify: boom", 2},
		{"central role attributes", func(r []rowResult, _ []queryResult) { r[4] = rowResult{err: errBoom} }, "tenancy: verify: boom", 2},
		{"central role reaching the tenant role", func(r []rowResult, _ []queryResult) { r[5] = rowResult{err: errBoom} }, "tenancy: verify: boom", 2},
		{"schema lookup", func(_ []rowResult, q []queryResult) { q[0].err = errBoom }, "tenancy: verify: boom", 1},
		{"schema row scan", func(_ []rowResult, q []queryResult) { q[0].scanErr = errBoom }, "tenancy: verify: boom", 1},
		{"schema rows", func(_ []rowResult, q []queryResult) { q[0].rowsErr = errBoom }, "tenancy: verify: boom", 1},
		{"relation lookup", func(_ []rowResult, q []queryResult) { q[1].err = errBoom }, "tenancy: verify: boom", 0},
		{"relation row scan", func(_ []rowResult, q []queryResult) { q[1].scanErr = errBoom }, "tenancy: verify: boom", 0},
		{"relation rows", func(_ []rowResult, q []queryResult) { q[1].rowsErr = errBoom }, "tenancy: verify: boom", 0},
		{"table lookup", func(r []rowResult, _ []queryResult) { r[6] = rowResult{err: errBoom} }, `table "public.widgets": boom`, 0},
		{"restrictive policies for the login role", func(r []rowResult, _ []queryResult) { r[10] = rowResult{err: errBoom} }, `table "public.widgets": boom`, 0},
		{"row count", func(r []rowResult, _ []queryResult) { r[11] = rowResult{err: errBoom} }, `counting rows in table "public.widgets": boom`, 0},
		{"probe tenant read", func(r []rowResult, _ []queryResult) { r[12] = rowResult{err: errBoom} }, "reading a probe tenant: boom", 0},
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
	fake := &fakeTx{rows: healthyAllRows()[:6], queries: []queryResult{{rows: [][]any{}}, {rows: nil}}}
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
	if got := scopes(t, pool); len(got) != 2 || got[0] != nil {
		t.Fatalf("VerifyAll ran %d scoped transactions, want the roles read and only the catalog check", len(got))
	}
}

// TestVerifyAllOnEmptySchema: a schema with no relations has nothing to
// report and nothing to probe.
func TestVerifyAllOnEmptySchema(t *testing.T) {
	fake := &fakeTx{rows: healthyAllRows()[:6], queries: []queryResult{{rows: [][]any{{"public"}}}, {rows: nil}}}
	pool := &fakePool{tx: fake}
	db := New(pool, Config{})

	if err := db.VerifyAll(t.Context(), VerifyOptions{}); err != nil {
		t.Fatalf("VerifyAll on an empty schema: %v", err)
	}
	requireSpent(t, fake)
	if got := scopes(t, pool); len(got) != 2 || got[0] != nil {
		t.Fatalf("VerifyAll ran %d scoped transactions, want the roles read and only the catalog check", len(got))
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
	// The role checks, then one lookup and five catalog answers per
	// table — the parent's, then the standalone partition's — then four
	// probes for each, since both hold rows. The partition that belongs
	// to the parent gets no reads of its own.
	oneTable := []rowResult{{values: tableRead("r", "public")}}
	oneTable = append(oneTable, healthyAllRows()[7:12]...)
	probes := healthyAllRows()[12:]
	rows := append(healthyAllRows()[:6:6], rowResult{values: tableRead("p", "public")})
	rows = append(rows, oneTable[1:]...)
	rows = append(rows, oneTable...)
	rows = append(rows, probes...)
	rows = append(rows, probes...)
	fake := &fakeTx{rows: rows, queries: []queryResult{
		{rows: [][]any{{"public"}}},
		{rows: [][]any{
			tableRow(1, "public", "events", "p"),
			relationRow(2, "public", "events_a", "r", true, 1, []string{}, false),
			relationRow(3, "public", "orphan", "r", true, 99, []string{}, false),
		}},
		// The parent's partitions, both flags set.
		{rows: [][]any{partitionHeld("public.events_a", "postgres", roleHolds{})}},
	}}
	pool := &fakePool{tx: fake}
	db := New(pool, Config{})

	if err := db.VerifyAll(t.Context(), VerifyOptions{}); err != nil {
		t.Fatalf("VerifyAll: %v", err)
	}
	requireSpent(t, fake)
	if got := scopes(t, pool); len(got) != 10 || got[0] != nil {
		t.Fatalf("VerifyAll ran %d scoped transactions, want 10: the roles read, the catalog check and four probes for each table that holds rows", len(got))
	}
}

// emptyTableRows scripts the QueryRow answers for a schema whose only
// tenant table is empty: the role checks, its six catalog answers, and
// no probes.
func emptyTableRows() []rowResult {
	rows := healthyAllRows()[:12]
	rows[11] = rowResult{values: []any{int64(0)}}
	return rows
}

// viewQueries scripts the catalog reads for a schema holding a tenant
// table, a shared table and four views over them, then the walk through
// what the views are built on. In name order the views are:
// country_labels, over the shared table and readable; invoice_names, over
// the tenant table and readable; invoice_names_safe, the same with
// security_invoker; secret, over the tenant table and not readable.
func viewQueries() []queryResult {
	return []queryResult{
		{rows: [][]any{{"public"}}},
		{rows: [][]any{
			tableRow(1, "public", "countries", "r"),
			tableRow(2, "public", "invoices", "r"),
			viewRow(3, "public", "country_labels", []string{}, true),
			viewRow(4, "public", "invoice_names", []string{}, true),
			viewRow(5, "public", "invoice_names_safe", []string{"security_invoker=true"}, true),
			viewRow(6, "public", "secret", []string{}, false),
		}},
		// What each view reaches, with the self-edge every view has.
		{rows: [][]any{
			{uint32(3), uint32(3)}, {uint32(3), uint32(1)},
			{uint32(4), uint32(4)}, {uint32(4), uint32(2)},
			{uint32(5), uint32(5)}, {uint32(5), uint32(2)},
			{uint32(6), uint32(6)}, {uint32(6), uint32(2)},
		}},
	}
}

// TestSecurityInvoker pins how the option's value is read, against every
// spelling PostgreSQL stores.
func TestSecurityInvoker(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options []string
		want    bool
	}{
		{"no options", []string{}, false},
		{"another option", []string{"security_barrier=true"}, false},
		{"true", []string{"security_invoker=true"}, true},
		{"on", []string{"security_invoker=on"}, true},
		{"1", []string{"security_invoker=1"}, true},
		{"yes", []string{"security_invoker=yes"}, true},
		{"false", []string{"security_invoker=false"}, false},
		{"off", []string{"security_invoker=off"}, false},
		{"0", []string{"security_invoker=0"}, false},
		{"no", []string{"security_invoker=no"}, false},
		{"among others", []string{"security_barrier=true", "security_invoker=true"}, true},
		{"written in capitals", []string{"SECURITY_INVOKER=TRUE"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := securityInvoker(tc.options); got != tc.want {
				t.Fatalf("securityInvoker(%v) = %v, want %v", tc.options, got, tc.want)
			}
		})
	}
}

// TestVerifyAllChecksViews: exactly the views the rule reaches are
// reported — readable, not an invoker, built on a tenant table — and
// each with the fix.
func TestVerifyAllChecksViews(t *testing.T) {
	fake := &fakeTx{rows: emptyTableRows(), queries: viewQueries()}
	pool := &fakePool{tx: fake}
	db := New(pool, Config{})

	err := db.VerifyAll(t.Context(), VerifyOptions{Shared: []string{"countries"}})
	if err == nil || !strings.Contains(err.Error(), `view "public.invoice_names" is readable by the tenant role but runs under its owner's rights`) {
		t.Fatalf("VerifyAll must report the view over the tenant table, got %v", err)
	}
	if !strings.Contains(err.Error(), `(ALTER VIEW public.invoice_names SET (security_invoker = true))`) {
		t.Fatalf("VerifyAll must name the view's fix, got %v", err)
	}
	for _, untouched := range []string{"country_labels", "invoice_names_safe", "secret"} {
		if strings.Contains(err.Error(), untouched) {
			t.Fatalf("VerifyAll reported %s, which the rule does not reach: %v", untouched, err)
		}
	}
	requireSpent(t, fake)
	if got := scopes(t, pool); len(got) != 2 || got[0] != nil {
		t.Fatalf("VerifyAll ran %d scoped transactions, want the roles read and only the catalog check", len(got))
	}
}

// TestVerifyAllSkipsTheViewWalkWhenNothingSuspectsIt: with every readable
// view an invoker, nothing needs the walk through what the views are
// built on, and it is not made.
func TestVerifyAllSkipsTheViewWalkWhenNothingSuspectsIt(t *testing.T) {
	queries := viewQueries()[:2]
	queries[1].rows = [][]any{
		tableRow(2, "public", "invoices", "r"),
		viewRow(5, "public", "invoice_names_safe", []string{"security_invoker=true"}, true),
		viewRow(6, "public", "secret", []string{}, false),
	}
	fake := &fakeTx{rows: emptyTableRows(), queries: queries}
	pool := &fakePool{tx: fake}
	db := New(pool, Config{})

	if err := db.VerifyAll(t.Context(), VerifyOptions{}); err != nil {
		t.Fatalf("VerifyAll: %v", err)
	}
	requireSpent(t, fake)
	if got := scopes(t, pool); len(got) != 2 || got[0] != nil {
		t.Fatalf("VerifyAll ran %d scoped transactions, want the roles read and only the catalog check", len(got))
	}
}

// TestVerifyAllRejectsMaterializedViews: the tenant role must read no
// materialized view. A readable one is reported with the REVOKE, an
// unreadable one is not, and neither is given the reads a table gets. A
// view that reaches a tenant table only through a materialized view is
// still a view over a tenant table.
func TestVerifyAllRejectsMaterializedViews(t *testing.T) {
	fake := &fakeTx{rows: emptyTableRows(), queries: []queryResult{
		{rows: [][]any{{"public"}}},
		{rows: [][]any{
			tableRow(1, "public", "invoices", "r"),
			viewRow(2, "public", "through_snapshot", []string{}, true),
			matviewRow(3, "public", "reference_snapshot", false),
			matviewRow(4, "public", "invoice_snapshot", true),
		}},
		// What each view reaches: the walk returns the closure, so the
		// view lists the table behind the materialized view too.
		{rows: [][]any{
			{uint32(2), uint32(2)}, {uint32(2), uint32(4)}, {uint32(2), uint32(1)},
			{uint32(4), uint32(4)}, {uint32(4), uint32(1)},
		}},
	}}
	pool := &fakePool{tx: fake}
	db := New(pool, Config{TenantRole: "r1", CentralRole: "r2"})

	err := db.VerifyAll(t.Context(), VerifyOptions{})
	if err == nil || !strings.Contains(err.Error(), `materialized view "public.invoice_snapshot" is readable by the tenant role`) {
		t.Fatalf("VerifyAll must report the materialized view the tenant role reads, got %v", err)
	}
	if !strings.Contains(err.Error(), `(REVOKE SELECT ON public.invoice_snapshot FROM r1)`) {
		t.Fatalf("VerifyAll must name the REVOKE on the configured tenant role, got %v", err)
	}
	if !strings.Contains(err.Error(), `view "public.through_snapshot"`) {
		t.Fatalf("VerifyAll must report the view that reaches the tenant table through the materialized view, got %v", err)
	}
	if strings.Contains(err.Error(), "reference_snapshot") {
		t.Fatalf("VerifyAll reported a materialized view the tenant role cannot read: %v", err)
	}
	requireSpent(t, fake)
	if got := scopes(t, pool); len(got) != 2 || got[0] != nil {
		t.Fatalf("VerifyAll ran %d scoped transactions, want the roles read and only the catalog check", len(got))
	}
}

// TestVerifyAllPropagatesViewWalkFailures fails the walk through what the
// views are built on, each way it can fail, and requires the failure to
// surface: a walk that broke must not read as a view that reaches
// nothing.
func TestVerifyAllPropagatesViewWalkFailures(t *testing.T) {
	errBoom := errors.New("boom")
	for _, tc := range []struct {
		name   string
		breaks func(q *queryResult)
	}{
		{"lookup", func(q *queryResult) { q.err = errBoom }},
		{"row scan", func(q *queryResult) { q.scanErr = errBoom }},
		{"rows", func(q *queryResult) { q.rowsErr = errBoom }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			queries := viewQueries()
			tc.breaks(&queries[2])
			fake := &fakeTx{rows: emptyTableRows(), queries: queries}
			db := New(&fakePool{tx: fake}, Config{})

			err := db.VerifyAll(t.Context(), VerifyOptions{Shared: []string{"countries"}})
			if !errors.Is(err, errBoom) || !strings.Contains(err.Error(), "tenancy: verify: boom") {
				t.Fatalf("VerifyAll returned %v, want the cause wrapped", err)
			}
		})
	}
}

// TestVerifyAllChecksSharedTablesAndViewsForPrivileges: a shared table and
// a view get none of the tenant checks, but the roles must hold nothing on
// them either. No table check reaches them, so what the roles hold is read
// from the enumeration itself.
func TestVerifyAllChecksSharedTablesAndViewsForPrivileges(t *testing.T) {
	fake := &fakeTx{rows: emptyTableRows(), queries: []queryResult{
		{rows: [][]any{{"public"}}},
		{rows: [][]any{
			relationHeld(1, "public", "tenants", "r", "postgres", roleHolds{tenant: holds{truncate: true}}, true),
			relationHeld(2, "public", "widget_names", "v", "tenant_admin", roleHolds{central: holds{owns: true}}, false),
			tableRow(3, "public", "widgets", "r"),
		}},
	}}
	db := New(&fakePool{tx: fake}, Config{})

	err := db.VerifyAll(t.Context(), VerifyOptions{Shared: []string{"tenants"}})
	for _, want := range []string{
		`role "tenant_app" can TRUNCATE public.tenants, which no row-level security policy filters: one statement empties it of every tenant's rows (REVOKE TRUNCATE ON public.tenants FROM tenant_app)`,
		`role "tenant_admin" owns public.widget_names, and an owner can switch its protection off (ALTER TABLE public.widget_names OWNER TO a role that runs no request code)`,
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("VerifyAll must report %q, got %v", want, err)
		}
	}
	// The tenant table is in order and holds nothing: it is not reported.
	if strings.Contains(err.Error(), "public.widgets") {
		t.Fatalf("VerifyAll reported the tenant table: %v", err)
	}
	requireSpent(t, fake)
	// The enumeration is the only catalog read that reaches them.
	if got := len(fake.queryCalls); got != 2 {
		t.Fatalf("VerifyAll made %d catalog queries, want 2", got)
	}
}

// TestVerifyChecksPartitions: Verify on a partitioned table walks its
// partitions and requires both flags on each, with the ALTER TABLE that
// sets the one missing. The walk is given the table as it was named.
func TestVerifyChecksPartitions(t *testing.T) {
	// The role checks, the parent's lookup with both flags set, then
	// its five remaining answers on an empty table.
	rows := append(healthyAllRows()[:6:6], rowResult{values: tableRead("p", "public")})
	rows = append(rows, healthyAllRows()[7:12]...)
	rows[11] = rowResult{values: []any{int64(0)}}
	fake := &fakeTx{rows: rows, queries: []queryResult{{rows: [][]any{
		append([]any{"public.events_a", false, true}, heldColumns("postgres", roleHolds{})...),
		append([]any{"public.events_b", true, false}, heldColumns("postgres", roleHolds{})...),
	}}}}
	db := New(&fakePool{tx: fake}, Config{})

	err := db.Verify(t.Context(), "events")
	for _, want := range []string{
		`row level security is not enabled on partition "public.events_a" of table "events" (ALTER TABLE public.events_a ENABLE ROW LEVEL SECURITY)`,
		`row level security is not forced on partition "public.events_b" of table "events" (ALTER TABLE public.events_b FORCE ROW LEVEL SECURITY)`,
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("Verify must report %q, got %v", want, err)
		}
	}
	if len(fake.rows) != 0 || len(fake.queries) != 0 {
		t.Fatalf("Verify left answers unused: %d rows, %d queries", len(fake.rows), len(fake.queries))
	}
	if calls := fake.queryCalls; len(calls) != 1 || !reflect.DeepEqual(calls[0].args, []any{"events", DefaultTenantRole, DefaultCentralRole}) {
		t.Fatalf("the partition walk asked for %v, want the table as it was named, then the two configured roles", calls)
	}
}

// TestVerifyPropagatesPartitionWalkFailures fails the walk through a
// table's partitions, each way it can fail. A walk that broke must not
// read as a table with no partitions.
func TestVerifyPropagatesPartitionWalkFailures(t *testing.T) {
	errBoom := errors.New("boom")
	for _, tc := range []struct {
		name   string
		breaks func(q *queryResult)
	}{
		{"lookup", func(q *queryResult) { q.err = errBoom }},
		{"row scan", func(q *queryResult) { q.scanErr = errBoom }},
		{"rows", func(q *queryResult) { q.rowsErr = errBoom }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The role checks and the lookup, then the five answers a
			// run that wrongly carried on would consume.
			rows := append(healthyAllRows()[:6:6], rowResult{values: tableRead("p", "public")})
			rows = append(rows, healthyAllRows()[7:12]...)
			walk := queryResult{rows: [][]any{partitionHeld("public.events_a", "postgres", roleHolds{})}}
			tc.breaks(&walk)
			fake := &fakeTx{rows: rows, queries: []queryResult{walk}}
			db := New(&fakePool{tx: fake}, Config{})

			err := db.Verify(t.Context(), "events")
			if !errors.Is(err, errBoom) || !strings.Contains(err.Error(), "tenancy: verify: boom") {
				t.Fatalf("Verify returned %v, want the cause wrapped", err)
			}
			// Nothing after the walk ran: the policies were not read.
			if got := len(fake.rows); got != 5 {
				t.Fatalf("%d answers left after the walk failed, want 5: Verify kept checking", got)
			}
		})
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
			exempt, entries := sharedTables(rels, tc.shared)

			if len(exempt) != len(tc.exempt) {
				t.Fatalf("Shared %v exempted %d relations, want %d", tc.shared, len(exempt), len(tc.exempt))
			}
			for _, oid := range tc.exempt {
				if !exempt[oid] {
					t.Fatalf("Shared %v did not exempt relation %d", tc.shared, oid)
				}
			}
			// Each entry comes back under its name, in the order given:
			// a clean one exempts what it matched, and any other exempts
			// nothing.
			if len(entries) != len(tc.shared) {
				t.Fatalf("Shared %v came back as %d entries, want one per name", tc.shared, len(entries))
			}
			var problems []error
			for i, e := range entries {
				if e.name != tc.shared[i] {
					t.Fatalf("entry %d came back as %q, want %q", i, e.name, tc.shared[i])
				}
				for _, oid := range e.matched {
					if exempt[oid] != (e.problem == nil) {
						t.Fatalf("%q matched relation %d and exempts it: %v, want one or the other", e.name, oid, e.problem)
					}
				}
				if e.problem != nil {
					problems = append(problems, e.problem)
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
