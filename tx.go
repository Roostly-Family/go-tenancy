package tenancy

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// Tx is a transaction that the database scopes to a tenant through
// row-level security.
//
// It satisfies pgx.Tx and any interface built on it (such as sqlc's DBTX),
// so it can be passed to code that expects a plain transaction. New
// repository code can accept Tx instead of pgx.Tx, which makes it a
// compile-time error to pass a tenantless or central transaction where a
// tenanted one is required.
//
// The package manages the transaction: Commit and Rollback return
// ErrManagedTx. Return nil from the callback to commit, or an error to roll
// back. A Tx is only ever made by the package — DB.Tx and DB.ForEachTenant
// hand it to their callbacks — and its fields are unexported, so code
// outside the package cannot build one around a transaction of its own.
type Tx struct {
	pgxTx

	tenant TenantID
}

// pgxTx is pgx.Tx under an unexported name, so that the embedded field is
// unexported while its methods are promoted.
type pgxTx = pgx.Tx

// Tenant returns the tenant this transaction is scoped to. It is empty for
// central transactions, which are unscoped by design.
func (t Tx) Tenant() TenantID { return t.tenant }

// Commit returns ErrManagedTx: the package commits when the callback
// returns nil. Committing early would let the callback go on outside the
// transaction, unscoped, and report a committed write as failed.
func (Tx) Commit(context.Context) error { return ErrManagedTx }

// Rollback returns ErrManagedTx: the package rolls back when the callback
// returns an error.
func (Tx) Rollback(context.Context) error { return ErrManagedTx }

// Tx always satisfies pgx.Tx.
var _ pgx.Tx = Tx{}

// managedTx wraps a non-tenant transaction (Central or Hooks) so Commit and
// Rollback return ErrManagedTx without exposing a tenancy.Tx value that
// callers could type-assert and pass to tenant repositories.
type managedTx struct {
	pgxTx
}

func (managedTx) Commit(context.Context) error   { return ErrManagedTx }
func (managedTx) Rollback(context.Context) error { return ErrManagedTx }

var _ pgx.Tx = managedTx{}
