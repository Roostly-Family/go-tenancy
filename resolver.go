package tenancy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Resolver identifies the tenant of an HTTP request. Middleware tries its
// resolvers in order: the first to return a non-empty tenant wins.
//
// Return an error wrapping ErrTenantDenied to refuse the request, which
// Middleware answers with the uniform 404, so tenants cannot be probed.
// Return any other error for a failure — Middleware answers it with a
// 500 — and ("", nil) to decline and let the next resolver try.
//
// Resolve from a source the client cannot freely choose, or validate the
// choice with Validating before it reaches the database. This package
// makes no assumptions about your authentication.
//
// A resolver that reads the tenant from a request header should also
// implement Varyer, so shared caches are told.
//
// Resolver is a frozen one-method interface: no method will be added after
// v1.0.0. Future capabilities arrive only through separate optional
// interfaces (like Varyer) detected by type assertion.
type Resolver interface {
	ResolveTenant(r *http.Request) (TenantID, error)
}

// ResolverFunc adapts a function to the Resolver interface.
type ResolverFunc func(r *http.Request) (TenantID, error)

// ResolveTenant implements Resolver.
func (f ResolverFunc) ResolveTenant(r *http.Request) (TenantID, error) { return f(r) }

// Varyer is implemented by resolvers that read the tenant from request
// headers. Vary returns the names of those headers; Middleware lists them
// in the response's Vary header, so a shared cache keeps one entry per
// value instead of serving one tenant's response to another.
//
// Implement it on a custom Resolver whenever the tenant depends on a
// request header, as Header and Cookie do. Resolvers that read the host,
// the path or the query — Subdomain, PathParam, QueryParam — leave it out:
// caches key on those already.
type Varyer interface {
	Vary() []string
}

// varyingResolverFunc is a ResolverFunc that also implements Varyer.
type varyingResolverFunc struct {
	ResolverFunc
	vary []string
}

// Vary implements Varyer.
func (r varyingResolverFunc) Vary() []string { return slices.Clone(r.vary) }

// Validating wraps inner so its result is checked by fn before the tenant
// is accepted.
//
// fn receives the request's context — where authentication middleware has
// already stored the caller's identity — and the candidate tenant. It
// refuses by returning ErrTenantDenied, or pgx.ErrNoRows — what a
// membership query that finds no row returns — and Middleware answers
// either with the uniform 404. Any other error is a failed check, not a
// refusal: Middleware answers it with a 500, so a database outage is not
// passed off as a missing tenant.
//
// This is the recommended shape for resolving tenants from client-
// controlled sources (headers, cookies): resolve, then prove membership,
// usually with one Central query:
//
//	tenancy.Validating(
//	    tenancy.Header("X-Tenant-ID"),
//	    func(ctx context.Context, id tenancy.TenantID) error {
//	        return assertMembership(ctx, db, auth.FromContext(ctx), id)
//	    },
//	)
//
// The result declares through Varyer whatever the inner resolver declares,
// so wrapping Header or Cookie changes nothing in the response's Vary.
func Validating(inner Resolver, fn func(ctx context.Context, id TenantID) error) Resolver {
	if inner == nil {
		panic("tenancy: Validating called with a nil Resolver")
	}
	if fn == nil {
		panic("tenancy: Validating called with a nil validation function")
	}
	resolve := ResolverFunc(func(r *http.Request) (TenantID, error) {
		id, err := inner.ResolveTenant(r)
		if err != nil || id == "" {
			// A nil err declines so the next resolver (or the uniform 404)
			// runs; a non-nil err stops middleware (404 for ErrTenantDenied
			// or ErrNoTenant, 500 otherwise). Either way fn has nothing to
			// check.
			return "", err
		}
		if err := fn(r.Context(), id); err != nil {
			if errors.Is(err, pgx.ErrNoRows) && !errors.Is(err, ErrTenantDenied) {
				err = fmt.Errorf("%w: %w", ErrTenantDenied, err)
			}
			return "", err
		}
		return id, nil
	})
	if v, ok := inner.(Varyer); ok {
		return varyingResolverFunc{ResolverFunc: resolve, vary: slices.Clone(v.Vary())}
	}
	return resolve
}

// Header resolves the tenant from an HTTP header, declining with ("", nil)
// when the header is absent. It declares the header through Varyer, so
// responses carry it in Vary.
//
// Warning: the value is client-controlled. Never use Header as the only
// resolver — wrap it in Validating so a membership check runs before the
// tenant reaches the database. Without that, any client can read any
// tenant's data by sending its identifier.
func Header(name string) Resolver {
	if strings.TrimSpace(name) == "" {
		panic("tenancy: Header called with an empty name")
	}
	return varyingResolverFunc{
		ResolverFunc: func(r *http.Request) (TenantID, error) {
			return TenantID(r.Header.Get(name)), nil
		},
		vary: []string{name},
	}
}

// Cookie resolves the tenant from a cookie, declining with ("", nil) when
// the cookie is absent. A cookie written by your application right after
// a tenant picker is the usual source. All cookies travel in the one
// Cookie header, so that whole header goes into Vary.
//
// Cookies are client-readable and client-settable: unless your application
// signs the value, wrap Cookie in Validating like Header.
func Cookie(name string) Resolver {
	if strings.TrimSpace(name) == "" {
		panic("tenancy: Cookie called with an empty name")
	}
	return varyingResolverFunc{
		ResolverFunc: func(r *http.Request) (TenantID, error) {
			c, err := r.Cookie(name)
			if err != nil {
				// Only http.ErrNoCookie is expected here; anything else still
				// means "no tenant from this source".
				return "", nil
			}
			return TenantID(c.Value), nil
		},
		vary: []string{"Cookie"},
	}
}

// QueryParam resolves the tenant from a URL query parameter, declining
// with ("", nil) when the parameter is absent or empty. When the parameter
// is repeated the first value wins. The value is decoded as a query
// component, so "+" in it is a space.
//
// A query string that does not parse — an invalid escape or a semicolon
// anywhere in it — declines the same way, rather than failing the request.
//
// Warning: the value is client-controlled. Never use QueryParam as the only
// resolver — wrap it in Validating so a membership check runs before the
// tenant reaches the database. Without that, any client can read any
// tenant's data by sending its identifier.
func QueryParam(name string) Resolver {
	if strings.TrimSpace(name) == "" {
		panic("tenancy: QueryParam called with an empty name")
	}
	return ResolverFunc(func(r *http.Request) (TenantID, error) {
		// Not r.URL.Query(): it drops the pairs it cannot decode and hands
		// back the rest, so a first value that does not decode would let a
		// later one through.
		values, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			return "", nil
		}
		return TenantID(values.Get(name)), nil
	})
}

// Subdomain resolves the tenant from the first label of the request host
// below domain: host "acme.example.com" with domain "example.com" resolves
// to "acme". Hostnames are case-insensitive, so the result is lowercased.
// A host resolves only when it is exactly one label followed by the domain:
// the bare domain, deeper hosts, and any host outside the domain — a
// dotless one such as "localhost" included — decline with ("", nil).
//
// The host proves which tenant the client is addressing, not that the
// client may act there: the Host header is the client's own. Wrap Subdomain
// in Validating like any other resolver unless the session is scoped to
// the host or the sign-in already checks membership.
func Subdomain(domain string) Resolver {
	domain = strings.ToLower(strings.Trim(domain, "."))
	if domain == "" {
		panic("tenancy: Subdomain called with an empty domain")
	}
	return ResolverFunc(func(r *http.Request) (TenantID, error) {
		host := r.Host
		if h, _, err := net.SplitHostPort(r.Host); err == nil {
			host = h
		}
		host = strings.ToLower(strings.TrimSuffix(host, ".")) // trailing dot of an FQDN
		// CutSuffix, not TrimSuffix: TrimSuffix hands back a host that is
		// not under the domain unchanged, and a dotless one such as
		// "localhost" would then resolve to itself.
		sub, ok := strings.CutSuffix(host, "."+domain)
		if !ok || sub == "" || sub == domain || strings.Contains(sub, ".") {
			return "", nil
		}
		return TenantID(sub), nil
	})
}

// PathParam resolves the tenant from a path segment captured by the
// enclosing route's pattern, such as "/t/{tenant}/..." (Go 1.22+ path
// patterns). It reads Request.PathValue, so it needs a router that sets
// path values, such as a ServeMux pattern handler or chi's r.With, and it
// declines with ("", nil) when the pattern did not capture a value.
//
// A middleware mounted before routing, such as chi's r.Use, runs before any
// path value exists: PathParam mounted that way declines, and the request
// gets the uniform 404.
func PathParam(name string) Resolver {
	if strings.TrimSpace(name) == "" {
		panic("tenancy: PathParam called with an empty name")
	}
	return ResolverFunc(func(r *http.Request) (TenantID, error) {
		return TenantID(r.PathValue(name)), nil
	})
}
