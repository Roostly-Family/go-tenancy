package tenancy_test

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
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
		log.Printf("skipping integration tests: no test database available (%v); set TEST_DATABASE_URL or start Docker", err)
		return m.Run()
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

// acquireDatabase returns a superuser DSN, preferring TEST_DATABASE_URL
// (a persistent local container started with `make testdb`) and falling
// back to a throwaway testcontainer.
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

func applySchema(ctx context.Context, super *pgxpool.Pool) error {
	for _, stmt := range schemaStatements {
		if _, err := super.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("statement %.60q...: %w", stmt, err)
		}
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

func requireDB(t *testing.T) {
	t.Helper()
	if !dbAvailable {
		t.Skip("no test database available: set TEST_DATABASE_URL or start Docker")
	}
}

// uniqueTenant derives a tenant ID from the test name, so tests never
// interfere with each other or with earlier runs against a persistent
// container.
func uniqueTenant(t *testing.T, suffix string) tenancy.TenantID {
	t.Helper()
	return tenancy.TenantID(t.Name() + "-" + suffix)
}

func insertWidget(ctx context.Context, t *testing.T, id tenancy.TenantID, name string) int64 {
	t.Helper()
	var pk int64
	err := db.Tx(tenancy.WithTenant(ctx, id), func(tx tenancy.Tx) error {
		return tx.QueryRow(ctx,
			`INSERT INTO widgets (tenant_id, name) VALUES ($1, $2) RETURNING id`,
			string(id), name).Scan(&pk)
	})
	if err != nil {
		t.Fatalf("insert widget for %q: %v", id, err)
	}
	return pk
}

// tenantCount counts widgets as the tenant itself sees them.
func tenantCount(ctx context.Context, t *testing.T, id tenancy.TenantID) int64 {
	t.Helper()
	var n int64
	err := db.Tx(tenancy.WithTenant(ctx, id), func(tx tenancy.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM widgets`).Scan(&n)
	})
	if err != nil {
		t.Fatalf("count widgets for %q: %v", id, err)
	}
	return n
}

// centralCount counts a tenant's widgets through the central role, which
// sees every tenant's rows.
func centralCount(ctx context.Context, t *testing.T, id tenancy.TenantID) int64 {
	t.Helper()
	var n int64
	err := db.Central(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM widgets WHERE tenant_id = $1`, string(id)).Scan(&n)
	})
	if err != nil {
		t.Fatalf("central count for %q: %v", id, err)
	}
	return n
}

func TestTenantSeesOnlyOwnRows(t *testing.T) {
	requireDB(t)
	ctx := t.Context()

	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
	insertWidget(ctx, t, a, "a1")
	insertWidget(ctx, t, a, "a2")
	insertWidget(ctx, t, b, "b1")

	if got := tenantCount(ctx, t, a); got != 2 {
		t.Fatalf("tenant a sees %d widgets, want 2", got)
	}
	if got := tenantCount(ctx, t, b); got != 1 {
		t.Fatalf("tenant b sees %d widgets, want 1", got)
	}
}

func TestCrossTenantReadReturnsNoRows(t *testing.T) {
	requireDB(t)
	ctx := t.Context()

	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
	pk := insertWidget(ctx, t, a, "a1")

	err := db.Tx(tenancy.WithTenant(ctx, b), func(tx tenancy.Tx) error {
		var name string
		return tx.QueryRow(ctx, `SELECT name FROM widgets WHERE id = $1`, pk).Scan(&name)
	})
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("cross-tenant read: got %v, want pgx.ErrNoRows (the row must not exist for tenant b)", err)
	}
}

func TestCrossTenantUpdateAffectsZeroRows(t *testing.T) {
	requireDB(t)
	ctx := t.Context()

	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
	pk := insertWidget(ctx, t, a, "a1")

	var tag pgconn.CommandTag
	err := db.Tx(tenancy.WithTenant(ctx, b), func(tx tenancy.Tx) error {
		var err error
		tag, err = tx.Exec(ctx, `UPDATE widgets SET name = 'stolen' WHERE id = $1`, pk)
		return err
	})
	if err != nil {
		t.Fatalf("cross-tenant update: %v", err)
	}
	if tag.RowsAffected() != 0 {
		t.Fatalf("cross-tenant update touched %d rows, want 0", tag.RowsAffected())
	}
	if centralCount(ctx, t, a) != 1 {
		t.Fatal("row disappeared: a cross-tenant update must not delete or alter another tenant's row")
	}
}

func TestCrossTenantInsertIsRejected(t *testing.T) {
	requireDB(t)
	ctx := t.Context()

	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")

	err := db.Tx(tenancy.WithTenant(ctx, b), func(tx tenancy.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO widgets (tenant_id, name) VALUES ($1, 'forged')`, string(a))
		return err
	})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("cross-tenant insert: got %v, want RLS policy violation 42501", err)
	}
	if centralCount(ctx, t, a) != 0 {
		t.Fatal("a forged row landed in tenant a's data")
	}
}

func TestMissingTenantIsLoud(t *testing.T) {
	requireDB(t)

	// A pool rigged to fail if the database is ever touched.
	db := tenancy.New(bombPool{}, tenancy.Config{})
	err := db.Tx(t.Context(), func(tenancy.Tx) error { return nil })
	if !errors.Is(err, tenancy.ErrNoTenant) {
		t.Fatalf("got %v, want ErrNoTenant without touching the database", err)
	}
}

// bombPool fails every BeginTx, proving that code paths which should not
// reach the database never do.
type bombPool struct{}

func (bombPool) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	return nil, errors.New("bombPool: the database was reached")
}

func TestBareLoginRoleSeesNothing(t *testing.T) {
	requireDB(t)
	ctx := t.Context()

	a := uniqueTenant(t, "a")
	insertWidget(ctx, t, a, "a1")
	insertWidget(ctx, t, a, "a2")

	// A query straight off the pool, as the login user with no role switch
	// and no tenant: the restrictive bare_login_deny policy must return
	// zero rows. This is the safety net for code that bypasses the package.
	var n int
	if err := appPool.QueryRow(ctx, `SELECT count(*) FROM widgets`).Scan(&n); err != nil {
		t.Fatalf("bare pool query: %v", err)
	}
	if n != 0 {
		t.Fatalf("bare login user saw %d widgets, want 0", n)
	}

	// The tenant role without a tenant setting is default-deny too.
	tx, err := appPool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE tenant_app`); err != nil {
		t.Fatalf("set role: %v", err)
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM widgets`).Scan(&n); err != nil {
		t.Fatalf("role-scoped query: %v", err)
	}
	if n != 0 {
		t.Fatalf("tenant role with no tenant saw %d widgets, want 0", n)
	}
}

func TestNoTenantInheritanceOnConnectionReuse(t *testing.T) {
	requireDB(t)
	ctx := t.Context()

	a := uniqueTenant(t, "a")
	for i := 0; i < 5; i++ {
		insertWidget(ctx, t, a, fmt.Sprintf("a%d", i))
	}

	// After several tenant transactions, a connection from the same pool
	// with the tenant role but no tenant setting must see nothing: the
	// tenant died with the transaction that set it.
	tx, err := appPool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE tenant_app`); err != nil {
		t.Fatalf("set role: %v", err)
	}
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM widgets`).Scan(&n); err != nil {
		t.Fatalf("query: %v", err)
	}
	if n != 0 {
		t.Fatalf("a reused connection inherited tenant %q: saw %d rows", a, n)
	}
	if got := centralCount(ctx, t, a); got != 5 {
		t.Fatalf("central count = %d, want 5: rows must all belong to their own tenant", got)
	}
}

func TestCentralSeesAllTenants(t *testing.T) {
	requireDB(t)
	ctx := t.Context()

	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
	insertWidget(ctx, t, a, "a1")
	insertWidget(ctx, t, b, "b1")

	var total int64
	err := db.Central(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM widgets WHERE tenant_id IN ($1, $2)`,
			string(a), string(b)).Scan(&total)
	})
	if err != nil {
		t.Fatalf("central count: %v", err)
	}
	if total != 2 {
		t.Fatalf("central saw %d widgets, want 2", total)
	}
}

func TestCentralAggregatesAcrossTenants(t *testing.T) {
	requireDB(t)
	ctx := t.Context()

	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
	insertWidget(ctx, t, a, "a1")
	insertWidget(ctx, t, a, "a2")
	insertWidget(ctx, t, b, "b1")

	type row struct {
		tenant string
		n      int64
	}
	var rows []row
	err := db.Central(ctx, func(tx pgx.Tx) error {
		rs, err := tx.Query(ctx,
			`SELECT tenant_id, count(*) FROM widgets WHERE tenant_id IN ($1, $2) GROUP BY tenant_id`,
			string(a), string(b))
		if err != nil {
			return err
		}
		defer rs.Close()
		for rs.Next() {
			var r row
			if err := rs.Scan(&r.tenant, &r.n); err != nil {
				return err
			}
			rows = append(rows, r)
		}
		return rs.Err()
	})
	if err != nil {
		t.Fatalf("central aggregate: %v", err)
	}
	if len(rows) != 2 || rows[0].n != 2 || rows[1].n != 1 {
		t.Fatalf("central GROUP BY returned %v, want 2 rows of [2 1]", rows)
	}
}

func TestTxRollbackOnCallbackError(t *testing.T) {
	requireDB(t)
	ctx := t.Context()

	a := uniqueTenant(t, "a")
	insertWidget(ctx, t, a, "committed")

	err := db.Tx(tenancy.WithTenant(ctx, a), func(tx tenancy.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO widgets (tenant_id, name) VALUES ($1, 'rolled-back')`, string(a)); err != nil {
			return err
		}
		return errors.New("abort")
	})
	if err == nil || err.Error() != "abort" {
		t.Fatalf("Tx must return the callback's error, got %v", err)
	}
	if got := tenantCount(ctx, t, a); got != 1 {
		t.Fatalf("tenant a has %d widgets after rollback, want 1", got)
	}
}

func TestForEachTenantVisitsEveryTenant(t *testing.T) {
	requireDB(t)

	ids := []tenancy.TenantID{uniqueTenant(t, "a"), uniqueTenant(t, "b"), uniqueTenant(t, "c")}
	var visited []tenancy.TenantID
	err := db.ForEachTenant(t.Context(), ids, func(ctx context.Context, tx tenancy.Tx) error {
		// Context and transaction agree on the tenant, and Tx works on
		// the context ForEachTenant built.
		id, err := tenancy.FromContext(ctx)
		if err != nil {
			return err
		}
		if tx.Tenant() != id {
			return fmt.Errorf("callback tenant %q does not match context tenant %q", tx.Tenant(), id)
		}
		visited = append(visited, id)
		_, err = tx.Exec(ctx, `INSERT INTO widgets (tenant_id, name) VALUES ($1, $1)`, string(id))
		return err
	})
	if err != nil {
		t.Fatalf("ForEachTenant: %v", err)
	}
	if len(visited) != len(ids) {
		t.Fatalf("visited %d tenants, want %d", len(visited), len(ids))
	}
	for _, id := range ids {
		if got := centralCount(t.Context(), t, id); got != 1 {
			t.Fatalf("tenant %q has %d widgets, want 1", id, got)
		}
	}
}

func TestConcurrentTenantsDoNotLeak(t *testing.T) {
	requireDB(t)

	const goroutinesPerTenant = 8
	const insertsPerGoroutine = 5

	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
	other := map[tenancy.TenantID]tenancy.TenantID{a: b, b: a}

	var wg sync.WaitGroup
	errCh := make(chan error, 2*goroutinesPerTenant)

	for i := 0; i < goroutinesPerTenant; i++ {
		for _, ten := range []tenancy.TenantID{a, b} {
			ten := ten
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx := tenancy.WithTenant(context.Background(), ten)
				for j := 0; j < insertsPerGoroutine; j++ {
					err := db.Tx(ctx, func(tx tenancy.Tx) error {
						if _, err := tx.Exec(ctx,
							`INSERT INTO widgets (tenant_id, name) VALUES ($1, $2)`,
							string(ten), fmt.Sprintf("w%d", j)); err != nil {
							return err
						}
						// The leak detector: the other tenant's rows must
						// be invisible even while both tenants insert
						// concurrently on shared connections.
						var otherRows int
						if err := tx.QueryRow(ctx,
							`SELECT count(*) FROM widgets WHERE tenant_id = $1`,
							string(other[ten])).Scan(&otherRows); err != nil {
							return err
						}
						if otherRows != 0 {
							return fmt.Errorf("LEAK: tenant %q saw %d rows of tenant %q", ten, otherRows, other[ten])
						}
						return nil
					})
					if err != nil {
						errCh <- fmt.Errorf("tenant %q: %w", ten, err)
						return
					}
				}
			}()
		}
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	want := int64(goroutinesPerTenant * insertsPerGoroutine)
	if got := centralCount(t.Context(), t, a); got != want {
		t.Fatalf("tenant a ended with %d widgets, want %d", got, want)
	}
	if got := centralCount(t.Context(), t, b); got != want {
		t.Fatalf("tenant b ended with %d widgets, want %d", got, want)
	}
}

func TestMiddlewareEndToEnd(t *testing.T) {
	requireDB(t)

	tenant := uniqueTenant(t, "a")
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := db.Tx(r.Context(), func(tx tenancy.Tx) error {
			_, err := tx.Exec(r.Context(),
				`INSERT INTO widgets (tenant_id, name) VALUES ($1, 'from-handler')`, string(tx.Tenant()))
			return err
		}); err != nil {
			http.Error(w, "server error", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	handler := tenancy.Middleware(tenancy.Header("X-Tenant-ID"))(next)

	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Tenant-ID", string(tenant))
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("handler status %d, want 200", w.Code)
	}
	if got := centralCount(t.Context(), t, tenant); got != 1 {
		t.Fatalf("handler wrote %d widgets, want 1", got)
	}

	// Without a tenant the request is answered 404 and nothing is written.
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("request without tenant: status %d, want 404", w.Code)
	}
	if got := centralCount(t.Context(), t, tenant); got != 1 {
		t.Fatalf("request without tenant changed the widget count to %d, want 1", got)
	}
}

// execSchema runs fixture statements as the superuser and registers a
// cleanup that reverses them.
func execSchema(t *testing.T, cleanupStmts, setupStmts []string) {
	t.Helper()
	for _, stmt := range setupStmts {
		if _, err := superPool.Exec(t.Context(), stmt); err != nil {
			t.Fatalf("fixture statement %.60q...: %v", stmt, err)
		}
	}
	t.Cleanup(func() {
		for _, stmt := range cleanupStmts {
			_, _ = superPool.Exec(context.Background(), stmt)
		}
	})
}

func TestVerifyPassesOnReferenceSchema(t *testing.T) {
	requireDB(t)
	ctx := t.Context()

	// At least one row, so the dynamic end-to-end probes run too.
	insertWidget(ctx, t, uniqueTenant(t, "a"), "probe-row")

	if err := db.Verify(ctx, "widgets"); err != nil {
		t.Fatalf("Verify on a correct schema failed: %v", err)
	}
}

func TestVerifyDetectsSuperuserConnection(t *testing.T) {
	requireDB(t)

	superDB := tenancy.New(superPool, tenancy.Config{})
	err := superDB.Verify(t.Context(), "widgets")
	if err == nil || !strings.Contains(err.Error(), "superuser") {
		t.Fatalf("Verify must reject superuser connections, got %v", err)
	}
}

func TestVerifyDetectsMissingRLS(t *testing.T) {
	requireDB(t)

	execSchema(t,
		[]string{`DROP TABLE IF EXISTS verify_no_rls`},
		[]string{
			`CREATE TABLE verify_no_rls (id bigint, tenant_id text NOT NULL)`,
			`GRANT SELECT ON verify_no_rls TO tenant_app, tenant_admin`,
			`INSERT INTO verify_no_rls (id, tenant_id) VALUES (1, 'someone')`,
		})

	err := db.Verify(t.Context(), "verify_no_rls")
	if err == nil || !strings.Contains(err.Error(), "row level security is not enabled") {
		t.Fatalf("Verify must detect missing RLS, got %v", err)
	}
}

func TestVerifyDetectsPublicPolicy(t *testing.T) {
	requireDB(t)

	execSchema(t,
		[]string{`DROP TABLE IF EXISTS verify_public`},
		[]string{
			`CREATE TABLE verify_public (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, tenant_id text NOT NULL)`,
			`GRANT SELECT ON verify_public TO tenant_app, tenant_admin`,
			`ALTER TABLE verify_public ENABLE ROW LEVEL SECURITY`,
			`ALTER TABLE verify_public FORCE ROW LEVEL SECURITY`,
			`CREATE POLICY bad_public ON verify_public TO PUBLIC
				USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))`,
			`INSERT INTO verify_public (tenant_id) VALUES ('someone')`,
		})

	err := db.Verify(t.Context(), "verify_public")
	if err == nil || !strings.Contains(err.Error(), "TO PUBLIC") {
		t.Fatalf("Verify must detect a PUBLIC policy, got %v", err)
	}
}

func TestRoleSwitchRequiresMembership(t *testing.T) {
	requireDB(t)

	execSchema(t,
		[]string{`DROP ROLE IF EXISTS verify_ungranted_role`},
		[]string{
			`DO $do$ BEGIN
				IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'verify_ungranted_role') THEN
					CREATE ROLE verify_ungranted_role NOLOGIN;
				END IF;
			END $do$`,
		})

	// set_config('role', ...) goes through the same membership rules as
	// SET ROLE: a role the login user was never granted is a loud error,
	// not a silent skip past the policies.
	badDB := tenancy.New(appPool, tenancy.Config{TenantRole: "verify_ungranted_role"})
	err := badDB.Tx(tenancy.WithTenant(t.Context(), uniqueTenant(t, "a")), func(tx tenancy.Tx) error { return nil })
	if err == nil {
		t.Fatal("switching into a role the login user is not a member of must fail loudly, not skip")
	}
}

func TestVerifyDetectsUngrantedRole(t *testing.T) {
	requireDB(t)

	execSchema(t,
		[]string{`DROP ROLE IF EXISTS verify_ungranted`},
		[]string{
			`DO $do$ BEGIN
				IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'verify_ungranted') THEN
					CREATE ROLE verify_ungranted NOLOGIN;
				END IF;
			END $do$`,
		})

	badDB := tenancy.New(appPool, tenancy.Config{TenantRole: "verify_ungranted"})
	err := badDB.Verify(t.Context(), "widgets")
	if err == nil || !strings.Contains(err.Error(), "not granted") {
		t.Fatalf("Verify must detect a role the login user cannot switch to, got %v", err)
	}
}

func TestVerifyDetectsMissingTable(t *testing.T) {
	requireDB(t)

	err := db.Verify(t.Context(), "verify_missing_table")
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("Verify must detect a missing table, got %v", err)
	}
}

func TestTxReadOnly(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	tenant := uniqueTenant(t, "a")
	ro := pgx.TxOptions{AccessMode: pgx.ReadOnly}

	// Reads work in a read-only transaction.
	var n int64
	err := db.TxWithOptions(tenancy.WithTenant(ctx, tenant), ro, func(tx tenancy.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM widgets`).Scan(&n)
	})
	if err != nil || n != 0 {
		t.Fatalf("read-only select: count=%d err=%v, want 0 and nil", n, err)
	}

	// The database rejects writes outright (SQLSTATE 25006).
	err = db.TxWithOptions(tenancy.WithTenant(ctx, tenant), ro, func(tx tenancy.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO widgets (tenant_id, name) VALUES ($1, 'x')`, string(tenant))
		return err
	})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "25006" {
		t.Fatalf("read-only insert: got %v, want SQLSTATE 25006", err)
	}
	if centralCount(ctx, t, tenant) != 0 {
		t.Fatal("a rejected write must leave no rows behind")
	}
}
