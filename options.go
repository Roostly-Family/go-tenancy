package tenancy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Option configures a DB beyond its Config: what each transaction carries
// besides the tenant, and code that runs around each transaction. Pass
// options to New.
type Option func(*options)

// options is what the Options set.
type options struct {
	settings        func(context.Context) []Setting
	tenantGuard     func(context.Context, TenantID) error
	centralGate     func(context.Context) error
	hooks           Hooks
	rollbackTimeout time.Duration
	centralPool     Pool
	centralPoolSet  bool // WithCentralPool was given, even with a nil pool
}

// defaultRollbackTimeout bounds the rollback of a transaction whose
// context has ended: long enough for a healthy server, short enough that
// a dead one does not hold the caller.
const defaultRollbackTimeout = 5 * time.Second

// Setting is a session setting a transaction carries besides the tenant:
// a user ID or a request ID that policies, triggers or audit tables read
// with current_setting. Like the tenant it is transaction-local, set in
// the same statement as the scope, and gone at COMMIT or ROLLBACK.
type Setting struct {
	// Name is a custom parameter: a prefix, a dot and a name, such as
	// "app.user_id". The tenant's setting and role are refused: the
	// package owns those.
	Name string
	// Value is the setting's value. An empty value is set as empty, which
	// current_setting(name, true) reads as ''.
	Value string
}

// WithSettings adds the settings fn returns for a transaction's context to
// every transaction, tenant and central alike. fn runs once per
// transaction, before it begins; its settings join the scope statement,
// so they cost no round trip. A setting whose name is not a custom
// parameter, or is the tenant's setting or role, fails the transaction
// before it begins.
func WithSettings(fn func(ctx context.Context) []Setting) Option {
	return func(o *options) { o.settings = fn }
}

// Scope is what a transaction was scoped to: the role it switched into
// and, for a tenant transaction, the tenant. Hooks receive it.
type Scope struct {
	// Tenant is the transaction's tenant; empty for a central one.
	Tenant TenantID
	// Role is the role the transaction switched into: the configured
	// tenant role or central role. It is empty for a central transaction
	// on a WithCentralPool pool, which switches into no role.
	Role string
	// Central reports a central transaction: one that sees every tenant.
	Central bool
}

// Hooks is code that runs around each transaction the DB begins, for
// auditing, tracing and metrics. Every field is optional.
type Hooks struct {
	// AfterBegin runs once the transaction is scoped, before the
	// callback. Statements it runs are scoped like the callback's. An
	// error rolls the transaction back, and the callback never runs.
	AfterBegin func(ctx context.Context, tx pgx.Tx, s Scope) error

	// BeforeCommit runs after the callback returned nil, before the
	// commit, in the same transaction. An error rolls it back.
	BeforeCommit func(ctx context.Context, tx pgx.Tx, s Scope) error

	// Done runs when the transaction has ended, with the error the call
	// returns: nil after a commit. It runs for a transaction that could
	// not begin as well. If the callback panics, Done receives a non-nil
	// internal error before the panic continues unwinding.
	Done func(ctx context.Context, s Scope, err error)
}

// WithHooks runs h around every transaction the DB begins: tenant,
// central, and the ones Verify begins.
func WithHooks(h Hooks) Option {
	return func(o *options) { o.hooks = h }
}

// WithTenantGuard runs fn after FromContext succeeds and before any pool
// connection is touched — covering Tx, TxWithOptions, Batch, ReadOnlyBatch,
// Scope, and ForEachTenant. Return a non-nil error to reject suspended or
// offboarded tenants before a transaction begins.
func WithTenantGuard(fn func(ctx context.Context, id TenantID) error) Option {
	return func(o *options) { o.tenantGuard = fn }
}

// WithCentralGate runs fn before any central operation touches a pool
// connection — covering Central, CentralWithOptions, CentralBatch, and
// CentralReadOnlyBatch. It is never invoked for tenant transactions.
// Combine with WithActor / ActorFromContext to attribute and gate staff or
// system access.
func WithCentralGate(fn func(ctx context.Context) error) Option {
	return func(o *options) { o.centralGate = fn }
}

// WithCentralPool runs Central and CentralWithOptions on p instead of the
// pool New was given, and switches into no role there: the login p
// connects as is the central identity. Use it when central work already
// runs as a login of its own, such as the owner of the schema or a role
// with BYPASSRLS, which the tenant login must never be able to switch
// into. Tx and ForEachTenant stay on the pool New was given, and so does
// what Verify reads before it switches into a role.
//
// Hooks and WithSettings apply to central transactions on p as to any
// other; the Scope hooks receive has an empty Role. Leave
// Config.CentralRole empty: New panics when it is set, since nothing
// would switch into it, and when p is nil or the pool New was given.
//
// Verify and VerifyAll judge a DB with a central pool: role checks run on
// the tenant pool, central-login reachability and catalog reads run on p,
// and tenant policies are checked without requiring a central role policy.
func WithCentralPool(p Pool) Option {
	return func(o *options) { o.centralPool, o.centralPoolSet = p, true }
}

// WithRollbackTimeout bounds the rollback of a transaction that did not
// commit. The rollback runs even when the caller's context has ended, so
// the connection returns to the pool clean; d keeps an unreachable server
// from holding the caller. Default: five seconds. Non-positive values
// keep the default.
func WithRollbackTimeout(d time.Duration) Option {
	return func(o *options) {
		if d > 0 {
			o.rollbackTimeout = d
		}
	}
}

// ErrManagedTx is what Commit and Rollback return on a transaction the
// package manages: return nil from the callback to commit, or an error to
// roll back.
var ErrManagedTx = errors.New("tenancy: the transaction is managed by the package: return nil from the callback to commit, or an error to roll back")

// settingsFor runs the WithSettings function for ctx and checks what it
// returned.
func (db *DB) settingsFor(ctx context.Context) ([]Setting, error) {
	if db.opts.settings == nil {
		return nil, nil
	}
	settings := db.opts.settings(ctx)
	for _, s := range settings {
		switch {
		case !isCustomParam(s.Name):
			return nil, fmt.Errorf("tenancy: setting %q needs a prefix and a dot, such as %q", s.Name, "app.user_id")
		case strings.EqualFold(s.Name, db.cfg.Setting):
			return nil, fmt.Errorf("tenancy: setting %q is the tenant's, which the package sets", s.Name)
		}
	}
	return settings, nil
}

// isCustomParam reports whether name has the prefix.name shape PostgreSQL
// requires for custom runtime parameters.
func isCustomParam(name string) bool {
	return strings.Contains(strings.Trim(name, "."), ".")
}

func (db *DB) checkTenantGuard(ctx context.Context, id TenantID) error {
	if db.opts.tenantGuard == nil {
		return nil
	}
	return db.opts.tenantGuard(ctx, id)
}

func (db *DB) checkCentralGate(ctx context.Context) error {
	if db.opts.centralGate == nil {
		return nil
	}
	return db.opts.centralGate(ctx)
}
