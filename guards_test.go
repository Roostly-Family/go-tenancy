package tenancy

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestTenantGuardBlocksBeforePool(t *testing.T) {
	errSuspended := errors.New("tenant suspended")
	pool := &fakePool{tx: &fakeTx{}}
	db := New(pool, Config{}, WithTenantGuard(func(_ context.Context, id TenantID) error {
		if id == "suspended" {
			return errSuspended
		}
		return nil
	}))
	ctx := WithTenant(context.Background(), "suspended")

	if err := db.Tx(ctx, func(Tx) error { t.Fatal("callback ran"); return nil }); !errors.Is(err, errSuspended) {
		t.Fatalf("Tx err = %v, want errSuspended", err)
	}
	if err := db.Batch(ctx, &pgx.Batch{}).Close(); !errors.Is(err, errSuspended) {
		t.Fatalf("Batch err = %v, want errSuspended", err)
	}
	if err := db.ReadOnlyBatch(ctx, &pgx.Batch{}).Close(); !errors.Is(err, errSuspended) {
		t.Fatalf("ReadOnlyBatch err = %v, want errSuspended", err)
	}
	if err := db.ForEachTenant(context.Background(), []TenantID{"suspended"}, func(context.Context, Tx) error {
		t.Fatal("ForEachTenant ran")
		return nil
	}); !errors.Is(err, errSuspended) {
		t.Fatalf("ForEachTenant err = %v, want errSuspended", err)
	}
	if _, err := db.Scope(ctx, &fakeTx{}); !errors.Is(err, errSuspended) {
		t.Fatalf("Scope err = %v, want errSuspended", err)
	}
	if len(pool.batches) != 0 {
		t.Fatalf("guard rejection touched the pool (%d batches)", len(pool.batches))
	}
}

func TestCentralGateAndActor(t *testing.T) {
	errDenied := errors.New("central denied")
	var seenActor string
	called := 0
	pool := &fakePool{tx: &fakeTx{}}
	db := New(pool, Config{}, WithCentralGate(func(ctx context.Context) error {
		called++
		seenActor, _ = ActorFromContext(ctx)
		if seenActor != "staff-1" {
			return errDenied
		}
		return nil
	}))

	// Tenant transactions never invoke the central gate.
	if err := db.Tx(WithTenant(context.Background(), "acme"), func(Tx) error { return nil }); err != nil {
		t.Fatalf("Tx failed: %v", err)
	}
	if called != 0 {
		t.Fatalf("central gate called %d times on tenant Tx, want 0", called)
	}

	// Central without authorized actor is vetoed before pool touch.
	if err := db.Central(context.Background(), func(pgx.Tx) error { t.Fatal("Central ran"); return nil }); !errors.Is(err, errDenied) {
		t.Fatalf("Central err = %v, want errDenied", err)
	}
	if err := db.CentralBatch(context.Background(), &pgx.Batch{}).Close(); !errors.Is(err, errDenied) {
		t.Fatalf("CentralBatch err = %v, want errDenied", err)
	}
	if len(pool.batches) != 1 { // only the tenant Tx above
		t.Fatalf("central veto touched pool: got %d batches, want 1", len(pool.batches))
	}

	// With authorized actor, Central passes and gate saw the actor.
	if err := db.Central(WithActor(context.Background(), "staff-1"), func(pgx.Tx) error { return nil }); err != nil {
		t.Fatalf("authorized Central failed: %v", err)
	}
	if seenActor != "staff-1" {
		t.Fatalf("gate saw actor %q, want staff-1", seenActor)
	}
}

func TestResolversPanicOnEmptyName(t *testing.T) {
	for _, tc := range []struct {
		name string
		fn   func() Resolver
	}{
		{"Header", func() Resolver { return Header("") }},
		{"Header whitespace", func() Resolver { return Header("   ") }},
		{"Cookie", func() Resolver { return Cookie("") }},
		{"QueryParam", func() Resolver { return QueryParam("") }},
		{"PathParam", func() Resolver { return PathParam("") }},
		{"Subdomain", func() Resolver { return Subdomain("") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatalf("%s with empty name did not panic", tc.name)
				}
			}()
			_ = tc.fn()
		})
	}
}
