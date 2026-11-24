package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/Roostly-Family/go-tenancy"
)

// server wires the store to HTTP. The routes demonstrate the full shape of
// a tenancy application:
//
//   - /sso/* and /me are the central sign-in flow: a fake-SSO handshake
//     (see sso.go), then the tenant picker that lists what the signed-in
//     user belongs to.
//   - /tenants/select picks one and writes the tenant cookie.
//   - /tasks* are tenant-scoped: the signed session runs first, then
//     tenancy.Middleware resolves the tenant cookie and Validating proves
//     membership before any query runs.
//   - /admin/stats and /internal/remind run centrally, across every tenant.
type server struct {
	db    *tenancy.DB
	store *TaskStore
	sso   *sso
}

func newServer(db *tenancy.DB) *server {
	return &server{db: db, store: &TaskStore{db: db}, sso: newSSO()}
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()

	// The sign-in flow. The authorize and token endpoints are the fake
	// IdP's; everything else is the application side of the handshake.
	mux.HandleFunc("GET /sso/login", s.handleSSOLogin)
	mux.HandleFunc("GET /sso/callback", s.handleSSOCallback)
	mux.HandleFunc("GET /sso/authorize", s.sso.idpAuthorize)
	mux.HandleFunc("POST /sso/token", s.sso.idpToken)
	mux.Handle("GET /me", s.auth(http.HandlerFunc(s.handleMe)))

	mux.Handle("POST /tenants/select", s.auth(http.HandlerFunc(s.handleSelectTenant)))

	// Tenant routes: the signed session runs first — Validating's
	// membership check reads the identity it stored in the context.
	tenant := func(next http.Handler) http.Handler {
		return s.auth(tenancy.Middleware(
			tenancy.Validating(tenancy.Cookie("tenant"), s.store.checkMembership),
		)(next))
	}
	mux.Handle("GET /tasks", tenant(http.HandlerFunc(s.handleListTasks)))
	mux.Handle("POST /tasks", tenant(http.HandlerFunc(s.handleCreateTask)))
	mux.Handle("POST /tasks/{id}/done", tenant(http.HandlerFunc(s.handleCompleteTask)))

	mux.Handle("GET /admin/stats", s.auth(http.HandlerFunc(s.handleStats)))
	mux.Handle("POST /internal/remind", s.auth(http.HandlerFunc(s.handleRemind)))

	return mux
}

// auth verifies the signed session established by the SSO handshake and
// puts the caller's identity on the request context. In production this is
// where your session middleware sits; the signature check is what makes
// the identity trustworthy.
func (s *server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := s.sso.sessionUser(r)
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r.WithContext(withUser(r.Context(), user)))
	})
}

type userKey struct{}

func withUser(ctx context.Context, user string) context.Context {
	return context.WithValue(ctx, userKey{}, user)
}

func userFrom(ctx context.Context) (string, bool) {
	user, ok := ctx.Value(userKey{}).(string)
	return user, ok
}

// handleSSOLogin starts the handshake: it stores a CSRF state in a cookie
// (double-submit) and redirects to the IdP's authorization endpoint. The
// hint says which user is authenticating at the fake IdP.
func (s *server) handleSSOLogin(w http.ResponseWriter, r *http.Request) {
	hint := r.URL.Query().Get("hint")
	if hint == "" {
		http.Error(w, "missing ?hint= (which user is authenticating)", http.StatusBadRequest)
		return
	}

	state := randomHex()
	http.SetCookie(w, &http.Cookie{Name: "sso_state", Value: state, Path: "/", HttpOnly: true, MaxAge: 300})

	q := url.Values{
		"client_id":    {s.sso.clientID},
		"login_hint":   {hint},
		"redirect_uri": {"http://" + r.Host + "/sso/callback"},
		"state":        {state},
	}
	http.Redirect(w, r, "/sso/authorize?"+q.Encode(), http.StatusFound)
}

// handleSSOCallback finishes the handshake: check the state, exchange the
// one-time code at the token endpoint, verify the id token, mint the
// signed session, and land on /me.
func (s *server) handleSSOCallback(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	code := r.URL.Query().Get("code")
	if state == "" || code == "" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	stateCookie, err := r.Cookie("sso_state")
	if err != nil || stateCookie.Value == "" || stateCookie.Value != state {
		http.Error(w, "state mismatch", http.StatusBadRequest)
		return
	}

	// The token exchange is an ordinary HTTP call to the IdP — here the
	// embedded fake, reached over the same host.
	form := url.Values{
		"code":          {code},
		"client_id":     {s.sso.clientID},
		"client_secret": {s.sso.clientSecret},
		"redirect_uri":  {"http://" + r.Host + "/sso/callback"},
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.PostForm("http://"+r.Host+"/sso/token", form)
	if err != nil {
		http.Error(w, "token exchange failed", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		http.Error(w, "token exchange failed", http.StatusBadGateway)
		return
	}
	var tokens struct {
		IDToken string `json:"id_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tokens); err != nil || tokens.IDToken == "" {
		http.Error(w, "bad token response", http.StatusBadGateway)
		return
	}

	user, err := s.sso.verifyIDToken(tokens.IDToken)
	if err != nil {
		http.Error(w, "invalid id token", http.StatusUnauthorized)
		return
	}

	http.SetCookie(w, s.sso.sessionCookie(user))
	http.Redirect(w, r, "/me", http.StatusFound)
}

// handleMe reports who is signed in and the tenants they can pick — the
// picker's data source after sign-in.
func (s *server) handleMe(w http.ResponseWriter, r *http.Request) {
	user, _ := userFrom(r.Context())
	tenants, err := s.store.TenantsForUser(r.Context(), user)
	if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": user, "tenants": tenants})
}

// handleSelectTenant is the picker: it validates membership and writes the
// tenant cookie the middleware later resolves.
func (s *server) handleSelectTenant(w http.ResponseWriter, r *http.Request) {
	user, ok := userFrom(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	tenant := r.URL.Query().Get("tenant")
	if tenant == "" {
		http.Error(w, "missing ?tenant=", http.StatusBadRequest)
		return
	}

	member, err := s.store.IsMember(r.Context(), user, tenancy.TenantID(tenant))
	if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	if !member {
		// The same answer the middleware gives: no probing.
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "tenant", Value: tenant, Path: "/", HttpOnly: true})
	writeJSON(w, http.StatusOK, map[string]string{"tenant": tenant})
}

func (s *server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	var tasks []Task
	err := s.db.Tx(r.Context(), func(tx tenancy.Tx) error {
		var err error
		tasks, err = s.store.List(r.Context(), tx)
		return err
	})
	if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, tasks)
}

func (s *server) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title string `json:"title"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Title == "" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var task Task
	err := s.db.Tx(r.Context(), func(tx tenancy.Tx) error {
		var err error
		task, err = s.store.Create(r.Context(), tx, body.Title)
		return err
	})
	if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusCreated, task)
}

func (s *server) handleCompleteTask(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	err = s.db.Tx(r.Context(), func(tx tenancy.Tx) error {
		return s.store.Complete(r.Context(), tx, id)
	})
	if errors.Is(err, ErrNotFound) {
		// RLS ergonomics: another tenant's task id is indistinguishable
		// from a nonexistent one.
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleStats aggregates every tenant in one query — the free analytics of
// a shared schema, read through the central role.
func (s *server) handleStats(w http.ResponseWriter, r *http.Request) {
	stats, err := s.store.Stats(r.Context())
	if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, stats)
}

// handleRemind is the background-job shape: list the tenants centrally,
// then visit each in its own transaction. In production the counts feed a
// queue, not a response.
func (s *server) handleRemind(w http.ResponseWriter, r *http.Request) {
	open, err := s.store.RemindAll(r.Context())
	if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, open)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
