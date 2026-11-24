# Cross-ecosystem prior art: multi-tenancy libraries beyond Laravel and the feature checklist they add up to

Research date: 2026-11-24. Read-only research using web search and page fetch only.

Baseline for "missing": the go-tenancy README (`/Users/anthonyprotano/Projects/go-tenancy/README.md`, read in full) plus the small exported files `tenancy.go`, `resolver.go`, `middleware.go`, `tx.go`. Everything it lists is treated as present; nothing else is.

How to read the notes:
- **Cited Findings** repeat what a source says, with a URL.
- **Inferences** are my reading of those findings. Bullets that give advice start with **Recommendation:**.
- Anything not confirmed from a page fetched today is marked **unverified**.

## Go: which multi-tenancy libraries exist and are maintained as of November 2026?

### Takeaway

Go has no maintained, adopted library for go-tenancy's exact model (shared schema, `tenant_id` column, PostgreSQL RLS). The only direct prior art, common-fate/tenancy, has had no push since March 2022 and has never received a user-filed issue. The maintained Go libraries (gorm-multitenancy, go-multitenant) implement schema-per-tenant, and the one new shared-schema toolkit (darkinno-tech/saas) enforces isolation with a query predicate in the ORM layer rather than in the database.

### Cited Findings

#### common-fate/tenancy: the direct prior art

- Self-description: "A Go library for multitenancy in Postgres using Row Level Security (RLS)". MIT license. [Repo](https://github.com/common-fate/tenancy)
- Maintenance: created 2021-11-24, last push 2022-03-28, not archived, 21 stars, 1 fork, 2 watchers, 0 open issues, 34 commits. [GitHub API](https://api.github.com/repos/common-fate/tenancy)
- Contributors: two (chrnorm, 20 commits; JoshuaWilkes, 14 commits). [GitHub API](https://api.github.com/repos/common-fate/tenancy/contributors?per_page=100)
- Releases: the repo page shows an empty Releases section; pkg.go.dev lists v1.1.2 (published Jan 11, 2022) as latest and shows "Imported by: ? modules, 0 packages". [Repo](https://github.com/common-fate/tenancy); [pkg.go.dev](https://pkg.go.dev/github.com/common-fate/tenancy)
- Issues: the API returns 12 items in total (issues plus pull requests), every one a pull request by one of the two contributors, all closed, dated 2021-11-25 to 2022-03-25. There is no user-filed issue, so there are no user complaints to report. [GitHub API](https://api.github.com/repos/common-fate/tenancy/issues?state=all&per_page=50)
- Built on `database/sql` (`*sql.DB`, `*sql.Conn`, `*sql.Tx`), not pgx. [pkg.go.dev](https://pkg.go.dev/github.com/common-fate/tenancy)
- Mechanism: `tenancy.Open(ctx, db, tenantID, opts...)` stores a `*Pool` and the tenant ID in a new context. `Pool.Conn` checks out a dedicated `*sql.Conn` from the `*sql.DB` and runs `select set_tenant($1)`; the connection is appended to a slice until `tenancy.Close` runs `select set_tenant('')` on each tracked connection and closes it. [tenancy.go](https://github.com/common-fate/tenancy/blob/main/tenancy.go)
- The library only calls `set_tenant`; the SQL function is something the database has to provide. [tenancy.go](https://github.com/common-fate/tenancy/blob/main/tenancy.go)
- `FromContext` and `GetID` are documented "REQUIRES tenancy.Open() to have run" and use unchecked type assertions, so they panic when it has not. [pkg.go.dev](https://pkg.go.dev/github.com/common-fate/tenancy); [tenancy.go](https://github.com/common-fate/tenancy/blob/main/tenancy.go)
- The non-context methods `Pool.Exec`, `Pool.Query` and `Pool.QueryRow` are "implemented with background context to satisfy interface" and call `p.db.ExecContext(context.Background(), ...)`, that is the shared `*sql.DB` rather than the tenanted connection. [tenancy.go](https://github.com/common-fate/tenancy/blob/main/tenancy.go)
- Marker types: `TExecutor` ("contains filtered or unexported methods"), `TContextExecutor` and `TTransactor`; `Conn`, `TTx` and `Pool` implement the unexported `isTenantScoped()`. "TTx is a tenancy-scoped database transaction. This type is exported so that you can write methods in your application which enforce that a tenancy-scoped transaction must be passed to them." [pkg.go.dev](https://pkg.go.dev/github.com/common-fate/tenancy); [tenancy.go](https://github.com/common-fate/tenancy/blob/main/tenancy.go)
- ORM integration: "The TContextExecutor interface satisfies the requirements of ORM libraries such as SQLBoiler which was the basis for creating this package." [README](https://github.com/common-fate/tenancy)
- One option only: `WithSingleConnection()`. [pkg.go.dev](https://pkg.go.dev/github.com/common-fate/tenancy)
- Middleware: `Tenancy(db *sql.DB, log Logger, getTenantIDFromCtx func(context.Context) string)`. "This middleware accepts a function which should extract the current tenant from context. The expectation is that you will have some auth middleware which can inject the current tenant into the ctx in a previous step." It defers `tenancy.Close`. It has no resolver of its own. [tenancy_middleware.go](https://github.com/common-fate/tenancy/blob/main/middleware/tenancy_middleware.go)
- Usage shapes from the README: a pool per request that will "open a new database connection for each database operation ... to support concurrent API layers such as GraphQL"; `BeginTx()` or `Conn()` for a single connection; background tasks as "for each tenant -> tenancy.Open() -> process ... -> tenancy.Close()". [README](https://github.com/common-fate/tenancy)
- `tenancycheck` is a separate command (uses lib/pq) with connection flags plus `-schema` and `-ignore`. It reads `pg_tables` and fails with "found the following tables that don't implement Row Level Security: ..." for every non-ignored table whose `rowsecurity` column is false. It reads no other column. [tenancycheck/main.go](https://github.com/common-fate/tenancy/blob/main/tenancycheck/main.go)

#### bartventer/gorm-multitenancy: GORM, schema-per-tenant

- Strategy: "Depending on the database in use, this package utilizes either the 'shared database, separate schemas' or 'separate databases' strategy". PostgreSQL uses "Shared database, separate schemas"; MySQL uses "Separate databases". [README](https://github.com/bartventer/gorm-multitenancy)
- Features: "GORM Integration: ... a unified API alongside direct access to driver-specific APIs"; "Custom Database Drivers"; "HTTP Middleware: Provides middleware for easy tenant context management". Router middleware exists for Echo, Gin, Iris and net/http, each installed as its own Go module, as are the PostgreSQL and MySQL drivers. [README](https://github.com/bartventer/gorm-multitenancy)
- Extension points (v1 README): `TenantTabler` (`IsTenantTable() bool`) classifies a model as tenant-specific for migrations; a `Migrator` interface; middleware config `WithTenantConfig{DB, Skipper, TenantGetters: DefaultTenantGetters}`; `scopes.WithTenant(tenant)`; `TenantModel{DomainURL, SchemaName}`; `RegisterModels`, `MigratePublicSchema`, `CreateSchemaForTenant`, `DropSchemaForTenant`. [pkg.go.dev v1.0.9](https://pkg.go.dev/github.com/bartventer/gorm-multitenancy)
- Versions: v1.0.9 published 2023-12-28; v8.9.0 published 2025-07-11 with "Imported by 5"; major versions v1 to v8 exist. [pkg.go.dev v1](https://pkg.go.dev/github.com/bartventer/gorm-multitenancy); [pkg.go.dev search](https://pkg.go.dev/search?q=multitenancy&type=package)
- Repo: created 2023-12-25, last push 2025-12-08, 88 stars, 9 forks, 18 open issues plus PRs, Apache-2.0, "Mentioned in Awesome Go". [GitHub API](https://api.github.com/repos/bartventer/gorm-multitenancy); [README](https://github.com/bartventer/gorm-multitenancy)
- Issues: 11 issues, all closed. Recent titles: #135 "middleware: Add support for Fiber" (closed 2026-05-24, labelled stale); #100 "postgres: Case sensitive Tenant names are not processed correctly" (bug, released 2025-07-11); #71 to #74 "Potential Issue Found: SQL Injection" (closed 2025-04-06, three as duplicates); #51 Iris router integration (released); #47 "Handling access concurrency" (closed 2024-08-26); #10 "Model creation error: model value required" (6 comments). The same page shows 18 open pull requests. [Issues list](https://github.com/bartventer/gorm-multitenancy/issues?q=is%3Aissue+sort%3Aupdated-desc)

#### alexalmadav/go-multitenant: schema-per-tenant, pre-1.0, active in 2026

- "A comprehensive multi-tenant solution for Go applications using a schema-per-tenant PostgreSQL architecture": a master `public` schema (`tenants`, `tenant_migrations`) and one `tenant_{uuid}` schema per tenant. v0.9.0 published 2026-09-28, MIT, not marked stable on pkg.go.dev. [pkg.go.dev](https://pkg.go.dev/github.com/alexalmadav/go-multitenant)
- Scope: tenant resolution (subdomain, path, header); "Framework-Neutral Middleware: Core net/http middleware ... plus a drop-in Gin adapter" in a separate module; plans and limits; per-tenant migrations with tracking; "Structured Logging with tenant context"; tenant status (pending, active, suspended, cancelled) and suspend/activate; JSONB metadata; lifecycle hooks (`tenant.Hook`, `BaseHook`). [pkg.go.dev](https://pkg.go.dev/github.com/alexalmadav/go-multitenant)
- Middleware is split into six pieces: `ResolveTenant`, `ValidateTenant`, `RequireMembership`, `EnforceLimits`, `SetTenantDB`, `LogAccess`, with a `Standard()` bundle. [pkg.go.dev](https://pkg.go.dev/github.com/alexalmadav/go-multitenant)
- Membership is a user-supplied interface, `Membership { Allow(ctx, subject string, tenantID uuid.UUID) error }`, with helpers `tenant.ClaimMembership("org_id")` and `tenant.MembershipFunc`. "`multitenant.New` will not choose for you. It returns an error unless the Config sets either a Membership or InsecureSkipMembership: true, and it refuses both at once." `RequireMembership` "fails closed". "The library owns no membership table." [pkg.go.dev](https://pkg.go.dev/github.com/alexalmadav/go-multitenant)
- Pooler discipline: "Each ExecContext, QueryContext and QueryRowContext on a tenant.Conn runs in its own transaction that starts with SET LOCAL search_path, so the connection never carries tenant state between statements." "The library never relies on session state: tenant scoping is always SET LOCAL inside a transaction ... CI runs the full integration suite through PgBouncer in transaction mode." Statement pooling mode is unsupported. [pkg.go.dev](https://pkg.go.dev/github.com/alexalmadav/go-multitenant)
- Background and non-HTTP work: `Manager.WithTenantTx(ctx, tenantID, fn)` or `Manager.GetTenantConn`. [pkg.go.dev](https://pkg.go.dev/github.com/alexalmadav/go-multitenant)
- Slimming history: in v0.8 "plan and limit handling move out of the core" into an optional `limits` package ("The core package multitenant knows nothing about plans or limits"), Gin became a separate module, and "RequireAdmin and RequireAuthentication are removed ... Access and role checks are now entirely the application's responsibility". v0.9 added the membership decision. The README carries breaking-change guides for v0.6, v0.7 and v0.8. [pkg.go.dev](https://pkg.go.dev/github.com/alexalmadav/go-multitenant)
- Ships test doubles: `MockRepository`, `MockSchemaManager`, `MockMigrationManager`, `TestHelpers`, `TestData`. [pkg.go.dev](https://pkg.go.dev/github.com/alexalmadav/go-multitenant)

#### darkinno-tech/saas: shared schema, ORM-level enforcement, pre-1.0

- "A production-oriented, ORM-independent Go toolkit for shared-database, shared-schema multi-tenant products. It makes the required tenant_id isolation boundary explicit and pairs it with the SaaS lifecycle components needed to operate tenants." "Every tenant-owned row carries tenant_id, and adapters derive the active tenant from context.Context." v0.3.3 published 2026-08-28, Apache-2.0, "Imported by: 3 modules, 2 packages". v0.2.0 was "a breaking rename" from an earlier module name, under the heading "Migration from GoTenancy". [pkg.go.dev](https://pkg.go.dev/github.com/darkinno-tech/saas)
- Explicit non-goals: "SaaS does not implement database-per-tenant, schema-per-tenant, or hybrid isolation. It does not provision tenant databases or schemas, route tenant connections, or switch schemas at runtime." [pkg.go.dev](https://pkg.go.dev/github.com/darkinno-tech/saas)
- "Optional integrations are separate Go modules, so the core toolkit does not pull in framework, ORM, Redis, OIDC, OpenTelemetry, or provider-SDK dependencies." Core is `core/context` ("tenant, deployment-unit, and host context; detach and switch"), `core/resolver` ("header, cookie, query, domain, token-claim, and composite resolvers"), `core/store` (memory, cached and `database/sql` stores), `core/types`, `data` (an "ORM-independent tenant filter condition"). [pkg.go.dev](https://pkg.go.dev/github.com/darkinno-tech/saas)
- Optional data adapters: `data/gorm` ("optional Go 1.22 GORM plugin, guard suite, host-only SafeRaw/SafeExec"), `data/ent` (predicate, query filter, mutation filter, hook), `data/sqlx` ("tenant-filtered APIs for simple single-table SELECT/UPDATE/DELETE statements"). The GORM path "adds the tenant_id predicate to the generated query". [pkg.go.dev](https://pkg.go.dev/github.com/darkinno-tech/saas)
- Central access: "Host-wide access only through explicit host context", `tenantctx.WithHost(ctx)`. Errors include `ErrNoTenant` ("saas: no tenant in context"), `ErrForbidden`, `ErrHostRequired` and `ErrTenantMismatch`. [pkg.go.dev](https://pkg.go.dev/github.com/darkinno-tech/saas)
- Middleware: `web/http.TenantMiddleware` "loads the tenant through core/store.Store and accepts only an active tenant"; failure responses are `401 tenant_required` (missing header), `403 tenant_forbidden` (unknown tenant), `403 tenant_inactive` (suspended tenant). Gin, Echo, Fiber and Kratos are optional modules. [pkg.go.dev](https://pkg.go.dev/github.com/darkinno-tech/saas)
- Propagation: `rpc` "propagates tenant metadata through framework-neutral carriers" with `rpc.InjectTenant` / `rpc.ExtractTenant`; `rpc/mq` adapts NATS, RabbitMQ and Kafka headers; `rpc/grpc` is an optional module with unary and stream interceptors. "The adapters transport metadata only ... Those responsibilities remain with the host application." [pkg.go.dev](https://pkg.go.dev/github.com/darkinno-tech/saas)
- Everything else in the box: tenant lifecycle, plans, subscriptions, quotas, feature flags, onboarding, identity links, optional OIDC bridge, RBAC, audit, notifications, tenant-scoped cache, deployment-unit directory, `migration` ("tenant column and index planning"), `obs` (log fields, redaction, `slog` helpers). Tests include `tests/security` ("cross-adapter tenant isolation guard tests") and `tests/concurrency`. [pkg.go.dev](https://pkg.go.dev/github.com/darkinno-tech/saas)

#### ORM-level approach documented by the Ent/Atlas team (GopherCon Israel 2025)

- Three strategies for Go are described: "ORM Middleware" (Ent privacy rules plus a `TenantMixin`), "Row-Level Security (RLS)", and "Schema-per-Tenant". [Atlas blog, 2025-05-26](https://atlasgo.io/blog/2025/05/26/gophercon-scalable-multi-tenant-apps-in-go)
- Limits of ORM-level enforcement: custom SQL outside the query builder, "other clients that access the database directly", and noisy neighbours. [Atlas blog](https://atlasgo.io/blog/2025/05/26/gophercon-scalable-multi-tenant-apps-in-go)
- RLS advantages given: performance, and security because "even if you have other clients that access the database directly, they will still respect the tenancy logic". RLS limits given: PostgreSQL-specific, and "Requires careful schema management: You need to ensure that the RLS policies are applied to all relevant tables". [Atlas blog](https://atlasgo.io/blog/2025/05/26/gophercon-scalable-multi-tenant-apps-in-go)
- Schema-per-tenant downsides given: "Migration duration scales linearly", "Detecting and fixing inconsistencies is hard", "Rollbacks are difficult". [Atlas blog](https://atlasgo.io/blog/2025/05/26/gophercon-scalable-multi-tenant-apps-in-go)

#### Other Go packages seen in pkg.go.dev search, not examined

- `supertokens-golang/recipe/multitenancy` (v0.26.1, 2026-10-21, imported by 23), `weaveworks/scope/app/multitenant`, `chartmuseum/.../multitenant`, `parsaaftabi/multitenant` (v0.1.0, 2026-10-20, "resolves the current tenant from an HTTP request and carries it through the request context"), `victorximenis/multitenant` (v1.1.0, 2025-06-03), `YASSERRMD/verdex/packages/tenancy`, `laenen-partners/identity`, `ncobase/ncore/data` were seen in the two pkg.go.dev searches. `golusoris/golusoris/tenancy` was seen in a web search result. [Search "multitenancy"](https://pkg.go.dev/search?q=multitenancy&type=package); [Search "multi-tenant"](https://pkg.go.dev/search?limit=25&m=package&q=multi-tenant&type=package); [golusoris result](https://pkg.go.dev/github.com/golusoris/golusoris@v0.22.2/tenancy)

### Inferences

- common-fate/tenancy scopes the tenant to a pinned connection with session state and relies on `Close` to reset it. go-tenancy scopes it to a transaction with `set_config(..., true)`. The two are different disciplines, and the go-tenancy README's design note on pool hooks and PgBouncer is the relevant difference. **Recommendation:** treat common-fate as proof that the marker-transaction idea has prior art in Go, not as a design to borrow further from.
- From the code: common-fate's `Pool.Exec`, `Pool.Query` and `Pool.QueryRow` run with no tenant set, and its middleware does not resolve the tenant. Isolation therefore depends on the database denying an unset tenant and on the application's own auth middleware. (My reading of the source; the library's tests were not read.)
- From the code: `tenancycheck` tests only that RLS is enabled per table. It does not check `FORCE`, the policy definitions, the connection role or behaviour. go-tenancy's `Verify` covers those, so nothing is missing there.
- Both maintained Go libraries picked schema-per-tenant, and the newest shared-schema library enforces in the ORM. Nothing in Go occupies the "shared schema plus RLS enforced in the database" slot as a supported library.
- Adoption is small across the board (common-fate 21 stars and 0 importers, gorm-multitenancy 88 stars and 5 importers, the two 2026 libraries pre-1.0), so "mature" in Go means gorm-multitenancy at most. Download counts are not published for Go modules, so real use is unknown.
- The two 2026 libraries converged on decisions go-tenancy already made, each after removing the opposite: central access as an explicit mode (saas `WithHost` and `ErrHostRequired`), loud missing-tenant errors (saas `ErrNoTenant` has almost the same text as `tenancy.ErrNoTenant`), membership separated from resolution and made an explicit decision (go-multitenant `Membership` plus `InsecureSkipMembership`), transaction-local settings for pooler safety (go-multitenant `SET LOCAL` plus PgBouncer in CI), and optional adapters as separate modules.
- go-multitenant moved plans and limits out of its core into an optional package in v0.8. That is evidence for the README's rule of adding features only when a real need appears.
- **Recommendation:** do not add schema-per-tenant or ORM adapters to compete with gorm-multitenancy or saas. The unoccupied slot is the one go-tenancy is in.

### Gaps

- common-fate's `tests/` directory and the SQL for its `set_tenant` function were not read, so the intended policy and role setup is unknown.
- Maintainer count, stars and issue history for alexalmadav/go-multitenant and darkinno-tech/saas were not examined; both are pre-1.0 on pkg.go.dev.
- The packages listed under "not examined" were only seen as search results. GitHub topic and code search were not run.
- The tenant-context pattern used by Cortex, Mimir and Loki (`X-Scope-OrgID` carried in context and gRPC metadata) was not examined.

## Other ecosystems: models supported, responsibilities, and extension points

### Takeaway

Outside Go the picture is consistent: one library per ecosystem handles resolution and a tenant context, then either routes to a per-tenant schema or database (django-tenants, apartment) or filters by a tenant column (acts_as_tenant, Finbuckle with EF Core, django-multitenant). Filtering by a tenant column is done in the ORM, and every one of those libraries documents the paths it does not cover. No library read uses row-level security as its enforcement mechanism. The nearest is Prisma's official client-extension example, which its own README says is "not intended to be used in production environments". acts_as_tenant only offers a hook that lets the application set a session setting for RLS itself.

### Cited Findings

#### Finbuckle.MultiTenant (.NET)

- Purpose: "It enables tenant resolution, per-tenant app behavior, and per-tenant data isolation." Created and maintained by Finbuckle LLC, supported by the .NET Foundation, Apache 2.0. Docs are published for v10.2.0, v9.4.16 and v8.1.21; the README on the main branch shows 10.1.3 and says "This release supports .NET 11" and "Beginning with MultiTenant v10, major version releases align with .NET major version releases." [README](https://github.com/Finbuckle/Finbuckle.MultiTenant); [Docs index](https://www.finbuckle.com/multitenant/docs)
- Licence change: "As of November 10, 2026, with the release of .NET 11, MultiTenant v11 and later require the Open Source Maintenance Fee for use in revenue-generating activities. MultiTenant v10 does not". [Introduction](https://www.finbuckle.com/MultiTenant/Docs/v10.2.0/Introduction)
- The tenant type: `ITenantInfo` "defines Id and Identifier" and "is the only contract the library depends on". It is "read-only from the library's point of view". The library asks that "`Id` never changes" and "`Identifier` may change, but only through the store". `TenantInfo` is a base implementation that adds `Name`. [Core Concepts](https://www.finbuckle.com/MultiTenant/Docs/v10.2.0/CoreConcepts)
- The tenant context: `MultiTenantContext<TTenantInfo>` has `TenantInfo`, `StrategyInfo` and `StoreInfo` ("details on the current tenant, how it was determined, and from where its information was retrieved") and `IsResolved`. It is reached through `IMultiTenantContextAccessor` from dependency injection or `HttpContext.GetMultiTenantContext<T>()`. `SetTenantInfo` sets it by hand. "A custom implementation can be defined for advanced use cases." [Core Concepts](https://www.finbuckle.com/MultiTenant/Docs/v10.2.0/CoreConcepts)
- Strategy (the resolver): "Responsible for determining and returning a tenant identifier string for the current request. Several strategies are provided based on host, route, etc. ... Custom strategies implementing `IMultiTenantStrategy` can be used as well." [Core Concepts](https://www.finbuckle.com/MultiTenant/Docs/v10.2.0/CoreConcepts)
- Store: "Responsible for returning a TenantInfo object based on a tenant string identifier ... Has methods for adding, removing, updating, and retrieving TenantInfo objects. Several implementations are provided, including in-memory, configuration, EF Core, distributed cache, HTTP remote, and echo stores. Custom stores implementing `IMultiTenantStore` can be used as well." [Core Concepts](https://www.finbuckle.com/MultiTenant/Docs/v10.2.0/CoreConcepts)
- Models supported: "MultiTenant supports each of these models through per-tenant connection strings and shared-database query filtering." Separate databases means adding a `ConnectionString` to the tenant type and using it in `OnConfiguring`. A hybrid mixes both. [EF Core](https://www.finbuckle.com/MultiTenant/Docs/v10.2.0/EFCore)
- Shared database mechanism: "Internally a shadow `TenantId` property is added (or an existing one is used if already present) to multi-tenant entity types ... It also performs validation and related options for handling null or mismatched tenants." Entity types are marked with `[MultiTenant]` or `IsMultiTenant()`, and excluded with `IsNotMultiTenant()`. Isolation uses "a named global query filter". [EF Core](https://www.finbuckle.com/MultiTenant/Docs/v10.2.0/EFCore)
- Two ways in: derive from `MultiTenantDbContext`, or implement `IMultiTenantDbContext` (`TenantInfo`, `TenantMismatchMode`, `TenantNotSetMode`) and call `ConfigureMultiTenant` in `OnModelCreating` and `EnforceMultiTenant` in `SaveChanges`. [EF Core](https://www.finbuckle.com/MultiTenant/Docs/v10.2.0/EFCore)
- Write side: "Added entities are automatically associated with the current TenantInfo. If an entity is associated with a different TenantInfo then a MultiTenantException is thrown in SaveChanges". Updates and deletes are checked the same way. `TenantMismatchMode` is `Throw` (default), `Ignore` or `Overwrite`; `TenantNotSetMode` is `Throw` (default) or `Overwrite`. [EF Core](https://www.finbuckle.com/MultiTenant/Docs/v10.2.0/EFCore)
- Escape hatches and limits, as documented: "`IgnoreQueryFilters` can be used to bypass the filter for LINQ queries"; "The global query filter is applied only at the root level of a query. Any entity classes loaded via Include or ThenInclude are not filtered". [EF Core](https://www.finbuckle.com/MultiTenant/Docs/v10.2.0/EFCore)
- Schema help: `AdjustKey`, `AdjustIndex`, `AdjustIndexes` and `AdjustUniqueIndexes` add the implicit `TenantId` to keys and indexes. [EF Core](https://www.finbuckle.com/MultiTenant/Docs/v10.2.0/EFCore)
- Multi-tenant work: the tenant is bound to the context at creation and should be immutable; `MultiTenantDbContext.Create<TContext, TTenantInfo>(tenantInfo, ...)` is a factory for "code that loops through tenants"; a design-time factory is recommended for migrations. [EF Core](https://www.finbuckle.com/MultiTenant/Docs/v10.2.0/EFCore)
- Higher-level features listed in the README: Per-tenant Options, Per-tenant Authentication, Entity Framework Core Data Isolation, ASP.NET Core Identity Data Isolation. [README](https://github.com/Finbuckle/Finbuckle.MultiTenant)
- Row-level security is not mentioned in the Core Concepts or EF Core pages.

#### django-tenants (Python)

- Model: "enables Django powered websites to have multiple tenants via PostgreSQL schemas". It implements the shared database, separate schemas approach, "which in our opinion, represents the ideal compromise between simplicity and performance", for "Simplicity: barely make any changes to your current code ... Plus, you only manage one database" and "Performance: make use of shared connections, buffers and memory". The page cites Microsoft's multi-tenant data architecture article. [Docs index](https://django-tenants.readthedocs.io/en/latest/)
- Per request: "Whenever a request is made, the host name is used to match a tenant in the database. If there's a match, the search path is updated to use this tenant's schema ... If no tenant is found, a 404 error is raised." Shared apps stay in `public`, which is always on the search path. The tenant is at `request.tenant`, the schema at `connection.schema_name`. [Docs index](https://django-tenants.readthedocs.io/en/latest/); [Using](https://django-tenants.readthedocs.io/en/latest/use.html)
- Non-request code: `schema_context(schema_name)` and `tenant_context(tenant)`, as context managers or decorators ("Restores the SEARCH_PATH to its original value"). Running code for every tenant is a loop over `get_tenant_model().objects.all()` inside `tenant_context`. [Using](https://django-tenants.readthedocs.io/en/latest/use.html)
- Lifecycle signals: `post_schema_sync`, `schema_needs_to_be_sync` (with `auto_create_schema = False`, "very useful when tenants are created via a background process such as celery"), `schema_migrated`, `schema_migrate_message`. [Using](https://django-tenants.readthedocs.io/en/latest/use.html)
- Tenant types: `HAS_MULTI_TYPE_TENANTS` and `TENANT_TYPES` give each type its own app list and URLconf. [Using](https://django-tenants.readthedocs.io/en/latest/use.html)
- Migrations and commands: `migrate_schemas` honours `SHARED_APPS` and `TENANT_APPS`, has a `multiprocessing` executor and allows custom executors; `tenant_command`, `all_tenants_command`, `create_tenant`, `delete_tenant`, `clone_tenant`, `rename_schema`, `create_missing_schemas`, `create_tenant_superuser`; `BaseTenantCommand` for your own. [Using](https://django-tenants.readthedocs.io/en/latest/use.html)
- Switch cost: the hook that sets `search_path` "happens inside the DatabaseWrapper method _cursor(), which sets the path on every database operation"; `TENANT_LIMIT_SET_CALLS = True` limits it to once per request (default `False`). [Using](https://django-tenants.readthedocs.io/en/latest/use.html)
- Extension hook: `EXTRA_SET_TENANT_METHOD_PATH` for "when you switch to another schema / tenant such as read replica". [Using](https://django-tenants.readthedocs.io/en/latest/use.html)
- Logging: the optional `TenantContextFilter` adds `schema_name` and `domain_url` to log records. [Using](https://django-tenants.readthedocs.io/en/latest/use.html)
- Background jobs and users are outside the package: Celery support "is available at tenant-schemas-celery"; the docs link to django-tenant-users. The docs also have sections on tenant-aware file handling and on adapting and speeding up tests (listed in the contents, pages not read). [Using](https://django-tenants.readthedocs.io/en/latest/use.html); [Docs index](https://django-tenants.readthedocs.io/en/latest/)

#### django-multitenant (Python, from Citus Data)

- "Python/Django support for distributed multi-tenant databases like Postgres+Citus". It is "based on the 3rd design i.e Have all tenants share the same table(s), it assumes that all the tenant relates models/tables have a tenant_id column". Version 4.1.1 was released 2023-12-18; MIT; three maintainers on PyPI. [PyPI](https://pypi.org/project/django-multitenant/)
- Model classes and fields: `TenantModel` or `TenantModelMixin`, `class TenantMeta: tenant_field_name = ...`, `TenantForeignKey` (which adds `tenant_id` to join and reference queries), `TenantManagerMixin`. An optional database engine, `django_multitenant.backends.postgresql`, creates composite foreign keys that include `tenant_id`. [PyPI](https://pypi.org/project/django-multitenant/)
- Setting the tenant is the application's job: "Write authentication logic using a middleware which also sets/unsets a tenant for each session/request", calling `set_current_tenant(...)`. "If the current_tenant is not set, then the default/native API without tenant scoping is used." [PyPI](https://pypi.org/project/django-multitenant/)
- What it scopes: "Most of the APIs under Model.objects.*" and `Model.save()` "injects tenant_id for tenant inherited models". The README does not mention row-level security. [PyPI](https://pypi.org/project/django-multitenant/)

#### acts_as_tenant (Ruby on Rails)

- "Row-level multitenancy for Ruby on Rails apps", built for "a shared database strategy". The README contrasts it with schema multitenancy, which "require[s] migrations to be run against each tenant and generally makes it harder to scale as you add more tenants. The Apartment gem uses schema multitenancy." Version 2.3.1 was released 2026-11-24, with 2.2.0 to 2.3.0 all released between 2026-10-07 and 2026-11-24; 8,872,188 total downloads; MIT. [README](https://github.com/ErwinM/acts_as_tenant); [RubyGems](https://rubygems.org/gems/acts_as_tenant)
- Responsibilities: "ensures all 'tenant models' are always properly scoped to the current tenant: when viewing, searching and creating", plus `validates_uniqueness_to_tenant` and a current-tenant helper. [README](https://github.com/ErwinM/acts_as_tenant)
- Setting the tenant: `set_current_tenant_by_subdomain(:account, :subdomain)`, `set_current_tenant_by_subdomain_or_domain`, `set_current_tenant_through_filter` with your own `before_action`, or the block form `ActsAsTenant.with_tenant(account) { }`, "useful when running background processes for a specified tenant". [README](https://github.com/ErwinM/acts_as_tenant)
- Where the tenant lives: "The tenant is stored in `ActiveSupport::CurrentAttributes`, which is isolated per thread. On servers that run requests in fibers, such as Falcon, set `config.active_support.isolation_level = :fiber`". "All methods that set the current tenant are thread safe." [README](https://github.com/ErwinM/acts_as_tenant)
- Scoping mechanism: `acts_as_tenant(:account)` on a model, which uses "Rails' default_scope method" and adds the `belongs_to`. Options: `:foreign_key`, `:primary_key`, `through:`. It scopes the model "BUT ONLY if a current tenant has been set". [README](https://github.com/ErwinM/acts_as_tenant)
- Write side: new records get the current tenant; "A record assigned to a different tenant fails validation"; `belongs_to` associations are validated against the current tenant, with overrides `tenant_validation_scope` and `validate_tenant_association?`. [README](https://github.com/ErwinM/acts_as_tenant)
- Documented gaps ("These are **not** scoped or checked"): "Any query when no tenant is set, unless `require_tenant` is enabled"; "Queries that remove the default scope, such as `unscoped`"; "Raw SQL, such as `find_by_sql`, `connection.execute` and `exec_query`"; `update_counters`, `increment_counter`, `decrement_counter`; `update_column` and `update_columns`. It also warns that `upsert_all` "matches existing rows by primary key across all tenants, so passing another tenant's id overwrites that record". [README](https://github.com/ErwinM/acts_as_tenant)
- Fail-closed switch: `config.require_tenant` "will raise an `ActsAsTenant::Errors::NoTenantSet` error whenever a query is made without a tenant set". It takes a boolean or a lambda (optionally per relation); "Outside of a request, such as in jobs or the console, ... a tenant is required." The default is `false`. [README](https://github.com/ErwinM/acts_as_tenant)
- Central access, as blocks: `ActsAsTenant.without_tenant { }` ("useful in shared routes such as admin panels or internal dashboards") and `ActsAsTenant.with_mutable_tenant { }`. [README](https://github.com/ErwinM/acts_as_tenant)
- Row-level security is an application hook, not a feature: `config.tenant_change_hook` "is called with the new tenant whenever current_tenant is set, and with nil when Rails resets it at the end of a request or job. For example, to use Postgres row-level security:", with `SET rls.account_id = ?` and `RESET rls.account_id`. "Always handle nil, otherwise the setting stays on the database connection and the next request using it runs as the previous tenant." [README](https://github.com/ErwinM/acts_as_tenant)
- Background jobs: with ActiveJob it "will automatically save the current tenant in ActiveJob arguments and set it when the job runs" (a deleted tenant raises `TenantNotFound`); Sidekiq via `require 'acts_as_tenant/sidekiq'` (the tenant is not set in `sidekiq_retries_exhausted` or death handlers, but is in the job hash); DelayedJob through a separate gem. `config.job_scope` customises the tenant lookup. [README](https://github.com/ErwinM/acts_as_tenant)
- WebSockets: in ActionCable, set the tenant with `around_command` on the connection, because "Rails resets current_tenant after the subscription is created and before each channel action runs". [README](https://github.com/ErwinM/acts_as_tenant)
- Testing: `test_tenant` plus `TestTenantMiddleware` for request specs; unit tests set `current_tenant` and must clear it afterwards. [README](https://github.com/ErwinM/acts_as_tenant)

#### apartment (Ruby on Rails)

- "Multitenancy for Rails and ActiveRecord": "If you need to have certain data sequestered based on account or company, but still allow some data to exist in a common tenant, Apartment can help." On PostgreSQL it creates a schema per tenant and sets the search path; full database per tenant is possible but "not recommended". [README](https://github.com/influitive/apartment)
- Maintenance: latest gem 2.2.1 on 2019-06-19 (58 versions, 5,262,152 total downloads); GitHub shows 2,677 stars, 136 open issues, last push 2024-06-12, not archived. [RubyGems](https://rubygems.org/gems/apartment); [GitHub API](https://api.github.com/repos/influitive/apartment)
- Responsibilities: `Apartment::Tenant.create('name')` runs all migrations; `drop`; `switch('name') { }` (or `switch!`); Rack "elevators" (`Subdomain`, `FirstSubdomain`, `Domain`, `HostHash`, `Host`) that switch per request and reset to the public tenant afterwards; `excluded_models`; `persistent_schemas`; migrations across all tenants (`config.tenant_names` as a list or a lambda, `parallel_migration_threads`); callbacks `before_create`, `after_create`, `before_switch`, `after_switch`; tenants on different servers via `with_multi_server_setup`. [README](https://github.com/influitive/apartment)
- Extension points: a `Generic` elevator taking a `Proc`, or a subclass implementing `parse_tenant_name(request)`; `Apartment.configure` for excluded models and schemas. [README](https://github.com/influitive/apartment)
- Middleware caveat in the README: Apartment "switches back to the 'public' tenant any time an error is raised" and resets after the request, so middleware order matters (it suggests `insert_before Warden::Manager`). [README](https://github.com/influitive/apartment)
- Left to other packages: "Background workers: See apartment-sidekiq or apartment-activejob." [README](https://github.com/influitive/apartment)

#### Java: Hibernate ORM and Spring

- Hibernate's two extension points are settings: `MULTI_TENANT_CONNECTION_PROVIDER` "Specifies a MultiTenantConnectionProvider to use" and `MULTI_TENANT_IDENTIFIER_RESOLVER` "Specifies a CurrentTenantIdentifierResolver to use" (an instance, a class or a class name). Both are marked "Since: 4.1". A third setting, `TENANT_IDENTIFIER_TO_USE_FOR_ANY_KEY`, names the DataSource used during bootstrap. [MultiTenancySettings javadoc, Hibernate 6.6](https://docs.jboss.org/hibernate/orm/6.6/javadocs/org/hibernate/cfg/MultiTenancySettings.html)
- `CurrentTenantIdentifierResolver<T>` is "A callback registered with the SessionFactory that is responsible for resolving the current tenant identifier". Its methods are `resolveCurrentTenantIdentifier()`; `validateExistingCurrentSessions()`, which decides whether an existing current session is checked against the resolved tenant (mismatch raises `TenantIdentifierMismatchException`); and `isRoot(tenantId)`, "Does the given tenant id represent a 'root' tenant with access to all partitions?" [CurrentTenantIdentifierResolver javadoc](https://docs.jboss.org/hibernate/orm/6.6/javadocs/org/hibernate/context/spi/CurrentTenantIdentifierResolver.html)
- The tenant-column model has its own annotation: `@TenantId` "Identifies a field of an entity that holds a tenant id in discriminator-based multitenancy", marked "Since: 6.0". [TenantId javadoc](https://docs.jboss.org/hibernate/orm/6.6/javadocs/org/hibernate/annotations/TenantId.html)
- The pages read do not say where Hibernate keeps the current tenant between calls; `resolveCurrentTenantIdentifier()` takes no argument. The Hibernate user guide's multi-tenancy chapter was not fetched (single very large page).
- Spring's relevant first-party class is `AbstractRoutingDataSource` (Spring Framework 7.1.0 API, "Since: 2.0.1"): "Abstract DataSource implementation that routes getConnection() calls to one of various target DataSources based on a lookup key. The latter is usually (but not necessarily) determined through some thread-bound transaction context." The method an application implements is `determineCurrentLookupKey()`: "This will typically be implemented to check a thread-bound transaction context." [AbstractRoutingDataSource javadoc](https://docs.spring.io/spring-framework/docs/current/javadoc-api/org/springframework/jdbc/datasource/lookup/AbstractRoutingDataSource.html)
- Its fallback is lenient by default: `setLenientFallback`: "Default is 'true', accepting lookup keys without a corresponding entry in the target DataSource map - simply falling back to the default DataSource in that case." [AbstractRoutingDataSource javadoc](https://docs.spring.io/spring-framework/docs/current/javadoc-api/org/springframework/jdbc/datasource/lookup/AbstractRoutingDataSource.html)
- No first-party Spring multi-tenancy abstraction was found in this research. This is an unverified negative: the Spring reference was not searched page by page.

#### TypeScript and Node.js: patterns built from framework middleware and ORM hooks

- Prisma's current docs: the old multi-tenancy guide URL now serves a guide titled "Multiple databases": "Give each database its own data contract, its own prisma.config.ts, and its own Prisma ORM client ... The same layout works for any number of databases and is a good fit for multi-tenant apps". The page says "Prisma ORM 8 is a release candidate" and its metadata gives a last-modified date of 2026-11-23. The earlier guide that compared tenancy models could not be retrieved (see Gaps). [Prisma guide](https://www.prisma.io/docs/guides/multi-tenancy)
- Prisma's official example for the tenant-column model is "Prisma Client Extension - Row Level Security": "This example shows how to use a Prisma Client extension to isolate data between tenants in a multi-tenant app using Row Level Security (RLS) in Postgres." [Example README](https://github.com/prisma/prisma-client-extensions/tree/main/row-level-security)
- Its stated limits: "Because this example extension wraps every query in a new batch transaction, explicitly running transactions with companyPrisma.$transaction() may not work as intended." and "This extension is provided as an example only. It is not intended to be used in production environments." [Example README](https://github.com/prisma/prisma-client-extensions/tree/main/row-level-security)
- Its mechanics: "Superusers and roles with the BYPASSRLS attribute always bypass the row security system"; "Enabling Row Level Security on a table creates a default-deny policy"; the policy is `USING ("companyId" = current_setting('app.current_company_id', TRUE)::uuid)`; the client should "Start a transaction. Set the runtime parameter as a LOCAL setting, which lasts only until the end of the current transaction ... Run all queries for the duration of the request inside this transaction." "All queries for a given transaction will use the same database connection, and because the setting is local, it won't affect any other transactions." The application calls `prisma.forCompany(companyId)`. [Example README](https://github.com/prisma/prisma-client-extensions/tree/main/row-level-security)
- Its optional bypass is a second permissive policy, `current_setting('app.bypass_rls', TRUE)::text = 'on'`: the two policies are "both 'permissive' policies by default, meaning Postgres combines them with an OR condition". [Example README](https://github.com/prisma/prisma-client-extensions/tree/main/row-level-security)
- It cites the AWS blog post "Multi-tenant data isolation with PostgreSQL Row Level Security" and "uses the 'Alternative approach' described in the article, using a Postgres runtime parameter to set the current tenant ID ... This approach allows the application to use a shared connection pool, rather than creating a new database connection for each tenant." [Example README](https://github.com/prisma/prisma-client-extensions/tree/main/row-level-security)
- NestJS's own recipe: "`AsyncLocalStorage` is a Node.js API ... that provides an alternative way of propagating local state through the application without explicitly passing it as a function parameter. It's similar to thread-local storage in other languages." "The NestJS core framework doesn't provide a built-in abstraction for `AsyncLocalStorage`". The recipe wraps the rest of the request in `als.run(store, () => next())` from middleware and warns that the technique "inherently obscures the code flow (by creating implicit context)". [NestJS recipe](https://docs.nestjs.com/recipes/async-local-storage)
- The same recipe says the `@nestjs/observe` SDK "already maintains an `AsyncLocalStorage` store for every request, job, and message it instruments", naming "HTTP and GraphQL requests, gRPC and @nestjs/microservices messages, and background work such as BullMQ consumers and cron runs", and describes `nestjs-cls` as "a third-party package and is not managed by the NestJS core team". [NestJS recipe](https://docs.nestjs.com/recipes/async-local-storage)
- A community example app carries the tenant three ways in NestJS: branches for "Request scoped providers", "Durable request scoped providers (scoped to tenant id)" and "Singleton providers using AsyncLocalStorage to manage session state per request"; its data "will be filtered as per the Postgres RLS policy". [Example app README](https://github.com/moofoo/nestjs-prisma-postgres-tenancy)
- Prisma on schema-per-tenant, from a search-result snippet only (page not fetched): "#12420 is a feature request to build something specifically for such use cases that uses database schemas instead of databases ... but we have not implemented that yet". [Prisma discussion 20920](https://github.com/prisma/prisma-orm/discussions/20920)
- ORM-layer filtering and its limits, per a ZenStack post of 2023-03-18 (ZenStack sells a competing policy layer): a Prisma middleware or client extension that adds `tenantId` to `where` "fall[s] short when the relation field is involved in the filter"; on RLS, "Prisma hasn't officially supported it, but you can find the solution and caveat from the below issue [prisma/prisma#5128]. TLDR, it's not easy to make it right." [ZenStack blog](https://zenstack.dev/blog/multi-tenant)
- No dedicated TypeScript multi-tenancy library with the standing of Finbuckle or django-tenants was found in this research. This is an unverified negative: npm search was not run.

- NestJS's official tutorial "Build a multi-tenant SaaS backend in Node.js" (NestJS 11 docs, Drizzle and PostgreSQL) uses the tenant-column model with application-level filtering as the primary mechanism: "Put the organization's id in the `WHERE` clause of every query, so an id from another tenant finds nothing." [NestJS tutorial](https://docs.nestjs.com/tutorials/multi-tenant-saas)
- The tutorial's membership check: a guard "check[s] the caller's membership once per request" and "answers 404 to anyone who isn't a member": "A non-member gets a 404, the same answer as an organization that doesn't exist ... A 403 would confirm that the id belongs to someone." Its schema rule: "Every table a tenant owns has an `org_id`, and its index starts with it." [NestJS tutorial](https://docs.nestjs.com/tutorials/multi-tenant-saas)
- The tutorial binds the tenant into a per-organization service instance: "One instance per organization, built with its id: no caller can pass another one" (durable providers with a `ContextIdStrategy`). It writes audit entries "in the same transaction as the change" and sets out to "Prove the tenant boundary and the last-owner rule in tests against PostgreSQL." [NestJS tutorial](https://docs.nestjs.com/tutorials/multi-tenant-saas)
- Its production checklist adds RLS as defence in depth: "Consider row-level security as a second line of defense. PostgreSQL can refuse rows of other tenants even to a query that forgot its `WHERE` clause, with a policy on `org_id` that reads a setting your code sets per transaction (`set_config('app.org_id', ..., true)`). Superusers bypass it, and so does the owner of a table unless the table forces it, so the application then connects as a role of its own." [NestJS tutorial](https://docs.nestjs.com/tutorials/multi-tenant-saas)

### Inferences

- These libraries split the work the same way: get an identifier (strategy, elevator, subdomain lookup), turn it into a tenant object (store, tenant table), carry it (a context), then apply it (a filter, a route, or a setting). go-tenancy has the first and third and applies it inside the database. It has no store because `TenantID` is "an opaque string".
- Two enforcement layers appear. One is a filter added by the ORM or library: acts_as_tenant, Finbuckle on EF Core, django-multitenant, Hibernate `@TenantId`, the saas adapters, Ent privacy rules. The other is a per-tenant connection or schema: apartment, django-tenants, gorm-multitenancy, Finbuckle's connection strings, Hibernate's connection provider, Spring's routing DataSource. Row-level security appears only as something the application wires up itself (the acts_as_tenant hook, the Prisma example, the NestJS checklist).
- The libraries that filter in the ORM each document what the filter misses, and the lists are long enough to need README warnings. acts_as_tenant lists five unscoped paths plus `upsert_all`; Finbuckle notes `IgnoreQueryFilters` and `Include`; ZenStack notes relation filters for Prisma.
- The default when no tenant is set differs sharply. go-tenancy, django-tenants and saas fail. django-multitenant runs unscoped. acts_as_tenant scopes only when a tenant is set, and `require_tenant` is off by default. Spring's routing DataSource falls back leniently by default. common-fate panics only if its context value is missing.
- Central access is handled three ways: a block (`without_tenant`, `with_tenant`), a context or instance mode (saas `WithHost`, Finbuckle contexts created for a tenant, Hibernate `isRoot`, Prisma `forCompany`), or a flag (the Prisma example's `app.bypass_rls`). go-tenancy's `Central` is the instance-mode kind. Its README rules out the flag kind.
- Write-side protection is library code in the ORM-level libraries (acts_as_tenant validation, Finbuckle `TenantMismatchMode`). In go-tenancy the README's policy carries `WITH CHECK`, so PostgreSQL does that job.
- **Recommendation:** no recurring extension point is missing from go-tenancy. Do not add a tenant store; it does not fit an opaque `TenantID`.

### Gaps

- django-simple-multitenant was not retrieved (its README returned 404 on two paths). Only django-multitenant's credit line for it was seen.
- Finbuckle: the Strategies, Stores, Options, Authentication and Identity pages were not read. Stars and NuGet download counts were not checked.
- django-tenants: version, release date and maintenance status were not checked. The install, test and file-handling pages were not read.
- Java: the Hibernate user guide's multi-tenancy chapter was not read, so the list of strategies and what `@TenantId` does to queries is not confirmed. Quarkus, Micronaut, Grails and EclipseLink were not examined.
- TypeScript: the earlier Prisma multi-tenancy guide (pre-ORM 8) and prisma/prisma#5128 were not retrieved. npm search was not run. Built-in support in Drizzle, MikroORM and TypeORM was not checked.
- The AWS whitepaper "SaaS Tenant Isolation Strategies" is a PDF and was not parsed; only search-result snippets were seen.
- The Microsoft "Tenancy Models" page and the Crunchy Data comparison were seen as search-result snippets only.

## Which features recur, which are rare, and which are left to the application

### Takeaway

Seven capabilities recur in most of the libraries and patterns examined (twelve columns in the matrix below): request resolvers, an interface for your own, a request-scoped context, middleware, a non-HTTP entry point, an explicit central path, and test support. Two more are less settled. Failing without a tenant is the default in go-tenancy, django-tenants and the two 2026 Go libraries, but opt-in or absent elsewhere. A membership check separate from resolution is a library feature only in go-tenancy and those two Go libraries; the NestJS tutorial builds its own guard. go-tenancy's README covers all nine. Everything else is tied to schema-per-tenant, ORM-specific, or present in one or two libraries.

### Cited Findings

Sources for the tables are the per-library bullets in the two sections above. The one not yet cited there is Ent's privacy layer, documented in the [Atlas blog](https://atlasgo.io/blog/2025/05/26/gophercon-scalable-multi-tenant-apps-in-go).

#### Recurring: candidates for a core

Legend: Y = provided. P = partial, optional or off by default. N = not provided. ? = not determined from the pages read.

| Capability | go-tenancy | common-fate | gorm-mt | go-multitenant | saas | Finbuckle | django-tenants | django-multitenant | acts_as_tenant | apartment | Hibernate / Spring | Prisma example / NestJS |
|---|---|---|---|---|---|---|---|---|---|---|---|---|
| Built-in request resolvers | Y | N | Y | Y | Y | Y | Y | N | Y | Y | N | N |
| Interface for your own resolver | Y | Y | Y | P | Y | Y | ? | none | Y | Y | Y | Y |
| Request-scoped tenant context | Y | Y | Y | Y | Y | Y | Y | Y | Y | Y | P | Y |
| Middleware included | Y | Y | Y | Y | Y | Y | Y | N | P | Y | N | N |
| Non-HTTP or per-tenant entry point | Y | Y | P | Y | Y | Y | Y | Y | Y | Y | P | Y / N |
| Explicit central access | Y | N | Y | Y | Y | Y | Y | N | Y | Y | P | Y / N |
| Fails without a tenant by default | Y | N | ? | Y | Y | P | Y | N | P | ? | P / N | ? / Y |
| Membership check separate from resolution | Y | N | N | Y | Y | ? | N | N | N | N | N | N / Y |
| Test support | Y | P | ? | Y | Y | Y | P | N | Y | ? | N | N / Y |

- "gorm-mt" is bartventer/gorm-multitenancy. In the last two columns the first value is Hibernate or the Prisma example and the second is Spring or NestJS.
- Row notes, where a cell needs one:
  - common-fate "Interface for your own resolver" is a plain function passed to its middleware; it ships no resolver.
  - go-multitenant resolution is an enum in config; the pluggable part is `ValidateSubdomain`.
  - django-multitenant ships no middleware; its README shows one to write.
  - acts_as_tenant sets the tenant with a controller macro (`set_current_tenant_by_subdomain`), not Rack middleware.
  - Finbuckle "fails without a tenant" is P because `IsResolved` and the mismatch modes are opt-in checks rather than a refusal to run.
  - Hibernate is P on context and central access because the application holds the tenant and supplies it through `CurrentTenantIdentifierResolver`; `isRoot` is its central marker. Spring is P on context (a thread-bound lookup key) and N on failing, because lenient fallback is the default.

#### Optional: tied to a model, an ORM, or one or two libraries

| Feature | Where it appears | go-tenancy (per README) |
|---|---|---|
| Tenant store or registry | Finbuckle stores; django-tenants tenant and domain tables; apartment; gorm-mt `Tenant` model; go-multitenant `tenants` table; saas `core/store`; acts_as_tenant tenant lookup | Absent; `TenantID` is an opaque string |
| Tenant lifecycle (create, drop, suspend) | gorm-mt, go-multitenant, django-tenants, apartment, saas, Finbuckle store methods | Absent |
| Migrations across tenants | gorm-mt, go-multitenant, django-tenants, apartment | Absent, deliberate |
| ORM filter or adapter | acts_as_tenant, Finbuckle on EF Core, django-multitenant, Hibernate `@TenantId`, saas, gorm-mt scopes, Ent privacy rules | Absent, deliberate; `Tx` satisfies sqlc's `DBTX` |
| Framework adapters as separate modules | gorm-mt (Echo, Gin, Iris, net/http); go-multitenant (Gin); saas (Gin, Echo, Fiber, Kratos, gRPC) | net/http only |
| Wire propagation (gRPC, message queues) | saas only | Absent |
| Logging fields | django-tenants `TenantContextFilter`; go-multitenant `LogAccess`; saas `obs`; NestJS Observe | Absent; `FromContext` only |
| Write-side mismatch modes | Finbuckle `TenantMismatchMode`; acts_as_tenant validation | PostgreSQL `WITH CHECK` |
| Key and index helpers | Finbuckle `AdjustKey` and `AdjustIndexes`; saas `migration` | README advice |
| Check of the database's isolation setup | common-fate `tenancycheck`; go-tenancy `Verify` | Present |
| Plans, quotas, limits, features | go-multitenant (optional `limits`), saas | Absent |
| Lifecycle hooks or signals | apartment, django-tenants, go-multitenant, saas, acts_as_tenant `tenant_change_hook` | Absent |
| Per-tenant options and authentication | Finbuckle only | Absent |
| Bypass flag | Prisma example `app.bypass_rls`; go-multitenant `InsecureSkipMembership`; Finbuckle `IgnoreQueryFilters`; acts_as_tenant `without_tenant` | Absent, deliberate |

- How the Go libraries that grew keep a small core: gorm-multitenancy installs "the core package" plus separate driver and middleware modules; go-multitenant's "core package multitenant knows nothing about plans or limits" after v0.8 and its Gin adapter is "a separate module so the core does not depend on Gin"; saas keeps "framework, ORM, Redis, OIDC, OpenTelemetry, or provider-SDK dependencies" out of its root module. [gorm-mt README](https://github.com/bartventer/gorm-multitenancy); [go-multitenant](https://pkg.go.dev/github.com/alexalmadav/go-multitenant); [saas](https://pkg.go.dev/github.com/darkinno-tech/saas)
- Finbuckle ships data isolation as its own package: "Start by adding the Finbuckle.MultiTenant.EntityFrameworkCore package". [EF Core](https://www.finbuckle.com/MultiTenant/Docs/v10.2.0/EFCore)

#### Left to the application in every library examined

- Authentication. go-multitenant: "This library authenticates nobody." saas: "application sessions, account screens, Magic Link delivery, SAML validation, MFA, and WebAuthn remain application or IdP responsibilities." [go-multitenant](https://pkg.go.dev/github.com/alexalmadav/go-multitenant); [saas](https://pkg.go.dev/github.com/darkinno-tech/saas)
- Membership storage. go-multitenant: "The library owns no membership table". The NestJS tutorial builds its own `memberships` table. [go-multitenant](https://pkg.go.dev/github.com/alexalmadav/go-multitenant); [NestJS tutorial](https://docs.nestjs.com/tutorials/multi-tenant-saas)
- Job and queue plumbing in the Go libraries. saas: "The adapters transport metadata only. They do not ... publish or consume messages; acknowledge messages; apply retry or dead-letter policy; or validate that a tenant exists and is active." [saas](https://pkg.go.dev/github.com/darkinno-tech/saas)
- The isolation rules themselves in the libraries that filter in the ORM: each model must be marked or must inherit (`acts_as_tenant(:account)`, `[MultiTenant]` or `IsMultiTenant()`, `TenantModel`, `@TenantId`), and anything unmarked is shared. [acts_as_tenant](https://github.com/ErwinM/acts_as_tenant); [EF Core](https://www.finbuckle.com/MultiTenant/Docs/v10.2.0/EFCore); [django-multitenant](https://pypi.org/project/django-multitenant/); [TenantId javadoc](https://docs.jboss.org/hibernate/orm/6.6/javadocs/org/hibernate/annotations/TenantId.html)

### Inferences

- The recurring set is small and is about getting the tenant to the data layer safely. It is the same set the go-tenancy README already covers.
- Tenant stores, lifecycle and migrations recur only in schema-per-tenant and database-per-tenant libraries. They are costs of those models, not features of multi-tenancy libraries as such.
- Among maintained libraries, enforcement inside the database is unique to go-tenancy in this set. common-fate and the Prisma example share the mechanism, but one has been idle since 2022 and the other is "not intended to be used in production environments". Two go-tenancy features therefore have only one precedent each: the startup check (common-fate's narrower `tenancycheck`) and the compiler-enforced tenant-bound handle (common-fate's `TTx`). Other libraries reach the same goal with weaker means: Finbuckle binds the tenant when the context is created, the NestJS tutorial builds one service instance per tenant, the Prisma example returns a client from `forCompany`.
- Strictness is being chosen by the newer libraries. go-multitenant v0.9 (released 2026-09-28) "adds a membership check" as a decision `New` refuses to skip, and the NestJS tutorial answers 404 to non-members. acts_as_tenant ships `require_tenant` (off by default) beside its list of unscoped paths. go-tenancy started with `ErrNoTenant`, the uniform 404 and `Validating`.
- Three optional items appear in the newer Go libraries and not in go-tenancy: framework adapters as separate modules (gorm-multitenancy, go-multitenant, saas), logging fields (go-multitenant, saas), and wire propagation (saas only). None of them touches isolation.
- **Recommendation:** keep the core as it is. Of the three optional items, a logging helper is the cheapest to justify (four other libraries ship one), and only as an example or a tiny wrapper over `FromContext`. Treat framework adapters and queue carriers as application code until a real need appears, as the README already says.
- **Recommendation:** do not add a bypass flag. It exists only as an opt-out in libraries that filter in the ORM, and in the Prisma example it widens the policy with an `OR`.

### Gaps

- Cells marked "?" (gorm-mt failure behaviour, django-tenants custom resolver, apartment failure behaviour and tests) need the pages listed under the ecosystems Gaps.
- The matrix compares documented behaviour, not measured behaviour. No library other than go-tenancy was run.
- Adoption for the non-Go libraries was checked only for acts_as_tenant and apartment (RubyGems) and django-multitenant (PyPI release date).

## How do these libraries handle tenant context across goroutines, threads, async calls, background jobs and logs?

### Takeaway

Every ecosystem carries the tenant in an implicit request-scoped holder that the framework resets at the end of the request. Background jobs are the weak point everywhere: the tenant has to be captured and restored explicitly, and several libraries document places where that does not happen automatically. Logging support is optional in the four libraries that have it and absent from go-tenancy.

### Cited Findings

#### Go

- go-tenancy: "Tenant identity travels in the context.Context of the request: Middleware resolves it, WithTenant and FromContext move it, and Tx turns it into a transaction the database itself scopes." Background work sets it by hand: `ctx := tenancy.WithTenant(ctx, tenancy.TenantID(job.TenantID))`. `ForEachTenant` gives each tenant its own transaction. [tenancy.go](/Users/anthonyprotano/Projects/go-tenancy/tenancy.go); [README](/Users/anthonyprotano/Projects/go-tenancy/README.md)
- common-fate stores the tenant ID and a `*Pool` as context values; `GetID` and `FromContext` panic when they are absent. Its middleware puts both into the request context and closes the pool in a `defer`. [tenancy.go](https://github.com/common-fate/tenancy/blob/main/tenancy.go); [tenancy_middleware.go](https://github.com/common-fate/tenancy/blob/main/middleware/tenancy_middleware.go)
- saas: `core/context` provides "tenant, deployment-unit, and host context; detach and switch", and `tests/concurrency` holds "tenant context concurrency tests". `rpc` "propagates tenant metadata through framework-neutral carriers" (`rpc.InjectTenant`, `rpc.ExtractTenant`), with adapters for NATS, RabbitMQ and Kafka headers and optional gRPC interceptors. "The adapters transport metadata only." [pkg.go.dev](https://pkg.go.dev/github.com/darkinno-tech/saas)
- go-multitenant: the Gin adapter "bridges it onto the request context automatically"; authentication is expected to call `tenant.WithPrincipal` on the request context. [pkg.go.dev](https://pkg.go.dev/github.com/alexalmadav/go-multitenant)
- In Go a context value does not follow a goroutine started without the parent context. Stated from general knowledge; the Go blog post on Context was not fetched today. [Go blog](https://go.dev/blog/context) (unverified today)

#### .NET

- The context "can be accessed through `IMultiTenantContextAccessor` from dependency injection" or `HttpContext.GetMultiTenantContext<TTenantInfo>()`. It is init-only: "the current tenant of a request is changed only by assigning a new context". Work outside a request takes the tenant explicitly, through `MultiTenantDbContext.Create<TContext, TTenantInfo>(tenantInfo, ...)`. [Core Concepts](https://www.finbuckle.com/MultiTenant/Docs/v10.2.0/CoreConcepts); [EF Core](https://www.finbuckle.com/MultiTenant/Docs/v10.2.0/EFCore)
- How the accessor stores the context between asynchronous calls is not stated on the pages read.

#### Java

- Hibernate asks a callback each time. `CurrentTenantIdentifierResolver` is "responsible for resolving the current tenant identifier", and `validateExistingCurrentSessions()` exists to check that an already open current session belongs to the same tenant. [Javadoc](https://docs.jboss.org/hibernate/orm/6.6/javadocs/org/hibernate/context/spi/CurrentTenantIdentifierResolver.html)
- Spring: the routing lookup key "is usually (but not necessarily) determined through some thread-bound transaction context". [Javadoc](https://docs.spring.io/spring-framework/docs/current/javadoc-api/org/springframework/jdbc/datasource/lookup/AbstractRoutingDataSource.html)
- AWS's sample reads the tenant inside `getConnection()`: `sql.execute("SET app.current_tenant = '" + TenantContext.getTenant() + "'")`. [AWS blog](https://aws.amazon.com/blogs/database/multi-tenant-data-isolation-with-postgresql-row-level-security/)

#### Python

- django-tenants sets the search path per request. Outside requests, `schema_context` and `tenant_context` scope a block and then restore the path. Celery support is a third-party package. [Using](https://django-tenants.readthedocs.io/en/latest/use.html)
- django-multitenant is set with `set_current_tenant(...)` from the application's own middleware. Where it stores the tenant is not stated on the PyPI page. [PyPI](https://pypi.org/project/django-multitenant/)

#### Ruby

- Holder: "The tenant is stored in `ActiveSupport::CurrentAttributes`, which is isolated per thread. On servers that run requests in fibers, such as Falcon, set `config.active_support.isolation_level = :fiber`". The change hook fires "with `nil` when Rails resets it at the end of a request or job". [acts_as_tenant README](https://github.com/ErwinM/acts_as_tenant)
- ActiveJob: acts_as_tenant "will automatically save the current tenant in ActiveJob arguments and set it when the job runs". [README](https://github.com/ErwinM/acts_as_tenant)
- Sidekiq: "The tenant is set while the job runs, but not in `sidekiq_retries_exhausted` or death handlers, because Sidekiq calls them outside the middleware." [README](https://github.com/ErwinM/acts_as_tenant)
- ActionCable: "Setting the tenant in a channel's `before_subscribe` won't work, because Rails resets `current_tenant` after the subscription is created and before each channel action runs." Blocks passed to `stream_from` "also run outside of commands". [README](https://github.com/ErwinM/acts_as_tenant)
- apartment: the elevator switches back to the public tenant after the request and "any time an error is raised", so middleware order matters. [README](https://github.com/influitive/apartment)

#### TypeScript and Node.js

- "`AsyncLocalStorage` is a Node.js API ... that provides an alternative way of propagating local state through the application without explicitly passing it as a function parameter. It's similar to thread-local storage in other languages." "All code invoked within the wrapped call gets access to the same `store`, which is unique to each call chain." [NestJS recipe](https://docs.nestjs.com/recipes/async-local-storage)
- Coverage: a hand-rolled middleware-based store "only covers HTTP". The Observe SDK's store "exists wherever the SDK traces an operation: HTTP and GraphQL requests, gRPC and `@nestjs/microservices` messages, and background work such as BullMQ consumers and cron runs." [NestJS recipe](https://docs.nestjs.com/recipes/async-local-storage)
- Warning and testing: the technique "inherently obscures the code flow (by creating implicit context)"; in tests, wrap the call in `cls.runWith({ userId: expectedUserId }, () => service.getCatForUser())`. [NestJS recipe](https://docs.nestjs.com/recipes/async-local-storage)

#### Logs

- django-tenants: the optional `TenantContextFilter` adds `schema_name` and `domain_url` to log records. [Using](https://django-tenants.readthedocs.io/en/latest/use.html)
- go-multitenant: `LogAccess` middleware; the sample record has `tenant_id`, `subdomain`, `user_id`, `method` and `path`. [pkg.go.dev](https://pkg.go.dev/github.com/alexalmadav/go-multitenant)
- saas: `obs` provides "tenant observability fields, redaction helpers, and `slog` helpers". [pkg.go.dev](https://pkg.go.dev/github.com/darkinno-tech/saas)
- NestJS Observe: "The store also holds the current trace ID, so it doubles as the correlation key for logs and downstream services." [NestJS recipe](https://docs.nestjs.com/recipes/async-local-storage)
- No logging feature was found for common-fate, gorm-multitenancy, Finbuckle, django-multitenant, acts_as_tenant, apartment, Hibernate, Spring or the Prisma example, in the pages read.

### Inferences

- Two failure modes recur, and both are state outliving its unit.
  - Database-side state outliving the request. acts_as_tenant: "the setting stays on the database connection and the next request using it runs as the previous tenant". AWS: "Using session variables may be incompatible with server-side connection pooling such as `pgBouncer`". apartment resets after the request, so later middleware runs as the public tenant.
  - Request-scoped state not reaching a new execution unit. acts_as_tenant's Sidekiq death handlers and ActionCable callbacks; a hand-rolled NestJS store that "only covers HTTP".
- Every library answers the second failure mode with an explicit block or wrapper: `with_tenant`, `schema_context`, `cls.runWith`, `MultiTenantDbContext.Create`, and in go-tenancy `WithTenant` and `ForEachTenant`.
- go-tenancy answers the first failure mode differently from all of them: the scope is the transaction, which cannot outlive the callback. That is an inference from the README's design, not something tested in this research.
- go-tenancy has no ambient holder to forget to reset, and none to rely on. A goroutine started with `context.Background()` has no tenant, so `Tx` returns `ErrNoTenant`. That is the same protection `require_tenant` and `validateExistingCurrentSessions` give when switched on.
- Hibernate's `validateExistingCurrentSessions` and acts_as_tenant's ActionCable note describe a mid-request tenant change under an open unit of work. go-tenancy reads the tenant once, when `Tx` starts. The README notes the flip side: membership "is not re-checked before `Tx` runs".
- **Recommendation:** answer the propagation question in the README rather than in code. Show `tenancy.WithTenant` passed into a goroutine, and `tenancy.FromContext` read in middleware to add the tenant to the logger. A small `slog` example is enough; four other libraries ship log fields, none does more than that.

### Gaps

- How Finbuckle's `IMultiTenantContextAccessor` and django-multitenant's `set_current_tenant` store the tenant between asynchronous calls is not stated in the pages read.
- The Go blog post on Context was not fetched.
- No library's goroutine or thread handling was examined at code level, apart from what saas's package list says.

## Architecture guides: the trade-offs they give for shared schema with a tenant column

### Takeaway

The canonical guides agree on the shared model: lowest cost, simplest operations, highest tenant count, paid for with weaker isolation, noisy neighbours and harder per-tenant operations. They differ on the remedy for isolation. Microsoft's storage guide names the propagation of tenant identity into the data store with each query as the reason "many multitenant solutions don't use row-level security".

### Cited Findings

#### Guides located

- Microsoft Azure Architecture Center, "Architectural Approaches for Storage and Data in Multitenant Solutions" (ms.date 2026-08-21, updated 2026-11-19). [Page](https://learn.microsoft.com/en-us/azure/architecture/guide/multitenant/approaches/storage-data)
- Microsoft Learn, "Multitenant SaaS Patterns - Azure SQL Database" (ms.date 2025-08-21, updated 2026-08-27). django-tenants cites this article as "Microsoft's excellent article on Multi-Tenant Data Architecture". [Page](https://learn.microsoft.com/en-us/azure/azure-sql/database/saas-tenancy-app-design-patterns); [django-tenants](https://django-tenants.readthedocs.io/en/latest/)
- Microsoft Learn, "Tenancy Models for a Multitenant Solution" (search-result snippet only). Snippet: "When multiple tenants share a single deployment ... you typically rely on your application code and a tenant identifier that's in a database to keep each tenant's data separate." [Page](https://learn.microsoft.com/en-us/azure/architecture/guide/multitenant/considerations/tenancy-models) (snippet only)
- AWS Database Blog, "Multi-tenant data isolation with PostgreSQL Row Level Security", 2020-05-18. [Post](https://aws.amazon.com/blogs/database/multi-tenant-data-isolation-with-postgresql-row-level-security/)
- AWS Well-Architected SaaS Lens, "Tenant isolation". Only the introduction was returned by the fetch. [Page](https://docs.aws.amazon.com/wellarchitected/latest/saas-lens/tenant-isolation.html)
- AWS whitepaper "SaaS Tenant Isolation Strategies" (PDF, not parsed; search-result snippet only). [PDF](https://d1.awsstatic.com/whitepapers/saas-tenant-isolation-strategies.pdf)
- Atlas guide "Multi-Tenant Database Architecture: Database per Tenant" (undated) and Atlas blog of 2025-05-26. [Guide](https://atlasgo.io/guides/database-per-tenant/intro); [Blog](https://atlasgo.io/blog/2025/05/26/gophercon-scalable-multi-tenant-apps-in-go)
- Prisma "Multiple databases" guide (last modified 2026-11-23). [Guide](https://www.prisma.io/docs/guides/multi-tenancy)
- ZenStack, "Multi-Tenancy Implementation Approaches With Prisma and ZenStack", 2023-03-18. [Post](https://zenstack.dev/blog/multi-tenant)
- Crunchy Data, "Designing Your Postgres Database for Multi-tenancy" (search-result snippet only). [Post](https://www.crunchydata.com/blog/designing-your-postgres-database-for-multi-tenancy) (snippet only)

#### Vocabulary

- AWS names three partitioning models: "Silo: A separate database instance per tenant provides the most separation at the expense of both higher infrastructure costs and a more complicated tenant setup"; "Bridge: ... share the same database instance but use a different schema for each tenant. The model can have cost savings due to resource sharing, but the maintenance and tenant setup can be quite complicated"; "Pool: ... both a shared database instance and namespace. In this design, all tenant data sits side-by-side, but each table or view contains a partitioning key (usually the tenant identifier), which you use to filter the data." [AWS blog](https://aws.amazon.com/blogs/database/multi-tenant-data-isolation-with-postgresql-row-level-security/)
- django-tenants names the same three as "Isolated Approach", "Semi Isolated Approach" and "Shared Approach". [django-tenants](https://django-tenants.readthedocs.io/en/latest/)

#### Trade-offs stated for the shared model

- Cost: "This approach provides the highest density of tenants to infrastructure, so it tends to come at the lowest financial cost of any approach. It also often reduces the management overhead because there's a single database or resource to manage, back up, and secure." [Microsoft storage guide](https://learn.microsoft.com/en-us/azure/architecture/guide/multitenant/approaches/storage-data)
- Cost and scale, Azure SQL: "In general, multitenant databases have the lowest per-tenant cost ... potentially millions of tenants could be stored in a single database." Its comparison table gives sharded multitenant databases "Unlimited (1-1,000,000s)" scale and "Low" tenant isolation, against "High (1-100,000 s)" and "High" for database-per-tenant. [Azure SQL page](https://learn.microsoft.com/en-us/azure/azure-sql/database/saas-tenancy-app-design-patterns)
- Scale rules of thumb, Crunchy Data (snippet): database per customer fits "10s of tenants", database per schema "100s of tenants", "Tenant discriminator: millions of tenants", whose listed con is "Lack of tenant isolation". [Crunchy Data](https://www.crunchydata.com/blog/designing-your-postgres-database-for-multi-tenancy) (snippet only)
- Change and rollback: a schema change runs "Once, for all tenants" under shared schema, against "Once per tenant schema" or "Once per tenant database"; "In a shared database architecture, rolling back a schema change is a single operation." [Atlas guide](https://atlasgo.io/guides/database-per-tenant/intro)
- Isolation: "A multitenant database necessarily sacrifices tenant isolation. The data of multiple tenants is stored together in one database. During development, ensure that queries never expose data from more than one tenant. SQL Database supports row-level security, which can enforce that data returned from a query be scoped to a single tenant." [Azure SQL page](https://learn.microsoft.com/en-us/azure/azure-sql/database/saas-tenancy-app-design-patterns)
- Isolation, AWS: the pool model "saves the most on operational costs and reduces your infrastructure code and maintenance overhead. However, this model can be more difficult to enforce your data access policies, and is commonly implemented by hoping the correct `WHERE` clause is implemented in every SQL statement." [AWS blog](https://aws.amazon.com/blogs/database/multi-tenant-data-isolation-with-postgresql-row-level-security/)
- Stakes: crossing the isolation boundary "would represent a significant and potentially unrecoverable event for a SaaS business", and "the strategies and approaches to achieving this isolation are not universal". [SaaS Lens](https://docs.aws.amazon.com/wellarchitected/latest/saas-lens/tenant-isolation.html)
- Performance isolation: the multitenant database "carries an increased risk of encountering noisy neighbors". [Azure SQL page](https://learn.microsoft.com/en-us/azure/azure-sql/database/saas-tenancy-app-design-patterns)
- Per-tenant operations: "In a shared database, restoring a single tenant might require you to restore the database to a separate resource and selectively recover that tenant's data." [Microsoft storage guide](https://learn.microsoft.com/en-us/azure/architecture/guide/multitenant/approaches/storage-data)
- Customisation: "When you work with a relational database or another scenario where the schema of the data is important, then tenant-level schema customization is difficult." [Microsoft storage guide](https://learn.microsoft.com/en-us/azure/architecture/guide/multitenant/approaches/storage-data)
- Switching cost: "Switching to a different model later is sometimes costly." [Azure SQL page](https://learn.microsoft.com/en-us/azure/azure-sql/database/saas-tenancy-app-design-patterns)
- When it fits: shared schema "Fits when: Many small tenants share one data model, and cross-tenant queries are common". [Atlas guide](https://atlasgo.io/guides/database-per-tenant/intro)
- Selection criteria: scalability, tenant isolation (data and performance), per-tenant cost, development complexity, operational complexity, customizability. [Azure SQL page](https://learn.microsoft.com/en-us/azure/azure-sql/database/saas-tenancy-app-design-patterns)

### Inferences

- The guides' objection to the shared model is a single thing: isolation depends on the application remembering the filter. The other disadvantages they list (noisy neighbours, per-tenant restore, customisation) are unaffected by how the filter is enforced.
- The same guides name the remedy (row-level security) and then the cost of the remedy. Microsoft's storage guide: "When you use row-level security, you need to ensure that the user's identity and tenant identity are propagated through the application and into the data store with each query. This approach can be complex to design, implement, test, and maintain. Many multitenant solutions don't use row-level security because of those complexities." [Microsoft storage guide](https://learn.microsoft.com/en-us/azure/architecture/guide/multitenant/approaches/storage-data)
- That sentence describes a library-sized problem, and it is the strongest external argument found for go-tenancy's scope.
- "With each query" is what go-tenancy does once per transaction. The README's performance section measures that price as two round trips per unit of work.
- Prisma's current documentation treats multi-tenancy as database-per-tenant ("a good fit for multi-tenant apps"), and its discussion of schema-per-tenant says that is not implemented. Prisma therefore offers no first-party path to the shared model except client extensions. [Prisma guide](https://www.prisma.io/docs/guides/multi-tenancy); [Discussion 20920](https://github.com/prisma/prisma-orm/discussions/20920) (snippet only)
- **Recommendation:** quote the two Microsoft pages in the README's design notes as the external statement of the problem the package solves.

### Gaps

- The AWS whitepaper and the Microsoft "Tenancy Models" page were seen as search-result snippets only.
- The SaaS Lens page returned only its introduction; its isolation models were not read.
- The Citus and Crunchy Data guidance that django-multitenant cites was not fetched beyond a snippet.
- Prisma's earlier multi-tenancy guide, named in the brief, could not be retrieved.

## What these libraries and guides say about the shared-schema model with row-level security

### Takeaway

No library examined implements RLS as its mechanism. The sources that recommend it (AWS, Microsoft, Prisma's example, NestJS's tutorial) describe the same pattern go-tenancy uses: a non-owner role, `ENABLE` plus `FORCE`, a policy on a `current_setting` value, and a transaction-local setting. They also agree on its costs: it fails silently, superusers and owners bypass it, it does nothing for noisy neighbours, and inside an ORM it forces a transaction around every query.

### Cited Findings

- Who recommends it. Microsoft, Azure SQL: "SQL Database supports row-level security, which can enforce that data returned from a query be scoped to a single tenant." Microsoft, storage guide: "Row-level security can provide security isolation for specific tenants' data in a shared multitenant database." [Azure SQL page](https://learn.microsoft.com/en-us/azure/azure-sql/database/saas-tenancy-app-design-patterns); [Microsoft storage guide](https://learn.microsoft.com/en-us/azure/architecture/guide/multitenant/approaches/storage-data)
- Who recommends it, continued. AWS: "By taking advantage of PostgreSQL's row level security feature, you can create SaaS applications that use a pool model to share database resources and also reduce the risk and overhead of enforcing your isolation polices. RLS lets you move the isolation enforcement to a centralized place in the PostgreSQL backend". Atlas lists performance, security ("even if you have other clients that access the database directly, they will still respect the tenancy logic") and simplicity. NestJS calls it "a second line of defense". [AWS blog](https://aws.amazon.com/blogs/database/multi-tenant-data-isolation-with-postgresql-row-level-security/); [Atlas blog](https://atlasgo.io/blog/2025/05/26/gophercon-scalable-multi-tenant-apps-in-go); [NestJS tutorial](https://docs.nestjs.com/tutorials/multi-tenant-saas)
- Microsoft's stated cost: "Many multitenant solutions don't use row-level security because of those complexities", the complexities being the propagation of "the user's identity and tenant identity ... into the data store with each query". [Microsoft storage guide](https://learn.microsoft.com/en-us/azure/architecture/guide/multitenant/approaches/storage-data)
- Who leaves it out. Finbuckle, django-multitenant, acts_as_tenant, Hibernate (`@TenantId`), the saas adapters and Ent's privacy rules filter in the ORM; apartment, django-tenants and gorm-multitenancy switch schema. None of their pages read offers RLS as a feature. [EF Core](https://www.finbuckle.com/MultiTenant/Docs/v10.2.0/EFCore); [django-multitenant](https://pypi.org/project/django-multitenant/); [acts_as_tenant](https://github.com/ErwinM/acts_as_tenant); [TenantId javadoc](https://docs.jboss.org/hibernate/orm/6.6/javadocs/org/hibernate/annotations/TenantId.html); [Atlas blog](https://atlasgo.io/blog/2025/05/26/gophercon-scalable-multi-tenant-apps-in-go)
- The one hook: acts_as_tenant's `config.tenant_change_hook` is offered "to use Postgres row-level security", and its warning is "Always handle `nil`, otherwise the setting stays on the database connection and the next request using it runs as the previous tenant." [acts_as_tenant](https://github.com/ErwinM/acts_as_tenant)
- Prisma's state, per ZenStack in 2023: "Prisma hasn't officially supported it, but you can find the solution and caveat from the below issue [prisma/prisma#5128]. TLDR, it's not easy to make it right." [ZenStack](https://zenstack.dev/blog/multi-tenant)
- Bypass conditions. AWS: "PostgreSQL super users and any role created with the `BYPASSRLS` attribute aren't subject to table policies. Also, by default, the table owner bypasses RLS policies unless the table is altered with `FORCE ROW LEVEL SECURITY`", and "you should have your application connect to the database as a user other than the owner of the database objects". The Prisma example and the NestJS checklist repeat both points. [AWS blog](https://aws.amazon.com/blogs/database/multi-tenant-data-isolation-with-postgresql-row-level-security/); [Prisma example](https://github.com/prisma/prisma-client-extensions/tree/main/row-level-security); [NestJS tutorial](https://docs.nestjs.com/tutorials/multi-tenant-saas)
- Silent behaviour. AWS: "There is no error or messaging from the enforcement of the security policy for `SELECT` statements. Rows that don't match the policy's `USING` statement simply do not exist in the result set"; `UPDATE` and `DELETE` return 0; "`INSERT` statements that fail a security policy return an error." [AWS blog](https://aws.amazon.com/blogs/database/multi-tenant-data-isolation-with-postgresql-row-level-security/)
- Default deny: "Enabling Row Level Security on a table creates a default-deny policy". [Prisma example](https://github.com/prisma/prisma-client-extensions/tree/main/row-level-security)
- `WITH CHECK`: "If you use different policies for `SELECT` versus modifications, you must include the `WITH CHECK` clause in your policy definition." [AWS blog](https://aws.amazon.com/blogs/database/multi-tenant-data-isolation-with-postgresql-row-level-security/)
- Testing burden: "Be sure to thoroughly test functions, procedures, views and complex nested queries to make sure there are no unintended restrictions or permissions due to your policy definitions." [AWS blog](https://aws.amazon.com/blogs/database/multi-tenant-data-isolation-with-postgresql-row-level-security/)

#### Three ways the sources get the tenant to the policy

The grouping is mine; each item is quoted from its source.

- A database role per tenant. AWS's first policy is `tenant_id::TEXT = current_user`, and it warns: "you need to create a PostgreSQL role for every tenant. This isn't easy to maintain and doesn't scale well." [AWS blog](https://aws.amazon.com/blogs/database/multi-tenant-data-isolation-with-postgresql-row-level-security/)
- A session setting. AWS's "Alternative approach" reads `current_setting('app.current_tenant')`, is set "when you create the database connection or retrieve an existing one from your application connection pool", and comes with "Using session variables may be incompatible with server-side connection pooling such as `pgBouncer`." acts_as_tenant's hook runs `SET rls.account_id = ?` and `RESET rls.account_id`. [AWS blog](https://aws.amazon.com/blogs/database/multi-tenant-data-isolation-with-postgresql-row-level-security/); [acts_as_tenant](https://github.com/ErwinM/acts_as_tenant)
- A transaction-local setting. Prisma example: "Start a transaction. Set the runtime parameter as a `LOCAL` setting, which lasts only until the end of the current transaction ... Run all queries for the duration of the request inside this transaction", which "allows the application to use a shared connection pool". NestJS: "a setting your code sets per transaction (`set_config('app.org_id', ..., true)`)". [Prisma example](https://github.com/prisma/prisma-client-extensions/tree/main/row-level-security); [NestJS tutorial](https://docs.nestjs.com/tutorials/multi-tenant-saas)
- The same discipline outside RLS: go-multitenant scopes each statement with `SET LOCAL search_path` in its own transaction and runs "the full integration suite through PgBouncer in transaction mode". [go-multitenant](https://pkg.go.dev/github.com/alexalmadav/go-multitenant)

#### Costs the sources attach to RLS

- Inside an ORM. The Prisma example "wraps every query in a new batch transaction", so "explicitly running transactions with `companyPrisma.$transaction()` may not work as intended", and it is "not intended to be used in production environments". [Prisma example](https://github.com/prisma/prisma-client-extensions/tree/main/row-level-security)
- Schema management. Atlas: "You need to ensure that the RLS policies are applied to all relevant tables". common-fate's `tenancycheck` reads only the `rowsecurity` column of `pg_tables`. [Atlas blog](https://atlasgo.io/blog/2025/05/26/gophercon-scalable-multi-tenant-apps-in-go); [tenancycheck/main.go](https://github.com/common-fate/tenancy/blob/main/tenancycheck/main.go)
- No performance isolation. "Similar to the Ent privacy rules approach, RLS does not provide any help with performance isolation." [Atlas blog](https://atlasgo.io/blog/2025/05/26/gophercon-scalable-multi-tenant-apps-in-go)
- Portability. "RLS is a PostgreSQL-specific feature, so if you switch to a different database, you will need to re-implement the tenancy logic." [Atlas blog](https://atlasgo.io/blog/2025/05/26/gophercon-scalable-multi-tenant-apps-in-go)
- Bypass by policy flag. The Prisma example's optional `bypass_rls_policy` is permissive and is combined with the tenant policy "with an `OR` condition". [Prisma example](https://github.com/prisma/prisma-client-extensions/tree/main/row-level-security)
- String building. AWS's 2020 sample sets the tenant with `"SET app.current_tenant = '" + TenantContext.getTenant() + "'"`. [AWS blog](https://aws.amazon.com/blogs/database/multi-tenant-data-isolation-with-postgresql-row-level-security/)

### Inferences

- go-tenancy is the transaction-local approach with the per-tenant role idea reduced to two fixed roles. Its README's claim that session-level settings leak under concurrent load and break behind PgBouncer in transaction mode goes further than the warnings AWS and acts_as_tenant publish, and is consistent with both.
- Where go-tenancy goes beyond every source read: a restrictive policy on the bare login role, so code that bypasses the package sees nothing (the Prisma example does the opposite with a bypass policy); `Verify` at startup, covering `FORCE`, policies, the connection role and an end-to-end probe (common-fate's checker covers only `ENABLE`); bind parameters for the setting (AWS's sample concatenates).
- Where go-tenancy shares the sources' costs: a transaction around every unit of work (the Prisma example; the README's two round trips), silent zero rows when a policy or role is wrong (AWS; the README), no help with noisy neighbours (Atlas, Microsoft), and the need for a policy on every tenant table (Atlas; the README's `Verify` takes a table list).
- The ORM-level libraries' documented gaps (raw SQL, `unscoped`, `IgnoreQueryFilters`, relation filters) are the "hoping the correct `WHERE` clause" that AWS describes. The sources that use RLS name no equivalent gap inside the transaction.
- **Recommendation:** add three references to the README: the Microsoft storage guide (the problem), the AWS blog (the pattern and its pooling warning, date-stamped 2020), and the Prisma example (what it costs when the ORM must open a transaction per query).
- **Recommendation:** keep the absence of a bypass flag. The Prisma example shows the flag has to be a second permissive policy; `Central`'s separate role avoids widening the tenant role's policy.

### Gaps

- The PostgreSQL documentation on row security was not fetched today. Its rules are cited here through the AWS, Prisma and NestJS pages.
- Microsoft's "Multitenancy and Azure Database for PostgreSQL" page, linked from the storage guide, was not read.
- prisma/prisma#5128, the RLS issue ZenStack cites, was not read.
- No source read gives numbers for RLS query overhead. Atlas says policies "can be more efficient than filtering the data at the application level" without figures.

