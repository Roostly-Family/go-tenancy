package tenancy_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Roostly-Family/go-tenancy"
)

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

// newSchema creates an empty schema and drops it when the test ends.
func newSchema(t *testing.T, name string) {
	t.Helper()
	id := pgx.Identifier{name}.Sanitize()
	execSchema(t,
		[]string{`DROP SCHEMA IF EXISTS ` + id + ` CASCADE`},
		[]string{
			`DROP SCHEMA IF EXISTS ` + id + ` CASCADE`,
			`CREATE SCHEMA ` + id,
		})
}

// referenceGrants gives a schema the README's grants: USAGE, the
// schema-wide GRANT and the default privileges. From then on every table,
// view or partition the superuser creates in it is readable by tenant_app
// and tenant_admin from birth, exactly as in the reference deployment.
func referenceGrants(t *testing.T, name string) {
	t.Helper()
	id := pgx.Identifier{name}.Sanitize()
	execSchema(t, nil, []string{
		`GRANT USAGE ON SCHEMA ` + id + ` TO tenant_app, tenant_admin`,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA ` + id + ` TO tenant_app`,
		`GRANT SELECT ON ALL TABLES IN SCHEMA ` + id + ` TO tenant_admin`,
		`ALTER DEFAULT PRIVILEGES IN SCHEMA ` + id + ` GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO tenant_app`,
		`ALTER DEFAULT PRIVILEGES IN SCHEMA ` + id + ` GRANT SELECT ON TABLES TO tenant_admin`,
	})
}

// scratchSchema creates a schema under the reference grants: newSchema,
// then referenceGrants.
func scratchSchema(t *testing.T, name string) {
	t.Helper()
	newSchema(t, name)
	referenceGrants(t, name)
}

// tenantTableDDL protects a table the way the README does, through
// tenancy.ProtectTableSQL: ENABLE, FORCE, the tenant and central policies,
// and the restrictive deny for the bare login.
func tenantTableDDL(schema, table string) []string {
	return tenancy.ProtectTableSQL(tenancy.Config{}, loginRole, schema+"."+table)
}

// createTable makes a tenant table with the reference columns and
// protects it.
func createTable(t *testing.T, schema, table string) {
	t.Helper()
	execSchema(t, nil, append([]string{
		`CREATE TABLE ` + pgx.Identifier{schema, table}.Sanitize() + ` (
			id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			tenant_id text NOT NULL,
			name text NOT NULL
		)`,
	}, tenantTableDDL(schema, table)...))
}

// insertRow inserts one row for tenant into schema.table as the tenant
// itself, through the package: the insert passes the table's policies or
// fails loudly.
func insertRow(t *testing.T, schema, table string, tenant tenancy.TenantID, name string) {
	t.Helper()
	if err := db.Tx(tenancy.WithTenant(t.Context(), tenant), func(tx tenancy.Tx) error {
		_, err := tx.Exec(t.Context(),
			`INSERT INTO `+pgx.Identifier{schema, table}.Sanitize()+` (tenant_id, name) VALUES ($1, $2)`,
			string(tenant), name)
		return err
	}); err != nil {
		t.Fatalf("insert into %s as tenant %q: %v", table, tenant, err)
	}
}

// createPartitionedTableWith is createPartitionedTable with the
// statements that protect the parent given by the caller: the reference
// ones, or ones written for other roles.
func createPartitionedTableWith(t *testing.T, schema, table string, partitions map[string][]string, protect func(schema, table string) []string) {
	t.Helper()
	parent := pgx.Identifier{schema, table}.Sanitize()
	stmts := []string{
		`CREATE TABLE ` + parent + ` (
			id bigint GENERATED ALWAYS AS IDENTITY,
			tenant_id text NOT NULL,
			name text NOT NULL,
			PRIMARY KEY (tenant_id, id)
		) PARTITION BY LIST (tenant_id)`,
	}
	for name, tenants := range partitions {
		bound := `DEFAULT`
		if len(tenants) > 0 {
			quoted := make([]string, len(tenants))
			for i, tenant := range tenants {
				quoted[i] = `'` + tenant + `'`
			}
			bound = `FOR VALUES IN (` + strings.Join(quoted, ", ") + `)`
		}
		stmts = append(stmts, `CREATE TABLE `+pgx.Identifier{schema, name}.Sanitize()+` PARTITION OF `+parent+` `+bound)
	}
	execSchema(t, nil, append(stmts, protect(schema, table)...))
}

// requirePermissionDenied fails the test unless err is the server's
// refusal for a missing privilege, SQLSTATE 42501.
func requirePermissionDenied(t *testing.T, err error, what string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("%s: got %v, want permission denied (42501)", what, err)
	}
}

// serverVersion is the test server's server_version_num.
func serverVersion(t *testing.T) int {
	t.Helper()
	var version int
	if err := superPool.QueryRow(t.Context(), `SELECT current_setting('server_version_num')::int`).Scan(&version); err != nil {
		t.Fatalf("reading the server's version: %v", err)
	}
	return version
}

// requireServer skips a test whose fixture needs a server feature that
// arrived in version (a server_version_num): on an older server the
// fixture cannot be built, so there is nothing to prove there.
func requireServer(t *testing.T, version int, feature string) {
	t.Helper()
	if v := serverVersion(t); v < version {
		t.Skipf("%s: needs PostgreSQL %d or newer, the server is %d.%d", feature, version/10000, v/10000, v%10000)
	}
}
