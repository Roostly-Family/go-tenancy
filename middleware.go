package tenancy

import "net/http"

// Middleware returns HTTP middleware that resolves the request's tenant and
// stores it in the request context, where Tx picks it up.
//
// Resolvers are tried in order and the first non-empty tenant wins. Any
// resolver error — and the case where no resolver produces a tenant — is
// answered with the same 404 and the same body, so a client cannot
// distinguish "tenant does not exist" from "you are not a member". Mount
// authentication middleware first: resolvers commonly read identity from
// the request context that auth middleware sets.
func Middleware(resolvers ...Resolver) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for _, res := range resolvers {
				id, err := res.ResolveTenant(r)
				if err != nil {
					notFound(w)
					return
				}
				if id != "" {
					next.ServeHTTP(w, r.WithContext(WithTenant(r.Context(), id)))
					return
				}
			}
			notFound(w)
		})
	}
}

// notFound answers with the uniform 404 every resolution failure produces.
// The body is constant so a client cannot distinguish "tenant does not
// exist" from "you are not a member".
func notFound(w http.ResponseWriter) {
	http.Error(w, "not found", http.StatusNotFound)
}
