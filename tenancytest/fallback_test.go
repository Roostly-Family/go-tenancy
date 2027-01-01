package tenancytest

import (
	"testing"

	"github.com/testcontainers/testcontainers-go"

	"github.com/Roostly-Family/go-tenancy"
)

// TestResolveServerBootsContainer covers the path every caller gets by
// default: no TEST_DATABASE_URL, so a throwaway container. It takes that
// path directly, so it still runs when the variable is set (a developer
// or CI pointing the suite at a shared server).
func TestResolveServerBootsContainer(t *testing.T) {
	if testing.Short() {
		t.Skip("boots PostgreSQL; skipped under -short")
	}
	ctx := t.Context()

	t.Run("a given DSN is used as is", func(t *testing.T) {
		const dsn = "postgres://user:pass@example.invalid:5432/db"
		got, terminate, err := resolveServer(ctx, dsn)
		if err != nil || got != dsn {
			t.Fatalf("resolveServer with a DSN: got %q, %v", got, err)
		}
		terminate() // a no-op for a given DSN
	})

	t.Run("no DSN boots a throwaway server", func(t *testing.T) {
		// This is the default path: without a reachable Docker daemon
		// there is no test database, which is a failure, not a skip.
		if _, err := testcontainers.NewDockerClientWithOpts(ctx); err != nil {
			t.Fatalf("Docker daemon unreachable (%v); cannot boot the throwaway server", err)
		}
		ctx := t.Context()

		dsn, terminate, err := resolveServer(ctx, "")
		if err != nil {
			t.Fatalf("boot the throwaway server: %v", err)
		}
		t.Cleanup(terminate)

		// A fresh server has no roles. Provisioning creates them, and a
		// second run — every process sharing a server does it — is a
		// no-op.
		for _, run := range []string{"first", "second"} {
			if err := provisionRoles(ctx, dsn, tenancy.Config{}); err != nil {
				t.Fatalf("provision roles (%s run): %v", run, err)
			}
		}

		// And the harness works on it end to end.
		h, closeDB, err := openDB(ctx, dsn, tenancy.Config{}, nil, "", CopyStrategyDefault)
		if err != nil {
			t.Fatalf("open a harness database: %v", err)
		}
		t.Cleanup(closeDB)
		err = h.Tx(tenancy.WithTenant(ctx, "fallback-tenant"), func(tx tenancy.Tx) error {
			_, err := tx.Exec(ctx, `SELECT 1`)
			return err
		})
		if err != nil {
			t.Fatalf("tenant transaction on the throwaway server: %v", err)
		}
	})
}
