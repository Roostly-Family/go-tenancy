package tenancy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMiddlewareStoresTenantInContext(t *testing.T) {
	var seen TenantID
	var hasTenant bool
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen, hasTenant = mustTenant(t, r.Context())
		w.WriteHeader(http.StatusOK)
	})

	handler := Middleware(Header("X-Tenant-ID"))(next)

	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Tenant-ID", "acme")
	handler.ServeHTTP(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status %d, want 200", w.Code)
	}
	if !hasTenant || seen != "acme" {
		t.Fatalf("handler saw tenant (%q, %t), want (acme, true)", seen, hasTenant)
	}
}

func TestMiddlewareTriesResolversInOrder(t *testing.T) {
	calls := []string{}
	first := ResolverFunc(func(*http.Request) (TenantID, error) {
		calls = append(calls, "first")
		return "", nil // declines
	})
	second := ResolverFunc(func(*http.Request) (TenantID, error) {
		calls = append(calls, "second")
		return "acme", nil
	})
	third := ResolverFunc(func(*http.Request) (TenantID, error) {
		calls = append(calls, "third")
		return "never", nil
	})

	var seen TenantID
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen, _ = mustTenant(t, r.Context())
	})

	handler := Middleware(first, second, third)(next)
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))

	if seen != "acme" {
		t.Fatalf("handler saw tenant %q, want acme", seen)
	}
	if len(calls) != 2 || calls[0] != "first" || calls[1] != "second" {
		t.Fatalf("resolver calls %v, want [first second]: stop at the first hit", calls)
	}
}

func TestMiddlewareUniform404OnResolverError(t *testing.T) {
	handlerCalled := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handlerCalled = true })
	failing := ResolverFunc(func(*http.Request) (TenantID, error) {
		return "", context.DeadlineExceeded
	})

	w := httptest.NewRecorder()
	Middleware(failing)(next).ServeHTTP(w, httptest.NewRequest("GET", "/", nil))

	if w.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404 on resolver error", w.Code)
	}
	if handlerCalled {
		t.Fatal("handler must not run when resolution fails")
	}
	if w.Body.String() != "not found\n" {
		t.Fatalf("body %q leaks the failure reason, want the same body as any other 404", w.Body.String())
	}
}

func TestMiddleware404WhenNoResolverResolves(t *testing.T) {
	handlerCalled := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handlerCalled = true })

	r := httptest.NewRequest("GET", "/", nil) // no header set
	w := httptest.NewRecorder()
	Middleware(Header("X-Tenant-ID"))(next).ServeHTTP(w, r)

	if w.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404 when no resolver produces a tenant", w.Code)
	}
	if handlerCalled {
		t.Fatal("handler must not run without a tenant")
	}
}

func TestMiddlewareWithValidating(t *testing.T) {
	handlerCalled := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handlerCalled = true })

	res := Validating(Header("X-Tenant-ID"), func(_ context.Context, id TenantID) error {
		if id != "acme" {
			return errors.New("not a member")
		}
		return nil
	})
	handler := Middleware(res)(next)

	// The membership check rejects the tenant: uniform 404, no handler.
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Tenant-ID", "globex")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("rejected tenant: status %d, want 404", w.Code)
	}
	if handlerCalled {
		t.Fatal("handler must not run for a rejected tenant")
	}

	// The membership check passes: the handler sees the tenant.
	r = httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Tenant-ID", "acme")
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("accepted tenant: status %d, want 200", w.Code)
	}
	if !handlerCalled {
		t.Fatal("handler must run for an accepted tenant")
	}
}

func mustTenant(t *testing.T, ctx context.Context) (TenantID, bool) {
	t.Helper()
	id, err := FromContext(ctx)
	return id, err == nil
}
