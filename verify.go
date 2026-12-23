package tenancy

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// defaultSchema is what an empty VerifyOptions.Schemas means: the
// reference schema.
const defaultSchema = "public"

// defaultTenantColumn is what an empty VerifyOptions.TenantColumn means:
// the reference schema's column.
const defaultTenantColumn = "tenant_id"

// Verify checks that the database actually enforces tenancy, and reports
// every problem it finds in a single error. Run it at startup or from a
// health check: it turns the silent failure modes of row-level security
// into loud ones — a superuser or BYPASSRLS connection, a table without
// ENABLE or FORCE ROW LEVEL SECURITY, a policy bound to PUBLIC, roles that
// were never granted to the login user, a policy expression that does
// not read the configured session setting, or a server release that
// predates the CVE-2024-10976 fixes.
//
// For each named table (plain or schema-qualified) it checks that the table
// exists, that row-level security is enabled and forced — on a partitioned
// table, on every partition of it as well, since the flags on the table do
// not reach them — that the tenant and central roles each have at least one
// permissive policy that applies to them, directly or through a role they
// belong to, that no permissive policy applies to PUBLIC, that every
// policy the tenant role matches reads the configured setting in its USING
// and its WITH CHECK — permissive policies are OR'ed, so one that does not
// hands over every row it lets through — and that a restrictive policy
// denies the login role every command: without one, a login that inherits
// the configured roles matches the permissive policies through membership
// and reads every row. A partition's own policies are held to the same
// rules, since a partition queried by name answers with them.
// It also checks that a connection starts as the login itself, not as a
// role a role default or the connection string names; that the login
// inherits neither configured role; that the login role is neither a superuser nor
// BYPASSRLS and can switch into both configured roles — a membership
// granted without the SET option is reported on PostgreSQL 16 and newer,
// where the server refuses the switch; that neither configured role is a
// superuser or BYPASSRLS, since a transaction runs as the role it switches
// into; that the tenant role does not hold the central role's privileges,
// which would carry the central policies into every tenant transaction;
// and that the login role and both configured roles neither hold TRUNCATE
// on the table — no policy filters it — nor own it or hold the privileges
// of its owner, which can switch its protection off.
// On a partitioned table the last two are required of every partition too.
// The server itself must carry the fixes for CVE-2024-10976 — 17.1, 16.5,
// 15.9, 14.14, 13.17 or 12.21 — since every transaction here switches
// roles on a connection that caches plans; PostgreSQL 11 and older, which
// never received the fix, are reported as well.
// Finally, for tables that contain rows it proves the wiring end to end:
// under the tenant role with an existing tenant's identifier set, the
// tenant must see a row of its own and none of another tenant's, and with
// an identifier no tenant has — built for the tenant column's type, so a
// policy that casts the setting accepts it — it must see none. Each probe
// reads with EXISTS, never a count. Empty tables skip the probes: there is
// nothing to prove against, and the policy rules above are what judge
// them. A table the central role cannot read is reported as such, and the
// checks go on.
//
// The probes read the tenant_id column unless VerifyOptions.TenantColumn
// names another; Verify only reads, and never writes to your tables. Every
// check can be skipped or downgraded to a warning with VerifyOptions.
//
// Verify examines only the tables it is named; one that no call names is
// not examined at all, and neither is any view. VerifyAll takes the list
// from the catalog instead and checks every table, view and materialized
// view in a schema.
//
// The roles are read before anything else, and before any role switch. If
// the login cannot switch into the central role, Verify reports that and
// stops: every other check reads through the central role, which would
// answer with its refusal and nothing else.
//
// For the same checks as a report a pipeline can archive, see
// VerifyWithReport.
func (db *DB) Verify(ctx context.Context, tables ...string) error {
	_, err := db.VerifyWithReport(ctx, tables...)
	return err
}

// VerifyWithReport runs Verify and returns what it found as a Report
// beside the error Verify returns: the same error, so a caller that looks
// no further than it fails the same way, and for the caller that archives
// the report every check that ran, passes included. Verify is this method
// with the report dropped.
//
// The roles are read first, in a transaction that switches into none.
// When the login cannot switch into the central role, the run ends there
// and returns those findings, the report beside them.
//
// The report is nil when the roles could not be read; the error then
// says what stopped it. A run that read the roles but not the catalog
// returns the report of the role checks, with a catalog_read finding.
// Otherwise the findings that are neither passes nor warnings are the
// lines of the error, in its order.
func (db *DB) VerifyWithReport(ctx context.Context, tables ...string) (*Report, error) {
	if len(tables) == 0 {
		return nil, errors.New("tenancy: verify: no tables given")
	}
	return db.VerifyAllWithReport(ctx, VerifyOptions{Tables: tables})
}

// errVerifyCentralPool is what Verify returns for a DB with a central
// pool, whose roles it cannot judge yet.
var errVerifyCentralPool = errors.New("tenancy: verify: a DB with WithCentralPool cannot be verified yet")

// VerifyOptions configures a verification.
type VerifyOptions struct {
	// Tables, when set, verifies these tables — plain or
	// schema-qualified — as Verify does, instead of every table in
	// Schemas; Schemas and Shared are then not read.
	Tables []string

	// Schemas lists the schemas to verify: every table, view and
	// materialized view in them is examined. Empty means public, the
	// reference schema.
	Schemas []string

	// Shared lists the tables in those schemas that hold no tenant rows —
	// a tenants directory, a members table, feature flags — and so carry
	// no tenant policies. They are exempt from the tenant checks;
	// everything else in Schemas is held to them.
	//
	// A name is plain or schema-qualified, as for Verify. A plain name
	// exempts the table of that name. When more than one verified schema
	// has a table of that name, the entry exempts neither and is
	// reported, so it can be qualified. An entry that matches no table is
	// reported too: a list that exempts nothing has drifted.
	Shared []string

	// TenantColumn is the column that holds the tenant identifier, which
	// the probes read. Empty means tenant_id, the reference schema's.
	TenantColumn string

	// Skip lists checks that run without recording anything: no pass,
	// no fault, no line of the error.
	Skip []Check

	// Severity downgrades a check's faults to warnings: recorded in the
	// report with OutcomeWarn, and left out of the error. A check not
	// listed is SeverityError.
	Severity map[Check]Severity

	// Rules are checks of your own, run after the package's on what the
	// run read. Their findings follow the package's.
	Rules []Rule

	// OnFinding, when set, is called with every finding in the report,
	// in order, once the run has judged them: a hook for logs and metrics
	// that need no report.
	OnFinding func(Finding)
}

// VerifyAll checks that the database enforces tenancy on every table in
// the configured schemas, not only on the ones a call remembers to name.
//
// Verify takes a list, and a list drifts. A tenant table that is missing
// from its migration and from the call is readable by every tenant
// through the tenant role — under the reference grants, which are
// schema-wide with default privileges, that is every table a later
// migration adds — and nothing reports it. VerifyAll reads the list from
// the catalog instead. Each table in Schemas is either listed in Shared
// or is checked exactly as Verify checks it, the end-to-end probes
// included, and every problem is reported in a single error.
//
// A partition is part of the table it belongs to, not a table of its own:
// it is shared when that table is shared, and a shared entry naming only
// a partition matches no table. The checks on the table still reach it.
// ENABLE and FORCE ROW LEVEL SECURITY on a partitioned table do not reach
// its partitions, and a partition queried by name answers with its own
// flags alone, so every partition must carry them too. What a tenant
// reads through the table stays the table's policies.
//
// A view runs under its owner's rights unless it is a security invoker
// view, so a view over tenant tables owned by a superuser — the usual
// migration role — hands their rows to anyone granted SELECT on it, and
// the reference grants that to the tenant role. Every view the tenant
// role can read that is built on a tenant table, directly or through
// other views, must therefore carry security_invoker = true. A view over
// shared tables is not affected, whoever owns it.
//
// A materialized view is a snapshot taken under its owner's rights, and
// no policy filters it afterwards: on PostgreSQL 17 it cannot even be
// given row-level security of its own. The tenant role must therefore
// hold no SELECT on any materialized view in Schemas, whatever it is
// built on. The finding names the REVOKE.
//
// The roles are checked as Verify checks them, and the server must carry
// the fixes for CVE-2024-10976 just as it must there. Beyond that, every
// relation in Schemas must leave the login role and both configured roles
// with nothing its policies do not allow: none may hold TRUNCATE on it,
// own it, or hold the privileges of its owner. That reaches the shared
// tables, the partitions — a partition can be named, so it counts on its
// own — the views and the materialized views.
//
// A shared table is exempt from the tenant checks, not from the roles:
// the tenant role must not be able to write it, since no policy keeps a
// write there inside one tenant.
//
// Like Verify, VerifyAll reads the tenant column VerifyOptions names and
// only reads. It does not examine foreign tables, or tables and views
// outside Schemas; large_object_privilege checks PostgreSQL large objects
// database-wide, since large objects belong to no schema.
//
// For the same checks as a report a pipeline can archive, see
// VerifyAllWithReport.
func (db *DB) VerifyAll(ctx context.Context, opts VerifyOptions) error {
	_, err := db.VerifyAllWithReport(ctx, opts)
	return err
}

// VerifyAllWithReport runs VerifyAll and returns what it found as a
// Report beside the error VerifyAll returns, as VerifyWithReport does for
// Verify: the same error, and every check that ran with its outcome. The
// roles are read first as well, and the run ends with their findings when
// the login cannot switch into the central role.
//
// The report is nil when the roles could not be read; the error then says
// what stopped it. A run that read the roles but not the catalog returns
// the report of the role checks, with a catalog_read finding that says
// what stopped the rest. Otherwise the findings that are not passes or
// warnings are the lines of the error, in its order.
func (db *DB) VerifyAllWithReport(ctx context.Context, opts VerifyOptions) (*Report, error) {
	if db.opts.centralPoolSet {
		return nil, errVerifyCentralPool
	}
	if len(opts.Tables) > 0 && (len(opts.Schemas) > 0 || len(opts.Shared) > 0) {
		return nil, errors.New("tenancy: verify: VerifyOptions.Tables cannot be combined with Schemas or Shared")
	}
	run := verifyRun{started: time.Now(), opts: opts}
	if len(opts.Tables) > 0 {
		run.tables = slices.Clone(opts.Tables)
		return db.verify(ctx, run, func(ctx context.Context, s *snapshot, tx pgx.Tx) error {
			return s.loadTables(ctx, tx, opts.Tables)
		})
	}
	schemas := opts.Schemas
	if len(schemas) == 0 {
		schemas = []string{defaultSchema}
	}
	run.schemas, run.shared = slices.Clone(schemas), slices.Clone(opts.Shared)
	return db.verify(ctx, run, func(ctx context.Context, s *snapshot, tx pgx.Tx) error {
		return s.loadSchemas(ctx, tx, schemas, opts.Shared)
	})
}

// verify runs one verification: it reads, then it judges. The roles are
// read first, in a transaction that switches into none: a login that
// cannot switch into the central role is told so by the findings, where a
// central transaction would have answered with the refusal and nothing
// else. When the login can switch, the catalog is read through the
// central role, and the probes on the tables that hold rows follow. Then
// the rules judge everything that was read.
func (db *DB) verify(ctx context.Context, run verifyRun, load func(context.Context, *snapshot, pgx.Tx) error) (*Report, error) {
	s := &snapshot{cfg: db.cfg, column: run.opts.TenantColumn}
	if s.column == "" {
		s.column = defaultTenantColumn
	}
	if err := db.unscoped(ctx, func(tx pgx.Tx) error {
		return s.loadRoles(ctx, tx)
	}); err != nil {
		// A read's failure carries "tenancy: verify"; a transaction that
		// could not begin, be scoped or commit carries its own "tenancy:"
		// context. Wrapping here would prefix either a second time.
		return nil, err
	}
	if central := s.roles.central(); central.member && central.canSet {
		readErr := db.CentralWithOptions(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
			if err := load(ctx, s, tx); err != nil {
				return err
			}
			s.runRules(ctx, tx, run.opts.Rules)
			return nil
		})
		if readErr != nil {
			// What the roles said is still judged, and the report says
			// what stopped the rest.
			s.catalog, s.custom = nil, nil
			e := evaluate(s, run.opts)
			e.errored(CheckCatalogRead, "", RoleCentral, readErr)
			return run.finish(s, e)
		}
		db.probe(ctx, s)
	}
	// Otherwise nothing more can be read: every catalog check runs as
	// the central role. The findings that say why are the report.
	return run.finish(s, evaluate(s, run.opts))
}

// finish builds the report and the error from what the rules found, and
// hands each finding to OnFinding.
func (run verifyRun) finish(s *snapshot, e *evaluation) (*Report, error) {
	if run.opts.OnFinding != nil {
		for _, f := range e.list {
			run.opts.OnFinding(f)
		}
	}
	return run.report(s, e.list), errors.Join(e.problems...)
}

// verifyRun is what one verification was asked: when it began, and the
// tables, or the schemas and shared entries, it was given.
type verifyRun struct {
	started         time.Time
	opts            VerifyOptions
	tables          []string
	schemas, shared []string
}

// report is what the verification found: the run's header from what it
// was asked and read, and every check with its outcome.
func (run verifyRun) report(s *snapshot, findings []Finding) *Report {
	r := &Report{
		Version:     ReportVersion,
		Time:        run.started.UTC(),
		Login:       s.roles.login.name,
		TenantRole:  s.cfg.TenantRole,
		CentralRole: s.cfg.CentralRole,
		Setting:     s.cfg.Setting,
		Tables:      run.tables,
		Schemas:     run.schemas,
		Shared:      run.shared,
		Findings:    findings,
	}
	if s.roles.server > 0 {
		r.Server = serverRelease(s.roles.server)
	}
	for _, f := range findings {
		switch f.Outcome {
		case OutcomePass:
			r.Summary.Pass++
		case OutcomeFail:
			r.Summary.Fail++
		case OutcomeWarn:
			r.Summary.Warn++
		case OutcomeError:
			r.Summary.Error++
		}
	}
	return r
}
