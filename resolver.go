package tenancy

import (
	"net"
	"net/http"
	"strings"
)

// Resolver identifies the tenant of an HTTP request. Middleware tries its
// resolvers in order: the first to return a non-empty tenant wins.
//
// Return an error to fail the request outright (Middleware answers every
// failure with the same 404, so tenants cannot be probed). Return ("", nil)
// to decline and let the next resolver try.
//
// Resolve from a source the client cannot freely choose, or validate the
// choice inside the resolver: a resolver that returns a raw header value
// should be paired with a membership check before the value reaches the
// database. This package makes no assumptions about your authentication.
type Resolver interface {
	ResolveTenant(r *http.Request) (TenantID, error)
}

// ResolverFunc adapts a function to the Resolver interface.
type ResolverFunc func(r *http.Request) (TenantID, error)

// ResolveTenant implements Resolver.
func (f ResolverFunc) ResolveTenant(r *http.Request) (TenantID, error) { return f(r) }

// Header resolves the tenant from an HTTP header, declining with ("", nil)
// when the header is absent.
func Header(name string) Resolver {
	return ResolverFunc(func(r *http.Request) (TenantID, error) {
		return TenantID(r.Header.Get(name)), nil
	})
}

// Cookie resolves the tenant from a cookie, declining with ("", nil) when
// the cookie is absent. A cookie set by your application after a tenant
// picker is a common source.
func Cookie(name string) Resolver {
	return ResolverFunc(func(r *http.Request) (TenantID, error) {
		c, err := r.Cookie(name)
		if err != nil {
			// Only http.ErrNoCookie is expected here; anything else still
			// means "no tenant from this source".
			return "", nil
		}
		return TenantID(c.Value), nil
	})
}

// Subdomain resolves the tenant from the first label of the request host
// below domain: host "acme.example.com" with domain "example.com" resolves
// to "acme". The bare domain and deeper hosts decline with ("", nil).
func Subdomain(domain string) Resolver {
	return ResolverFunc(func(r *http.Request) (TenantID, error) {
		host := r.Host
		if h, _, err := net.SplitHostPort(r.Host); err == nil {
			host = h
		}
		sub := strings.TrimSuffix(host, "."+domain)
		if sub == "" || sub == domain || strings.Contains(sub, ".") {
			return "", nil
		}
		return TenantID(sub), nil
	})
}

// PathParam resolves the tenant from a path segment captured by the
// ServeMux pattern of the enclosing route, such as "/t/{tenant}/..." (Go
// 1.22+ path patterns). It declines with ("", nil) when the pattern did not
// capture a value.
func PathParam(name string) Resolver {
	return ResolverFunc(func(r *http.Request) (TenantID, error) {
		return TenantID(r.PathValue(name)), nil
	})
}
