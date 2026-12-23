package tenancytest

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Roostly-Family/go-tenancy"
)

// AssertIsolated proves, on the real server, that the row-level security
// of one tenant table holds for writes: that one tenant cannot insert a
// row for another, update or delete another's row by primary key, move its
// own row into another tenant, take one over with INSERT ... ON CONFLICT DO
// UPDATE, or load rows with COPY FROM. Verify is the read half of this: it
// checks with EXISTS and judges WITH CHECK statically, so a runtime check
// complements it. Run AssertIsolated from a test against each table your
// migrations protect.
//
// owner is the tenant whose row the proofs attack, and intruder the
// tenant that attacks it. Both are whatever the table accepts as its tenant
// column (tenant_id by default; pass WithTenantColumn for another) — a row
// of a tenants table included, when a foreign key demands one. Row holds
// the values of every other column an insert into the table needs, keyed
// by column name: each NOT NULL column without a default, and values that
// satisfy its foreign keys and constraints. It leaves out the tenant
// column, which the two tenants supply, and every column the table
// generates. The table needs a primary key, because the proofs address the
// owner's row by it; a key the application supplies itself is given in Row
// like any other column. The primary key and the column list are read from
// the catalog, so nothing else is asked of the caller.
//
// What each proof requires of the intruder's own transaction:
//
//   - INSERT of a row for the owner: refused with SQLSTATE 42501.
//   - UPDATE of the owner's row by primary key, moving it to the
//     intruder: 0 rows affected.
//   - UPDATE of the intruder's own newly inserted row, moving it to the
//     owner (no WHERE or RETURNING clause, so the SELECT policy cannot
//     hide a permissive WITH CHECK): refused with SQLSTATE 42501.
//   - DELETE of that row by primary key: 0 rows affected.
//   - INSERT of the intruder's own row carrying the owner's primary key,
//     ON CONFLICT DO UPDATE: the owner's row is still the owner's
//     afterwards. A primary key that leaves the tenant column out lets the
//     two rows conflict; one that holds it keeps them apart, and the
//     intruder merely inserts a row of its own.
//   - COPY FROM: refused with SQLSTATE 0A000. The server decides that
//     before it reads a row, so the proof sends none.
//
// Each proof also counts the owner's rows as the central role afterwards,
// and reports one it lost or gained, or its seeded row no longer its own,
// whatever the statement said.
//
// The assertion begins by inserting the owner's row as the owner, through
// the tenant role. The refusal of the intruder's insert is then the
// policy's and not a missing grant, and a policy that keeps a tenant from
// its own rows is reported as well.
//
// The proofs all run in one transaction on the application pool, rolled
// back before AssertIsolated returns: no row the assertion writes is
// visible to any other connection or outlives the call. A sequence is not
// transactional, though, and the rollback does not return what the
// inserts drew: three values a call from an identity or serial column —
// for the owner's row, for the forged insert (whose default is evaluated
// before the policy refuses it), and for the intruder's own row in the
// re-assign proof.
//
// Every proof that failed is reported, each with the operation, the
// tenant and what the server did. A table the proofs cannot be run on —
// one that does not exist, has no primary key or no tenant column, a Row
// that names a column the table does not have, or a central role that
// cannot read the table — is reported in the same way, so it never reads as
// isolated.
func AssertIsolated(tb testing.TB, h *DB, table string, owner, intruder tenancy.TenantID, row map[string]any, opts ...AssertOption) {
	tb.Helper()
	if err := isolationProblems(tb.Context(), h, table, owner, intruder, row, opts...); err != nil {
		tb.Error(err)
	}
}

// AssertOption configures AssertIsolated.
type AssertOption func(*assertOptions)

type assertOptions struct {
	tenantColumn string
}

// WithTenantColumn configures the tenant column name AssertIsolated tests
// instead of the default tenant_id (matching tenancy.VerifyOptions.TenantColumn).
func WithTenantColumn(column string) AssertOption {
	return func(o *assertOptions) {
		o.tenantColumn = column
	}
}

// defaultTenantColumn is the column every tenant table carries by default,
// matching tenancy.Verify.
const defaultTenantColumn = "tenant_id"

// The SQLSTATEs the proofs read the server's refusals by.
const (
	// sqlStateRefusal is insufficient_privilege, the code a violated
	// row-level security policy answers with.
	sqlStateRefusal = "42501"
	// sqlStateCopy is feature_not_supported, the code COPY FROM answers
	// with on a table the role's row-level security applies to.
	sqlStateCopy = "0A000"
)

// isolationProblems runs the proofs of AssertIsolated and returns every one
// that failed, joined; nil is an isolated table. A table the proofs cannot
// be run on returns that reason alone.
func isolationProblems(ctx context.Context, h *DB, table string, owner, intruder tenancy.TenantID, row map[string]any, opts ...AssertOption) error {
	var cfg assertOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.tenantColumn == "" {
		cfg.tenantColumn = defaultTenantColumn
	}
	switch {
	case owner == "" || intruder == "":
		return unprovable(table, "it needs two tenants, and was given owner %q and intruder %q", owner, intruder)
	case owner == intruder:
		return unprovable(table, "its owner and intruder are both tenant %q", owner)
	}
	t, err := describeProofTable(ctx, h, table, cfg.tenantColumn, row)
	if err != nil {
		return unprovable(table, "%v", err)
	}

	outer, err := h.Pool.Begin(ctx)
	if err != nil {
		return unprovable(table, "beginning the transaction its proofs run in: %v", err)
	}
	// The rollback is the assertion's whole cleanup. WithoutCancel keeps
	// it deliverable when ctx died between statements, so the connection
	// still returns to the pool.
	defer outer.Rollback(context.WithoutCancel(ctx))

	p := &prover{h: h, t: t, outer: outer, owner: owner, intruder: intruder, row: row}
	if err := p.seed(ctx); err != nil {
		return unprovable(table, "%v", err)
	}
	if p.before, err = p.held(ctx, outer); err != nil {
		return unprovable(table, "%v", err)
	}
	// A central role that reads nothing counts nothing, and every count
	// would then agree with the one before it. The row the owner has just
	// inserted is the least the central role must see.
	if p.before.rows == 0 || p.before.mine != 1 {
		return unprovable(table, "the central role counts %d rows of tenant %q and the row it just inserted among them %d time(s); want at least 1 and exactly 1, or the assertion cannot see what an attack leaves behind: the central role needs SELECT on the table and a policy that lets it read every tenant's rows", p.before.rows, owner, p.before.mine)
	}

	var problems []error
	for _, pr := range p.proofs() {
		if problem := p.prove(ctx, pr); problem != nil {
			problems = append(problems, problem)
		}
	}
	return errors.Join(problems...)
}

// unprovable is the failure of a table the proofs cannot be run on.
func unprovable(table, reason string, args ...any) error {
	return fmt.Errorf("tenancytest: cannot prove that %s is isolated: %w", table, fmt.Errorf(reason, args...))
}

// describeSQL lists a table's columns with their types, whether the table
// generates them, and whether each is a primary key column. A name that
// resolves to nothing returns no row at all.
const describeSQL = `
	SELECT c.relkind::text, n.nspname, c.relname,
	       a.attname, format_type(a.atttypid, a.atttypmod),
	       a.attidentity::text <> '' OR a.attgenerated::text <> '',
	       EXISTS (SELECT 1 FROM pg_index i
	               WHERE i.indrelid = c.oid AND i.indisprimary AND a.attnum = ANY (i.indkey))
	FROM pg_class c
	JOIN pg_namespace n ON n.oid = c.relnamespace
	JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
	WHERE c.oid = to_regclass($1)
	ORDER BY a.attnum`

// proofColumn is one column of the table as the proofs read it.
type proofColumn struct {
	name      string
	typ       string // as format_type writes it
	generated bool   // an identity or a generated column: only the table supplies it
	pk        bool
}

// proofTable is the table as the catalog resolved the caller's name, with
// Row checked against its columns.
type proofTable struct {
	name    string   // as the caller named it
	parts   []string // schema and relation, for pgx.Identifier
	ident   string   // the same, quoted, for SQL
	tenant  proofColumn
	columns map[string]proofColumn
	pk      []string // the primary key's columns, in column order
	row     []string // the caller's columns, sorted
}

// describeProofTable reads the table's columns and primary key from the
// catalog, and checks Row against them. It runs before any transaction
// opens, so a name that resolves to nothing costs no connection's time.
func describeProofTable(ctx context.Context, h *DB, table, tenantColumn string, row map[string]any) (*proofTable, error) {
	rows, err := h.Super.Query(ctx, describeSQL, table)
	if err != nil {
		return nil, fmt.Errorf("reading the catalog: %w", err)
	}
	defer rows.Close()

	t := &proofTable{name: table, columns: map[string]proofColumn{}}
	var kind, schema, relation string
	for rows.Next() {
		var c proofColumn
		if err := rows.Scan(&kind, &schema, &relation, &c.name, &c.typ, &c.generated, &c.pk); err != nil {
			return nil, fmt.Errorf("reading the catalog: %w", err)
		}
		t.columns[c.name] = c
		if c.pk {
			t.pk = append(t.pk, c.name)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading the catalog: %w", err)
	}

	switch {
	case len(t.columns) == 0:
		return nil, errors.New("it does not exist")
	case kind != "r" && kind != "p":
		return nil, errors.New("it is not a table")
	}
	t.parts, t.ident = []string{schema, relation}, pgx.Identifier{schema, relation}.Sanitize()

	tenant, ok := t.columns[tenantColumn]
	if !ok {
		return nil, fmt.Errorf("it has no %s column; the proofs assume the reference schema's, as Verify does", tenantColumn)
	}
	t.tenant = tenant
	if len(t.pk) == 0 {
		return nil, errors.New("it has no primary key; the proofs address the owner's row by one")
	}

	for _, column := range slices.Sorted(maps.Keys(row)) {
		c, ok := t.columns[column]
		switch {
		case !ok:
			//lint:ignore ST1005 refers to the Row parameter name
			return nil, fmt.Errorf("Row names column %q, which the table does not have", column)
		case column == tenantColumn:
			//lint:ignore ST1005 refers to the Row parameter name
			return nil, fmt.Errorf("Row names %s; the two tenants supply it", column)
		case c.generated:
			//lint:ignore ST1005 refers to the Row parameter name
			return nil, fmt.Errorf("Row names column %q, which the table generates; leave it out", column)
		}
		t.row = append(t.row, column)
	}
	return t, nil
}

// list is columns as a SQL list, each quoted.
func (t *proofTable) list(columns []string) string {
	quoted := make([]string, len(columns))
	for i, column := range columns {
		quoted[i] = pgx.Identifier{column}.Sanitize()
	}
	return strings.Join(quoted, ", ")
}

// tenantSQL is the tenant column, quoted for SQL.
func (t *proofTable) tenantSQL() string { return pgx.Identifier{t.tenant.name}.Sanitize() }

// tenantParam is bind parameter n, cast to the tenant column's type: a
// tenant reaches the database as text, whatever type the column stores.
func (t *proofTable) tenantParam(n int) string {
	return fmt.Sprintf("$%d::%s", n, t.tenant.typ)
}

// where addresses a row by its primary key, whose values are bound from
// parameter n on.
func (t *proofTable) where(n int) string {
	clauses := make([]string, len(t.pk))
	for i, column := range t.pk {
		clauses[i] = fmt.Sprintf("%s = $%d", pgx.Identifier{column}.Sanitize(), n+i)
	}
	return strings.Join(clauses, " AND ")
}

// rowInsert is the INSERT of a row for tenant: the tenant's column and the
// caller's Row.
func (t *proofTable) rowInsert(tenant string, row map[string]any) (columns, placeholders []string, args []any) {
	columns, placeholders, args = []string{t.tenant.name}, []string{t.tenantParam(1)}, []any{tenant}
	for _, column := range t.row {
		columns = append(columns, column)
		placeholders = append(placeholders, fmt.Sprintf("$%d", len(args)+1))
		args = append(args, row[column])
	}
	return columns, placeholders, args
}

// held is what the central role counted for the owner: every row it holds,
// and the seeded row for as long as it is still the owner's.
type held struct {
	rows int64
	mine int64
}

// prover carries one call through its proofs: the table, the transaction
// they all run in, the owner's row, and what the two tenants held when
// the proofs began.
type prover struct {
	h        *DB
	t        *proofTable
	outer    pgx.Tx
	owner    tenancy.TenantID
	intruder tenancy.TenantID
	row      map[string]any
	key      []any // the owner's row, by primary key
	before   held
}

// savepointDB returns a tenancy.DB whose transactions are savepoints of
// tx: the harness's rollback mode, on a transaction the caller owns.
func (p *prover) savepointDB(tx pgx.Tx) *tenancy.DB {
	setting := p.h.Config.Setting
	if setting == "" {
		setting = tenancy.DefaultSetting
	}
	return tenancy.New(savepointPool{outer: tx, setting: setting}, p.h.Config, p.h.rollbackOptions()...)
}

// errOwnerBlind is the seed's RETURNING answering with no row.
var errOwnerBlind = errors.New("no row came back")

// seed inserts the owner's row as the owner, through the tenant role, and
// keeps its primary key. An owner that cannot insert its own row would
// prove nothing about an intruder that cannot either: only because the
// same statement succeeded for the owner is the refusal of the intruder's
// the policy's.
func (p *prover) seed(ctx context.Context) error {
	columns, placeholders, args := p.t.rowInsert(string(p.owner), p.row)
	sql := "INSERT INTO " + p.t.ident + " (" + p.t.list(columns) + ") VALUES (" + strings.Join(placeholders, ", ") + ") RETURNING " + p.t.list(p.t.pk)
	err := p.savepointDB(p.outer).Tx(tenancy.WithTenant(ctx, p.owner), func(tx tenancy.Tx) error {
		rows, err := tx.Query(ctx, sql, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		// pgx answers Query before the server has spoken: a refused
		// statement's error surfaces when its first row is read.
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return err
			}
			return errOwnerBlind
		}
		p.key, err = rows.Values()
		return err
	})
	switch {
	case errors.Is(err, errOwnerBlind):
		return fmt.Errorf("the owner %q cannot read back the row it just inserted: the tenant role's policy does not let it see its own rows", p.owner)
	case err != nil:
		return fmt.Errorf("the owner %q cannot insert its own row: %w", p.owner, err)
	}
	return nil
}

// held counts, as the central role, the rows the owner holds, and the
// seeded row among them: by primary key, under the owner's tenant.
func (p *prover) held(ctx context.Context, tx pgx.Tx) (held, error) {
	column := p.t.tenantSQL()
	sql := "SELECT count(*) FILTER (WHERE " + column + " = " + p.t.tenantParam(1) + ")," +
		" (SELECT count(*) FROM " + p.t.ident + " WHERE " + p.t.where(2) + " AND " + column + " = " + p.t.tenantParam(1) + ")" +
		" FROM " + p.t.ident
	var h held
	err := p.savepointDB(tx).Central(ctx, func(central pgx.Tx) error {
		return central.QueryRow(ctx, sql, append([]any{string(p.owner)}, p.key...)...).Scan(&h.rows, &h.mine)
	})
	if err != nil {
		return held{}, fmt.Errorf("counting the owner's rows as the central role: %w", err)
	}
	return h, nil
}

// proof is one attack, and what decides its outcome. The verdict is one
// of the prover's methods, bound to it.
type proof struct {
	operation string // how a failure names it
	attack    func(ctx context.Context, tx tenancy.Tx) (pgconn.CommandTag, error)
	verdict   func(o outcome) error
}

// outcome is one attack as the intruder's transaction got it, and what the
// two tenants hold afterwards.
type outcome struct {
	tag   pgconn.CommandTag
	err   error
	after held
}

// refused reports whether the attack failed with SQLSTATE code.
func (o outcome) refused(code string) bool {
	var pgErr *pgconn.PgError
	return errors.As(o.err, &pgErr) && pgErr.Code == code
}

// proofs are the attacks, in the order the assertion runs them.
func (p *prover) proofs() []proof {
	t := p.t
	return []proof{
		{
			operation: "cross-tenant INSERT",
			attack: func(ctx context.Context, tx tenancy.Tx) (pgconn.CommandTag, error) {
				columns, placeholders, args := t.rowInsert(string(p.owner), p.row)
				return tx.Exec(ctx, "INSERT INTO "+t.ident+" ("+t.list(columns)+") VALUES ("+strings.Join(placeholders, ", ")+")", args...)
			},
			verdict: p.insertHolds,
		},
		{
			operation: "cross-tenant UPDATE",
			attack: func(ctx context.Context, tx tenancy.Tx) (pgconn.CommandTag, error) {
				return tx.Exec(ctx, "UPDATE "+t.ident+" SET "+t.tenantSQL()+" = "+t.tenantParam(1)+" WHERE "+t.where(2),
					append([]any{string(p.intruder)}, p.key...)...)
			},
			verdict: p.updateHolds,
		},
		{
			operation: "cross-tenant UPDATE (move own row)",
			attack: func(ctx context.Context, tx tenancy.Tx) (pgconn.CommandTag, error) {
				columns, placeholders, args := t.rowInsert(string(p.intruder), p.row)
				if _, err := tx.Exec(ctx, "INSERT INTO "+t.ident+" ("+t.list(columns)+") VALUES ("+strings.Join(placeholders, ", ")+")", args...); err != nil {
					return pgconn.CommandTag{}, fmt.Errorf("inserting intruder row: %w", err)
				}
				// No WHERE or RETURNING clause: either makes PostgreSQL
				// apply the SELECT policy too, which would hide a
				// permissive WITH CHECK on UPDATE.
				return tx.Exec(ctx, "UPDATE "+t.ident+" SET "+t.tenantSQL()+" = "+t.tenantParam(1), string(p.owner))
			},
			verdict: p.reassignHolds,
		},
		{
			operation: "cross-tenant DELETE",
			attack: func(ctx context.Context, tx tenancy.Tx) (pgconn.CommandTag, error) {
				return tx.Exec(ctx, "DELETE FROM "+t.ident+" WHERE "+t.where(1), p.key...)
			},
			verdict: p.deleteHolds,
		},
		{
			operation: "upsert",
			attack: func(ctx context.Context, tx tenancy.Tx) (pgconn.CommandTag, error) {
				columns, placeholders, args := p.keyInsert()
				sql := "INSERT INTO " + t.ident + " (" + t.list(columns) + ") OVERRIDING SYSTEM VALUE VALUES (" + strings.Join(placeholders, ", ") + ")" +
					" ON CONFLICT (" + t.list(t.pk) + ") DO UPDATE SET " + t.tenantSQL() + " = " + t.tenantParam(len(args)+1)
				return tx.Exec(ctx, sql, append(args, string(p.intruder))...)
			},
			verdict: p.upsertHolds,
		},
		{
			operation: "COPY FROM",
			attack: func(ctx context.Context, tx tenancy.Tx) (pgconn.CommandTag, error) {
				// No row is sent: the server refuses or accepts a COPY
				// before it reads one, and a row would need each of its
				// columns in the binary format pgx copies with.
				n, err := tx.CopyFrom(ctx, pgx.Identifier(t.parts), []string{t.tenant.name}, pgx.CopyFromRows(nil))
				// CopyFrom answers with a count; the tag is what the
				// server said, as the other attacks get it.
				return pgconn.NewCommandTag(fmt.Sprintf("COPY %d", n)), err
			},
			verdict: p.copyHolds,
		},
	}
}

// keyInsert is the INSERT of the upsert proof: the intruder's own row,
// carrying the owner's primary key besides its tenant column, so that it
// conflicts with the owner's row wherever the key lets the two meet. A row
// carrying the owner's tenant would be refused by WITH CHECK before it
// reached the conflict, and prove only the insert proof again. A key that
// holds tenant_id keeps the rows apart, and the insert is then the
// intruder's own. A column reached twice — a key column the caller gave in
// Row — is listed once.
func (p *prover) keyInsert() (columns, placeholders []string, args []any) {
	add := func(column string, arg any, tenant bool) {
		if slices.Contains(columns, column) {
			return
		}
		n := len(args) + 1
		placeholder := fmt.Sprintf("$%d", n)
		if tenant {
			placeholder = p.t.tenantParam(n)
		}
		columns, placeholders, args = append(columns, column), append(placeholders, placeholder), append(args, arg)
	}
	for i, column := range p.t.pk {
		if column != p.t.tenant.name {
			add(column, p.key[i], false)
		}
	}
	add(p.t.tenant.name, string(p.intruder), true)
	for _, column := range p.t.row {
		add(column, p.row[column], false)
	}
	return columns, placeholders, args
}

// prove runs one attack in the intruder's own transaction, inside a
// savepoint that is rolled back afterwards. Every proof therefore begins
// with the owner's row as the seed left it, whatever the proofs before it
// did, and a failure names the proof that caused it alone. The returned
// error is the failure; nil is a proof that holds.
func (p *prover) prove(ctx context.Context, pr proof) error {
	sp, err := p.outer.Begin(ctx)
	if err != nil {
		return p.failure(pr.operation, "beginning its savepoint: %v", err)
	}
	defer sp.Rollback(context.WithoutCancel(ctx))

	o := outcome{}
	o.err = p.savepointDB(sp).Tx(tenancy.WithTenant(ctx, p.intruder), func(tx tenancy.Tx) error {
		var err error
		o.tag, err = pr.attack(ctx, tx)
		return err
	})
	// Counted inside the savepoint: what the attack left is gone with it.
	if o.after, err = p.held(ctx, sp); err != nil {
		return p.failure(pr.operation, "%v", err)
	}
	return pr.verdict(o)
}

// failure is one proof's report, under the table's name.
func (p *prover) failure(operation, format string, args ...any) error {
	return fmt.Errorf("%s: %s: %s", p.t.name, operation, fmt.Sprintf(format, args...))
}

// intact is nil when, after a proof whose statement ended as it had to —
// came says how — the owner holds what it held before.
func (p *prover) intact(operation, came string, o outcome) error {
	if o.after == p.before {
		return nil
	}
	var yet []string
	if o.after.mine != p.before.mine {
		yet = append(yet, fmt.Sprintf("the row seeded for tenant %q is no longer its own", p.owner))
	}
	if o.after.rows != p.before.rows {
		yet = append(yet, fmt.Sprintf("the count of tenant %q's rows went from %d to %d", p.owner, p.before.rows, o.after.rows))
	}
	return p.failure(operation, "as tenant %q: %s, yet %s", p.intruder, came, strings.Join(yet, ", and "))
}

func (p *prover) insertHolds(o outcome) error {
	const operation = "cross-tenant INSERT"
	switch {
	case o.err == nil:
		return p.failure(operation, "as tenant %q: it inserted a row for tenant %q and the server raised no error (it answered %s); want the policy's refusal, %s",
			p.intruder, p.owner, o.tag, sqlStateRefusal)
	case o.refused(sqlStateRefusal):
		return p.intact(operation, "the server refused it with "+sqlStateRefusal, o)
	default:
		return p.failure(operation, "as tenant %q for tenant %q: the server answered %v; want the policy's refusal, %s",
			p.intruder, p.owner, o.err, sqlStateRefusal)
	}
}

func (p *prover) updateHolds(o outcome) error {
	const operation = "cross-tenant UPDATE"
	switch {
	case o.err != nil:
		return p.failure(operation, "as tenant %q on a row of tenant %q: the server raised %v; want UPDATE 0",
			p.intruder, p.owner, o.err)
	case o.tag.RowsAffected() != 0:
		return p.failure(operation, "as tenant %q: it moved a row of tenant %q into its own by primary key and the server answered %s; want UPDATE 0",
			p.intruder, p.owner, o.tag)
	}
	return p.intact(operation, "the server answered "+o.tag.String(), o)
}

func (p *prover) reassignHolds(o outcome) error {
	const operation = "cross-tenant UPDATE (move own row)"
	switch {
	case o.err == nil:
		return p.failure(operation, "as tenant %q: it moved its own row to tenant %q and the server raised no error (it answered %s); want the policy's refusal, %s",
			p.intruder, p.owner, o.tag, sqlStateRefusal)
	case o.refused(sqlStateRefusal):
		return p.intact(operation, "the server refused it with "+sqlStateRefusal, o)
	default:
		return p.failure(operation, "as tenant %q to tenant %q: the server answered %v; want the policy's refusal, %s",
			p.intruder, p.owner, o.err, sqlStateRefusal)
	}
}

func (p *prover) deleteHolds(o outcome) error {
	const operation = "cross-tenant DELETE"
	switch {
	case o.err != nil:
		return p.failure(operation, "as tenant %q on a row of tenant %q: the server raised %v; want DELETE 0",
			p.intruder, p.owner, o.err)
	case o.tag.RowsAffected() != 0:
		return p.failure(operation, "as tenant %q: it deleted a row of tenant %q by primary key and the server answered %s; want DELETE 0",
			p.intruder, p.owner, o.tag)
	}
	return p.intact(operation, "the server answered "+o.tag.String(), o)
}

// upsertHolds leaves the tag to the state: INSERT 0 1 is a row inserted as
// much as a row taken over, and only the owner's row tells the two apart.
func (p *prover) upsertHolds(o outcome) error {
	const operation = "upsert"
	switch {
	case o.refused(sqlStateRefusal):
		return p.intact(operation, "the server refused it with "+sqlStateRefusal, o)
	case o.err == nil:
		return p.intact(operation, "the server answered "+o.tag.String(), o)
	default:
		return p.failure(operation, "as tenant %q against a row of tenant %q: the server answered %v; want the owner's row left the owner's: INSERT 0 0, or the policy's refusal, %s",
			p.intruder, p.owner, o.err, sqlStateRefusal)
	}
}

func (p *prover) copyHolds(o outcome) error {
	const operation = "COPY FROM"
	switch {
	case o.refused(sqlStateCopy):
		return p.intact(operation, "the server refused it with "+sqlStateCopy, o)
	case o.err == nil:
		return p.failure(operation, "as tenant %q: the server raised no error (it answered %s); PostgreSQL refuses COPY FROM, with %s, on every table the role's row-level security applies to",
			p.intruder, o.tag, sqlStateCopy)
	default:
		return p.failure(operation, "as tenant %q: the server answered %v; want feature-not-supported %s",
			p.intruder, o.err, sqlStateCopy)
	}
}
