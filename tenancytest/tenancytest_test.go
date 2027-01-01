package tenancytest_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Roostly-Family/go-tenancy"
	"github.com/Roostly-Family/go-tenancy/tenancytest"
)

// itemsMigration is the reference-schema migration an application would
// run through Super: one tenant table, its grants, and the protection
// tenancy.ProtectTableSQL writes for it.
func itemsMigration() []string {
	return append([]string{
		`CREATE TABLE items (
			id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			tenant_id text NOT NULL,
			name text NOT NULL
		)`,
		`CREATE INDEX items_tenant_idx ON items (tenant_id, id)`,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON items TO tenant_app`,
		`GRANT SELECT ON items TO tenant_admin`,
	}, tenancy.ProtectTableSQL(tenancy.Config{}, tenancytest.Login, "items")...)
}

func migrateItems(tb testing.TB, h *tenancytest.DB) {
	tb.Helper()
	h.ExecSuper(tb, itemsMigration()...)
}

func TestNewProvidesWorkingHarness(t *testing.T) {
	h := tenancytest.New(t)
	migrateItems(t, h)
	ctx := context.Background()

	// The harness's schema passes the package's own startup check.
	if err := h.Verify(ctx, "items"); err != nil {
		t.Fatalf("Verify on the migrated schema: %v", err)
	}

	// Tenant writes are isolated by real RLS.
	ten := tenancy.TenantID("acme")
	if err := h.Tx(tenancy.WithTenant(ctx, ten), func(tx tenancy.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO items (tenant_id, name) VALUES ($1, 'wrench')`, string(ten))
		return err
	}); err != nil {
		t.Fatalf("tenant insert: %v", err)
	}

	var n int64
	if err := h.Tx(tenancy.WithTenant(ctx, "globex"), func(tx tenancy.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM items`).Scan(&n)
	}); err != nil || n != 0 {
		t.Fatalf("another tenant sees %d items (err %v), want 0", n, err)
	}

	if err := h.Central(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM items`).Scan(&n)
	}); err != nil || n != 1 {
		t.Fatalf("central sees %d items (err %v), want 1", n, err)
	}
}

func TestRollbackIsolatesWrites(t *testing.T) {
	h := tenancytest.New(t)
	migrateItems(t, h)

	t.Run("bubble", func(t *testing.T) {
		db := h.Rollback(t)
		ctx := context.Background()

		if err := db.Tx(tenancy.WithTenant(ctx, "acme"), func(tx tenancy.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO items (tenant_id, name) VALUES ($1, 'wrench')`, "acme")
			return err
		}); err != nil {
			t.Fatalf("insert inside the rollback bubble: %v", err)
		}

		// Writes are visible inside the bubble, under real RLS.
		var n int64
		if err := db.Tx(tenancy.WithTenant(ctx, "acme"), func(tx tenancy.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM items`).Scan(&n)
		}); err != nil || n != 1 {
			t.Fatalf("bubble sees %d items (err %v), want 1", n, err)
		}
		if err := db.Central(ctx, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM items`).Scan(&n)
		}); err != nil || n != 1 {
			t.Fatalf("central inside the bubble sees %d items (err %v), want 1", n, err)
		}
	})

	// The bubble rolled back with the subtest: the outer harness sees
	// nothing. That is the per-test transaction isolation.
	var n int64
	if err := h.Central(context.Background(), func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT count(*) FROM items`).Scan(&n)
	}); err != nil || n != 0 {
		t.Fatalf("after the rollback bubble %d items remain (err %v), want 0", n, err)
	}
}

// TestRollbackAnswersTheBatchThatOnlyBegins: Verify reads the roles
// first, in a transaction that switches into none, and sends it as a
// batch of the BEGIN alone. Rollback mode answers that as it answers the
// batch that carries a scope statement.
func TestRollbackAnswersTheBatchThatOnlyBegins(t *testing.T) {
	h := tenancytest.New(t)
	migrateItems(t, h)

	// A tenant table nobody protected. Both roles can read it, as they can
	// read a table under the reference grants, so that only its missing
	// protection is reported.
	for _, stmt := range []string{
		`CREATE TABLE notes (id bigint, tenant_id text NOT NULL)`,
		`GRANT SELECT ON notes TO tenant_app, tenant_admin`,
	} {
		if _, err := h.Super.Exec(context.Background(), stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	t.Run("bubble", func(t *testing.T) {
		db := h.Rollback(t)
		ctx := context.Background()

		if err := db.Tx(tenancy.WithTenant(ctx, "acme"), func(tx tenancy.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO items (tenant_id, name) VALUES ($1, 'wrench')`, "acme")
			return err
		}); err != nil {
			t.Fatalf("insert inside the rollback bubble: %v", err)
		}

		// The table that holds rows is proved by the probes, through the
		// bubble.
		if err := db.Verify(ctx, "items"); err != nil {
			t.Fatalf("Verify inside the rollback bubble: %v", err)
		}
		if err := db.VerifyAll(ctx, tenancy.VerifyOptions{}); err == nil || !strings.Contains(err.Error(), `row level security is not enabled on table "public.notes"`) {
			t.Fatalf("VerifyAll inside the rollback bubble must report the unprotected table, got %v", err)
		}
	})

	// The bubble rolled back with the subtest, the read of the roles
	// included: nothing it wrote persists.
	var n int64
	if err := h.Central(context.Background(), func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT count(*) FROM items`).Scan(&n)
	}); err != nil || n != 0 {
		t.Fatalf("after the rollback bubble %d items remain (err %v), want 0", n, err)
	}
}

// TestRollbackKeepsTheFindingsWhenACountFails: the central role may hold
// no SELECT on a table. Verify counts a table's rows inside a savepoint
// and rolls back to it when the count fails, so that one failed read
// costs one finding. Inside a rollback bubble that savepoint nests in the
// bubble's own, and the rest is still reported.
func TestRollbackKeepsTheFindingsWhenACountFails(t *testing.T) {
	h := tenancytest.New(t)
	migrateItems(t, h)

	// A table the central role cannot read, and one nobody protected.
	for _, stmt := range []string{
		`CREATE TABLE secret (id bigint, tenant_id text NOT NULL)`,
		`CREATE TABLE notes (id bigint, tenant_id text NOT NULL)`,
		`GRANT SELECT ON notes TO tenant_app, tenant_admin`,
	} {
		if _, err := h.Super.Exec(context.Background(), stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	want := []string{
		`row level security is not enabled on table "public.notes"`,
		`reading rows of table "public.secret": ERROR: permission denied for table secret (SQLSTATE 42501)`,
	}
	for _, inside := range []struct {
		name  string
		query func(tb testing.TB) error
	}{
		{"bubble", func(tb testing.TB) error {
			return h.Rollback(tb).VerifyAll(context.Background(), tenancy.VerifyOptions{})
		}},
		{"pool", func(testing.TB) error { return h.VerifyAll(context.Background(), tenancy.VerifyOptions{}) }},
	} {
		t.Run(inside.name, func(t *testing.T) {
			err := inside.query(t)
			for _, text := range want {
				if err == nil || !strings.Contains(err.Error(), text) {
					t.Fatalf("VerifyAll must report %q, got %v", text, err)
				}
			}
		})
	}
}

func TestFreshDatabasePerCall(t *testing.T) {
	h1 := tenancytest.New(t)
	migrateItems(t, h1)

	// A second harness is a fresh database: the first's schema is absent.
	h2 := tenancytest.New(t)
	if err := h2.Tx(tenancy.WithTenant(context.Background(), "acme"), func(tx tenancy.Tx) error {
		var n int64
		return tx.QueryRow(context.Background(), `SELECT count(*) FROM items`).Scan(&n)
	}); err == nil {
		t.Fatal("the second harness must not see the first's schema: every New is a fresh database")
	}
}

func TestNewFromTemplateCopiesWhatBuildLeft(t *testing.T) {
	ctx := context.Background()
	builds := 0
	tpl := tenancytest.Template{
		Name: t.Name(),
		Build: func(ctx context.Context, d *tenancytest.DB) error {
			builds++
			for _, stmt := range append(itemsMigration(),
				`INSERT INTO items (tenant_id, name) VALUES ('acme', 'seeded')`,
				`REVOKE USAGE ON SCHEMA public FROM tenant_admin`) {
				if _, err := d.Super.Exec(ctx, stmt); err != nil {
					return err
				}
			}
			return nil
		},
	}
	h1 := tenancytest.NewFromTemplate(t, tpl, tenancy.Config{})
	h2 := tenancytest.NewFromTemplate(t, tpl, tenancy.Config{})
	if builds != 1 {
		t.Fatalf("Build ran %d times for two harnesses, want 1", builds)
	}

	if err := h1.TenantExec(t, "acme", `INSERT INTO items (tenant_id, name) VALUES ('acme', 'only in the first')`); err != nil {
		t.Fatal(err)
	}
	if got := h1.TenantString(t, "acme", `SELECT count(*)::text FROM items`); got != "2" {
		t.Errorf("the first copy has %s rows, want the seeded one and its own", got)
	}
	if got := h2.TenantString(t, "acme", `SELECT string_agg(name, ',') FROM items`); got != "seeded" {
		t.Errorf("the second copy has %q, want only the seeded row: a copy is the test's own", got)
	}
	var acl string
	if err := h2.Super.QueryRow(ctx, `SELECT nspacl::text FROM pg_namespace WHERE nspname = 'public'`).Scan(&acl); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(acl, "tenant_admin=") {
		t.Errorf("schema public's grants in a copy are %s: the harness granted it again over what Build revoked", acl)
	}
}

// TestNewFromTemplateCopyStrategies reads from the WAL which way each copy
// was made, then proves the copy isolated.
func TestNewFromTemplateCopyStrategies(t *testing.T) {
	ctx := context.Background()
	h := tenancytest.New(t)
	byDefault := "CREATE_WAL_LOG"
	var version int
	var fsync bool
	if err := h.Super.QueryRow(ctx, `SELECT current_setting('server_version_num')::int, current_setting('fsync')::bool`).Scan(&version, &fsync); err != nil {
		t.Fatal(err)
	}
	if version < 150000 {
		t.Skip("CREATE DATABASE has no STRATEGY before PostgreSQL 15")
	}
	h.ExecSuper(t, `CREATE EXTENSION pg_walinspect`)
	if !fsync {
		byDefault = "CREATE_FILE_COPY"
	}

	builds := 0
	for _, tc := range []struct {
		name     string
		strategy tenancytest.CopyStrategy
		record   string
	}{
		{"default", tenancytest.CopyStrategyDefault, byDefault},
		{"wal_log", tenancytest.CopyStrategyWALLog, "CREATE_WAL_LOG"},
		{"file_copy", tenancytest.CopyStrategyFileCopy, "CREATE_FILE_COPY"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tpl := tenancytest.Template{
				Name:     "TestNewFromTemplateCopyStrategies",
				Strategy: tc.strategy,
				Build: func(ctx context.Context, d *tenancytest.DB) error {
					builds++
					for _, stmt := range append(itemsMigration(),
						`INSERT INTO items (tenant_id, name) VALUES ('acme', 'seeded'), ('globex', 'theirs')`) {
						if _, err := d.Super.Exec(ctx, stmt); err != nil {
							return err
						}
					}
					return nil
				},
			}
			other := tenancytest.NewFromTemplate(t, tpl, tenancy.Config{})

			// A new segment, so the checkpoints of the copy do not
			// recycle the one the read starts in.
			h.ExecSuper(t, `SELECT pg_switch_wal()`)
			var start string
			if err := h.Super.QueryRow(ctx, `SELECT pg_current_wal_lsn()::text`).Scan(&start); err != nil {
				t.Fatal(err)
			}
			c := tenancytest.NewFromTemplate(t, tpl, tenancy.Config{})
			var oid string
			if err := c.Super.QueryRow(ctx, `SELECT oid::text FROM pg_database WHERE datname = current_database()`).Scan(&oid); err != nil {
				t.Fatal(err)
			}
			var record string
			if err := h.Super.QueryRow(ctx, `SELECT COALESCE(string_agg(DISTINCT record_type, ','), '')
				FROM pg_get_wal_records_info($1::text::pg_lsn, pg_current_wal_flush_lsn())
				WHERE resource_manager = 'Database' AND record_type LIKE 'CREATE%' AND description ~ ('/' || $2::text || '$')`,
				start, oid).Scan(&record); err != nil {
				t.Fatal(err)
			}
			if record != tc.record {
				t.Errorf("the copy was made by %q, want %q", record, tc.record)
			}

			if err := c.Verify(ctx, "items"); err != nil {
				t.Errorf("Verify on the copy: %v", err)
			}
			tenancytest.AssertIsolated(t, c, "items", "acme", "globex", map[string]any{"name": "forged"})
			if got := c.TenantString(t, "acme", `SELECT string_agg(name, ',') FROM items`); got != "seeded" {
				t.Errorf("acme sees %q in the copy, want only its seeded row", got)
			}
			if got := c.CentralString(t, `SELECT count(*)::text FROM items`); got != "2" {
				t.Errorf("the central role sees %s rows in the copy, want both tenants'", got)
			}
			if err := c.TenantExec(t, "acme", `INSERT INTO items (tenant_id, name) VALUES ('acme', 'only here')`); err != nil {
				t.Fatal(err)
			}
			if got := other.TenantString(t, "acme", `SELECT string_agg(name, ',') FROM items`); got != "seeded" {
				t.Errorf("another copy has %q after a write in this one, want only the seeded row", got)
			}
		})
	}
	if builds > 1 {
		t.Errorf("Build ran %d times, want one template for every strategy", builds)
	}
}

func TestNewFromTemplateBuildsEachNameOnce(t *testing.T) {
	build := func(table string) tenancytest.Template {
		return tenancytest.Template{Name: t.Name() + table, Build: func(ctx context.Context, d *tenancytest.DB) error {
			_, err := d.Super.Exec(ctx, `CREATE TABLE `+table+` (id integer)`)
			return err
		}}
	}
	a := tenancytest.NewFromTemplate(t, build("a"), tenancy.Config{})
	b := tenancytest.NewFromTemplate(t, build("b"), tenancy.Config{})
	for h, want := range map[*tenancytest.DB]string{a: "a", b: "b"} {
		var got string
		if err := h.Super.QueryRow(context.Background(),
			`SELECT string_agg(tablename, ',') FROM pg_tables WHERE schemaname = 'public'`).Scan(&got); err != nil || got != want {
			t.Errorf("tables %q (%v), want %q", got, err, want)
		}
	}
}

// TestRollbackLeavesNoScopeBehind: a released savepoint keeps what
// set_config(..., true) set inside it until the outer transaction ends.
// Rollback mode restores the role and the setting before each release, so
// a central transaction after a tenant one carries no tenant, and a
// tenant transaction nested in a central one leaves the central role in
// force when it ends — as separate transactions would in production.
func TestRollbackLeavesNoScopeBehind(t *testing.T) {
	h := tenancytest.New(t)
	db := h.Rollback(t)
	ctx := context.Background()

	scope := func(tx pgx.Tx) (role, tenant string) {
		t.Helper()
		if err := tx.QueryRow(ctx, `SELECT current_user::text, COALESCE(current_setting('app.tenant_id', true), '')`).Scan(&role, &tenant); err != nil {
			t.Fatalf("read the scope: %v", err)
		}
		return role, tenant
	}

	if err := db.Tx(tenancy.WithTenant(ctx, "acme"), func(tx tenancy.Tx) error { return nil }); err != nil {
		t.Fatalf("tenant transaction: %v", err)
	}
	if err := db.Central(ctx, func(tx pgx.Tx) error {
		if role, tenant := scope(tx); role != "tenant_admin" || tenant != "" {
			t.Fatalf("a central transaction after a tenant one runs as %q with tenant %q, want tenant_admin and none", role, tenant)
		}
		if err := db.Tx(tenancy.WithTenant(ctx, "globex"), func(tx tenancy.Tx) error { return nil }); err != nil {
			return err
		}
		if role, tenant := scope(tx); role != "tenant_admin" || tenant != "" {
			t.Fatalf("after a nested tenant transaction the central one runs as %q with tenant %q, want tenant_admin and none", role, tenant)
		}
		return nil
	}); err != nil {
		t.Fatalf("central transaction: %v", err)
	}
}

// TestRollbackRunsBatches: tenancy.DB.Batch sends a pipeline that begins
// no transaction. Rollback mode runs it in a savepoint: its writes stay
// inside the bubble, a failed batch leaves nothing, and no scope is left
// behind.
func TestRollbackRunsBatches(t *testing.T) {
	h := tenancytest.New(t)
	migrateItems(t, h)
	db := h.Rollback(t)
	ctx := context.Background()
	acme := tenancy.WithTenant(ctx, "acme")

	ok := &pgx.Batch{}
	ok.Queue(`INSERT INTO items (tenant_id, name) VALUES ('acme', 'kept')`)
	if err := db.Batch(acme, ok).Close(); err != nil {
		t.Fatalf("Batch: %v", err)
	}
	failing := &pgx.Batch{}
	failing.Queue(`INSERT INTO items (tenant_id, name) VALUES ('acme', 'lost')`)
	failing.Queue(`SELECT 1/0`)
	if err := db.Batch(acme, failing).Close(); err == nil {
		t.Fatal("a failing batch closed without an error")
	}

	var n int64
	var role, tenant string
	if err := db.Central(ctx, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT current_user::text, COALESCE(current_setting('app.tenant_id', true), '')`).Scan(&role, &tenant); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM items`).Scan(&n)
	}); err != nil {
		t.Fatal(err)
	}
	if n != 1 || role != "tenant_admin" || tenant != "" {
		t.Fatalf("after the batches: %d items, role %q, tenant %q; want 1, tenant_admin, none", n, role, tenant)
	}
}

// TestRollbackRunsReadOnlyBatches: a read-only batch refuses a write
// inside the bubble as it does outside, and its read-only mode ends with
// it: PostgreSQL puts back the outer transaction's mode when the batch's
// savepoint is released, so the test's later writes go through.
func TestRollbackRunsReadOnlyBatches(t *testing.T) {
	h := tenancytest.New(t)
	migrateItems(t, h)
	db := h.Rollback(t)
	ctx := context.Background()
	acme := tenancy.WithTenant(ctx, "acme")

	insert := func() *pgx.Batch {
		b := &pgx.Batch{}
		b.Queue(`INSERT INTO items (tenant_id, name) VALUES ('acme', 'kept')`)
		return b
	}
	if err := db.Batch(acme, insert()).Close(); err != nil {
		t.Fatalf("Batch: %v", err)
	}

	var pgErr *pgconn.PgError
	if err := db.ReadOnlyBatch(acme, insert()).Close(); !errors.As(err, &pgErr) || pgErr.Code != "25006" {
		t.Fatalf("an insert in a read-only batch: %v, want SQLSTATE 25006", err)
	}
	var n int64
	var readOnly string
	read := &pgx.Batch{}
	read.Queue(`SELECT count(*) FROM items`).QueryRow(func(row pgx.Row) error { return row.Scan(&n) })
	read.Queue(`SHOW transaction_read_only`).QueryRow(func(row pgx.Row) error { return row.Scan(&readOnly) })
	if err := db.ReadOnlyBatch(acme, read).Close(); err != nil {
		t.Fatalf("ReadOnlyBatch: %v", err)
	}
	if n != 1 || readOnly != "on" {
		t.Fatalf("the read-only batch saw %d items with transaction_read_only %s, want 1 and on", n, readOnly)
	}

	if err := db.Batch(acme, insert()).Close(); err != nil {
		t.Fatalf("a Batch after a read-only one: %v", err)
	}
	var role, tenant string
	if err := db.Central(ctx, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT current_user::text, COALESCE(current_setting('app.tenant_id', true), '')`).Scan(&role, &tenant); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM items`).Scan(&n)
	}); err != nil {
		t.Fatal(err)
	}
	if n != 2 || role != "tenant_admin" || tenant != "" {
		t.Fatalf("after the batches there are %d items, seen as %q with tenant %q, want 2, tenant_admin and none", n, role, tenant)
	}
}
