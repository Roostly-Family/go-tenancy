package tenancy

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// A verification runs in three stages. It reads what it needs from the
// catalog into a snapshot (this file), measures the tables that hold rows
// with the end-to-end probes (also here, since they read too), and then
// judges the snapshot with pure rules (verifyrules.go) that touch no
// database. Every read happens before any judgment, so a rule can be
// tested on a snapshot built by hand, and a read that fails stops the run
// before anything is judged.

// snapshot is everything one verification read: the roles, and — when the
// login can switch into the central role — the catalog and the probes.
type snapshot struct {
	cfg         Config
	centralPool bool
	roles       roleSnapshot

	// column is the tenant column the probes read: VerifyOptions'
	// TenantColumn, tenant_id by default.
	column string

	// custom is what the caller's rules reported, in order.
	custom []customFinding

	// catalog is nil when the run ended at the roles: every catalog read
	// runs as the central role, which the login could not switch into.
	catalog *catalogSnapshot
}

// roleSnapshot is what the catalog says of the login and the two roles
// the transactions switch into.
type roleSnapshot struct {
	// server is server_version_num: the major version times 10000, plus
	// the minor release.
	server int

	// login is the role the connection logged in as. Switching roles
	// leaves it unchanged.
	login                   roleName
	loginSuper, loginBypass bool

	// current is the role a connection runs as before any switch:
	// the login, unless a role default (ALTER ROLE ... SET role) or a
	// role option in the connection string names another.
	current                     roleName
	currentSuper, currentBypass bool

	// switched are the tenant role and the central role, in that order.
	switched [2]switchedRole

	// tenantReachesCentral says whether the tenant role holds the central
	// role's privileges, and with them the central policies.
	tenantReachesCentral bool

	// centralLogin, loginReachesCentral, and tenantReachesCentralLogin
	// are populated when WithCentralPool is used.
	centralLogin              roleName
	loginReachesCentral       bool
	tenantReachesCentralLogin bool
}

// switchedRole is one of the roles the transactions switch into, and what
// the catalog says of it and of the login's membership in it.
type switchedRole struct {
	actingRole
	quoted        string
	member        bool // the login is a member
	canSet        bool // that membership allows the switch
	inherited     bool // the login holds the role's privileges without switching
	super, bypass bool
}

// above says whether the role stands above every policy.
func (r switchedRole) above() bool { return r.super || r.bypass }

// central is the central role's entry.
func (r *roleSnapshot) central() switchedRole { return r.switched[1] }

// catalogSnapshot is what the central role read of the relations under
// verification.
type catalogSnapshot struct {
	// all is set for VerifyAll, which verifies schemas; Verify verifies
	// the tables it was named.
	all bool

	// named are the tables Verify was named, in order, each with the
	// relation its name resolved to; nil for a name that resolved to
	// none.
	named []namedTable

	// schemas are the schemas VerifyAll was asked for, the default
	// included, and existing those of them the catalog has.
	schemas, existing []string
	shared            []string

	// rels are the relations in the verified schemas, by schema and name
	// (VerifyAll), or the tables Verify was named that resolved. byOID
	// holds them and every partition below them.
	rels    []*relation
	byOID   map[uint32]*relation
	inScope map[uint32]bool // the oids of rels, built on first use

	// reaches maps each view to every relation its definition reads; nil
	// when no view needed the walk.
	reaches map[uint32][]uint32

	// exempt are the tables Shared exempts from the tenant checks, and
	// entries what came of each Shared entry (VerifyAll).
	exempt  map[uint32]bool
	entries []sharedEntry

	// held are the tenant tables that hold rows, in the order they were
	// checked: the probes measure them.
	held []*relation

	// largeObjects are the large objects the tenant role, the login role,
	// or PUBLIC can reach (VerifyAll).
	largeObjects []largeObjectReach
}

// largeObjectReach is what the catalog says of one large object that a
// role reaches: its oid, its owner as the catalog names it, whether the
// tenant role and the login role own it or hold the privileges of its
// owner, and the grantee whose grant reaches each — empty when none does.
type largeObjectReach struct {
	oid           uint32
	owner         roleName
	tenantOwns    bool
	loginOwns     bool
	tenantGrantee roleName
	loginGrantee  roleName
	public        bool // granted to PUBLIC
}

// namedTable is one table Verify was named.
type namedTable struct {
	name string
	rel  *relation
}

// relation is one table, partition, view or materialized view as the
// catalog lists it.
type relation struct {
	oid           uint32
	display       string // how findings name it: the caller's name, or the qualified one
	qualified     string // schema and name, quoted only where SQL needs it
	schema        string
	name          string
	kind          string   // relkind: r, p, v or m (or another, for a named non-table)
	partition     bool     // attached to a partitioned table
	parent        uint32   // that table's oid; 0 when this is not a partition
	rls           bool     // ENABLE ROW LEVEL SECURITY
	forced        bool     // FORCE ROW LEVEL SECURITY
	invoker       bool     // a view that runs as its reader (security_invoker)
	readable      bool     // the tenant role holds SELECT on it, if only a column's
	writable      bool     // the tenant role holds INSERT, UPDATE or DELETE on it
	loginReadable bool     // the login holds SELECT on it, if only a column's
	owner         roleName // the role that owns it
	held          roleHolds

	// policies are the relation's own row-level security policies.
	policies []policy

	// partitions are every partition below a partitioned table, at every
	// level, by qualified name.
	partitions []*relation

	// rows says whether the table holds rows, for a tenant table; rowsErr
	// is the count's failure, when it failed.
	rows    bool
	rowsErr error

	// probe is what the end-to-end probes measured, for a table that
	// holds rows.
	probe *probeResult
}

// The relkinds the checks tell apart.
const (
	kindTable       = "r"
	kindPartitioned = "p"
	kindView        = "v"
	kindMatview     = "m"
)

// isTable reports whether the relation is a table: plain or partitioned,
// a partition included. Views and materialized views are not.
func (r *relation) isTable() bool { return r.kind == kindTable || r.kind == kindPartitioned }

// ident is the relation as SQL addresses it.
func (r *relation) ident() string { return r.qualified }

// policy is one row-level security policy, as pg_policy holds it.
type policy struct {
	name       string
	permissive bool
	cmd        string   // r, a, w, d or * (ALL)
	roles      []string // by name; "public" for PUBLIC

	// reachesLogin, reachesTenant and reachesCentral say whether the
	// policy applies to each role, the way the server applies it: to
	// PUBLIC, to the role, or to a role whose privileges it holds.
	reachesLogin, reachesTenant, reachesCentral bool

	// using and withCheck are the expressions as the server prints them;
	// empty when the policy has none.
	using, withCheck string
}

// probeResult is what the probes measured on one table, stage by stage:
// a stage that failed ends the measuring, and its error is the outcome.
type probeResult struct {
	// The probe tenant: a value of the tenant column the table holds,
	// read centrally as text.
	noColumn  bool // the table has no tenant column
	tenantErr error

	// What the tenant role sees as that tenant: a row of its own, and a
	// row of another tenant's.
	seenOwn, seenOther bool
	seenErr            error

	// What it sees as a tenant that does not exist, built for the
	// column's type: a value no tenant has.
	leaked      bool
	sentinelErr error
	leakedErr   error
}

// loadRoles reads the roles. It runs in a transaction that switches into
// no role: it must be answered for a login that can switch into neither
// configured role, since it is what says so.
func (s *snapshot) loadRoles(ctx context.Context, tx pgx.Tx) error {
	r := &s.roles
	// session_user, which SET ROLE cannot change: is_superuser would
	// report the switched-into role instead. The server's version rides
	// the same read: it decides what the catalog can be asked.
	if err := tx.QueryRow(ctx, `SELECT session_user, quote_ident(session_user), rolsuper, rolbypassrls, current_setting('server_version_num')::int FROM pg_roles WHERE rolname = session_user`).
		Scan(&r.login.name, &r.login.quoted, &r.loginSuper, &r.loginBypass, &r.server); err != nil {
		return problem("%w", err)
	}
	// current_user, before any switch: what a query that skips the
	// package runs as.
	if err := tx.QueryRow(ctx, `SELECT current_user, quote_ident(current_user), rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user`).
		Scan(&r.current.name, &r.current.quoted, &r.currentSuper, &r.currentBypass); err != nil {
		return problem("%w", err)
	}

	// A transaction switches into a role with set_config('role'), which
	// the server answers by the rule it applies to SET ROLE. From
	// PostgreSQL 16 a membership granted without the SET option does not
	// allow it while MEMBER still holds; before 16 no grant can withhold
	// the switch, and the server rejects the string 'SET': MEMBER answers
	// both there.
	switchPrivilege := "MEMBER"
	if r.server >= firstVersionWithSetOption {
		switchPrivilege = "SET"
	}
	for i, role := range s.switchedInto() {
		sw := switchedRole{actingRole: role}
		if err := tx.QueryRow(ctx, `SELECT pg_has_role(session_user, $1, 'MEMBER'), pg_has_role(session_user, $1, $2), pg_has_role(session_user, $1, 'USAGE'), quote_ident($1::name),
			       COALESCE((SELECT rolsuper FROM pg_roles WHERE rolname = $1), false),
			       COALESCE((SELECT rolbypassrls FROM pg_roles WHERE rolname = $1), false)`,
			role.name, switchPrivilege).Scan(&sw.member, &sw.canSet, &sw.inherited, &sw.quoted, &sw.super, &sw.bypass); err != nil {
			return problem("%w", err)
		}
		r.switched[i] = sw
	}

	// USAGE is what the server asks when it applies a policy; a
	// membership granted without INHERIT gives none.
	if !s.centralPool {
		if err := tx.QueryRow(ctx, `SELECT pg_has_role($1::name, $2::name, 'USAGE')`, s.cfg.TenantRole, s.cfg.CentralRole).Scan(&r.tenantReachesCentral); err != nil {
			return problem("%w", err)
		}
	}
	return nil
}

// loadCentralLogin runs on the WithCentralPool connection and records its
// login role and whether the tenant login or tenant role can reach it.
func (s *snapshot) loadCentralLogin(ctx context.Context, tx pgx.Tx) error {
	r := &s.roles
	if err := tx.QueryRow(ctx, `SELECT session_user, quote_ident(session_user),
		       pg_has_role($1::name, session_user, 'MEMBER'),
		       pg_has_role($2::name, session_user, 'MEMBER')`,
		r.login.name, s.cfg.TenantRole).Scan(&r.centralLogin.name, &r.centralLogin.quoted, &r.loginReachesCentral, &r.tenantReachesCentralLogin); err != nil {
		return problem("%w", err)
	}
	return nil
}

// switchedInto are the roles transactions switch into — the tenant role
// and, without WithCentralPool, the central role.
func (s *snapshot) switchedInto() []actingRole {
	if s.centralPool {
		return []actingRole{{s.cfg.TenantRole, RoleTenant}}
	}
	return []actingRole{{s.cfg.TenantRole, RoleTenant}, {s.cfg.CentralRole, RoleCentral}}
}

// switchedRoles returns the roleSnapshot entries active for this snapshot.
func (s *snapshot) switchedRoles() []switchedRole {
	if s.centralPool {
		return s.roles.switched[:1]
	}
	return s.roles.switched[:]
}

// loadTables reads the tables Verify was named, through the central role.
func (s *snapshot) loadTables(ctx context.Context, tx pgx.Tx, tables []string) error {
	c := &catalogSnapshot{byOID: map[uint32]*relation{}}
	s.catalog = c

	var oids []uint32
	for _, name := range tables {
		var oid uint32
		err := tx.QueryRow(ctx, `SELECT c.oid FROM pg_class c WHERE c.oid = to_regclass($1)`, name).Scan(&oid)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			c.named = append(c.named, namedTable{name: name})
			continue
		case err != nil:
			return problem("table %q: %w", name, err)
		}
		c.named = append(c.named, namedTable{name: name, rel: &relation{oid: oid}})
		oids = append(oids, oid)
	}
	if err := s.loadRelations(ctx, tx, nil, oids); err != nil {
		return err
	}
	for i, n := range c.named {
		if n.rel == nil {
			continue
		}
		rel := c.byOID[n.rel.oid]
		if rel == nil {
			// Dropped between to_regclass and loadRelations.
			c.named[i].rel = nil
			continue
		}
		// The finding names the table as the call did; two names for one
		// table each get their own entry.
		named := *rel
		named.display = n.name
		c.named[i].rel = &named
		c.rels = append(c.rels, &named)
	}
	return s.measureRows(ctx, tx, c.rels)
}

// loadSchemas reads every relation in schemas, through the central role.
func (s *snapshot) loadSchemas(ctx context.Context, tx pgx.Tx, schemas, shared []string) error {
	c := &catalogSnapshot{all: true, schemas: schemas, shared: shared, byOID: map[uint32]*relation{}}
	s.catalog = c

	existing, err := queryAll(ctx, tx, `SELECT nspname FROM pg_namespace WHERE nspname = ANY($1::text[]) ORDER BY nspname`,
		func(rows pgx.Rows) (string, error) {
			var name string
			err := rows.Scan(&name)
			return name, err
		}, schemas)
	if err != nil {
		return err
	}
	c.existing = existing
	if len(existing) > 0 {
		if err := s.loadRelations(ctx, tx, existing, nil); err != nil {
			return err
		}

		c.exempt, c.entries = sharedTables(c.rels, shared)

		// The tenant tables are the ones the rules hold to every check, and
		// the ones whose rows are measured.
		var tenant []*relation
		for _, r := range c.rels {
			if s.isTenantRoot(r) {
				tenant = append(tenant, r)
			}
		}
		if err := s.measureRows(ctx, tx, tenant); err != nil {
			return err
		}

		// A view the tenant role can read and that runs as its owner needs
		// the walk through what it is built on.
		if slices.ContainsFunc(c.rels, func(r *relation) bool { return r.kind == kindView && (r.readable || r.loginReadable) && !r.invoker }) {
			if c.reaches, err = viewReaches(ctx, tx, existing); err != nil {
				return err
			}
		}
	}
	return s.loadLargeObjects(ctx, tx)
}

// largeObjectQuery asks the catalog for every large object a role reaches,
// with how each of them does. A role owns an object when it is the owner
// or holds the owner's privileges, which pg_has_role(role, owner, 'USAGE')
// decides: that is the ownership check itself, so a member without INHERIT
// holds none. A grant reaches a role when it is made to the role, to a
// role the role holds, or to PUBLIC; of several, the one to the role
// itself is named, then the lowest grantee. An object with no ACL is the
// owner's alone. Only objects a role reaches are returned, by oid.
const largeObjectQuery = `
	SELECT oid, owner, tenant_owns, login_owns,
	       COALESCE(tenant_grantee, ''), COALESCE(tenant_grantee_sql, ''),
	       COALESCE(login_grantee, ''), COALESCE(login_grantee_sql, ''),
	       public
	FROM (
		SELECT m.oid,
		       pg_get_userbyid(m.lomowner) AS owner,
		       pg_has_role($1::name, m.lomowner, 'USAGE') AS tenant_owns,
		       pg_has_role($2::name, m.lomowner, 'USAGE') AS login_owns,
		       tg.name AS tenant_grantee, tg.quoted AS tenant_grantee_sql,
		       lg.name AS login_grantee, lg.quoted AS login_grantee_sql,
		       EXISTS (SELECT 1 FROM aclexplode(m.lomacl) a WHERE a.grantee = 0) AS public
		FROM pg_largeobject_metadata m
		LEFT JOIN LATERAL (
			SELECT pg_get_userbyid(a.grantee) AS name, quote_ident(pg_get_userbyid(a.grantee)) AS quoted
			FROM aclexplode(m.lomacl) a
			WHERE a.grantee <> 0
			  AND (a.grantee = (SELECT oid FROM pg_roles WHERE rolname = $1::name)
			       OR pg_has_role($1::name, a.grantee, 'USAGE'))
			ORDER BY (a.grantee = (SELECT oid FROM pg_roles WHERE rolname = $1::name)) DESC, a.grantee
			LIMIT 1
		) tg ON true
		LEFT JOIN LATERAL (
			SELECT pg_get_userbyid(a.grantee) AS name, quote_ident(pg_get_userbyid(a.grantee)) AS quoted
			FROM aclexplode(m.lomacl) a
			WHERE a.grantee <> 0
			  AND (a.grantee = (SELECT oid FROM pg_roles WHERE rolname = $2::name)
			       OR pg_has_role($2::name, a.grantee, 'USAGE'))
			ORDER BY (a.grantee = (SELECT oid FROM pg_roles WHERE rolname = $2::name)) DESC, a.grantee
			LIMIT 1
		) lg ON true
	) reach
	WHERE tenant_owns OR login_owns OR tenant_grantee IS NOT NULL OR login_grantee IS NOT NULL OR public
	ORDER BY oid`

// loadLargeObjects reads every large object the tenant role, the login
// role, or PUBLIC can reach.
func (s *snapshot) loadLargeObjects(ctx context.Context, tx pgx.Tx) error {
	reachable, err := queryAll(ctx, tx, largeObjectQuery, func(rows pgx.Rows) (largeObjectReach, error) {
		var o largeObjectReach
		err := rows.Scan(&o.oid, &o.owner.name, &o.tenantOwns, &o.loginOwns,
			&o.tenantGrantee.name, &o.tenantGrantee.quoted,
			&o.loginGrantee.name, &o.loginGrantee.quoted, &o.public)
		return o, err
	}, s.cfg.TenantRole, s.roles.login.name)
	if err != nil {
		return err
	}
	s.catalog.largeObjects = reachable
	return nil
}

// loadRelations reads the relations in schemas and those with the given
// oids, every partition below a partitioned one among them, and the
// policies of all of them. The relations in schemas or named by oid are
// the catalog's rels, by schema and name; the partitions below them are
// in byOID alone.
func (s *snapshot) loadRelations(ctx context.Context, tx pgx.Tx, schemas []string, oids []uint32) error {
	c := s.catalog
	type row struct {
		rel   relation
		scope bool
	}
	// pg_inherits lists each partition under its table, a partition that
	// is partitioned again included, so a recursive walk reaches every
	// level. UNION keeps a cycle from looping. A partition's parent is
	// read through relispartition: a table with two parents by legacy
	// inheritance is not a partition, and has none.
	rows, err := queryAll(ctx, tx, `
		WITH RECURSIVE scope AS (
			SELECT c.oid FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE (n.nspname = ANY($1::text[]) AND c.relkind IN ('r', 'p', 'v', 'm')) OR c.oid = ANY($4::oid[])
		), parts AS (
			SELECT i.inhrelid AS oid FROM pg_inherits i JOIN pg_class p ON p.oid = i.inhparent
			WHERE i.inhparent IN (SELECT oid FROM scope) AND p.relkind = 'p'
			UNION
			SELECT i.inhrelid FROM pg_inherits i JOIN parts ON i.inhparent = parts.oid
		)
		SELECT c.oid IN (SELECT oid FROM scope),
		       c.oid,
		       quote_ident(n.nspname) || '.' || quote_ident(c.relname),
		       n.nspname,
		       c.relname,
		       c.relkind::text,
		       c.relispartition,
		       COALESCE((SELECT i.inhparent FROM pg_inherits i WHERE i.inhrelid = c.oid AND c.relispartition), 0),
		       c.relrowsecurity,
		       c.relforcerowsecurity,
		       COALESCE((SELECT o.option_value::boolean FROM pg_options_to_table(c.reloptions) AS o WHERE o.option_name = 'security_invoker'), false),
		       c.relkind IN ('r', 'p', 'v', 'm', 'f') AND has_any_column_privilege($2, c.oid, 'SELECT'),
		       c.relkind IN ('r', 'p', 'v', 'm', 'f') AND (has_any_column_privilege($2, c.oid, 'INSERT, UPDATE') OR has_table_privilege($2::name, c.oid, 'DELETE')),
		       c.relkind IN ('r', 'p', 'v', 'm', 'f') AND has_any_column_privilege($5::name, c.oid, 'SELECT'),
		       `+roleColumns+`
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.oid IN (SELECT oid FROM scope UNION SELECT oid FROM parts)
		ORDER BY n.nspname, c.relname`,
		func(rows pgx.Rows) (row, error) {
			var r row
			err := scanRoleColumns(rows,
				[]any{&r.scope, &r.rel.oid, &r.rel.qualified, &r.rel.schema, &r.rel.name, &r.rel.kind, &r.rel.partition, &r.rel.parent,
					&r.rel.rls, &r.rel.forced, &r.rel.invoker, &r.rel.readable, &r.rel.writable, &r.rel.loginReadable},
				&r.rel.owner, &r.rel.held)
			return r, err
		}, schemas, s.cfg.TenantRole, s.cfg.CentralRole, oids, s.roles.login.name)
	if err != nil {
		return err
	}

	all := make([]uint32, 0, len(rows))
	for i := range rows {
		rel := &rows[i].rel
		rel.display = rel.qualified
		c.byOID[rel.oid] = rel
		all = append(all, rel.oid)
		if rows[i].scope {
			c.rels = append(c.rels, rel)
		}
	}
	if !c.all {
		// Verify's rels are the named tables, set by the caller in the
		// order it was named.
		c.rels = nil
	}

	// Each partitioned table gets every partition below it, by schema and
	// name: the order of the rows read.
	for _, oid := range all {
		rel := c.byOID[oid]
		for p := c.byOID[rel.parent]; rel.partition && p != nil; p = c.byOID[p.parent] {
			p.partitions = append(p.partitions, rel)
			if !p.partition {
				break
			}
		}
	}

	return s.loadPolicies(ctx, tx, all)
}

// loadPolicies reads the policies of the relations with the given oids.
func (s *snapshot) loadPolicies(ctx context.Context, tx pgx.Tx, oids []uint32) error {
	type row struct {
		oid uint32
		p   policy
	}
	// A policy's roles are oids, 0 standing for PUBLIC. A policy applies
	// to a role that holds the privileges of the role it was written for
	// (pg_has_role USAGE), which is how the server applies it.
	rows, err := queryAll(ctx, tx, `
		SELECT p.polrelid, p.polname, p.polpermissive, p.polcmd::text,
		       ARRAY(SELECT CASE WHEN r = 0 THEN 'public' ELSE pg_get_userbyid(r)::text END FROM unnest(p.polroles) AS r ORDER BY 1),
		       EXISTS (SELECT 1 FROM unnest(p.polroles) AS r WHERE r = 0 OR pg_has_role($4::name, r, 'USAGE')),
		       EXISTS (SELECT 1 FROM unnest(p.polroles) AS r WHERE r = 0 OR pg_has_role($2::name, r, 'USAGE')),
		       CASE WHEN $3::text = '' THEN false ELSE EXISTS (SELECT 1 FROM unnest(p.polroles) AS r WHERE r = 0 OR pg_has_role($3::name, r, 'USAGE')) END,
		       COALESCE(pg_get_expr(p.polqual, p.polrelid), ''),
		       COALESCE(pg_get_expr(p.polwithcheck, p.polrelid), '')
		FROM pg_policy p
		WHERE p.polrelid = ANY($1::oid[])
		ORDER BY p.polrelid, p.polname`,
		func(rows pgx.Rows) (row, error) {
			var r row
			err := rows.Scan(&r.oid, &r.p.name, &r.p.permissive, &r.p.cmd, &r.p.roles,
				&r.p.reachesLogin, &r.p.reachesTenant, &r.p.reachesCentral, &r.p.using, &r.p.withCheck)
			return r, err
		}, oids, s.cfg.TenantRole, s.cfg.CentralRole, s.roles.login.name)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if rel := s.catalog.byOID[r.oid]; rel != nil {
			rel.policies = append(rel.policies, r.p)
		}
	}
	return nil
}

// isTenantRoot reports whether a relation in VerifyAll's scope is a
// tenant table the rules check as one: a table, not exempted by Shared
// (itself or the table it is a partition of), and not a partition of a
// verified table — a partition is checked as part of that table.
func (s *snapshot) isTenantRoot(r *relation) bool {
	if !r.isTable() {
		return false
	}
	root := s.catalog.rootOf(r)
	return !s.catalog.exempt[root.oid] && root.oid == r.oid
}

// rootOf returns the table a relation belongs to: itself when it is not
// a partition, and otherwise the relation at the top of its chain of
// parents among rels. A partition whose parent is not among them — it
// lives in a schema that is not verified — stands on its own.
func (c *catalogSnapshot) rootOf(r *relation) *relation {
	if c.inScope == nil {
		c.inScope = make(map[uint32]bool, len(c.rels))
		for _, rel := range c.rels {
			c.inScope[rel.oid] = true
		}
	}
	for r.partition {
		if !c.inScope[r.parent] {
			break
		}
		r = c.byOID[r.parent]
	}
	return r
}

// countSavepoint isolates the read of whether a table holds rows: a read
// that fails aborts the transaction, which would cost every finding.
const countSavepoint = "tenancy_verify_count"

// measureRows records, for each table, whether it holds rows. The count
// is the one read here that touches a table, and the central role may
// hold no SELECT on it, so it runs inside a savepoint and a failure is
// recorded against the table and rolled back to that alone. The error is
// a savepoint that could not be set or rolled back to.
func (s *snapshot) measureRows(ctx context.Context, tx pgx.Tx, tables []*relation) error {
	for _, t := range tables {
		if !t.isTable() {
			continue
		}
		if _, err := tx.Exec(ctx, "SAVEPOINT "+countSavepoint); err != nil {
			return problem("table %q: %w", t.display, err)
		}
		// EXISTS stops at the first row: only whether the table holds
		// any decides anything, and a count would read every one.
		var any bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+t.ident()+`)`).Scan(&any); err != nil {
			if _, rollbackErr := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT "+countSavepoint); rollbackErr != nil {
				return problem("table %q: the count failed (%v) and the rollback to its savepoint failed: %w", t.display, err, rollbackErr)
			}
			_, _ = tx.Exec(ctx, "RELEASE SAVEPOINT "+countSavepoint)
			t.rowsErr = problem("reading rows of table %q: %w", t.display, err)
			continue
		}
		if _, err := tx.Exec(ctx, "RELEASE SAVEPOINT "+countSavepoint); err != nil {
			return problem("table %q: %w", t.display, err)
		}
		t.rows = any
		if t.rows {
			s.catalog.held = append(s.catalog.held, t)
		}
	}
	return nil
}

// probe measures each table that holds rows end to end: under the tenant
// role, an existing tenant sees its own rows and no other tenant's, and a
// tenant that does not exist sees none. Each read runs in a transaction
// of its own; a read that fails is recorded as the outcome of its stage.
func (db *DB) probe(ctx context.Context, s *snapshot) {
	for _, t := range s.catalog.held {
		t.probe = db.probeTable(ctx, t, s.column)
	}
}

func (db *DB) probeTable(ctx context.Context, t *relation, column string) *probeResult {
	p := &probeResult{}
	col := quoteIdent(column)

	// A value of the tenant column, and the column's type, from which
	// the unknown tenant is built. The value is read as text, which is
	// what the setting carries whatever the column's type.
	var probeTenant, typ string
	err := db.CentralWithOptions(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT CASE WHEN t.typtype = 'd' THEN b.typname ELSE t.typname END
			FROM pg_attribute a JOIN pg_type t ON t.oid = a.atttypid LEFT JOIN pg_type b ON b.oid = t.typbasetype
			WHERE a.attrelid = $1 AND a.attname = $2 AND a.attnum > 0 AND NOT a.attisdropped`, t.oid, column).Scan(&typ)
		if err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT `+col+`::text FROM `+t.ident()+` WHERE `+col+` IS NOT NULL LIMIT 1`).Scan(&probeTenant)
	})
	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows) && typ == "":
		p.noColumn = true
		return p
	case errors.Is(err, pgx.ErrNoRows):
		p.tenantErr = fmt.Errorf("table has rows but every %s is NULL", column)
		return p
	case errors.As(err, &pgErr) && pgErr.Code == "42703":
		p.noColumn = true
		return p
	case err != nil:
		p.tenantErr = err
		return p
	}

	// The probe reads run on the simple protocol: a plan cached on a
	// pooled connection under other role attributes must not decide them.
	// A policy expression that reads a different session setting
	// filters everything out, and one that does not compare the tenant
	// column lets other tenants' rows through: either fails here.
	if p.seenErr = db.begin(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly}, Scope{Tenant: TenantID(probeTenant), Role: db.cfg.TenantRole}, func(tx Tx) error {
		return tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+t.ident()+`), EXISTS (SELECT 1 FROM `+t.ident()+` WHERE `+col+`::text IS DISTINCT FROM $1)`, pgx.QueryExecModeSimpleProtocol, probeTenant).
			Scan(&p.seenOwn, &p.seenOther)
	}); p.seenErr != nil {
		return p
	}

	var sentinel TenantID
	if sentinel, p.sentinelErr = unknownTenant(typ); p.sentinelErr != nil {
		return p
	}
	p.leakedErr = db.begin(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly}, Scope{Tenant: sentinel, Role: db.cfg.TenantRole}, func(tx Tx) error {
		return tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+t.ident()+`)`, pgx.QueryExecModeSimpleProtocol).Scan(&p.leaked)
	})
	return p
}

// unknownTenant builds a tenant identifier no tenant has, for a tenant
// column of type typ: a policy that casts the setting to the column's
// type must still accept it, or the probe would measure the cast. Text
// gets a marked value, a uuid a random one, and an integer the smallest
// value of its type.
func unknownTenant(typ string) (TenantID, error) {
	switch typ {
	case "text", "varchar", "bpchar", "citext", "name":
		return TenantID(fmt.Sprintf("tenancy-verify-%d", time.Now().UnixNano())), nil
	case "uuid":
		var b [16]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", err
		}
		b[6] = b[6]&0x0f | 0x40 // version 4
		b[8] = b[8]&0x3f | 0x80 // RFC 4122 variant
		return TenantID(fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])), nil
	case "int2":
		return "-32768", nil
	case "int4":
		return "-2147483648", nil
	case "int8":
		return "-9223372036854775808", nil
	}
	return "", fmt.Errorf("no value is known to be foreign to a tenant column of type %s", typ)
}

// viewReaches returns, for every view in schemas, the relations its
// definition reaches: the tables it reads, directly or through other
// views and materialized views, in any schema.
func viewReaches(ctx context.Context, tx pgx.Tx, schemas []string) (map[uint32][]uint32, error) {
	type edge struct{ view, dep uint32 }
	// A view's _RETURN rule depends, through pg_depend, on every relation
	// its definition reads. Following those edges from view to view —
	// UNION keeps a cycle from looping — reaches everything a view is
	// built on.
	edges, err := queryAll(ctx, tx, `
		WITH RECURSIVE deps AS (
			SELECT r.ev_class, d.refobjid
			FROM pg_class v
			JOIN pg_namespace n ON n.oid = v.relnamespace
			JOIN pg_rewrite r ON r.ev_class = v.oid AND r.rulename = '_RETURN'
			JOIN pg_depend d ON d.classid = 'pg_rewrite'::regclass AND d.objid = r.oid AND d.refclassid = 'pg_class'::regclass
			WHERE n.nspname = ANY($1::text[]) AND v.relkind = 'v'
			UNION
			SELECT deps.ev_class, d.refobjid
			FROM deps
			JOIN pg_rewrite r ON r.ev_class = deps.refobjid AND r.rulename = '_RETURN'
			JOIN pg_depend d ON d.classid = 'pg_rewrite'::regclass AND d.objid = r.oid AND d.refclassid = 'pg_class'::regclass
		)
		SELECT ev_class, refobjid FROM deps`,
		func(rows pgx.Rows) (edge, error) {
			var e edge
			err := rows.Scan(&e.view, &e.dep)
			return e, err
		}, schemas)
	if err != nil {
		return nil, err
	}
	reaches := make(map[uint32][]uint32)
	for _, e := range edges {
		reaches[e.view] = append(reaches[e.view], e.dep)
	}
	return reaches, nil
}

// roleName is a role as the catalog names it, and the same name as SQL
// needs it.
type roleName struct {
	name   string
	quoted string
}

// actingRole is one of the roles the application acts as: by name, and by
// its place in a report.
type actingRole struct {
	name     string
	position Role
}

// holds is what a relation gives a role beyond what its policies allow.
type holds struct {
	truncate bool // the role can TRUNCATE the relation
	owns     bool // the role holds the privileges of its owner
}

// roleHolds is holds for each role the application acts as: the two the
// transactions switch into, and the one they start from.
type roleHolds struct {
	tenant, central, login holds
}

// roleColumns is what the three roles hold on a relation aliased c: the
// owner as the catalog names it and as SQL needs it, then for the tenant
// role ($2), the central role ($3) and the login role, whether each can
// TRUNCATE it and whether each holds the privileges of its owner.
//
// Both are read the way the server decides them. has_table_privilege
// counts what a role inherits, and pg_has_role(role, owner, 'USAGE') is
// the ownership check itself, which asks has_privs_of_role: a role that
// is a member of the owner with INHERIT is an owner for that, and a
// member without it is not.
const roleColumns = `pg_get_userbyid(c.relowner), quote_ident(pg_get_userbyid(c.relowner)),
		       has_table_privilege($2::name, c.oid, 'TRUNCATE'), pg_has_role($2::name, c.relowner, 'USAGE'),
		       CASE WHEN $3::text = '' THEN false ELSE has_table_privilege($3::name, c.oid, 'TRUNCATE') END,
		       CASE WHEN $3::text = '' THEN false ELSE pg_has_role($3::name, c.relowner, 'USAGE') END,
		       has_table_privilege($5::name, c.oid, 'TRUNCATE'), pg_has_role($5::name, c.relowner, 'USAGE')`

// scanner is what pgx.Row and pgx.Rows have in common.
type scanner interface {
	Scan(dest ...any) error
}

// scanRoleColumns reads the columns roleColumns adds, after leading.
func scanRoleColumns(row scanner, leading []any, owner *roleName, h *roleHolds) error {
	return row.Scan(append(leading, &owner.name, &owner.quoted,
		&h.tenant.truncate, &h.tenant.owns,
		&h.central.truncate, &h.central.owns,
		&h.login.truncate, &h.login.owns)...)
}

// queryAll collects one value per row of query, scanning each with scan.
// Any failure — the query's, a row's, or the driver's after the last row —
// returns with the verify prefix, so it is never mistaken for an empty
// answer.
func queryAll[T any](ctx context.Context, tx pgx.Tx, sql string, scan func(pgx.Rows) (T, error), args ...any) ([]T, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, problem("%w", err)
	}
	defer rows.Close()

	var out []T
	for rows.Next() {
		value, err := scan(rows)
		if err != nil {
			return nil, problem("%w", err)
		}
		out = append(out, value)
	}
	if err := rows.Err(); err != nil {
		return nil, problem("%w", err)
	}
	return out, nil
}

// problem formats one finding or failure of the verification, with the
// prefix every line of its error carries.
func problem(format string, args ...any) error {
	return fmt.Errorf("tenancy: verify: "+format, args...)
}
