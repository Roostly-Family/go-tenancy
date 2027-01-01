# Changelog

Every release, newest first. Before v1.0.0 a minor release may break the
API; each break is listed under its release, with what to change.

## v0.10.1

### Fixed

- **`tenancytest/go.mod` requires root `v0.9.0`** (`TEN-32`): it required
  `v0.7.0`, whose root module still held `tenancytest`, so importing the
  package could fail with an ambiguous import.

## v0.10.0

### Added

- **`tenancytest.CopyStrategy` and `tenancytest.Template.Strategy`**
  (`TEN-31`): how PostgreSQL 15 and newer copies the template,
  `CopyStrategyFileCopy` or `CopyStrategyWALLog`.

### Behaviour changes

- **`tenancytest.NewFromTemplate` copies with `FILE_COPY` by default** on
  PostgreSQL 15 and newer with `fsync` off, as on the container the harness
  starts, where it measured faster. Other servers keep PostgreSQL's default.

## v0.9.0

### Added

- **`WithTenantGuard(fn)`** (`TEN-4`): optional guard run after
  `FromContext` succeeds and before touching the pool across `Tx`,
  `TxWithOptions`, `Batch`, `ReadOnlyBatch`, `Scope`, and `ForEachTenant`.
- **`WithCentralGate(fn)`, `WithActor`, and `ActorFromContext`** (`TEN-5`):
  optional gate invoked before `Central`, `CentralWithOptions`,
  `CentralBatch`, and `CentralReadOnlyBatch` (never on tenant paths).
- **`tenancyslog` subpackage** (`TEN-12`): zero-dependency `slog.Handler`
  wrapper emitting a bounded, printable tenant attribute when present.
- **`VERSIONING.md`** (`TEN-23`) and frozen one-method interface docs on
  `Pool` and `Resolver` (`TEN-2`).
- **Runnable examples & docs** (`TEN-6`, `TEN-9`–`TEN-11`, `TEN-19`–`TEN-21`,
  `TEN-24`): `examples/routers` (Gin/Echo/Fiber), `examples/river` (River
  transactional enqueue), `tenants.status` lifecycle check in
  `examples/tasklist`, 7 more `Example*` funcs for pkg.go.dev, and concise
  README tables covering tool fit, routers, background work, operations,
  staff access, PgBouncer `max_prepared_statements=0`, and audit evidence.
- **Proofs & CI gates** (`TEN-13`, `TEN-16`–`TEN-18`): `tenancytest`
  `wait.ForListeningPort` + `NewDockerClientWithOpts` + special-char/IPv6
  DSN round-trip tests; `staticcheck`, coverage floor (`make test-cover`),
  and `BenchmarkTxEmpty` allocation gate (`make check-allocs`);
  `TestTenantQueryUsesIndexCond` (`EXPLAIN`) + `BenchmarkAlternatingRoleQuery`
  + `TestPgBouncerWithoutPreparedStatements` + `integration/operations_test.go`.

### Behaviour changes

- **`Header`, `Cookie`, `QueryParam`, and `PathParam` now panic on empty or
  whitespace names**, matching `Subdomain`.

## v0.8.0

### Breaking changes

- **`github.com/Roostly-Family/go-tenancy/tenancytest` is now a separate
  nested Go module** (`tenancytest/go.mod`, tagged `tenancytest/v0.8.0`).
  The import path is unchanged, and the root module `go.mod` now requires
  only `github.com/jackc/pgx/v5` (no `testcontainers-go`, `moby/moby/api`,
  or OpenTelemetry transitive dependencies for core consumers).
  Database integration tests and runnable examples live in nested
  `integration/` and `examples/` modules. Upgrade tests with
  `go get github.com/Roostly-Family/go-tenancy/tenancytest@v0.8.0`.

## v0.7.0

### Added

- **Full `WithCentralPool` support:**
  - `ReferenceRolesSeparateCentralSQL(cfg, login, centralLogin)` creates
    the tenant role (`NOLOGIN`), tenant `login` (`LOGIN NOINHERIT`, granted
    only the tenant role), and `centralLogin` (`LOGIN BYPASSRLS`).
  - `Verify` and `VerifyAll` now verify `WithCentralPool` DBs: role checks
    run on the tenant pool, central-login reachability and catalog reads
    run on the central pool (failing if either the tenant login or tenant
    role is a member of the central pool login), and tenant policies are
    checked without requiring a central role policy.
  - `tenancytest.NewWithCentralPool`, `tenancytest.CentralLogin`,
    `tenancytest.CentralLoginPassword`, `DB.CentralPool`, and
    `DB.CentralDSN` provide a real-Postgres harness for separate central
    pools (`DB.Rollback` fails loudly on such harnesses).

## v0.6.1

### Fixed

- **`hasTxControl` (`DB.Batch` / `ReadOnlyBatch` / `CentralBatch` /
  `CentralReadOnlyBatch`)** scans past top-level semicolons (respecting
  comments, single/double quotes, and dollar-quoted strings), catching
  multi-statement strings such as `SELECT 1; COMMIT` even under simple
  protocol.
- **`tenancytest.rewriteDSN`** preserves libpq TLS parameters (`sslmode`,
  `sslrootcert`, `sslcert`, `sslkey`, `sslpassword`, `sslnegotiation`)
  instead of dropping them.
- **`tenancytest`** no longer permanently caches transient setup errors in
  `templates.built` or `servers.provisioned`.
- **Single-source SQL & helpers:** `examples/schema`, `helpers_test.go`,
  and `corners_test.go` now reuse `ReferenceGrantsSQL` / `ProtectTableSQL`
  (fixing a missing `WITH CHECK (false)` on `bare_login_deny` in
  `corners_test.go`); unified `isCustomParam` (`db.go`, `options.go`) and
  `splitTableName` (`reference.go`, `verifyrules.go`).
- **PgBouncer coverage:** `TestTenantIsolationBehindPgBouncer` uses
  `tenancytest.Login` / `LoginPassword` and also verifies `ReadOnlyBatch`
  and `DB.Scope` through PgBouncer transaction pooling.
- **Docs:** added runnable `Example*` functions for pkg.go.dev
  (`WithTenant`, `Config.Validate`, `Subdomain`, `Middleware`) and removed
  stale internal roadmap comments.

## v0.6.0

### Added

- **`DB.Scope(ctx, tx)`** applies the tenant scope to a transaction the
  caller began and returns a `tenancy.Tx` (`Commit` and `Rollback` forward
  to `tx`). Refuses a `Tx` or hook/central transaction, and refuses a `DB`
  with `AfterBegin` or `BeforeCommit` hooks (`Hooks.Done` does not run).
- **`tenancytest.AssertIsolated(tb, h, table, owner, intruder, row, opts...)`**
  proves write-side isolation on a real server: cross-tenant `INSERT`,
  `UPDATE` by primary key, `UPDATE` moving the intruder's own row to the
  owner (without `WHERE`/`RETURNING`), `DELETE`, `INSERT ... ON CONFLICT DO
  UPDATE`, and `COPY FROM`. Supports `tenancytest.WithTenantColumn` for
  non-default tenant columns.
- **`VerifyOptions` / `CheckLargeObjectPrivilege`** (`large_object_privilege`):
  `VerifyAll` checks database-wide that neither the tenant role, login
  role, nor `PUBLIC` owns or holds grants on PostgreSQL large objects.
  Findings are grouped per role/owner/grantee with up to 5 sample OIDs.
- **`Middleware` `Vary` headers, `Varyer` interface, and `QueryParam`
  resolver.** Resolvers reading headers or cookies declare them via
  `Varyer`, and `Middleware` merges them into `Vary` — including on
  default `404` and `500` responses so shared caches cannot poison valid
  tenants.

### Behaviour changes

- **`CheckLargeObjectPrivilege` fails by default in `VerifyAll`.** Services
  using PostgreSQL large objects owned by or granted to the tenant/login
  role will fail startup verification until objects are reassigned/revoked
  or `VerifyOptions.Skip` / `Severity` is configured for
  `tenancy.CheckLargeObjectPrivilege`.
- **Default `404` and `500` responses from `Middleware` now include `Vary`**
  for `Varyer` resolvers (previously only custom `NotFound`/`OnError` did).
- **`VerifyAllWithReport` returns an error** when `VerifyOptions.Tables` is
  combined with `Schemas` or `Shared`.

### Fixed

- **`views()` in `VerifyAll`** attributes login-only readable views to
  `RoleLogin` (with accurate PG < 15 `REVOKE` advice) instead of
  `RoleTenant`.
- **Custom `Rule.Run` warnings (`OutcomeWarn`)** no longer fail `Verify`
  while `Report.OK()` is true.
- **`runRules`** checks `ROLLBACK TO SAVEPOINT` / `RELEASE SAVEPOINT`
  errors (stopping before cascading `25P02`) and ignores `emit` calls after
  `Rule.Run` returns.
- **`varyWriter.WriteHeader`** keeps `Vary` merging open across 1xx
  informational responses (except `101`), and `addVary` skips blank names.
- **`probeTable`** reports a clear error when a table has rows but every
  tenant column value is `NULL`.
- **`Verify` snapshot loading** guards against tables dropped between
  `to_regclass` and `loadRelations`.
- **`Verify` SQL fix hints** quote `role.quoted` in `rulePolicyPerRole` and
  `materializedViews`; `ruleLargeObjects` deduplicates `OutcomePass` when
  tenant and login roles match.
- **`tenancytest.TenantExec`** wraps `*pgconn.PgError` with `%w` so
  `errors.As` works.
- **Docs & CI**: restored maintainer approval gates and added an
  invariant/code map to `AGENTS.md`; `scripts/apidiff.sh` requires a newer
  `CHANGELOG.md` heading when the API changes; `ci.yml` cancels only PR
  runs; `release.yml` checks tag ancestry on `origin/main`.

## v0.5.1

### Security

- **`WithSettings` rejects case-variant overrides of the tenant setting.**
  PostgreSQL parameter names are ASCII case-insensitive, so `"APP.TENANT_ID"`
  previously passed the check and overwrote `app.tenant_id`.
- **`Batch`, `ReadOnlyBatch`, `CentralBatch`, and `CentralReadOnlyBatch`
  reject transaction-control SQL anywhere in the batch**, including after
  leading whitespace or comments, and reject nil batches. Queuing `COMMIT` or
  `ROLLBACK` mid-batch previously ended the implicit transaction and ran later
  queries unscoped and read-write.
- **`ReferenceRolesSQL` picks a collision-free dollar-quote tag**, preventing
  role names containing `$do$` from breaking out of generated `DO` blocks.
- **`Central` and `CentralWithOptions` pass an unexported managed transaction
  instead of `tenancy.Tx`**, so callers cannot type-assert a central
  transaction into a repository expecting `tenancy.Tx`. `Hooks.AfterBegin` and
  `Hooks.BeforeCommit` receive the same managed wrapper.
- **`Verify` / `VerifyAll` close four false-pass gaps:** shared-table
  partitions are checked for `shared_write`, column-level `INSERT`/`UPDATE`
  grants on shared tables are detected, `view_invoker` considers partitions in
  other schemas and views readable by the login role, and partitions with
  permissive policies of their own are checked for `restrictive_policy`.
  `readsSetting` is now case-insensitive.

### Fixed

- **`Hooks.Done` receives a non-nil error when a callback panics** instead of
  reporting `err == nil`.
- **`Verify` runs catalog reads, custom rules, and probes in read-only
  transactions**, isolates each custom `Rule.Run` in a savepoint, guards nil
  `Rule.Run`, preserves `OutcomeWarn`/`OutcomeError` from custom rules, and
  releases `measureRows` savepoints after each table to avoid subtransaction
  overflow on schemas with more than 64 tables.
- **`Batch` empty-role error** names `(central pool)` instead of `role ""`.
- **`beginBatch` accepts `START TRANSACTION` command tags.**
- **Eager nil checks and defensive copies** in `New`, `MiddlewareWithOptions`,
  `Validating`, and `Subdomain` (which also trims leading dots and rejects an
  empty domain). Zero `FindingError.Error` and nil `(*Report).OK` no longer
  panic.
- **`tenancytest`**: clones option slices, uses `context.WithoutCancel` when
  rolling back savepoints, and parses libpq keyword/value DSNs via
  `pgx.ParseConfig`.

## v0.5.0

### Added

- **`DB.ReadOnlyBatch(ctx, b)` and `DB.CentralReadOnlyBatch(ctx, b)`**
  send a batch as `Batch` and `CentralBatch` do, in a read-only
  transaction and still in one round trip: PostgreSQL refuses a write
  the batch queues with SQLSTATE 25006. Reach for them when a batch is
  meant only to read. `Batch` and `CentralBatch` are unchanged.

## v0.4.0

### Added

- **`tenancytest.NewFromTemplate(tb, tpl, cfg, opts...)`** returns a
  harness whose database starts as a copy of a template, for a suite
  whose schema is too large to build again for every test. A
  `tenancytest.Template` has a `Name` and a `Build`: the harness runs
  `Build` once per server and `Name`, in whichever process asks first,
  and every other harness copies the result with `CREATE DATABASE ...
  TEMPLATE`, grants included. The template stays on the server, so put a
  hash of the migrations in `Name`. Roles and `ALTER DATABASE` settings
  are not part of a copy.

## v0.3.0

### Added

- **`DB.Batch(ctx, b)` and `DB.CentralBatch(ctx, b)`** send a `pgx.Batch`
  in one round trip, behind the tenant or central scope: the scope
  statement and the batch's queries go as one pipeline, which PostgreSQL
  runs as a transaction of its own until its Sync. Read the results as
  from pgx's `SendBatch` and close them. The batch must not begin a
  transaction, and a DB with an `AfterBegin` or `BeforeCommit` hook
  refuses batches. `tenancytest`'s rollback mode runs batches in a
  savepoint.

- **`WithCentralPool(p)`** runs `Central` on a pool of its own, as that
  pool's login, with no role switch. It suits an app whose central work
  already runs as a separate login (a schema owner, a role with
  BYPASSRLS) that the tenant login must never be able to switch into.
  Leave `Config.CentralRole` empty with it: `New` panics when it is set,
  and when the pool is nil or is the tenant pool. Hooks and `WithSettings`
  apply as usual; the hooks' `Scope.Role` is empty.

## v0.2.0

### Breaking changes

- **`New(p, cfg, opts ...Option)`** takes options. A call `New(p, cfg)`
  compiles unchanged; only code that stores `New` as a
  `func(Pool, Config) *DB` value must change.
- **`New` panics on an invalid `Config`**: a setting without a dot (such
  as `role`), or a tenant role that is the central role. Call
  `Config.Validate` first to fail with an error instead.
- **`Tx` no longer exposes its `pgx.Tx` as the field `Tx`** (`Tx.Tx`), and
  `tenancy.Tx{Tx: ...}` no longer compiles: only the package makes a Tx.
  The methods are still promoted, so a Tx still satisfies `pgx.Tx` and
  sqlc's `DBTX`.
- **`Commit` and `Rollback` inside a callback return `ErrManagedTx`**, for
  `DB.Tx`, `DB.ForEachTenant` and `DB.Central` alike. Return nil to commit,
  or an error to roll back.
- **`Middleware` answers a resolver's failure with a 500**, not the 404.
  A refusal is an error wrapping `ErrTenantDenied` (or `ErrNoTenant`), and
  still gets the uniform 404. Change a `Validating` check to return
  `ErrTenantDenied` for a caller who may not enter; a membership query that
  returns `pgx.ErrNoRows` refuses as it is. Use `MiddlewareWithOptions` to
  log failures or answer them yourself.
- **`Middleware()` with no resolver panics** when it is built.
- **The reference login is `NOINHERIT`**, and on PostgreSQL 16 and newer
  its grants say `INHERIT FALSE`. A query that skips the package is now
  refused (SQLSTATE 42501) rather than filtered to nothing by the deny
  policy. Apply `ReferenceRolesSQL` to an existing deployment, or run
  `ALTER ROLE <login> NOINHERIT` and, on 16+,
  `GRANT tenant_app, tenant_admin TO <login> WITH INHERIT FALSE`.
- **`tenancytest`** logs in as `tenancytest_login` instead of `app_user`,
  and no longer sets a password on a shared server's `app_user`.
- **Verify fails on more.** New checks fail by default:
  `login_default_role`, `login_inherits`, `policy_using`,
  `policy_with_check` and `shared_write`; `restrictive_policy` now
  requires a deny for every command, and partitions are held to the policy
  rules. Downgrade a check with `VerifyOptions.Severity` or skip it with
  `VerifyOptions.Skip`.

### Added

- `ReferenceRolesSQL`, `ReferenceGrantsSQL`, `ProtectTableSQL`,
  `ProtectPartitionSQL` and `SharedTableSQL`: the reference schema as SQL,
  generated from a `Config`.
- `WithSettings`: extra transaction-local settings, such as a user ID, set
  in the same statement as the scope.
- `WithHooks` with `Hooks` (`AfterBegin`, `BeforeCommit`, `Done`) and
  `Scope`.
- `WithRollbackTimeout`, five seconds by default: the rollback of a
  transaction whose context has ended is bounded.
- `CentralWithOptions`.
- `MiddlewareWithOptions`, `MiddlewareOptions` and `ErrTenantDenied`.
- `VerifyAll`, `VerifyWithReport` and `VerifyAllWithReport`, with
  `Report`, `Finding`, `Summary`, `Report.OK` and `FindingError`.
- `VerifyOptions`: `Tables`, `TenantColumn`, `Skip`, `Severity`, `Rules`
  (checks of your own, over a `Catalog`) and `OnFinding`.
- `tenancytest.NewWithConfig` and `tenancytest.Open`, both taking options.

### Changed

- The module needs Go 1.26.0 or newer, down from 1.27.3: the oldest its
  dependencies allow. CI runs the unit tests on that release and on the
  newest.
- `tenancytest` starts `postgres:19-alpine` by default, and CI runs the
  suite on PostgreSQL 15 to 19, the supported releases. Verify still judges
  older servers, down to the CVE-2024-10976 floor.

- Indirect dependencies `github.com/klauspost/compress` (to v1.20.2) and
  `go.opentelemetry.io/otel` (to v1.47.0) move past GO-2026-6865 and
  GO-2026-6974, which govulncheck found reachable through the examples.
  CI now runs govulncheck, and Renovate proposes updates weekly.

### Fixed

- Verify passed a second permissive policy `USING (true)`, a `WITH CHECK
  (true)`, a deny for `SELECT` only, and partitions with policies of their
  own; and failed a policy written for a group the role belongs to.
- Verify's probes compared row counts and used a text sentinel; they use
  `EXISTS`, build the unknown tenant for the column's type (text, uuid,
  integers), and run on the simple protocol so a plan cached under other
  role attributes cannot decide them.
- `tenancytest`'s rollback mode left the role and tenant of a released
  savepoint in place for the next transaction.
