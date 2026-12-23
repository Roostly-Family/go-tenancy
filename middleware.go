package tenancy

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
)

// ErrTenantDenied is what a resolver returns, wrapped or not, to refuse a
// request: the caller may not act as the tenant it asked for, or the
// tenant does not exist. Middleware answers it with the uniform 404, the
// same as a request no resolver resolved, so a client cannot tell a
// tenant it may not enter from one that does not exist. Validating returns
// it when its check refuses.
var ErrTenantDenied = errors.New("tenancy: tenant denied")

// MiddlewareOptions configures MiddlewareWithOptions.
type MiddlewareOptions struct {
	// NotFound answers a request with no tenant: no resolver resolved
	// one, or a resolver refused it with ErrTenantDenied or ErrNoTenant.
	// It must answer every such request alike, or a client can tell
	// tenants apart. Default: the uniform 404 with a constant body.
	NotFound http.Handler

	// OnError answers a request a resolver failed for any other reason:
	// the database behind a membership check is down, say. The error
	// reaches no one else, so set OnError to log it. Default: 500 with a
	// constant body.
	OnError func(w http.ResponseWriter, r *http.Request, err error)
}

// Middleware returns HTTP middleware that resolves the request's tenant and
// stores it in the request context, where Tx picks it up. It is
// MiddlewareWithOptions with the default options.
func Middleware(resolvers ...Resolver) func(http.Handler) http.Handler {
	return MiddlewareWithOptions(MiddlewareOptions{}, resolvers...)
}

// MiddlewareWithOptions returns HTTP middleware that resolves the request's
// tenant and stores it in the request context, where Tx picks it up.
//
// Resolvers are tried in order and the first non-empty tenant wins. A
// request that no resolver resolves, or that one refuses with
// ErrTenantDenied, gets opts.NotFound — the same answer for a tenant that
// does not exist and one the caller may not enter. Any other resolver
// error is a failure, not a refusal, and gets opts.OnError: a 500 by
// default, so an outage is not passed off as a missing tenant. Mount
// authentication middleware first: resolvers commonly read identity from
// the request context that auth middleware sets.
//
// It panics when given no resolver: middleware that can resolve nothing
// would answer every request with a 404.
func MiddlewareWithOptions(opts MiddlewareOptions, resolvers ...Resolver) func(http.Handler) http.Handler {
	if len(resolvers) == 0 {
		panic("tenancy: Middleware needs at least one Resolver")
	}
	resolvers = slices.Clone(resolvers)
	for i, res := range resolvers {
		if res == nil {
			panic(fmt.Sprintf("tenancy: Middleware resolver at index %d is nil", i))
		}
	}
	notFound := opts.NotFound
	if notFound == nil {
		notFound = http.HandlerFunc(uniformNotFound)
	}
	onError := opts.OnError
	if onError == nil {
		onError = func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "internal server error", http.StatusInternalServerError)
		}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for _, res := range resolvers {
				id, err := res.ResolveTenant(r)
				switch {
				case errors.Is(err, ErrTenantDenied), errors.Is(err, ErrNoTenant):
					notFound.ServeHTTP(w, r)
					return
				case err != nil:
					onError(w, r, err)
					return
				case id != "":
					next.ServeHTTP(w, r.WithContext(WithTenant(r.Context(), id)))
					return
				}
			}
			notFound.ServeHTTP(w, r)
		})
	}
}

// uniformNotFound answers with the uniform 404 every refusal produces.
// The body is constant so a client cannot distinguish "tenant does not
// exist" from "you are not a member".
func uniformNotFound(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "not found", http.StatusNotFound)
}
