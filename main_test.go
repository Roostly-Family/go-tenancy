package tenancy_test

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/Roostly-Family/go-tenancy"
	"github.com/Roostly-Family/go-tenancy/internal/cataloglock"
)

// The test schema mirrors the reference SQL in the README: two NOLOGIN
// roles (a tenant-scoped one and a central one), a login user that is a
// member of both, an RLS table, and a restrictive policy that keeps the
// bare login user from seeing anything when it bypasses the role switch.
// Statements are applied individually because pgx's extended protocol
// executes one statement per Exec.
var schemaStatements = []string{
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

	`CREATE TABLE IF NOT EXISTS widgets (
		id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		tenant_id text NOT NULL,
		name text NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS widgets_tenant_idx ON widgets (tenant_id, id)`,

	`GRANT USAGE ON SCHEMA public TO tenant_app, tenant_admin`,
	`GRANT SELECT, INSERT, UPDATE, DELETE ON widgets TO tenant_app`,
	`GRANT SELECT ON widgets TO tenant_admin`,

	`ALTER TABLE widgets ENABLE ROW LEVEL SECURITY`,
	`ALTER TABLE widgets FORCE ROW LEVEL SECURITY`,

	`DROP POLICY IF EXISTS tenant_isolation ON widgets`,
	`CREATE POLICY tenant_isolation ON widgets TO tenant_app
		USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
		WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))`,

	`DROP POLICY IF EXISTS central_access ON widgets`,
	`CREATE POLICY central_access ON widgets TO tenant_admin USING (true)`,

	`DROP POLICY IF EXISTS bare_login_deny ON widgets`,
	`CREATE POLICY bare_login_deny ON widgets AS RESTRICTIVE TO app_user USING (false)`,
}

var (
	db          *tenancy.DB
	appPool     *pgxpool.Pool
	superPool   *pgxpool.Pool
	superDSN    string
	appDSN      string
	dbAvailable bool
)

func TestMain(m *testing.M) {
	os.Exit(runMain(m))
}

func runMain(m *testing.M) int {
	ctx := context.Background()

	// Assign the package-level superDSN: the pgbouncer test reads it to
	// find the database's host, port, and name.
	var terminate func()
	var err error
	superDSN, terminate, err = acquireDatabase(ctx)
	if err != nil {
		// The isolation proof is the core of this suite, and a skipped
		// proof reads as a passed one. An unusable test database is a
		// failure, never a skip.
		log.Fatalf("test database unavailable: %v (start Docker, or set TEST_DATABASE_URL to a server the suite may create roles and databases on)", err)
	}
	defer terminate()

	superPool, err = pgxpool.New(ctx, superDSN)
	if err != nil {
		log.Fatalf("connect superuser pool: %v", err)
	}
	defer superPool.Close()

	if err := applySchema(ctx, superPool); err != nil {
		log.Fatalf("apply test schema: %v", err)
	}
	if err := resetTables(ctx, superPool); err != nil {
		log.Fatalf("reset tables: %v", err)
	}

	appDSN = withCredentials(superDSN, "app_user", "app_user")
	appPool, err = pgxpool.New(ctx, appDSN)
	if err != nil {
		log.Fatalf("connect app pool: %v", err)
	}
	defer appPool.Close()

	db = tenancy.New(appPool, tenancy.Config{})
	dbAvailable = true
	return m.Run()
}

// acquireDatabase returns a superuser DSN. With TEST_DATABASE_URL set it
// names a server that outlives the run, such as a shared CI server or a
// local PostgreSQL the suite may administer; otherwise it starts a
// throwaway testcontainer, the default and what a bare `go test` gets.
func acquireDatabase(ctx context.Context) (dsn string, terminate func(), err error) {
	if env := os.Getenv("TEST_DATABASE_URL"); env != "" {
		return env, func() {}, nil
	}

	ctr, err := postgres.RunContainer(ctx,
		testcontainers.WithImage("postgres:17-alpine"),
		postgres.WithDatabase("tenancy"),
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
		_ = ctr.Terminate(ctx)
		return "", nil, err
	}
	return dsn, func() { _ = ctr.Terminate(context.Background()) }, nil
}

// applySchema applies the schema's statements under the server-wide
// catalog lock: the schema creates roles and membership grants, and go
// test runs the packages' test binaries in parallel against the shared
// server — on a fresh one, a concurrent "create if missing" loses with
// a duplicate key.
func applySchema(ctx context.Context, super *pgxpool.Pool) error {
	return cataloglock.Lock(ctx, superDSN, func() error {
		for _, stmt := range schemaStatements {
			if _, err := super.Exec(ctx, stmt); err != nil {
				return fmt.Errorf("statement %.60q...: %w", stmt, err)
			}
		}
		return nil
	})
}

// resetTables empties every public table so the suite's count-based
// assertions see only this run's rows. A throwaway container is always
// fresh; TEST_DATABASE_URL may name a server that outlives the run, and
// against it earlier runs' rows would double every count. Schema objects
// survive: roles, tables, policies, and grants are applied idempotently
// by applySchema.
func resetTables(ctx context.Context, super *pgxpool.Pool) error {
	const stmt = `DO $do$
DECLARE
	t text;
BEGIN
	FOR t IN SELECT tablename FROM pg_tables WHERE schemaname = 'public' LOOP
		EXECUTE format('TRUNCATE TABLE public.%I RESTART IDENTITY CASCADE', t);
	END LOOP;
END
$do$`
	if _, err := super.Exec(ctx, stmt); err != nil {
		return fmt.Errorf("truncate public tables: %w", err)
	}
	return nil
}

// withCredentials rewrites the DSN's user and password, keeping host, port,
// database, and parameters.
func withCredentials(dsn, user, password string) string {
	u, err := url.Parse(dsn)
	if err != nil {
		log.Fatalf("parse DSN %q: %v", dsn, err)
	}
	u.User = url.UserPassword(user, password)
	return u.String()
}

// requireDB skips a test when no test database was prepared.
// acquireDatabase fails loudly instead of leaving that state, so the
// guard is dormant; it stays so that a skip stays a visible skip if the
// startup ever stops failing.
func requireDB(tb testing.TB) {
	tb.Helper()
	if !dbAvailable {
		tb.Skip("no test database available: set TEST_DATABASE_URL or start Docker")
	}
}
