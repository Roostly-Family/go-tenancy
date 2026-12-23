package tenancy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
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

type customVaryResolver struct {
	vary []string
	id   TenantID
}

func (c customVaryResolver) ResolveTenant(*http.Request) (TenantID, error) { return c.id, nil }
func (c customVaryResolver) Vary() []string                                { return c.vary }

func TestMiddlewareSetsVary(t *testing.T) {
	okHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	t.Run("merges Header and handler Vary without duplicates", func(t *testing.T) {
		h := Middleware(Header("X-Tenant-ID"), Cookie("tenant"))(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Add("Vary", "Accept-Encoding, x-tenant-id")
			w.WriteHeader(http.StatusOK)
		}))
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("X-Tenant-ID", "acme")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)

		got := w.Header().Values("Vary")
		want := "Accept-Encoding, x-tenant-id, Cookie"
		if len(got) != 1 || got[0] != want {
			t.Fatalf("Vary = %q, want %q", got, want)
		}
	})

	t.Run("star wins in handler or resolver", func(t *testing.T) {
		h := Middleware(customVaryResolver{vary: []string{"*"}, id: "acme"})(okHandler)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		if got := w.Header().Get("Vary"); got != "*" {
			t.Fatalf("resolver star Vary = %q, want *", got)
		}

		h2 := Middleware(Header("X-Tenant-ID"))(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Vary", "*")
			w.WriteHeader(http.StatusOK)
		}))
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("X-Tenant-ID", "acme")
		w2 := httptest.NewRecorder()
		h2.ServeHTTP(w2, r)
		if got := w2.Header().Get("Vary"); got != "*" {
			t.Fatalf("handler star Vary = %q, want *", got)
		}
	})

	t.Run("absent for host path query resolvers", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/?tenant=acme", nil)
		w := httptest.NewRecorder()
		Middleware(QueryParam("tenant"))(okHandler).ServeHTTP(w, r)
		if got := w.Header().Get("Vary"); got != "" {
			t.Fatalf("QueryParam Vary = %q, want empty", got)
		}
	})

	t.Run("default 404 and 500 carry Vary", func(t *testing.T) {
		w := httptest.NewRecorder()
		Middleware(Header("X-Tenant-ID"))(okHandler).ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		if w.Code != http.StatusNotFound || w.Header().Get("Vary") != "X-Tenant-ID" {
			t.Fatalf("default 404: code=%d vary=%q, want 404 and X-Tenant-ID", w.Code, w.Header().Get("Vary"))
		}

		w500 := httptest.NewRecorder()
		Middleware(Validating(Header("X-Tenant-ID"), func(context.Context, TenantID) error { return errors.New("boom") }))(okHandler).ServeHTTP(w500, func() *http.Request {
			r := httptest.NewRequest("GET", "/", nil)
			r.Header.Set("X-Tenant-ID", "acme")
			return r
		}())
		if w500.Code != http.StatusInternalServerError || w500.Header().Get("Vary") != "X-Tenant-ID" {
			t.Fatalf("default 500: code=%d vary=%q, want 500 and X-Tenant-ID", w500.Code, w500.Header().Get("Vary"))
		}
	})

	t.Run("1xx response keeps Vary merging open", func(t *testing.T) {
		h := Middleware(Header("X-Tenant-ID"))(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusEarlyHints)
			w.Header().Set("Vary", "Accept-Language")
			w.WriteHeader(http.StatusOK)
		}))
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("X-Tenant-ID", "acme")
		h.ServeHTTP(w, r)
		if got := w.Header().Get("Vary"); got != "Accept-Language, X-Tenant-ID" {
			t.Fatalf("Vary after 103 = %q, want %q", got, "Accept-Language, X-Tenant-ID")
		}
	})

	t.Run("empty header names are skipped", func(t *testing.T) {
		h := Middleware(customVaryResolver{vary: []string{"", "   "}, id: "acme"})(okHandler)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		if _, present := w.Header()["Vary"]; present {
			t.Fatalf("Vary header should not be set for blank names, got %q", w.Header().Values("Vary"))
		}
	})

	t.Run("custom NotFound and OnError receive Vary", func(t *testing.T) {
		opts := MiddlewareOptions{
			NotFound: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			}),
			OnError: func(w http.ResponseWriter, _ *http.Request, _ error) {
				w.WriteHeader(http.StatusInternalServerError)
			},
		}
		w := httptest.NewRecorder()
		MiddlewareWithOptions(opts, Header("X-Tenant-ID"))(okHandler).ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		if got := w.Header().Get("Vary"); got != "X-Tenant-ID" {
			t.Fatalf("custom NotFound Vary = %q, want X-Tenant-ID", got)
		}

		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("X-Tenant-ID", "acme")
		w2 := httptest.NewRecorder()
		MiddlewareWithOptions(opts, Validating(Header("X-Tenant-ID"), func(context.Context, TenantID) error {
			return errors.New("db down")
		}))(okHandler).ServeHTTP(w2, r)
		if got := w2.Header().Get("Vary"); got != "X-Tenant-ID" {
			t.Fatalf("custom OnError Vary = %q, want X-Tenant-ID", got)
		}
	})

	t.Run("merges again after an empty ReadFrom copy", func(t *testing.T) {
		h := Middleware(Header("X-Tenant-ID"))(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.Copy(w, bytes.NewReader(nil))
			w.Header().Set("Vary", "Accept-Language")
			_, _ = w.Write([]byte("ok"))
		}))
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("X-Tenant-ID", "acme")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if got := w.Header().Get("Vary"); got != "Accept-Language, X-Tenant-ID" {
			t.Fatalf("Vary after empty copy = %q, want %q", got, "Accept-Language, X-Tenant-ID")
		}
	})

	t.Run("Flush, Hijack, and Unwrap forward to underlying writer", func(t *testing.T) {
		srv := httptest.NewServer(Middleware(Header("X-Tenant-ID"))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/flush":
				rc := http.NewResponseController(w)
				if err := rc.Flush(); err != nil {
					t.Errorf("Flush: %v", err)
				}
				_, _ = io.WriteString(w, "flushed")
			case "/hijack":
				conn, buf, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Errorf("Hijack: %v", err)
					return
				}
				defer conn.Close()
				_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nhi")
				_ = buf.Flush()
			}
		})))
		defer srv.Close()

		req, _ := http.NewRequest("GET", srv.URL+"/flush", nil)
		req.Header.Set("X-Tenant-ID", "acme")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("flush GET: %v", err)
		}
		_ = resp.Body.Close()
		if got := resp.Header.Get("Vary"); got != "X-Tenant-ID" {
			t.Fatalf("flush Vary = %q, want X-Tenant-ID", got)
		}

		conn, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		_, _ = fmt.Fprintf(conn, "GET /hijack HTTP/1.1\r\nHost: example\r\nX-Tenant-ID: acme\r\n\r\n")
		raw, err := bufio.NewReader(conn).ReadString('\n')
		if err != nil || !strings.HasPrefix(raw, "HTTP/1.1 200 OK") {
			t.Fatalf("hijack response = %q (err=%v), want HTTP/1.1 200 OK", raw, err)
		}
	})
}

func TestMiddlewareServeMuxMountRule(t *testing.T) {
	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := FromContext(r.Context())
		if err != nil {
			t.Errorf("FromContext: %v", err)
		}
		_, _ = w.Write([]byte(id))
	})

	// Mounted on the pattern handler: both PathParam and QueryParam resolve.
	mux := http.NewServeMux()
	mux.Handle("GET /t/{tenant}/widgets", Middleware(PathParam("tenant"))(okHandler))
	mux.Handle("GET /widgets", Middleware(QueryParam("tenant"))(okHandler))

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/t/acme/widgets", nil))
	if w.Code != http.StatusOK || w.Body.String() != "acme" {
		t.Fatalf("pattern PathParam: code=%d body=%q, want 200 acme", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/widgets?tenant=acme", nil))
	if w.Code != http.StatusOK || w.Body.String() != "acme" {
		t.Fatalf("pattern QueryParam: code=%d body=%q, want 200 acme", w.Code, w.Body.String())
	}

	// Wrapped around the mux: PathParam sees no route value and returns 404.
	w = httptest.NewRecorder()
	Middleware(PathParam("tenant"))(mux).ServeHTTP(w, httptest.NewRequest("GET", "/t/acme/widgets", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("outer PathParam: code=%d, want 404", w.Code)
	}
}
