// Package tenancytest provides a test harness for applications using
// tenancy: a real PostgreSQL with the reference roles, a fresh database
// per harness, and a rollback mode that turns every tenant transaction
// into a savepoint so tests leave nothing behind.
//
// Importing this package pulls in testcontainers-go; keep it in test
// imports only. When TEST_DATABASE_URL points at a server the harness can
// administer (create roles and databases), that server is reused instead
// of starting a container.
package tenancytest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/Roostly-Family/go-tenancy"
	"github.com/Roostly-Family/go-tenancy/internal/cataloglock"
)

// DB is a test harness: the tenancy.DB plus the pools an application's
// tests need.
type DB struct {
	*tenancy.DB

	// Pool is the application pool (the app_user login) the harness runs
	// on. Tenant transactions run through it exactly as in production.
	Pool *pgxpool.Pool

	// Super connects with the privileges that own the schema. Run your
	// migrations — tables, RLS policies, grants — through it.
	Super *pgxpool.Pool
}

// The reference roles, applied idempotently to the server (roles are
// cluster-global, so a reused server sees them already present).
var roleStatements = []string{
	`DO $do$
BEGIN
	IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'tenant_app') THEN
		CREATE ROLE tenant_app NOLOGIN;
	END IF;
	IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'tenant_admin') THEN
		CREATE ROLE tenant_admin NOLOGIN;
	END IF;
	IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'app_user') THEN
		CREATE ROLE app_user LOGIN PASSWORD 'app_user';
	ELSE
		ALTER ROLE app_user PASSWORD 'app_user';
	END IF;
END
$do$`,
	`GRANT tenant_app, tenant_admin TO app_user`,
	`GRANT USAGE ON SCHEMA public TO tenant_app, tenant_admin`,
}

// provisionRoles applies roleStatements once per server, under the
// server-wide catalog lock: roles are cluster-global, and on a fresh
// server two processes that both pass the "if missing" guard make the
// loser fail with a duplicate key.
func provisionRoles(ctx context.Context, serverDSN string) error {
	return cataloglock.Lock(ctx, serverDSN, func() error {
		conn, err := pgx.Connect(ctx, withDatabase(serverDSN, "postgres"))
		if err != nil {
			return fmt.Errorf("connect maintenance database: %w", err)
		}
		defer conn.Close(ctx)

		for _, stmt := range roleStatements {
			if _, err := conn.Exec(ctx, stmt); err != nil {
				return fmt.Errorf("provision roles %.60q...: %w", stmt, err)
			}
		}
		return nil
	})
}

var (
	startOnce sync.Once
	serverDSN string
	startErr  error
)

// New starts (or reuses) a PostgreSQL server, provisions the reference
// roles once per server, creates a fresh database, and returns a DB
// running against it.
//
// The database is dropped when the test finishes, so every New starts from
// a clean slate: apply your migrations through Super, then exercise the
// tenancy.DB as your application would. New is safe for parallel use: the
// server is shared, the database is not.
//
// Without TEST_DATABASE_URL the harness starts a throwaway container via
// testcontainers-go and needs Docker; with it, the DSN must reach a server
// the harness may create roles and databases on.
func New(tb testing.TB) *DB {
	tb.Helper()
	return newDB(tb, ensureServer(tb))
}

func newDB(tb testing.TB, serverDSN string) *DB {
	tb.Helper()
	ctx := context.Background()

	// Roles were provisioned once per server by ensureServer; this
	// connection only creates the fresh database.
	maintDSN := withDatabase(serverDSN, "postgres")
	maint, err := pgxpool.New(ctx, maintDSN)
	if err != nil {
		tb.Fatalf("tenancytest: connect maintenance database: %v", err)
	}

	dbName := fmt.Sprintf("tenancytest_%s", randomSuffix())
	if _, err := maint.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{dbName}.Sanitize()); err != nil {
		maint.Close()
		tb.Fatalf("tenancytest: create database: %v", err)
	}
	maint.Close()

	// Registered first, so it runs last: the pools close (LIFO) before
	// the database is dropped.
	tb.Cleanup(func() {
		drop, err := pgxpool.New(context.Background(), maintDSN)
		if err != nil {
			tb.Logf("tenancytest: connect to drop database: %v", err)
			return
		}
		defer drop.Close()
		if _, err := drop.Exec(context.Background(),
			"DROP DATABASE IF EXISTS "+pgx.Identifier{dbName}.Sanitize()+" WITH (FORCE)"); err != nil {
			tb.Logf("tenancytest: drop database: %v", err)
		}
	})

	super, err := pgxpool.New(ctx, withDatabase(serverDSN, dbName))
	if err != nil {
		tb.Fatalf("tenancytest: connect superuser pool: %v", err)
	}
	app, err := pgxpool.New(ctx, withCredentials(withDatabase(serverDSN, dbName), "app_user", "app_user"))
	if err != nil {
		super.Close()
		tb.Fatalf("tenancytest: connect application pool: %v", err)
	}
	tb.Cleanup(app.Close)
	tb.Cleanup(super.Close)

	return &DB{
		DB:    tenancy.New(app, tenancy.Config{}),
		Pool:  app,
		Super: super,
	}
}

// Rollback returns a tenancy.DB whose transactions are savepoints inside
// one outer transaction, rolled back when tb finishes. Code calling Tx,
// Central, or Verify works unchanged and still hits real row-level
// security, but nothing it writes persists: the fastest per-test
// isolation for sequential tests.
//
// All transactions share one connection, so tests that need concurrent
// transactions (leak detectors, pool behavior) must use the harness's
// real pool instead. Transaction options are ignored in rollback mode.
func (d *DB) Rollback(tb testing.TB) *tenancy.DB {
	tb.Helper()

	outer, err := d.Pool.Begin(context.Background())
	if err != nil {
		tb.Fatalf("tenancytest: begin rollback transaction: %v", err)
	}
	tb.Cleanup(func() {
		// A fresh context: tb's own is already canceled by the time
		// cleanup runs.
		_ = outer.Rollback(context.Background())
	})

	return tenancy.New(savepointPool{outer: outer}, tenancy.Config{})
}

// savepointPool adapts the outer transaction to tenancy.Pool: every batch
// tenancy sends becomes a savepoint, released or rolled back with the
// tenancy.DB's own commit or rollback.
type savepointPool struct {
	outer pgx.Tx
}

// SendBatch implements tenancy.Pool. tenancy sends two shapes of batch,
// each a transaction begun with pgx.Batch.BeginTx: one with its scope
// statement after it, and one with nothing after it, for the read of the
// roles that begins every verification. The begin becomes a savepoint on
// the outer transaction, and the rest of the batch, when there is one,
// runs inside it. The options are ignored: savepoints have none.
func (p savepointPool) SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	sp, err := p.outer.Begin(ctx)
	if err != nil {
		return pgx.FailedBatchResults(b, err)
	}
	return &savepointBatchResults{
		BatchResults: sp.SendBatch(ctx, &pgx.Batch{QueuedQueries: b.QueuedQueries[1:]}),
		tx:           sp,
		owesBegin:    true,
	}
}

// savepointBatchResults presents the savepoint's batch as the results of
// the BEGIN tenancy asked for: the first read answers BEGIN, which the
// savepoint replaced, and Tx is the savepoint standing in for the
// transaction.
type savepointBatchResults struct {
	pgx.BatchResults
	tx        pgx.Tx
	owesBegin bool // the first read still owes the synthetic BEGIN
}

// errBeginNotARow rejects reading the synthetic BEGIN as a query: tenancy
// reads it with Exec.
var errBeginNotARow = errors.New("tenancytest: rollback mode answers the begin result with Exec")

// Exec implements pgx.BatchResults.
func (br *savepointBatchResults) Exec() (pgconn.CommandTag, error) {
	if br.owesBegin {
		br.owesBegin = false
		return pgconn.NewCommandTag("BEGIN"), nil
	}
	return br.BatchResults.Exec()
}

// Query implements pgx.BatchResults.
func (br *savepointBatchResults) Query() (pgx.Rows, error) {
	if br.owesBegin {
		return nil, errBeginNotARow
	}
	return br.BatchResults.Query()
}

// QueryRow implements pgx.BatchResults.
func (br *savepointBatchResults) QueryRow() pgx.Row {
	if br.owesBegin {
		return errRow{errBeginNotARow}
	}
	return br.BatchResults.QueryRow()
}

// Tx implements pgx.BatchResults.
func (br *savepointBatchResults) Tx() pgx.Tx { return br.tx }

// errRow is a pgx.Row that fails to scan.
type errRow struct{ err error }

func (r errRow) Scan(...any) error { return r.err }

// ensureServer returns the superuser DSN of the test server, resolving it
// and provisioning the reference roles on first use. Role DDL runs under
// the server-wide catalog lock (cataloglock.Lock), so processes sharing a
// server never race on it.
//
// A throwaway container is shared by every test in the process, so it is
// never terminated here: no single test may stop it while others still
// use it, and testing.TB has no hook for the end of the process. The
// testcontainers reaper removes the container once the process has
// exited — unless Ryuk is disabled (TESTCONTAINERS_RYUK_DISABLED=true), in
// which case the container outlives the run.
func ensureServer(tb testing.TB) string {
	tb.Helper()

	startOnce.Do(func() {
		// The terminate function is dropped on purpose; the doc comment
		// says why, and what removes the container instead.
		serverDSN, _, startErr = resolveServer(context.Background(), os.Getenv("TEST_DATABASE_URL"))
		if startErr == nil {
			startErr = provisionRoles(context.Background(), serverDSN)
		}
	})
	if startErr != nil {
		tb.Fatalf("tenancytest: test server not ready (%v); set TEST_DATABASE_URL or start Docker", startErr)
	}
	return serverDSN
}

// resolveServer picks the server a process uses: dsn when it is given,
// otherwise a throwaway container. The returned terminate function stops
// the container; for a given DSN it does nothing.
func resolveServer(ctx context.Context, dsn string) (server string, terminate func(), err error) {
	if dsn != "" {
		return dsn, func() {}, nil
	}
	return startContainer(ctx)
}

// startContainer boots the throwaway server: a PostgreSQL that lives only
// for the process that started it.
func startContainer(ctx context.Context) (dsn string, terminate func(), err error) {
	ctr, err := postgres.RunContainer(ctx,
		testcontainers.WithImage("postgres:17-alpine"),
		postgres.WithDatabase("tenancytest"),
		postgres.WithUsername("postgres"),
		postgres.WithPassword("postgres"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(60*time.Second),
		),
	)
	if err != nil {
		return "", nil, err
	}
	dsn, err = ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		_ = ctr.Terminate(context.Background())
		return "", nil, err
	}
	return dsn, func() { _ = ctr.Terminate(context.Background()) }, nil
}

func randomSuffix() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("tenancytest: rand: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

// withDatabase rewrites the DSN's database, keeping credentials and
// parameters.
func withDatabase(dsn, database string) string {
	u, err := url.Parse(dsn)
	if err != nil {
		panic("tenancytest: parse DSN " + dsn + ": " + err.Error())
	}
	u.Path = "/" + database
	return u.String()
}

// withCredentials rewrites the DSN's user and password.
func withCredentials(dsn, user, password string) string {
	u, err := url.Parse(dsn)
	if err != nil {
		panic("tenancytest: parse DSN " + dsn + ": " + err.Error())
	}
	u.User = url.UserPassword(user, password)
	return u.String()
}
