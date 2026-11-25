package tenancy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHeaderResolver(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Tenant-ID", "acme")

	if id, err := Header("X-Tenant-ID").ResolveTenant(r); err != nil || id != "acme" {
		t.Fatalf("got (%q, %v), want (acme, nil)", id, err)
	}
	if id, err := Header("X-Tenant-ID").ResolveTenant(httptest.NewRequest("GET", "/", nil)); err != nil || id != "" {
		t.Fatalf("absent header should decline, got (%q, %v)", id, err)
	}
}

func TestCookieResolver(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(&http.Cookie{Name: "tenant", Value: "acme"})

	if id, err := Cookie("tenant").ResolveTenant(r); err != nil || id != "acme" {
		t.Fatalf("got (%q, %v), want (acme, nil)", id, err)
	}
	if id, err := Cookie("tenant").ResolveTenant(httptest.NewRequest("GET", "/", nil)); err != nil || id != "" {
		t.Fatalf("absent cookie should decline, got (%q, %v)", id, err)
	}
}

func TestSubdomainResolver(t *testing.T) {
	tests := []struct {
		host   string
		want   string
		reason string
	}{
		{"acme.example.com", "acme", "one label below the domain"},
		{"acme.example.com:8443", "acme", "port must be stripped"},
		{"ACME.example.com", "acme", "hostnames are case-insensitive"},
		{"acme.EXAMPLE.com", "acme", "the domain must match case-insensitively"},
		{"acme.example.com.", "acme", "a trailing FQDN dot must be tolerated"},
		{"example.com", "", "the bare domain is not a tenant"},
		{"a.b.example.com", "", "deeper hosts decline"},
		{"acme.example.org", "", "a different domain declines"},
		{"localhost", "", "a dotless host is not under the domain"},
		{"localhost:8080", "", "a dotless host with a port is not under the domain"},
		{"[::1]:8080", "", "an IPv6 literal with a port is not under the domain"},
	}
	for _, tt := range tests {
		r := httptest.NewRequest("GET", "/", nil)
		r.Host = tt.host
		id, err := Subdomain("example.com").ResolveTenant(r)
		if err != nil {
			t.Fatalf("%s: unexpected error %v", tt.host, err)
		}
		if string(id) != tt.want {
			t.Fatalf("%s: got %q, want %q (%s)", tt.host, id, tt.want, tt.reason)
		}
	}
}

func TestPathParamResolver(t *testing.T) {
	// PathValue only populates for requests routed by a ServeMux pattern,
	// so exercise it through a real mux.
	got := make(chan TenantID, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /t/{tenant}/widgets", func(w http.ResponseWriter, r *http.Request) {
		id, err := PathParam("tenant").ResolveTenant(r)
		if err != nil {
			t.Errorf("PathParam: %v", err)
		}
		got <- id
	})

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/t/acme/widgets", nil))
	if id := <-got; id != "acme" {
		t.Fatalf("got tenant %q, want acme", id)
	}
	if w.Code != http.StatusOK {
		t.Fatalf("handler status %d, want 200", w.Code)
	}

	// A request the pattern did not match leaves PathValue empty.
	if id, err := PathParam("tenant").ResolveTenant(httptest.NewRequest("GET", "/other", nil)); err != nil || id != "" {
		t.Fatalf("unmatched pattern should decline, got (%q, %v)", id, err)
	}
}

func TestValidating(t *testing.T) {
	var checked []TenantID
	res := Validating(Header("X-Tenant-ID"), func(_ context.Context, id TenantID) error {
		checked = append(checked, id)
		if id == "evil" {
			return errors.New("not a member")
		}
		return nil
	})

	// Accepted candidate.
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Tenant-ID", "acme")
	if id, err := res.ResolveTenant(r); err != nil || id != "acme" {
		t.Fatalf("got (%q, %v), want (acme, nil)", id, err)
	}

	// Rejected candidate: the check's error propagates.
	r = httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Tenant-ID", "evil")
	if _, err := res.ResolveTenant(r); err == nil {
		t.Fatal("a failed membership check must reject the tenant")
	}

	// Declined inner resolver: fn must not run.
	if id, err := res.ResolveTenant(httptest.NewRequest("GET", "/", nil)); err != nil || id != "" {
		t.Fatalf("absent header should decline, got (%q, %v)", id, err)
	}

	if len(checked) != 2 {
		t.Fatalf("membership checks ran %d times (%v), want exactly 2 for non-empty candidates", len(checked), checked)
	}
}
