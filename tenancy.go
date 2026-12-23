// Package tenancy provides multi-tenant access to PostgreSQL using row-level
// security (RLS) for services built on pgx.
//
// The package enforces one pool-safe discipline: every tenant-scoped unit of
// work runs inside a transaction whose first statement switches the connection
// into the tenant role and sets the tenant identifier with
// set_config(..., true) — both transaction-local, so they evaporate at
// COMMIT or ROLLBACK and a pooled connection can never inherit the previous
// request's tenant. The same discipline keeps the pattern correct behind
// external poolers such as PgBouncer in transaction mode.
//
// The database schema is not managed by this package, but its reference SQL
// is: ReferenceRolesSQL creates the tenant_app / tenant_admin roles the
// package switches between and a NOINHERIT login granted both,
// ReferenceGrantsSQL grants them a schema, ProtectTableSQL makes a table a
// tenant table — ENABLE and FORCE ROW LEVEL SECURITY, a policy per role and
// a restrictive deny for the bare login — and SharedTableSQL narrows a table
// that holds no tenant rows to reading. Call them from your migrations;
// Verify and VerifyAll check what is in the database.
//
// New takes options: WithSettings adds settings to every transaction and
// WithHooks runs code around it.
//
// Tenant identity travels in the context.Context of the request:
// Middleware resolves it, WithTenant and FromContext move it, and Tx turns
// it into a transaction the database itself scopes. Missing tenants fail
// loudly with ErrNoTenant instead of silently returning zero rows.
package tenancy

import (
	"context"
	"errors"
)

// TenantID identifies a tenant. It is an opaque string: the package never
// parses, generates, or interprets it. Applications choose their own format
// (ULID, UUID, slug) and their RLS policies cast the session value to the
// tenant column's type.
type TenantID string

// ErrNoTenant is returned when a tenant-scoped operation runs in a context
// that carries no tenant. The package fails loudly rather than letting
// PostgreSQL silently return zero rows, because a missing tenant is a
// programming or configuration error, not an empty result.
var ErrNoTenant = errors.New("tenancy: no tenant in context")

type ctxKey struct{}

// WithTenant returns a copy of ctx that carries id. The zero value is not
// ignored: an empty TenantID is stored like any other and replaces any
// tenant already on ctx, so FromContext then reads no tenant (ErrNoTenant)
// rather than falling back to the outer one.
func WithTenant(ctx context.Context, id TenantID) context.Context {
	return context.WithValue(ctx, ctxKey{}, id)
}

// FromContext returns the tenant carried by ctx. It returns ErrNoTenant if
// ctx carries no tenant or an empty one.
func FromContext(ctx context.Context) (TenantID, error) {
	if ctx == nil {
		return "", ErrNoTenant
	}
	id, ok := ctx.Value(ctxKey{}).(TenantID)
	if !ok || id == "" {
		return "", ErrNoTenant
	}
	return id, nil
}

type actorKey struct{}

// WithActor returns a copy of ctx carrying actor (for example a staff user
// ID, service account, or job name) so central gates and audit hooks can
// attribute cross-tenant or staff-initiated operations.
func WithActor(ctx context.Context, actor string) context.Context {
	return context.WithValue(ctx, actorKey{}, actor)
}

// ActorFromContext returns the actor carried by ctx, and false when none
// (or an empty string) was set.
func ActorFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	actor, ok := ctx.Value(actorKey{}).(string)
	if !ok || actor == "" {
		return "", false
	}
	return actor, true
}
