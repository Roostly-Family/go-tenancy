# Coordinator's internal audit of go-tenancy

Source: the coordinator's own reading of the repository at commit `b26a0dd`
(2026-11-24) and checks it ran itself. Everything here is a fact about the
code or a checked external fact unless labelled otherwise. The five
research notes were written from the README; this file adds what only
shows up in the code, the tests, the CI configuration and the commit
history. Section 10 records the checks made after the fifth thread
(PostgreSQL row-level-security depth) reported. Where this file and a
research note disagree, this file is the one that was run, or read from
the primary source, most recently.

## 1. State of the repository

- 16 commits on `main`, no tags, no releases, no CHANGELOG. Private module
  (`github.com/Roostly-Family/go-tenancy`), `GOPRIVATE`. Nothing outside
  the repository depends on it yet (checked: no other `go.mod` under
  `~/Projects` requires it).
- Exported surface: `New`, `DB.Tx`, `DB.TxWithOptions`, `DB.Central`,
  `DB.ForEachTenant`, `DB.Verify`, `Tx` (embeds `pgx.Tx`, plus `Tenant()`),
  `Pool`, `Config`, `TenantID`, `ErrNoTenant`, `WithTenant`,
  `FromContext`, `Middleware`, `Resolver`, `ResolverFunc`, `Validating`,
  `Header`, `Cookie`, `Subdomain`, `PathParam`. In `tenancytest`: `New`,
  `DB.Rollback`, `DB.Pool`, `DB.Super`.
- One example (`examples/tasklist`): net/http, hand-written SQL, fake SSO.

## 2. API stability

- **`Pool` and `Resolver` are single-method interfaces.** A single-method
  interface cannot gain a method without breaking every implementation,
  including users' test fakes. `Pool` already broke once: commit `b26a0dd`
  replaced `BeginTx` with `SendBatch` to adopt pgx's batched begin.
- **`Pool.SendBatch` requires pgx v5.12.0 or newer** (`Batch.BeginTx`).
  `go.mod` requires v5.13.0.
- **No escape hatch for a transaction the caller began.** The scope is
  applied only inside `DB.Tx`, `DB.Central`, `DB.ForEachTenant` and the
  probes in `DB.Verify`; `beginScoped` is unexported. Anything that owns
  its own `pgx.Tx` cannot be scoped through the package.
- **Error surface.** `ErrNoTenant` is the only sentinel. Begin, scope and
  commit failures are `fmt.Errorf` wrappers: `errors.Is` reaches the cause,
  but callers can only match the message prefixes
  (`tenancy: begin transaction:`, `tenancy: set tenant scope (role ".."):`,
  `tenancy: commit:`) by string.
- **`Tx.Tx` is a public field** that hands out the underlying `pgx.Tx`.
  This is documented and safe: the scope is applied before the callback
  runs.

## 3. What `Verify` does and does not do

- It checks only the tables it is named (`Verify(ctx, tables...)`). A
  tenant table that is missing from both the migration and the call is
  invisible to it. The reference grants in the README are schema-wide
  (`ON ALL TABLES IN SCHEMA public` plus default privileges), so such a
  table is readable by every tenant through the tenant role.
- It assumes a `tenant_id` column and handles plain and partitioned tables
  only. Views, materialized views and sequences are not examined.
- The dynamic end-to-end probes run only on tables that hold rows.
- It returns one joined error. There is no structured result a pipeline
  could archive as evidence.
- It reads `session_user`, `rolsuper`, `rolbypassrls`, role membership,
  `relrowsecurity`, `relforcerowsecurity`, policies per role and policies
  bound to PUBLIC.

## 4. Middleware and resolvers

- `Middleware` answers every resolution failure with the same 404 and has
  no hook for logging or metrics on failure.
- It sets no response headers. The README warns that responses must carry
  a matching `Vary` when the tenant comes from a cookie or header; nothing
  enforces or helps with that.
- `PathParam` reads `r.PathValue(name)` and is documented for `ServeMux`
  patterns. Whether it works under other routers' middleware mounting was
  not checked.
- No resolver for a query-string parameter, a JSON Web Token claim, or a
  custom-domain lookup that needs the database.

## 5. Transaction behaviour

- `WithTenant` performs no authorization and no tenant-state check.
  `ForEachTenant` therefore processes a suspended or offboarded tenant as
  readily as an active one.
- `ForEachTenant` is sequential, stops at the first error, and takes an
  explicit list of identifiers.
- `Central` hands the callback a plain `pgx.Tx` under the central role.
  Nothing records who ran it, for which tenant, or why; there is no
  tenant-scoped path for staff tooling.
- Membership is checked once, at resolution, as the README states.
- A single-statement transaction is three round trips
  (`BEGIN` and scope in one batch, the statement, `COMMIT`). The
  two-round-trip floor, hand-rolled in `BenchmarkTxQueryFloor`, measured
  180µ against 245µ. Reaching it needs the begin deferred until the
  callback's first statement.
- The batched begin costs about 0.7 KB and 22 more allocations per
  transaction (pgx batch bookkeeping, same in the hand-rolled control).
- `BEGIN` and the scope appear to pgx tracers as one batch, not two query
  events. There are no hooks for tracing or logging the tenant or the
  scope.

## 6. Ecosystem fit (checked against the pgx v5.13.0 source)

- sqlc generated for `pgx/v5`, squirrel and goqu run inside a `tenancy.Tx`
  as it is.
- pgx's `stdlib` package has no public function that presents a `pgx.Tx`
  as a `*sql.Tx` (checked: exported API is `OpenDB`, `OpenDBFromPool`,
  `GetConnector`, `GetPoolConnector`, `RegisterConnConfig`,
  `UnregisterConnConfig`, `Driver`, `Conn`, `Stmt`, `Rows`). Tools built on
  `database/sql` — GORM, ent, sqlx — therefore cannot join a
  `tenancy.Tx`. Serving them needs a different transaction path, not a
  thin adapter.

## 7. Test harness and CI

- `tenancytest` calls `postgres.RunContainer`, which testcontainers-go
  v0.45.0 marks `Deprecated: use Run instead` (checked in the module
  source).
- The container wait strategy is a log line with occurrence 2 only.
- Rollback mode runs on one connection: sequential tests only, and
  transaction options are ignored.
- Harness coverage was 76.8% at commit `d38f978`; its message says "what
  remains is error handling for a server that fails mid-setup".
- CI runs one Go version (the `go.mod` directive, 1.27.3), one PostgreSQL
  version (`postgres:17-alpine`), one PgBouncer image (1.26.1). The
  PostgreSQL documentation current release is 19.
- Lint is `go vet` plus a `gofmt` drift check. No staticcheck or
  golangci-lint. Coverage is not gated. Benchmarks run as a 10-iteration
  smoke test with no regression threshold. Fuzzing runs 15 seconds.

## 8. External facts the coordinator checked itself

- **PostgreSQL documentation, current release 19.** "Referential
  integrity checks, such as unique or primary key constraints and foreign
  key references, always bypass row security to ensure that data integrity
  is maintained. Care must be taken when developing schemas and row level
  policies to avoid 'covert channel' leaks of information through such
  referential integrity checks." And: "Operations that apply to the whole
  table, such as TRUNCATE and REFERENCES, are not subject to row security."
  Sources: https://www.postgresql.org/docs/current/ddl-rowsecurity.html
  and https://www.postgresql.org/docs/current/sql-createpolicy.html
- **OWASP Multi Tenant Security Cheat Sheet.** It describes this
  package's design: "Begin a transaction, set the tenant context with SET
  LOCAL, or call set_config('app.current_tenant', tenant_id, true), then
  execute queries that depend on that setting in the same transaction ...
  Fail closed if the tenant context is missing or invalid". On coverage:
  "Derive the expected tenant-scoped table inventory from the schema or an
  explicit classification, then compare it with PostgreSQL's
  pg_class.relrowsecurity and relforcerowsecurity and the pg_policies
  view. Fail when a new table has no classification, RLS is disabled, or
  the expected policy is absent ... A hand-maintained table list can
  drift". On testing: "Test isolation through the same role, connection
  path, and pooling mode used by the application."
  Source: https://cheatsheetseries.owasp.org/cheatsheets/Multi_Tenant_Security_Cheat_Sheet.html
- **common-fate/tenancy** (GitHub API, 2026-11-24): `pushed_at`
  2022-03-28, not archived, 21 stars, 0 open issues.

## 9. An experiment: policy form under prepared statements

Question: does the README's reference policy,
`USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))`,
stop PostgreSQL from using a `(tenant_id, id)` index once a prepared
statement with bind parameters switches to a generic plan, which pgx's
statement cache makes the steady state? The often-cited alternative wraps
the call in a subselect so it becomes an initplan.

Method: PostgreSQL 17 (the project's test database), a scratch table of
200,000 rows across 200 tenants with an index on `(tenant_id, id)`,
`enable_seqscan = off`. A prepared statement
`SELECT count(*) FROM t WHERE id > $1` (its own predicate is not
selective) was run once per transaction for eight transactions, each
setting the role and the tenant the way the package does, then explained
with `ANALYZE, BUFFERS`. Run twice, once per policy form.

Result: no difference. Both forms gave a bitmap index scan on
`(tenant_id, id)` with the tenant predicate inside the `Index Cond`
(plain form: `tenant_id = NULLIF(current_setting(...))`; subselect form:
`tenant_id = (InitPlan 1).col1`), 1,010 shared buffer hits each, 0.3 ms
each. In an earlier run with a primary-key point lookup the plain form
showed the tenant predicate as a `Filter` after a primary-key index scan
of one row; that is the planner choosing the better index for a point
lookup, not a lost predicate.

Conclusion: for the shapes tested, on PostgreSQL 17, the reference policy
keeps index use under generic plans. This is one shape on one release;
it is not evidence that no query shape benefits from the subselect form.
The scratch table was dropped.

## 10. Checks run after the PostgreSQL research thread reported

The PostgreSQL thread's notes raised four points. Each was checked
directly; the results below are facts from the sources or from runs on
the project's PostgreSQL 17 test database, and they supersede the
researcher's wording where the two differ.

### CVE-2024-10976 matches this package's design

Source: https://www.postgresql.org/support/security/CVE-2024-10976/
(read 2026-11-24). The page says the flaw "leads to potentially
incorrect policies being applied in cases where role-specific policies
are used and a given query is planned under one role and then executed
under other roles. This scenario can happen under security definer
functions or when a common user and query is planned initially and then
re-used across multiple SET ROLEs. Applying an incorrect policy may
permit a user to complete otherwise-forbidden reads and modifications."
It applies where "a subquery, WITH query, security invoker view, or
SQL-language function references a table with a row-level-security
policy". Affected: "Versions before PostgreSQL 17.1, 16.5, 15.9, 14.14,
13.17, and 12.21"; fixes published 2024-11-14.

Why it reaches this package: one login role switches into `tenant_app`
or `tenant_admin` per transaction, pgx caches prepared statements per
connection by SQL text, and the same statement text can run under both
roles on one connection. On an unpatched server a plan made under the
central role could be reused under the tenant role. `Verify` does not
look at the server version. The same page shows PostgreSQL 19 was
released on 2026-11-19.

### Cached plans are redone on a role change only between planning and execution

Source: `src/backend/utils/cache/plancache.c`, branch `REL_17_STABLE`
(read 2026-11-24). A plan is revalidated when `plansource->rewriteRoleId
!= GetUserId()` (line 637) and redone when `plan->planRoleId !=
GetUserId()` (line 849). Nothing is keyed to the role having changed in
between.

Consequence: a statement planned under `tenant_app` and re-executed
under `tenant_app` in a later transaction is not replanned, even though
the connection returned to the login role in between. Only a statement
that runs under both the tenant and the central role is redone. The
README's performance section and `BenchmarkTxQueriesStickyRole` in
`bench_test.go` both say PostgreSQL discards cached plans whenever the
current role changes. That description is wrong; the measured
conclusion (nothing to optimise) stands. The experiment in section 9
agrees: its ninth transaction reported `Planning Time: 0.002 ms`.

### Views, materialized views and partitions are outside `Verify` today

Method: PostgreSQL 17 test database, a table with one row each for
tenants `a` and `b`, `ENABLE` and `FORCE ROW LEVEL SECURITY`, a tenant
policy with `WITH CHECK`. Several readers over it, each granted to
`tenant_app`. Counted rows as tenant `a`. Scratch objects dropped after.

| Reader | Rows visible to tenant `a` |
|---|---|
| Base table | 1 |
| View owned by the superuser | 2 |
| View owned by a plain role that owns the table, under `FORCE` | 0 |
| View owned by the superuser, `security_invoker = true` | 1 |
| Materialized view owned by the superuser | 2 |
| Partitioned parent with `ENABLE` and `FORCE` | 1 |
| Partition holding tenant `b`, queried directly | 1 |

Reading of the table:

- A view whose owner is not subject to the base table's policies returns
  every tenant's rows to any role granted `SELECT` on the view. A
  superuser migration role is such an owner. The researcher's wording
  "regardless of FORCE" is too broad: a plain table owner is subject to
  `FORCE` and, having no policy, sees nothing.
- A materialized view holds a snapshot; nothing filters it.
- `ENABLE` and `FORCE` on a partitioned table did not reach its
  partitions: `pg_class` showed `relrowsecurity = f` and
  `relforcerowsecurity = f` on both partitions. The README's schema-wide
  grants give the tenant role `SELECT` on them.

What the catalog exposes for a check (same run): `pg_class.reloptions`
reads `{security_invoker=true}` on the invoker view; `relkind` is `v`,
`m`, `p` and `r` for view, materialized view, partitioned parent and
plain table or partition; partitions of a parent can be found through
`pg_inherits`.

Not tested: whether `GRANT` without direct table grants removes the
partition exposure, materialized views that carry their own `tenant_id`
and policies, and anything on PostgreSQL 18 or 19.
