package tenancy

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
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
// When a resolver reads the tenant from a request header — Header, Cookie,
// or a custom one implementing Varyer — the response carries a Vary header
// naming what was read, so a shared cache keeps one entry per value rather
// than serving tenant A's response to tenant B. That applies to NotFound
// and OnError responses as well, including the defaults, so a shared cache
// cannot serve one client's 404 or 500 to a valid tenant.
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
	vary := declaredVary(resolvers)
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
			vw := varying(w, vary)
			for _, res := range resolvers {
				id, err := res.ResolveTenant(r)
				switch {
				case errors.Is(err, ErrTenantDenied), errors.Is(err, ErrNoTenant):
					notFound.ServeHTTP(vw, r)
					return
				case err != nil:
					onError(vw, r, err)
					return
				case id != "":
					next.ServeHTTP(vw, r.WithContext(WithTenant(r.Context(), id)))
					return
				}
			}
			notFound.ServeHTTP(vw, r)
		})
	}
}

// uniformNotFound answers with the uniform 404 every refusal produces.
// The body is constant so a client cannot distinguish "tenant does not
// exist" from "you are not a member".
func uniformNotFound(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "not found", http.StatusNotFound)
}

// declaredVary lists the request headers the resolvers read. Every resolver
// counts, not only the one that resolves a given request: whether the
// request carries the header an earlier resolver reads decides which tenant
// the later ones are even asked for.
func declaredVary(resolvers []Resolver) []string {
	var names []string
	for _, res := range resolvers {
		if v, ok := res.(Varyer); ok {
			names = append(names, v.Vary()...)
		}
	}
	return names
}

// varying returns w wrapped so the response carries Vary for names, or w
// itself when no resolver reads a request header.
func varying(w http.ResponseWriter, names []string) http.ResponseWriter {
	if len(names) == 0 {
		return w
	}
	return &varyWriter{ResponseWriter: w, names: names}
}

// varyWriter adds the resolvers' headers to Vary as the response is
// written, not before the handler runs: a handler or a later middleware
// that sets Vary itself would otherwise replace the declaration instead of
// extending it.
type varyWriter struct {
	http.ResponseWriter
	names []string

	// sent says the headers have gone out, with Vary merged or without
	// it: nothing a later write puts in the header map reaches the client.
	sent bool
}

func (w *varyWriter) WriteHeader(code int) {
	w.vary()
	// 1xx informational responses other than 101 Switching Protocols do not
	// commit final headers, so keep merging Vary until the final status.
	w.sent = code >= 200 || code == http.StatusSwitchingProtocols
	w.ResponseWriter.WriteHeader(code)
}

func (w *varyWriter) Write(p []byte) (int, error) {
	w.vary()
	w.sent = true
	return w.ResponseWriter.Write(p)
}

// Flush, FlushError, Hijack and ReadFrom keep what handlers expect of the
// writer underneath: a streaming response, a protocol upgrade or a file
// copy must not notice the wrapping.
func (w *varyWriter) Flush() {
	_ = w.FlushError()
}

func (w *varyWriter) FlushError() error {
	w.vary()
	err := http.NewResponseController(w.ResponseWriter).Flush()
	w.sent = w.sent || err == nil
	return err
}

func (w *varyWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func (w *varyWriter) ReadFrom(r io.Reader) (int64, error) {
	w.vary()
	n, err := io.Copy(w.ResponseWriter, r)
	if n > 0 {
		w.sent = true
	}
	return n, err
}

// Unwrap lets http.ResponseController reach the rest of the writer
// underneath.
func (w *varyWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// vary merges into whatever the header map holds now, and stops once the
// headers have gone out. It cannot be done once, before the handler: a
// handler may set its own Vary, and io.Copy with an empty source reaches
// ReadFrom without a byte being sent, so the headers can still change
// after that.
func (w *varyWriter) vary() {
	if w.sent {
		return
	}
	addVary(w.Header(), w.names)
}

// addVary adds names to the Vary already on h, as one value and once each.
// A "*" in either means the response varies by everything, which cannot be
// combined with field names.
func addVary(h http.Header, names []string) {
	var fields []string
	for _, v := range h.Values("Vary") {
		for field := range strings.SplitSeq(v, ",") {
			if field = strings.TrimSpace(field); field == "*" {
				return
			}
			if field != "" {
				fields = append(fields, field)
			}
		}
	}
	if slices.Contains(names, "*") {
		h.Set("Vary", "*")
		return
	}
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if !slices.ContainsFunc(fields, func(field string) bool { return strings.EqualFold(field, name) }) {
			fields = append(fields, name)
		}
	}
	if len(fields) == 0 {
		return
	}
	h.Set("Vary", strings.Join(fields, ", "))
}
