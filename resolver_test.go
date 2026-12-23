package tenancy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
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

func TestQueryParamResolver(t *testing.T) {
	tests := []struct {
		name string
		url  string
		want TenantID
	}{
		{"present", "/widgets?tenant=acme", "acme"},
		{"absent", "/widgets?other=1", ""},
		{"empty", "/widgets?tenant=", ""},
		{"repeated first wins", "/widgets?tenant=acme&tenant=evil", "acme"},
		{"url encoded", "/widgets?tenant=acme%2Dcorp", "acme-corp"},
		{"plus decodes to space", "/widgets?tenant=a+b", "a b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id, err := QueryParam("tenant").ResolveTenant(httptest.NewRequest("GET", tt.url, nil))
			if err != nil || id != tt.want {
				t.Fatalf("%s: got (%q, %v), want (%q, nil)", tt.url, id, err, tt.want)
			}
		})
	}

	malformed := []struct {
		name string
		url  string
	}{
		{"bad escape in unrelated param", "/?tenant=acme&page=%zz"},
		{"bad escape in first value", "/?tenant=%zz&tenant=acme"},
		{"bad escape in tenant", "/?tenant=%E0%A4%A"},
		{"semicolon separator", "/?tenant=acme;other=1"},
	}
	for _, tt := range malformed {
		t.Run(tt.name, func(t *testing.T) {
			id, err := QueryParam("tenant").ResolveTenant(httptest.NewRequest("GET", tt.url, nil))
			if err != nil || id != "" {
				t.Fatalf("%s: got (%q, %v), want a decline: (\"\", nil)", tt.url, id, err)
			}
		})
	}
}

func TestResolversDeclareWhatTheyRead(t *testing.T) {
	allow := func(context.Context, TenantID) error { return nil }

	declares := []struct {
		name string
		res  Resolver
		want []string
	}{
		{"Header", Header("X-Tenant-ID"), []string{"X-Tenant-ID"}},
		{"Cookie", Cookie("tenant"), []string{"Cookie"}},
		{"Validating over Header", Validating(Header("X-Tenant-ID"), allow), []string{"X-Tenant-ID"}},
		{"Validating over Cookie", Validating(Cookie("tenant"), allow), []string{"Cookie"}},
	}
	for _, tt := range declares {
		v, ok := tt.res.(Varyer)
		if !ok {
			t.Fatalf("%s does not implement Varyer", tt.name)
		}
		if got := v.Vary(); !slices.Equal(got, tt.want) {
			t.Fatalf("%s.Vary() = %v, want %v", tt.name, got, tt.want)
		}
		// Returned slice must be defensive so callers cannot mutate the resolver.
		s := v.Vary()
		s[0] = "Mutated"
		if got := v.Vary(); !slices.Equal(got, tt.want) {
			t.Fatalf("%s.Vary() mutated to %v, want %v", tt.name, got, tt.want)
		}
	}

	bare := ResolverFunc(func(r *http.Request) (TenantID, error) {
		return TenantID(r.Header.Get("X-Tenant-ID")), nil
	})
	declaresNothing := []struct {
		name string
		res  Resolver
	}{
		{"Subdomain", Subdomain("example.com")},
		{"PathParam", PathParam("tenant")},
		{"QueryParam", QueryParam("tenant")},
		{"Validating over Subdomain", Validating(Subdomain("example.com"), allow)},
		{"Validating over QueryParam", Validating(QueryParam("tenant"), allow)},
		{"a ResolverFunc", bare},
	}
	for _, tt := range declaresNothing {
		if v, ok := tt.res.(Varyer); ok && len(v.Vary()) != 0 {
			t.Fatalf("%s declared Vary %v, want none", tt.name, v.Vary())
		}
	}
}
