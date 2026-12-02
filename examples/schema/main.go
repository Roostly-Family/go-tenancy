// Command schema applies the README's security notes as one migration, so
// that each rule in "The schema" can be read beside the SQL that keeps it.
// The tests beside this file show what happens without it.
//
// Start a database and run it once, as a role that may create everything
// below: the roles, the grants, the tables. Any free port works; 55434 is
// used here:
//
//	docker run --rm -d --name schema-pg -p 55434:5432 \
//	    -e POSTGRES_PASSWORD=postgres postgres:19-alpine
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

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Roostly-Family/go-tenancy"
)

// baseStatements are the schema before anything protects a table: the
// roles and the grants of the README's "Database setup", then each table
// with its constraints, the view, the partitions and the materialized
// view. Every statement can be run again.
var baseStatements = []string{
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

	// A partitioned table takes the policies, and a query through it is
	// filtered by them, whichever partition the rows are in. A partition
	// is a table of its own as well: the default privileges above grant
	// the tenant role every partition by name, and queried by name a
	// partition answers with its own flags and its own policies alone.
	// Neither reaches it from the table, so every partition is given
	// ENABLE and FORCE: with no policy of its own, it then answers with
	// nothing, rather than with every tenant's rows it holds.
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
func schema(login string) []string {
	statements := append(tenancy.ReferenceRolesSQL(tenancy.Config{}, login), baseStatements...)
	for _, table := range tenantTables {
		statements = append(statements, tenancy.ProtectTableSQL(tenancy.Config{}, login, table)...)
	}
	for _, partition := range partitions {
		statements = append(statements, tenancy.ProtectPartitionSQL(partition)...)
	}
	return statements
}

// migrateLockKey identifies the advisory lock that serializes migration
// runs. "GOTEN" in hex.
const migrateLockKey int64 = 0x474F54454E

// migrate applies the schema through a pool that owns it, in one
// transaction: a run that fails leaves nothing half-applied — no table
// created and left without its policies — and the advisory lock keeps two
// runners from creating the roles at once.
func migrate(ctx context.Context, super *pgxpool.Pool, login string) error {
	return pgx.BeginFunc(ctx, super, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", migrateLockKey); err != nil {
			return fmt.Errorf("migrate lock: %w", err)
		}
		for _, stmt := range schema(login) {
			if _, err := tx.Exec(ctx, stmt); err != nil {
				return fmt.Errorf("migrate %.60q...: %w", stmt, err)
			}
		}
		return nil
	})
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
	if err := migrate(ctx, super, "app_user"); err != nil {
		log.Fatalf("migrate: %v", err)
	}
	fmt.Println("the schema of the README's security notes is in place:", len(schema("app_user")), "statements")
}
