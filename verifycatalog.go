package tenancy

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// relation is one table, view or materialized view as the catalog lists
// it for a verified schema.
type relation struct {
	oid       uint32
	qualified string // schema and name, quoted only where SQL needs it
	schema    string
	name      string
	kind      string // r, p, v or m
	partition bool   // attached to a partitioned table
	parent    uint32 // that table's oid; 0 when this is not a partition
	options   []string
	readable  bool     // the tenant role holds SELECT on it, if only a column's
	owner     roleName // the role that owns it
	held      roleHolds
}

// isTable reports whether the relation is a table: plain or partitioned,
// a partition included. Views and materialized views are not.
func (r relation) isTable() bool { return r.kind == "r" || r.kind == "p" }

// ref is the table as the checks address it.
func (r relation) ref() tableRef {
	return tableRef{name: r.qualified, plain: r.name, ident: r.qualified, lookup: r.qualified}
}

// checkCatalog verifies every table in schemas — each is listed in shared
// or checked as a tenant table — and every view and materialized view in
// them.
func (v *verifier) checkCatalog(ctx context.Context, schemas, shared []string) error {
	existing, err := v.existingSchemas(ctx, schemas)
	if err != nil {
		return err
	}
	if len(existing) == 0 {
		return nil
	}
	rels, err := v.relations(ctx, existing)
	if err != nil {
		return err
	}

	exempt, entries := sharedTables(rels, shared)
	for _, entry := range entries {
		v.verdict(CheckSharedEntry, entry.name, "", entry.problem)
	}

	byOID := make(map[uint32]relation, len(rels))
	for _, r := range rels {
		byOID[r.oid] = r
	}
	// tenant holds every table that belongs to a tenant table: the table
	// itself and each of its partitions.
	tenant := make(map[uint32]bool)
	for _, r := range rels {
		if !r.isTable() {
			// A view or a materialized view is judged by the view
			// rules, but the roles must hold nothing on it.
			v.checkPrivileges(r.qualified, r.owner, r.held)
			continue
		}
		root := rootOf(r, byOID)
		// A shared table's partitions are shared with it, and a tenant
		// table's partitions belong to that table rather than standing
		// as tables of their own.
		if exempt[root.oid] {
			// A shared table is exempt from the tenant checks only:
			// the roles must still hold nothing on it.
			v.checkPrivileges(r.qualified, r.owner, r.held)
			continue
		}
		tenant[r.oid] = true
		if r.partition && root.oid != r.oid {
			continue
		}
		total, err := v.checkTable(ctx, r.ref())
		if err != nil {
			return err
		}
		if total > 0 {
			v.held = append(v.held, r.ref())
		}
	}
	if err := v.checkViews(ctx, schemas, rels, tenant); err != nil {
		return err
	}
	v.checkMaterializedViews(rels)
	return nil
}

// checkMaterializedViews requires that the tenant role hold no SELECT on
// any materialized view in the verified schemas. A materialized view
// stores the rows its owner's query returned when it was refreshed —
// above the policies, when the owner is the migration role — and nothing
// filters them afterwards. Unlike a view it cannot be made to run as its
// reader, and on PostgreSQL 17 the server refuses to give it row-level
// security of its own: one that keeps a tenant_id column still returns
// every tenant's rows to every tenant. There is no protected form to look
// for, so the only safe reading is none.
func (v *verifier) checkMaterializedViews(rels []relation) {
	for _, r := range rels {
		if r.kind != "m" {
			continue
		}
		v.verdict(CheckMatviewGrant, r.qualified, RoleTenant, when(r.readable,
			"tenancy: verify: materialized view %q is readable by the tenant role; it stores a snapshot taken under its owner's rights, which no policy filters (REVOKE SELECT ON %s FROM %s)",
			r.qualified, r.qualified, v.cfg.TenantRole))
	}
}

// securityInvoker reports whether a view's options turn on
// security_invoker. PostgreSQL stores the value as written — true, on, 1
// and yes all mean on — so everything but an explicit false counts: a
// value the server accepted as on must not be read here as off.
func securityInvoker(options []string) bool {
	for _, option := range options {
		key, value, _ := strings.Cut(option, "=")
		if !strings.EqualFold(strings.TrimSpace(key), "security_invoker") {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "false", "off", "0", "no":
			return false
		default:
			return true
		}
	}
	return false
}

// checkViews requires security_invoker on every view the tenant role can
// read that reaches a tenant table. Without it a view runs under its
// owner's rights: an owner above the base tables' policies — a superuser
// or a role with BYPASSRLS, which is what migrations usually run as —
// reads every tenant's rows, and the view hands them to anyone it grants
// SELECT to. Under the reference grants that is the tenant role, on every
// view in the schema. With security_invoker the view is evaluated as its
// reader, and the policies apply.
//
// A view over shared tables is not affected, whoever owns it, nor is one
// the tenant role cannot read.
func (v *verifier) checkViews(ctx context.Context, schemas []string, rels []relation, tenant map[uint32]bool) error {
	// Only a view that is readable, and not an invoker already, needs
	// the walk through what it is built on.
	var suspect []relation
	for _, r := range rels {
		if r.kind != "v" || !r.readable {
			// A view the tenant role cannot read hands its rows to no
			// tenant: it is not judged.
			continue
		}
		if securityInvoker(r.options) {
			v.pass(CheckViewInvoker, r.qualified, RoleTenant)
			continue
		}
		suspect = append(suspect, r)
	}
	if len(suspect) == 0 {
		return nil
	}

	reaches, err := v.viewReaches(ctx, schemas)
	if err != nil {
		return err
	}
	for _, view := range suspect {
		v.verdict(CheckViewInvoker, view.qualified, RoleTenant, when(slices.ContainsFunc(reaches[view.oid], func(dep uint32) bool { return tenant[dep] }),
			"tenancy: verify: view %q is readable by the tenant role but runs under its owner's rights, above the row-level security of the tenant tables it reads (ALTER VIEW %s SET (security_invoker = true))",
			view.qualified, view.qualified))
	}
	return nil
}

// viewReaches returns, for every view in schemas, the relations its
// definition reaches: the tables it reads, directly or through other
// views and materialized views, in any schema.
func (v *verifier) viewReaches(ctx context.Context, schemas []string) (map[uint32][]uint32, error) {
	type edge struct{ view, dep uint32 }
	// A view's _RETURN rule depends, through pg_depend, on every relation
	// its definition reads. Following those edges from view to view —
	// UNION keeps a cycle from looping — reaches everything a view is
	// built on.
	edges, err := queryAll(ctx, v.tx, `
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

// existingSchemas returns those of names the catalog has, by name, and
// reports the rest: a schema nobody created must not read as a clean one.
func (v *verifier) existingSchemas(ctx context.Context, names []string) ([]string, error) {
	existing, err := queryAll(ctx, v.tx, `SELECT nspname FROM pg_namespace WHERE nspname = ANY($1::text[]) ORDER BY nspname`,
		func(rows pgx.Rows) (string, error) {
			var name string
			err := rows.Scan(&name)
			return name, err
		}, names)
	if err != nil {
		return nil, err
	}

	found := make(map[string]bool, len(existing))
	for _, name := range existing {
		found[name] = true
	}
	for _, name := range names {
		v.verdict(CheckSchemaExists, name, "", when(!found[name], "tenancy: verify: schema %q does not exist", name))
	}
	return existing, nil
}

// relations lists the tables, views and materialized views in schemas, by
// name, each with the table a partition belongs to, its options, whether
// the tenant role can read it, and what the roles hold on it.
func (v *verifier) relations(ctx context.Context, schemas []string) ([]relation, error) {
	return queryAll(ctx, v.tx, `
		SELECT c.oid,
		       quote_ident(n.nspname) || '.' || quote_ident(c.relname),
		       n.nspname,
		       c.relname,
		       c.relkind,
		       c.relispartition,
		       COALESCE((SELECT i.inhparent FROM pg_inherits i WHERE i.inhrelid = c.oid), 0),
		       COALESCE(c.reloptions, '{}'),
		       has_any_column_privilege($2, c.oid, 'SELECT'),
		       `+roleColumns+`
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = ANY($1::text[]) AND c.relkind IN ('r', 'p', 'v', 'm')
		ORDER BY n.nspname, c.relname`,
		func(rows pgx.Rows) (relation, error) {
			var r relation
			err := scanRoleColumns(rows,
				[]any{&r.oid, &r.qualified, &r.schema, &r.name, &r.kind, &r.partition, &r.parent, &r.options, &r.readable},
				&r.owner, &r.held)
			return r, err
		}, schemas, v.cfg.TenantRole, v.cfg.CentralRole)
}

// rootOf returns the table a relation belongs to: itself when it is not
// a partition, and otherwise the relation at the top of its chain of
// parents. A partition whose parent is not among rels — it lives in a
// schema that is not verified — stands on its own.
func rootOf(r relation, rels map[uint32]relation) relation {
	for r.partition {
		parent, ok := rels[r.parent]
		if !ok {
			break
		}
		r = parent
	}
	return r
}

// sharedEntry is how one entry of Shared classified: the tables it
// matches, and the finding when it exempts none or matches tables in more
// than one schema.
type sharedEntry struct {
	name    string
	matched []uint32
	problem error // nil when the entry exempts the tables it matches
}

// sharedTables returns the relations that shared exempts from the tenant
// checks, and each entry with what came of it.
func sharedTables(rels []relation, shared []string) (map[uint32]bool, []sharedEntry) {
	exempt := make(map[uint32]bool)
	var entries []sharedEntry
	for _, entry := range shared {
		schema, plain := splitName(entry)

		var matched []uint32
		schemas := map[string]bool{}
		for _, r := range rels {
			// Only a table is classified: a view, a materialized view,
			// or a partition that belongs to a table cannot be shared on
			// its own.
			if !r.isTable() || r.partition || r.name != plain || (schema != "" && r.schema != schema) {
				continue
			}
			matched = append(matched, r.oid)
			schemas[r.schema] = true
		}

		e := sharedEntry{name: entry, matched: matched}
		switch {
		case len(matched) == 0:
			e.problem = fmt.Errorf("tenancy: verify: %q is listed as shared but matches no table in the verified schemas", entry)
		case len(schemas) > 1:
			e.problem = fmt.Errorf("tenancy: verify: %q is listed as shared and names a table in %d schemas (%s); qualify it as schema.table", entry, len(schemas), strings.Join(slices.Sorted(maps.Keys(schemas)), ", "))
		default:
			for _, oid := range matched {
				exempt[oid] = true
			}
		}
		entries = append(entries, e)
	}
	return exempt, entries
}
