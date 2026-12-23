package tenancy

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Scope applies the tenant scope to tx, a transaction the caller began, and
// returns that transaction as a Tx: from then on its statements are
// filtered by the row-level security policies exactly as they are inside
// Tx.
//
// It exists for the code that owns its transaction — a queue adapter's
// transaction manager, a unit of work that spans several repositories —
// and so cannot use Tx. The tenant is read from ctx, and the one
// statement Tx's begin sends is sent here on tx: the role switch and the
// tenant setting, every value a bind parameter.
//
// A tool built on database/sql holds a *sql.Tx, which is no pgx.Tx. It
// reaches Scope through an adapter, a pgx.Tx whose methods forward to the
// *sql.Tx.
//
// Scope cannot reach a statement that has already run: call it before the
// first one. What ran before it ran unscoped.
//
// The caller keeps the transaction. Scope neither commits nor rolls back,
// also when the scope statement fails: its error is returned the way Tx
// returns it, the transaction is left aborted, and rolling it back is the
// caller's. Because the caller owns the transaction, Commit and Rollback
// on the returned Tx forward to tx instead of returning ErrManagedTx. What
// the caller loses is the batched begin — the scope is a round trip of its
// own, where Tx sends it with the BEGIN.
//
// WithSettings applies as it does in Tx: its settings join the scope
// statement, and an invalid setting fails before tx is touched.
//
// Scope returns ErrNoTenant, without touching the database, when ctx
// carries no tenant, and panics when tx is nil, which is a programming
// error, as New does for a nil Pool.
func (db *DB) Scope(ctx context.Context, tx pgx.Tx) (Tx, error) {
	if tx == nil {
		panic("tenancy: DB.Scope called with a nil transaction")
	}
	tenant, err := FromContext(ctx)
	if err != nil {
		return Tx{}, err
	}
	settings, err := db.settingsFor(ctx)
	if err != nil {
		return Tx{}, err
	}
	role := db.cfg.TenantRole
	sql, args := db.scopeStatement(Scope{Tenant: tenant, Role: role}, settings, false)
	if _, err := tx.Exec(ctx, sql, args...); err != nil {
		return Tx{}, fmt.Errorf("tenancy: set tenant scope (role %q): %w", role, err)
	}
	return Tx{pgxTx: tx, tenant: tenant, unmanaged: true}, nil
}
