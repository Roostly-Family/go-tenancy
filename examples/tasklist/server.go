package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/Roostly-Family/go-tenancy"
)

// server wires the store to HTTP. The routes demonstrate the full shape of
// a tenancy application:
//
//   - /login and /tenants/select are the central picker flow: identify the
//     user, list their tenants, choose one.
//   - /tasks* are tenant-scoped: auth runs first, then tenancy.Middleware
//     resolves the tenant cookie and Validating proves membership before
//     any query runs.
//   - /admin/stats and /internal/remind run centrally, across every tenant.
type server struct {
	db    *tenancy.DB
	store *TaskStore
}

func newServer(db *tenancy.DB) *server {
	return &server{db: db, store: &TaskStore{db: db}}
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("POST /login", s.handleLogin)
	mux.Handle("POST /tenants/select", s.auth(http.HandlerFunc(s.handleSelectTenant)))

	// Auth runs first: Validating's membership check reads the identity
	// that auth stores in the request context.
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

// auth stands in for real authentication middleware — SSO, JWT, a session
// store. It puts the caller's identity on the request context, where
// tenancy.Validating's membership check reads it.
func (s *server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie("user")
		if err != nil || c.Value == "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r.WithContext(withUser(r.Context(), c.Value)))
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

// handleLogin identifies the caller (a stand-in for your SSO) and lists
// the tenants they belong to — a central query, before any tenant exists.
func (s *server) handleLogin(w http.ResponseWriter, r *http.Request) {
	user := r.URL.Query().Get("user")
	if user == "" {
		http.Error(w, "missing ?user=", http.StatusBadRequest)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "user", Value: user, Path: "/", HttpOnly: true})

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
