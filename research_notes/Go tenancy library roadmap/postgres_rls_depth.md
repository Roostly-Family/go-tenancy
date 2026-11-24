# PostgreSQL row-level security as the tenant boundary in one shared schema

Research notes for the go-tenancy roadmap, compiled 24 November 2026.

On that date the PostgreSQL `current` documentation resolved to "PostgreSQL 19.0 Documentation" and a "Release 19" page existed — https://www.postgresql.org/docs/current/ , https://www.postgresql.org/docs/current/release-19.html . PostgreSQL source citations are to the `master` branch as fetched that day (the development branch for the release after 19), so line numbers are approximate for released versions. go-tenancy citations are to `README.md`, `db.go`, `bench_test.go`, `compose.yaml` and `pgbouncer_test.go` as read that day. Nothing in the repository was changed and no SQL in these notes was executed.

How to read the bullets: **Source** is what the linked page says (quoted where in quotation marks). **Inference** is my conclusion from cited material, sometimes combined with reading go-tenancy's code. **Recommendation** is advice, not a finding. **Unverified** marks a statement I could not confirm from a fetched source.

## Correctness: what can silently defeat isolation

### Takeaway

PostgreSQL documents a short, closed list of ways around a policy: superuser and BYPASSRLS, a table owner without FORCE, referential-integrity checks, whole-table operations such as TRUNCATE, and views and functions that run with their owner's rights. `Verify` covers the first two and PUBLIC. It does not cover views and materialized views, SECURITY DEFINER functions, tables the caller forgets to name, `WITH CHECK`, memberships of the roles it switches into, or servers older than the November 2024 plan-cache fix (CVE-2024-10976), which describes go-tenancy's exact usage pattern.

### Cited Findings

**ENABLE versus FORCE; table owner; superuser; BYPASSRLS**

- **Source** — "When row security is enabled on a table (with ALTER TABLE ... ENABLE ROW LEVEL SECURITY), all normal access to the table for selecting rows or modifying rows must be allowed by a row security policy. (However, the table's owner is typically not subject to row security policies.) If no policy exists for the table, a default-deny policy is used, meaning that no rows are visible or can be modified." — [Row Security Policies](https://www.postgresql.org/docs/current/ddl-rowsecurity.html)
- **Source** — "Superusers and roles with the BYPASSRLS attribute always bypass the row security system when accessing a table. Table owners normally bypass row security as well, though a table owner can choose to be subject to row security with ALTER TABLE ... FORCE ROW LEVEL SECURITY." Same page.
- **Source** — "Enabling and disabling row security, as well as adding policies to a table, is always the privilege of the table owner only." and "Operations that apply to the whole table, such as TRUNCATE and REFERENCES, are not subject to row security." Same page.
- **Source** — Disabling RLS "does not remove any policies that are defined on the table; they are simply ignored." Same page.
- **Source** — AWS makes the same two points for a multi-tenant audience: "PostgreSQL super users and any role created with the BYPASSRLS attribute aren't subject to table policies. Also, by default, the table owner bypasses RLS policies unless the table is altered with FORCE ROW LEVEL SECURITY." — [AWS Database Blog, 18 May 2020](https://aws.amazon.com/blogs/database/multi-tenant-data-isolation-with-postgresql-row-level-security/)
- **Source** — A first-person account of the superuser case (consultant blog, 15 January 2026): "The first version had RLS policies on every table, FORCE ROW LEVEL SECURITY switched on, the works. Cross-tenant tests still leaked: every tenant could read every other tenant's rows. … The policies were fine. The connection was not. The local Postgres container creates its default user as a superuser". The fix was two roles: a privileged migration role and "a separate application role created NOSUPERUSER NOBYPASSRLS". "If your tests run as a superuser, they are testing nothing." — [Lindsay Edwards](https://lindsayedwardsit.com/blog/what-row-level-security-wont-protect/)

**Permissive, restrictive, PUBLIC, roles**

- **Source** — "When multiple policies apply to a given query, they are combined using either OR (for permissive policies, which are the default) or using AND (for restrictive policies)." and "If no role is specified, or the special user name PUBLIC is used, then the policy applies to all users on the system." — [Row Security Policies](https://www.postgresql.org/docs/current/ddl-rowsecurity.html)
- **Source** — "there needs to be at least one permissive policy to grant access to records before restrictive policies can be usefully used to reduce that access. If only restrictive policies exist, then no records will be accessible." — [CREATE POLICY](https://www.postgresql.org/docs/current/sql-createpolicy.html)
- **Source** — The synopsis is `TO { role_name | PUBLIC | CURRENT_ROLE | CURRENT_USER | SESSION_USER }`; "normal role membership and inheritance rules apply".
- **Source (code)** — `check_role_for_policy()` returns true immediately when `roles[0] == ACL_ID_PUBLIC`; otherwise it returns true if `has_privs_of_role(user_id, roles[i])` holds for any listed role — [rowsecurity.c](https://github.com/postgres/postgres/blob/master/src/backend/rewrite/rowsecurity.c), lines 931–948 on master.
- **Source** — `pg_has_role`: "MEMBER denotes direct or indirect membership in the role without regard to what specific privileges may be conferred. USAGE denotes whether the privileges of the role are immediately available without doing SET ROLE, while SET denotes whether it is possible to change to the role using the SET ROLE" — [System Information Functions](https://www.postgresql.org/docs/current/functions-info.html)
- **Source** — "After SET ROLE, permissions checking for SQL commands is carried out as though the named role were the one that had logged in originally." and "The current session user must have the SET option for the specified role_name" — [SET ROLE](https://www.postgresql.org/docs/current/sql-set-role.html)
- **Source** — PostgreSQL 16 made inheritance per grant: "The role's default inheritance behavior can be overridden with the new GRANT ... WITH INHERIT clause. This allows inheritance of some roles and not others". It also lets roles that create roles "automatically inherit the new role's rights or the ability to SET ROLE to the new role (Robert Haas, Shi Yu)" — [Release 16](https://www.postgresql.org/docs/current/release-16.html)

**Views and materialized views**

- **Source** — "permission checks and policies for the tables which are referenced by a view will use the view owner's rights and any policies which apply to the view owner, except if the view is defined using the security_invoker option" — [CREATE POLICY](https://www.postgresql.org/docs/current/sql-createpolicy.html)
- **Source** — "If any of the underlying base relations has row-level security enabled, then by default, the row-level security policies of the view owner are applied". `security_invoker` "causes the underlying base relations to be checked against the privileges of the user of the view rather than the view owner". Also: "a view with security_invoker set to false is not equivalent to a SECURITY DEFINER function and those concepts should not be confused." — [CREATE VIEW](https://www.postgresql.org/docs/current/sql-createview.html)
- **Source** — Supabase: "In Postgres 15 and above, make a view obey the RLS policies of its underlying tables … by setting security_invoker = true." — [Supabase RLS guide](https://supabase.com/docs/guides/database/postgres/row-level-security)
- **Source (code)** — `REFRESH MATERIALIZED VIEW` switches to the matview owner before running the defining query: `SetUserIdAndSecContext(relowner, ...)`. A comment notes "REFRESH MAT VIEW is only able to be run by the owner of the mat view (or a superuser)". — [matview.c](https://github.com/postgres/postgres/blob/master/src/backend/commands/matview.c), lines 183–191 and 665–667 on master.
- **Source (measured, PostgreSQL 17)** — A view owned by the table owner returned all three tenants without FORCE and only the caller's tenant with FORCE. A view owned by a BYPASSRLS role "returned all three tenants with and without FORCE, and even after the application lost its right to read the table". A `security_invoker` view returned only the caller's tenant. A materialized view returned "whatever its owner's policy let through at the last refresh". — [Now-Next, 4 October 2026](https://now-next.nl/en/insights/postgresql-views-row-level-security-security-invoker/). Note: this is the same site the go-tenancy README lists as prior art; it is the author's own measurement, not an independent one.
- **Source** — Supabase's linter has a rule for it: "A view in the public schema runs with elevated privileges and ignores Row-Level Security, which could expose more data through the API than intended." — [Database linter](https://supabase.com/docs/guides/database/database-linter)

**SECURITY DEFINER functions**

- **Source** — A SECURITY DEFINER function "is to be executed with the privileges of the user that owns it"; the docs add a "Writing SECURITY DEFINER Functions Safely" section centred on pinning `search_path`. — [CREATE FUNCTION](https://www.postgresql.org/docs/current/sql-createfunction.html)
- **Source** — "SET ROLE cannot be used within a SECURITY DEFINER function." — [SET ROLE](https://www.postgresql.org/docs/current/sql-set-role.html). The matching error text in the GUC machinery is `cannot set parameter "%s" within security-definer function` — [guc.c](https://github.com/postgres/postgres/blob/master/src/backend/utils/misc/guc.c)
- **Source** — Supabase: "A 'security definer' function runs using the same role that created the function. This means that if you create a role with a superuser (like postgres), then that function will have bypassrls privileges." — [Supabase RLS guide](https://supabase.com/docs/guides/database/postgres/row-level-security)
- **Source** — A session-level SET made inside a function persists: "a regular SET command overrides any surrounding function's SET option; its effects will persist unless rolled back." — [SET](https://www.postgresql.org/docs/current/sql-set.html)

**Foreign keys and unique constraints**

- **Source** — "Referential integrity checks, such as unique or primary key constraints and foreign key references, always bypass row security to ensure that data integrity is maintained. Care must be taken … to avoid "covert channel" leaks of information through such referential integrity checks." — [Row Security Policies](https://www.postgresql.org/docs/current/ddl-rowsecurity.html)
- **Source** — "policies will be applied for explicit queries against tables in the database, [but] they are not applied when the system is performing internal referential integrity checks or validating constraints." The suggested mitigations are to stop users from writing rows "which might possibly indicate a value they are not otherwise able to see, or by using generated values (e.g., surrogate keys) instead of keys with external meanings." — [CREATE POLICY](https://www.postgresql.org/docs/current/sql-createpolicy.html)

**How policy expressions are evaluated**

- **Source** — The expression "will be evaluated for each row prior to any conditions or functions coming from the user's query. (The only exceptions to this rule are leakproof functions …)". "Policy expressions are run as part of the query and with the privileges of the user running the query". — [Row Security Policies](https://www.postgresql.org/docs/current/ddl-rowsecurity.html)
- **Source** — Without `WITH CHECK`, the `USING` expression is reused for writes, so a read filter also blocks cross-tenant inserts. A violating write raises an error (`ERROR: new row violates row-level security policy for table "tenant"`); a cross-tenant update is silent (`UPDATE 0`). — [AWS Database Blog, 18 May 2020](https://aws.amazon.com/blogs/database/multi-tenant-data-isolation-with-postgresql-row-level-security/)
- **Source** — Policies that consult other tables by sub-SELECT carry a documented race: under READ COMMITTED a concurrent reader "is possible for her to see" data the policy change was meant to hide. — [Row Security Policies](https://www.postgresql.org/docs/current/ddl-rowsecurity.html)

**COPY**

- **Source (code)** — COPY consults RLS: "check_enable_rls will ereport(ERROR) if the user has requested something invalid and will otherwise indicate if we should enable" it — [copy.c](https://github.com/postgres/postgres/blob/master/src/backend/commands/copy.c), lines 232–242 on master.
- **Source** — "the COPY FROM during restore does not support row security." — [pg_dump](https://www.postgresql.org/docs/current/app-pgdump.html)

**A reused plan can carry the wrong role's policies**

- **Source** — CVE-2024-10976 (published 14 November 2024): "Incomplete tracking in PostgreSQL of tables with row security allows a reused query to view or change different rows from those intended. CVE-2023-2455 and CVE-2016-2193 fixed most interaction between row security and user ID changes. They missed cases where a subquery, WITH query, security invoker view, or SQL-language function references a table with a row-level security policy. … it leads to potentially incorrect policies being applied in cases where role-specific policies are used and a given query is planned under one role and then executed under other roles. This scenario can happen under security definer functions or when a common user and query is planned initially and then re-used across multiple SET ROLEs. Applying an incorrect policy may permit a user to complete otherwise-forbidden reads and modificat[ions]" — [NVD](https://nvd.nist.gov/vuln/detail/CVE-2024-10976)

**Silent-failure catalogue from tooling vendors**

- **Source** — Supabase's linter names the states that look healthy and are not: RLS not enabled in a public schema ("Anyone with your project URL can read, edit, and delete all data in this table because Row-Level Security is not enabled."), a policy that "exists but has no effect because Row-Level Security hasn't been turned on", RLS enabled with no policies, and a view that bypasses RLS. — [Database linter](https://supabase.com/docs/guides/database/database-linter)
- **Source** — Atlas's guide: "a single missing ENABLE ROW LEVEL SECURITY turns a table into a public endpoint … The common thread is that RLS lives outside the software development lifecycle." — [Atlas RLS policy guide](https://atlasgo.io/guides/rls-policy) (undated page, fetched 24 November 2026)

### Inferences

- **Inference — views are the most exposed gap in the reference schema.** `Verify` reports anything whose `relkind` is not `r` or `p` as "not a table" and moves on (`db.go` line 214). The reference SQL grants `SELECT … ON ALL TABLES IN SCHEMA public TO tenant_app`, and in my reading of the GRANT documentation that includes views (unverified here). So a view created by the migration role, which is the normal way views get created, would return every tenant's rows to `tenant_app` whatever `FORCE` says.
- **Inference — `WITH CHECK` is never tested.** `Verify` "only reads: it never writes" (`db.go` lines 159–160). A policy with a correct `USING` and a wrong `WITH CHECK`, or a second permissive policy scoped to `INSERT`, passes it. Omitting `WITH CHECK` is safe because it defaults to `USING`; writing a different one is not.
- **Inference — an empty table proves nothing.** The read probes are skipped when `totals[i] == 0`, so a policy that reads the wrong setting is caught only once the table has rows.
- **Inference — `Verify` inspects attributes of `session_user` only** (`db.go` line 175). `SET ROLE` makes the server check permissions as the switched-to role, so a `tenant_app` or `tenant_admin` that was given `BYPASSRLS` or made a superuser is not detected by the catalog checks. The positive probe would catch it, but only on a table with rows.
- **Inference — memberships of the tenant role are unchecked.** Because policies match through `has_privs_of_role`, `GRANT tenant_admin TO tenant_app` would make `central_access` apply to every tenant transaction. Nothing in `Verify` looks at that.
- **Inference — the bare-login deny is what makes the default grant safe.** With the default `INHERIT`, the bare `app_user` matches both `tenant_isolation` and `central_access`. The restrictive `bare_login_deny` policy is the only thing standing between a tenant-less query and every row. Dropping it fails open.
- **Inference — `INHERIT FALSE` is a second line of defence that the current design does not use.** A grant such as `GRANT tenant_admin TO app_user WITH INHERIT FALSE, SET TRUE` would stop `central_access` from matching the bare login even without the restrictive policy. It would not stop `SET ROLE tenant_admin` from raw pool code; only a separate login role does that.
- **Inference — `Verify`'s membership check is weaker than what it guards.** It uses `pg_has_role(session_user, role, 'MEMBER')` (`db.go` line 187), which holds even when the `SET` option is absent. A membership granted `SET FALSE` passes `Verify` and then fails at the first transaction. That failure is loud, not silent, but the check's own error text ("SET ROLE will fail at runtime") describes the case it cannot see.
- **Inference — a plain foreign key leaks existence and, with cascades, lets one tenant delete another's rows.** A tenant can insert a child row pointing at another tenant's parent: the check passes because integrity checks bypass RLS, and the orphan is simply invisible. Composite keys close this (see Schema patterns).
- **Inference — a SECURITY DEFINER function inherits its owner's bypass.** The tenant setting is still readable inside the function, so the function must filter on it explicitly, or be owned by a role that is itself subject to RLS. Nothing in the schema prevents one from being added.
- **Inference — any function can change the tenant setting.** The SET documentation restores values at function exit only for variables the function declares with its own `SET` clause. A function that calls `set_config('app.tenant_id', …, true)` therefore changes the tenant for the rest of the caller's transaction, and one that calls it with `false` changes it for the rest of the session.
- **Inference — CVE-2024-10976 is about go-tenancy's pattern.** It names "a common user and query … re-used across multiple SET ROLEs" with "role-specific policies". go-tenancy uses one login role, switches roles in every transaction, keeps pgx's statement cache, and uses role-specific policies. On an unpatched server, a cached statement planned under `tenant_admin` and re-executed under `tenant_app` could keep the central policy, if the RLS table was reached through one of the shapes the CVE lists. `compose.yaml` tests against `postgres:17-alpine`, which should include the fix; a pinned older minor on a managed service would not.
- **Inference — table ownership and TRUNCATE grants are unchecked.** TRUNCATE ignores RLS and owners hold every privilege. `Verify` never asks whether the login, tenant or central roles own anything or hold `TRUNCATE`.

#### Recommendations

- **Recommendation** — Derive the table list from the catalog instead of a hand-written one: every relation with `tenant_id` in the application schemas must have `ENABLE` and `FORCE`, every view must carry `security_invoker=true` (or no grant to the application roles), and every materialized view must have no grant to `tenant_app`. The hand-written list stays as an allow-list for deliberately unprotected tables.
- **Recommendation** — Add static checks for the cases the probes only catch with data: `pg_has_role(tenant_role, central_role, 'USAGE')` must be false; no permissive policy may apply to `tenant_app` through any role other than itself; `rolsuper` and `rolbypassrls` must be false for both switched-to roles; neither role may own relations or hold `TRUNCATE`.
- **Recommendation** — Change the membership check from `'MEMBER'` to `'SET'`.
- **Recommendation** — Refuse to start, or fail `Verify`, on a server older than the November 2024 minor release, and document why.
- **Recommendation** — Keep write probes out of the startup check and put them in CI, where the tenancytest harness already runs real RLS: cross-tenant insert and `tenant_id` reassignment must raise `42501`, and cross-tenant update and delete must affect zero rows.

### Gaps

- **Unverified** — Whether `ENABLE` and `FORCE` on a partitioned parent apply to queries made directly against a partition. The pages I fetched do not say. `Verify` accepts `relkind = 'p'` and checks only the named relation, so this needs a test before partitioned tenant tables are supported.
- **Unverified** — That large objects bypass RLS. The README states it; I found no documentation sentence confirming it.
- **Unverified** — That sequences carry no policies, and the README's claim that identity columns avoid per-table sequence grants. Neither is stated on the pages I fetched.
- **Unverified** — Which exact minor versions contain the CVE-2024-10976 fix; I confirmed only the NVD publish date. I did not read CVE-2023-2455 or CVE-2016-2193 directly, only the sentence in the 2024 record that cites them.
- **Unverified** — Whether `GRANT … ON ALL TABLES IN SCHEMA` covers views; I believe the GRANT page says so but did not fetch it.
- Not researched: logical replication and RLS, foreign tables, `MERGE` (the CREATE POLICY page says only that no separate policy exists for it).

## Setting the tenant: set_config versus SET LOCAL versus SET, poolers, and role switching

### Takeaway

Server-side, `set_config(..., true)` and `SET LOCAL` are the same thing: the value dies with the transaction whether it commits or not, which is why the pattern survives transaction pooling. Session-level `SET` is the unsafe one, and PgBouncer documents it as unsupported in transaction mode. The correctness of go-tenancy's PgBouncer claim rests on one external precondition it does not state: protocol-level prepared statements, which need PgBouncer 1.21 or later with `max_prepared_statements` above zero.

### Cited Findings

**Transaction-local versus session-level**

- **Source** — `set_config ( setting_name text, new_value text, is_local boolean ) → text`: "If is_local is true, the new value will only apply during the current transaction. If you want the new value to apply for the rest of the current session, use false instead. This function corresponds to the SQL command SET." — [Configuration Settings Functions](https://www.postgresql.org/docs/current/functions-admin.html#FUNCTIONS-ADMIN-SET)
- **Source** — Same page: "If there is no such setting, current_setting throws an error unless missing_ok is supplied and is true (in which case NULL is returned)." A NULL `new_value` is accepted and treated as a reset.
- **Source** — "The effects of SET LOCAL last only till the end of the current transaction, whether committed or not." For a plain `SET` inside a transaction that commits, "the effects will persist until the end of the session". After "SET followed by SET LOCAL within a single transaction: the SET LOCAL value will be seen until the end of the transaction, but afterwards (if the transaction is committed) the SET value will take effect." — [SET](https://www.postgresql.org/docs/current/sql-set.html)
- **Source** — Same page: "set_config provides equivalent functionality" to `SET`.
- **Source** — Volatility in the catalog: `current_setting` is `provolatile => 's'` (stable) and `set_config` is `'v'` (volatile) — [pg_proc.dat](https://github.com/postgres/postgres/blob/master/src/include/catalog/pg_proc.dat), oids 2077, 3294 and 2078.

**Role switching**

- **Source** — The synopsis is `SET [ SESSION | LOCAL ] ROLE role_name`; "The SESSION and LOCAL modifiers act the same as for the regular SET command." — [SET ROLE](https://www.postgresql.org/docs/current/sql-set-role.html)
- **Source** — "SET ROLE NONE sets the current user identifier to the current session user identifier". `RESET ROLE` restores the connection-time setting "specified by the command-line options, ALTER ROLE, or ALTER DATABASE, if any such settings exist". "These forms can be executed by any user." Same page.
- **Source** — "SET ROLE does not process session variables as specified by the role's ALTER ROLE settings; this only happens during login." Same page.
- **Source** — On inherited memberships `SET ROLE` "effectively drops all the privileges except for those which the target role directly possesses or inherits"; with `INHERIT FALSE, SET FALSE` the role's privileges "cannot be exercised either with or without SET ROLE". Same page.

**Connection poolers**

- **Source** — PgBouncer's feature matrix for transaction pooling: `SET/RESET` — "Never"; `PREPARE / DEALLOCATE` — "Never"; protocol-level prepared plans — "Yes", with the footnote "You need to change max_prepared_statements to a non-zero value to enable this support." Session pooling supports all of them. — [PgBouncer features](https://www.pgbouncer.org/features.html)
- **Source** — Same page: "transaction pooling breaks client expectations of the server by design and can be used only if the application cooperates by not using non-working features." PgBouncer tracks only `client_encoding`, `DateStyle`, `IntervalStyle`, `Timezone`, `standard_conforming_strings` and `application_name`, and points to `track_extra_parameters` for more.
- **Source** — "When this is set to a non-zero value PgBouncer tracks protocol-level named prepared statements … in transaction and statement pooling mode. PgBouncer makes sure that any statement prepared by a client is available on the backing server connection. Even when the statement was originally prepared on another server connection." — [PgBouncer config](https://www.pgbouncer.org/config.html)
- **Source** — Changelog: "Enable prepared statement support by default, max_prepared_statements is now set to 200 by default"; a later entry describes a bug "introduced in 1.21.0"; version 1.26 sends "pgbouncer.pool_mode and pgbouncer.max_prepared_statements. This allows clients and drivers to detect that they are connected through PgBouncer and adapt their behaviour accordingly." — [PgBouncer changelog](https://www.pgbouncer.org/changelog.html)
- **Source** — pgx v5.12.0: `defaultQueryExecMode := QueryExecModeCacheStatement`, overridable by the runtime parameter `default_query_exec_mode`; the statement cache is per connection with capacity 512 by default. — [pgx conn.go at v5.12.0](https://github.com/jackc/pgx/blob/v5.12.0/conn.go)
- **Source** — go-tenancy's own test setup: image `edoburu/pgbouncer:v1.26.1-p0`, `pool_mode = transaction`, `max_prepared_statements = 200` (`pgbouncer_test.go` lines 26, 67, 72). The scope statement is `SELECT set_config('role', $1, true), set_config($2, $3, true)`, sent as the second query of the batch that begins the transaction (`db.go` lines 371–374).
- **Source** — AWS, on the session-variable approach: "Using session variables may be incompatible with server-side connection pooling such as pgBouncer. Be sure to review all implications of your connection pooling strategy and test if it shares session state." — [AWS Database Blog, 18 May 2020](https://aws.amazon.com/blogs/database/multi-tenant-data-isolation-with-postgresql-row-level-security/)
- **Source** — Lindsay Edwards on session context under transaction pooling: "The session value vanishes mid-transaction, and RLS either errors or, worse, silently returns nothing." — [blog, 15 January 2026](https://lindsayedwardsit.com/blog/what-row-level-security-wont-protect/)
- **Source** — PlanetScale's recommended pattern is `BEGIN; SET LOCAL app.tenant_id = '1234'; SELECT …; COMMIT;`, with the warning "If SET LOCAL is omitted, current_setting() returns an empty string or throws an error depending on how your policy is written." — [PlanetScale blog, 30 April 2026](https://planetscale.com/blog/rls-sounds-great-until-it-isnt)

**The `row_security` setting is not a bypass**

- **Source** — "you can set the row_security configuration parameter to off. This does not in itself bypass row security; what it does is throw an error if any query's results would get filtered by a policy." — [Row Security Policies](https://www.postgresql.org/docs/current/ddl-rowsecurity.html)

### Inferences

- **Inference — the choice between `set_config(..., true)` and `SET LOCAL` is about the client, not the server.** Since the docs call them equivalent, the differences that matter are that `set_config` takes bind parameters, so the tenant never becomes SQL text, and that two settings fit in one statement. Both are what go-tenancy does.
- **Inference — `set_config('role', …, true)` behaves as `SET LOCAL ROLE`.** The `role` parameter accepts the `LOCAL` modifier per the SET ROLE page, so it is a transaction-local setting and reverts at commit.
- **Inference — the PgBouncer claim has a version precondition.** pgx's default mode sends protocol-level named statements. PgBouncer 1.21.0 introduced support for them in transaction mode, and a later release made `max_prepared_statements` default to 200 (I could not confirm which release). On PgBouncer 1.20 or earlier, or with `max_prepared_statements = 0`, the default mode will not work and the pool needs `QueryExecModeExec` or the simple protocol. The README's "proven behind PgBouncer" holds for the configuration it tests and no other.
- **Inference — plans are invalidated lazily, by comparing roles, not by the act of switching.** The plan cache keeps the role that was current when a statement was rewritten and planned, and discards the work only when the statement is next used under a different role: "If the query rewrite phase had a possible RLS dependency, we must redo it if either the role or the row_security setting has changed" — [plancache.c](https://github.com/postgres/postgres/blob/master/src/backend/utils/cache/plancache.c), lines 739–743 and 978–981 on master. A statement that is always executed under `tenant_app` keeps its plan across tenants, because the tenant is a setting and not a role. The comment in `bench_test.go` ("Postgres discards cached plans when the current role changes") describes something I did not find in the code; I did not search exhaustively for an eager hook.
- **Inference — what can reset or leak the setting.** None of these is covered by `Verify`.
  - `RESET ROLE`, `SET ROLE NONE` or `set_config('role', '', true)` inside the transaction falls back to the bare login. The restrictive policy makes that fail closed.
  - `RESET app.tenant_id` or `set_config('app.tenant_id', NULL, true)` inside the transaction clears the tenant. The `NULLIF` in the reference policy makes that fail closed to zero rows.
  - A session-level default from `ALTER ROLE … SET app.tenant_id` or `ALTER DATABASE … SET` outlives every transaction. The bare-login deny still protects bare queries, but any policy or code that reads the setting without `NULLIF` would see it.
  - A function that sets the tenant at session level poisons the pooled connection for its lifetime.
  - A transaction that is abandoned without commit or rollback keeps its server connection pinned with the tenant set. That is a resource problem rather than a leak.
  - `set_config('role', …)` is blocked inside SECURITY DEFINER functions, so a function cannot switch the role behind the caller's back.
- **Inference — tenants are isolated from each other by the transaction boundary, not by the role.** Two tenants in a row on one connection run as the same role; only the setting differs. This is what keeps plans valid across tenants and what makes the setting the single point of failure.

#### Recommendations

- **Recommendation** — Keep `set_config(..., true)`. It is the right primitive and is what PostgreSQL contributors and pooler vendors assume.
- **Recommendation** — State the pooler precondition next to the PgBouncer claim: PgBouncer 1.21 or later and `max_prepared_statements > 0`, otherwise configure pgx's execution mode. `Verify` could read `pgbouncer.pool_mode` and `pgbouncer.max_prepared_statements` from `pg_settings` and fail early when they are wrong.
- **Recommendation** — Document `idle_in_transaction_session_timeout` as a required server setting for pooled deployments.
- **Recommendation** — Lint application SQL for session-level `SET` and for any `set_config` with a third argument of `false`.
- **Recommendation** — Correct the wording in the README and `bench_test.go`: plans are redone when a statement's execution role differs from its planning role, not whenever a role switch occurs.

### Gaps

- **Unverified** — Which PgBouncer release made `max_prepared_statements` default to 200.
- **Unverified** — Whether anything invalidates cached plans eagerly at `SET ROLE`. I read only the role-comparison checks.
- Not researched: RDS Proxy session pinning, Supavisor, Pgpool-II, and whether PgBouncer's `track_extra_parameters` can make session-level tenant settings safe. I would not rely on the last without a test.
- **Unverified** — Whether `set_config('role', …)` inside a SECURITY DEFINER function raises the same error as `SET ROLE`. I infer it does because both go through the same GUC check, but I did not run it.

## Performance: policies, plan caching, generic plans, and changes in PostgreSQL 16 to 19

### Takeaway

The textbook generic-plan problem barely applies to go-tenancy's policy. `current_setting` is stable and is not a statement parameter, so cached plans stay valid across tenants and nothing is baked in. The traps that do apply are elsewhere: default row estimates for the tenant predicate, per-row evaluation when the policy expression lands in a filter instead of an index condition, re-planning for statements shared between roles, and non-leakproof user predicates that cannot run ahead of the policy. Official release notes for 16 to 19 contain no change to how policies work; the relevant changes are diagnostic.

### Cited Findings

**Plans and parameters**

- **Source** — "A prepared statement can be executed with either a generic plan or a custom plan." In `auto` mode "the first five executions are done with custom plans and the average estimated cost of those plans is calculated. Then a generic plan is created and its estimated cost is compared to the average custom-plan cost." `plan_cache_mode` can force either. — [PREPARE](https://www.postgresql.org/docs/current/sql-prepare.html)
- **Source (code)** — The plan cache records `plan->planRoleId = GetUserId(); plan->dependsOnRole = plansource->dependsOnRLS;` and invalidates a plan when the current user differs — [plancache.c](https://github.com/postgres/postgres/blob/master/src/backend/utils/cache/plancache.c), lines 978–981 and 1142–1143 on master.
- **Source** — `current_setting` is marked stable (`provolatile => 's'`) — [pg_proc.dat](https://github.com/postgres/postgres/blob/master/src/include/catalog/pg_proc.dat).

**What EXPLAIN shows, and the InitPlan technique**

- **Source** — PlanetScale's EXPLAIN output for a policy `tenant_id = current_setting('app.tenant_id')::bigint`. The tenant test appears directly in the index condition and the function test in a per-row filter: `Index Cond: (tenant_id = (current_setting('app.tenant_id'::text))::bigint)`, `Filter: (get_current_role() = 'admin'::text)`, estimated cost 34826. Wrapping the function call in a subquery produced `InitPlan 1 -> Result`, `Filter: ((InitPlan 1).col1 = 'admin'::text)`, estimated cost 10095. Their explanation: "When we wrap the function call in a SELECT, Postgres creates an InitPlan query node type … An InitPlan is only run once per execution of the outer plan, and cached for reuse in later rows of the evaluation." These are planner cost estimates, not timings. — [PlanetScale blog, 30 April 2026](https://planetscale.com/blog/rls-sounds-great-until-it-isnt)
- **Source** — Supabase's measured results on a 100K-row table (milliseconds, before → after wrapping in a subquery): `auth.uid()=user_id` with an index 171 → under 0.1; `(select auth.uid()) = user_id` 179 → 9; a policy with a table-joining function 11,000 → 7; adding `TO authenticated` so the policy "stops at the to authenticated step" 170 → under 0.1. Their warning: "You can only do this if the results of the query or function do not change based on the row data." Their first index tip: "put an index on columns used in the RLS that are not primary keys or unique already." — [Supabase: RLS performance and best practices](https://supabase.com/kb/troubleshooting/rls-performance-and-best-practices-Z5Jjwv) (undated page, fetched 24 November 2026)
- **Source** — A PostgREST maintainer's report: a policy `workspace = (app_metadata() ->> 'workspace')::uuid` over 3,000,000 rows made `COUNT(*)` "awfully slow" without RLS being 161 ms; the issue was resolved by forcing an InitPlan. — [postgrest-docs issue 609, 20 December 2022](https://github.com/PostgREST/postgrest-docs/issues/609)
- **Source** — Supabase's guide uses the wrapped form throughout, for example `using ((select auth.uid()) = user_id)`. — [Supabase RLS guide](https://supabase.com/docs/guides/database/postgres/row-level-security)
- **Source** — Neon's example policies are written the same way: `using ((select owner_user_id = auth.user_id()))`. — [Neon blog](https://neon.com/blog/introducing-neon-authorize) (seen in a search snippet only; page not fetched)

**Leakproof and the limits of the planner**

- **Source** — "functions and operators marked by the system (or the system administrator) as LEAKPROOF may be evaluated before policy expressions". — [CREATE POLICY](https://www.postgresql.org/docs/current/sql-createpolicy.html)
- **Source** — A PostgreSQL contributor's answer on a report titled "Postgres with row level security does not optimize queries / uses one-time filter" (June 2024): "queries using row level security won't be optimized as well as queries without. PostgreSQL will only perform optimizations that it knows are safe. … in the 'forbidden' case: the RLS query will still scan the table. Your problem is that the cast from text to boolean, which is performed using the type input function boolin(), is not leakproof." — [Stack Overflow 78648576, answer by Laurenz Albe](https://stackoverflow.com/questions/78648576/postgres-with-row-level-security-does-not-optimize-queries-uses-one-time-filte)
- **Source** — On managed services "you can't actually change the LEAKPROOF attribute, for example, when you're using RDS". — [pganalyze, 28 July 2022](https://pganalyze.com/blog/5mins-postgres-row-level-security-bypassrls-security-invoker-views-leakproof-functions)
- **Source (search snippet only)** — A vendor blog gives the example that `LIKE` "is not leakproof, so it cannot be evaluated before the policy qual". — [Bytebase](https://www.bytebase.com/blog/postgres-row-level-security-limitations-and-alternatives/)

**Release notes, 16 to 19**

- **Source** — PostgreSQL 16 includes an item (Laurenz Albe) adding a `GENERIC_PLAN` option "to display the generic plan for a parameterized query" (reconstructed from adjacent fragments of the page). — [Release 16](https://www.postgresql.org/docs/current/release-16.html)
- **Source** — PostgreSQL 18: "Add option --no-policies to disable row level security policy processing in pg_dump, pg_dumpall, pg_restore (Nikolay Samokhvalov)". The page also has an item adding "function's leakproof indicator" to a psql command (the rest of the sentence did not render). — [Release 18](https://www.postgresql.org/docs/current/release-18.html)
- **Source** — PostgreSQL 19: "Add generic and custom plan counts to pg_stat_statements" (reconstructed from fragments). — [Release 19](https://www.postgresql.org/docs/current/release-19.html)
- **Source** — `security_invoker` views arrived in PostgreSQL 15 ("In Postgres 15 and above"). — [Supabase RLS guide](https://supabase.com/docs/guides/database/postgres/row-level-security)
- **Source** — My keyword search of the [17](https://www.postgresql.org/docs/current/release-17.html) notes found no item mentioning row-level security, RLS, `security_invoker` or plan modes.

**go-tenancy's own numbers** (local PostgreSQL 17 in Docker on an M4, per the README)

- **Source** — `TxQuery` 245 µs against `RawTxQuery` 227 µs; the sticky-role control was "indistinguishable from BenchmarkTxQueries/n=50"; ten reads pipelined in one `SendBatch` were 3.2× faster than one at a time (297 µs against 947 µs). — [go-tenancy README](../../README.md)

### Inferences

- **Inference — the generic-plan problem is small here, and the reason matters.** A generic plan is one planned without parameter values. The tenant value is neither a parameter nor known at plan time, because `current_setting` is stable; it is read when the statement runs. So a cached plan is correct for every tenant and there is nothing to get wrong between a custom and a generic plan.
- **Inference — the real estimating problem is that the planner cannot see the tenant.** With no constant to compare against the column's histogram, the tenant predicate should get a default selectivity for every tenant. Small tenants would be overestimated and very large ones underestimated, which can pick the wrong join order or scan type. The `rows=495` in PlanetScale's EXPLAIN is consistent with a default fraction, but I do not know their table size. This needs a two-tenant measurement before anyone acts on it.
- **Inference — where the expression lands decides how often it runs.** In PlanetScale's plan `current_setting` sits in the index condition, which the executor sets up once per scan. In a sequential scan or a join filter the same expression is a per-row filter. The reference policy is unwrapped (`tenant_id = NULLIF(current_setting(...), '')`) and calls `current_setting` twice per row in that case. I did not confirm in the executor source how stable calls in filter quals are handled, and I measured nothing.
- **Inference — the wrapped form is never worse and is what every third-party source uses.** `(SELECT NULLIF(current_setting('app.tenant_id', true), ''))` becomes an InitPlan evaluated once per execution, whatever the plan shape. It reads no table, so the documented race for sub-SELECTs in policies does not apply to it.
- **Inference — statements shared between roles are re-rewritten and re-planned on each switch.** The same SQL text issued under `tenant_admin` and `tenant_app` on one connection flips roles every time it runs. `Verify` does exactly this with its count queries. For primary-key lookups the cost is the rounding error the README measured. For a query with expensive planning it could be material; I did not find that measured anywhere.
- **Inference — the sticky-role benchmark could not have shown invalidation.** It pins the session role so the scope statement is a no-op, but a statement that only ever runs under `tenant_app` was never going to be invalidated in the first place. The "effectively zero" result is right for a stronger reason than the comment gives.
- **Inference — non-leakproof user predicates stay behind the policy.** This is why casts and pattern matches in `WHERE` clauses can cost more under RLS than without it, and why a cast in the policy itself was the cause in the June 2024 report.

#### Recommendations

- **Recommendation** — Change the reference policy to the wrapped form, with any cast inside the subquery, and say why in the README:
  `USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))`.
- **Recommendation** — Add an EXPLAIN regression test on a table large enough to prefer an index, asserting that the tenant test appears as an `Index Cond` and that no `Filter` line contains `current_setting`.
- **Recommendation** — Publish guidance that every tenant table has an index leading with `tenant_id` and that unique constraints include it. The README's index note is consistent with Supabase's; it is not a measured result in either place.
- **Recommendation** — Measure once with one small and one very large tenant and look at `rows=` for the tenant predicate. If estimates are defaults, document `plan_cache_mode = force_custom_plan` plus an explicit `tenant_id = $1` for heavy analytical queries.
- **Recommendation** — Treat "generic plan" as the wrong search term in the README's performance section; the things to test are estimates, filter placement and role-shared statements. `EXPLAIN (GENERIC_PLAN)` (16+) and the plan counts in `pg_stat_statements` (19) are the tools.

### Gaps

- **Unverified** — The selectivity the planner assigns to `tenant_id = current_setting(...)`; I found no source and ran no query.
- **Unverified** — How the executor treats stable function calls in filter quals. My grep of `execExpr.c` on master for `provolatile` returned nothing, so I could not locate the logic.
- **Unverified** — Whether a wrapped policy can produce the "One-Time Filter" plan shape in the title of the June 2024 report; I read only the first part of the question and answer.
- **Unverified** — Whether generic-plan cost counters reset after a role-driven invalidation; I did not inspect that part of `plancache.c`.
- Not researched: minor-release notes for 16.x to 19.x, other than the CVE record. The absence of RLS items in the 17 notes is a keyword search, not a proof.
- I found no benchmark of `current_setting`-only policies at scale; every published number involves a function or a join.

## Schema patterns teams use with row-level security

### Takeaway

The field has converged on four habits: grant to roles rather than PUBLIC, write policies with the tenant test wrapped in a subquery, derive "is every table protected?" from the catalog in CI instead of trusting a list, and test as the low-privilege role. Two patterns the task asks about — default values for `tenant_id` and triggers that force it — I found no primary source for, so I describe them as design options rather than practice.

### Cited Findings

**Who the policy applies to**

- **Source** — Supabase recommends naming roles: "Instead of this: create policy "rls_test_select" on rls_test using (auth.uid() = user_id); Use: … to authenticated using ((select auth.uid()) = user_id)". Without `TO`, the policy runs for anonymous users too. — [Supabase RLS guide](https://supabase.com/docs/guides/database/postgres/row-level-security)
- **Source** — Citus documents the opposite extreme, one role per tenant: "We'll assign each tenant a database role in a numbered sequence: tenant_1, tenant_2, etc. … Row-level security policies can compare the role name to values in the tenant_id distribution column to decide whether to allow access." RLS for distributed tables is supported "Starting in version 11.0, Citus Community edition". — [Citus: Row-Level Security](https://docs.citusdata.com/en/stable/admin_guide/cluster_management.html#row-level-security)
- **Source** — AWS documents both a role-per-tenant policy (`tenant_id::TEXT = current_user`) and a shared-login policy (`tenant_id = current_setting('app.current_tenant')::UUID`), with "Make sure the login is not the table owner or defined with BYPASSRLS." — [AWS Database Blog, 18 May 2020](https://aws.amazon.com/blogs/database/multi-tenant-data-isolation-with-postgresql-row-level-security/)

**Missing a table**

- **Source** — Supabase's linter reports tables in a public schema without RLS enabled. — [Database linter](https://supabase.com/docs/guides/database/database-linter)
- **Source** — Atlas ships schema-as-code rules that assert `row_security_enabled` and `row_security_enforced` for every table in a schema, with the message "table ${self.name} has RLS enabled but not enforced; the owner bypasses every policy". Its guide also lists rules that block roles and grants which bypass RLS and tells teams to "Watch for production drift". — [Atlas RLS policy guide](https://atlasgo.io/guides/rls-policy)

**Separating privileged and application access**

- **Source** — "A privileged migration and admin role that runs schema changes, seeds, and teardown, and a separate application role created NOSUPERUSER NOBYPASSRLS that the app and the tests actually connect through." — [Lindsay Edwards, 15 January 2026](https://lindsayedwardsit.com/blog/what-row-level-security-wont-protect/)
- **Source** — Microsoft's architecture guidance: "When you use row-level security, you need to ensure that the user's identity and tenant identity are propagated through the application and into the data store with each query. This approach can be complex to design, implement, …" — [Azure Architecture Center](https://learn.microsoft.com/en-us/azure/architecture/guide/multitenant/approaches/storage-data)
- **Source** — go-tenancy's reference SQL uses `ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO tenant_app`, a read-only central role, and a restrictive policy `TO app_user USING (false)`. — [go-tenancy README](../../README.md)

### Inferences

- **Inference — auto-grant plus a hand-verified list is the dangerous combination.** `ALTER DEFAULT PRIVILEGES` gives `tenant_app` access to every new table immediately. Protection depends on the migration author enabling and forcing RLS, and on someone adding the table to the `Verify` call. A table can be readable and unprotected for as long as nobody notices. This is the same failure as the Lovable case below, at smaller scale.
- **Inference — default privileges follow the creating role.** In my reading of the ALTER DEFAULT PRIVILEVES documentation they apply only to objects created by the role that issued the statement (unverified here). If migrations run as a different role than the one that set the defaults, new tables get no grant and the application fails loudly instead.
- **Inference — a column default for `tenant_id` is a convenience, not a safeguard.** `DEFAULT NULLIF(current_setting('app.tenant_id', true), '')` lets an insert omit the column. `WITH CHECK` is still the enforcement. The default fails loudly for seed data written without the setting.
- **Inference — a `BEFORE INSERT` trigger that overwrites `tenant_id` trades an error for a rewrite.** It stops "new row violates row-level security policy" and silently corrects a wrong tenant. Whether that is desirable depends on whether a client-supplied tenant should ever be trusted; in go-tenancy it comes from middleware that is meant to validate membership, so a mismatch is a bug better surfaced than hidden.
- **Inference — a composite foreign key is the only way to stop cross-tenant references**, because the integrity check bypasses RLS: `FOREIGN KEY (tenant_id, parent_id) REFERENCES parents (tenant_id, id)`. It needs a unique index on `(tenant_id, id)` on the parent.
- **Inference — shared lookup tables should not be reachable for writing from a tenant transaction.** The reference SQL grants `INSERT, UPDATE, DELETE` on all tables to `tenant_app`, so a lookup table in `public` is writable by tenant code even though `Central` is read-only. Putting shared tables in their own schema with `SELECT` only fixes it without a policy.
- **Inference — an event trigger that auto-applies RLS on `CREATE TABLE` would close the gap at the source**, but I found no primary source describing one and did not test whether `ALTER TABLE` is permitted from a `ddl_command_end` trigger.

#### Recommendations

- **Recommendation** — Replace the hand-written table list with a catalog query in `Verify` and in CI. Sketch, not executed:

  ```sql
  -- tenant tables that are not both enabled and forced
  SELECT c.relname
  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
  WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p')
    AND NOT (c.relrowsecurity AND c.relforcerowsecurity);

  -- views that do not run as the invoker
  SELECT c.relname
  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
  WHERE n.nspname = 'public' AND c.relkind = 'v'
    AND NOT (coalesce(c.reloptions, '{}') @> ARRAY['security_invoker=true']);
  ```

- **Recommendation** — Offer the composite-foreign-key and tenant-leading-index rules as documented conventions in the reference SQL, with the covert-channel sentence from the PostgreSQL docs as the justification.
- **Recommendation** — Keep `tenant_id` without a default and without a trigger as the reference; mention both as options with the trade-off above.
- **Recommendation** — Move shared lookup tables to a separate schema with `SELECT` only, or keep them out of the tenant role's grants.
- **Recommendation** — Have the example migration own views as a low-privilege role or create them `WITH (security_invoker = true)`.

### Gaps

- **Unverified** — The scope of `ALTER DEFAULT PRIVILEGES` (creating role) and of `GRANT … ON ALL TABLES` (views); both are from my reading of the documentation, not fetched.
- No source found for: `tenant_id` defaults from the session setting, triggers that force `tenant_id`, composite foreign keys as a named pattern, or an event trigger that applies RLS. These are my design proposals.
- **Unverified** — Partitioned tenant tables: see the gap under Correctness.
- **Unverified** — The Microsoft EF Core article on RLS that I set out to use; both URLs I tried returned 404.

## Operations: exporting and deleting a tenant, backups, auditing, monitoring, and testing in CI

### Takeaway

`pg_dump` is safe by default: it turns `row_security` off and errors rather than dropping rows, which makes it the right shape for a backup and the wrong shape for a one-tenant export. Per-tenant audit and monitoring have no built-in answer; the library's own scope statement is the most practical hook. For CI, the consistent advice from every source is to run as the production role and to make the checks come from the catalog.

### Cited Findings

**Backups and exports**

- **Source** — "By default, pg_dump will set row_security to off, to ensure that all data is dumped from the table. If the user does not have sufficient privileges to bypass row security, then an error is thrown." `--enable-row-security` instead sets `row_security` to `on`, "allowing the user to dump the parts of the contents of the table that they have access to. Note that if you use this option currently, you probably also want the dump be in INSERT format, as the COPY FROM during restore does not support row security." — [pg_dump](https://www.postgresql.org/docs/current/app-pgdump.html)
- **Source** — The stated purpose of the `row_security` setting: "In some contexts it is important to be sure that row security is not being applied. For example, when taking a backup, it could be disastrous if row security silently caused some rows to be omitted from the backup." — [Row Security Policies](https://www.postgresql.org/docs/current/ddl-rowsecurity.html)
- **Source** — PostgreSQL 18 adds `--no-policies` "to disable row level security policy processing". — [Release 18](https://www.postgresql.org/docs/current/release-18.html)

**Auditing and monitoring**

- **Source** — `log_line_prefix` can include `%u` ("User name") and `%a` ("Application name"), both marked "Session only". — [Error Reporting and Logging](https://www.postgresql.org/docs/current/runtime-config-logging.html)
- **Source** — PostgreSQL 19 adds "generic and custom plan counts to pg_stat_statements". — [Release 19](https://www.postgresql.org/docs/current/release-19.html)
- **Source** — PgBouncer 1.26 sends `pgbouncer.pool_mode` and `pgbouncer.max_prepared_statements` so that "clients and drivers … can detect that they are connected through PgBouncer". — [PgBouncer changelog](https://www.pgbouncer.org/changelog.html)

**Testing isolation**

- **Source** — Supabase's method for realistic measurement: "set session role" to the application role, set the request claims, run `explain analyze`, then "set session role postgres". — [Supabase: RLS performance and best practices](https://supabase.com/kb/troubleshooting/rls-performance-and-best-practices-Z5Jjwv)
- **Source** — Supabase runs its own RLS tests through pgTAP: "Create them with supabase test new <table>_rls, and run them with supabase test db." — [Supabase RLS guide](https://supabase.com/docs/guides/database/postgres/row-level-security)
- **Source** — Atlas's test creates a `NOLOGIN` role with minimal grants, seeds two tenants as a superuser, then "Switch to the non-superuser role so RLS actually applies" and asserts `SELECT bool_and(tenant_id = 1) FROM orders`. — [Atlas RLS policy guide](https://atlasgo.io/guides/rls-policy)
- **Source** — "Test as the exact low-privilege role production uses." — [Lindsay Edwards, 15 January 2026](https://lindsayedwardsit.com/blog/what-row-level-security-wont-protect/)
- **Source** — go-tenancy: `Central` is read-only by design ("least privilege keeps a central-context bug from becoming a cross-tenant write"), and "Large objects bypass RLS. pg_largeobject is a shared catalog with no tenant policies." — [go-tenancy README](../../README.md)

### Inferences

- **Inference — an ad hoc export is the risk, not `pg_dump`.** `COPY table TO` and `\copy` honour RLS (copy.c consults it), so a role subject to policies silently gets a partial file. Running the export with `row_security = off` turns that into an error. A partial dump restored with `COPY` fails, per the pg_dump note.
- **Inference — a one-tenant export is a policy problem.** There is no `pg_dump --tenant`. The shape is a dedicated role with one restrictive policy pinned to that tenant, `pg_dump --enable-row-security --column-inserts`, and a restore performed as the table owner.
- **Inference — deleting a tenant cannot be done with the reference schema.** `Central` has `SELECT` only, so deletion needs a role with `DELETE`, scoped by a restrictive policy. `ON DELETE CASCADE` runs as an integrity action and so ignores RLS; a plain cross-tenant foreign key would make that destructive beyond the tenant.
- **Inference — physical backups are unaffected by RLS**, because they read files rather than run queries. I found no source stating it; it follows from how `pg_dump` differs from a base backup.
- **Inference — `%u` logs the role, not the tenant.** After the scope statement it prints `tenant_app` for every tenant. The scope statement itself is the only place the tenant value appears, as a bind parameter, so parameterised statement logging is the route to a per-tenant audit trail. I did not confirm which logging settings record bind parameters, and the pgaudit documentation did not load.
- **Inference — the new plan counts answer the replanning question in production.** A high count of custom plans on a statement used from both `Tx` and `Central` would confirm the role-shared replanning described under Performance.
- **Inference — `Verify` on an empty database is a catalog check only.** CI needs seeded rows for the probes to mean anything, which is what the tenancytest harness provides.

#### Recommendations

- **Recommendation** — Document three recipes: full backup with a role that has `BYPASSRLS` or is the owner, in `pg_dump`'s default mode; one-tenant export as above; tenant deletion through a dedicated role.
- **Recommendation** — Set `row_security = off` on any ad hoc reporting or export connection used by an RLS-subject role, so that a filtered result is an error.
- **Recommendation** — Treat anything routed through `tx.LargeObjects()` as unisolated, as the README already does, and have `Verify` report when the application role holds large-object privileges.
- **Recommendation** — For auditing, log the scope statement with its parameters and state the logging settings required. For monitoring, expose the scope statement's count and latency per tenant from the library, since the server will not attribute work to a setting.
- **Recommendation** — In CI, run the catalog queries from Schema patterns, the write probes from Correctness, and the whole leak suite through transaction pooling, as the suite already does.

### Gaps

- Not researched: logical replication and RLS, `pg_dumpall`, and how `pgBackRest` or `pg_basebackup` interact with policies.
- **Unverified** — The large-object bypass; the README's statement only.
- **Unverified** — Which PostgreSQL logging settings record bind parameter values, and anything about pgaudit (the README returned no matching text).
- No source found for per-tenant monitoring under RLS.

## Incidents: documented cross-tenant exposure

### Takeaway

I found one case with a CVE identifier and one PostgreSQL CVE family that matches go-tenancy's design, plus three first-person accounts without a named company. In each, the policies were as written and something around them failed: the connection was a superuser, a view ran as its owner, generated applications shipped without adequate policies, or a cached plan was reused under a different role.

### Cited Findings

**CVE-2025-48757: Lovable-generated applications (published 30 May 2025)**

- **Source** — NVD: "An insufficient database Row-Level Security policy in Lovable through 2025-04-15 allows remote unauthenticated attackers to read or write to arbitrary database tables of generated sites. NOTE: this is disputed by the Supplier because each individual customer of the Lovable platform accepts a responsibility over protecting the data of their application." — [NVD](https://nvd.nist.gov/vuln/detail/CVE-2025-48757)
- **Source** — The researcher's write-up: "A vulnerability exists in deployed Lovable-generated projects due to default insufficient Row Level Security (RLS) policies on client-controlled direct database requests." Exposure was "to unauthenticated remote attackers via direct client access to database endpoints despite using the non-sensitive and unprivileged anon key." The root cause was "the failure to enforce or maintain secure default RLS configurations for user projects", leading to projects "deployed with RLS that don't match security requirements for certain tables". CVSS 3.1 base score 8.26. — [Matt Palmer, 29 May 2025](https://mattpalmer.io/posts/CVE-2025-48757/)
- **Source** — The attack: "Lovable creates frontend applications that make direct REST API calls against the database from the client, using a public and unprivileged anon key, while relying exclusively on RLS"; an attacker edits the request, "for example … `?select=*`". — [disclosure gist](https://gist.github.com/lhchavez/625ee42a6c408a850d35e50f8e649de9)
- **Source (secondary)** — Atlas's guide describes the same case as "170+ Lovable-generated Supabase apps" with "RLS disabled on exposed tables". — [Atlas RLS policy guide](https://atlasgo.io/guides/rls-policy). I did not confirm the number.

**CVE-2024-10976, CVE-2023-2455, CVE-2016-2193: PostgreSQL plan cache and role changes**

- **Source** — Quoted in full under Correctness — [NVD](https://nvd.nist.gov/vuln/detail/CVE-2024-10976). It states that the 2023 and 2016 issues "fixed most interaction between row security and user ID changes" and that the 2024 fix covered what they missed.

**Superuser connection (consultant blog, 15 January 2026)**

- **Source** — Policies and FORCE were in place and "every tenant could read every other tenant's rows", because the local database's default user was a superuser. The same author records that the tenant setting "vanishes mid-transaction" under transaction pooling, so that "RLS either errors or, worse, silently returns nothing", and a section headed "The database trusted the request body". — [Lindsay Edwards](https://lindsayedwardsit.com/blog/what-row-level-security-wont-protect/)

**View running as its owner**

- **Source (vendor blog, anonymous case)** — "During a routine security audit of a SaaS application running on PostgreSQL, a DBA discovered something alarming: tenant data was leaking across account boundaries, despite row-level security policies being correctly defined on every table. The culprit was not a missing policy or a misconfigured role — it was a view". — [JusDB, 29 March 2023](https://www.jusdb.com/blog/security-invoker-views-in-postgresql-15). The company is not named and the account cannot be checked.
- **Source (measured)** — The Now-Next measurements quoted under Correctness show the same result on PostgreSQL 17 — [Now-Next, 4 October 2026](https://now-next.nl/en/insights/postgresql-views-row-level-security-security-invoker/)

### Inferences

- **Inference — what went wrong, by case.**
  - Lovable: the database was the only access control for direct client calls, the policies were generated and did not match the business rule on some tables, and nothing in the pipeline checked. The failure was a missing or wrong policy on a table that still answered queries.
  - CVE-2024-10976: a server bug, not a user error. A plan written under one role was reused under another, so the policy of the wrong role was applied. The precondition is the same one go-tenancy depends on.
  - Superuser connection: correct schema, wrong login. Nothing failed because nothing was supposed to fail.
  - View: correct schema on the table, and an object owned by a role that is above the policies.
- **Inference — every case shares one property: the query succeeded.** No error marked the exposure. That is the property `Verify` exists to remove, and each case maps to a check: login attributes, view options, server version, catalog completeness.
- **Inference — go-tenancy's threat model differs from Lovable's.** Lovable exposed the database to the browser and relied on RLS alone. go-tenancy resolves the tenant in middleware before any transaction, so a missing policy is reachable only from server code — which still reads every row when it happens.

#### Recommendations

- **Recommendation** — Use these four cases, with links, as the rationale in the README for `Verify`, and map each to the check that would have caught it.
- **Recommendation** — Add the checks that are currently missing for the view and server-version cases.

### Gaps

- I found no public post-mortem from a named company about a PostgreSQL RLS misconfiguration beyond the Lovable CVE, and the vendor disputes that record.
- **Unverified** — The JusDB account has no identifiable subject.
- Not found: a documented incident caused by a tenant setting leaking through a pooler, or by a foreign-key covert channel. The theory is documented; an incident is not.
- Not found: any incident involving Citus, Neon, AWS or Microsoft RLS deployments specifically.

## What providers and major users publish about running row-level security in production

### Takeaway

Supabase, Citus, AWS and Microsoft all publish the same core guidance, which agrees with go-tenancy's design: a non-owner, non-BYPASSRLS application role; a setting or role compared to `tenant_id`; `security_invoker` views; and tests as the application role. They diverge on one point that matters here: Citus documents one role per tenant, while everyone else uses a session setting. I found nothing from GitLab about RLS in production.

### Cited Findings

**Supabase**

- **Source** — Guides on `security_invoker` views, wrapped policy calls, `TO`-scoped policies and SECURITY DEFINER functions are quoted under earlier questions. For administration: "Use a secret key for administrative tasks that need to bypass RLS." — [Supabase RLS guide](https://supabase.com/docs/guides/database/postgres/row-level-security)
- **Source** — A dedicated performance page with before-and-after timings and a measurement recipe — [RLS performance and best practices](https://supabase.com/kb/troubleshooting/rls-performance-and-best-practices-Z5Jjwv) — and a linter with rules for disabled RLS, missing policies and RLS-bypassing views — [Database linter](https://supabase.com/docs/guides/database/database-linter)

**Citus**

- **Source** — RLS on distributed tables since Citus 11.0, demonstrated with one database role per tenant compared against the distribution column. — [Citus: Row-Level Security](https://docs.citusdata.com/en/stable/admin_guide/cluster_management.html#row-level-security)

**Neon**

- **Source (search snippet only)** — Neon's RLS tooling generates policies such as `FOR SELECT USING ((select owner_user_id = auth.user_id()))` and the blog notes where policies for other commands are "missing". — [Introducing Neon RLS](https://neon.com/blog/introducing-neon-authorize)

**AWS**

- **Source** — Two patterns (role per tenant; shared login with `current_setting('app.current_tenant')`), the owner and BYPASSRLS warning, and the pooling caution, all quoted under earlier questions. — [AWS Database Blog, 18 May 2020](https://aws.amazon.com/blogs/database/multi-tenant-data-isolation-with-postgresql-row-level-security/)
- **Source (titles only)** — AWS also publishes [Enforce row-level security with the RDS Data API](https://aws.amazon.com/blogs/database/enforce-row-level-security-with-the-rds-data-api/) and a Prescriptive Guidance paper on managed PostgreSQL for multi-tenant SaaS. Neither was read.

**Microsoft**

- **Source** — "Row-level security can provide security isolation for specific tenants' data in a shared multitenant database. This feature is available in some databases, like SQL Database and Azure Database for PostgreSQL." followed by the propagation warning quoted under Schema patterns. — [Azure Architecture Center](https://learn.microsoft.com/en-us/azure/architecture/guide/multitenant/approaches/storage-data)

**GitLab**

- **Source** — GitLab's Linux-package documentation describes PgBouncer operations (a `NOLOGIN` connect role per database, granted "to pgbouncer, the one user that must reach every pooled database to run its authentication query") but does not mention row-level security. — [Database settings](https://docs.gitlab.com/omnibus/settings/database/). The Cells development page I fetched contains no mention of RLS either — [Cells](https://docs.gitlab.com/development/cells/).

**Independent operators**

- **Source** — PlanetScale (Josh Brown, 30 April 2026): session setting plus `SET LOCAL`, the InitPlan technique, FORCE for owners, and a warning that "when small mistakes can cause large performance hits" RLS becomes "expensive overhead". — [RLS sounds great until it isn't](https://planetscale.com/blog/rls-sounds-great-until-it-isnt)
- **Source** — pganalyze (Lukas Fittl, 28 July 2022) recommends `security_invoker` views and warns about LEAKPROOF on managed services. — [5mins of Postgres E28](https://pganalyze.com/blog/5mins-postgres-row-level-security-bypassrls-security-invoker-views-leakproof-functions)

### Inferences

- **Inference — go-tenancy is in line with published practice, and ahead of most of it on verification.** The role split, the transaction-local setting and the bare-login deny match the Supabase, AWS and Microsoft guidance. None of those sources describes a startup check of the kind `Verify` performs; Supabase and Atlas put that logic in a linter or in CI instead, which is where it belongs for completeness.
- **Inference — the published performance advice is about a different policy from go-tenancy's.** Supabase, PostgREST, Neon and PlanetScale all call a function that decodes a JWT or joins a table. go-tenancy compares a column with one setting, which is the case the PostgreSQL docs call "the simplest and best-performing case". Their numbers show the size of the gap between the two policy styles; they are not estimates of go-tenancy's overhead.
- **Inference — the role-per-tenant model pays for isolation in planning.** With one role per tenant, every tenant switch changes the user and invalidates the plans of any statement shared between tenants. The shared-role-plus-setting model avoids that. The cost is that the setting becomes the only thing separating tenants, which is why `Verify` and the transaction boundary matter more here.
- **Inference — AWS's 2020 caution predates the pooler support go-tenancy relies on.** "May be incompatible with … pgBouncer … test if it shares session state" is still right for session-level settings and no longer the whole story for transaction-local ones.

#### Recommendations

- **Recommendation** — Keep the shared-role-plus-setting design; do not move to per-tenant roles.
- **Recommendation** — In the README, cite Supabase's and Atlas's approaches as the comparison for `Verify` (startup probe versus linter and CI), and state that `Verify` is meant to complement them.
- **Recommendation** — When quoting third-party performance numbers, say which policy they measured.

### Gaps

- **GitLab**: I found no GitLab documentation, handbook page or engineering post describing row-level security in production. Two web searches and three pages from `docs.gitlab.com` returned nothing; a handbook page returned 403. The task's premise that GitLab publishes on this could not be confirmed.
- **Neon**: one search snippet; the page was not fetched and has no date here.
- **Citus**: one documentation page. No Citus engineering blog post on RLS was reachable; the older documentation path I expected returns 404.
- **Microsoft**: one architecture page; the EF Core article was not found.
- **PostgREST**: its documentation returned HTTP 429 twice; only the GitHub issue was read.
- **AWS**: one blog post; the RDS Data API post and the Prescriptive Guidance paper were not read.
