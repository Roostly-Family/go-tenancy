// Package cataloglock serializes changes to PostgreSQL's cluster-wide
// catalogs — roles and memberships — across every process sharing a
// server.
package cataloglock

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// key identifies the lock: "GOTEN" in hex.
const key int64 = 0x474F54454E

// maintenanceDatabase is where the lock is taken; every server has it.
const maintenanceDatabase = "postgres"

// Lock runs fn while holding the server's catalog lock.
//
// Roles are cluster-global and CREATE ROLE has no IF NOT EXISTS, so two
// runners that both pass an "if missing" guard before either commits
// make the loser fail with a duplicate key. An advisory lock prevents
// that, but only within one database: it is scoped to the database it is
// taken in, so the same key in two databases excludes nobody. Runners
// connect to different databases — the application's, a test harness's,
// a maintenance session — so the lock is always taken in "postgres",
// which they can all reach. fn uses whatever connections it likes; the
// lock is held on a dedicated connection for its whole duration.
func Lock(ctx context.Context, serverDSN string, fn func() error) error {
	// Parsing keeps every setting of the caller's DSN — host,
	// credentials, TLS — in both URL and keyword/value form.
	cfg, err := pgx.ParseConfig(serverDSN)
	if err != nil {
		return fmt.Errorf("catalog lock: parse DSN: %w", err)
	}
	cfg.Database = maintenanceDatabase

	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return fmt.Errorf("catalog lock: connect %s: %w", maintenanceDatabase, err)
	}
	defer conn.Close(context.WithoutCancel(ctx))

	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", key); err != nil {
		return fmt.Errorf("catalog lock: lock: %w", err)
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", key)
	}()

	return fn()
}
