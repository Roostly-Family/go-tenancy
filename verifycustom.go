package tenancy

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Rule is a check of your own that Verify runs with its own: a naming
// convention, a column every tenant table must carry, a policy your
// schema writes in its own words. Pass rules in VerifyOptions.Rules.
type Rule struct {
	// Check names the rule's findings: a name of your own, which should
	// not be one of the package's.
	Check Check

	// Run judges the catalog and reports through emit, once per thing it
	// examined: OutcomePass, or OutcomeFail with a Message that says what
	// is wrong and how to fix it. A finding's Check, when empty, is the
	// rule's. Run runs in the central transaction the catalog was read
	// in, after it was read: tx serves reads the catalog does not carry,
	// under the central role. An error is recorded as the rule's
	// OutcomeError finding, and the run goes on.
	//
	// Skip and Severity apply to its findings as to the package's.
	Run func(ctx context.Context, c *Catalog, tx pgx.Tx, emit func(Finding)) error
}

// Catalog is what a verification read, for a Rule to judge: the roles by
// name, and the relations examined, with their policies. It is a copy; a
// rule may keep it.
type Catalog struct {
	// Server is server_version_num, such as 170002.
	Server int

	Login       string
	TenantRole  string
	CentralRole string
	Setting     string

	// Relations are the relations verified: the tables Verify was named
	// and their partitions, or every relation in the schemas VerifyAll
	// examined, in the order findings name them.
	Relations []CatalogRelation
}

// CatalogRelation is one relation of a Catalog.
type CatalogRelation struct {
	// Name is the relation as findings name it: as Verify was named it,
	// or schema-qualified.
	Name   string
	Schema string
	Table  string

	// Kind is "table", "partitioned table", "view", "materialized view"
	// or "foreign table".
	Kind string

	// Parent is the table a partition belongs to, schema-qualified;
	// empty for anything else.
	Parent string

	// RLS and Forced are ENABLE and FORCE ROW LEVEL SECURITY.
	RLS, Forced bool

	Owner string

	// Shared reports a table VerifyOptions.Shared exempts, or a
	// partition of one.
	Shared bool

	Policies []CatalogPolicy
}

// CatalogPolicy is one row-level security policy.
type CatalogPolicy struct {
	Name       string
	Permissive bool

	// Command is ALL, SELECT, INSERT, UPDATE or DELETE.
	Command string

	// Roles are the roles the policy is written for; "public" for
	// PUBLIC.
	Roles []string

	// Using and WithCheck are the expressions as the server prints them;
	// empty when the policy has none.
	Using, WithCheck string

	// AppliesToLogin, AppliesToTenant and AppliesToCentral report whether
	// the policy applies to each role, directly or through membership.
	AppliesToLogin, AppliesToTenant, AppliesToCentral bool
}

// customFinding is what a Rule emitted, or the error it returned.
type customFinding struct {
	Finding
	err error
}

// problem is the finding's line of the error: its Message, with the
// package's prefix.
func (f customFinding) problem() error {
	msg := f.Message
	if msg == "" {
		msg = fmt.Sprintf("%s failed on %q", f.Check, f.Object)
	}
	return problem("%s", strings.TrimPrefix(msg, "tenancy: verify: "))
}

// ruleSavepoint isolates each custom Rule.Run so a failed query cannot
// abort the shared central transaction.
const ruleSavepoint = "tenancy_verify_rule"

// runRules runs the caller's rules over what s read, in tx.
func (s *snapshot) runRules(ctx context.Context, tx pgx.Tx, rules []Rule) {
	if len(rules) == 0 {
		return
	}
	c := s.exported()
	for _, rule := range rules {
		if rule.Run == nil {
			s.custom = append(s.custom, customFinding{Finding: Finding{Check: rule.Check}, err: problem("rule %s: nil Run", rule.Check)})
			continue
		}
		if tx != nil {
			if _, err := tx.Exec(ctx, "SAVEPOINT "+ruleSavepoint); err != nil {
				s.custom = append(s.custom, customFinding{Finding: Finding{Check: rule.Check}, err: problem("rule %s: %w", rule.Check, err)})
				continue
			}
		}
		done := false
		emit := func(f Finding) {
			if done {
				return
			}
			if f.Check == "" {
				f.Check = rule.Check
			}
			s.custom = append(s.custom, customFinding{Finding: f})
		}
		err := rule.Run(ctx, c, tx, emit)
		done = true
		if err != nil {
			if tx != nil {
				if _, rollbackErr := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT "+ruleSavepoint); rollbackErr != nil {
					s.custom = append(s.custom, customFinding{Finding: Finding{Check: rule.Check}, err: problem("rule %s: %v (and rollback to savepoint failed: %w)", rule.Check, err, rollbackErr)})
					return
				}
				if _, releaseErr := tx.Exec(ctx, "RELEASE SAVEPOINT "+ruleSavepoint); releaseErr != nil {
					s.custom = append(s.custom, customFinding{Finding: Finding{Check: rule.Check}, err: problem("rule %s: %v (and release savepoint failed: %w)", rule.Check, err, releaseErr)})
					return
				}
			}
			s.custom = append(s.custom, customFinding{Finding: Finding{Check: rule.Check}, err: problem("rule %s: %w", rule.Check, err)})
			continue
		}
		if tx != nil {
			if _, err := tx.Exec(ctx, "RELEASE SAVEPOINT "+ruleSavepoint); err != nil {
				s.custom = append(s.custom, customFinding{Finding: Finding{Check: rule.Check}, err: problem("rule %s: %w", rule.Check, err)})
			}
		}
	}
}

// exported is the Catalog a Rule sees.
func (s *snapshot) exported() *Catalog {
	c := &Catalog{
		Server:      s.roles.server,
		Login:       s.roles.login.name,
		TenantRole:  s.cfg.TenantRole,
		CentralRole: s.cfg.CentralRole,
		Setting:     s.cfg.Setting,
	}
	var rels []*relation
	if s.catalog.all {
		rels = s.catalog.rels
	} else {
		for _, n := range s.catalog.named {
			if n.rel != nil {
				rels = append(rels, n.rel)
				rels = append(rels, n.rel.partitions...)
			}
		}
	}
	for _, r := range rels {
		out := CatalogRelation{
			Name: r.display, Schema: r.schema, Table: r.name, Kind: kindName(r.kind),
			RLS: r.rls, Forced: r.forced, Owner: r.owner.name,
			Shared: s.catalog.exempt[s.catalog.rootOf(r).oid],
		}
		if p, ok := s.catalog.byOID[r.parent]; r.partition && ok {
			out.Parent = p.qualified
		}
		for _, p := range r.policies {
			out.Policies = append(out.Policies, CatalogPolicy{
				Name: p.name, Permissive: p.permissive, Command: commandName(p.cmd),
				Roles: append([]string(nil), p.roles...), Using: p.using, WithCheck: p.withCheck,
				AppliesToLogin: p.reachesLogin, AppliesToTenant: p.reachesTenant, AppliesToCentral: p.reachesCentral,
			})
		}
		c.Relations = append(c.Relations, out)
	}
	return c
}

// kindName spells a relkind for the Catalog.
func kindName(kind string) string {
	switch kind {
	case kindTable:
		return "table"
	case kindPartitioned:
		return "partitioned table"
	case kindView:
		return "view"
	case kindMatview:
		return "materialized view"
	case "f":
		return "foreign table"
	}
	return kind
}

// commandName spells a policy's polcmd for the Catalog.
func commandName(cmd string) string {
	switch cmd {
	case "r":
		return "SELECT"
	case "a":
		return "INSERT"
	case "w":
		return "UPDATE"
	case "d":
		return "DELETE"
	}
	return "ALL"
}
