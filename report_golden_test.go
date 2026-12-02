package tenancy

// Golden texts: what Verify and VerifyAll return for the fixtures in
// verify_test.go. The tests hold the package to them, line for line and
// in order: a caller reads this text, and a pipeline archives each line
// as a Finding's Message. Change one on purpose, and say where in the
// commit that does.
//
// Most were recorded on main before a finding was anything but a line of
// the error, at 705290f (whose code is main's 625219f). verifyErrorText
// then lost one line, and noCentralGrantText and noCentralSetText were
// added, in the commit that reads the roles before any role switch:
// before it, a login that could not switch into the central role got the
// scope error and nothing else. The fixtures became snapshots, judged by
// the rules without a database, when verification was split into reading
// and judging; the texts did not change. Then, with v0.2.0: the deny for
// the login must cover every command, the probes measure with EXISTS
// rather than counts, the tenant column can be named, and before
// PostgreSQL 15 a view's fix is the REVOKE, security_invoker not existing
// there yet.

const verifyErrorText = `tenancy: verify: the server is PostgreSQL 16.0, older than 16.5, the release that fixed CVE-2024-10976: on it a query planned under one role and reused under another can keep the first role's policies; this package switches roles in every transaction on connections that cache plans, so a tenant transaction can run under the central policies and read every row (upgrade to 16.5 or newer)
tenancy: verify: role "tenant_app" is not granted to "app_user"; SET ROLE will fail at runtime
tenancy: verify: role "tenant_admin" has BYPASSRLS, which bypasses every row-level security policy in each transaction that switches into it (ALTER ROLE tenant_admin NOBYPASSRLS)
tenancy: verify: the central role "tenant_admin" reaches the tenant role "tenant_app", so the central policies apply inside every tenant transaction and a tenant reads every row (REVOKE tenant_admin FROM tenant_app)
tenancy: verify: table "ghost" does not exist
tenancy: verify: "peek" is not a table
tenancy: verify: role "tenant_app" can TRUNCATE events, which no row-level security policy filters: one statement empties it of every tenant's rows (REVOKE TRUNCATE ON events FROM tenant_app)
tenancy: verify: role "app_user" holds the privileges of the owner of events, "postgres", and an owner can switch its protection off (REVOKE postgres FROM app_user)
tenancy: verify: row level security is not enabled on table "events" (ALTER TABLE events ENABLE ROW LEVEL SECURITY)
tenancy: verify: row level security is not forced on table "events" (ALTER TABLE events FORCE ROW LEVEL SECURITY)
tenancy: verify: row level security is not enabled on partition "public.events_a" of table "events" (ALTER TABLE public.events_a ENABLE ROW LEVEL SECURITY)
tenancy: verify: role "tenant_app" owns public.events_b, and an owner can switch its protection off (ALTER TABLE public.events_b OWNER TO a role that runs no request code)
tenancy: verify: row level security is not forced on partition "public.events_b" of table "events" (ALTER TABLE public.events_b FORCE ROW LEVEL SECURITY)
tenancy: verify: table "events" has no policy for role "tenant_admin", so the role sees nothing (CREATE POLICY ... TO tenant_admin)
tenancy: verify: table "events" has a policy bound TO PUBLIC, which applies to every role and defeats tenant isolation
tenancy: verify: table "events" has no restrictive policy that denies the login role "app_user" every command: a query that skips the role switch matches the permissive policies through membership and reads every row (CREATE POLICY bare_login_deny ON events AS RESTRICTIVE TO app_user USING (false) WITH CHECK (false))
tenancy: verify: reading rows of table "countless": boom
tenancy: verify: table "events": the tenant role sees other tenants' rows as an existing tenant; a policy does not limit it to the tenant
tenancy: verify: table "events": the tenant role sees rows for an unknown tenant
tenancy: verify: table "nocolumn" has no tenant_id column; Verify assumes the reference schema (VerifyOptions.TenantColumn names another)`
const verifyAllErrorText = `tenancy: verify: the server is PostgreSQL 11.22, and no release of its major version fixes CVE-2024-10976: on it a query planned under one role and reused under another can keep the first role's policies; this package switches roles in every transaction on connections that cache plans, so a tenant transaction can run under the central policies and read every row (upgrade to 12.21 or newer, the oldest release that has the fix)
tenancy: verify: role "app_user" is a superuser, which bypasses every row-level security policy; connect as a non-superuser role
tenancy: verify: role "app_user" has BYPASSRLS, which bypasses every row-level security policy
tenancy: verify: role "tenant_app" is a superuser, which bypasses every row-level security policy in each transaction that switches into it (ALTER ROLE tenant_app NOSUPERUSER)
tenancy: verify: the central role "tenant_admin" reaches the tenant role "tenant_app", so the central policies apply inside every tenant transaction and a tenant reads every row (REVOKE tenant_admin FROM tenant_app)
tenancy: verify: schema "audit" does not exist
tenancy: verify: "memberz" is listed as shared but matches no table in the verified schemas
tenancy: verify: "plans" is listed as shared and names a table in 2 schemas (billing, public); qualify it as schema.table
tenancy: verify: role "tenant_admin" owns public.invoice_names, and an owner can switch its protection off (ALTER TABLE public.invoice_names OWNER TO a role that runs no request code)
tenancy: verify: row level security is not enabled on table "public.invoices" (ALTER TABLE public.invoices ENABLE ROW LEVEL SECURITY)
tenancy: verify: row level security is not forced on table "public.invoices" (ALTER TABLE public.invoices FORCE ROW LEVEL SECURITY)
tenancy: verify: table "public.invoices" has no policy for role "tenant_app", so the role sees nothing (CREATE POLICY ... TO tenant_app)
tenancy: verify: table "public.invoices" has no policy for role "tenant_admin", so the role sees nothing (CREATE POLICY ... TO tenant_admin)
tenancy: verify: table "public.invoices" has a policy bound TO PUBLIC, which applies to every role and defeats tenant isolation
tenancy: verify: table "public.invoices" has no restrictive policy that denies the login role "app_user" every command: a query that skips the role switch matches the permissive policies through membership and reads every row (CREATE POLICY bare_login_deny ON public.invoices AS RESTRICTIVE TO app_user USING (false) WITH CHECK (false))
tenancy: verify: role "tenant_admin" can TRUNCATE public.tenants, which no row-level security policy filters: one statement empties it of every tenant's rows (REVOKE TRUNCATE ON public.tenants FROM tenant_admin)
tenancy: verify: view "public.invoice_names" is readable by the tenant role but runs under its owner's rights, above the row-level security of the tenant tables it reads (REVOKE SELECT ON public.invoice_names FROM tenant_app)
tenancy: verify: materialized view "public.invoice_snapshot" is readable by the tenant role; it stores a snapshot taken under its owner's rights, which no policy filters (REVOKE SELECT ON public.invoice_snapshot FROM tenant_app)`

var probeErrorTexts = [...]string{
	`tenancy: verify: table "widgets": reading a probe tenant: boom`,
	`tenancy: verify: table "widgets": probing as the tenant role: boom`,
	`tenancy: verify: table "widgets": probing as an unknown tenant: boom`,
}

const noCentralGrantText = `tenancy: verify: role "tenant_admin" is not granted to "app_user"; SET ROLE will fail at runtime`

const noCentralSetText = `tenancy: verify: role "tenant_admin" is granted to "app_user" without the SET option; SET ROLE will fail at runtime (GRANT tenant_admin TO app_user WITH SET TRUE)`
