# Changelog

Every release, newest first. Before v1.0.0 a minor release may break the
API; each break is listed under its release, with what to change.

## v0.5.0

### Added

- **`DB.ReadOnlyBatch(ctx, b)` and `DB.CentralReadOnlyBatch(ctx, b)`**
  send a batch as `Batch` and `CentralBatch` do, in a read-only
  transaction and still in one round trip: the scope statement also
  turns `transaction_read_only` on. PostgreSQL then refuses a write the
  batch queues with SQLSTATE 25006, and refuses a queued statement that
  tries to turn the transaction read-write again. Reach for them when a
  batch is meant only to read, so that a write that slips into a read
  path fails instead of committing. `Batch` and `CentralBatch` are
  unchanged. Read-only is PostgreSQL's meaning of it: temporary tables
  can still be written. `tenancytest`'s rollback mode enforces it too,
  and the mode ends with the batch there as well.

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
  CI now runs govulncheck, and Dependabot proposes updates weekly.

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
