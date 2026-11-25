# go-tenancy

Multi-tenant PostgreSQL access for Go services built on [pgx](https://github.com/jackc/pgx), with isolation enforced by the database itself through [row-level security](https://www.postgresql.org/docs/current/ddl-rowsecurity.html) (RLS).

One database, one schema, a `tenant_id` column on every tenant table. The package's job is to make the tenant reach PostgreSQL safely:

- **Transaction-scoped by construction.** Every tenant-scoped unit of work runs inside a transaction whose first statements switch into the tenant role and set the tenant identifier with `set_config(..., true)`. The setting dies at `COMMIT`/`ROLLBACK`, so a pooled connection can never inherit the previous request's tenant, and the pattern stays correct behind PgBouncer in transaction mode.
- **Loud failures.** A missing tenant is `tenancy.ErrNoTenant` before the database is touched — never a silent zero-row result.
- **Verifiable.** `db.Verify` turns the silent failure modes of RLS — a superuser connection, a table without `FORCE`, a policy bound to `PUBLIC`, a role never granted — into startup errors, and `db.VerifyAll` runs them on every table in the schema, not only the ones a call names.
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
                                          SELECT set_config('role', $1, true),
                                                 set_config('app.tenant_id', $2, true)
                                     (one batch: BEGIN and the scope share a round trip)
                                          ... fn runs; RLS filters every statement
                                          COMMIT  (both settings evaporate)
```

PostgreSQL does the isolation. The role switch and tenant identifier are set by one statement with two bind parameters — no injection surface — sent in the same batch as the `BEGIN`, so the two share a round trip. Both settings are transaction-local (`set_config(..., true)`). There is no session-level `SET` anywhere, so no pooler topology can leak it.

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
GRANT SELECT ON ALL TABLES IN SCHEMA public TO tenant_admin;
ALTER DEFAULT PRIVILEGES IN SCHEMA public
    GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO tenant_app;
ALTER DEFAULT PRIVILEGES IN SCHEMA public
    GRANT SELECT ON TABLES TO tenant_admin;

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

- Central gets read access only: list tenants, aggregate, administer. Add write grants to `tenant_admin` only if admin tooling needs them — least privilege keeps a central-context bug from becoming a cross-tenant write.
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

The recommended shape resolves from a client-controlled source and proves membership in the same breath — `Validating` exists so the safe composition is the easy one:

```go
tenantScoped := tenancy.Middleware(
    tenancy.Validating(
        tenancy.Cookie("tenant"), // set by your tenant picker
        func(ctx context.Context, id tenancy.TenantID) error {
            return assertMembership(ctx, db, auth.FromContext(ctx), id) // one Central query
        },
    ),
    tenancy.Subdomain("example.com"), // the host names the tenant; safe alone only with host-scoped sessions
)(authenticatedRoutes(db))

mux.Handle("/api/", tenantScoped)
```

Middleware tries resolvers in order and answers every failure with the same `404`, so tenants cannot be probed. Mount auth middleware first — `Validating`'s check reads the identity your auth middleware stored in the request context. Built-in resolvers: `Header`, `Cookie`, `Subdomain`, `PathParam`. For anything else, implement `tenancy.Resolver` or wrap a function with `tenancy.ResolverFunc`. **Never use `Header` or `Cookie` alone**: their values are client-controlled, and an unvalidated tenant identifier reads another tenant's data.

### Queries: everything runs in `db.Tx`

```go
func (r *InvoiceRepo) List(ctx context.Context, tx tenancy.Tx) ([]Invoice, error) {
    rows, err := tx.Query(ctx, `SELECT id, number FROM invoices ORDER BY number`)
    // ... scan; the database has already filtered to the request's tenant
}
```

`db.Tx` reads the tenant from `ctx`, begins the transaction, applies the role and tenant setting, and commits when your callback returns nil. Reads run inside it too — a tenanted read outside a transaction has no scope, by design. `tx` satisfies `pgx.Tx`, so sqlc-generated queries drop straight in.

For read-only paths, pass explicit transaction options: the database then rejects any write structurally (SQLSTATE 25006), on top of the RLS checks:

```go
err := db.TxWithOptions(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx tenancy.Tx) error {
    return repo.List(ctx, tx)
})
```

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

### Verify at startup

RLS failure is silence: a superuser connection, a table someone forgot to `FORCE`, a policy bound to `PUBLIC` — every query still succeeds, isolation just quietly does not exist. One call at startup (or in a health check) turns all of it into errors, including an end-to-end probe that an existing tenant sees exactly its own rows and an unknown tenant sees none. It checks the roles as well: the login role must be able to switch into each configured role, so on PostgreSQL 16 and newer a membership granted `WITH SET FALSE` is reported with the `GRANT tenant_app TO app_user WITH SET TRUE` that restores it, since running the plain `GRANT` again changes nothing; on PostgreSQL 15 and older it asks for membership, which is the right to `SET ROLE` there. Neither configured role is a superuser, has `BYPASSRLS`, or lets the tenant role reach the central one; the login role and both configured roles hold no `TRUNCATE` on the tables and own none of them, since `TRUNCATE` ignores row-level security and an owner can switch it off; and every table keeps the restrictive policy that leaves a query outside `db.Tx` with nothing. The server must also carry the fixes for CVE-2024-10976 — PostgreSQL 17.1, 16.5, 15.9, 14.14, 13.17 or 12.21 — since every transaction switches roles on a connection that caches plans, and before those fixes a cached plan could keep the policies of the role it was planned under; PostgreSQL 11 and older, which never received the fix, are reported too.

```go
if err := db.VerifyAll(ctx, tenancy.VerifyOptions{
	Shared: []string{"tenants", "members"}, // tables that hold no tenant rows
}); err != nil {
    log.Fatalf("tenancy is not enforced: %v", err)
}
```

`Verify` examines only the tables it is named, and a list drifts: a tenant table missing from its migration and from the call is readable by every tenant through the tenant role, and nothing reports it. `VerifyAll` reads the list from the catalog instead and holds every table in the schema to the checks above — and to the ones a list never reaches: a view the tenant role can read over a tenant table must be a `security_invoker` view, the tenant role must hold no `SELECT` on a materialized view, and every partition must carry `ENABLE` and `FORCE` of its own. List in `Shared` the tables that hold no tenant rows — a tenants directory, a members table — and nothing else: an entry that matches no table is reported, and every other table is held to the tenant checks. `Verify` stays for a named list, as in a test that seeds a fault on one table.

### The findings as a report

A pipeline that wants to keep the result — a deploy step, a scheduled job — gets the same run as a report beside the error. `VerifyWithReport` and `VerifyAllWithReport` return what `Verify` and `VerifyAll` return, unchanged, and a `Report` with it:

```go
report, err := db.VerifyAllWithReport(ctx, opts)
encoded, _ := json.Marshal(report)
archive(ctx, encoded) // whatever keeps evidence for you
if err != nil {
    log.Fatalf("tenancy is not enforced: %v", err)
}
```

The error is the one `VerifyAll` returns, so a caller that never opens the report fails the same way. The report names the run — when it began, the server's release, the login and both configured roles, the setting, and what was asked — and holds one finding for each check that ran:

```json
{
  "time": "2026-11-25T19:40:01.123456789Z",
  "server": "17.12",
  "login": "app_user",
  "tenant_role": "tenant_app",
  "central_role": "tenant_admin",
  "setting": "app.tenant_id",
  "schemas": ["public"],
  "findings": [
    {
      "check": "rls_enabled",
      "object": "public.notes",
      "role": "",
      "outcome": "fail",
      "message": "tenancy: verify: row level security is not enabled on table \"public.notes\" (ALTER TABLE public.notes ENABLE ROW LEVEL SECURITY)"
    },
    { "check": "policy", "object": "public.widgets", "role": "tenant", "outcome": "pass" }
  ]
}
```

Each finding carries its check, the object it examined, the role it is about and its outcome. An outcome is `pass`, `fail`, or `error` when a read failed and the check could not decide — which is never a pass. Passes are recorded too: a list with nothing in it cannot tell a schema where everything passed from one where nothing was checked. On a failure the `message` is the finding's line of the error, verbatim, so the two say the same thing in the same order. A run that stops on a failed read returns no report, and the error says what stopped it.

The check names and the JSON field names are API like the Go names: they change by addition, never by renaming. The checks are the `Check` constants in `report.go`, each with the one thing it examines.

### The SSO + tenant picker flow

1. User authenticates through your central IdP (your auth library — this package does no OIDC).
2. List their tenants with `db.Central` and a membership query.
3. The picker writes the choice to a cookie (or you use subdomains and skip the picker).
4. `Middleware(tenancy.Cookie("tenant"), ...)` resolves it on every request — add the membership-validating resolver above if the cookie is user-visible.

## Testing

### This package

```
make test          # full suite; each test binary starts a throwaway PostgreSQL
make fuzz          # search 30s for a tenant ID that escapes its scope
make apidiff       # fail on an incompatible API change since the latest tag
```

`make test` needs Docker. Each test binary starts its own `postgres:17-alpine` through [testcontainers-go](https://golang.testcontainers.org/). This package's binary stops its container when it exits, and a binary built on `tenancytest` leaves that to the testcontainers reaper, which removes it after the process ends, so nothing persists between runs and CI takes the same path as a local one. Without a reachable Docker daemon the suite fails rather than skipping: a skipped isolation proof reads as a passed one. To run against a server instead, set `TEST_DATABASE_URL` to a DSN the suite may create roles and databases on. The suite's core is the isolation proof: cross-tenant reads, updates, and inserts are blocked; a reused connection inherits nothing; concurrent tenants on shared connections never see each other's rows; the bare login role sees nothing; and a missing tenant fails loudly. The whole leak suite also runs **through PgBouncer in transaction pooling mode**, the topology where session-level state cannot survive — proving the transaction-scoped discipline rather than asserting it. Tenant IDs are client-controlled data, so the suite also proves they are inert: injection payloads, near-misses of another tenant's ID, unicode, and 10KB values each see exactly their own rows — and `make fuzz` turns that proof into a search, with Go's fuzzer generating IDs and every one held to the same property.

`make apidiff` is the compatibility gate, and CI runs it on every push to `main` and every pull request. It compares what a consumer can import with the latest release tag and fails on a change that can stop code written against that tag from compiling: an exported name removed or given another type, a package removed. A new package, name or method passes. A method added to an interface does not, because a type that implemented it may no longer — unless the interface is sealed by an unexported method, which leaves only its own package able to implement it. Nothing inside an internal package or a command is compared, because no consumer can import it. [apidiff](https://pkg.go.dev/golang.org/x/exp/apidiff) makes the judgment.

### Your application

`tenancytest` gives your app's tests the same foundation in three lines:

```go
import "github.com/Roostly-Family/go-tenancy/tenancytest"

func TestInvoices(t *testing.T) {
    h := tenancytest.New(t)          // real Postgres, reference roles, fresh database
    migrate(t, h.Super)              // your tables + policies, once
    // h is a *tenancy.DB: h.Tx, h.Central, h.Verify work as in production
}
```

For per-test transaction isolation, wrap the work in a rollback bubble — every `Tx` becomes a savepoint in one outer transaction that is rolled back at the end, with real row-level security throughout:

```go
func TestInvoices_List(t *testing.T) {
    db := h.Rollback(t)              // nothing this test writes persists
    db.Tx(tenancy.WithTenant(ctx, "acme"), func(tx tenancy.Tx) error { ... })
}
```

Rollback mode runs on a single connection (sequential tests only) and ignores transaction options; concurrency and pool-behavior tests use the harness's real pool. Importing `tenancytest` pulls in testcontainers-go, so keep it in test files. Set `TEST_DATABASE_URL` to reuse an existing server instead of starting a container (the DSN needs privileges to create roles and databases).

## Security notes

- **Client-controlled tenant sources.** `Header` and `Cookie` values come from the client. Always wrap them in `Validating` with a membership check. `Subdomain` needs none only when the host itself carries the authorization: a session scoped to that host, or a sign-in that checks membership. The `Host` header is the client's too, so a session shared across subdomains makes `Subdomain` a client-controlled source like the others — wrap it as well. `tenancy.WithTenant` itself performs no authorization — the tenant in the context is whatever your code put there.
- **Membership is checked once, at resolution.** If a user is removed from a tenant mid-request, the change is not re-checked before `Tx` runs. Window is request-lifetime; re-check inside the transaction if your threat model needs it.
- **Large objects bypass RLS.** `pg_largeobject` is a shared catalog with no tenant policies. Anything routed through `tx.LargeObjects()` is not tenant-isolated.
- **HTTP caching.** When the tenant resolves from a cookie or header, responses must not be served from a shared cache without a matching `Vary` header — otherwise tenant A's cached response can reach tenant B. Subdomain-based tenants are in the host, which caches already key on.
- **Never connect as a superuser or `BYPASSRLS` role**, and keep migrations on a separate role from the service login. `Verify` and `VerifyAll` check all of this at startup.
- **RLS fails silently by design.** Cross-tenant reads and updates return zero rows without error; cross-tenant *inserts* raise `42501`. Return the same response for every tenant lookup failure so identifiers cannot be probed.

### The schema

Row-level security is one part of the isolation. The rest is in the schema, and five rules hold it. [`examples/schema`](./examples/schema) is a migration that applies each, with a test beside it that shows what happens without it.

- **A foreign key between tenant tables carries `tenant_id` on both sides.** A foreign key's check bypasses row-level security. With the key on `id` alone, tenant A can hang a row off tenant B's parent, and can tell which ids exist by which inserts fail. `FOREIGN KEY (tenant_id, parent_id) REFERENCES parent (tenant_id, id)` refuses that row; the parent needs `UNIQUE (tenant_id, id)` for it. The same key keeps `ON DELETE CASCADE` inside the tenant: behind a key on `id` alone, B deleting its own parent deletes A's row too.
- **A unique constraint includes `tenant_id`.** Its check bypasses row-level security as well. `UNIQUE (email)` refuses B an email A holds, which also tells B that A holds it. `UNIQUE (tenant_id, email)` lets both.
- **The tenant role is granted neither `TRUNCATE` nor `REFERENCES`.** Neither is subject to row-level security. The grants in [Database setup](#database-setup) leave both out on purpose. `VerifyAll` reports a `TRUNCATE` grant; `REFERENCES` it does not check.
- **Views, partitions and materialized views follow rules of their own.** A view the tenant role can read over tenant tables is a `security_invoker` view. Every partition carries `ENABLE` and `FORCE ROW LEVEL SECURITY` of its own. The tenant role holds no `SELECT` on a materialized view. `VerifyAll` checks each.
- **A table is protected only by what its migration adds.** The schema-wide grants make every new table readable by the tenant role at once. It is a tenant table once its migration adds `ENABLE`, `FORCE` and the policies, and `VerifyAll` names one that was forgotten.

## Performance

`make bench` runs the suite once; `make bench-stat` runs it ten times and pairs with [benchstat](https://pkg.go.dev/golang.org/x/perf/cmd/benchstat) for statistically sound comparisons:

```
go install golang.org/x/perf/cmd/benchstat@latest
make bench-stat > new.txt
git stash && make bench-stat > old.txt && git stash pop
benchstat old.txt new.txt
```

What each benchmark measures:

| Benchmark | Meaning |
|---|---|
| `TxEmpty` | the floor of tenant work: BEGIN and the scope in one batch, then commit — two round trips |
| `TxEmptyCombinedScope` | the same batched begin hand-rolled against the pool — the gap to `TxEmpty` is the library's own overhead |
| `TxQuery` vs `RawTxQuery` | the total price of tenancy for a small read: the scope statement — which shares `BEGIN`'s round trip — plus any plan-cache effects of the per-transaction role switch |
| `PoolDirectQuery` | the no-transaction baseline |
| `TxInsert` / `CentralQuery` | representative write and central read |
| `ParallelTenants` | concurrent tenants on the shared pool; what isolation costs under contention |
| `TxQueries/{1,10,50}` | how the fixed scope overhead amortizes across queries in one transaction |
| `TxQueriesStickyRole` | the role-switch control (see findings) |
| `TxQueryFloor` | begin, scope and the query in one batch, then commit — the two-round-trip floor, hand-rolled; what is still on the table |
| `TenReads/{sequenced,batched}` | the application-level batching win |

Measured findings (local: Postgres 17 in Docker on an M4, ~75µs per round trip; your numbers scale with your network):

- **The tenancy overhead is round trips, nothing else.** A tenanted unit of work costs two round trips beyond a bare pooled statement — the batched `BEGIN` and scope, then the `COMMIT` — and nothing measurable on top: `TxQuery` 245µ vs `RawTxQuery` 227µ. Switching roles every transaction was isolated with the sticky-role control and measured at **effectively zero**: no optimization is warranted, and the control stays in the suite so the claim can be re-verified. The control was built to price plan invalidation; the PostgreSQL source shows there is none for this pattern — a cached plan is redone when the role it was planned for is not the one executing it, so a statement that always runs under `tenant_app` keeps its plan across transactions, and only a statement that runs under both the tenant and the central role is replanned — and the measurement agrees. The suite does not yet measure that last case.
- **Batching is the big lever.** Ten reads pipelined through one `tx.SendBatch` ran **3.2× faster** than the same reads one at a time (297µ vs 947µ) — that saving belongs to the application. The library's own slice is the batched begin: measured against a `BEGIN` followed by the scope, it made a small read **20% faster** (308µ → 245µ), an empty transaction **33% faster** (228µ → 154µ), and concurrent tenants under load 19% faster. One round trip is left on a single-statement transaction; `TxQueryFloor` hand-rolls it at 180µ, and the design notes say why it is not built.
- **The parallel path is I/O-bound.** Profiling `ParallelTenants` shows syscall and kqueue wait dominating (62% flat), with pgx's connection reader as the only library frame — the package's own CPU cost is invisible. Headroom is in round trips, not Go code.

Benchmarks run against a pre-warmed pool (`MinConns` set), so they measure transactions, not handshakes. Both shapes were adopted the same way: the single-statement scope after measuring it ~22% faster (±8%) than a two-statement form, and the batched begin after interleaved ten-run comparisons against the shape it replaced. The batch costs about 0.7 KB and 22 more allocations per transaction — pgx's batch bookkeeping, which the hand-rolled control pays too — visible in `-benchmem` and dwarfed by a round trip. Every claim in this section traces to a benchmark you can rerun.

## A complete example

[`examples/tasklist`](./examples/tasklist) is a full multi-tenant service in one directory: the reference schema as a migration, a **fake-SSO login handshake** (OIDC-shaped authorize/token exchange with a signed id token, minting a signed session cookie), the tenant picker for users in multiple tenants, membership-checked middleware, a repository whose methods *require* `tenancy.Tx`, central administration, and a `ForEachTenant` job — all tested end-to-end through `tenancytest`: the SSO handshake, tenant-switch isolation, cross-tenant 404s, forged-session and forged-tenant cookies, live membership changes, and the empty-picker edge. Start a Postgres and `go run` it; the header comment has the curl walkthrough.

[`examples/schema`](./examples/schema) is the other example: the five schema rules under [Security notes](#the-schema) as one migration, with a test per rule and no service code. Start a Postgres and `go run` it to see the schema in place.

## Design notes

- **Why transaction-scoped and not pool hooks?** Session-level settings (`SET`, `set_config(..., false)` with pool acquire/release hooks) were measured to leak under concurrent load and break entirely behind PgBouncer in transaction mode; a transaction whose first statement sets the tenant stays correct in every topology. The cost is a begin/commit around reads — two round trips, `TxEmpty` at about 0.15ms locally.
- **Why roles at all?** `current_setting`-only policies cannot distinguish "tenant code" from "anything else on the same connection". Switching into `tenant_app` inside the transaction, combined with the restrictive deny on the bare login role, means even code that bypasses this package gets default-deny.
- **Why a marker `Tx` type?** Repositories that accept `tenancy.Tx` cannot be handed a tenantless or central transaction — the compiler enforces what would otherwise be a runtime hope.
- **What's deliberately absent:** ORM adapters, migration runners, per-tenant schemas/databases, session-level `SET`, and bypass flags. Add them only when a real need appears.
- **Why does `BEGIN` share the scope's round trip?** pgx v5.12.0 can begin a transaction as the first query of a batch (`pgx.Batch.BeginTx`), so the scope statement follows it in the same round trip. Nothing else moved: the scope is still applied and verified before the callback runs, and begin and scope failures still surface before it. One more round trip is available by deferring the begin to the callback's first statement; that would move those failures inside the callback, so it stays measured (`TxQueryFloor`) rather than built.

## References

- PostgreSQL: [Row Security Policies](https://www.postgresql.org/docs/current/ddl-rowsecurity.html), [CREATE POLICY](https://www.postgresql.org/docs/current/sql-createpolicy.html), [set_config](https://www.postgresql.org/docs/current/functions-admin.html#FUNCTIONS-ADMIN-SET)
- pgx: [pgxpool](https://pkg.go.dev/github.com/jackc/pgx/v5/pgxpool)
- Prior art and pitfalls: [common-fate/tenancy](https://github.com/common-fate/tenancy), [Go, pgx and PostgreSQL RLS, measured](https://now-next.nl/en/insights/go-pgx-postgresql-row-level-security-tenant)
