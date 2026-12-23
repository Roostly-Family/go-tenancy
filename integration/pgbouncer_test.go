package tenancy_test

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/Roostly-Family/go-tenancy"
	"github.com/Roostly-Family/go-tenancy/tenancytest"
)

// pgbouncerImage is pinned to a build of PgBouncer 1.26: 1.21 introduced
// max_prepared_statements, which transaction-mode pooling needs to track
// pgx's prepared statements.
const pgbouncerImage = "edoburu/pgbouncer:v1.26.1-p0"

// TestTenantIsolationBehindPgBouncer runs the isolation suite through
// PgBouncer in transaction pooling mode — the topology where session-level
// state is impossible and only transaction-scoped settings survive. This is
// the deployment the package's discipline exists for, proven rather than
// asserted: basic scoping, the default-deny of bare queries, and the
// concurrent leak detector.
func TestTenantIsolationBehindPgBouncer(t *testing.T) {
	requireDB(t)
	ctx := t.Context()

	// This topology needs a locally reachable Docker daemon even when the
	// database itself is remote (TEST_DATABASE_URL). Probe it explicitly —
	// testcontainers' own discovery returns an error when no daemon
	// answers — so the reachability distinction is a checked fact, not an
	// inference from the shape of a later error.
	if _, err := testcontainers.NewDockerClientWithOpts(ctx); err != nil {
		t.Skipf("Docker daemon unreachable (%v); cannot run the pgbouncer topology", err)
	}

	u, err := url.Parse(superDSN)
	if err != nil {
		t.Fatalf("parse super DSN: %v", err)
	}
	dbName := strings.TrimPrefix(u.Path, "/")

	// PgBouncer gets its own generated config: the edoburu entrypoint
	// leaves an existing pgbouncer.ini alone, and the databases line
	// carries the server credentials as plaintext (the only form PgBouncer
	// can use for SCRAM authentication to PostgreSQL). The userlist is a
	// stub for auth_type=trust, which ignores passwords on the client side.
	iniPath := filepath.Join(t.TempDir(), "pgbouncer.ini")
	ini := fmt.Sprintf(`[databases]
%[1]s = host=host.docker.internal port=%[2]s user=%[3]s password=%[4]s

[pgbouncer]
listen_addr = 0.0.0.0
listen_port = 6432
auth_type = trust
auth_file = /etc/pgbouncer/userlist.txt
pool_mode = transaction
max_client_conn = 100
default_pool_size = 10
; PgBouncer 1.21+ tracks prepared statements in transaction mode; pgx's
; extended protocol needs it.
max_prepared_statements = 200
`, dbName, u.Port(), tenancytest.Login, tenancytest.LoginPassword)
	if err := os.WriteFile(iniPath, []byte(ini), 0o644); err != nil {
		t.Fatalf("write pgbouncer.ini: %v", err)
	}
	userlistPath := filepath.Join(t.TempDir(), "userlist.txt")
	if err := os.WriteFile(userlistPath, []byte(fmt.Sprintf("%q %q\n", tenancytest.Login, tenancytest.LoginPassword)), 0o644); err != nil {
		t.Fatalf("write userlist.txt: %v", err)
	}

	req := testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        pgbouncerImage,
			ExposedPorts: []string{"6432/tcp"},
			Files: []testcontainers.ContainerFile{
				{HostFilePath: iniPath, ContainerFilePath: "/etc/pgbouncer/pgbouncer.ini", FileMode: 0o644},
				{HostFilePath: userlistPath, ContainerFilePath: "/etc/pgbouncer/userlist.txt", FileMode: 0o644},
			},
			// host.docker.internal must resolve from inside the container,
			// including on Linux CI runners.
			HostConfigModifier: func(hc *container.HostConfig) {
				hc.ExtraHosts = append(hc.ExtraHosts, "host.docker.internal:host-gateway")
			},
			WaitingFor: wait.ForListeningPort("6432/tcp").WithStartupTimeout(30 * time.Second),
		},
		Started: true,
	}
	pb, err := testcontainers.GenericContainer(ctx, req)
	if err != nil {
		// The daemon was probed reachable above: any boot failure — image
		// pull, port conflict, bad config — is loud. A silent skip would
		// report the isolation proof green without running it.
		t.Fatalf("start pgbouncer container: %v", err)
	}
	// The edoburu entrypoint ignores SIGTERM, so the default 10s
	// graceful-stop wait burns in full. A throwaway proxy needs no grace
	// period: 2 seconds, then SIGKILL.
	t.Cleanup(func() {
		_ = pb.Terminate(context.Background(), testcontainers.StopTimeout(2*time.Second))
	})

	mapped, err := pb.MappedPort(ctx, "6432")
	if err != nil {
		t.Fatalf("mapped port: %v", err)
	}
	pbDSN := fmt.Sprintf("postgres://%s:%s@localhost:%s/%s?sslmode=disable",
		url.QueryEscape(tenancytest.Login), url.QueryEscape(tenancytest.LoginPassword), mapped.Port(), dbName)

	pool := connectWithRetry(t, pbDSN, 15*time.Second)
	bdb := tenancy.New(pool, tenancy.Config{})

	// Basic isolation through the pooler.
	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
	insertVia := func(ten tenancy.TenantID) {
		t.Helper()
		gctx := context.Background()
		if err := bdb.Tx(tenancy.WithTenant(gctx, ten), func(tx tenancy.Tx) error {
			_, err := tx.Exec(gctx, `INSERT INTO widgets (tenant_id, name) VALUES ($1, 'pb')`, string(ten))
			return err
		}); err != nil {
			t.Fatalf("insert for %q through pgbouncer: %v", ten, err)
		}
	}
	insertVia(a)
	insertVia(a)
	insertVia(b)

	for _, tt := range []struct {
		ten   tenancy.TenantID
		count int64
	}{{a, 2}, {b, 1}} {
		var n int64
		gctx := context.Background()
		if err := bdb.Tx(tenancy.WithTenant(gctx, tt.ten), func(tx tenancy.Tx) error {
			return tx.QueryRow(gctx, `SELECT count(*) FROM widgets`).Scan(&n)
		}); err != nil {
			t.Fatalf("count for %q through pgbouncer: %v", tt.ten, err)
		}
		if n != tt.count {
			t.Fatalf("tenant %q sees %d widgets through pgbouncer, want %d", tt.ten, n, tt.count)
		}
	}

	// Bare queries through the pooler stay refused.
	var bare int
	requirePermissionDenied(t, pool.QueryRow(context.Background(), `SELECT count(*) FROM widgets`).Scan(&bare), "bare pool query through pgbouncer")

	// Batch and Scope run through the pooler with the same isolation.
	t.Run("Batch and Scope", func(t *testing.T) {
		gctx := context.Background()
		var batchSeen int64
		batch := &pgx.Batch{}
		batch.Queue(`SELECT count(*) FROM widgets`).QueryRow(func(row pgx.Row) error { return row.Scan(&batchSeen) })
		if err := bdb.ReadOnlyBatch(tenancy.WithTenant(gctx, a), batch).Close(); err != nil {
			t.Fatalf("ReadOnlyBatch through pgbouncer: %v", err)
		}
		if batchSeen != 2 {
			t.Fatalf("Batch saw %d rows for tenant %q through pgbouncer, want 2", batchSeen, a)
		}

		rawTx, err := pool.Begin(gctx)
		if err != nil {
			t.Fatalf("begin raw tx through pgbouncer: %v", err)
		}
		defer rawTx.Rollback(gctx)
		scoped, err := bdb.Scope(tenancy.WithTenant(gctx, b), rawTx)
		if err != nil {
			t.Fatalf("Scope through pgbouncer: %v", err)
		}
		var scopeSeen int64
		if err := scoped.QueryRow(gctx, `SELECT count(*) FROM widgets`).Scan(&scopeSeen); err != nil {
			t.Fatalf("Scope query through pgbouncer: %v", err)
		}
		if scopeSeen != 1 {
			t.Fatalf("Scope saw %d rows for tenant %q through pgbouncer, want 1", scopeSeen, b)
		}
		if err := scoped.Commit(gctx); err != nil {
			t.Fatalf("Scope commit through pgbouncer: %v", err)
		}
	})

	// The leak detector under concurrent load on shared connections.
	const goroutinesPerTenant = 6
	other := map[tenancy.TenantID]tenancy.TenantID{a: b, b: a}

	var wg sync.WaitGroup
	errCh := make(chan error, 2*goroutinesPerTenant)
	for i := 0; i < goroutinesPerTenant; i++ {
		for _, ten := range []tenancy.TenantID{a, b} {
			ten := ten
			wg.Add(1)
			go func() {
				defer wg.Done()
				gctx := context.Background()
				err := bdb.Tx(tenancy.WithTenant(gctx, ten), func(tx tenancy.Tx) error {
					var otherRows int
					if err := tx.QueryRow(gctx, `SELECT count(*) FROM widgets WHERE tenant_id = $1`, string(other[ten])).Scan(&otherRows); err != nil {
						return err
					}
					if otherRows != 0 {
						return fmt.Errorf("LEAK behind pgbouncer: tenant %q saw %d rows of tenant %q", ten, otherRows, other[ten])
					}
					_, err := tx.Exec(gctx, `INSERT INTO widgets (tenant_id, name) VALUES ($1, 'pb-load')`, string(ten))
					return err
				})
				if err != nil {
					errCh <- fmt.Errorf("tenant %q: %w", ten, err)
				}
			}()
		}
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	for _, tt := range []struct {
		ten  tenancy.TenantID
		want int64
	}{{a, 2 + goroutinesPerTenant}, {b, 1 + goroutinesPerTenant}} {
		var got int64
		if err := bdb.Central(context.Background(), func(tx pgx.Tx) error {
			return tx.QueryRow(context.Background(), `SELECT count(*) FROM widgets WHERE tenant_id = $1`, string(tt.ten)).Scan(&got)
		}); err != nil {
			t.Fatalf("central count for %q: %v", tt.ten, err)
		}
		if got != tt.want {
			t.Fatalf("tenant %q ended with %d rows, want %d", tt.ten, got, tt.want)
		}
	}
}

// connectWithRetry retries until the pooler accepts queries: the listening
// port can be up a moment before PgBouncer finishes its own startup.
func connectWithRetry(t *testing.T, dsn string, timeout time.Duration) *pgxpool.Pool {
	t.Helper()
	var lastErr error
	deadline := time.Now().Add(timeout)
	for {
		pool, err := pgxpool.New(context.Background(), dsn)
		if err != nil {
			lastErr = err
		} else {
			var one int
			if qerr := pool.QueryRow(context.Background(), `SELECT 1`).Scan(&one); qerr == nil {
				return pool
			} else {
				lastErr = qerr
			}
			pool.Close()
		}
		if time.Now().After(deadline) {
			t.Fatalf("connect to %s: %v", dsn, lastErr)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// TestPgBouncerWithoutPreparedStatements runs the isolation check behind
// PgBouncer 1.26.1 with max_prepared_statements = 0, recording whether
// pgx's default extended protocol fails and proving QueryExecModeExec
// works cleanly with full isolation.
func TestPgBouncerWithoutPreparedStatements(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	if _, err := testcontainers.NewDockerClientWithOpts(ctx); err != nil {
		t.Skipf("Docker daemon unreachable (%v); cannot run the pgbouncer topology", err)
	}
	u, err := url.Parse(superDSN)
	if err != nil {
		t.Fatalf("parse super DSN: %v", err)
	}
	dbName := strings.TrimPrefix(u.Path, "/")
	iniPath := filepath.Join(t.TempDir(), "pgbouncer.ini")
	ini := fmt.Sprintf(`[databases]
%[1]s = host=host.docker.internal port=%[2]s user=%[3]s password=%[4]s

[pgbouncer]
listen_addr = 0.0.0.0
listen_port = 6432
auth_type = trust
auth_file = /etc/pgbouncer/userlist.txt
pool_mode = transaction
max_client_conn = 50
default_pool_size = 2
max_prepared_statements = 0
`, dbName, u.Port(), tenancytest.Login, tenancytest.LoginPassword)
	if err := os.WriteFile(iniPath, []byte(ini), 0o644); err != nil {
		t.Fatalf("write pgbouncer.ini: %v", err)
	}
	userlistPath := filepath.Join(t.TempDir(), "userlist.txt")
	if err := os.WriteFile(userlistPath, []byte(fmt.Sprintf("%q %q\n", tenancytest.Login, tenancytest.LoginPassword)), 0o644); err != nil {
		t.Fatalf("write userlist.txt: %v", err)
	}
	pb, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        pgbouncerImage,
			ExposedPorts: []string{"6432/tcp"},
			Files: []testcontainers.ContainerFile{
				{HostFilePath: iniPath, ContainerFilePath: "/etc/pgbouncer/pgbouncer.ini", FileMode: 0o644},
				{HostFilePath: userlistPath, ContainerFilePath: "/etc/pgbouncer/userlist.txt", FileMode: 0o644},
			},
			HostConfigModifier: func(hc *container.HostConfig) {
				hc.ExtraHosts = append(hc.ExtraHosts, "host.docker.internal:host-gateway")
			},
			WaitingFor: wait.ForListeningPort("6432/tcp").WithStartupTimeout(30 * time.Second),
		},
		Started: true,
	})
	if err != nil {
		t.Fatalf("start pgbouncer container: %v", err)
	}
	t.Cleanup(func() {
		_ = pb.Terminate(context.Background(), testcontainers.StopTimeout(2*time.Second))
	})
	mapped, err := pb.MappedPort(ctx, "6432")
	if err != nil {
		t.Fatalf("mapped port: %v", err)
	}

	// Default extended protocol fails or warns when max_prepared_statements = 0
	// once two queries reuse pooled server connections.
	defaultDSN := fmt.Sprintf("postgres://%s:%s@localhost:%s/%s?sslmode=disable",
		url.QueryEscape(tenancytest.Login), url.QueryEscape(tenancytest.LoginPassword), mapped.Port(), dbName)
	defaultPool := connectWithRetry(t, defaultDSN, 15*time.Second)
	defer defaultPool.Close()
	defaultDB := tenancy.New(defaultPool, tenancy.Config{})
	a, b := uniqueTenant(t, "pb0a"), uniqueTenant(t, "pb0b")
	var extErr error
	for range 4 {
		extErr = defaultDB.Tx(tenancy.WithTenant(ctx, a), func(tx tenancy.Tx) error {
			var n int64
			return tx.QueryRow(ctx, `SELECT count(*) FROM widgets WHERE tenant_id = $1`, string(a)).Scan(&n)
		})
		if extErr != nil {
			break
		}
	}
	t.Logf("max_prepared_statements=0 default extended protocol err: %v", extErr)

	// QueryExecModeExec (unnamed prepared statements) succeeds and isolates.
	execCfg, err := pgxpool.ParseConfig(defaultDSN)
	if err != nil {
		t.Fatalf("parse exec DSN: %v", err)
	}
	execCfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
	execPool, err := pgxpool.NewWithConfig(ctx, execCfg)
	if err != nil {
		t.Fatalf("connect exec pool: %v", err)
	}
	defer execPool.Close()
	execDB := tenancy.New(execPool, tenancy.Config{})
	for _, ten := range []tenancy.TenantID{a, b} {
		if err := execDB.Tx(tenancy.WithTenant(ctx, ten), func(tx tenancy.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO widgets (tenant_id, name) VALUES ($1, 'pb0')`, string(ten))
			return err
		}); err != nil {
			t.Fatalf("QueryExecModeExec insert for %q: %v", ten, err)
		}
	}
	var seen int64
	if err := execDB.Tx(tenancy.WithTenant(ctx, a), func(tx tenancy.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM widgets WHERE tenant_id IN ($1, $2)`, string(a), string(b)).Scan(&seen)
	}); err != nil || seen != 1 {
		t.Fatalf("QueryExecModeExec tenant a saw %d rows (err %v), want 1", seen, err)
	}
}
