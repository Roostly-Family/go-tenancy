# go-tenancy

Multi-tenant PostgreSQL access for Go services built on [pgx](https://github.com/jackc/pgx), with isolation enforced by the database itself through [row-level security](https://www.postgresql.org/docs/current/ddl-rowsecurity.html) (RLS).

One database, one schema, a `tenant_id` column on every tenant table. The package's job is to make the tenant reach PostgreSQL safely:

- **Transaction-scoped by construction.** Every tenant-scoped unit of work runs inside a transaction whose first statements switch into the tenant role and set the tenant identifier with `set_config(..., true)`. The setting dies at `COMMIT`/`ROLLBACK`, so a pooled connection can never inherit the previous request's tenant, and the pattern stays correct behind PgBouncer in transaction mode.
- **Loud failures.** A missing tenant is `tenancy.ErrNoTenant` before the database is touched — never a silent zero-row result.
- **Compile-time tenancy.** Callbacks receive a `tenancy.Tx` that satisfies `pgx.Tx` (and sqlc's `DBTX`), so repositories can *require* a tenanted transaction in their signatures.
- **Central access, explicit.** Cross-tenant queries run under a separate role via `DB.Central`, and the bare login role is denied by a restrictive policy, so code that bypasses the package sees nothing.

## Install

Private module — configure access once:

```
go env -w GOPRIVATE=github.com/Roostly-Family/*
```

Then:

```
go get github.com/Roostly-Family/go-tenancy
```

## How it works

```
Middleware(Header("X-Tenant-ID"))        db.Tx(ctx, fn)
        │                                       │
        ▼                                       ▼
tenant → context.Context            BEGIN
                                         SET LOCAL ROLE tenant_app
                                         SELECT set_config('app.tenant_id', $1, true)
                                         ... fn runs; RLS filters every statement
                                         COMMIT  (tenant evaporates)
```

PostgreSQL does the isolation. `set_config(..., true)` is transaction-local, `SET LOCAL ROLE` is transaction-local, and the tenant value is always a bind parameter. There is no session-level `SET` anywhere, so no pooler topology can leak it.

## Database setup

The package does not manage your schema. Run this once as a role that owns the tables (superuser or your migration role) — it matches the defaults of `tenancy.Config{}`:

```sql
-- 1. Roles: tenant-scoped, central, and the login user that can become either.
CREATE ROLE tenant_app   NOLOGIN;
CREATE ROLE tenant_admin NOLOGIN;
CREATE ROLE app_user LOGIN PASSWORD '...';           -- your service's login user
GRANT tenant_app, tenant_admin TO app_user;

GRANT USAGE ON SCHEMA public TO tenant_app, tenant_admin;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO tenant_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO tenant_admin;
ALTER DEFAULT PRIVILEGES IN SCHEMA public
    GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO tenant_app, tenant_admin;

-- 2. Per tenant table (repeat for every table that holds tenant data):
ALTER TABLE widgets ENABLE ROW LEVEL SECURITY;
ALTER TABLE widgets FORCE  ROW LEVEL SECURITY;        -- the owner obeys too

CREATE POLICY tenant_isolation ON widgets TO tenant_app
    USING      (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

CREATE POLICY central_access ON widgets TO tenant_admin USING (true);

-- 3. Safety net: the bare login role (no SET ROLE) sees nothing. RLS policies
--    apply through role membership, so without this a query that bypasses the
--    package would match central_access and see every row.
CREATE POLICY bare_login_deny ON widgets AS RESTRICTIVE TO app_user USING (false);

-- 4. Indexes must lead with tenant_id or RLS filters degrade to seq scans.
CREATE INDEX widgets_tenant_idx ON widgets (tenant_id, id);
```

Notes:

- Cast `current_setting(...)` to your column type if `tenant_id` is not `text` (for example `::uuid`).
- `NULLIF(..., '')` makes a missing or empty tenant mean *zero rows*, never an error-free free-for-all.
- Never connect the service as a superuser or a role with `BYPASSRLS`; both bypass every policy.
- Identity columns (`GENERATED ALWAYS AS IDENTITY`) avoid per-table sequence grants.

If your roles or setting differ, configure them:

```go
db := tenancy.New(pool, tenancy.Config{
    Setting:     "my.tenant",   // default "app.tenant_id"
    TenantRole:  "tenant_app",  // default "tenant_app"
    CentralRole: "tenant_admin" // default "tenant_admin"
})
```

## Usage

### Setup

```go
pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
if err != nil { log.Fatal(err) }
db := tenancy.New(pool, tenancy.Config{})
```

### HTTP: resolve the tenant, once, in middleware

```go
mux := http.NewServeMux()

tenantScoped := tenancy.Middleware(
    tenancy.Cookie("tenant"),          // set by your tenant picker
    tenancy.Subdomain("example.com"),  // or acme.example.com
)(authenticatedRoutes(db))

mux.Handle("/api/", tenantScoped)
```

Middleware tries resolvers in order and answers every failure with the same `404`, so tenants cannot be probed. Mount auth middleware first — resolvers commonly read identity from the request context it sets. Built-in resolvers: `Header`, `Cookie`, `Subdomain`, `PathParam`. For anything else, implement `tenancy.Resolver` or wrap a function with `tenancy.ResolverFunc`:

```go
// A resolver that validates membership before the tenant reaches the DB.
tenancy.ResolverFunc(func(r *http.Request) (tenancy.TenantID, error) {
    user := auth.FromContext(r.Context())
    want := tenancy.TenantID(r.Header.Get("X-Tenant-ID"))
    ok, err := memberOf(r.Context(), db, user, want)
    if err != nil || !ok {
        return "", err // any error becomes the same 404
    }
    return want, nil
})
```

### Queries: everything runs in `db.Tx`

```go
func (r *InvoiceRepo) List(ctx context.Context, tx tenancy.Tx) ([]Invoice, error) {
    rows, err := tx.Query(ctx, `SELECT id, number FROM invoices ORDER BY number`)
    // ... scan; the database has already filtered to the request's tenant
}
```

`db.Tx` reads the tenant from `ctx`, begins the transaction, applies the role and tenant setting, and commits when your callback returns nil. Reads run inside it too — a tenanted read outside a transaction has no scope, by design. `tx` satisfies `pgx.Tx`, so sqlc-generated queries drop straight in.

Background work sets the tenant explicitly:

```go
ctx := tenancy.WithTenant(ctx, tenancy.TenantID(job.TenantID))
err := db.Tx(ctx, func(tx tenancy.Tx) error { ... })
```

### Central: cross-tenant queries, explicitly

```go
var tenants []Tenant
err := db.Central(ctx, func(tx pgx.Tx) error {
    return tx.QueryRow(ctx,
        `SELECT array_agg(t.id) FROM tenants t JOIN memberships m ON m.tenant_id = t.id
         WHERE m.user_id = $1`, userID).Scan(&tenants)
})
```

Use `Central` for login-time lookups, admin tooling, and cross-tenant analytics. It runs under the central role, so never let its results leak into a single tenant's response.

### Jobs: iterate tenants

```go
err := db.ForEachTenant(ctx, tenantIDs, func(ctx context.Context, tx tenancy.Tx) error {
    return sendInvoices(ctx, tx, mailer) // ctx already carries the tenant
})
```

Each tenant gets its own transaction; the first error stops the run, wrapped with the tenant it failed on.

### The SSO + tenant picker flow

1. User authenticates through your central IdP (your auth library — this package does no OIDC).
2. List their tenants with `db.Central` and a membership query.
3. The picker writes the choice to a cookie (or you use subdomains and skip the picker).
4. `Middleware(tenancy.Cookie("tenant"), ...)` resolves it on every request — add the membership-validating resolver above if the cookie is user-visible.

## Testing

```
make test        # full suite; spins up a throwaway Postgres via testcontainers-go
make test-fast   # reuses a persistent local container (no cold boot)
```

`make test-fast` starts (or reuses) a local `postgres:17-alpine` on port 55432 and points the suite at it through `TEST_DATABASE_URL`. CI runs `make test` with its own Docker. The suite's core is the isolation proof: cross-tenant reads, updates, and inserts are blocked; a reused connection inherits nothing; concurrent tenants on shared connections never see each other's rows; the bare login role sees nothing; and a missing tenant fails loudly.

## Design notes

- **Why transaction-scoped and not pool hooks?** Session-level settings (`SET`, `set_config(..., false)` with pool acquire/release hooks) were measured to leak under concurrent load and break entirely behind PgBouncer in transaction mode; a transaction whose first statement sets the tenant stays correct in every topology. The cost is a begin/commit around reads — about 0.14ms locally.
- **Why roles at all?** `current_setting`-only policies cannot distinguish "tenant code" from "anything else on the same connection". Switching into `tenant_app` inside the transaction, combined with the restrictive deny on the bare login role, means even code that bypasses this package gets default-deny.
- **Why a marker `Tx` type?** Repositories that accept `tenancy.Tx` cannot be handed a tenantless or central transaction — the compiler enforces what would otherwise be a runtime hope.
- **What's deliberately absent:** ORM adapters, migration runners, per-tenant schemas/databases, session-level `SET`, and bypass flags. Add them only when a real need appears.

## References

- PostgreSQL: [Row Security Policies](https://www.postgresql.org/docs/current/ddl-rowsecurity.html), [CREATE POLICY](https://www.postgresql.org/docs/current/sql-createpolicy.html), [set_config](https://www.postgresql.org/docs/current/functions-admin.html#FUNCTIONS-ADMIN-SET)
- pgx: [pgxpool](https://pkg.go.dev/github.com/jackc/pgx/v5/pgxpool)
- Prior art and pitfalls: [common-fate/tenancy](https://github.com/common-fate/tenancy), [Go, pgx and PostgreSQL RLS, measured](https://now-next.nl/en/insights/go-pgx-postgresql-row-level-security-tenant)
