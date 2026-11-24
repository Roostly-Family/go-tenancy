# Laravel tenancy packages: features, architecture, and what transfers to go-tenancy

*Research date: 24 November 2026. Subject library: go-tenancy (one database, one schema, `tenant_id` on every tenant table, transaction-scoped row-level security on pgx v5).*

*Method: web search and page fetches only (docs sites, GitHub source trees through the read-only GitHub API and raw file URLs, Packagist's data API). No browser, no Playwright, nothing changed in any repository and nothing posted anywhere. go-tenancy itself was read at `README.md`, `tenancy.go`, `db.go`, `tx.go`, `middleware.go` and `resolver.go`; tests and `tenancytest` are covered only through the README. Most doc pages and raw files were pulled with scripted read-only HTTP GETs inside the Code Mode tool (text extraction only), because the page-fetch tool truncates long pages.*

*How to read the statements below: "Cited findings" repeat what a source says, with a URL. "Inference" is my reading of those facts. "Recommendation" is my judgment about go-tenancy. "(unverified)" marks anything I could not confirm. "v3" means stancl/tenancy 3.10.1, the stable line. "v4" means the untagged `master` branch documented at v4.tenancyforlaravel.com.*

---

## 1. Which Laravel tenancy packages exist as of November 2026, and which tenancy models does each support?

### Takeaway

Laravel ships no first-party multi-tenancy package or framework feature that I could find; the reference package is stancl/tenancy ("Tenancy for Laravel"), whose stable line is v3.10.1 (database per tenant, schema per tenant, or shared schema with Eloquent scopes) and whose untagged v4 adds an experimental PostgreSQL row-level-security mode. The alternatives are spatie/laravel-multitenancy (minimal core, single or multiple databases), sprout/sprout (shared schema only in 1.x), tenancy/tenancy (modular, database per tenant) and the stale hyn/multi-tenant; Filament (not first-party Laravel) has panel-level tenancy on a shared schema.

### Cited Findings

#### First-party Laravel

- Packagist lists 83 packages under the `laravel` vendor and none has a tenancy-related name. I also read the Packagist description of the 18 names I did not recognise: `laravel/workos` ("Utilities for integrating the Laravel starter kits with WorkOS"), `laravel/airlock` (Sanctum), `laravel/roster` (detects packages in a project), `laravel/ranger` (introspection), `laravel/surveyor` (static analysis), `laravel/doctor`, `laravel/chisel`, `laravel/pao`, `laravel/vet`, `laravel/passkeys`, `laravel/head`, `laravel/nova-devtool`, `laravel/nova-log-viewer`, `laravel/nova-pennant`, `laravel/cloud-cli`, `laravel/laravel-cloud-symfony`, `laravel/liferaft`, and `laravel/sentinel` (no description; unverified). None is a multi-tenancy package — [Packagist vendor list](https://packagist.org/packages/list.json?vendor=laravel), [Packagist laravel vendor page](https://packagist.org/packages/laravel/)
- The Laravel 13 documentation navigation has no multi-tenancy section — [Laravel documentation](https://laravel.com/framework/docs/)
- The framework changelog page contains no occurrence of the words "tenant" or "tenancy" (searched the fetched HTML of the page) — [Laravel changelog](https://laravel.com/framework/docs/changelog)
- Laravel 13 was released on March 17, 2026 (bug fixes until Q3 2027, security fixes until March 17, 2028); the latest framework release I saw was v13.44.1 on 2026-11-24 — [Release notes](https://laravel.com/framework/docs/releases), [Packagist laravel/framework](https://packagist.org/packages/laravel/framework)
- The one multi-tenancy article on the official Laravel blog (published 2025-06-24, date-stamped and older than the rest of this research) is a customer case study of a hand-rolled design: a tenant token in a custom HTTP header, custom middleware that binds `currentTenant` into the service container, an Eloquent global scope adding `WHERE tenant_id = ?`, a single database with a `tenant_id` column, cross-tenant reporting by bypassing the scope, per-tenant cache prefixes or tags, and jobs that carry `tenant_id`. It names no package — [Laravel blog](https://laravel.com/blog/building-a-multi-tenant-architecture-platform-to-scale-the-emmys)

#### stancl/tenancy ("Tenancy for Laravel")

- Stable line: v3.10.1, released 2026-08-05, requires PHP ^8.0 and illuminate ^10 through ^13, about 12.77 million installs. The version list contains `dev-master`, `4.x-dev`, `3.x-dev` and no v4 tag; Packagist's last update was 2026-11-12 — [Packagist stancl/tenancy](https://packagist.org/packages/stancl/tenancy)
- Recent releases: v3.10.1 "Laravel 13.24 support (backport #1476)" on 5 Aug 2026; v3.10.0 "Laravel 13 support" and "[3.x] Add MariaDB database manager config" on 18 Mar 2026 — [GitHub releases](https://github.com/archtechx/tenancy/releases), [v3.10.1 tag](https://github.com/archtechx/tenancy/releases/tag/v3.10.1)
- The repository now lives at `archtechx/tenancy` (4.4k stars, 1,480 commits, default branch `master`); the Composer name is still `stancl/tenancy`; the README links to the v4 documentation — [GitHub repository](https://github.com/archtechx/tenancy)
- v4 state: the v4 docs say "This documentation is for version 4 which was released in 2026" — [v4 introduction](https://v4.tenancyforlaravel.com/introduction/). The install guide requires PHP 8.4 and Laravel 12 and installs with `composer require stancl/tenancy:dev-master` — [v4 getting started](https://v4.tenancyforlaravel.com/getting-started/). `composer.json` on `master` requires PHP ^8.4, illuminate ^12 or ^13 and `stancl/jobpipeline` at a release candidate (`2.0.0-rc7`) — [master composer.json](https://github.com/archtechx/tenancy/blob/master/composer.json). So v4 is documented but has no tagged release as of 2026-11-24.
- Date-stamped history: v1 was released in February 2019, v2 in October 2019, v3 in June 2020 — [v4 introduction](https://v4.tenancyforlaravel.com/introduction/). A Laravel News post of 2022-02-21 said v4 would be released "in the next few months" — [Laravel News](https://laravel-news.com/laravel-saas-template-tenancy-boilerplate-2-0)
- Tenancy models in v3: "single-database tenancy — tenants share one database and their data is separated using e.g. `where tenant_id = 1` clauses" and "multi-database tenancy — each tenant has his own database"; "This package lets you do both, though it focuses more on multi-database tenancy" — [v3 introduction](https://tenancyforlaravel.com/docs/v3/introduction/)
- v3 database managers: MySQL, PostgreSQL, SQLite, PostgreSQL schema-per-tenant (`PostgreSQLSchemaManager`, "Separate by schema instead of database"), and a permission-controlled MySQL manager that creates a database user per tenant — [v3 config](https://github.com/archtechx/tenancy/blob/3.x/assets/config.php), [v3 multi-database tenancy](https://tenancyforlaravel.com/docs/v3/multi-database-tenancy/)
- v4 adds PostgreSQL row-level security ("Keep in mind that it's still an experimental feature") and Microsoft SQL Server managers — [v4 what's new](https://v4.tenancyforlaravel.com/version-4)

#### Other packages

| Package | Latest release I saw | Tenancy model | Notes |
|---|---|---|---|
| `spatie/laravel-multitenancy` | 4.3.1, 2026-11-04 (PHP ^8.3, illuminate ^12 or ^13; about 4.97 million installs) | "Works for multitenancy projects that need to use one or multiple databases" | "Should only provide the bare essentials": a current-tenant tracker, switch tasks, tooling |
| `sprout/sprout` | v1.2.0, 2026-05-14 (laravel/framework ^11.32, ^12 or ^13; 5,648 installs) | Single database with model scoping; tenant-specific databases and domain identification are planned add-ons "currently in development" | Identification by subdomain, path, header, cookie, session |
| `tenancy/tenancy` | v2.5.0, 2026-05-09 (laravel/framework ^10 through ^13) | Database per tenant; modular framework of identification drivers, database drivers, "affects" and hooks | Successor of hyn/multi-tenant; replaces 23 `tenancy/*` packages |
| `hyn/multi-tenant` | 5.9.1, 2023-08-18 (illuminate ^9 or ^10) | Not verified in this research | No release in more than three years |

Sources: [spatie on Packagist](https://packagist.org/packages/spatie/laravel-multitenancy), [spatie README](https://github.com/spatie/laravel-multitenancy), [laravel.io launch article, 2020-06-24](https://laravel.io/articles/an-unopinionated-package-to-make-laravel-apps-tenant-aware), [sprout on Packagist](https://packagist.org/packages/sprout/sprout), [tenancy/tenancy on Packagist](https://packagist.org/packages/tenancy/tenancy), [tenancy/tenancy README](https://github.com/tenancy/tenancy), [hyn/multi-tenant on Packagist](https://packagist.org/packages/hyn/multi-tenant)

- spatie's source tree contains: tasks `SwitchTenantDatabaseTask`, `PrefixCacheTask`, `SwitchRouteCacheTask`; one finder `DomainTenantFinder`; actions `MakeTenantCurrentAction`, `MakeQueueTenantAwareAction`, `ForgetCurrentTenantAction`, `MigrateTenantAction`; `TenantsArtisanCommand` and a `TenantAware` command concern; job markers `TenantAware` and `NotTenantAware`; middleware `NeedsTenant` and `EnsureValidTenantSession`; model concerns `UsesTenantConnection` and `UsesLandlordConnection`; five events — [spatie source tree](https://github.com/spatie/laravel-multitenancy/tree/main/src)
- spatie 4.3.0 (26 Oct 2026) added an opt-in `--continue-on-error` to `tenants:artisan`; 4.1.3 fixed tenant resolution "from payload context when retrying jobs" — [spatie releases](https://github.com/spatie/laravel-multitenancy/releases)
- Filament (an admin-panel framework, not first-party Laravel): `filament/filament` v5.12.0 on 2026-11-21. Panel tenancy is configured with `->tenant(Team::class)`; the user model implements `HasTenants` (`getTenants()`, `canAccessTenant()`); resources are scoped by a tenant global scope, with `$isScopedToTenant` per resource; there is a tenant registration page, a `tenantMiddleware` hook and a `slugAttribute` option. The docs warn that `withoutGlobalScopes()` removes tenant isolation and that query-builder queries do not apply model scopes — [Packagist filament/filament](https://packagist.org/packages/filament/filament), [Filament multi-tenancy docs](https://filamentphp.com/docs/5.x/users/tenancy)

#### Source-quality notes

- stancl's own comparison page declares its bias ("In my — biased, of course, but likely true as well — opinion") and describes spatie as doing "the same thing as stancl/tenancy v2, but with far fewer features" — [v3 package comparison](https://tenancyforlaravel.com/docs/v3/package-comparison/)
- A third-party comparison of 2026-11-11 corroborates the version facts above (no v4 tag; v3.10.1 of 5 Aug 2026; spatie 4.3.1; Sprout 1.2.0; tenancy/tenancy 2.5.0) but discloses that its authors' product uses stancl v3 — [saas-laravel.com comparison](https://saas-laravel.com/blog/laravel-multi-tenancy-packages.html)

### Inferences

- The absence of a first-party Laravel package is a conclusion from three negative checks (Packagist vendor list with descriptions, documentation navigation, changelog), not from an explicit Laravel statement. I found no Laracon or blog announcement either, but I also found no source that rules one out. Treat "no first-party package as of 2026-11-24" as well supported, not as proven.
- "Laravel tenancy" in practice means stancl/tenancy v3. v4 is what the project now documents and develops, so any inventory dated November 2026 should describe v3 as the stable feature set and v4 as the direction of travel.
- The Laravel blog case study is the closest thing to an "official" Laravel position: the framework team showcases the shared-schema-plus-global-scope design and leaves isolation to the application. That is the app-level pattern go-tenancy replaces with database-enforced RLS.

### Gaps

- `laravel/sentinel` has no Packagist description; I could not confirm what it is (unverified).
- I did not research the tenancy model of hyn/multi-tenant, nor the packages spatie's README lists as further alternatives (`gecche/laravel-multidomain`, `romegadigital/multitenancy`).
- Paywalled or sponsor-only material was not accessible (see section 2 gaps).

---

## 2. What is the complete feature list?

### Takeaway

stancl/tenancy v3 covers identification, automatic scoping of Laravel services, tenant and database lifecycle, an event system, queues, commands, optional features (impersonation, tenant config and others) and package integrations; v4 adds PostgreSQL RLS, more bootstrappers (mail, logs, URLs, broadcasting), early identification, pending tenants, parallel migrations and more commands. Only a small part of either list is about database access; most of it adapts Laravel's application-level services to a tenant.

### Cited Findings

#### Tenant identification and routing

- v3 methods: domain (`InitializeTenancyByDomain`), subdomain (`InitializeTenancyBySubdomain`), domain or subdomain (`InitializeTenancyByDomainOrSubdomain`: a record with a dot is a domain, without a dot a subdomain), path (`InitializeTenancyByPath`, routes prefixed `/{tenant}`), request data (`InitializeTenancyByRequestData`: `X-Tenant` header, then `tenant` query parameter; both configurable through static properties), plus manual identification. Each middleware has a static `$onFail` hook — [v3 tenant identification](https://tenancyforlaravel.com/docs/v3/tenant-identification/)
- v4 adds cookie support to request-data identification (precedence header, then query parameter, then cookie), origin-header identification (`InitializeTenancyByOriginHeader`, for SPAs on client domains), single-domain tenants (a `domain` column instead of a domains table), a configurable tenant route parameter and column (for example a slug, with a whitelist), route cloning, and `PreventAccessFromUnwantedDomains`. "The package ships with 7 identification middleware but only 3 resolvers" — [v4 what's new](https://v4.tenancyforlaravel.com/version-4), [v4 tenant identification](https://v4.tenancyforlaravel.com/tenant-identification)
- Cached tenant lookup (v3): resolvers implement caching with `$shouldCache`, `$cacheTTL` (3600 s default) and `$cacheStore`; saving a tenant invalidates its cached entry. v4 moves these to config and adds `Tenancy::$findWith` to eager-load relations into the cached tenant — [v3 cached lookup](https://tenancyforlaravel.com/docs/v3/cached-lookup/), [v4 what's new](https://v4.tenancyforlaravel.com/version-4)
- Early identification: v3 documents the problem (route middleware runs after controller constructors) but its page is unfinished ("The manual for implementing this will come soon"); v4 moves identification into the kernel middleware stack with a `default_route_mode` of central, tenant or universal — [v3 early identification](https://tenancyforlaravel.com/docs/v3/early-identification/), [v4 what's new](https://v4.tenancyforlaravel.com/version-4)
- Tenant keys "must not be enumerable or derived from unsanitized user input"; the default is UUIDs, and v4 offers ULID, UUIDv7 and random int, hex and string generators — [v4 tenants](https://v4.tenancyforlaravel.com/tenants)

#### Tenant model and scoping of queries

- A tenant is any model implementing `Contracts\Tenant`; the base model forces the central connection, stores unknown attributes in a JSON `data` column, and generates a UUID id. `getCustomColumns()` declares real columns — [v3 tenants](https://tenancyforlaravel.com/docs/v3/tenants/)
- Automatic mode: bootstrappers switch the application to the tenant context. Manual mode: the package only tracks the current tenant and models pick a connection with the `CentralConnection` and `TenantConnection` traits — [v3 manual mode](https://tenancyforlaravel.com/docs/v3/manual-mode/)
- Single-database scoping: `BelongsToTenant` on primary models, `BelongsToPrimaryModel` on secondary models, `withoutTenancy()` to drop the scope, `BelongsToTenant::$tenantIdColumn` to rename the column. Stated limits: "DB facade calls, or any other types of direct database queries, of course won't be scoped"; unique indexes must include `tenant_id`; validation rules need manual scoping (or the `HasScopedValidationRules` trait) — [v3 single-database tenancy](https://tenancyforlaravel.com/docs/v3/single-database-tenancy/). v4 adds the `FillsCurrentTenant` trait and states that tertiary models are not scoped "out of the box" — [v4 single-database tenancy](https://v4.tenancyforlaravel.com/single-database-tenancy)
- PostgreSQL RLS (v4, experimental): described in section 4c below — [v4 PostgreSQL RLS](https://v4.tenancyforlaravel.com/postgres-rls)

#### Central versus tenant connections

- v3 `DatabaseTenancyBootstrapper` builds a `tenant` connection from a template connection plus the tenant's database name, optional credentials and any `tenancy_db_*` keys, makes it the default connection, and leaves the `central` connection available. Only the default connection is switched — [v3 customizing databases](https://tenancyforlaravel.com/docs/v3/customizing-databases/), [v3 tenancy bootstrappers](https://tenancyforlaravel.com/docs/v3/tenancy-bootstrappers/)
- `Tenancy::central($callback)` runs code in the central context and returns to the previous tenant; `runForMultiple()` and `$tenant->run()` loop over tenants — [3.x src/Tenancy.php](https://github.com/archtechx/tenancy/blob/3.x/src/Tenancy.php)
- v4 `DatabaseTenancyBootstrapper::$harden` is an opt-in per-initialization check that the tenant connection points neither at the central database nor at another tenant's database; it costs a few queries — [v4 what's new](https://v4.tenancyforlaravel.com/version-4)

#### Tenant lifecycle

- Creation: `Tenant::create()` fires `TenantCreated`; the published `TenancyServiceProvider` maps it to a job pipeline of `CreateDatabase`, `MigrateDatabase` and (optionally) `SeedDatabase`, queued or synchronous — [v3 event system](https://tenancyforlaravel.com/docs/v3/event-system/), [v3 multi-database tenancy](https://tenancyforlaravel.com/docs/v3/multi-database-tenancy/)
- Deletion: `DeleteDatabase`, and in v4 `DeleteDomains` and `DeleteTenantStorage` — [3.x source tree](https://github.com/archtechx/tenancy/tree/3.x/src), [master source tree](https://github.com/archtechx/tenancy/tree/master/src)
- Domains are a separate model with their own create, update and delete events — [v3 event system](https://tenancyforlaravel.com/docs/v3/event-system/). v4's single-domain tenants are told to use the `EnsuresDomainIsNotOccupied` and `ConvertsDomainsToLowercase` traits, which already exist in 3.x — [v4 tenant identification](https://v4.tenancyforlaravel.com/tenant-identification), [3.x source tree](https://github.com/archtechx/tenancy/tree/3.x/src)
- v4 pending tenants: a pool of pre-created tenants maintained by a scheduled job so that sign-up can be synchronous; `tenants:pending-create` and `tenants:pending-clear` — [v4 pending tenants](https://v4.tenancyforlaravel.com/pending-tenants)
- Per-tenant maintenance mode: `MaintenanceMode` trait, `$tenant->putDownForMaintenance()`, `CheckTenantForMaintenanceMode` middleware; v4 adds `tenants:down` and `tenants:up` — [v3 maintenance mode](https://tenancyforlaravel.com/docs/v3/tenant-maintenance-mode/), [v4 what's new](https://v4.tenancyforlaravel.com/version-4)
- Tenant attribute encryption via Laravel's `encrypted` casts on custom columns — [v3 attribute encryption](https://tenancyforlaravel.com/docs/v3/tenant-attribute-encryption/)
- Resource syncing copies chosen columns of a model between the central database and the tenant databases that hold it (`Syncable`, `SyncMaster`, a pivot table); v4 reworks it (polymorphic pivot, soft-delete syncing, attach and detach in both directions) — [v3 synced resources](https://tenancyforlaravel.com/docs/v3/synced-resources-between-tenants/), [v4 what's new](https://v4.tenancyforlaravel.com/version-4)

#### Events, hooks and pipelines

- Events drive bootstrapping: `TenancyInitialized` is handled by `BootstrapTenancy`, `TenancyEnded` by `RevertToCentralContext`. Event groups: tenancy (initializing, initialized, ending, ended, bootstrapping, bootstrapped, reverting, reverted), tenant model (creating, created, saving, saved, updating, updated, deleting, deleted), domain, database (creating, created, migrating, migrated, seeding, seeded, rolling back, rolled back, deleting, deleted), resource syncing. The 3.x tree has 41 files under `src/Events` by my count (38 event classes and 3 contract interfaces) — [v3 event system](https://tenancyforlaravel.com/docs/v3/event-system/), [3.x source tree](https://github.com/archtechx/tenancy/tree/3.x/src)
- `JobPipeline` (a separate package, `stancl/jobpipeline`) turns a sequence of jobs into one event listener, queued or not — [v3 event system](https://tenancyforlaravel.com/docs/v3/event-system/)

#### Queued jobs and schedules

- v3 `QueueTenancyBootstrapper` adds the tenant id to job payloads and initializes tenancy before the job runs; `$forceRefresh` re-initializes per job. Jobs must be stored centrally (`'connection' => 'central'` for the database queue driver); a queue connection marked `'central' => true` always dispatches centrally — [v3 queues](https://tenancyforlaravel.com/docs/v3/queues/), [v3 tenancy bootstrappers](https://tenancyforlaravel.com/docs/v3/tenancy-bootstrappers/)
- v4: the bootstrapper always re-initializes and reverts after each job; the old behaviour is available as `PersistentQueueTenancyBootstrapper` — [v4 queue bootstrapper](https://v4.tenancyforlaravel.com/bootstrappers/queue), [v4 what's new](https://v4.tenancyforlaravel.com/version-4)
- Scheduled tasks: I found no scheduler integration in either source tree or in the pages I read; tenant-aware commands are run for all tenants, typically from Laravel's scheduler (the v4 impersonation docs show `Schedule::command('tenants:purge-impersonation-tokens')->daily()`) — [v4 user impersonation](https://v4.tenancyforlaravel.com/features/user-impersonation), [master source tree](https://github.com/archtechx/tenancy/tree/master/src)

#### Caching, sessions, storage, mail, notifications, configuration

- Cache: v3 `CacheTenancyBootstrapper` replaces Laravel's cache manager with one that tags every call with `tenancy.cache.tag_base` followed by the tenant id (needs a store that supports tags, "usually Redis"); a separate `globalCache` binding stays central. v4 renames this to `CacheTagsBootstrapper` and adds a prefix-based `CacheTenancyBootstrapper` (`tenant_%tenant%_`) and a `DatabaseCacheBootstrapper` — [v3 tenancy bootstrappers](https://tenancyforlaravel.com/docs/v3/tenancy-bootstrappers/), [v4 what's new](https://v4.tenancyforlaravel.com/version-4)
- Redis: `RedisTenancyBootstrapper` changes the Redis key prefix per tenant (needs phpredis) — [v3 tenancy bootstrappers](https://tenancyforlaravel.com/docs/v3/tenancy-bootstrappers/)
- Sessions: v3 explains "session forgery" (a session cookie used on another tenant's domain) and recommends database or Redis sessions, or the `ScopeSessions` middleware. v4 adds `DatabaseSessionBootstrapper` and options to scope file and cache-based sessions — [v3 session scoping](https://tenancyforlaravel.com/docs/v3/session-scoping/), [v4 session scoping](https://v4.tenancyforlaravel.com/session-scoping)
- File storage: v3 `FilesystemTenancyBootstrapper` suffixes `storage_path()` and disk roots with `tenant{id}`, and routes `asset()` through a `TenantAssetsController`; v4 adds `Storage::url()` support with public symlinks (`tenants:link`) and scoping of the file cache and session drivers — [v3 tenancy bootstrappers](https://tenancyforlaravel.com/docs/v3/tenancy-bootstrappers/), [v4 what's new](https://v4.tenancyforlaravel.com/version-4)
- Mail: no mail feature in v3; v4 adds `MailConfigBootstrapper` for tenant mail credentials, and `RootUrlBootstrapper` so that URLs generated in CLI processes (such as emails) use the tenant domain — [v4 what's new](https://v4.tenancyforlaravel.com/version-4)
- Per-tenant configuration: v3 `TenantConfig` feature maps tenant attributes to config keys; v4 replaces it with `TenantConfigBootstrapper` and adds `LogChannelBootstrapper`, `UrlGeneratorBootstrapper`, broadcasting config and channel-prefix bootstrappers, and integrations for Laravel Scout (search prefix) and Fortify — [v3 optional features](https://tenancyforlaravel.com/docs/v3/optional-features/), [v4 bootstrappers](https://v4.tenancyforlaravel.com/bootstrappers), [master config](https://github.com/archtechx/tenancy/blob/master/assets/config.php)
- v3 optional features: `UserImpersonation`, `TelescopeTags`, `TenantConfig`, `CrossDomainRedirect`, `UniversalRoutes`, `ViteBundler`. v4 optional features: `CrossDomainRedirect`, `UserImpersonation`, `TelescopeTags`, `ViteBundler`, `DisallowSqliteAttach` — [v3 optional features](https://tenancyforlaravel.com/docs/v3/optional-features/), [v4 optional features](https://v4.tenancyforlaravel.com/features)

#### DNS and SSL

- I found no DNS or TLS provisioning code in either source tree, and no DNS or SSL page in either documentation navigation. The v4 navigation lists sponsor-only guides titled "Customer HTTPS Certificates with Ploi", "Tenant Database Management with Ploi", "Laravel Forge Integration" and "Laravel Cloud Integration"; their content was not accessible — [master source tree](https://github.com/archtechx/tenancy/tree/master/src), [v4 documentation](https://v4.tenancyforlaravel.com/version-4)

#### Impersonation and bypassing tenancy

- User impersonation (v3 and v4): a 128-character token stored centrally (`tenant_user_impersonation_tokens`) with tenant id, user id, guard and redirect URL; default TTL 60 seconds; single-use; requires a stateful guard. v4 adds `isImpersonating()`, `stopImpersonating()` and `tenants:purge-impersonation-tokens` — [v3 user impersonation](https://tenancyforlaravel.com/docs/v3/features/user-impersonation), [v4 user impersonation](https://v4.tenancyforlaravel.com/features/user-impersonation)
- Bypassing scoping: `withoutTenancy()` on single-database models; `Tenancy::$getBootstrappersUsing` to swap the bootstrapper list; `tenancy()->central()`; the `CentralConnection` trait — [v3 single-database tenancy](https://tenancyforlaravel.com/docs/v3/single-database-tenancy/), [3.x src/Tenancy.php](https://github.com/archtechx/tenancy/blob/3.x/src/Tenancy.php)

#### Testing helpers

- The v3 testing page is guidance only and marked "TODO: Review": be selective with `Event::fake()`; with multi-database automatic mode ":memory: SQLite databases or the RefreshDatabase trait" cannot be used; create a tenant and initialize tenancy in `setUp()`. A "Frictionless Testing Setup" is listed as sponsor-only content. The 3.x `src/` tree contains no testing namespace — [v3 testing](https://tenancyforlaravel.com/docs/v3/testing/), [3.x source tree](https://github.com/archtechx/tenancy/tree/3.x/src)
- The v4 navigation lists "Testing WIP"; the page returned HTTP 404 on 2026-11-24 — [v4 documentation](https://v4.tenancyforlaravel.com/version-4)

#### Commands

- v3: `tenancy:install`, `tenants:migrate`, `tenants:rollback`, `tenants:seed`, `tenants:migrate-fresh`, `tenants:run` (any artisan command for each tenant), `tenants:list`; tenant-aware commands run for all tenants by default with a `--tenants` option; the `TenantAwareCommand`, `HasATenantsOption` and `HasATenantArgument` traits make custom commands tenant-aware — [v3 console commands](https://tenancyforlaravel.com/docs/v3/console-commands/), [v3 tenant-aware commands](https://tenancyforlaravel.com/docs/v3/tenant-aware-commands/)
- v4 adds `tenant:tinker`, `tenants:dump` (schema squash), `tenants:down`, `tenants:up`, `tenants:link`, `tenants:pending-create`, `tenants:pending-clear`, `tenants:rls`, `tenants:purge-impersonation-tokens`, the options `--skip-tenants`, `--with-pending` and `-p` (parallel), and `$scopeTenantsQuery` to limit which tenants a command runs for — [v4 console commands](https://v4.tenancyforlaravel.com/console-commands), [v4 what's new](https://v4.tenancyforlaravel.com/version-4)

#### Integrations

- Documented integrations: Spatie medialibrary and activitylog, Horizon, Passport, Nova, Telescope, Livewire, Orchid, Sanctum, Sail, Vite (v3); Fortify, Inertia (v4) — taken from each documentation's navigation, as seen on [a v3 page](https://tenancyforlaravel.com/docs/v3/package-comparison/) and [a v4 page](https://v4.tenancyforlaravel.com/version-4)

### Inferences

- Counted by directory (my count of the tree listing), the 3.x `src/` tree has 5 bootstrappers, 7 commands, 4 jobs, 6 features, 9 middleware files (five identification middleware, a base class and three guards), 5 database managers, 3 resolvers, 1 controller and about 40 event classes. The parts that decide how a query is scoped are one bootstrapper in v3 (`DatabaseTenancyBootstrapper`), a second one in v4 (`PostgresRLSBootstrapper`), and the single-database model traits.
- Across the full v4 identification page I found no built-in membership check for header, query or cookie identification; the middleware is described as identifying the tenant from those values. Filament's docs, by contrast, require `canAccessTenant()` "to prevent users from accessing the data of other tenants by guessing their tenant ID" — [v4 tenant identification](https://v4.tenancyforlaravel.com/tenant-identification), [Filament multi-tenancy docs](https://filamentphp.com/docs/5.x/users/tenancy). This is a difference from go-tenancy's `Validating` wrapper, not a gap in go-tenancy.

### Gaps

- Sponsor-only content could not be read, so anything that exists only there (testing setup, onboarding flows, Forge, Ploi and Laravel Cloud integration, HTTPS certificates) is missing from this inventory.
- v4 pages I did not read: routing, universal routes, route cloning, early identification, migrations, customizing databases, database managers, resource syncing, broadcasting, maintenance mode, the individual bootstrapper pages and the integrations. Their features are covered only through the "What's new" page, the config file and the source tree.
- v4 documentation is incomplete (bootstrapper pages marked "WIP", testing page missing, upgrade guide "hasn't been fully written yet") — [v4 upgrading](https://v4.tenancyforlaravel.com/upgrading/)
- Notifications: I found no notification-specific feature in the sources read; unverified for pages I did not read.
- spatie's documentation site was not read beyond the README, the release notes and the source tree.

---

## 3. How is the package structured: minimal core, optional modules, extension points?

### Takeaway

The core is small: a stateful `Tenancy` class holding the current tenant, a `Tenant` contract, three tenant resolvers behind identification middleware, an event chain that runs "bootstrappers" on initialize and reverts them on end, and a config file. Everything else is opt-in through three configuration mechanisms (config arrays, public static properties, event listeners) plus a set of contracts and model traits; v4 moves more static properties into config and adds namespaces for RLS, resource syncing and identifier generators.

### Cited Findings

#### Core

- `Tenancy` (a singleton): `initialize()`, `end()`, `getBootstrappers()`, `query()`, `model()`, `find()`, `central()`, `runForMultiple()`; it holds the current tenant and an `initialized` flag — [3.x src/Tenancy.php](https://github.com/archtechx/tenancy/blob/3.x/src/Tenancy.php)
- Flow: identification middleware calls `tenancy()->initialize($tenant)`, which sets the tenant and fires `TenancyInitialized`; `BootstrapTenancy` runs the configured bootstrappers; `RevertToCentralContext` undoes them when `TenancyEnded` fires — [v4 how it works](https://v4.tenancyforlaravel.com/how-it-works), [v3 event system](https://tenancyforlaravel.com/docs/v3/event-system/)
- The package's own service provider registers commands, publishes config, migrations and a `TenancyServiceProvider` stub, and binds `globalCache` and `globalUrl`. The event-to-listener map that creates and deletes tenant databases lives in the published stub, that is in the application's own provider — [3.x TenancyServiceProvider](https://github.com/archtechx/tenancy/blob/3.x/src/TenancyServiceProvider.php), [master TenancyServiceProvider](https://github.com/archtechx/tenancy/blob/master/src/TenancyServiceProvider.php)

#### Optional modules (all selected by config)

- v3 `bootstrappers`: `DatabaseTenancyBootstrapper`, `CacheTenancyBootstrapper`, `FilesystemTenancyBootstrapper`, `QueueTenancyBootstrapper` enabled by default; `RedisTenancyBootstrapper` present but commented out — [v3 config](https://github.com/archtechx/tenancy/blob/3.x/assets/config.php)
- v3 `features`: six classes, all disabled by default — [v3 config](https://github.com/archtechx/tenancy/blob/3.x/assets/config.php)
- v3 also configures the tenant and domain models, the id generator, central domains, database managers, migration and seeder parameters — [v3 configuration](https://tenancyforlaravel.com/docs/v3/configuration/)
- v4, by my count of the tree listing: 19 bootstrapper classes (17 plus 2 integrations), 5 features, 17 command classes (16 registered, plus an override of Laravel's `migrate:fresh`), 10 middleware files, 10 database-manager files (nine concrete managers and a base class), 6 identifier generators, and dedicated namespaces `RLS`, `ResourceSyncing`, `Actions`, `Overrides`, `Enums` — [master source tree](https://github.com/archtechx/tenancy/tree/master/src)
- v4 differences: "Unlike tenancy bootstrappers, features don't do anything when tenancy is initialized or ended. They're bootstrapped once, when the package's service provider boots, and typically register some macro or callback" — [v4 optional features](https://v4.tenancyforlaravel.com/features)

#### Extension points

- "Our package is configured in three ways: the configuration file, static properties on various classes, event listeners" — [v4 configuration](https://v4.tenancyforlaravel.com/configuration/)
- v3: "many more things are configurable. Some things can be changed by extending classes (e.g., the Tenant model), and many things can be changed using static properties ... whenever the class you're using has a public static property, it's intended to be configured" — [v3 configuration](https://tenancyforlaravel.com/docs/v3/configuration/)
- Contracts in 3.x include: `Tenant`, `TenantWithDatabase`, `Domain`, `TenantResolver`, `CachedTenantResolver`, `TenancyBootstrapper`, `Feature`, `TenantDatabaseManager`, `ManagesDatabaseUsers`, `UniqueIdentifierGenerator`, `Syncable`, `SyncMaster` — [3.x source tree](https://github.com/archtechx/tenancy/tree/3.x/src)
- A custom bootstrapper implements `TenancyBootstrapper` with `bootstrap(Tenant $tenant): void` and `revert(): void`; bootstrappers are singletons that must store the original state, run in config order and revert in reverse order — [v4 bootstrappers](https://v4.tenancyforlaravel.com/bootstrappers)
- Model traits opt behaviour in: `BelongsToTenant`, `BelongsToPrimaryModel`, `CentralConnection`, `TenantConnection`, `HasDatabase`, `HasDomains`, `MaintenanceMode`, `GeneratesIds`, `HasDataColumn`, `ResourceSyncing`, `HasScopedValidationRules` and others (18 files in 3.x `src/Database/Concerns`; v4 adds `FillsCurrentTenant`, `RLSModel`, `ManagesPostgresUsers`, `HasPending`, `PendingScope`) — [3.x source tree](https://github.com/archtechx/tenancy/tree/3.x/src), [master source tree](https://github.com/archtechx/tenancy/tree/master/src)
- v4 RLS is extensible through an `RLSPolicyManager` abstraction with two implementations; the simpler one "can be a helpful reference for writing custom RLS managers" — [v4 PostgreSQL RLS](https://v4.tenancyforlaravel.com/postgres-rls)

### Inferences

- The package is built around ambient, mutable application state: initialize tenancy, let bootstrappers change global configuration, then revert. Almost every extension point exists to make that state transition customizable and reversible (ordered bootstrappers with `revert()`, events before and after each transition, static properties to tune each piece).
- go-tenancy has no such state: the tenant travels in the `context.Context` and the scope lives and dies with one transaction. Its extension points are `Config` (three fields), the `Resolver` interface with `ResolverFunc` and `Validating`, the `Pool` interface, and the `Tx` marker type (go-tenancy `db.go`, `resolver.go`, `tx.go`). The Laravel extension points have no place to plug into, and that is consistent with the design rather than a gap.

### Gaps

- I did not read the `TenancyBootstrapper`, `TenantResolver` or `RLSPolicyManager` interface files themselves; their shape is taken from the documentation.
- stancl's test suite was not inspected, so I cannot say how the package tests its own scoping.

---

## 4. Which features depend on separate databases or schemas per tenant, which apply equally to a shared schema, and which transfer to go-tenancy?

### Takeaway

The features that need a database or schema per tenant are the lifecycle machinery (database managers, migrations, seeding, resource syncing, pending tenants, the database bootstrapper); everything about identification, events, queues, cache, storage, configuration and commands applies to a shared schema but is application-level. Only a handful of items bear on a database-access library, go-tenancy already has most of those, and the real candidates to borrow are three small things: catalog-wide verification of RLS coverage, a query-parameter resolver, and security notes that Laravel's RLS documentation makes and go-tenancy's README does not.

### Cited Findings

#### 4a. Features that depend on a database or schema per tenant

- Database managers create and delete tenant databases, including a PostgreSQL schema-per-tenant manager and permission-controlled managers that create a database user per tenant — [v3 multi-database tenancy](https://tenancyforlaravel.com/docs/v3/multi-database-tenancy/), [v3 config](https://github.com/archtechx/tenancy/blob/3.x/assets/config.php)
- `DatabaseTenancyBootstrapper` constructs a connection to the tenant's own database — [v3 customizing databases](https://tenancyforlaravel.com/docs/v3/customizing-databases/)
- `tenants:migrate`, `tenants:rollback`, `tenants:seed`, `tenants:migrate-fresh`, `tenants:dump`, parallel migrations, and the `CreateDatabase`, `MigrateDatabase`, `SeedDatabase`, `DeleteDatabase` jobs operate on per-tenant databases — [v4 console commands](https://v4.tenancyforlaravel.com/console-commands)
- Resource syncing: "You only need this feature if you're using multi-database tenancy and need to sync specific resources (like users) between different tenants' databases" — [v3 synced resources](https://tenancyforlaravel.com/docs/v3/synced-resources-between-tenants/)
- Pending tenants exist because "a database may need to be created, migrated (potentially with hundreds of migrations)" — [v4 pending tenants](https://v4.tenancyforlaravel.com/pending-tenants)
- `DatabaseCacheBootstrapper` ("Separates cache by DB rather than by prefix"), `DisallowSqliteAttach` (stops tenant databases attaching other tenant databases) and the `$harden` check concern per-tenant databases. `DatabaseSessionBootstrapper` is used with both setups, including RLS — [v4 what's new](https://v4.tenancyforlaravel.com/version-4), [v4 bootstrappers](https://v4.tenancyforlaravel.com/bootstrappers), [v4 session scoping](https://v4.tenancyforlaravel.com/session-scoping)
- Session scoping in v3 is framed around per-tenant databases or Redis databases — [v3 session scoping](https://tenancyforlaravel.com/docs/v3/session-scoping/)

#### 4b. Features that apply equally to a shared schema

- Identification (all methods), cached lookup, the event system, queue tenancy, cache tags or prefixes, Redis prefixes, storage scoping, tenant configuration, maintenance mode, impersonation, commands: none of the sources above conditions these on separate databases.
- Single-database tenancy is a documented first-class mode: disable `DatabaseTenancyBootstrapper` and the database jobs and "You can still use the other tenancy bootstrappers to separate tenant caches, filesystems, etc." — [v3 single-database tenancy](https://tenancyforlaravel.com/docs/v3/single-database-tenancy/)
- Schema advice that comes with the shared-schema mode: unique indexes become `unique(['tenant_id', 'slug'])`; validation rules must be scoped — [v3 single-database tenancy](https://tenancyforlaravel.com/docs/v3/single-database-tenancy/)

#### 4c. The two RLS designs side by side (stancl v4 RLS versus go-tenancy)

| Aspect | stancl/tenancy v4 (what the sources say) | go-tenancy (README and sources) |
|---|---|---|
| Status | "still an experimental feature", on an untagged branch | the library's core |
| Where the tenant is set | `SELECT set_config(?, ?, false)`, session-level, executed when each PDO connects (write and read); `RESET` on revert — [bootstrapper source](https://github.com/archtechx/tenancy/blob/master/src/Bootstrappers/PostgresRLSBootstrapper.php) | `set_config(..., true)`, transaction-local, batched with `BEGIN` — `db.go` |
| Who is scoped | a dedicated non-owner database user on a `tenant` connection; "one user for *all* tenants, not for each tenant"; the central user owns the tables and "is expected to have BYPASSRLS" — [v4 PostgreSQL RLS](https://v4.tenancyforlaravel.com/postgres-rls), [master config](https://github.com/archtechx/tenancy/blob/master/assets/config.php) | one login role; the transaction switches into `tenant_app`; central access through `tenant_admin`; a restrictive policy denies the bare login role — `README.md` |
| Missing tenant | the policy compares against `current_setting('my.current_tenant')`; without `BYPASSRLS` a central query "fails with unrecognized configuration parameter"; a connection without a tenant is described as "mostly unusable" — [v4 PostgreSQL RLS](https://v4.tenancyforlaravel.com/postgres-rls) | `NULLIF(current_setting('app.tenant_id', true), '')` gives zero rows; `ErrNoTenant` is returned before the database is touched — `README.md`, `tenancy.go` |
| Which tables are covered | all tables related to `tenants` by foreign keys at any depth (`TableRLSManager`), or models using the single-database traits (`TraitRLSManager`, at most two levels); discovery is catalog-wide, with opt-out by column comment — [v4 PostgreSQL RLS](https://v4.tenancyforlaravel.com/postgres-rls) | every tenant table carries `tenant_id`; `Verify` checks the tables it is given — `README.md`, `db.go` |
| Policies | generated by `tenants:rls` from the schema, versioned by a hash in the policy name, `ENABLE` and `FORCE` by default — [v4 PostgreSQL RLS](https://v4.tenancyforlaravel.com/postgres-rls) | hand-written per the reference SQL in the README — `README.md` |
| Privileges | the RLS user gets full access except `TRUNCATE` and `TRIGGER`, which are revoked because "TRUNCATE isn't subject to RLS policies" — [v4 PostgreSQL RLS](https://v4.tenancyforlaravel.com/postgres-rls) | the reference SQL grants only `SELECT, INSERT, UPDATE, DELETE`; the security notes do not mention `TRUNCATE` — `README.md` |
| Referential integrity | "foreign key checks bypass RLS, so a reaction can be created for another tenant's comment"; validate such columns in the tenant context — [v4 PostgreSQL RLS](https://v4.tenancyforlaravel.com/postgres-rls) | not mentioned in the README |
| Unprotected tables | "Tables that don't have RLS policies are fully accessible (both read and write) from the tenant context too", including `tenants`, `domains` and the impersonation-token table — [v4 PostgreSQL RLS](https://v4.tenancyforlaravel.com/postgres-rls) | a table is checked only if passed to `Verify` — `db.go` |
| Verification | I found no runtime or startup check that RLS is enforced; `$harden` applies to multi-database connections — [v4 what's new](https://v4.tenancyforlaravel.com/version-4) | `Verify` at startup: superuser and `BYPASSRLS`, role membership, `ENABLE` and `FORCE`, policies for both roles, no `PUBLIC` policy, and a live probe — `db.go` |
| Managed platforms | "Laravel Cloud doesn't let you create a user with [BYPASSRLS]", so `$forceRls = false` is offered — [v4 PostgreSQL RLS](https://v4.tenancyforlaravel.com/postgres-rls) | central access is policy-based and needs no `BYPASSRLS` — `README.md` |

- PostgreSQL itself states the two rules behind Laravel's caveats: "Referential integrity checks, such as unique or primary key constraints and foreign key references, always bypass row security" and "Operations that apply to the whole table, such as TRUNCATE and REFERENCES, are not subject to row security" — [PostgreSQL row security policies](https://www.postgresql.org/docs/current/ddl-rowsecurity.html)
- Laravel's own performance advice for indirect policies: "This can lead to inefficient queries. To solve this, either add indices ... or shorten the paths by adding more foreign keys"; for recursive relationships "The easiest way to do this is to add a tenant_id column directly referencing the tenants table" — [v4 PostgreSQL RLS](https://v4.tenancyforlaravel.com/postgres-rls)
- Source conflict: the "What's new" page says "each tenant gets a new DB user", while the RLS page's config comment and the bootstrapper source use one shared RLS user for all tenants. The config comment and the code agree with each other; I treat the "What's new" sentence as imprecise — [v4 what's new](https://v4.tenancyforlaravel.com/version-4) versus [master config](https://github.com/archtechx/tenancy/blob/master/assets/config.php) and [bootstrapper source](https://github.com/archtechx/tenancy/blob/master/src/Bootstrappers/PostgresRLSBootstrapper.php)

### Inferences

#### Reading of the evidence

- The two libraries solved RLS from opposite ends. Laravel v4 keeps its "no code changes" model and moves the tenant into a session variable on a dedicated connection; go-tenancy made the transaction the unit of scope and added a default-deny for code that bypasses the package. Laravel's design needs the `RESET`-on-revert and connect-time hook machinery that go-tenancy's README says it measured as unsafe under pooling; go-tenancy's design gives up Laravel's automatic coverage of tables without `tenant_id`.
- In Laravel, code that sidesteps the package (uses the default or central connection) sees everything; in go-tenancy, code that sidesteps the package sees nothing because of the restrictive policy on the bare login role. This follows from the two designs, not from a source that compares them.
- Laravel's RLS documentation surfaces four failure modes that exist in any RLS design and that go-tenancy's README does not name: cross-tenant foreign-key references, table-wide operations such as `TRUNCATE`, tables without policies, and policies that error instead of filtering when the tenant is unset. The first three apply to go-tenancy as written: its reference grants are schema-wide with default privileges for future tables, so a new table is readable by `tenant_app` unless its migration adds RLS, and `Verify` only inspects named tables.
- Laravel's performance advice for indirect policies independently supports go-tenancy's choice to require `tenant_id` on every tenant table.

#### Feature-by-feature transfer matrix (my judgment; the Laravel features are sourced in section 2)

Verdicts: **Has** = go-tenancy already provides the database-access part. **Adapt (small)** = a small library-level addition is possible and in scope. **Recipe** = belongs in application code or documentation, no library API needed. **Out of scope** = Laravel-application concern. **Multi-DB only** = exists only because tenants have separate databases or schemas.

| Area | Feature | Needs a DB or schema per tenant? | Verdict for go-tenancy |
|---|---|---|---|
| Identification | Domain or custom-domain identification | No | Recipe: a `ResolverFunc` that looks the host up with `db.Central` |
| Identification | Subdomain identification | No | Has: `Subdomain(domain)` |
| Identification | Domain-or-subdomain combined mode | No | Has by composition: `Middleware` tries resolvers in order |
| Identification | Path identification | No | Has: `PathParam` |
| Identification | Header and cookie identification | No | Has: `Header`, `Cookie` (with `Validating`) |
| Identification | Query-parameter identification | No | Adapt (small): missing |
| Identification | Origin-header identification (v4) | No | Recipe: a `ResolverFunc` |
| Identification | Manual identification | No | Has: `WithTenant` |
| Identification | Cached tenant resolution | No | Recipe: applies to the application's lookup inside `Validating` |
| Identification | `$onFail` redirects, universal routes, early identification, middleware priority | No | Out of scope; the uniform 404 is a deliberate choice |
| Scoping | Tenant model, JSON data column, id generators | No | Out of scope: `TenantID` is an opaque string and the tenant directory belongs to the application |
| Scoping | Eloquent scoping traits, `withoutTenancy()` | No | Not needed: RLS scopes every statement, including raw queries |
| Scoping | Scoped validation rules | No | Not needed for the same reason |
| Scoping | Unique-index advice | No | Recipe: documentation only |
| Scoping | Tables related to a tenant only through another table | No | Not supported by go-tenancy's model; see recommendations 1(d) and 2 |
| Connections | Central versus tenant access | No | Has: `db.Central` and `db.Tx` |
| Connections | Run for several tenants, restore afterwards | No | Has: `ForEachTenant` (stops at the first error) |
| Connections | Tenant-aware commands and `tenants:run` | No | Out of scope beyond `ForEachTenant` |
| Verification | Check that isolation is really enforced | No | Has: `Verify`; see recommendation 2 for coverage |
| Lifecycle | Tenant creation and deletion pipelines | Yes | Multi-DB only; in a shared schema a tenant is a row in a central table |
| Lifecycle | Migrations, seeding, rollback, schema dump, parallel runs | Yes | Multi-DB only; migration runners are on go-tenancy's "deliberately absent" list |
| Lifecycle | Database managers and per-tenant database users | Yes | Multi-DB only |
| Lifecycle | Pending tenants | Yes | Multi-DB only |
| Lifecycle | Resource syncing | Yes | Multi-DB only |
| Lifecycle | Connection hardening (`$harden`) | Yes | Multi-DB only |
| Lifecycle | Domain records and events | No | Out of scope (tenant directory) |
| Lifecycle | Per-tenant maintenance mode | No | Recipe: store a status on the tenant row and reject it inside the `Validating` callback |
| Lifecycle | Tenant attribute encryption | No | Not applicable: go-tenancy keeps no per-tenant credentials |
| Events | Event system, listeners, job pipelines | Partly | Out of scope: the library has no lifecycle and no ambient state to hook |
| Queues | Tenant-aware jobs, central queues | No | Out of scope; the documented pattern is `tenancy.WithTenant(ctx, ...)` in the job handler |
| Services | Cache, Redis, sessions, file storage, mail, configuration, logging, URLs, broadcasting | Mostly no | Out of scope |
| Services | DNS and SSL | No | Not in the open-source package at all |
| Access | User impersonation | No | Out of scope (authentication) |
| Access | Bypass flags | No | Deliberately absent; `db.Central` is the explicit path |
| Testing | Test harness | No | Has more than Laravel's open-source package: `tenancytest` |
| Ecosystem | Package and framework integrations | No | Out of scope |

#### Recommendations (my judgment, ranked)

1. **Add security notes to the README, no code.** (a) Foreign-key checks bypass RLS, so a tenant can reference another tenant's parent row unless the schema stops it; a composite foreign key on `(tenant_id, parent_id)` referencing `parent(tenant_id, id)` makes the database enforce it. (b) `TRUNCATE` and `REFERENCES` are not subject to RLS; the reference SQL already omits them, and the note should say that this is required, not incidental. (c) Unique constraints must include `tenant_id`; the README currently mentions leading-`tenant_id` indexes only for performance. (d) A table is protected only if its migration adds `ENABLE`, `FORCE` and policies; the schema-wide grants make a forgotten table readable.
2. **Extend `Verify` with catalog-wide discovery.** Laravel's table manager lists every table and decides from the catalog which ones are tenant-related; go-tenancy's `Verify` checks only the tables it is named. An option that walks `pg_class` in the configured schema and reports tables that reference a verified table by foreign key but have no `tenant_id` column, and tables with no `FORCE` and no policy for the tenant role, would close the "forgotten table" hole that the README's own purpose for `Verify` ("turns the silent failure modes of row-level security into loud ones") describes.
3. **Add a `QueryParam` resolver.** It mirrors `Header` and `Cookie`, is a few lines, and fills the one identification method in v3 that go-tenancy lacks. Its documentation should carry the same client-controlled warning.
4. **Document recipes rather than adding APIs** for a custom-domain resolver (host lookup through `db.Central`), an origin-header resolver, and tenant status checks inside `Validating`.
5. **Leave the rest absent.** Events, bootstrapper analogues, a tenant model or store, a policy generator, service integrations, queue adapters, bypass flags and session-level settings all conflict with the README's "deliberately absent" list or with its measured reasons for transaction scope.
6. **Optional, only on a real need:** a continue-on-error mode for `ForEachTenant`. v4's `tenants:run` continues after a failing tenant and returns the first failure's exit code, and spatie 4.3.0 added an opt-in `--continue-on-error` — [v4 console commands](https://v4.tenancyforlaravel.com/console-commands), [spatie releases](https://github.com/spatie/laravel-multitenancy/releases)

### Gaps

- Nothing was measured. Statements about the cost of Laravel's indirect policies are Laravel's own; the advantages I attribute to go-tenancy's design follow from reading both, not from a benchmark.
- I could not determine whether Laravel v4's RLS mode has any enforcement check beyond `tenants:rls` itself, because the individual command source was not read and the testing page is missing.
- Whether go-tenancy's reference grants leave new tables readable before their migration adds policies is inferred from the README's `GRANT ... ON ALL TABLES` and `ALTER DEFAULT PRIVILEGES` statements plus the `Verify` signature; I did not run it.
- go-tenancy's own test suite may already cover some of the hazards in recommendation 1; I read the README and five source files only.

---

## 5. Which features are Laravel-application concerns that a Go database-access library should not take on?

### Takeaway

Most of the feature list is Laravel plumbing: bootstrappers that rewrite application configuration, routing mechanics, service integrations, authentication-based impersonation, artisan commands and the event pipelines that coordinate tenant provisioning. None of it has a place in go-tenancy, and the few ideas with a Go analogue (tenant propagation to background work, tenant status checks) are already covered by a documented pattern or by `Validating`.

### Cited Findings

- The package's stated purpose is to retrofit multi-tenancy onto an existing application with no code changes: "The actual application requiring very few changes to be made multi-tenant, ideally *zero* changes to the core logic being used on tenant pages" — [v4 introduction](https://v4.tenancyforlaravel.com/introduction/); the README headline is "You won't have to change a thing in your application's code" — [GitHub repository](https://github.com/archtechx/tenancy)
- Bootstrappers exist to switch Laravel components: "databases, caches, filesystems, queues, redis stores" — [tenancyforlaravel.com](https://tenancyforlaravel.com/). v4 adds mail, log channels, URL generation, broadcasting and search — [v4 bootstrappers](https://v4.tenancyforlaravel.com/bootstrappers)
- Bootstrappers are stateful singletons that mutate global configuration and must restore it. v4 replaced the persistent queue bootstrapper with a simpler default after a problem "when paired with Redis and RedisTenancyBootstrapper"; the page lists caveats for the persistent variant (it may not be combined with `RedisTenancyBootstrapper` on the Redis queue driver, and the worker must respond to `queue:restart`). The sentence explaining the original failure was cut off in my fetch, so its cause is unverified — [v4 bootstrappers](https://v4.tenancyforlaravel.com/bootstrappers), [v4 queue bootstrapper](https://v4.tenancyforlaravel.com/bootstrappers/queue)
- Routing features: universal routes, route cloning, early identification (controller constructor injection), tenant-aware URL generation, cross-domain redirects, the Vite bundler, the tenant asset controller — [v4 what's new](https://v4.tenancyforlaravel.com/version-4), [v3 optional features](https://tenancyforlaravel.com/docs/v3/optional-features/)
- Session handling depends on Laravel's session drivers and on "session forgery" between tenant domains — [v4 session scoping](https://v4.tenancyforlaravel.com/session-scoping)
- User impersonation logs a user into a Laravel auth guard — [v4 user impersonation](https://v4.tenancyforlaravel.com/features/user-impersonation)
- Integrations with Spatie packages, Horizon, Nova, Passport, Sanctum, Telescope, Livewire, Inertia, Sail, Scout and Fortify — [v4 documentation navigation](https://v4.tenancyforlaravel.com/version-4)
- Filament's documentation makes the same division explicit: "Queries made through Laravel's query builder rather than Eloquent do not apply model global scopes" and "Tenant scoping is not record authorization" — [Filament multi-tenancy docs](https://filamentphp.com/docs/5.x/users/tenancy)
- go-tenancy's README lists as "deliberately absent: ORM adapters, migration runners, per-tenant schemas/databases, session-level `SET`, and bypass flags" and states that the package "does not manage your schema" — go-tenancy `README.md`

### Inferences

#### Reading of the evidence

- A useful line separates what a framework must do because it is a long-lived process with global state (keep tenant context ambient, propagate it into services, restore it afterwards) from what a database-access library must do (make every statement carry the right scope and fail loudly otherwise). Every item in section 5's cited findings sits on the framework side of that line.
- Filament's warning about query-builder queries is the same weakness Laravel's single-database traits have. Both packages isolate at the ORM layer; go-tenancy isolates in the database, which removes that class of bug for raw SQL, sqlc-generated code and any future query library.
- "Automatic tenancy" in Laravel buys zero code changes at the price of implicit state. go-tenancy's explicit `db.Tx` callback and `tenancy.Tx` parameter type buy compile-time and runtime guarantees at the price of one call per unit of work. A Laravel-style "make the pool tenant-aware" feature would move go-tenancy to the unsafe side of its own design notes.

#### Thin Go analogues worth a documented recipe (none needs library code)

- Propagating the tenant into background work: the README already documents `tenancy.WithTenant(ctx, job.TenantID)`; adapters for specific Go queue libraries would be new dependencies for little gain.
- Per-tenant cache keys: an application concern; the README's HTTP-caching note (`Vary`) is the only piece that touches the library's own surface.
- Tenant status (maintenance, suspension, plan): reject inside the `Validating` callback, which already runs a central query per request.
- Logging and tracing with a tenant tag: read `tenancy.FromContext(ctx)` in the application's logger; the library already exposes it.

#### Recommendations (my judgment)

- Do not take on any of: cache, Redis, session, storage, mail, configuration or log scoping; routing helpers; impersonation; events or pipelines; a tenant model; artisan-style commands; framework integrations.
- Keep the README's "deliberately absent" list as the policy of record, and add one sentence to it naming the Laravel concerns so that future comparisons do not reopen them.
- Where an application-level concern interacts with isolation, document it under "Security notes" instead of building it in (this is what recommendations 1 and 4 in section 4 do).

### Gaps

- Whether specific Go web frameworks or libraries would want adapters was outside this research.
- Sponsor-only Laravel guides may contain additional application-level features I could not see.
