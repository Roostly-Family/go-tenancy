package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Roostly-Family/go-tenancy"
	"github.com/Roostly-Family/go-tenancy/tenancytest"
)

func newTestServer(t *testing.T) *httptest.Server {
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
	return ts
}

func client(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Jar: jar}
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

func login(t *testing.T, c *http.Client, ts *httptest.Server, user, tenant string) {
	t.Helper()
	if resp := post(t, c, ts.URL+"/login?user="+user); resp.StatusCode != http.StatusOK {
		t.Fatalf("login %s: status %d", user, resp.StatusCode)
	}
	if tenant != "" {
		resp := post(t, c, ts.URL+"/tenants/select?tenant="+tenant)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("select %s for %s: status %d", tenant, user, resp.StatusCode)
		}
	}
}

func TestPickerFlowAndIsolation(t *testing.T) {
	ts := newTestServer(t)

	// Login: alice sees exactly the two tenants she belongs to.
	alice := client(t)
	resp := post(t, alice, ts.URL+"/login?user=alice")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login: status %d", resp.StatusCode)
	}
	var loginBody struct {
		Tenants []Tenant `json:"tenants"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&loginBody); err != nil {
		t.Fatalf("login: decode: %v", err)
	}
	if len(loginBody.Tenants) != 2 || loginBody.Tenants[0].ID != "acme" || loginBody.Tenants[1].ID != "globex" {
		t.Fatalf("alice's tenants = %+v, want acme and globex", loginBody.Tenants)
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

	// A forged tenant cookie does not bypass the membership check: the
	// middleware validates before the tenant reaches the database.
	forged, err := http.NewRequest("GET", ts.URL+"/tasks", nil)
	if err != nil {
		t.Fatal(err)
	}
	forged.Header.Set("Cookie", "user=bob; tenant=globex")
	resp, err = http.DefaultClient.Do(forged)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("forged tenant cookie: status %d, want the uniform 404", resp.StatusCode)
	}
}

func TestCrossTenantCompleteIsNotFound(t *testing.T) {
	ts := newTestServer(t)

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
	ts := newTestServer(t)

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
