package tenancy

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Defaults for Config fields left empty. They match the reference SQL in
// the repository README.
const (
	DefaultSetting     = "app.tenant_id"
	DefaultTenantRole  = "tenant_app"
	DefaultCentralRole = "tenant_admin"
)

// Pool is the narrowest interface the package needs from a database: the
// ability to begin a transaction. *pgxpool.Pool and *pgx.Conn satisfy it,
// and a simple fake satisfies it in unit tests.
type Pool interface {
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
}

// Config configures a DB. The zero Config is valid: every empty field falls
// back to the matching Default constant.
type Config struct {
	// Setting is the session variable that carries the tenant identifier
	// inside a transaction. Default: DefaultSetting ("app.tenant_id").
	Setting string

	// TenantRole is the PostgreSQL role tenant transactions switch into
	// with SET LOCAL ROLE. Its RLS policies restrict rows to the current
	// tenant. Default: DefaultTenantRole ("tenant_app").
	TenantRole string

	// CentralRole is the role central transactions switch into. Its RLS
	// policies allow cross-tenant access. Default: DefaultCentralRole
	// ("tenant_admin").
	CentralRole string
}

func (c Config) withDefaults() Config {
	if c.Setting == "" {
		c.Setting = DefaultSetting
	}
	if c.TenantRole == "" {
		c.TenantRole = DefaultTenantRole
	}
	if c.CentralRole == "" {
		c.CentralRole = DefaultCentralRole
	}
	return c
}

// DB runs tenant-scoped and central transactions against a Pool. Create it
// once with New and share it: a DB holds no request state and is safe for
// concurrent use.
type DB struct {
	pool Pool
	cfg  Config
}

// New returns a DB that runs transactions on p with cfg applied. New never
// opens a connection and cannot fail.
func New(p Pool, cfg Config) *DB {
	return &DB{pool: p, cfg: cfg.withDefaults()}
}

// Tx runs fn in a transaction scoped to the tenant in ctx.
//
// The transaction begins by switching into the tenant role and setting the
// tenant identifier with set_config(..., true), so every statement fn runs
// is filtered by the database's row-level security policies. The setting is
// transaction-local: it is gone when the transaction commits or rolls back,
// which is what makes the pattern safe with pooled connections.
//
// Tx returns ErrNoTenant, without touching the database, when ctx carries
// no tenant. Reads as well as writes must run inside Tx: a tenanted read
// outside a transaction has no tenant scope by design.
func (db *DB) Tx(ctx context.Context, fn func(Tx) error) error {
	tenant, err := FromContext(ctx)
	if err != nil {
		return err
	}
	return db.begin(ctx, tenant, db.cfg.TenantRole, fn)
}

// Central runs fn in a transaction under the central role, which the
// reference schema lets see every tenant's rows. Use it for cross-tenant
// queries, administration, and login-time lookups such as "which tenants
// does this user belong to". Code running in Central must never leak rows
// into a single tenant's response: it sees data no tenant should see.
func (db *DB) Central(ctx context.Context, fn func(pgx.Tx) error) error {
	return db.begin(ctx, "", db.cfg.CentralRole, func(tx Tx) error {
		return fn(tx.Tx)
	})
}

// ForEachTenant runs fn once for each tenant in ids, in order, each in its
// own transaction scoped to that tenant. The context passed to fn carries
// the tenant, so code that calls Tx on it stays inside the same tenant. It
// stops at and returns the first error, wrapped with the tenant it failed
// for.
func (db *DB) ForEachTenant(ctx context.Context, ids []TenantID, fn func(context.Context, Tx) error) error {
	for _, id := range ids {
		tenantCtx := WithTenant(ctx, id)
		err := db.Tx(tenantCtx, func(tx Tx) error {
			return fn(tenantCtx, tx)
		})
		if err != nil {
			return fmt.Errorf("tenancy: tenant %q: %w", id, err)
		}
	}
	return nil
}

// begin starts a transaction, applies the role and tenant setting, then
// drives fn to commit or rollback.
func (db *DB) begin(ctx context.Context, tenant TenantID, role string, fn func(Tx) error) error {
	tx, err := db.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("tenancy: begin transaction: %w", err)
	}
	defer func() {
		// A no-op after a successful commit; rolls back when fn or the
		// scope statements failed before reaching Commit.
		_ = tx.Rollback(ctx)
	}()

	if err := db.applyScope(ctx, tx, role, tenant); err != nil {
		return err
	}
	if err := fn(Tx{Tx: tx, tenant: tenant}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("tenancy: commit: %w", err)
	}
	return nil
}

// applyScope switches the transaction into role and, for a non-empty
// tenant, sets the tenant identifier.
//
// Role names come from Config and never from request data, and the tenant
// value is passed as a bind parameter: there is no injection surface. Both
// settings are transaction-local.
func (db *DB) applyScope(ctx context.Context, tx pgx.Tx, role string, tenant TenantID) error {
	// SET ROLE cannot take a bind parameter, so quote the configured name.
	ident := pgx.Identifier{role}.Sanitize()
	if _, err := tx.Exec(ctx, "SET LOCAL ROLE "+ident); err != nil {
		return fmt.Errorf("tenancy: set role %q: %w", role, err)
	}
	if tenant != "" {
		if _, err := tx.Exec(ctx, "SELECT set_config($1, $2, true)", db.cfg.Setting, string(tenant)); err != nil {
			return fmt.Errorf("tenancy: set tenant: %w", err)
		}
	}
	return nil
}
