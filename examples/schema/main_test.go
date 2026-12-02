package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Roostly-Family/go-tenancy"
	"github.com/Roostly-Family/go-tenancy/tenancytest"
)

// One test per rule of the README's "The schema". A rule VerifyAll can
// see is tested by breaking it and seeing it named; one only the server
// enforces, by doing the same thing with the rule and without it.

// newSchema applies the migration to a fresh database with the reference
// roles. h.DB runs as the login role, app_user.
func newSchema(t *testing.T) *tenancytest.DB {
	t.Helper()
	h := newHarness(t)
	if err := migrate(t.Context(), h.Super, tenancytest.Login); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return h
}

// exec runs statements as the owner of the schema.
func exec(t *testing.T, h *tenancytest.DB, statements ...string) {
	t.Helper()
	for _, stmt := range statements {
		if _, err := h.Super.Exec(t.Context(), stmt); err != nil {
			t.Fatalf("statement %.60q...: %v", stmt, err)
		}
	}
}

// as runs a statement inside one tenant's transaction, through the
// package. Its error is the server's, as SQLSTATE and message, so that a
// test can tell a refusal by a constraint from one by a policy.
func as(t *testing.T, h *tenancytest.DB, tenant tenancy.TenantID, sql string, args ...any) error {
	t.Helper()
	err := h.DB.Tx(tenancy.WithTenant(t.Context(), tenant), func(tx tenancy.Tx) error {
		_, err := tx.Exec(t.Context(), sql, args...)
		return err
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return fmt.Errorf("%s: %s", pgErr.Code, pgErr.Message)
	}
	return err
}

// central returns the one text a query gives under the central role,
// which sees every tenant's rows.
func central(t *testing.T, h *tenancytest.DB, sql string, args ...any) string {
	t.Helper()
	var got string
	if err := h.DB.Central(t.Context(), func(tx pgx.Tx) error {
		return tx.QueryRow(t.Context(), sql, args...).Scan(&got)
	}); err != nil {
		t.Fatalf("under the central role, %.60q...: %v", sql, err)
	}
	return got
}

// seen is central for a query inside one tenant's transaction.
func seen(t *testing.T, h *tenancytest.DB, tenant tenancy.TenantID, sql string, args ...any) string {
	t.Helper()
	var got string
	if err := h.DB.Tx(tenancy.WithTenant(t.Context(), tenant), func(tx tenancy.Tx) error {
		return tx.QueryRow(t.Context(), sql, args...).Scan(&got)
	}); err != nil {
		t.Fatalf("as tenant %q, %.60q...: %v", tenant, sql, err)
	}
	return got
}

// insert inserts one row for tenant and returns its id.
func insert(t *testing.T, h *tenancytest.DB, tenant tenancy.TenantID, sql string, args ...any) int64 {
	t.Helper()
	args = append([]any{string(tenant)}, args...)
	var id int64
	if err := h.DB.Tx(tenancy.WithTenant(t.Context(), tenant), func(tx tenancy.Tx) error {
		return tx.QueryRow(t.Context(), sql+" RETURNING id", args...).Scan(&id)
	}); err != nil {
		t.Fatalf("as tenant %q, %.60q...: %v", tenant, sql, err)
	}
	return id
}

// customer inserts a customer for tenant.
func customer(t *testing.T, h *tenancytest.DB, tenant tenancy.TenantID, email string) int64 {
	t.Helper()
	return insert(t, h, tenant, `INSERT INTO customers (tenant_id, email, name) VALUES ($1, $2, $2)`, email)
}

// invoice inserts an invoice for tenant, on that tenant's customer.
func invoice(t *testing.T, h *tenancytest.DB, tenant tenancy.TenantID, customer int64, number string) int64 {
	t.Helper()
	return insert(t, h, tenant, `INSERT INTO invoices (tenant_id, customer_id, number) VALUES ($1, $2, $3)`, customer, number)
}

// requireCode fails unless err, which came from as, carries a SQLSTATE.
func requireCode(t *testing.T, err error, code string, what string) {
	t.Helper()
	if err == nil || !strings.HasPrefix(err.Error(), code) {
		t.Fatalf("%s: got %v, want the server to refuse it with %s", what, err, code)
	}
}

var (
	tenantA = tenancy.TenantID("a")
	tenantB = tenancy.TenantID("b")
)

// TestVerifyAllPasses: as its migration makes it, the schema breaks none of
// the rules VerifyAll can see.
func TestVerifyAllPasses(t *testing.T) {
	h := newSchema(t)
	if err := h.DB.VerifyAll(t.Context(), tenancy.VerifyOptions{}); err != nil {
		t.Fatalf("VerifyAll on the schema: %v", err)
	}
}

// TestCompositeForeignKey: a foreign key between tenant tables carries
// tenant_id on both sides. A foreign key's check bypasses row-level
// security: with the key on id alone, tenant a hangs an invoice off tenant
// b's customer, and tells a missing id from a present one by which insert
// fails. With tenant_id on both sides the server refuses the row.
func TestCompositeForeignKey(t *testing.T) {
	h := newSchema(t)
	customerA, customerB := customer(t, h, tenantA, "a@example.com"), customer(t, h, tenantB, "b@example.com")

	// The hole: the same table with the key on id alone.
	exec(t, h, append([]string{`CREATE TABLE plain_invoices (
		id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		tenant_id text NOT NULL,
		customer_id bigint NOT NULL REFERENCES customers (id),
		number text NOT NULL
	)`}, protect("plain_invoices")...)...)
	if err := as(t, h, tenantA, `INSERT INTO plain_invoices (tenant_id, customer_id, number) VALUES ($1, $2, 'P-1')`, string(tenantA), customerB); err != nil {
		t.Fatalf("tenant a hanging an invoice off tenant b's customer: %v, want it to go through, the exposure this rule closes", err)
	}
	requireCode(t, as(t, h, tenantA, `INSERT INTO plain_invoices (tenant_id, customer_id, number) VALUES ($1, 999999, 'P-2')`, string(tenantA)), "23503", "an id that is no customer")

	// The rule: the same insert through invoices is refused, and tenant
	// a's own customer is not.
	requireCode(t, as(t, h, tenantA, `INSERT INTO invoices (tenant_id, customer_id, number) VALUES ($1, $2, 'I-1')`, string(tenantA), customerB), "23503", "tenant a's invoice off tenant b's customer")
	if err := as(t, h, tenantA, `INSERT INTO invoices (tenant_id, customer_id, number) VALUES ($1, $2, 'I-2')`, string(tenantA), customerA); err != nil {
		t.Fatalf("tenant a's invoice off its own customer: %v", err)
	}
}

// TestOnDeleteCascade: the same rule where the key cascades. Behind a key
// on id alone, tenant b deleting its own invoice carries tenant a's row
// away with it, because the cascade is an integrity action and no policy
// filters it. Behind the composite key a delete never leaves the tenant.
func TestOnDeleteCascade(t *testing.T) {
	h := newSchema(t)
	customerA, customerB := customer(t, h, tenantA, "a@example.com"), customer(t, h, tenantB, "b@example.com")
	invoiceA, invoiceB := invoice(t, h, tenantA, customerA, "A-1"), invoice(t, h, tenantB, customerB, "B-1")

	// The hole: a line that points at an invoice by id alone.
	exec(t, h, append([]string{`CREATE TABLE plain_lines (
		id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		tenant_id text NOT NULL,
		invoice_id bigint NOT NULL REFERENCES invoices (id) ON DELETE CASCADE,
		description text NOT NULL
	)`}, protect("plain_lines")...)...)
	if err := as(t, h, tenantA, `INSERT INTO plain_lines (tenant_id, invoice_id, description) VALUES ($1, $2, 'a on b')`, string(tenantA), invoiceB); err != nil {
		t.Fatalf("tenant a hanging a line off tenant b's invoice: %v, want it to go through, the exposure this rule closes", err)
	}
	if err := as(t, h, tenantB, `DELETE FROM invoices WHERE id = $1`, invoiceB); err != nil {
		t.Fatalf("tenant b deleting its own invoice: %v", err)
	}
	if got := central(t, h, `SELECT count(*)::text FROM plain_lines WHERE tenant_id = $1`, string(tenantA)); got != "0" {
		t.Fatalf("tenant b's delete left tenant a %s rows, want 0: it reached another tenant's rows", got)
	}

	// The rule: a line hangs on its own tenant's invoice. Tenant a
	// deletes its invoice, and its line goes with it; tenant b's stay.
	invoiceB = invoice(t, h, tenantB, customerB, "B-2")
	insert(t, h, tenantA, `INSERT INTO invoice_lines (tenant_id, invoice_id, description) VALUES ($1, $2, 'a on a')`, invoiceA)
	insert(t, h, tenantB, `INSERT INTO invoice_lines (tenant_id, invoice_id, description) VALUES ($1, $2, 'b on b')`, invoiceB)
	if err := as(t, h, tenantA, `DELETE FROM invoices WHERE id = $1`, invoiceA); err != nil {
		t.Fatalf("tenant a deleting its own invoice: %v", err)
	}
	if got := central(t, h, `SELECT count(*)::text FROM invoice_lines WHERE tenant_id = $1`, string(tenantA)); got != "0" {
		t.Fatalf("tenant a's lines after deleting its invoice: %s, want 0", got)
	}
	if got := central(t, h, `SELECT count(*)::text FROM invoice_lines WHERE tenant_id = $1`, string(tenantB)); got != "1" {
		t.Fatalf("tenant b's lines after tenant a's delete: %s, want 1", got)
	}
}

// TestUniqueConstraintIncludesTheTenant: a unique constraint includes
// tenant_id. Its check bypasses row-level security too: with the column
// alone, tenant b cannot take an email tenant a holds, which also tells b
// that a holds it. With (tenant_id, email) both take it.
func TestUniqueConstraintIncludesTheTenant(t *testing.T) {
	h := newSchema(t)

	// The hole: the email unique on its own.
	exec(t, h, append([]string{`CREATE TABLE plain_customers (
		id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		tenant_id text NOT NULL,
		email text NOT NULL UNIQUE
	)`}, protect("plain_customers")...)...)
	if err := as(t, h, tenantA, `INSERT INTO plain_customers (tenant_id, email) VALUES ($1, 'sam@example.com')`, string(tenantA)); err != nil {
		t.Fatalf("tenant a taking the email: %v", err)
	}
	requireCode(t, as(t, h, tenantB, `INSERT INTO plain_customers (tenant_id, email) VALUES ($1, 'sam@example.com')`, string(tenantB)), "23505", "tenant b taking the email tenant a holds")

	// The rule.
	customer(t, h, tenantA, "sam@example.com")
	if err := as(t, h, tenantB, `INSERT INTO customers (tenant_id, email, name) VALUES ($1, 'sam@example.com', 'Sam')`, string(tenantB)); err != nil {
		t.Fatalf("tenant b taking the email tenant a holds: %v, want it to go through", err)
	}
}

// TestTenantRoleHoldsNeitherTruncateNorReferences: the tenant role is
// granted neither TRUNCATE nor REFERENCES, since neither is subject to
// row-level security. The migration grants neither, and a TRUNCATE that
// is granted is one statement away from every tenant's rows.
func TestTenantRoleHoldsNeitherTruncateNorReferences(t *testing.T) {
	h := newSchema(t)
	rows, err := h.Super.Query(t.Context(), `SELECT c.relname, has_table_privilege('tenant_app', c.oid, 'TRUNCATE'), has_table_privilege('tenant_app', c.oid, 'REFERENCES')
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p', 'v', 'm') ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	var named []string
	for rows.Next() {
		var name string
		var truncate, references bool
		if err := rows.Scan(&name, &truncate, &references); err != nil {
			t.Fatal(err)
		}
		named = append(named, name)
		if truncate || references {
			t.Fatalf("the tenant role holds TRUNCATE (%v) or REFERENCES (%v) on %s", truncate, references, name)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, want := range append(slices.Clone(tenantTables), partitions...) {
		if !slices.Contains(named, want) {
			t.Fatalf("%s is not in the schema the test read: %v", want, named)
		}
	}
	if !slices.Contains(named, "open_invoices") || !slices.Contains(named, "invoice_totals") {
		t.Fatalf("the view and the materialized view are not in the schema the test read: %v", named)
	}

	// What a TRUNCATE granted would cost: inside one tenant's
	// transaction, with its policies in force, it empties the table of
	// every tenant's rows. Events is a table nothing references by a
	// foreign key, which would refuse a plain TRUNCATE of the referenced
	// table — and no protection against TRUNCATE ... CASCADE.
	insert(t, h, tenantA, `INSERT INTO events (tenant_id, kind) VALUES ($1, 'signed up')`)
	insert(t, h, tenantB, `INSERT INTO events (tenant_id, kind) VALUES ($1, 'signed up')`)
	exec(t, h, `GRANT TRUNCATE ON events TO tenant_app`)
	if err := as(t, h, tenantA, `TRUNCATE events`); err != nil {
		t.Fatalf("tenant a truncating the events: %v, want it to go through, the exposure this rule closes", err)
	}
	if got := central(t, h, `SELECT count(*)::text FROM events`); got != "0" {
		t.Fatalf("tenant a's TRUNCATE left %s events, want 0: every tenant's rows went", got)
	}
	err = h.DB.VerifyAll(t.Context(), tenancy.VerifyOptions{})
	if err == nil || !strings.Contains(err.Error(), `role "tenant_app" can TRUNCATE public.events`) {
		t.Fatalf("VerifyAll must name the grant, got %v", err)
	}
	exec(t, h, `REVOKE TRUNCATE ON events FROM tenant_app`)
	if err := h.DB.VerifyAll(t.Context(), tenancy.VerifyOptions{}); err != nil {
		t.Fatalf("VerifyAll after the REVOKE: %v", err)
	}
}

// TestViewsPartitionsAndMaterializedViews: three shapes VerifyAll judges
// each on its own. Break each in turn and it is named; as the migration
// makes them, they pass.
func TestViewsPartitionsAndMaterializedViews(t *testing.T) {
	h := newSchema(t)
	for _, tc := range []struct {
		name    string
		breaks  string
		undo    string
		finding string
	}{
		{
			"a view that runs as its owner",
			`ALTER VIEW open_invoices SET (security_invoker = false)`,
			`ALTER VIEW open_invoices SET (security_invoker = true)`,
			`view "public.open_invoices" is readable by the tenant role`,
		},
		{
			"a partition without FORCE",
			`ALTER TABLE events_2026 NO FORCE ROW LEVEL SECURITY`,
			`ALTER TABLE events_2026 FORCE ROW LEVEL SECURITY`,
			`row level security is not forced on partition "public.events_2026"`,
		},
		{
			"a materialized view the tenant role reads",
			`GRANT SELECT ON invoice_totals TO tenant_app`,
			`REVOKE SELECT ON invoice_totals FROM tenant_app`,
			`materialized view "public.invoice_totals" is readable by the tenant role`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec(t, h, tc.breaks)
			defer exec(t, h, tc.undo)

			err := h.DB.VerifyAll(t.Context(), tenancy.VerifyOptions{})
			if err == nil || !strings.Contains(err.Error(), tc.finding) {
				t.Fatalf("VerifyAll must name %q, got %v", tc.finding, err)
			}
		})
	}
	if err := h.DB.VerifyAll(t.Context(), tenancy.VerifyOptions{}); err != nil {
		t.Fatalf("VerifyAll with every shape as the migration made it: %v", err)
	}
}

// TestATableIsProtectedOnlyByItsMigration: the schema-wide grant and the
// default privileges let the tenant role read a table from the moment a
// migration creates it. It is a tenant table only once its migration adds
// ENABLE, FORCE and the policies.
func TestATableIsProtectedOnlyByItsMigration(t *testing.T) {
	h := newSchema(t)

	// The hole: a table a later migration forgot to protect.
	exec(t, h,
		`CREATE TABLE notes (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, tenant_id text NOT NULL, body text NOT NULL)`,
		`INSERT INTO notes (tenant_id, body) VALUES ('a', 'a wrote this'), ('b', 'b wrote this')`)
	if got := seen(t, h, tenantA, `SELECT count(*)::text FROM notes`); got != "2" {
		t.Fatalf("tenant a sees %s notes, want 2: the exposure this rule closes", got)
	}
	err := h.DB.VerifyAll(t.Context(), tenancy.VerifyOptions{})
	if err == nil || !strings.Contains(err.Error(), `row level security is not enabled on table "public.notes"`) {
		t.Fatalf("VerifyAll must name the unprotected table, got %v", err)
	}

	// The rule: what its migration had to add.
	exec(t, h, protect("notes")...)
	if err := h.DB.VerifyAll(t.Context(), tenancy.VerifyOptions{}); err != nil {
		t.Fatalf("VerifyAll once the table is protected: %v", err)
	}
	if got := seen(t, h, tenantA, `SELECT count(*)::text FROM notes`); got != "1" {
		t.Fatalf("tenant a sees %s notes once the table is protected, want 1", got)
	}
}

// protect is tenancy.ProtectTableSQL for the harness's login.
func protect(table string) []string {
	return tenancy.ProtectTableSQL(tenancy.Config{}, tenancytest.Login, table)
}

// TestMigrationRunsAgain: every statement can be run again, so the
// migration runs at every start, and the schema still passes.
func TestMigrationRunsAgain(t *testing.T) {
	h := newSchema(t)
	if err := migrate(t.Context(), h.Super, tenancytest.Login); err != nil {
		t.Fatalf("migrate again: %v", err)
	}
	if err := h.DB.VerifyAll(t.Context(), tenancy.VerifyOptions{}); err != nil {
		t.Fatalf("VerifyAll after the second run: %v", err)
	}
}

// TestTheBareLoginReadsNothing: the login is NOINHERIT, so outside the
// package it holds none of the configured roles' grants: not a tenant
// table, where the deny would also stop it, and not the materialized view,
// which no policy guards and the central role may read.
func TestTheBareLoginReadsNothing(t *testing.T) {
	h := newSchema(t)
	customer(t, h, "acme", "a@acme.test")
	exec(t, h, `REFRESH MATERIALIZED VIEW invoice_totals`)
	if central(t, h, `SELECT count(*)::text FROM invoice_totals`) == "" {
		t.Fatal("the central role cannot read the materialized view")
	}
	for _, table := range []string{"customers", "invoice_totals", "events_2026"} {
		_, err := h.Pool.Exec(t.Context(), `SELECT 1 FROM `+table)
		if pgErr := (*pgconn.PgError)(nil); !errors.As(err, &pgErr) || pgErr.Code != "42501" {
			t.Fatalf("the bare login reading %s: %v, want the refusal, 42501", table, err)
		}
	}
}

// newHarness is tenancytest.New for this example, whose schema creates a
// security_invoker view: an option PostgreSQL 15 introduced. On an older
// server the test is skipped with that reason, rather than failing in the
// migration.
func newHarness(t *testing.T) *tenancytest.DB {
	t.Helper()
	h := tenancytest.New(t)
	var version int
	if err := h.Super.QueryRow(t.Context(), `SELECT current_setting('server_version_num')::int`).Scan(&version); err != nil {
		t.Fatalf("read the server version: %v", err)
	}
	if version < 150000 {
		t.Skipf("the example's schema needs PostgreSQL 15 or newer (security_invoker); the server is %d", version)
	}
	return h
}
