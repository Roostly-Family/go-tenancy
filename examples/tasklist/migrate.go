package main

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// The reference schema for the example: the roles, a tenants/members
// control plane (central data, no RLS), and the RLS-protected tasks table.
//
// In a real application these are your migrations, run by a role that owns
// the schema — not by the service's runtime login. Every statement is
// idempotent so the example restarts freely.
var schemaStatements = []string{
	// Roles (skip if the tenancytest harness or a previous boot made them).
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

	// The control plane: central tables, readable through the central role.
	`CREATE TABLE IF NOT EXISTS tenants (
		id text PRIMARY KEY,
		name text NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS members (
		tenant_id text NOT NULL REFERENCES tenants(id),
		user_id text NOT NULL,
		PRIMARY KEY (tenant_id, user_id)
	)`,
	`GRANT SELECT ON tenants, members TO tenant_admin`,

	// The tenant data.
	`CREATE TABLE IF NOT EXISTS tasks (
		id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		tenant_id text NOT NULL REFERENCES tenants(id),
		title text NOT NULL,
		done boolean NOT NULL DEFAULT false
	)`,
	`CREATE INDEX IF NOT EXISTS tasks_tenant_idx ON tasks (tenant_id, id)`,
	`GRANT SELECT, INSERT, UPDATE, DELETE ON tasks TO tenant_app`,
	`GRANT SELECT ON tasks TO tenant_admin`,

	// Row-level security: enabled, forced, per-role policies, and the
	// restrictive deny that keeps the bare login role from seeing anything.
	`ALTER TABLE tasks ENABLE ROW LEVEL SECURITY`,
	`ALTER TABLE tasks FORCE ROW LEVEL SECURITY`,
	`DROP POLICY IF EXISTS tenant_isolation ON tasks`,
	`CREATE POLICY tenant_isolation ON tasks TO tenant_app
		USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
		WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))`,
	`DROP POLICY IF EXISTS central_access ON tasks`,
	`CREATE POLICY central_access ON tasks TO tenant_admin USING (true)`,
	`DROP POLICY IF EXISTS bare_login_deny ON tasks`,
	`CREATE POLICY bare_login_deny ON tasks AS RESTRICTIVE TO app_user USING (false)`,
}

// seedStatements load demo data: two tenants and three users — alice
// belongs to both tenants (the picker case), bob and carol to one each.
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

// migrate applies the schema. The whole run executes while holding an
// advisory lock on one pooled connection — the standard way migration
// runners serialize against each other: the role statements are
// cluster-global and CREATE ROLE has no IF NOT EXISTS, so two runners on
// a fresh server can both pass the "if missing" guard before either
// commits.
//
// An advisory lock only excludes sessions that take it in the same
// database. That covers every instance of one application, which connect
// to the same database; runners that connect to different databases must
// agree on one to meet in.
func migrate(ctx context.Context, super *pgxpool.Pool) error {
	acq, err := super.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("migrate acquire: %w", err)
	}
	defer acq.Release()

	if _, err := acq.Exec(ctx, "SELECT pg_advisory_lock($1)", catalogLockKey); err != nil {
		return fmt.Errorf("migrate lock: %w", err)
	}
	defer func() {
		_, _ = acq.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", catalogLockKey)
	}()

	for _, stmt := range schemaStatements {
		if _, err := acq.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("migrate %.60q...: %w", stmt, err)
		}
	}
	return nil
}

func seedIfEmpty(ctx context.Context, super *pgxpool.Pool) error {
	for _, stmt := range seedStatements {
		if _, err := super.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("seed %.60q...: %w", stmt, err)
		}
	}
	return nil
}
