package tenancy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Defaults for Config fields left empty. They match the reference SQL in
// the repository README.
const (
	DefaultSetting     = "app.tenant_id"
	DefaultTenantRole  = "tenant_app"
	DefaultCentralRole = "tenant_admin"
)

// Pool is the narrowest interface the package needs from a database: the
// ability to send a batch. *pgxpool.Pool and *pgx.Conn satisfy it, and a
// simple fake satisfies it in unit tests.
//
// The package sends one shape of batch — a transaction begun with
// pgx.Batch.BeginTx, then the scope statement — so that BEGIN and the scope
// share a round trip. A Pool must answer with the results in queue order
// and, from BatchResults.Tx, the transaction the batch began. This needs
// pgx v5.12.0 or newer.
type Pool interface {
	SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults
}

// Config configures a DB. The zero Config is valid: every empty field falls
// back to the matching Default constant.
type Config struct {
	// Setting is the session variable that carries the tenant identifier
	// inside a transaction. Default: DefaultSetting ("app.tenant_id").
	Setting string

	// TenantRole is the PostgreSQL role tenant transactions switch into
	// with set_config('role', ..., true). Its RLS policies restrict rows
	// to the current tenant. Default: DefaultTenantRole ("tenant_app").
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
// opens a connection; it panics only when p is nil, which is a programming
// error.
func New(p Pool, cfg Config) *DB {
	if p == nil {
		panic("tenancy: New called with a nil Pool")
	}
	return &DB{pool: p, cfg: cfg.withDefaults()}
}

// Tx runs fn in a transaction scoped to the tenant in ctx.
//
// The transaction begins by switching into the tenant role and setting the
// tenant identifier — one statement, both transaction-local — so every
// statement fn runs is filtered by the database's row-level security
// policies. The settings evaporate when the transaction commits or rolls
// back, which is what makes the pattern safe with pooled connections.
//
// Tx returns ErrNoTenant, without touching the database, when ctx carries
// no tenant. Reads as well as writes must run inside Tx: a tenanted read
// outside a transaction has no tenant scope by design.
func (db *DB) Tx(ctx context.Context, fn func(Tx) error) error {
	return db.TxWithOptions(ctx, pgx.TxOptions{}, fn)
}

// TxWithOptions runs fn like Tx, but with explicit transaction options.
// The common use is pgx.TxOptions{AccessMode: pgx.ReadOnly} for read-only
// work: the database then rejects writes inside the transaction outright,
// on top of the row-level security checks.
func (db *DB) TxWithOptions(ctx context.Context, opts pgx.TxOptions, fn func(Tx) error) error {
	tenant, err := FromContext(ctx)
	if err != nil {
		return err
	}
	return db.begin(ctx, opts, tenant, db.cfg.TenantRole, fn)
}

// Central runs fn in a transaction under the central role, which the
// reference schema lets see every tenant's rows. Use it for cross-tenant
// queries, administration, and login-time lookups such as "which tenants
// does this user belong to". Code running in Central must never leak rows
// into a single tenant's response: it sees data no tenant should see.
func (db *DB) Central(ctx context.Context, fn func(pgx.Tx) error) error {
	return db.begin(ctx, pgx.TxOptions{}, "", db.cfg.CentralRole, func(tx Tx) error {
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

// Verify checks that the database actually enforces tenancy, and reports
// every problem it finds in a single error. Run it at startup or from a
// health check: it turns the silent failure modes of row-level security
// into loud ones — a superuser or BYPASSRLS connection, a table without
// ENABLE or FORCE ROW LEVEL SECURITY, a policy bound to PUBLIC, roles that
// were never granted to the login user, or a policy expression that does
// not read the configured session setting.
//
// For each named table (plain or schema-qualified) it checks that the table
// exists, that row-level security is enabled and forced, that the tenant
// and central roles each have at least one policy, and that no policy
// applies to PUBLIC. It also checks that the login role is neither a
// superuser nor BYPASSRLS and is a member of both configured roles.
// Finally, for tables that contain rows it proves the wiring end to end:
// under the tenant role with an existing tenant's identifier set, the
// visible row count must equal the central count, and with an unknown
// tenant identifier it must be zero. Empty tables skip the dynamic probe:
// there is nothing to prove against.
//
// Verify assumes the reference schema's tenant_id column, and it only
// reads: it never writes to your tables.
func (db *DB) Verify(ctx context.Context, tables ...string) error {
	if len(tables) == 0 {
		return errors.New("tenancy: verify: no tables given")
	}

	var problems []error
	totals := make([]int64, len(tables))

	// One central transaction for every catalog check.
	err := db.Central(ctx, func(tx pgx.Tx) error {
		// Catalog checks read session_user, which SET ROLE cannot change:
		// is_superuser would report the switched-into role instead.
		var sessionUser string
		var super, bypass bool
		if err := tx.QueryRow(ctx, `SELECT session_user, rolsuper, rolbypassrls FROM pg_roles WHERE rolname = session_user`).Scan(&sessionUser, &super, &bypass); err != nil {
			return fmt.Errorf("tenancy: verify: %w", err)
		}
		if super {
			problems = append(problems, fmt.Errorf("tenancy: verify: role %q is a superuser, which bypasses every row-level security policy; connect as a non-superuser role", sessionUser))
		}
		if bypass {
			problems = append(problems, fmt.Errorf("tenancy: verify: role %q has BYPASSRLS, which bypasses every row-level security policy", sessionUser))
		}

		for _, role := range []string{db.cfg.TenantRole, db.cfg.CentralRole} {
			var member bool
			if err := tx.QueryRow(ctx, `SELECT pg_has_role(session_user, $1, 'MEMBER')`, role).Scan(&member); err != nil {
				return fmt.Errorf("tenancy: verify: %w", err)
			}
			if !member {
				problems = append(problems, fmt.Errorf("tenancy: verify: role %q is not granted to %q; SET ROLE will fail at runtime", role, sessionUser))
			}
		}

		for i, table := range tables {
			schema, plain := "", table
			if dot := strings.LastIndex(table, "."); dot >= 0 {
				schema, plain = table[:dot], table[dot+1:]
			}

			var kind string
			var rls, forced bool
			err := tx.QueryRow(ctx,
				`SELECT relkind, relrowsecurity, relforcerowsecurity FROM pg_class WHERE oid = to_regclass($1)`,
				table).Scan(&kind, &rls, &forced)
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				problems = append(problems, fmt.Errorf("tenancy: verify: table %q does not exist", table))
				continue
			case err != nil:
				return fmt.Errorf("tenancy: verify: table %q: %w", table, err)
			}

			if kind != "r" && kind != "p" {
				problems = append(problems, fmt.Errorf("tenancy: verify: %q is not a table", table))
				continue
			}
			if !rls {
				problems = append(problems, fmt.Errorf("tenancy: verify: row level security is not enabled on table %q (ALTER TABLE %s ENABLE ROW LEVEL SECURITY)", table, table))
			}
			if !forced {
				problems = append(problems, fmt.Errorf("tenancy: verify: row level security is not forced on table %q (ALTER TABLE %s FORCE ROW LEVEL SECURITY)", table, table))
			}

			for _, role := range []string{db.cfg.TenantRole, db.cfg.CentralRole} {
				var n int
				q := `SELECT count(*) FROM pg_policies WHERE tablename = $1 AND $2::name = ANY(roles)`
				args := []any{plain, role}
				if schema != "" {
					q = `SELECT count(*) FROM pg_policies WHERE schemaname = $3 AND tablename = $1 AND $2::name = ANY(roles)`
					args = append(args, schema)
				}
				if err := tx.QueryRow(ctx, q, args...).Scan(&n); err != nil {
					return fmt.Errorf("tenancy: verify: table %q: %w", table, err)
				}
				if n == 0 {
					problems = append(problems, fmt.Errorf("tenancy: verify: table %q has no policy for role %q, so the role sees nothing (CREATE POLICY ... TO %s)", table, role, role))
				}
			}

			var public int
			q := `SELECT count(*) FROM pg_policies WHERE tablename = $1 AND 'public' = ANY(roles)`
			args := []any{plain}
			if schema != "" {
				q = `SELECT count(*) FROM pg_policies WHERE schemaname = $2 AND tablename = $1 AND 'public' = ANY(roles)`
				args = append(args, schema)
			}
			if err := tx.QueryRow(ctx, q, args...).Scan(&public); err != nil {
				return fmt.Errorf("tenancy: verify: table %q: %w", table, err)
			}
			if public > 0 {
				problems = append(problems, fmt.Errorf("tenancy: verify: table %q has a policy bound TO PUBLIC, which applies to every role and defeats tenant isolation", table))
			}

			ident := pgx.Identifier(strings.Split(table, ".")).Sanitize()
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+ident).Scan(&totals[i]); err != nil {
				problems = append(problems, fmt.Errorf("tenancy: verify: counting rows in table %q: %w", table, err))
			}
		}
		return nil
	})
	if err != nil {
		// The catalog checks prefix their own failures with
		// "tenancy: verify"; a transaction that could not begin, scope or
		// commit carries its own "tenancy:" context. Wrapping here would
		// prefix either a second time.
		return err
	}

	// Dynamic probes on tables that have rows.
	sentinel := TenantID(fmt.Sprintf("tenancy-verify-%d", time.Now().UnixNano()))
	for i, table := range tables {
		if totals[i] == 0 {
			continue
		}
		ident := pgx.Identifier(strings.Split(table, ".")).Sanitize()

		var probeTenant string
		err := db.Central(ctx, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT tenant_id FROM `+ident+` LIMIT 1`).Scan(&probeTenant)
		})
		if err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "42703" {
				problems = append(problems, fmt.Errorf("tenancy: verify: table %q has no tenant_id column; Verify assumes the reference schema", table))
			} else {
				problems = append(problems, fmt.Errorf("tenancy: verify: table %q: reading a probe tenant: %w", table, err))
			}
			continue
		}

		var centralCount int64
		if err := db.Central(ctx, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM `+ident+` WHERE tenant_id = $1`, probeTenant).Scan(&centralCount)
		}); err != nil {
			problems = append(problems, fmt.Errorf("tenancy: verify: table %q: counting the probe tenant: %w", table, err))
			continue
		}

		// Positive probe: the real tenant must see exactly its own rows.
		// A policy expression that reads a different session setting
		// filters everything out and fails here.
		var seen int64
		if err := db.begin(ctx, pgx.TxOptions{}, TenantID(probeTenant), db.cfg.TenantRole, func(tx Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM `+ident).Scan(&seen)
		}); err != nil {
			problems = append(problems, fmt.Errorf("tenancy: verify: table %q: probing as the tenant role: %w", table, err))
			continue
		}
		if seen != centralCount {
			problems = append(problems, fmt.Errorf("tenancy: verify: table %q: the tenant role sees %d of %d rows for an existing tenant; the policy does not match the configured setting %q", table, seen, centralCount, db.cfg.Setting))
		}

		// Negative probe: an unknown tenant must see nothing.
		var leaked int64
		if err := db.begin(ctx, pgx.TxOptions{}, sentinel, db.cfg.TenantRole, func(tx Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM `+ident).Scan(&leaked)
		}); err != nil {
			problems = append(problems, fmt.Errorf("tenancy: verify: table %q: probing as an unknown tenant: %w", table, err))
			continue
		}
		if leaked != 0 {
			problems = append(problems, fmt.Errorf("tenancy: verify: table %q: the tenant role sees %d rows for an unknown tenant", table, leaked))
		}
	}

	return errors.Join(problems...)
}

// begin starts a transaction, applies the role and tenant setting, then
// drives fn to commit or rollback.
func (db *DB) begin(ctx context.Context, opts pgx.TxOptions, tenant TenantID, role string, fn func(Tx) error) error {
	tx, err := db.beginScoped(ctx, opts, tenant, role)
	if err != nil {
		return err
	}
	defer func() {
		// A no-op after a successful commit; rolls back when fn failed
		// before reaching Commit. WithoutCancel keeps the rollback
		// deliverable when the context died between statements, so the
		// connection returns to the pool clean. (A cancellation that lands
		// mid-query is different: pgx closes that connection because the
		// protocol state can no longer be trusted, and the pool replaces it.)
		_ = tx.Rollback(context.WithoutCancel(ctx))
	}()

	if err := fn(Tx{Tx: tx, tenant: tenant}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("tenancy: commit: %w", err)
	}
	return nil
}

// beginTag is the command tag PostgreSQL answers a BEGIN with.
const beginTag = "BEGIN"

// beginScoped begins a transaction and switches it into role and, for a
// non-empty tenant, sets the tenant identifier — in one round trip: BEGIN
// and the scope statement are two queries of a single batch.
//
// Every value is a bind parameter: the role name and setting come from
// Config and never from request data, and the tenant is whatever the
// context carried. There is no injection surface. Both settings are
// transaction-local: set_config with is_local true reverts at COMMIT or
// ROLLBACK, which is what makes the pattern safe with pooled connections
// and behind transaction-mode poolers.
func (db *DB) beginScoped(ctx context.Context, opts pgx.TxOptions, tenant TenantID, role string) (pgx.Tx, error) {
	batch := &pgx.Batch{}
	batch.BeginTx(opts)
	if tenant != "" {
		batch.Queue("SELECT set_config('role', $1, true), set_config($2, $3, true)",
			role, db.cfg.Setting, string(tenant))
	} else {
		batch.Queue("SELECT set_config('role', $1, true)", role)
	}

	br := db.pool.SendBatch(ctx, batch)
	tx := br.Tx()

	// The first result is the BEGIN. Anything else means the Pool did not
	// run the batch this package sent.
	tag, err := br.Exec()
	switch {
	case err == nil && tx == nil:
		err = errors.New("the pool returned no transaction for a batch that begins one")
	case err == nil && tag.String() != beginTag:
		err = fmt.Errorf("the batch's first result is %q, want %s", tag, beginTag)
	}
	if err != nil {
		_ = br.Close()
		discard(ctx, tx)
		return nil, fmt.Errorf("tenancy: begin transaction: %w", err)
	}

	if _, err := br.Exec(); err != nil {
		_ = br.Close()
		discard(ctx, tx)
		return nil, fmt.Errorf("tenancy: set tenant scope (role %q): %w", role, err)
	}

	// pgx requires the batch to be closed before the transaction is used.
	if err := br.Close(); err != nil {
		discard(ctx, tx)
		return nil, fmt.Errorf("tenancy: begin transaction: %w", err)
	}
	return tx, nil
}

// discard rolls back a transaction whose begin or scope failed, so its
// connection returns to the pool clean. A nil tx — a batch that never
// began a transaction — has nothing to roll back.
func discard(ctx context.Context, tx pgx.Tx) {
	if tx != nil {
		_ = tx.Rollback(context.WithoutCancel(ctx))
	}
}
