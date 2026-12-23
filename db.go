package tenancy

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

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
// ability to send a batch. *pgxpool.Pool and *pgx.Conn satisfy it, and a
// simple fake satisfies it in unit tests.
//
// The package sends three shapes of batch. Two begin a transaction with
// pgx.Batch.BeginTx: one goes on to queue the scope statement, so that
// BEGIN and the scope share a round trip; the other queues nothing after
// the BEGIN, for the reads Verify makes before it switches into any role.
// A Pool must answer those with the results in queue order and, from
// BatchResults.Tx, the transaction the batch began — for a batch of one
// query as for a batch of two. This needs pgx v5.12.0 or newer. The
// third, from Batch and CentralBatch, begins none: the scope statement
// (when there is one) and the caller's queries, run as one pipeline.
//
// Pool is a frozen one-method interface: no method will be added after
// v1.0.0. Future capabilities arrive only through separate optional
// interfaces detected by type assertion.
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
	// ("tenant_admin"). Leave it empty with WithCentralPool, whose
	// transactions switch into no role.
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

// Validate reports a Config that cannot work, with every empty field read
// as its default: a setting without a dot, which PostgreSQL either refuses
// on every transaction or reads as one of its own parameters — role,
// which the tenant identifier would then overwrite; and a
// tenant role that is the central role, which would carry the central
// policies into every tenant transaction. New panics on what Validate
// reports, so a service that builds its Config from the environment can
// call Validate first and fail with an error instead.
//
// Validate judges a Config for the reference model, whose central
// transactions switch into the central role. With WithCentralPool there
// is no central role: New then requires CentralRole to be empty and skips
// the check that the two roles differ.
func (c Config) Validate() error {
	return c.validate(false)
}

// validate is Validate for a DB with or without a central pool.
func (c Config) validate(centralPool bool) error {
	var problems []error
	if centralPool && c.CentralRole != "" {
		problems = append(problems, fmt.Errorf("tenancy: config: central role %q is set with WithCentralPool, whose transactions switch into no role: leave CentralRole empty", c.CentralRole))
	}
	c = c.withDefaults()
	if !isCustomParam(c.Setting) {
		// Every server parameter the scope could overwrite — role above
		// all — is a name without a dot, so this rejects those as well.
		problems = append(problems, fmt.Errorf("tenancy: config: setting %q needs a prefix and a dot, such as %q: PostgreSQL accepts no other custom parameter, and a name without one is a server parameter such as role", c.Setting, DefaultSetting))
	}
	if !centralPool && c.TenantRole == c.CentralRole {
		problems = append(problems, fmt.Errorf("tenancy: config: the tenant role and the central role are both %q, so the central policies would apply inside every tenant transaction", c.TenantRole))
	}
	return errors.Join(problems...)
}

// DB runs tenant-scoped and central transactions against a Pool. Create it
// once with New and share it: a DB holds no request state and is safe for
// concurrent use.
type DB struct {
	pool Pool
	cfg  Config
	opts *options // behind a pointer, so a DB stays comparable
}

// New returns a DB that runs transactions on p with cfg and opts applied.
// New never opens a connection. It panics on a programming error: p is
// nil, cfg fails Validate, or WithCentralPool is given a nil pool, the
// pool p itself, or a Config that sets CentralRole.
func New(p Pool, cfg Config, opts ...Option) *DB {
	if p == nil {
		panic("tenancy: New called with a nil Pool")
	}
	o := &options{rollbackTimeout: defaultRollbackTimeout}
	for _, opt := range opts {
		if opt == nil {
			panic("tenancy: New called with a nil Option")
		}
		opt(o)
	}
	if o.centralPoolSet {
		switch {
		case o.centralPool == nil:
			panic("tenancy: WithCentralPool called with a nil Pool")
		case samePool(o.centralPool, p):
			panic("tenancy: WithCentralPool was given the tenant pool, so central transactions would run as the tenant login without a role: give it a pool that logs in as the central login")
		}
	}
	if err := cfg.validate(o.centralPoolSet); err != nil {
		panic(err.Error())
	}
	cfg = cfg.withDefaults()
	if o.centralPoolSet {
		cfg.CentralRole = ""
	}
	return &DB{pool: p, cfg: cfg, opts: o}
}

// samePool reports whether a and b are the same pool. Pools of a type
// that cannot be compared are taken to differ.
func samePool(a, b Pool) bool {
	ta := reflect.TypeOf(a)
	return ta == reflect.TypeOf(b) && ta.Comparable() && a == b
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
	if err := db.checkTenantGuard(ctx, tenant); err != nil {
		return err
	}
	return db.begin(ctx, opts, Scope{Tenant: tenant, Role: db.cfg.TenantRole}, fn)
}

// Central runs fn in a transaction under the central role, which the
// reference schema lets see every tenant's rows. With WithCentralPool it
// runs on that pool instead, as the pool's own login, and switches into
// no role. Use it for cross-tenant
// queries, administration, and login-time lookups such as "which tenants
// does this user belong to". Code running in Central must never leak rows
// into a single tenant's response: it sees data no tenant should see.
//
// The transaction fn receives is managed like a tenant one: its Commit
// and Rollback return ErrManagedTx.
func (db *DB) Central(ctx context.Context, fn func(pgx.Tx) error) error {
	return db.CentralWithOptions(ctx, pgx.TxOptions{}, fn)
}

// CentralWithOptions runs fn like Central, with explicit transaction
// options: pgx.TxOptions{AccessMode: pgx.ReadOnly} for a report that must
// not write.
func (db *DB) CentralWithOptions(ctx context.Context, opts pgx.TxOptions, fn func(pgx.Tx) error) error {
	if err := db.checkCentralGate(ctx); err != nil {
		return err
	}
	return db.beginCentral(ctx, opts, Scope{Role: db.cfg.CentralRole, Central: true}, fn)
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

// begin runs a tenant transaction, applying the scope and hooks.
func (db *DB) begin(ctx context.Context, opts pgx.TxOptions, scope Scope, fn func(Tx) error) (err error) {
	return db.beginWith(ctx, opts, scope, func(tx pgx.Tx) error {
		return fn(Tx{pgxTx: tx, tenant: scope.Tenant})
	})
}

// beginCentral runs a central transaction with a managedTx (never a
// tenancy.Tx, so callbacks cannot type-assert a central transaction into a
// tenant-scoped repository parameter).
func (db *DB) beginCentral(ctx context.Context, opts pgx.TxOptions, scope Scope, fn func(pgx.Tx) error) (err error) {
	return db.beginWith(ctx, opts, scope, func(tx pgx.Tx) error {
		return fn(managedTx{pgxTx: tx})
	})
}

var errTxPanicked = errors.New("tenancy: transaction callback panicked")

// beginWith starts a transaction, applies the scope, then drives fn to
// commit or rollback, with the hooks around it.
func (db *DB) beginWith(ctx context.Context, opts pgx.TxOptions, scope Scope, fn func(pgx.Tx) error) (err error) {
	h := db.opts.hooks
	panicking := true
	if h.Done != nil {
		defer func() {
			if panicking && err == nil {
				h.Done(ctx, scope, errTxPanicked)
				return
			}
			h.Done(ctx, scope, err)
		}()
	}
	settings, err := db.settingsFor(ctx)
	if err != nil {
		panicking = false
		return err
	}
	tx, err := db.beginScoped(ctx, opts, scope, settings)
	if err != nil {
		panicking = false
		return err
	}
	err = db.drive(ctx, tx, func(raw pgx.Tx) error {
		mtx := managedTx{pgxTx: raw}
		if h.AfterBegin != nil {
			if err := h.AfterBegin(ctx, mtx, scope); err != nil {
				return err
			}
		}
		if err := fn(raw); err != nil {
			return err
		}
		if h.BeforeCommit != nil {
			return h.BeforeCommit(ctx, mtx, scope)
		}
		return nil
	})
	panicking = false
	return err
}

// unscoped runs fn in a read-only transaction that switches into no role:
// for the reads that must be answered whoever the login can switch into.
func (db *DB) unscoped(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := db.beginPlain(ctx)
	if err != nil {
		return err
	}
	return db.drive(ctx, tx, fn)
}

// drive runs fn in tx, and commits when fn returns nil.
func (db *DB) drive(ctx context.Context, tx pgx.Tx, fn func(pgx.Tx) error) error {
	defer func() {
		// A no-op after a successful commit; rolls back when fn failed
		// before reaching Commit. WithoutCancel keeps the rollback
		// deliverable when the context died between statements, so the
		// connection returns to the pool clean; the timeout keeps a dead
		// server from holding the caller. (A cancellation that lands
		// mid-query is different: pgx closes that connection because the
		// protocol state can no longer be trusted, and the pool replaces it.)
		db.discard(ctx, tx)
	}()

	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("tenancy: commit: %w", err)
	}
	return nil
}

// beginTag is the command tag PostgreSQL answers a BEGIN with.
const beginTag = "BEGIN"

// beginPlain begins a read-only transaction on the tenant pool and scopes
// it to nothing: the batch is the BEGIN alone.
func (db *DB) beginPlain(ctx context.Context) (pgx.Tx, error) {
	batch := &pgx.Batch{}
	batch.BeginTx(pgx.TxOptions{AccessMode: pgx.ReadOnly})
	return db.beginBatch(ctx, db.pool, batch, "", false)
}

// beginScoped begins a transaction and switches it into the scope's role
// and, for a tenant scope, sets the tenant identifier, along with the
// WithSettings settings — in one round trip: BEGIN and the scope
// statement are two queries of a single batch.
//
// Every value is a bind parameter: the role name and setting come from
// Config and never from request data, and the tenant is whatever the
// context carried. There is no injection surface. Both settings are
// transaction-local: set_config with is_local true reverts at COMMIT or
// ROLLBACK, which is what makes the pattern safe with pooled connections
// and behind transaction-mode poolers.
//
// A central transaction on a central pool switches into no role: its
// batch carries the WithSettings settings alone, or nothing after the
// BEGIN when there are none.
func (db *DB) beginScoped(ctx context.Context, opts pgx.TxOptions, scope Scope, settings []Setting) (pgx.Tx, error) {
	batch := &pgx.Batch{}
	batch.BeginTx(opts)
	sql, args := db.scopeStatement(scope, settings, false)
	if sql != "" {
		batch.Queue(sql, args...)
	}
	return db.beginBatch(ctx, db.poolFor(scope), batch, scope.Role, sql != "")
}

// poolFor is the pool a scope's transaction runs on: the central pool for
// a central scope when WithCentralPool set one, else the pool New was
// given.
func (db *DB) poolFor(scope Scope) Pool {
	if scope.Central && db.opts.centralPool != nil {
		return db.opts.centralPool
	}
	return db.pool
}

// scopeStatement is the one statement that scopes a transaction: the
// role, the tenant identifier for a tenant scope, and the WithSettings
// settings, each a transaction-local set_config with bind parameters. It
// returns "" when there is nothing to set: a central scope on a central
// pool, without settings. With readOnly it also turns
// transaction_read_only on, for a batch, which has no BEGIN to say so.
func (db *DB) scopeStatement(scope Scope, settings []Setting, readOnly bool) (string, []any) {
	var sql []string
	var args []any
	set := func(name, value string) {
		sql = append(sql, fmt.Sprintf("set_config($%d, $%d, true)", len(args)+1, len(args)+2))
		args = append(args, name, value)
	}
	if scope.Role != "" {
		sql = append(sql, "set_config('role', $1, true)")
		args = append(args, scope.Role)
	}
	if !scope.Central {
		set(db.cfg.Setting, string(scope.Tenant))
	}
	for _, s := range settings {
		set(s.Name, s.Value)
	}
	if readOnly {
		sql = append(sql, "set_config('transaction_read_only', 'on', true)")
	}
	if len(sql) == 0 {
		return "", nil
	}
	return "SELECT " + strings.Join(sql, ", "), args
}

// beginBatch sends a batch to pool that begins a transaction and, when
// scoped, goes on to scope it: into role, when role is not empty. It
// returns the transaction once the pool has answered the BEGIN — and the
// scope, when there is one.
func (db *DB) beginBatch(ctx context.Context, pool Pool, batch *pgx.Batch, role string, scoped bool) (pgx.Tx, error) {
	br := pool.SendBatch(ctx, batch)
	tx := br.Tx()

	// The first result is the BEGIN. Anything else means the Pool did not
	// run the batch this package sent.
	tag, err := br.Exec()
	switch {
	case err == nil && tx == nil:
		err = errors.New("the pool returned no transaction for a batch that begins one")
	case err == nil && tag.String() != beginTag && tag.String() != "START TRANSACTION":
		err = fmt.Errorf("the batch's first result is %q, want %s", tag, beginTag)
	}
	if err != nil {
		_ = br.Close()
		db.discard(ctx, tx)
		return nil, fmt.Errorf("tenancy: begin transaction: %w", err)
	}

	if scoped {
		if _, err := br.Exec(); err != nil {
			_ = br.Close()
			db.discard(ctx, tx)
			if role == "" {
				return nil, fmt.Errorf("tenancy: set scope (central pool): %w", err)
			}
			return nil, fmt.Errorf("tenancy: set tenant scope (role %q): %w", role, err)
		}
	}

	// pgx requires the batch to be closed before the transaction is used.
	if err := br.Close(); err != nil {
		db.discard(ctx, tx)
		return nil, fmt.Errorf("tenancy: begin transaction: %w", err)
	}
	return tx, nil
}

// discard rolls back a transaction that did not commit — whose begin,
// scope or callback failed — so its connection returns to the pool
// clean, whether or not ctx has ended, within the rollback timeout. A nil
// tx — a batch that never began a transaction — has nothing to roll back.
func (db *DB) discard(ctx context.Context, tx pgx.Tx) {
	if tx == nil {
		return
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), db.opts.rollbackTimeout)
	defer cancel()
	_ = tx.Rollback(rctx)
}
