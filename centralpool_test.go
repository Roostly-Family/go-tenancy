package tenancy

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// TestCentralPoolRunsCentralThere: with WithCentralPool, Central begins on
// the central pool and switches into no role; tenant transactions stay on
// the pool New was given.
func TestCentralPoolRunsCentralThere(t *testing.T) {
	tenantPool, centralPool := &fakePool{tx: &fakeTx{}}, &fakePool{tx: &fakeTx{}}
	db := New(tenantPool, Config{}, WithCentralPool(centralPool))

	if err := db.Central(context.Background(), func(pgx.Tx) error { return nil }); err != nil {
		t.Fatalf("Central: %v", err)
	}
	if len(tenantPool.batches) != 0 {
		t.Fatalf("Central sent %d batches to the tenant pool, want 0", len(tenantPool.batches))
	}
	if got := scopes(t, centralPool); len(got) != 1 || got[0] != nil {
		t.Fatalf("Central on the central pool sent %v, want the BEGIN alone", got)
	}

	if err := db.Tx(WithTenant(context.Background(), "acme"), func(Tx) error { return nil }); err != nil {
		t.Fatalf("Tx: %v", err)
	}
	if len(centralPool.batches) != 1 {
		t.Fatalf("Tx reached the central pool: %d batches there, want 1", len(centralPool.batches))
	}
	q := scope(t, tenantPool)
	if want := []any{DefaultTenantRole, DefaultSetting, "acme"}; !reflect.DeepEqual(q.Arguments, want) {
		t.Fatalf("Tx scope arguments = %v, want %v", q.Arguments, want)
	}
}

// TestCentralPoolCarriesSettings: WithSettings reaches central
// transactions on the central pool, with no role among them.
func TestCentralPoolCarriesSettings(t *testing.T) {
	centralPool := &fakePool{tx: &fakeTx{}}
	db := New(&fakePool{tx: &fakeTx{}}, Config{}, WithCentralPool(centralPool),
		WithSettings(func(context.Context) []Setting { return []Setting{{Name: "app.user_id", Value: "u1"}} }))

	ro := pgx.TxOptions{AccessMode: pgx.ReadOnly}
	if err := db.CentralWithOptions(context.Background(), ro, func(pgx.Tx) error { return nil }); err != nil {
		t.Fatalf("CentralWithOptions: %v", err)
	}
	q := scope(t, centralPool)
	if want := "SELECT set_config($1, $2, true)"; q.SQL != want {
		t.Fatalf("central pool scope = %q, want %q", q.SQL, want)
	}
	if want := []any{"app.user_id", "u1"}; !reflect.DeepEqual(q.Arguments, want) {
		t.Fatalf("central pool scope arguments = %v, want %v", q.Arguments, want)
	}
	if got := centralPool.batches[0].QueuedQueries[0].SQL; got != "begin read only" {
		t.Fatalf("BEGIN statement = %q, want %q", got, "begin read only")
	}
}

// TestCentralPoolScopeFailure: a central-pool scope statement that fails
// rolls the transaction back and says where it failed.
func TestCentralPoolScopeFailure(t *testing.T) {
	boom := errors.New("boom")
	var ops []string
	centralPool := &fakePool{tx: &fakeTx{ops: &ops}, script: []batchResult{{tag: healthyBegin()[0].tag}, {err: boom}}}
	db := New(&fakePool{tx: &fakeTx{}}, Config{}, WithCentralPool(centralPool),
		WithSettings(func(context.Context) []Setting { return []Setting{{Name: "app.user_id", Value: "u1"}} }))

	err := db.Central(context.Background(), func(pgx.Tx) error {
		t.Fatal("the callback ran after the scope failed")
		return nil
	})
	if !errors.Is(err, boom) || !strings.Contains(err.Error(), "central pool") {
		t.Fatalf("Central = %v, want the scope's error naming the central pool", err)
	}
	if !strings.Contains(strings.Join(ops, " "), "rollback") {
		t.Fatalf("the transaction was not rolled back: %v", ops)
	}
}

// TestCentralPoolHookScope: hooks see a central scope with no role.
func TestCentralPoolHookScope(t *testing.T) {
	var scopes []Scope
	hooks := WithHooks(Hooks{
		AfterBegin:   func(_ context.Context, _ pgx.Tx, s Scope) error { scopes = append(scopes, s); return nil },
		BeforeCommit: func(_ context.Context, _ pgx.Tx, s Scope) error { scopes = append(scopes, s); return nil },
		Done:         func(_ context.Context, s Scope, _ error) { scopes = append(scopes, s) },
	})
	db := New(&fakePool{tx: &fakeTx{}}, Config{}, WithCentralPool(&fakePool{tx: &fakeTx{}}), hooks)
	if err := db.Central(context.Background(), func(pgx.Tx) error { return nil }); err != nil {
		t.Fatalf("Central: %v", err)
	}
	if len(scopes) != 3 {
		t.Fatalf("hooks ran %d times, want 3", len(scopes))
	}
	for _, s := range scopes {
		if want := (Scope{Central: true}); s != want {
			t.Fatalf("a hook saw scope %+v, want %+v", s, want)
		}
	}
}

// uncomparablePool is a Pool whose dynamic type cannot be compared.
type uncomparablePool struct {
	*fakePool
	_ []int
}

// TestCentralPoolPairing: New refuses a central pool it cannot use, and
// a central role nothing would switch into.
func TestCentralPoolPairing(t *testing.T) {
	tenant := &fakePool{tx: &fakeTx{}}
	for _, tc := range []struct {
		name string
		cfg  Config
		pool Pool
		want string
	}{
		{"nil pool", Config{}, nil, "nil Pool"},
		{"the tenant pool", Config{}, tenant, "given the tenant pool"},
		{"a central role", Config{CentralRole: "tenant_admin"}, &fakePool{}, "leave CentralRole empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				r := recover()
				if msg, _ := r.(string); !strings.Contains(msg, tc.want) {
					t.Fatalf("New panicked with %v, want a message containing %q", r, tc.want)
				}
			}()
			New(tenant, tc.cfg, WithCentralPool(tc.pool))
		})
	}

	// No central role exists, so a tenant role named like the default
	// central role is not a clash.
	New(tenant, Config{TenantRole: DefaultCentralRole}, WithCentralPool(&fakePool{}))
	// A pool of an uncomparable type is not mistaken for the tenant pool.
	New(uncomparablePool{fakePool: tenant}, Config{}, WithCentralPool(uncomparablePool{fakePool: tenant}))
	// Without a central pool, the check stays.
	if err := (Config{TenantRole: DefaultCentralRole}).Validate(); err == nil {
		t.Fatal("Validate passed a tenant role that is the central role")
	}
}

// TestCentralPoolVerifyRefuses: Verify does not judge a DB with a central
// pool yet, and says so before it reads anything.
func TestCentralPoolVerifyRefuses(t *testing.T) {
	tenantPool, centralPool := &fakePool{tx: &fakeTx{}}, &fakePool{tx: &fakeTx{}}
	db := New(tenantPool, Config{}, WithCentralPool(centralPool))
	report, err := db.VerifyAllWithReport(context.Background(), VerifyOptions{})
	if report != nil || !errors.Is(err, errVerifyCentralPool) {
		t.Fatalf("VerifyAllWithReport = %v, %v; want no report and errVerifyCentralPool", report, err)
	}
	if err := db.Verify(context.Background(), "widgets"); !errors.Is(err, errVerifyCentralPool) {
		t.Fatalf("Verify = %v, want errVerifyCentralPool", err)
	}
	if len(tenantPool.batches)+len(centralPool.batches) != 0 {
		t.Fatal("Verify reached a pool")
	}
}
