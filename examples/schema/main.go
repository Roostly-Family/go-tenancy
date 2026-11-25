// Command schema applies the README's security notes as one migration, so
// that each rule in "The schema" can be read beside the SQL that keeps it.
// The tests beside this file show what happens without it.
//
// Start a database and run it once, as a role that may create everything
// below: the roles, the grants, the tables. Any free port works; 55434 is
// used here:
//
//	docker run --rm -d --name schema-pg -p 55434:5432 \
//	    -e POSTGRES_PASSWORD=postgres postgres:17-alpine
//	ADMIN_DATABASE_URL=postgres://postgres:postgres@localhost:55434/postgres \
//	    go run ./examples/schema
//
// A service then connects as app_user, the login role, and passes
// VerifyAll. The tests do both.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// baseStatements are the schema before anything protects a table: the
// roles and the grants of the README's "Database setup", then each table
// with its constraints, the view, the partitions and the materialized
// view. Every statement can be run again.
var baseStatements = []string{
	// The roles (skip if the tenancytest harness or a previous run made
	// them).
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
	END IF;
END
$do$`,
	`GRANT tenant_app, tenant_admin TO app_user`,
	`GRANT USAGE ON SCHEMA public TO tenant_app, tenant_admin`,
	// TRUNCATE and REFERENCES are left out on purpose. Neither is subject
	// to row-level security, so no grant here may add them.
	`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO tenant_app`,
	`GRANT SELECT ON ALL TABLES IN SCHEMA public TO tenant_admin`,
	`ALTER DEFAULT PRIVILEGES IN SCHEMA public
		GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO tenant_app`,
	`ALTER DEFAULT PRIVILEGES IN SCHEMA public
		GRANT SELECT ON TABLES TO tenant_admin`,

	// A unique constraint includes tenant_id. The one on (tenant_id, id)
	// is what a foreign key can point at; the one on (tenant_id, email) is
	// a business rule, and it holds per tenant.
	`CREATE TABLE IF NOT EXISTS customers (
		id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		tenant_id text NOT NULL,
		email text NOT NULL,
		name text NOT NULL,
		UNIQUE (tenant_id, id),
		UNIQUE (tenant_id, email)
	)`,

	// A foreign key between tenant tables carries tenant_id on both
	// sides. Its check bypasses row-level security, so nothing but these
	// two columns keeps a tenant's row off another tenant's customer.
	`CREATE TABLE IF NOT EXISTS invoices (
		id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		tenant_id text NOT NULL,
		customer_id bigint NOT NULL,
		number text NOT NULL,
		paid boolean NOT NULL DEFAULT false,
		UNIQUE (tenant_id, id),
		UNIQUE (tenant_id, number),
		FOREIGN KEY (tenant_id, customer_id) REFERENCES customers (tenant_id, id)
	)`,

	// The same key, cascading. Behind a key on id alone, ON DELETE
	// CASCADE would carry one tenant's delete into another tenant's rows.
	`CREATE TABLE IF NOT EXISTS invoice_lines (
		id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		tenant_id text NOT NULL,
		invoice_id bigint NOT NULL,
		description text NOT NULL,
		FOREIGN KEY (tenant_id, invoice_id) REFERENCES invoices (tenant_id, id) ON DELETE CASCADE
	)`,

	// A view the tenant role can read over tenant tables runs as its
	// reader. Without security_invoker it would run as its owner, who
	// stands above the policies.
	`CREATE OR REPLACE VIEW open_invoices WITH (security_invoker = true) AS
		SELECT id, tenant_id, customer_id, number FROM invoices WHERE NOT paid`,

	// A partitioned table takes the policies. Every partition needs
	// ENABLE and FORCE of its own, since the table's do not reach it.
	`CREATE TABLE IF NOT EXISTS events (
		id bigint GENERATED ALWAYS AS IDENTITY,
		tenant_id text NOT NULL,
		kind text NOT NULL,
		at timestamptz NOT NULL DEFAULT now(),
		PRIMARY KEY (tenant_id, id, at)
	) PARTITION BY RANGE (at)`,
	`CREATE TABLE IF NOT EXISTS events_2026 PARTITION OF events FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')`,
	`CREATE TABLE IF NOT EXISTS events_2027 PARTITION OF events FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`,
	`CREATE TABLE IF NOT EXISTS events_later PARTITION OF events DEFAULT`,

	// A materialized view is a snapshot taken under its owner's rights,
	// and no policy filters it afterwards. The tenant role reads none.
	`CREATE MATERIALIZED VIEW IF NOT EXISTS invoice_totals AS
		SELECT tenant_id, count(*) AS invoices FROM invoices GROUP BY tenant_id`,
	`REVOKE SELECT ON invoice_totals FROM tenant_app`,
}

// The tables that hold tenant rows and take the policies, and the
// partitions of the partitioned one among them, which take the flags of
// their own.
var (
	tenantTables = []string{"customers", "invoices", "invoice_lines", "events"}
	partitions   = []string{"events_2026", "events_2027", "events_later"}
)

// schema is the migration: the statements above, then what protects each
// tenant table and each partition.
func schema() []string {
	statements := slices.Clone(baseStatements)
	for _, table := range tenantTables {
		statements = append(statements, protection(table)...)
	}
	for _, partition := range partitions {
		statements = append(statements, forced(partition)...)
	}
	return statements
}

// protection is what makes a table a tenant table: ENABLE and FORCE, the
// policy for each role, and the deny for the bare login. The grants above
// let the tenant role read every table in the schema from the moment it is
// created, so a table is protected only once its migration adds these.
func protection(table string) []string {
	t := pgx.Identifier{table}.Sanitize()
	return append(forced(table),
		`DROP POLICY IF EXISTS tenant_isolation ON `+t,
		`CREATE POLICY tenant_isolation ON `+t+` TO tenant_app
			USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
			WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))`,
		`DROP POLICY IF EXISTS central_access ON `+t,
		`CREATE POLICY central_access ON `+t+` TO tenant_admin USING (true)`,
		`DROP POLICY IF EXISTS bare_login_deny ON `+t,
		`CREATE POLICY bare_login_deny ON `+t+` AS RESTRICTIVE TO app_user USING (false)`,
	)
}

// forced is the pair of flags a partition needs on its own. A policy
// written for the table it belongs to applies to it already.
func forced(table string) []string {
	t := pgx.Identifier{table}.Sanitize()
	return []string{
		`ALTER TABLE ` + t + ` ENABLE ROW LEVEL SECURITY`,
		`ALTER TABLE ` + t + ` FORCE ROW LEVEL SECURITY`,
	}
}

// migrate applies the schema through a pool that owns it.
func migrate(ctx context.Context, super *pgxpool.Pool) error {
	for _, stmt := range schema() {
		if _, err := super.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("migrate %.60q...: %w", stmt, err)
		}
	}
	return nil
}

func main() {
	ctx := context.Background()
	dsn := os.Getenv("ADMIN_DATABASE_URL")
	if dsn == "" {
		log.Fatal("ADMIN_DATABASE_URL is required: a connection as a role that may create the schema")
	}
	super, err := pgxpool.New(ctx, dsn)
	if err != nil {
		log.Fatalf("connect: %v", err)
	}
	defer super.Close()
	if err := migrate(ctx, super); err != nil {
		log.Fatalf("migrate: %v", err)
	}
	fmt.Println("the schema of the README's security notes is in place:", len(schema()), "statements")
}
