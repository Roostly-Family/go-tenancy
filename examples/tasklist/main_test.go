package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Roostly-Family/go-tenancy"
	"github.com/Roostly-Family/go-tenancy/tenancytest"
)

func newTestServer(t *testing.T) (*httptest.Server, *tenancytest.DB) {
	t.Helper()
	h := newHarness(t)
	if err := migrate(t.Context(), h.Super, tenancytest.Login); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := seedIfEmpty(t.Context(), h.Super); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// The server is told its base URL, as in production, so it must be
	// known before the server starts.
	ts := httptest.NewUnstartedServer(nil)
	base := "http://" + ts.Listener.Addr().String()
	srv := newServer(h.DB, &TaskStore{db: h.DB}, newSSO(base), serverConfig{BaseURL: base, Operators: []string{"ops"}})
	ts.Config.Handler = srv.routes()
	ts.Start()
	t.Cleanup(ts.Close)
	return ts, h
}

func client(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Jar: jar}
}

// login walks the whole SSO handshake — login redirect, authorize
// redirect, callback, token exchange — with the cookie jar carrying the
// state and session cookies, ending on /me. If tenant is non-empty it is
// selected afterwards.
func login(t *testing.T, c *http.Client, ts *httptest.Server, user, tenant string) {
	t.Helper()
	getJSON(t, c, ts.URL+"/sso/login?hint="+user, http.StatusOK, nil)
	if tenant != "" {
		post(t, c, ts.URL+"/tenants/select?tenant="+tenant, http.StatusOK)
	}
}

// do sends a request and fails the test unless it is answered with want.
// The body is read and closed, and decoded into into when into is not
// nil.
func do(t *testing.T, c *http.Client, method, url string, body any, want int, into any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, url, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: reading the body: %v", method, url, err)
	}
	if resp.StatusCode != want {
		t.Fatalf("%s %s: status %d, want %d (body %q)", method, url, resp.StatusCode, want, got)
	}
	if into != nil {
		if err := json.Unmarshal(got, into); err != nil {
			t.Fatalf("%s %s: decode: %v", method, url, err)
		}
	}
}

// withCookies sends a GET with exactly the cookies given, from a client
// with no jar, and fails the test unless it is answered with want.
func withCookies(t *testing.T, url, cookies string, want int) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Cookie", cookies)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	resp.Body.Close()
	if resp.StatusCode != want {
		t.Fatalf("GET %s with cookies %q: status %d, want %d", url, cookies, resp.StatusCode, want)
	}
}

func post(t *testing.T, c *http.Client, url string, want int) {
	t.Helper()
	do(t, c, http.MethodPost, url, nil, want, nil)
}

func postJSON(t *testing.T, c *http.Client, url string, body any, want int, into any) {
	t.Helper()
	do(t, c, http.MethodPost, url, body, want, into)
}

func getJSON(t *testing.T, c *http.Client, url string, want int, into any) {
	t.Helper()
	do(t, c, http.MethodGet, url, nil, want, into)
}

func TestPickerFlowAndIsolation(t *testing.T) {
	ts, _ := newTestServer(t)

	// The SSO handshake ends on /me: alice, signed in through the fake
	// IdP, sees exactly the two tenants she belongs to.
	alice := client(t)
	var me struct {
		User    string   `json:"user"`
		Tenants []Tenant `json:"tenants"`
	}
	getJSON(t, alice, ts.URL+"/sso/login?hint=alice", http.StatusOK, &me)
	if me.User != "alice" || len(me.Tenants) != 2 || me.Tenants[0].ID != "acme" || me.Tenants[1].ID != "globex" {
		t.Fatalf("alice's /me = %+v, want acme and globex", me)
	}

	// Pick acme and create a task.
	post(t, alice, ts.URL+"/tenants/select?tenant=acme", http.StatusOK)
	var task Task
	postJSON(t, alice, ts.URL+"/tasks", map[string]string{"title": "write the docs"}, http.StatusCreated, &task)
	if task.Tenant != "acme" || task.Title != "write the docs" || task.Done {
		t.Fatalf("created task = %+v", task)
	}

	// Switch to globex: acme's task is invisible there, and a new task
	// lands in globex.
	post(t, alice, ts.URL+"/tenants/select?tenant=globex", http.StatusOK)
	var tasks []Task
	getJSON(t, alice, ts.URL+"/tasks", http.StatusOK, &tasks)
	if len(tasks) != 0 {
		t.Fatalf("globex shows %d of acme's tasks: %+v", len(tasks), tasks)
	}
	postJSON(t, alice, ts.URL+"/tasks", map[string]string{"title": "ship the demo"}, http.StatusCreated, nil)
	getJSON(t, alice, ts.URL+"/tasks", http.StatusOK, &tasks)
	if len(tasks) != 1 || tasks[0].Title != "ship the demo" || tasks[0].Tenant != "globex" {
		t.Fatalf("globex's tasks = %+v, want only its own", tasks)
	}

	// Back on acme: still exactly acme's task.
	post(t, alice, ts.URL+"/tenants/select?tenant=acme", http.StatusOK)
	getJSON(t, alice, ts.URL+"/tasks", http.StatusOK, &tasks)
	if len(tasks) != 1 || tasks[0].Title != "write the docs" {
		t.Fatalf("acme's tasks = %+v, want only its own after switching back", tasks)
	}

	// Bob is a member of acme only: globex answers 404 everywhere.
	bob := client(t)
	login(t, bob, ts, "bob", "")
	post(t, bob, ts.URL+"/tenants/select?tenant=globex", http.StatusNotFound)
	login(t, bob, ts, "bob", "acme")
	getJSON(t, bob, ts.URL+"/tasks", http.StatusOK, &tasks)
	if len(tasks) != 1 {
		t.Fatalf("bob sees %d of acme's tasks, want 1", len(tasks))
	}

	// A valid session with a tenant the user does not belong to: the
	// membership check answers the uniform 404 before any query runs.
	tsURL, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	var session string
	for _, c := range bob.Jar.Cookies(tsURL) {
		if c.Name == "user" {
			session = c.Value
		}
	}
	if session == "" {
		t.Fatal("no session cookie after login")
	}
	withCookies(t, ts.URL+"/tasks", "user="+session+"; tenant=globex", http.StatusNotFound)

	// An unsigned session cookie never authenticates at all: the username
	// is not mintable by the client.
	withCookies(t, ts.URL+"/tasks", "user=bob; tenant=acme", http.StatusUnauthorized)
}

func TestCrossTenantCompleteIsNotFound(t *testing.T) {
	ts, _ := newTestServer(t)

	alice, carol := client(t), client(t)
	login(t, alice, ts, "alice", "acme")
	login(t, carol, ts, "carol", "globex")

	var task Task
	postJSON(t, alice, ts.URL+"/tasks", map[string]string{"title": "acme secret"}, http.StatusCreated, &task)

	// Carol tries to complete acme's task: RLS makes it indistinguishable
	// from a task that does not exist.
	post(t, carol, fmt.Sprintf("%s/tasks/%d/done", ts.URL, task.ID), http.StatusNotFound)

	var tasks []Task
	getJSON(t, alice, ts.URL+"/tasks", http.StatusOK, &tasks)
	if len(tasks) != 1 || tasks[0].Done {
		t.Fatalf("acme's task was altered cross-tenant: %+v", tasks)
	}

	// The owner completes it without trouble.
	post(t, alice, fmt.Sprintf("%s/tasks/%d/done", ts.URL, task.ID), http.StatusNoContent)
}

func TestStatsAndReminders(t *testing.T) {
	ts, _ := newTestServer(t)

	alice, carol := client(t), client(t)
	login(t, alice, ts, "alice", "acme")
	login(t, carol, ts, "carol", "globex")

	var acmeTask Task
	postJSON(t, alice, ts.URL+"/tasks", map[string]string{"title": "one"}, http.StatusCreated, &acmeTask)
	postJSON(t, alice, ts.URL+"/tasks", map[string]string{"title": "two"}, http.StatusCreated, nil)
	post(t, alice, fmt.Sprintf("%s/tasks/%d/done", ts.URL, acmeTask.ID), http.StatusNoContent)
	postJSON(t, carol, ts.URL+"/tasks", map[string]string{"title": "globex one"}, http.StatusCreated, nil)

	// The central routes are the operator's; to anyone else they do not
	// exist.
	for _, c := range []*http.Client{alice, carol} {
		getJSON(t, c, ts.URL+"/admin/stats", http.StatusNotFound, nil)
		post(t, c, ts.URL+"/internal/remind", http.StatusNotFound)
	}
	ops := client(t)
	login(t, ops, ts, "ops", "")

	var stats []TenantStats
	getJSON(t, ops, ts.URL+"/admin/stats", http.StatusOK, &stats)
	if len(stats) != 2 {
		t.Fatalf("stats = %+v, want both tenants", stats)
	}
	if stats[0].Tenant != "acme" || stats[0].Open != 1 || stats[0].Done != 1 {
		t.Fatalf("acme stats = %+v, want open=1 done=1", stats[0])
	}
	if stats[1].Tenant != "globex" || stats[1].Open != 1 {
		t.Fatalf("globex stats = %+v, want open=1", stats[1])
	}

	var open map[string]int64
	do(t, ops, http.MethodPost, ts.URL+"/internal/remind", nil, http.StatusOK, &open)
	if open["acme"] != 1 || open["globex"] != 1 {
		t.Fatalf("reminders = %v, want one open task per tenant", open)
	}
}

// TestStartupCheckPassesOnTheExample: the schema the example ships — the
// shared control plane and the protected tasks table, with a task in it
// — passes the check main runs at startup. The same check reports a
// table no call names, where Verify(ctx, "tasks") passes, and refuses
// once the deny for the bare login is dropped.
func TestStartupCheckPassesOnTheExample(t *testing.T) {
	h := newHarness(t)
	if err := migrate(t.Context(), h.Super, tenancytest.Login); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := seedIfEmpty(t.Context(), h.Super); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// A task, so the end-to-end probes have a row to measure.
	store := &TaskStore{db: h.DB}
	if err := h.Tx(tenancy.WithTenant(t.Context(), "acme"), func(tx tenancy.Tx) error {
		_, err := store.Create(t.Context(), tx, "one")
		return err
	}); err != nil {
		t.Fatalf("create a task as acme: %v", err)
	}

	if err := verifyAtStartup(t.Context(), h.DB); err != nil {
		t.Fatalf("the startup check on the example schema: %v", err)
	}

	// A table no call names — a later migration that forgot the policies.
	// Only the catalog-wide check sees it; Verify(ctx, "tasks") does not.
	// The central role is given its SELECT, or the row count could not
	// run.
	if _, err := h.Super.Exec(t.Context(), `CREATE TABLE audit_log (
		id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		tenant_id text NOT NULL,
		note text NOT NULL
	)`); err != nil {
		t.Fatalf("create an unprotected table: %v", err)
	}
	if _, err := h.Super.Exec(t.Context(), `GRANT SELECT ON audit_log TO tenant_admin`); err != nil {
		t.Fatalf("grant the central role its read: %v", err)
	}
	if err := verifyAtStartup(t.Context(), h.DB); err == nil || !strings.Contains(err.Error(), `row level security is not enabled on table "public.audit_log"`) {
		t.Fatalf("the startup check must report the table nobody named, got %v", err)
	}
	if _, err := h.Super.Exec(t.Context(), `DROP TABLE audit_log`); err != nil {
		t.Fatalf("drop the unprotected table: %v", err)
	}
	if err := verifyAtStartup(t.Context(), h.DB); err != nil {
		t.Fatalf("the startup check once the table is gone: %v", err)
	}

	// The fault: without the restrictive policy, a query that skips the
	// role switch reads every tenant's tasks.
	if _, err := h.Super.Exec(t.Context(), `DROP POLICY bare_login_deny ON tasks`); err != nil {
		t.Fatalf("drop the deny: %v", err)
	}
	if err := verifyAtStartup(t.Context(), h.DB); err == nil || !strings.Contains(err.Error(), "bare_login_deny") {
		t.Fatalf("the startup check must report the missing deny with its fix, got %v", err)
	}
}

// asTenant runs a statement inside one tenant's transaction, through the
// package, and returns the server's refusal if there was one: its SQLSTATE
// and message, so that a test can tell a constraint from a privilege.
func asTenant(t *testing.T, h *tenancytest.DB, tenant string, sql string, args ...any) error {
	t.Helper()
	err := h.Tx(tenancy.WithTenant(t.Context(), tenancy.TenantID(tenant)), func(tx tenancy.Tx) error {
		_, err := tx.Exec(t.Context(), sql, args...)
		return err
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return fmt.Errorf("%s: %s", pgErr.Code, pgErr.Message)
	}
	return err
}

// execTenant runs a statement inside one tenant's transaction, and fails
// the test unless it goes through.
func execTenant(t *testing.T, h *tenancytest.DB, tenant string, sql string, args ...any) {
	t.Helper()
	if err := asTenant(t, h, tenant, sql, args...); err != nil {
		t.Fatalf("as tenant %q, %.60q...: %v", tenant, sql, err)
	}
}

// seenAs is what one text-valued query returns inside one tenant's
// transaction.
func seenAs(t *testing.T, h *tenancytest.DB, tenant string, sql string, args ...any) string {
	t.Helper()
	var got string
	if err := h.Tx(tenancy.WithTenant(t.Context(), tenancy.TenantID(tenant)), func(tx tenancy.Tx) error {
		return tx.QueryRow(t.Context(), sql, args...).Scan(&got)
	}); err != nil {
		t.Fatalf("as tenant %q, %.60q...: %v", tenant, sql, err)
	}
	return got
}

// central is what one text-valued query returns under the central role,
// which sees every tenant's rows.
func central(t *testing.T, h *tenancytest.DB, sql string, args ...any) string {
	t.Helper()
	var got string
	if err := h.Central(t.Context(), func(tx pgx.Tx) error {
		return tx.QueryRow(t.Context(), sql, args...).Scan(&got)
	}); err != nil {
		t.Fatalf("under the central role, %.60q...: %v", sql, err)
	}
	return got
}

// super runs a statement as the owner of the schema.
func super(t *testing.T, h *tenancytest.DB, sql string) {
	t.Helper()
	if _, err := h.Super.Exec(t.Context(), sql); err != nil {
		t.Fatalf("as the owner of the schema, %.60q...: %v", sql, err)
	}
}

// fillTenantTables gives every tenant table rows for acme and for globex,
// the events in each of the three partitions, so that the checks which
// need a row to measure have one. Acme's second task is done, which
// leaves the view a row to leave out. It returns the two open tasks.
func fillTenantTables(t *testing.T, h *tenancytest.DB) (acme, globex int64) {
	t.Helper()
	store := &TaskStore{db: h.DB}
	create := func(tenant, title string) int64 {
		var id int64
		if err := h.Tx(tenancy.WithTenant(t.Context(), tenancy.TenantID(tenant)), func(tx tenancy.Tx) error {
			task, err := store.Create(t.Context(), tx, title)
			id = task.ID
			return err
		}); err != nil {
			t.Fatalf("create %q as %q: %v", title, tenant, err)
		}
		return id
	}
	acme, globex = create("acme", "acme open"), create("globex", "globex open")
	execTenant(t, h, "acme", `UPDATE tasks SET done = true WHERE id = $1`, create("acme", "acme done"))

	for _, c := range []struct {
		tenant string
		task   int64
	}{{"acme", acme}, {"globex", globex}} {
		execTenant(t, h, c.tenant, `INSERT INTO task_comments (tenant_id, task_id, body) VALUES ($1, $2, 'first')`, c.tenant, c.task)
	}
	// A date per partition, given outright: which partition an event
	// lands in must not depend on when the test runs.
	for _, e := range []struct {
		tenant string
		task   int64
		at     string
	}{
		{"acme", acme, "2026-06-15"}, {"globex", globex, "2026-06-15"},
		{"acme", acme, "2027-06-15"}, {"globex", globex, "2027-06-15"},
		{"acme", acme, "2028-06-15"}, {"globex", globex, "2028-06-15"},
	} {
		execTenant(t, h, e.tenant, `INSERT INTO task_events (tenant_id, task_id, kind, at) VALUES ($1, $2, 'created', $3::timestamptz)`, e.tenant, e.task, e.at)
	}
	return acme, globex
}

// listFindings is what a report found, one finding per line, for a
// message that says which one is missing.
func listFindings(findings []tenancy.Finding) string {
	lines := make([]string, len(findings))
	for i, f := range findings {
		lines[i] = fmt.Sprintf("%s %s %s %s", f.Outcome, f.Check, f.Object, f.Role)
	}
	return strings.Join(lines, "\n")
}

// TestStartupCheckOnTheNewShapes: with a row to measure in every tenant
// table, the startup check passes, and the checks that only the new
// shapes give it to run are in its report: the view's, each partition's,
// and the probes on the new tables. A shape broken is named.
func TestStartupCheckOnTheNewShapes(t *testing.T) {
	h := newHarness(t)
	if err := migrate(t.Context(), h.Super, tenancytest.Login); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := seedIfEmpty(t.Context(), h.Super); err != nil {
		t.Fatalf("seed: %v", err)
	}
	fillTenantTables(t, h)

	// With rows present, the migration runs again unhindered: the
	// example restarts freely on the database an earlier boot left.
	if err := migrate(t.Context(), h.Super, tenancytest.Login); err != nil {
		t.Fatalf("migrate again over the database the first run left: %v", err)
	}

	if err := verifyAtStartup(t.Context(), h.DB); err != nil {
		t.Fatalf("the startup check on the example schema, with rows in every tenant table: %v", err)
	}

	report, err := h.DB.VerifyAllWithReport(t.Context(), startupCheck)
	if err != nil || report == nil {
		t.Fatalf("the report of the startup check: %v", err)
	}
	for _, want := range []tenancy.Finding{
		{Check: tenancy.CheckViewInvoker, Object: "public.open_tasks", Role: tenancy.RoleTenant, Outcome: tenancy.OutcomePass},
		{Check: tenancy.CheckRLSEnabled, Object: "public.task_events_2026", Outcome: tenancy.OutcomePass},
		{Check: tenancy.CheckRLSForced, Object: "public.task_events_2026", Outcome: tenancy.OutcomePass},
		{Check: tenancy.CheckRLSEnabled, Object: "public.task_events_2027", Outcome: tenancy.OutcomePass},
		{Check: tenancy.CheckRLSForced, Object: "public.task_events_2027", Outcome: tenancy.OutcomePass},
		{Check: tenancy.CheckRLSEnabled, Object: "public.task_events_later", Outcome: tenancy.OutcomePass},
		{Check: tenancy.CheckRLSForced, Object: "public.task_events_later", Outcome: tenancy.OutcomePass},
		{Check: tenancy.CheckProbeExisting, Object: "public.task_events", Role: tenancy.RoleTenant, Outcome: tenancy.OutcomePass},
		{Check: tenancy.CheckProbeUnknown, Object: "public.task_events", Role: tenancy.RoleTenant, Outcome: tenancy.OutcomePass},
		{Check: tenancy.CheckProbeExisting, Object: "public.task_comments", Role: tenancy.RoleTenant, Outcome: tenancy.OutcomePass},
		{Check: tenancy.CheckProbeUnknown, Object: "public.task_comments", Role: tenancy.RoleTenant, Outcome: tenancy.OutcomePass},
	} {
		if !slices.Contains(report.Findings, want) {
			t.Fatalf("the report does not hold %s on %s as a pass, so the shape gave the check nothing to run. It holds:\n%s",
				want.Check, want.Object, listFindings(report.Findings))
		}
	}

	for _, tc := range []struct {
		name    string
		breaks  string
		undo    string
		finding string
	}{
		{
			"a view that runs as its owner",
			`ALTER VIEW open_tasks SET (security_invoker = false)`,
			`ALTER VIEW open_tasks SET (security_invoker = true)`,
			`view "public.open_tasks" is readable by the tenant role`,
		},
		{
			"a partition without FORCE",
			`ALTER TABLE task_events_2027 NO FORCE ROW LEVEL SECURITY`,
			`ALTER TABLE task_events_2027 FORCE ROW LEVEL SECURITY`,
			`row level security is not forced on partition "public.task_events_2027"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			super(t, h, tc.breaks)
			defer super(t, h, tc.undo)

			err := verifyAtStartup(t.Context(), h.DB)
			if err == nil || !strings.Contains(err.Error(), tc.finding) {
				t.Fatalf("the startup check must report %q, got %v", tc.finding, err)
			}
		})
	}
	if err := verifyAtStartup(t.Context(), h.DB); err != nil {
		t.Fatalf("the startup check with every shape as the migration made it: %v", err)
	}
}

// TestNewShapesKeepTenantsApart: as the migration makes them, the view,
// the partitioned table and the composite key each keep a tenant to its
// own rows.
func TestNewShapesKeepTenantsApart(t *testing.T) {
	h := newHarness(t)
	if err := migrate(t.Context(), h.Super, tenancytest.Login); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := seedIfEmpty(t.Context(), h.Super); err != nil {
		t.Fatalf("seed: %v", err)
	}
	acmeTask, globexTask := fillTenantTables(t, h)

	// The view runs as its reader: each tenant sees its own open tasks,
	// and acme's done task is left out.
	titles := `SELECT string_agg(title, ', ' ORDER BY id) FROM open_tasks`
	if got := seenAs(t, h, "acme", titles); got != "acme open" {
		t.Fatalf("acme's open tasks through the view: %q, want only its own", got)
	}
	if got := seenAs(t, h, "globex", titles); got != "globex open" {
		t.Fatalf("globex's open tasks through the view: %q, want only its own", got)
	}

	// Through the table, an event is the tenant's own, whichever
	// partition holds it.
	years := `SELECT string_agg(extract(year from at)::text, ',' ORDER BY at) FROM task_events`
	if got := seenAs(t, h, "acme", years); got != "2026,2027,2028" {
		t.Fatalf("acme's events through the table: %q, want one a year and none of globex's", got)
	}

	// A partition by name. No grant reaches it, so the tenant role cannot
	// read one at all. Granted, it would still answer with nothing: it
	// has the flags and none of the table's policies. Acme holds an event
	// in this partition.
	if err := asTenant(t, h, "acme", `SELECT count(*) FROM task_events_2026`); err == nil || !strings.HasPrefix(err.Error(), "42501") {
		t.Fatalf("acme reading a partition by name: got %v, want the server to refuse it with 42501", err)
	}
	super(t, h, `GRANT SELECT ON task_events_2026 TO tenant_app`)
	if got := seenAs(t, h, "acme", `SELECT count(*)::text FROM task_events_2026`); got != "0" {
		t.Fatalf("acme reading a partition by name once it is granted: %s events, want 0", got)
	}

	// The composite key: globex cannot hang a comment off acme's task.
	// The server refuses it as it refuses an id that is no task at all,
	// so acme's task ids stay indistinguishable from nonexistent ones.
	comment := `INSERT INTO task_comments (tenant_id, task_id, body) VALUES ($1, $2, 'a comment')`
	if err := asTenant(t, h, "globex", comment, "globex", acmeTask); err == nil || !strings.HasPrefix(err.Error(), "23503") {
		t.Fatalf("globex hanging a comment off acme's task: got %v, want the server to refuse it with 23503", err)
	}
	if err := asTenant(t, h, "globex", comment, "globex", 999999); err == nil || !strings.HasPrefix(err.Error(), "23503") {
		t.Fatalf("globex commenting on an id that is no task: got %v, want the server to refuse it with 23503", err)
	}
	execTenant(t, h, "globex", comment, "globex", globexTask)

	// The cascade stays inside the tenant: acme deletes its open task,
	// the comment on it goes with it, and globex's comments stay.
	globexBefore := central(t, h, `SELECT count(*)::text FROM task_comments WHERE tenant_id = 'globex'`)
	execTenant(t, h, "acme", `DELETE FROM tasks WHERE id = $1`, acmeTask)
	if got := central(t, h, `SELECT count(*)::text FROM task_comments WHERE tenant_id = 'acme'`); got != "0" {
		t.Fatalf("acme's comments after it deleted its task: %s, want 0: the cascade takes them", got)
	}
	if got := central(t, h, `SELECT count(*)::text FROM task_comments WHERE tenant_id = 'globex'`); got != globexBefore {
		t.Fatalf("globex's comments after acme's delete: %s, want the %s it had: the delete reached another tenant", got, globexBefore)
	}
}

func TestStoreRollbackBubble(t *testing.T) {
	h := newHarness(t)
	if err := migrate(t.Context(), h.Super, tenancytest.Login); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := seedIfEmpty(t.Context(), h.Super); err != nil {
		t.Fatalf("seed: %v", err)
	}
	store := &TaskStore{db: h.DB}

	// Inside the bubble the store works unchanged, against real RLS.
	t.Run("bubble", func(t *testing.T) {
		db := h.Rollback(t)
		ctx := context.Background()

		err := db.Tx(tenancy.WithTenant(ctx, "acme"), func(tx tenancy.Tx) error {
			_, err := store.Create(ctx, tx, "bubble task")
			return err
		})
		if err != nil {
			t.Fatalf("create in the bubble: %v", err)
		}

		var tasks []Task
		err = db.Tx(tenancy.WithTenant(ctx, "acme"), func(tx tenancy.Tx) error {
			var err error
			tasks, err = store.List(ctx, tx)
			return err
		})
		if err != nil || len(tasks) != 1 {
			t.Fatalf("list in the bubble: %d tasks (err %v), want 1", len(tasks), err)
		}
	})

	// The bubble rolled back with the subtest: nothing persisted.
	var n int64
	err := h.Central(context.Background(), func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT count(*) FROM tasks`).Scan(&n)
	})
	if err != nil || n != 0 {
		t.Fatalf("%d tasks persisted after the bubble (err %v), want 0", n, err)
	}
}

// TestMembershipChangesAreLive proves the control plane drives everything:
// a user's tenant access comes from the members table, read through
// Central, so an invite takes effect on the very next request — no cache,
// no restart.
func TestMembershipChangesAreLive(t *testing.T) {
	ts, h := newTestServer(t)

	carol := client(t)
	login(t, carol, ts, "carol", "")

	var me struct {
		Tenants []Tenant `json:"tenants"`
	}
	getJSON(t, carol, ts.URL+"/me", http.StatusOK, &me)
	if len(me.Tenants) != 1 || me.Tenants[0].ID != "globex" {
		t.Fatalf("carol's tenants = %+v, want only globex", me.Tenants)
	}
	post(t, carol, ts.URL+"/tenants/select?tenant=acme", http.StatusNotFound)

	// The invite: one central write by the control plane.
	if _, err := h.Super.Exec(t.Context(),
		`INSERT INTO members (tenant_id, user_id) VALUES ('acme', 'carol') ON CONFLICT DO NOTHING`); err != nil {
		t.Fatalf("invite: %v", err)
	}

	getJSON(t, carol, ts.URL+"/me", http.StatusOK, &me)
	if len(me.Tenants) != 2 {
		t.Fatalf("carol's tenants after the invite = %+v, want acme and globex", me.Tenants)
	}
	post(t, carol, ts.URL+"/tenants/select?tenant=acme", http.StatusOK)
	var tasks []Task
	getJSON(t, carol, ts.URL+"/tasks", http.StatusOK, &tasks)
	if len(tasks) != 0 {
		t.Fatalf("carol sees %d of acme's tasks, want 0 (a new member starts with an empty view)", len(tasks))
	}
}

// TestUserWithNoTenants covers the empty-picker edge: sign-in succeeds,
// the picker lists nothing, and every tenant-scoped route stays closed.
func TestUserWithNoTenants(t *testing.T) {
	ts, _ := newTestServer(t)

	dave := client(t)
	login(t, dave, ts, "dave", "")

	var me struct {
		Tenants []Tenant `json:"tenants"`
	}
	getJSON(t, dave, ts.URL+"/me", http.StatusOK, &me)
	if len(me.Tenants) != 0 {
		t.Fatalf("dave's tenants = %+v, want none", me.Tenants)
	}
	post(t, dave, ts.URL+"/tenants/select?tenant=acme", http.StatusNotFound)
	getJSON(t, dave, ts.URL+"/tasks", http.StatusNotFound, nil)
}

// newHarness is tenancytest.New for this example, whose schema creates a
// security_invoker view: an option PostgreSQL 15 introduced. On an older
// server the test is skipped with that reason, rather than failing in the
// migration.
func newHarness(t *testing.T) *tenancytest.DB {
	t.Helper()
	h := tenancytest.New(t)
	var version int
	if err := h.Super.QueryRow(t.Context(), `SELECT current_setting('server_version_num')::int`).Scan(&version); err != nil {
		t.Fatalf("read the server version: %v", err)
	}
	if version < 150000 {
		t.Skipf("the example's schema needs PostgreSQL 15 or newer (security_invoker); the server is %d", version)
	}
	return h
}

// TestMigrationRunsAgain: the migration and the seed run again on a
// database that has them, as at every start; the seed leaves a database
// with tenants alone, so a member an operator removed stays removed.
func TestMigrationRunsAgain(t *testing.T) {
	_, h := newTestServer(t)
	super(t, h, `DELETE FROM members WHERE user_id = 'bob'`)
	if err := migrate(t.Context(), h.Super, tenancytest.Login); err != nil {
		t.Fatalf("migrate again: %v", err)
	}
	if err := seedIfEmpty(t.Context(), h.Super); err != nil {
		t.Fatalf("seed again: %v", err)
	}
	if got := central(t, h, `SELECT count(*)::text FROM members WHERE user_id = 'bob'`); got != "0" {
		t.Fatalf("bob has %s memberships after the seed ran again, want 0", got)
	}
}
