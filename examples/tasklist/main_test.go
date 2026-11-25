package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Roostly-Family/go-tenancy"
	"github.com/Roostly-Family/go-tenancy/tenancytest"
)

func newTestServer(t *testing.T) (*httptest.Server, *tenancytest.DB) {
	t.Helper()
	h := tenancytest.New(t)
	if err := migrate(t.Context(), h.Super); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := seedIfEmpty(t.Context(), h.Super); err != nil {
		t.Fatalf("seed: %v", err)
	}
	ts := httptest.NewServer(newServer(h.DB).routes())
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
	resp, err := c.Get(ts.URL + "/sso/login?hint=" + user)
	if err != nil {
		t.Fatalf("sso login %s: %v", user, err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sso login %s: landed with status %d (want /me, 200)", user, resp.StatusCode)
	}
	if tenant != "" {
		resp := post(t, c, ts.URL+"/tenants/select?tenant="+tenant)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("select %s for %s: status %d", tenant, user, resp.StatusCode)
		}
	}
}

func post(t *testing.T, c *http.Client, url string) *http.Response {
	t.Helper()
	resp, err := c.Post(url, "", nil)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	return resp
}

func postJSON(t *testing.T, c *http.Client, url string, body any) *http.Response {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	return resp
}

func getJSON(t *testing.T, c *http.Client, url string, into any) *http.Response {
	t.Helper()
	resp, err := c.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(into); err != nil {
			t.Fatalf("GET %s: decode: %v", url, err)
		}
	}
	return resp
}

func TestPickerFlowAndIsolation(t *testing.T) {
	ts, _ := newTestServer(t)

	// The SSO handshake ends on /me: alice, signed in through the fake
	// IdP, sees exactly the two tenants she belongs to.
	alice := client(t)
	resp, err := alice.Get(ts.URL + "/sso/login?hint=alice")
	if err != nil {
		t.Fatalf("sso login: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sso login: landed with status %d (want /me, 200)", resp.StatusCode)
	}
	var me struct {
		User    string   `json:"user"`
		Tenants []Tenant `json:"tenants"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&me); err != nil {
		t.Fatalf("decode /me: %v", err)
	}
	if me.User != "alice" || len(me.Tenants) != 2 || me.Tenants[0].ID != "acme" || me.Tenants[1].ID != "globex" {
		t.Fatalf("alice's /me = %+v, want acme and globex", me)
	}

	// Pick acme and create a task.
	post(t, alice, ts.URL+"/tenants/select?tenant=acme")
	var task Task
	resp = postJSON(t, alice, ts.URL+"/tasks", map[string]string{"title": "write the docs"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: status %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(&task); err != nil {
		t.Fatal(err)
	}
	if task.Tenant != "acme" || task.Title != "write the docs" || task.Done {
		t.Fatalf("created task = %+v", task)
	}

	// Switch to globex: acme's task is invisible there, and a new task
	// lands in globex.
	post(t, alice, ts.URL+"/tenants/select?tenant=globex")
	var tasks []Task
	getJSON(t, alice, ts.URL+"/tasks", &tasks)
	if len(tasks) != 0 {
		t.Fatalf("globex shows %d of acme's tasks: %+v", len(tasks), tasks)
	}
	postJSON(t, alice, ts.URL+"/tasks", map[string]string{"title": "ship the demo"})
	getJSON(t, alice, ts.URL+"/tasks", &tasks)
	if len(tasks) != 1 || tasks[0].Title != "ship the demo" || tasks[0].Tenant != "globex" {
		t.Fatalf("globex's tasks = %+v, want only its own", tasks)
	}

	// Back on acme: still exactly acme's task.
	post(t, alice, ts.URL+"/tenants/select?tenant=acme")
	getJSON(t, alice, ts.URL+"/tasks", &tasks)
	if len(tasks) != 1 || tasks[0].Title != "write the docs" {
		t.Fatalf("acme's tasks = %+v, want only its own after switching back", tasks)
	}

	// Bob is a member of acme only: globex answers 404 everywhere.
	bob := client(t)
	login(t, bob, ts, "bob", "")
	if resp := post(t, bob, ts.URL+"/tenants/select?tenant=globex"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("bob selecting globex: status %d, want 404", resp.StatusCode)
	}
	login(t, bob, ts, "bob", "acme")
	getJSON(t, bob, ts.URL+"/tasks", &tasks)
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
	forged, err := http.NewRequest("GET", ts.URL+"/tasks", nil)
	if err != nil {
		t.Fatal(err)
	}
	forged.Header.Set("Cookie", "user="+session+"; tenant=globex")
	resp, err = http.DefaultClient.Do(forged)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("forged tenant cookie with a valid session: status %d, want the uniform 404", resp.StatusCode)
	}

	// An unsigned session cookie never authenticates at all: the username
	// is not mintable by the client.
	forged, err = http.NewRequest("GET", ts.URL+"/tasks", nil)
	if err != nil {
		t.Fatal(err)
	}
	forged.Header.Set("Cookie", "user=bob; tenant=acme")
	resp, err = http.DefaultClient.Do(forged)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unsigned session cookie: status %d, want 401", resp.StatusCode)
	}
}

func TestCrossTenantCompleteIsNotFound(t *testing.T) {
	ts, _ := newTestServer(t)

	alice, carol := client(t), client(t)
	login(t, alice, ts, "alice", "acme")
	login(t, carol, ts, "carol", "globex")

	var task Task
	resp := postJSON(t, alice, ts.URL+"/tasks", map[string]string{"title": "acme secret"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: status %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(&task); err != nil {
		t.Fatal(err)
	}

	// Carol tries to complete acme's task: RLS makes it indistinguishable
	// from a task that does not exist.
	if resp := post(t, carol, fmt.Sprintf("%s/tasks/%d/done", ts.URL, task.ID)); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-tenant complete: status %d, want 404", resp.StatusCode)
	}

	var tasks []Task
	getJSON(t, alice, ts.URL+"/tasks", &tasks)
	if len(tasks) != 1 || tasks[0].Done {
		t.Fatalf("acme's task was altered cross-tenant: %+v", tasks)
	}

	// The owner completes it without trouble.
	if resp := post(t, alice, fmt.Sprintf("%s/tasks/%d/done", ts.URL, task.ID)); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("owner complete: status %d, want 204", resp.StatusCode)
	}
}

func TestStatsAndReminders(t *testing.T) {
	ts, _ := newTestServer(t)

	alice, carol := client(t), client(t)
	login(t, alice, ts, "alice", "acme")
	login(t, carol, ts, "carol", "globex")

	var acmeTask Task
	resp := postJSON(t, alice, ts.URL+"/tasks", map[string]string{"title": "one"})
	if err := json.NewDecoder(resp.Body).Decode(&acmeTask); err != nil {
		t.Fatal(err)
	}
	postJSON(t, alice, ts.URL+"/tasks", map[string]string{"title": "two"})
	post(t, alice, fmt.Sprintf("%s/tasks/%d/done", ts.URL, acmeTask.ID))
	postJSON(t, carol, ts.URL+"/tasks", map[string]string{"title": "globex one"})

	var stats []TenantStats
	getJSON(t, alice, ts.URL+"/admin/stats", &stats)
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
	resp = post(t, alice, ts.URL+"/internal/remind")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("remind: status %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(&open); err != nil {
		t.Fatal(err)
	}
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
	h := tenancytest.New(t)
	if err := migrate(t.Context(), h.Super); err != nil {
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

func TestStoreRollbackBubble(t *testing.T) {
	h := tenancytest.New(t)
	if err := migrate(t.Context(), h.Super); err != nil {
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
	getJSON(t, carol, ts.URL+"/me", &me)
	if len(me.Tenants) != 1 || me.Tenants[0].ID != "globex" {
		t.Fatalf("carol's tenants = %+v, want only globex", me.Tenants)
	}
	if resp := post(t, carol, ts.URL+"/tenants/select?tenant=acme"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("carol selecting acme before the invite: status %d, want 404", resp.StatusCode)
	}

	// The invite: one central write by the control plane.
	if _, err := h.Super.Exec(t.Context(),
		`INSERT INTO members (tenant_id, user_id) VALUES ('acme', 'carol') ON CONFLICT DO NOTHING`); err != nil {
		t.Fatalf("invite: %v", err)
	}

	getJSON(t, carol, ts.URL+"/me", &me)
	if len(me.Tenants) != 2 {
		t.Fatalf("carol's tenants after the invite = %+v, want acme and globex", me.Tenants)
	}
	if resp := post(t, carol, ts.URL+"/tenants/select?tenant=acme"); resp.StatusCode != http.StatusOK {
		t.Fatalf("carol selecting acme after the invite: status %d, want 200", resp.StatusCode)
	}
	var tasks []Task
	getJSON(t, carol, ts.URL+"/tasks", &tasks)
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
	getJSON(t, dave, ts.URL+"/me", &me)
	if len(me.Tenants) != 0 {
		t.Fatalf("dave's tenants = %+v, want none", me.Tenants)
	}
	if resp := post(t, dave, ts.URL+"/tenants/select?tenant=acme"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("dave selecting any tenant: status %d, want 404", resp.StatusCode)
	}
	resp := getJSON(t, dave, ts.URL+"/tasks", &[]Task{})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("dave on tenant routes without a tenant: status %d, want 404", resp.StatusCode)
	}
}
