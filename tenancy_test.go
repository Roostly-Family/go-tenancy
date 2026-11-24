package tenancy

import (
	"context"
	"errors"
	"testing"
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
	db := New(nil, Config{})
	if db.cfg != (Config{Setting: DefaultSetting, TenantRole: DefaultTenantRole, CentralRole: DefaultCentralRole}) {
		t.Fatalf("New did not apply defaults: %+v", db.cfg)
	}
}
