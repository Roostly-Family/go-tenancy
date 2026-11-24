package tenancy

import "github.com/jackc/pgx/v5"

// Tx is a transaction that the database scopes to a tenant through
// row-level security.
//
// It embeds pgx.Tx, so it satisfies pgx.Tx and any interface built on it
// (such as sqlc's DBTX) and can be passed to code that expects a plain
// transaction. New repository code can accept Tx instead of pgx.Tx, which
// makes it a compile-time error to pass a tenantless or central transaction
// where a tenanted one is required.
//
// The embedded interface keeps that compatibility free; the price is the
// field name Tx (the package constructs values as Tx{Tx: ...}). Hand-written
// delegate methods would rename the field at the cost of twelve methods of
// churn per pgx release, so the embedding stays.
//
// Do not construct Tx yourself: DB.Tx and DB.ForEachTenant hand it to their
// callbacks.
type Tx struct {
	pgx.Tx

	tenant TenantID
}

// Tenant returns the tenant this transaction is scoped to. It is empty for
// central transactions, which are unscoped by design.
func (t Tx) Tenant() TenantID { return t.tenant }

// Tx always satisfies pgx.Tx.
var _ pgx.Tx = Tx{}
