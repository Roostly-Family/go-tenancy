package tenancy_test

import (
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/Roostly-Family/go-tenancy/internal/cataloglock"
)

// waiterName tags the waiting runner's lock session, so the test can see
// that session blocked in pg_stat_activity.
const waiterName = "cataloglock-test-waiter"

// TestCatalogLockHoldsAcrossDatabases pins the property the first-boot
// fix depends on: two runners whose DSNs point at different databases
// still exclude each other.
//
// `go test ./...` starts every package's binary at once against a server
// that has no reference roles yet, and each runs "create the role if it
// is missing" from its own database. Roles are cluster-wide and CREATE
// ROLE has no IF NOT EXISTS, so two runners that both pass the guard
// before either commits make the loser fail with a duplicate key. An
// advisory lock prevents that — but only within one database: it is
// scoped to the database it is taken in. The suite's first boot failed
// on CI with a lock taken in each runner's own database, and passed on a
// warm local server only because the roles already existed there.
func TestCatalogLockHoldsAcrossDatabases(t *testing.T) {
	requireDB(t)

	reference := superDSN
	maintenance := withDatabase(t, superDSN, "postgres")

	// Either database's runner may be the one holding.
	for _, tc := range []struct{ name, holder, waiter string }{
		{"reference database holds, postgres waits", reference, maintenance},
		{"postgres holds, reference database waits", maintenance, reference},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			waiter := withApplicationName(t, tc.waiter, waiterName)

			holding := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
			t.Cleanup(releaseFn)

			holdResult := make(chan error, 1)
			go func() {
				holdResult <- cataloglock.Lock(ctx, tc.holder, func() error {
					close(holding)
					select {
					case <-release:
					case <-ctx.Done():
					}
					return nil
				})
			}()
			select {
			case <-holding:
			case err := <-holdResult:
				t.Fatalf("the holder could not take the lock: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("the holder never took the lock")
			}

			waitResult := make(chan error, 1)
			go func() {
				waitResult <- cataloglock.Lock(ctx, waiter, func() error { return nil })
			}()

			// The waiter must show up blocked on an advisory lock. That is
			// observed directly rather than inferred from a delay: a
			// runner the lock does not exclude simply finishes.
			for attempt := 0; ; attempt++ {
				select {
				case err := <-waitResult:
					t.Fatalf("a runner whose DSN points at the other database took the lock while it was held (err: %v)", err)
				default:
				}
				var blocked int
				err := superPool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
					WHERE application_name = $1 AND wait_event_type = 'Lock' AND wait_event = 'advisory'`,
					waiterName).Scan(&blocked)
				if err != nil {
					t.Fatalf("read lock waits: %v", err)
				}
				if blocked > 0 {
					break
				}
				if attempt == 500 { // ten seconds
					t.Fatal("the waiting runner never blocked on the lock")
				}
				time.Sleep(20 * time.Millisecond)
			}

			// Releasing lets the waiting runner in.
			releaseFn()
			if err := <-holdResult; err != nil {
				t.Fatalf("the holder: %v", err)
			}
			select {
			case err := <-waitResult:
				if err != nil {
					t.Fatalf("the waiting runner: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the waiting runner never acquired the lock after release")
			}
		})
	}
}

// withDatabase rewrites the DSN's database, keeping everything else.
func withDatabase(t *testing.T, dsn, database string) string {
	t.Helper()
	return rewriteDSN(t, dsn, func(u *url.URL) { u.Path = "/" + database })
}

// withApplicationName adds a runtime parameter to the DSN.
func withApplicationName(t *testing.T, dsn, name string) string {
	t.Helper()
	return rewriteDSN(t, dsn, func(u *url.URL) {
		q := u.Query()
		q.Set("application_name", name)
		u.RawQuery = q.Encode()
	})
}

func rewriteDSN(t *testing.T, dsn string, change func(*url.URL)) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse DSN %q: %v", dsn, err)
	}
	change(u)
	return u.String()
}
