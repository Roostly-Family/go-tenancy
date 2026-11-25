package tenancy

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// checkTable runs the catalog checks for one table and returns its row
// count, 0 when there are none to count. The error is a read that
// failed: the caller stops there, because a check that could not run must
// never read as a check that passed. Each answer is recorded as the
// outcome of its check, for the report.
func (v *verifier) checkTable(ctx context.Context, t tableRef) (int64, error) {
	var kind, schema string
	var rls, forced bool
	var owner roleName
	var held roleHolds
	err := scanRoleColumns(v.tx.QueryRow(ctx, `
		SELECT c.relkind, n.nspname, c.relrowsecurity, c.relforcerowsecurity, `+roleColumns+`
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.oid = to_regclass($1)`,
		t.lookup, v.cfg.TenantRole, v.cfg.CentralRole),
		[]any{&kind, &schema, &rls, &forced}, &owner, &held)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		v.fail(CheckTableExists, t.name, "", fmt.Errorf("tenancy: verify: table %q does not exist", t.name))
		return 0, nil
	case err != nil:
		return 0, fmt.Errorf("tenancy: verify: table %q: %w", t.name, err)
	}
	v.pass(CheckTableExists, t.name, "")

	if kind != "r" && kind != "p" {
		v.fail(CheckTableKind, t.name, "", fmt.Errorf("tenancy: verify: %q is not a table", t.name))
		return 0, nil
	}
	v.pass(CheckTableKind, t.name, "")
	v.checkPrivileges(t.name, owner, held)
	v.verdict(CheckRLSEnabled, t.name, "", when(!rls, "tenancy: verify: row level security is not enabled on table %q (ALTER TABLE %s ENABLE ROW LEVEL SECURITY)", t.name, t.name))
	v.verdict(CheckRLSForced, t.name, "", when(!forced, "tenancy: verify: row level security is not forced on table %q (ALTER TABLE %s FORCE ROW LEVEL SECURITY)", t.name, t.name))
	if kind == "p" {
		if err := v.checkPartitions(ctx, t); err != nil {
			return 0, err
		}
	}

	// The policies are read where the table is, in the schema the lookup
	// resolved it to, for a plain name as for a qualified one. By table
	// name alone a same-named table in any other schema answered for this
	// one: its policies passed a table that had none, and its faults were
	// reported against a table that was in order.
	for _, role := range v.switchedInto() {
		var n int
		if err := v.tx.QueryRow(ctx, `SELECT count(*) FROM pg_policies WHERE schemaname = $3 AND tablename = $1 AND $2::name = ANY(roles)`,
			t.plain, role.name, schema).Scan(&n); err != nil {
			return 0, fmt.Errorf("tenancy: verify: table %q: %w", t.name, err)
		}
		v.verdict(CheckPolicy, t.name, role.position, when(n == 0, "tenancy: verify: table %q has no policy for role %q, so the role sees nothing (CREATE POLICY ... TO %s)", t.name, role.name, role.name))
	}

	var public int
	q := `SELECT count(*) FROM pg_policies WHERE schemaname = $2 AND tablename = $1 AND 'public' = ANY(roles)`
	args := []any{t.plain, schema}
	if err := v.tx.QueryRow(ctx, q, args...).Scan(&public); err != nil {
		return 0, fmt.Errorf("tenancy: verify: table %q: %w", t.name, err)
	}
	v.verdict(CheckPolicyPublic, t.name, "", when(public > 0, "tenancy: verify: table %q has a policy bound TO PUBLIC, which applies to every role and defeats tenant isolation", t.name))

	// The deny for the bare login. With the default INHERIT the login
	// matches the permissive policies through its memberships, so the
	// restrictive policy written for it is all that leaves a query which
	// skips the role switch nothing; dropped, the table fails open. A
	// policy applies to a role through membership, so one written for a
	// role the login inherits, or for PUBLIC, is read the way the server
	// applies it.
	var restrictive int
	q = `SELECT count(*) FROM pg_policies p
		WHERE p.schemaname = $2 AND p.tablename = $1 AND p.permissive = 'RESTRICTIVE'
		  AND EXISTS (SELECT 1 FROM unnest(p.roles) AS policy_role(name)
		              WHERE policy_role.name = 'public' OR pg_has_role(session_user, policy_role.name, 'USAGE'))`
	args = []any{t.plain, schema}
	if err := v.tx.QueryRow(ctx, q, args...).Scan(&restrictive); err != nil {
		return 0, fmt.Errorf("tenancy: verify: table %q: %w", t.name, err)
	}
	v.verdict(CheckRestrictivePolicy, t.name, RoleLogin, when(restrictive == 0, "tenancy: verify: table %q has no restrictive policy for the login role %q: a query that skips the role switch matches the permissive policies through membership and reads every row (CREATE POLICY bare_login_deny ON %s AS RESTRICTIVE TO %s USING (false))", t.name, v.login.name, t.name, v.login.quoted))

	// The count only decides whether the probes run, so it is no check of
	// the schema: it is reported when it fails, and then as a check that
	// could not decide. It is also the one read here that touches a
	// table, and the central role may hold no SELECT on it. A failed read
	// aborts the transaction, which would cost every finding, the ones
	// before it and the ones after. So the count runs inside a savepoint,
	// and a failure rolls back to that alone. A count that succeeds
	// leaves its savepoint for the commit to release.
	if _, err := v.tx.Exec(ctx, "SAVEPOINT "+countSavepoint); err != nil {
		return 0, fmt.Errorf("tenancy: verify: table %q: %w", t.name, err)
	}
	var total int64
	if err := v.tx.QueryRow(ctx, `SELECT count(*) FROM `+t.ident).Scan(&total); err != nil {
		if _, rollbackErr := v.tx.Exec(ctx, "ROLLBACK TO SAVEPOINT "+countSavepoint); rollbackErr != nil {
			return 0, fmt.Errorf("tenancy: verify: table %q: the count failed (%v) and the rollback to its savepoint failed: %w", t.name, err, rollbackErr)
		}
		v.errored(CheckRowCount, t.name, "", fmt.Errorf("tenancy: verify: counting rows in table %q: %w", t.name, err))
	}
	return total, nil
}

// countSavepoint is the savepoint each table's row count runs inside.
const countSavepoint = "tenancy_verify_count"

// checkPartitions requires ENABLE and FORCE ROW LEVEL SECURITY on every
// partition of a partitioned table, at every level. The flags on the table
// do not reach its partitions, and a partition has only its own to answer
// with: queried by name, one without them hands every tenant every row in
// it. Under the reference grants the tenant role can name it — GRANT ...
// ON ALL TABLES IN SCHEMA and the default privileges both reach
// partitions.
//
// The partitions are not checked as tables of their own. What a tenant
// reads through the table is the table's business; the flags are what
// keep a partition from answering a query that names it. Being nameable
// is also why each partition is asked, on its own, what the roles hold on
// it: a grant on one partition lets it be truncated by name.
func (v *verifier) checkPartitions(ctx context.Context, t tableRef) error {
	type partition struct {
		name        string
		rls, forced bool
		owner       roleName
		held        roleHolds
	}
	// pg_inherits lists each partition under its table, a partition that
	// is partitioned again included, so a recursive walk reaches every
	// level. UNION keeps a cycle from looping.
	partitions, err := queryAll(ctx, v.tx, `
		WITH RECURSIVE parts AS (
			SELECT inhrelid FROM pg_inherits WHERE inhparent = to_regclass($1)
			UNION
			SELECT i.inhrelid FROM pg_inherits i JOIN parts p ON i.inhparent = p.inhrelid
		)
		SELECT quote_ident(n.nspname) || '.' || quote_ident(c.relname),
		       c.relrowsecurity,
		       c.relforcerowsecurity,
		       `+roleColumns+`
		FROM parts
		JOIN pg_class c ON c.oid = parts.inhrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		ORDER BY 1`,
		func(rows pgx.Rows) (partition, error) {
			var p partition
			err := scanRoleColumns(rows, []any{&p.name, &p.rls, &p.forced}, &p.owner, &p.held)
			return p, err
		}, t.lookup, v.cfg.TenantRole, v.cfg.CentralRole)
	if err != nil {
		return err
	}
	for _, p := range partitions {
		v.checkPrivileges(p.name, p.owner, p.held)
		v.verdict(CheckRLSEnabled, p.name, "", when(!p.rls, "tenancy: verify: row level security is not enabled on partition %q of table %q (ALTER TABLE %s ENABLE ROW LEVEL SECURITY)", p.name, t.name, p.name))
		v.verdict(CheckRLSForced, p.name, "", when(!p.forced, "tenancy: verify: row level security is not forced on partition %q of table %q (ALTER TABLE %s FORCE ROW LEVEL SECURITY)", p.name, t.name, p.name))
	}
	return nil
}

// probeTable proves the wiring end to end on a table that holds rows:
// under the tenant role, an existing tenant sees exactly its own rows and
// an unknown tenant sees none. Each outcome is recorded: a probe whose
// read fails is a check that could not decide, never one that passed.
func (db *DB) probeTable(ctx context.Context, v *verifier, t tableRef, sentinel TenantID) {
	var probeTenant string
	err := db.Central(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT tenant_id FROM `+t.ident+` LIMIT 1`).Scan(&probeTenant)
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42703" {
			v.fail(CheckTenantIDColumn, t.name, "", fmt.Errorf("tenancy: verify: table %q has no tenant_id column; Verify assumes the reference schema", t.name))
		} else {
			v.errored(CheckProbeExisting, t.name, RoleTenant, fmt.Errorf("tenancy: verify: table %q: reading a probe tenant: %w", t.name, err))
		}
		return
	}
	v.pass(CheckTenantIDColumn, t.name, "")

	var centralCount int64
	if err := db.Central(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM `+t.ident+` WHERE tenant_id = $1`, probeTenant).Scan(&centralCount)
	}); err != nil {
		v.errored(CheckProbeExisting, t.name, RoleTenant, fmt.Errorf("tenancy: verify: table %q: counting the probe tenant: %w", t.name, err))
		return
	}

	// Positive probe: the real tenant must see exactly its own rows.
	// A policy expression that reads a different session setting
	// filters everything out and fails here.
	var seen int64
	if err := db.begin(ctx, pgx.TxOptions{}, TenantID(probeTenant), db.cfg.TenantRole, func(tx Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM `+t.ident).Scan(&seen)
	}); err != nil {
		v.errored(CheckProbeExisting, t.name, RoleTenant, fmt.Errorf("tenancy: verify: table %q: probing as the tenant role: %w", t.name, err))
		return
	}
	v.verdict(CheckProbeExisting, t.name, RoleTenant, when(seen != centralCount, "tenancy: verify: table %q: the tenant role sees %d of %d rows for an existing tenant; the policy does not match the configured setting %q", t.name, seen, centralCount, db.cfg.Setting))

	// Negative probe: an unknown tenant must see nothing.
	var leaked int64
	if err := db.begin(ctx, pgx.TxOptions{}, sentinel, db.cfg.TenantRole, func(tx Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM `+t.ident).Scan(&leaked)
	}); err != nil {
		v.errored(CheckProbeUnknown, t.name, RoleTenant, fmt.Errorf("tenancy: verify: table %q: probing as an unknown tenant: %w", t.name, err))
		return
	}
	v.verdict(CheckProbeUnknown, t.name, RoleTenant, when(leaked != 0, "tenancy: verify: table %q: the tenant role sees %d rows for an unknown tenant", t.name, leaked))
}
