package tenancy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// defaultSchema is what an empty VerifyOptions.Schemas means: the
// reference schema.
const defaultSchema = "public"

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
// policy, that no policy applies to PUBLIC, and that a restrictive policy
// applies to the login role: without one, a query that skips the role
// switch matches the permissive policies through membership and reads every
// row. It also checks that the login role is neither a superuser nor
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
// visible row count must equal the central count, and with an unknown
// tenant identifier it must be zero. Empty tables skip the dynamic probe:
// there is nothing to prove against. A table whose rows the central role
// cannot count is reported as such, and the checks go on.
//
// Verify assumes the reference schema's tenant_id column, and it only
// reads: it never writes to your tables.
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
// The report is nil when the run stopped on a read that failed; the error
// then says what stopped it. Otherwise the findings that are not passes
// are the lines of the error, in its order.
func (db *DB) VerifyWithReport(ctx context.Context, tables ...string) (*Report, error) {
	if len(tables) == 0 {
		return nil, errors.New("tenancy: verify: no tables given")
	}

	v := verifier{cfg: db.cfg, started: time.Now(), tables: slices.Clone(tables), findings: []Finding{}}
	return db.verify(ctx, &v, func() error {
		for _, table := range tables {
			t := parseTable(table)
			total, err := v.checkTable(ctx, t)
			if err != nil {
				return err
			}
			if total > 0 {
				v.held = append(v.held, t)
			}
		}
		return nil
	})
}

// VerifyOptions configures VerifyAll.
type VerifyOptions struct {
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
// Like Verify, VerifyAll assumes the reference schema's tenant_id column
// and only reads. It does not examine foreign tables, or anything outside
// Schemas.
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
// The report is nil when the run stopped on a read that failed; the error
// then says what stopped it. Otherwise the findings that are not passes
// are the lines of the error, in its order.
func (db *DB) VerifyAllWithReport(ctx context.Context, opts VerifyOptions) (*Report, error) {
	schemas := opts.Schemas
	if len(schemas) == 0 {
		schemas = []string{defaultSchema}
	}

	v := verifier{
		cfg:      db.cfg,
		started:  time.Now(),
		schemas:  slices.Clone(schemas),
		shared:   slices.Clone(opts.Shared),
		findings: []Finding{},
	}
	return db.verify(ctx, &v, func() error {
		return v.checkCatalog(ctx, schemas, opts.Shared)
	})
}

// verify runs one verification. The roles are read first, in a
// transaction that switches into none: a login that cannot switch into
// the central role is told so by the findings, where a central
// transaction would have answered with the refusal and nothing else. When
// the login can switch, the catalog is read through the central role,
// and the probes on the tables that hold rows follow.
func (db *DB) verify(ctx context.Context, v *verifier, catalog func() error) (*Report, error) {
	if err := db.unscoped(ctx, func(tx pgx.Tx) error {
		v.tx = tx
		return v.checkLogin(ctx)
	}); err != nil {
		// The catalog checks prefix their own failures with
		// "tenancy: verify"; a transaction that could not begin, be scoped
		// or commit carries its own "tenancy:" context. Wrapping here
		// would prefix either a second time.
		return nil, err
	}
	if !v.centralSwitch {
		// Nothing more can be read: every catalog check runs as the
		// central role. The findings that say why are the report.
		return v.report(), errors.Join(v.problems...)
	}
	if err := db.Central(ctx, func(tx pgx.Tx) error {
		v.tx = tx
		return catalog()
	}); err != nil {
		// Not wrapped, for the reason above.
		return nil, err
	}
	return db.prove(ctx, v)
}

// verifier carries one verification's state: the transaction the checks
// read through — the login's own at first, then the central one — the
// configured roles, the role the connection logged in as, and what has
// been found so far.
type verifier struct {
	tx  pgx.Tx
	cfg Config

	// centralSwitch says whether the login can switch into the central
	// role, as the catalog reports it. Until the roles are read it is
	// false, and no catalog check runs when it stays so.
	centralSwitch bool

	// started is when the verification began.
	started time.Time
	// tables are the tables Verify was named; schemas and shared are the
	// schemas VerifyAll was given, the default included, and its shared
	// entries.
	tables          []string
	schemas, shared []string

	// login is the role the connection logged in as. Switching roles
	// leaves it unchanged.
	login roleName

	// roles maps each of the three roles' names to what the catalog says
	// of it: the name as SQL needs it, and whether it stands above every
	// policy.
	roles map[string]roleInfo

	// serverVersionNum is the server's version as server_version_num
	// reports it: the major version times 10000, plus the minor release.
	serverVersionNum int

	// problems are the faults and the checks that could not decide, in
	// the order the error joins them. findings holds each of them too,
	// beside the checks that passed: fail and errored add to both, so the
	// error and the report cannot disagree.
	problems []error
	findings []Finding

	// held are the tenant tables that hold rows. The probes that prove
	// them follow the catalog checks, each in its own transaction.
	held []tableRef
}

// pass records a check that held on object, as far as role is concerned.
func (v *verifier) pass(check Check, object string, role Role) {
	v.findings = append(v.findings, Finding{Check: check, Object: object, Role: role, Outcome: OutcomePass})
}

// fail records a check that found a fault. problem is the finding's line
// of the error, and its Message.
func (v *verifier) fail(check Check, object string, role Role, problem error) {
	v.record(check, object, role, OutcomeFail, problem)
}

// errored records a check that could not decide, with the read's error:
// one that could not run never reads as one that passed.
func (v *verifier) errored(check Check, object string, role Role, problem error) {
	v.record(check, object, role, OutcomeError, problem)
}

func (v *verifier) record(check Check, object string, role Role, outcome Outcome, problem error) {
	v.problems = append(v.problems, problem)
	v.findings = append(v.findings, Finding{Check: check, Object: object, Role: role, Outcome: outcome, Message: problem.Error()})
}

// verdict records the outcome of one check: a pass when problem is nil,
// and the fault otherwise.
func (v *verifier) verdict(check Check, object string, role Role, problem error) {
	if problem == nil {
		v.pass(check, object, role)
		return
	}
	v.fail(check, object, role, problem)
}

// when is the finding for a check whose fault is present — a superuser,
// a TRUNCATE grant — and nil when it is not.
func when(present bool, format string, args ...any) error {
	if !present {
		return nil
	}
	return fmt.Errorf(format, args...)
}

// report is what the verification found: the run's header from what it
// was asked and read, and every check with its outcome.
func (v *verifier) report() *Report {
	r := &Report{
		Time:        v.started.UTC(),
		Login:       v.login.name,
		TenantRole:  v.cfg.TenantRole,
		CentralRole: v.cfg.CentralRole,
		Setting:     v.cfg.Setting,
		Tables:      v.tables,
		Schemas:     v.schemas,
		Shared:      v.shared,
		Findings:    v.findings,
	}
	if v.serverVersionNum > 0 {
		r.Server = serverRelease(v.serverVersionNum)
	}
	return r
}

// prove runs the probes on the tables that hold rows, then joins
// everything the verification found into the error it returns, beside the
// report of it.
func (db *DB) prove(ctx context.Context, v *verifier) (*Report, error) {
	sentinel := TenantID(fmt.Sprintf("tenancy-verify-%d", time.Now().UnixNano()))
	for _, t := range v.held {
		db.probeTable(ctx, v, t, sentinel)
	}
	return v.report(), errors.Join(v.problems...)
}

// tableRef is one table as the checks address it. The fields are separate
// because a name read from the catalog is not a string to parse again:
// plain matches the table's policies once the lookup has said which
// schema they are in, ident is the SQL identifier its rows are counted
// through, lookup is what to_regclass resolves, and name is how findings
// refer to it.
type tableRef struct {
	name   string
	plain  string
	ident  string
	lookup string
}

// splitName splits a table argument at its last dot into the schema it
// names and the plain table name; a plain name has an empty schema.
func splitName(name string) (schema, plain string) {
	schema, plain = "", name
	if dot := strings.LastIndex(name, "."); dot >= 0 {
		schema, plain = name[:dot], name[dot+1:]
	}
	return schema, plain
}

// parseTable reads a table argument the way Verify always has: plain or
// schema-qualified, split at the last dot.
func parseTable(table string) tableRef {
	_, plain := splitName(table)
	return tableRef{
		name:   table,
		plain:  plain,
		ident:  pgx.Identifier(strings.Split(table, ".")).Sanitize(),
		lookup: table,
	}
}

// queryAll collects one value per row of query, scanning each with scan.
// Any failure — the query's, a row's, or the driver's after the last row —
// returns with the verify prefix, so it is never mistaken for an empty
// answer.
func queryAll[T any](ctx context.Context, tx pgx.Tx, sql string, scan func(pgx.Rows) (T, error), args ...any) ([]T, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("tenancy: verify: %w", err)
	}
	defer rows.Close()

	var out []T
	for rows.Next() {
		value, err := scan(rows)
		if err != nil {
			return nil, fmt.Errorf("tenancy: verify: %w", err)
		}
		out = append(out, value)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("tenancy: verify: %w", err)
	}
	return out, nil
}
