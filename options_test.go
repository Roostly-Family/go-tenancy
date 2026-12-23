package tenancy

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// TestWithSettingsJoinTheScopeStatement: the extra settings ride in the
// scope statement as bind parameters, for tenant and central
// transactions alike, so they cost no round trip.
func TestWithSettingsJoinTheScopeStatement(t *testing.T) {
	type key struct{}
	settings := WithSettings(func(ctx context.Context) []Setting {
		return []Setting{{"app.user_id", ctx.Value(key{}).(string)}, {"app.request_id", "r-1"}}
	})
	ctx := context.WithValue(WithTenant(context.Background(), "acme"), key{}, "alice")

	pool := &fakePool{tx: &fakeTx{}}
	if err := New(pool, Config{}, settings).Tx(ctx, func(Tx) error { return nil }); err != nil {
		t.Fatalf("Tx: %v", err)
	}
	got := scope(t, pool)
	if want := "SELECT set_config('role', $1, true), set_config($2, $3, true), set_config($4, $5, true), set_config($6, $7, true)"; got.SQL != want {
		t.Fatalf("scope statement = %q, want %q", got.SQL, want)
	}
	if want := []any{DefaultTenantRole, DefaultSetting, "acme", "app.user_id", "alice", "app.request_id", "r-1"}; !reflect.DeepEqual(got.Arguments, want) {
		t.Fatalf("scope args = %v, want %v", got.Arguments, want)
	}

	central := &fakePool{tx: &fakeTx{}}
	if err := New(central, Config{}, settings).Central(ctx, func(pgx.Tx) error { return nil }); err != nil {
		t.Fatalf("Central: %v", err)
	}
	got = scope(t, central)
	if want := "SELECT set_config('role', $1, true), set_config($2, $3, true), set_config($4, $5, true)"; got.SQL != want {
		t.Fatalf("central scope statement = %q, want %q", got.SQL, want)
	}
	if want := []any{DefaultCentralRole, "app.user_id", "alice", "app.request_id", "r-1"}; !reflect.DeepEqual(got.Arguments, want) {
		t.Fatalf("central scope args = %v, want %v", got.Arguments, want)
	}
}

// TestWithSettingsRefusesWhatThePackageOwns: a setting that is no custom
// parameter — role among them — or is the tenant's own fails the
// transaction before anything is sent.
func TestWithSettingsRefusesWhatThePackageOwns(t *testing.T) {
	for _, name := range []string{"role", "search_path", "", "app.tenant_id"} {
		pool := &fakePool{tx: &fakeTx{}}
		db := New(pool, Config{}, WithSettings(func(context.Context) []Setting { return []Setting{{name, "x"}} }))
		err := db.Tx(WithTenant(context.Background(), "acme"), func(Tx) error { return nil })
		if err == nil || !strings.HasPrefix(err.Error(), "tenancy: setting") {
			t.Fatalf("setting %q: %v, want it refused", name, err)
		}
		if len(pool.batches) != 0 {
			t.Fatalf("setting %q: %d batches sent, want none", name, len(pool.batches))
		}
	}
}

// TestHooksRunAroundTheCallback: AfterBegin after the scope and before
// the callback, BeforeCommit after it and before the commit, Done last
// with the call's error; each sees the scope.
func TestHooksRunAroundTheCallback(t *testing.T) {
	var ops []string
	var scopes []Scope
	var done error = errors.New("Done never ran")
	hooks := WithHooks(Hooks{
		AfterBegin: func(_ context.Context, tx pgx.Tx, s Scope) error {
			tx.(managedTx).pgxTx.(*fakeTx).log("after-begin")
			scopes = append(scopes, s)
			return nil
		},
		BeforeCommit: func(_ context.Context, tx pgx.Tx, s Scope) error {
			tx.(managedTx).pgxTx.(*fakeTx).log("before-commit")
			scopes = append(scopes, s)
			return nil
		},
		Done: func(_ context.Context, s Scope, err error) { scopes, done = append(scopes, s), err },
	})
	pool := &fakePool{tx: &fakeTx{ops: &ops}}
	err := New(pool, Config{}, hooks).Tx(WithTenant(context.Background(), "acme"), func(tx Tx) error {
		tx.pgxTx.(*fakeTx).log("fn")
		return nil
	})
	if err != nil || done != nil {
		t.Fatalf("Tx: %v; Done saw %v", err, done)
	}
	if got, want := strings.Join(ops, " "), "close after-begin fn before-commit commit"; got != want {
		t.Fatalf("timeline = %q, want %q", got, want)
	}
	want := Scope{Tenant: "acme", Role: DefaultTenantRole}
	for _, s := range scopes {
		if s != want {
			t.Fatalf("a hook saw scope %+v, want %+v", s, want)
		}
	}

	scopes = nil
	if err := New(&fakePool{tx: &fakeTx{}}, Config{}, hooks).Central(context.Background(), func(pgx.Tx) error { return nil }); err != nil {
		t.Fatalf("Central: %v", err)
	}
	if want := (Scope{Role: DefaultCentralRole, Central: true}); scopes[0] != want {
		t.Fatalf("a central hook saw scope %+v, want %+v", scopes[0], want)
	}
}

// TestHookErrorsRollBack: an AfterBegin error keeps the callback from
// running, a BeforeCommit error keeps the commit from happening, and Done
// sees the error the call returns either way.
func TestHookErrorsRollBack(t *testing.T) {
	boom := errors.New("boom")
	for _, tc := range []struct {
		name  string
		hooks Hooks
		ran   bool
	}{
		{"AfterBegin", Hooks{AfterBegin: func(context.Context, pgx.Tx, Scope) error { return boom }}, false},
		{"BeforeCommit", Hooks{BeforeCommit: func(context.Context, pgx.Tx, Scope) error { return boom }}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var done error
			tc.hooks.Done = func(_ context.Context, _ Scope, err error) { done = err }
			tx := &fakeTx{}
			ran := false
			err := New(&fakePool{tx: tx}, Config{}, WithHooks(tc.hooks)).Tx(WithTenant(context.Background(), "acme"), func(Tx) error {
				ran = true
				return nil
			})
			if !errors.Is(err, boom) || !errors.Is(done, boom) {
				t.Fatalf("Tx returned %v and Done saw %v, want the hook's error", err, done)
			}
			if ran != tc.ran || tx.committed || !tx.rolledBack {
				t.Fatalf("callback ran %v (want %v), committed %v, rolled back %v", ran, tc.ran, tx.committed, tx.rolledBack)
			}
		})
	}
}

// TestDoneSeesAFailedBegin: Done runs for a transaction that never began.
func TestDoneSeesAFailedBegin(t *testing.T) {
	boom := errors.New("no connection")
	var done error
	db := New(&fakePool{err: boom}, Config{}, WithHooks(Hooks{Done: func(_ context.Context, _ Scope, err error) { done = err }}))
	err := db.Tx(WithTenant(context.Background(), "acme"), func(Tx) error { return nil })
	if !errors.Is(err, boom) || !errors.Is(done, boom) {
		t.Fatalf("Tx returned %v and Done saw %v, want the begin's error", err, done)
	}
}

// TestManagedTxRefusesCommitAndRollback: the callback cannot end the
// transaction itself, tenant or central.
func TestManagedTxRefusesCommitAndRollback(t *testing.T) {
	tx := &fakeTx{}
	db := New(&fakePool{tx: tx}, Config{})
	err := db.Tx(WithTenant(context.Background(), "acme"), func(tx Tx) error {
		if err := tx.Commit(context.Background()); !errors.Is(err, ErrManagedTx) {
			t.Fatalf("Commit in the callback: %v, want ErrManagedTx", err)
		}
		if err := tx.Rollback(context.Background()); !errors.Is(err, ErrManagedTx) {
			t.Fatalf("Rollback in the callback: %v, want ErrManagedTx", err)
		}
		return nil
	})
	if err != nil || !tx.committed {
		t.Fatalf("Tx: %v, committed %v; want the package's commit", err, tx.committed)
	}

	central := &fakeTx{}
	err = New(&fakePool{tx: central}, Config{}).Central(context.Background(), func(tx pgx.Tx) error {
		return tx.Commit(context.Background())
	})
	if !errors.Is(err, ErrManagedTx) || central.committed {
		t.Fatalf("Central with a Commit in the callback: %v, committed %v", err, central.committed)
	}
}

// TestRollbackRunsAfterTheContextEnds: a callback whose context was
// cancelled still has its transaction rolled back, within the timeout.
func TestRollbackRunsAfterTheContextEnds(t *testing.T) {
	tx := &fakeTx{}
	db := New(&fakePool{tx: tx}, Config{}, WithRollbackTimeout(time.Second))
	ctx, cancel := context.WithCancel(WithTenant(context.Background(), "acme"))
	err := db.Tx(ctx, func(Tx) error {
		cancel()
		return ctx.Err()
	})
	if !errors.Is(err, context.Canceled) || !tx.rolledBack {
		t.Fatalf("Tx: %v, rolled back %v", err, tx.rolledBack)
	}
	if !tx.rollbackHadDeadline {
		t.Fatal("the rollback ran without a deadline")
	}
}
