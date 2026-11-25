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
	"sync/atomic"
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

// TestHostileTenantIDIsInert proves that client-controlled tenant IDs are
// inert data at every layer they cross: the context, the set_config
// parameter, the RLS equality check, and the raw resolver surface. A
// tenant ID carrying an injection payload, a near-miss of another
// tenant's ID, or a pathological shape can only ever see rows stored
// under exactly that byte sequence — nothing is parsed, nothing executes.
func TestHostileTenantIDIsInert(t *testing.T) {
	requireDB(t)
	ctx := t.Context()

	victim := uniqueTenant(t, "victim")
	insertWidget(ctx, t, victim, "secret")

	// The classic injection payload as the tenant ID itself.
	hostile := tenancy.TenantID(`Robert'); DROP TABLE widgets;--'`)
	insertWidget(ctx, t, hostile, "mine")

	// The hostile tenant sees exactly its own row: the payload is data.
	if got := tenantCount(ctx, t, hostile); got != 1 {
		t.Fatalf("injection-payload tenant sees %d widgets, want exactly its own 1", got)
	}
	if got := tenantCount(ctx, t, victim); got != 1 {
		t.Fatalf("victim sees %d widgets, want 1", got)
	}

	// Near-miss IDs — the victim's name wrapped in quotes or whitespace —
	// match nothing: the comparison is exact, there is no parsing.
	for _, near := range []string{
		`"` + string(victim) + `"`,
		`'` + string(victim) + `'`,
		" " + string(victim),
		string(victim) + " ",
	} {
		if got := tenantCount(ctx, t, tenancy.TenantID(near)); got != 0 {
			t.Fatalf("near-miss tenant %q sees %d widgets, want 0", near, got)
		}
	}

	// Pathological shapes: unicode and a 10KB ID.
	for _, weird := range []tenancy.TenantID{
		"tenant-租户-🙂",
		tenancy.TenantID(strings.Repeat("x", 10_000)),
	} {
		if got := tenantCount(ctx, t, weird); got != 0 {
			t.Fatalf("unicode or oversized tenant ID sees %d widgets, want 0", got)
		}
	}

	// The payload executed as SQL would have dropped the table: it did not.
	if centralCount(ctx, t, victim) != 1 || centralCount(ctx, t, hostile) != 1 {
		t.Fatal("the widgets table did not survive the payload intact")
	}

	// The same payload through the client-facing surface: a raw header
	// resolver with no validation. Defense in depth — hostile data stays
	// inert even when nobody checked it.
	handler := tenancy.Middleware(tenancy.Header("X-Tenant-ID"))(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			var seen int64
			err := db.Tx(r.Context(), func(tx tenancy.Tx) error {
				if tx.Tenant() != hostile {
					t.Errorf("middleware resolved tenant %q, want the exact payload", tx.Tenant())
				}
				return tx.QueryRow(r.Context(), `SELECT count(*) FROM widgets`).Scan(&seen)
			})
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			fmt.Fprint(w, seen)
		}))

	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("X-Tenant-ID", string(hostile))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK || w.Body.String() != "1" {
		t.Fatalf("raw-header resolver: status %d body %q, want 200 and 1 (its own row only)", w.Code, w.Body.String())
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

// bombPool fails every batch, proving that code paths which should not
// reach the database never do.
type bombPool struct{}

func (bombPool) SendBatch(_ context.Context, b *pgx.Batch) pgx.BatchResults {
	return pgx.FailedBatchResults(b, errors.New("bombPool: the database was reached"))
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
		// ORDER BY makes the positional assertion below deterministic;
		// GROUP BY output order is otherwise unspecified.
		rs, err := tx.Query(ctx,
			`SELECT tenant_id, count(*) FROM widgets WHERE tenant_id IN ($1, $2) GROUP BY tenant_id ORDER BY tenant_id`,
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

	// It is said once. A superuser holds everything on every table by
	// definition, and repeating that per table would only suggest
	// revokes that do not exist.
	for _, repeated := range []string{"can TRUNCATE", "owns", "holds the privileges of the owner"} {
		if strings.Contains(err.Error(), repeated) {
			t.Fatalf("Verify must not report a superuser against each table as well, got %v", err)
		}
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
	if !strings.Contains(err.Error(), `set tenant scope (role "verify_ungranted_role")`) {
		t.Fatalf("Tx returned %v, want the scope failure with its context", err)
	}

	// The failed scope costs no connection: it is rolled back, where a
	// transaction left open would have made the pool destroy the
	// connection. On a pool with a single connection, the next transaction
	// still runs on that same connection.
	pool := singleConnPool(t)
	tenant := uniqueTenant(t, "a")
	goodDB := tenancy.New(pool, tenancy.Config{})
	if err := goodDB.Tx(tenancy.WithTenant(t.Context(), tenant), func(tx tenancy.Tx) error { return nil }); err != nil {
		t.Fatalf("warm transaction: %v", err)
	}
	badDB = tenancy.New(pool, tenancy.Config{TenantRole: "verify_ungranted_role"})
	if err := badDB.Tx(tenancy.WithTenant(t.Context(), tenant), func(tx tenancy.Tx) error { return nil }); err == nil {
		t.Fatal("switching into a role the login user is not a member of must fail loudly, not skip")
	}
	waitForReleasedConnections(t, pool)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var n int64
	if err := goodDB.Tx(tenancy.WithTenant(ctx, tenant), func(tx tenancy.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM widgets`).Scan(&n)
	}); err != nil {
		t.Fatalf("transaction after a failed scope: %v", err)
	}
	if got := pool.Stat().NewConnsCount(); got != 1 {
		t.Fatalf("the pool created %d connections, want 1: the failed scope cost a connection", got)
	}
}

// singleConnPool returns an application pool with exactly one connection.
// A failure on it either leaves that connection reusable or forces the
// pool to replace it, and NewConnsCount tells the two apart.
func singleConnPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(appDSN)
	if err != nil {
		t.Fatalf("parse app DSN: %v", err)
	}
	cfg.MinConns, cfg.MaxConns = 1, 1
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("connect pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// TestBeginCancellationReleasesConnection: a context that dies while the
// transaction is being begun fails the way a canceled query does — fn
// never runs and the cause is reachable — and leaves no connection
// behind.
func TestBeginCancellationReleasesConnection(t *testing.T) {
	requireDB(t)
	tenant := uniqueTenant(t, "a")

	t.Run("before a connection is acquired", func(t *testing.T) {
		db := tenancy.New(appPool, tenancy.Config{})
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		err := db.Tx(tenancy.WithTenant(ctx, tenant), func(tx tenancy.Tx) error {
			t.Error("fn must not run")
			return nil
		})
		if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "begin transaction") {
			t.Fatalf("Tx returned %v, want the canceled begin with its context", err)
		}
	})

	t.Run("after a connection is acquired", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)

		// The tracer cancels the context the moment the batch starts, so
		// the begin fails on a connection the pool has already handed out.
		cfg, err := pgxpool.ParseConfig(appDSN)
		if err != nil {
			t.Fatalf("parse app DSN: %v", err)
		}
		cfg.MinConns, cfg.MaxConns = 1, 1
		cfg.ConnConfig.Tracer = newCancelOnBatchStart(cancel)
		pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
		if err != nil {
			t.Fatalf("connect pool: %v", err)
		}
		t.Cleanup(pool.Close)
		db := tenancy.New(pool, tenancy.Config{})

		err = db.Tx(tenancy.WithTenant(ctx, tenant), func(tx tenancy.Tx) error {
			t.Error("fn must not run")
			return nil
		})
		if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "begin transaction") {
			t.Fatalf("Tx returned %v, want the canceled begin with its context", err)
		}

		// No connection stays acquired, and the pool keeps serving.
		waitForReleasedConnections(t, pool)
		var n int64
		if err := db.Tx(tenancy.WithTenant(t.Context(), tenant), func(tx tenancy.Tx) error {
			return tx.QueryRow(t.Context(), `SELECT count(*) FROM widgets`).Scan(&n)
		}); err != nil {
			t.Fatalf("transaction after a canceled begin: %v", err)
		}
	})
}

// cancelOnBatchStart cancels the first batch it sees, at the moment the
// batch starts, and leaves queries alone. pgxpool's configuration takes a
// pgx.QueryTracer; pgx picks up the batch tracing from the same value.
type cancelOnBatchStart struct {
	cancel func()
	armed  atomic.Bool
}

func newCancelOnBatchStart(cancel func()) *cancelOnBatchStart {
	tr := &cancelOnBatchStart{cancel: cancel}
	tr.armed.Store(true)
	return tr
}

func (*cancelOnBatchStart) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (*cancelOnBatchStart) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (tr *cancelOnBatchStart) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	if tr.armed.CompareAndSwap(true, false) {
		tr.cancel()
	}
	return ctx
}

func (*cancelOnBatchStart) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}

func (*cancelOnBatchStart) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

// waitForReleasedConnections gives pgxpool a moment to finalize its
// asynchronous release, then requires that nothing is still acquired.
func waitForReleasedConnections(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for pool.Stat().AcquiredConns() > 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if acquired := pool.Stat().AcquiredConns(); acquired != 0 {
		t.Fatalf("%d connection(s) still acquired after a failed transaction start", acquired)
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

func TestVerifyRejectsNoTables(t *testing.T) {
	requireDB(t)

	err := db.Verify(t.Context())
	if err == nil || !strings.Contains(err.Error(), "no tables given") {
		t.Fatalf("Verify with no tables: got %v, want a no-tables error", err)
	}
}

// TestVerifyDetectsBypassRLS mirrors the superuser test: a login role with
// BYPASSRLS passes every privilege check yet silently reads every tenant.
func TestVerifyDetectsBypassRLS(t *testing.T) {
	requireDB(t)
	ctx := t.Context()

	execSchema(t,
		[]string{`DROP ROLE IF EXISTS verify_bypass`},
		[]string{
			`DO $do$ BEGIN
				IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'verify_bypass') THEN
					CREATE ROLE verify_bypass LOGIN PASSWORD 'verify_bypass' BYPASSRLS;
				END IF;
			END $do$`,
			`GRANT tenant_app, tenant_admin TO verify_bypass`,
		})

	pool, err := pgxpool.New(ctx, withCredentials(superDSN, "verify_bypass", "verify_bypass"))
	if err != nil {
		t.Fatalf("connect bypass pool: %v", err)
	}
	t.Cleanup(pool.Close)

	bypassDB := tenancy.New(pool, tenancy.Config{})
	err = bypassDB.Verify(ctx, "widgets")
	if err == nil || !strings.Contains(err.Error(), "BYPASSRLS") {
		t.Fatalf("Verify must reject BYPASSRLS connections, got %v", err)
	}
}

// TestVerifyDetectsUnforcedRLS: RLS enabled but not FORCED — the table
// owner (or anyone the policies were written for) would still see
// everything.
func TestVerifyDetectsUnforcedRLS(t *testing.T) {
	requireDB(t)

	execSchema(t,
		[]string{`DROP TABLE IF EXISTS verify_no_force`},
		[]string{
			`CREATE TABLE verify_no_force (id bigint, tenant_id text NOT NULL)`,
			`GRANT SELECT ON verify_no_force TO tenant_app, tenant_admin`,
			`ALTER TABLE verify_no_force ENABLE ROW LEVEL SECURITY`,
			`CREATE POLICY tenant_isolation ON verify_no_force TO tenant_app
				USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))`,
			`CREATE POLICY central_access ON verify_no_force TO tenant_admin USING (true)`,
		})

	err := db.Verify(t.Context(), "verify_no_force")
	if err == nil || !strings.Contains(err.Error(), "is not forced") {
		t.Fatalf("Verify must detect missing FORCE ROW LEVEL SECURITY, got %v", err)
	}
}

// TestVerifyDetectsNonTable: a view (or sequence, or anything else that
// is not a plain or partitioned table) must not pass as one.
func TestVerifyDetectsNonTable(t *testing.T) {
	requireDB(t)

	execSchema(t,
		[]string{`DROP VIEW IF EXISTS verify_notable`},
		[]string{`CREATE VIEW verify_notable AS SELECT 1 AS id`},
	)

	err := db.Verify(t.Context(), "verify_notable")
	if err == nil || !strings.Contains(err.Error(), "is not a table") {
		t.Fatalf("Verify must reject non-table relations, got %v", err)
	}
}

// TestVerifyDetectsMissingPolicy: RLS enabled and forced, but no policy
// for the scoped roles — the roles see nothing at all.
func TestVerifyDetectsMissingPolicy(t *testing.T) {
	requireDB(t)

	execSchema(t,
		[]string{`DROP TABLE IF EXISTS verify_no_policy`},
		[]string{
			`CREATE TABLE verify_no_policy (id bigint, tenant_id text NOT NULL)`,
			`GRANT SELECT ON verify_no_policy TO tenant_app, tenant_admin`,
			`ALTER TABLE verify_no_policy ENABLE ROW LEVEL SECURITY`,
			`ALTER TABLE verify_no_policy FORCE ROW LEVEL SECURITY`,
		})

	err := db.Verify(t.Context(), "verify_no_policy")
	if err == nil || !strings.Contains(err.Error(), "no policy for role") {
		t.Fatalf("Verify must detect a table with no policy for the scoped roles, got %v", err)
	}
}

// TestVerifyDetectsMissingTenantColumn: the dynamic probe on a table
// with rows but no tenant_id must name the assumption, not a raw
// column-not-found error.
func TestVerifyDetectsMissingTenantColumn(t *testing.T) {
	requireDB(t)

	execSchema(t,
		[]string{`DROP TABLE IF EXISTS verify_no_col`},
		[]string{
			`CREATE TABLE verify_no_col (id bigint)`,
			`INSERT INTO verify_no_col (id) VALUES (1)`,
			`GRANT SELECT ON verify_no_col TO tenant_app, tenant_admin`,
			`ALTER TABLE verify_no_col ENABLE ROW LEVEL SECURITY`,
			`ALTER TABLE verify_no_col FORCE ROW LEVEL SECURITY`,
			`CREATE POLICY open_tenant ON verify_no_col TO tenant_app USING (true)`,
			`CREATE POLICY open_central ON verify_no_col TO tenant_admin USING (true)`,
		})

	err := db.Verify(t.Context(), "verify_no_col")
	if err == nil || !strings.Contains(err.Error(), "no tenant_id column") {
		t.Fatalf("Verify must detect a table without tenant_id, got %v", err)
	}
}

// TestVerifySchemaQualifiedTable drives the schema-qualified name paths:
// catalog lookups, policy checks, identifier quoting, and the dynamic
// probes with "schema"."table" identifiers.
func TestVerifySchemaQualifiedTable(t *testing.T) {
	requireDB(t)
	ctx := t.Context()

	// A row, so the dynamic end-to-end probes run through the qualified
	// identifier too.
	insertWidget(ctx, t, uniqueTenant(t, "a"), "probe-row")

	if err := db.Verify(ctx, "public.widgets"); err != nil {
		t.Fatalf("Verify on a schema-qualified reference table failed: %v", err)
	}

	err := db.Verify(ctx, "public.verify_missing_qualified")
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("Verify must detect a missing schema-qualified table, got %v", err)
	}
}

// TestVerifyDetectsWrongSettingPolicy is what the dynamic probe exists
// for: a policy bound to a setting other than the configured one passes
// every catalog check, yet the tenant role filters out every row.
func TestVerifyDetectsWrongSettingPolicy(t *testing.T) {
	requireDB(t)

	execSchema(t,
		[]string{`DROP TABLE IF EXISTS verify_wrong_setting`},
		[]string{
			`CREATE TABLE verify_wrong_setting (id bigint, tenant_id text NOT NULL)`,
			`INSERT INTO verify_wrong_setting (id, tenant_id) VALUES (1, 'someone')`,
			`GRANT SELECT, INSERT, UPDATE, DELETE ON verify_wrong_setting TO tenant_app`,
			`GRANT SELECT ON verify_wrong_setting TO tenant_admin`,
			`ALTER TABLE verify_wrong_setting ENABLE ROW LEVEL SECURITY`,
			`ALTER TABLE verify_wrong_setting FORCE ROW LEVEL SECURITY`,
			`CREATE POLICY tenant_isolation ON verify_wrong_setting TO tenant_app
				USING (tenant_id = NULLIF(current_setting('app.other_setting', true), ''))
				WITH CHECK (tenant_id = NULLIF(current_setting('app.other_setting', true), ''))`,
			`CREATE POLICY central_access ON verify_wrong_setting TO tenant_admin USING (true)`,
		})

	err := db.Verify(t.Context(), "verify_wrong_setting")
	if err == nil || !strings.Contains(err.Error(), "sees 0 of 1 rows") {
		t.Fatalf("Verify must detect a policy reading the wrong session setting, got %v", err)
	}
}

// TestVerifyDetectsPermissivePolicyLeak: a policy of USING (true) passes
// every catalog check; only the dynamic negative probe — an unknown
// tenant that sees rows — catches it.
func TestVerifyDetectsPermissivePolicyLeak(t *testing.T) {
	requireDB(t)

	execSchema(t,
		[]string{`DROP TABLE IF EXISTS verify_leaky`},
		[]string{
			`CREATE TABLE verify_leaky (id bigint, tenant_id text NOT NULL)`,
			`INSERT INTO verify_leaky (id, tenant_id) VALUES (1, 'someone')`,
			`GRANT SELECT ON verify_leaky TO tenant_app, tenant_admin`,
			`ALTER TABLE verify_leaky ENABLE ROW LEVEL SECURITY`,
			`ALTER TABLE verify_leaky FORCE ROW LEVEL SECURITY`,
			`CREATE POLICY open_tenant ON verify_leaky TO tenant_app USING (true)`,
			`CREATE POLICY open_central ON verify_leaky TO tenant_admin USING (true)`,
		})

	err := db.Verify(t.Context(), "verify_leaky")
	if err == nil || !strings.Contains(err.Error(), "unknown tenant") {
		t.Fatalf("Verify must detect a policy that leaks rows to an unknown tenant, got %v", err)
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
