package main

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/Roostly-Family/go-tenancy"
)

func TestSuspendedTenantDeniedOnHTTPAndJobs(t *testing.T) {
	ts, h := newTestServer(t)
	ctx := t.Context()

	c := client(t)
	login(t, c, ts, "alice", "acme")
	getJSON(t, c, ts.URL+"/tasks", http.StatusOK, nil)

	// Suspend acme: HTTP gets the uniform 404.
	if _, err := h.Super.Exec(ctx, `UPDATE tenants SET status = 'suspended' WHERE id = 'acme'`); err != nil {
		t.Fatalf("suspend acme: %v", err)
	}
	getJSON(t, c, ts.URL+"/tasks", http.StatusNotFound, nil)

	// Background work with WithTenantGuard rejects acme before opening a tx.
	errSuspended := errors.New("tenant suspended")
	store := &TaskStore{db: h.DB}
	guarded := tenancy.New(h.Pool, h.Config, tenancy.WithTenantGuard(func(ctx context.Context, id tenancy.TenantID) error {
		ok, err := store.IsActive(ctx, id)
		if err != nil {
			return err
		}
		if !ok {
			return errSuspended
		}
		return nil
	}))
	err := guarded.ForEachTenant(ctx, []tenancy.TenantID{"acme"}, func(context.Context, tenancy.Tx) error {
		t.Fatal("suspended tenant job ran")
		return nil
	})
	if !errors.Is(err, errSuspended) {
		t.Fatalf("ForEachTenant err = %v, want errSuspended", err)
	}
}
