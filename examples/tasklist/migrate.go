package main

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Roostly-Family/go-tenancy"
)

// The reference schema for the example: the roles, a tenants/members
// control plane (central data, no RLS), and the RLS-protected tenant data.
// The tenant data carries the shapes VerifyAll judges each on its own: a
// table that points at another through a composite foreign key, a
// partitioned table, and a view that runs as its reader.
//
// In a real application these are your migrations, run by a role that owns
// the schema — not by the service's runtime login. Every statement is
// idempotent so the example restarts freely.
//
// The grants name their table. None reaches a partition, and there are no
// default privileges, so a table the tenant role can read is one that was
// granted on purpose.
var baseStatements = []string{
	// The control plane: central tables, readable through the central role.
	`CREATE TABLE IF NOT EXISTS tenants (
		id text PRIMARY KEY,
		name text NOT NULL,
		status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'suspended'))
	)`,
	`ALTER TABLE tenants ADD COLUMN IF NOT EXISTS status text NOT NULL DEFAULT 'active'`,
	`CREATE TABLE IF NOT EXISTS members (
		tenant_id text NOT NULL REFERENCES tenants(id),
		user_id text NOT NULL,
		PRIMARY KEY (tenant_id, user_id)
	)`,
	`GRANT SELECT ON tenants, members TO tenant_admin`,

	// The tenant data.
	//
	// The key on (tenant_id, id) is what another tenant table's foreign
	// key points at.
	`CREATE TABLE IF NOT EXISTS tasks (
		id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		tenant_id text NOT NULL REFERENCES tenants(id),
		title text NOT NULL,
		done boolean NOT NULL DEFAULT false,
		UNIQUE (tenant_id, id)
	)`,
	// UNIQUE (tenant_id, id) is already an index on those columns; an
	// earlier version of this migration made a second one.
	`DROP INDEX IF EXISTS tasks_tenant_idx`,
	`GRANT SELECT, INSERT, UPDATE, DELETE ON tasks TO tenant_app`,
	`GRANT SELECT ON tasks TO tenant_admin`,

	// A comment hangs on a task of its own tenant. The foreign key
	// carries tenant_id on both sides, because its check bypasses
	// row-level security: on task_id alone, a tenant could hang a comment
	// off another tenant's task, and tell which task ids exist by which
	// inserts fail. The same key keeps ON DELETE CASCADE inside the
	// tenant: deleting a task never reaches another tenant's rows.
	`CREATE TABLE IF NOT EXISTS task_comments (
		id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		tenant_id text NOT NULL,
		task_id bigint NOT NULL,
		body text NOT NULL,
		FOREIGN KEY (tenant_id, task_id) REFERENCES tasks (tenant_id, id) ON DELETE CASCADE
	)`,
	`GRANT SELECT, INSERT, UPDATE, DELETE ON task_comments TO tenant_app`,
	`GRANT SELECT ON task_comments TO tenant_admin`,

	// An events table, partitioned by time. Its foreign key carries
	// tenant_id for the same reason the comments' does. The table's flags do not
	// reach its partitions, and a partition queried by name gets none of
	// the table's policies. With ENABLE and FORCE of its own it answers
	// with nothing; without them it would answer with every tenant's rows
	// it holds, should it ever be granted. So each partition is flagged
	// too.
	`CREATE TABLE IF NOT EXISTS task_events (
		tenant_id text NOT NULL,
		task_id bigint NOT NULL,
		kind text NOT NULL,
		at timestamptz NOT NULL DEFAULT now(),
		PRIMARY KEY (tenant_id, task_id, at),
		FOREIGN KEY (tenant_id, task_id) REFERENCES tasks (tenant_id, id) ON DELETE CASCADE
	) PARTITION BY RANGE (at)`,
	`CREATE TABLE IF NOT EXISTS task_events_2026 PARTITION OF task_events FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')`,
	`CREATE TABLE IF NOT EXISTS task_events_2027 PARTITION OF task_events FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`,
	// The default partition takes every event past the dated ones.
	`CREATE TABLE IF NOT EXISTS task_events_later PARTITION OF task_events DEFAULT`,
	`GRANT SELECT, INSERT ON task_events TO tenant_app`,
	`GRANT SELECT ON task_events TO tenant_admin`,

	// A view the tenant role reads over a tenant table runs as its
	// reader. Without security_invoker it would run as its owner, who
	// stands above the policies, and hand the tenant every tenant's rows.
	`CREATE OR REPLACE VIEW open_tasks WITH (security_invoker = true) AS
		SELECT id, tenant_id, title FROM tasks WHERE NOT done`,
	`GRANT SELECT ON open_tasks TO tenant_app`,
}

// tenantTables are the tables that hold tenant rows and take the policies,
// and partitions are those of the partitioned one among them, which take
// the flags of their own.
var (
	tenantTables = []string{"tasks", "task_comments", "task_events"}
	partitions   = []string{"task_events_2026", "task_events_2027", "task_events_later"}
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

// seedStatements load demo data: two tenants and four users — alice
// belongs to both tenants (the picker case), bob and carol to one each,
// and ops, the operator, to none.
var seedStatements = []string{
	`INSERT INTO tenants (id, name) VALUES
		('acme', 'Acme Corp'), ('globex', 'Globex Industries')
	ON CONFLICT DO NOTHING`,
	`INSERT INTO members (tenant_id, user_id) VALUES
		('acme', 'alice'), ('globex', 'alice'),
		('acme', 'bob'), ('globex', 'carol')
	ON CONFLICT DO NOTHING`,
}

// catalogLockKey identifies the advisory lock that serializes migration
// runs. "GOTEN" in hex.
const catalogLockKey int64 = 0x474F54454E

// migrate applies the schema in one transaction: a run that fails leaves
// nothing half-applied, and the next run starts from where the last one
// committed. The transaction first takes an advisory lock — the standard
// way migration runners serialize against each other: the role statements
// are cluster-global and CREATE ROLE has no IF NOT EXISTS, so two runners
// on a fresh server can both pass the "if missing" guard before either
// commits. The lock is the transaction's, and goes with it.
//
// An advisory lock only excludes sessions that take it in the same
// database. That covers every instance of one application, which connect
// to the same database; runners that connect to different databases must
// agree on one to meet in.
func migrate(ctx context.Context, super *pgxpool.Pool, login string) error {
	return pgx.BeginFunc(ctx, super, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", catalogLockKey); err != nil {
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

// seedIfEmpty loads the demo data into a database that has no tenant yet,
// in one transaction. A database with tenants is left as it is: seeding
// it again would put back the members an operator removed.
func seedIfEmpty(ctx context.Context, super *pgxpool.Pool) error {
	return pgx.BeginFunc(ctx, super, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", catalogLockKey); err != nil {
			return fmt.Errorf("seed lock: %w", err)
		}
		var any bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM tenants)`).Scan(&any); err != nil {
			return fmt.Errorf("seed: %w", err)
		}
		if any {
			return nil
		}
		for _, stmt := range seedStatements {
			if _, err := tx.Exec(ctx, stmt); err != nil {
				return fmt.Errorf("seed %.60q...: %w", stmt, err)
			}
		}
		return nil
	})
}
