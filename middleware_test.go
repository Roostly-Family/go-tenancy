package tenancy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5"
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

// TestMiddlewareRefusalAndFailure: a refusal — ErrTenantDenied or
// ErrNoTenant, wrapped or not — is the uniform 404, the same as no tenant
// at all; any other error is a failure, answered with a 500 whose body
// says nothing of it either.
func TestMiddlewareRefusalAndFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code int
		body string
	}{
		{"denied", ErrTenantDenied, http.StatusNotFound, "not found\n"},
		{"denied, wrapped", fmt.Errorf("user u1 in t2: %w", ErrTenantDenied), http.StatusNotFound, "not found\n"},
		{"no tenant", ErrNoTenant, http.StatusNotFound, "not found\n"},
		{"a failure", context.DeadlineExceeded, http.StatusInternalServerError, "internal server error\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handlerCalled := false
			next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { handlerCalled = true })
			failing := ResolverFunc(func(*http.Request) (TenantID, error) { return "", tc.err })
			w := httptest.NewRecorder()
			Middleware(failing)(next).ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
			if w.Code != tc.code || w.Body.String() != tc.body {
				t.Fatalf("status %d body %q, want %d %q", w.Code, w.Body.String(), tc.code, tc.body)
			}
			if handlerCalled {
				t.Fatal("handler must not run when resolution fails")
			}
		})
	}
}

// TestMiddlewareWithOptions: NotFound answers the refusals, OnError the
// failures, with the error.
func TestMiddlewareWithOptions(t *testing.T) {
	var logged error
	opts := MiddlewareOptions{
		NotFound: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }),
		OnError: func(w http.ResponseWriter, _ *http.Request, err error) {
			logged = err
			w.WriteHeader(http.StatusServiceUnavailable)
		},
	}
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	for _, tc := range []struct {
		err  error
		code int
	}{
		{ErrTenantDenied, http.StatusTeapot},
		{nil, http.StatusTeapot}, // no tenant resolved
		{context.DeadlineExceeded, http.StatusServiceUnavailable},
	} {
		logged = nil
		w := httptest.NewRecorder()
		res := ResolverFunc(func(*http.Request) (TenantID, error) { return "", tc.err })
		MiddlewareWithOptions(opts, res)(next).ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		if w.Code != tc.code {
			t.Fatalf("resolver error %v: status %d, want %d", tc.err, w.Code, tc.code)
		}
		if tc.code == http.StatusServiceUnavailable && !errors.Is(logged, tc.err) {
			t.Fatalf("OnError saw %v, want %v", logged, tc.err)
		}
	}
}

// TestMiddlewareWithoutResolversPanics: it is built wrong, so it fails
// when built, not on every request.
func TestMiddlewareWithoutResolversPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("Middleware with no resolver did not panic")
		}
	}()
	Middleware()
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
		switch id {
		case "acme":
			return nil
		case "initech":
			// A membership query that found no row.
			return fmt.Errorf("membership: %w", pgx.ErrNoRows)
		case "down":
			return errors.New("connection refused")
		}
		return ErrTenantDenied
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

	// A query that found no row refuses too; a check that failed is a 500.
	for tenant, code := range map[TenantID]int{"initech": http.StatusNotFound, "down": http.StatusInternalServerError} {
		r = httptest.NewRequest("GET", "/", nil)
		r.Header.Set("X-Tenant-ID", string(tenant))
		w = httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("tenant %s: status %d, want %d", tenant, w.Code, code)
		}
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
