package tenancy

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestWithTenantFromContext(t *testing.T) {
	ctx := WithTenant(context.Background(), TenantID("acme"))

	id, err := FromContext(ctx)
	if err != nil {
		t.Fatalf("FromContext: %v", err)
	}
	if id != TenantID("acme") {
		t.Fatalf("got tenant %q, want %q", id, "acme")
	}
}

func TestFromContextNoTenant(t *testing.T) {
	_, err := FromContext(context.Background())
	if !errors.Is(err, ErrNoTenant) {
		t.Fatalf("got %v, want ErrNoTenant", err)
	}
}

func TestFromContextNilContext(t *testing.T) {
	// Nil contexts reach FromContext through sloppy call sites; the
	// contract is an error, not a panic.
	//lint:ignore SA1012 intentionally tests nil Context handling
	_, err := FromContext(nil)
	if !errors.Is(err, ErrNoTenant) {
		t.Fatalf("got %v, want ErrNoTenant", err)
	}
}

func TestFromContextEmptyTenantIsAbsent(t *testing.T) {
	ctx := WithTenant(context.Background(), "")
	_, err := FromContext(ctx)
	if !errors.Is(err, ErrNoTenant) {
		t.Fatalf("got %v, want ErrNoTenant: an empty tenant must read as absent", err)
	}
}

func TestWithTenantEmptyShadowsOuterTenant(t *testing.T) {
	// The zero value is stored, not skipped: it shadows the outer tenant,
	// so the context reads as no tenant instead of falling back to "acme".
	ctx := WithTenant(WithTenant(context.Background(), "acme"), "")
	_, err := FromContext(ctx)
	if !errors.Is(err, ErrNoTenant) {
		t.Fatalf("got %v, want ErrNoTenant: an empty tenant must shadow the outer one", err)
	}
}

func TestConfigWithDefaults(t *testing.T) {
	got := Config{}.withDefaults()
	want := Config{Setting: DefaultSetting, TenantRole: DefaultTenantRole, CentralRole: DefaultCentralRole}
	if got != want {
		t.Fatalf("zero Config defaults to %+v, want %+v", got, want)
	}

	got = Config{Setting: "my.tenant"}.withDefaults()
	if got.Setting != "my.tenant" || got.TenantRole != DefaultTenantRole || got.CentralRole != DefaultCentralRole {
		t.Fatalf("partial Config should keep overrides and default the rest, got %+v", got)
	}
}

func TestNewAppliesDefaults(t *testing.T) {
	db := New(&fakePool{}, Config{})
	if db.cfg != (Config{Setting: DefaultSetting, TenantRole: DefaultTenantRole, CentralRole: DefaultCentralRole}) {
		t.Fatalf("New did not apply defaults: %+v", db.cfg)
	}
}

func TestNewNilPoolPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("New(nil) must panic: every later call would nil-deref")
		}
	}()
	New(nil, Config{})
}

func TestTxWithOptionsPassesOptions(t *testing.T) {
	pool := &fakePool{tx: &fakeTx{}}
	db := New(pool, Config{})

	ro := pgx.TxOptions{AccessMode: pgx.ReadOnly}
	err := db.TxWithOptions(WithTenant(context.Background(), "acme"), ro, func(Tx) error { return nil })
	if err != nil {
		t.Fatalf("TxWithOptions: %v", err)
	}
	// The options reach the pool as the BEGIN statement of the batch.
	scope(t, pool)
	if got := pool.batches[0].QueuedQueries[0].SQL; got != "begin read only" {
		t.Fatalf("BEGIN statement = %q, want %q", got, "begin read only")
	}
}
