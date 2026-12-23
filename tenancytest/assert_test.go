package tenancytest_test

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Roostly-Family/go-tenancy"
	"github.com/Roostly-Family/go-tenancy/tenancytest"
)

// The proofs as a failure names each of them.
const (
	proofInsert   = "cross-tenant INSERT"
	proofUpdate   = "cross-tenant UPDATE"
	proofReassign = "cross-tenant UPDATE (move own row)"
	proofDelete   = "cross-tenant DELETE"
	proofUpsert   = "upsert"
	proofCopy     = "COPY FROM"
)

var (
	acme    = tenancy.TenantID("acme")
	globex  = tenancy.TenantID("globex")
	itemRow = map[string]any{"name": "wrench"}
)

// everyProof is every proof the assertion runs, in its order.
var everyProof = []string{proofInsert, proofUpdate, proofReassign, proofDelete, proofUpsert, proofCopy}

// leakSaid is what a proof reports when its fault is seeded on items and
// globex attacks acme: the operation, the tenant, and what came back.
var leakSaid = map[string]string{
	proofInsert:   `cross-tenant INSERT: as tenant "globex": it inserted a row for tenant "acme" and the server raised no error (it answered INSERT 0 1); want the policy's refusal, 42501`,
	proofUpdate:   `cross-tenant UPDATE: as tenant "globex": it moved a row of tenant "acme" into its own by primary key and the server answered UPDATE 1; want UPDATE 0`,
	proofReassign: `cross-tenant UPDATE (move own row): as tenant "globex": it moved its own row to tenant "acme" and the server raised no error (it answered UPDATE 1); want the policy's refusal, 42501`,
	proofDelete:   `cross-tenant DELETE: as tenant "globex": it deleted a row of tenant "acme" by primary key and the server answered DELETE 1; want DELETE 0`,
	proofUpsert:   `upsert: as tenant "globex": the server answered INSERT 0 1, yet the row seeded for tenant "acme" is no longer its own, and the count of tenant "acme"'s rows went from 1 to 0`,
	proofCopy:     `COPY FROM: as tenant "globex": the server raised no error (it answered COPY 0); PostgreSQL refuses COPY FROM, with 0A000, on every table the role's row-level security applies to`,
}

func TestAssertIsolatedPassesOnReferenceSchema(t *testing.T) {
	h := tenancytest.New(t)
	migrateItems(t, h)

	// Rows the test held first, for the same two tenants: the proofs must
	// leave them as they found them.
	seedItem(t, h, acme, "existing")
	seedItem(t, h, globex, "theirs")

	tenancytest.AssertIsolated(t, h, "items", acme, globex, itemRow)
	tenancytest.AssertIsolated(t, h, "public.items", acme, globex, itemRow)

	// A failure of either call fails the test. What is left to check is
	// that nothing the assertion wrote survived it, and that its
	// transaction gave the connection back.
	total, mine, theirs := countItems(t, h)
	if total != 2 || mine != 1 || theirs != 1 {
		t.Fatalf("after two AssertIsolated calls items holds %d rows, %d for acme and %d for globex; want the 2 that were there first, 1 each", total, mine, theirs)
	}
	requireConnectionReleased(t, h)

	// The one thing the rollback does not take back. A sequence is not
	// transactional: the two rows seeded above took ids 1 and 2, and each
	// call drew three more — for the owner's row, for the forged insert
	// (whose default is evaluated before the policy refuses it), and for
	// the intruder's own row in the re-assign proof — for rows that no
	// longer exist.
	var last int64
	if err := h.Super.QueryRow(context.Background(), `SELECT last_value FROM items_id_seq`).Scan(&last); err != nil {
		t.Fatalf("read the items sequence: %v", err)
	}
	if last != 8 {
		t.Fatalf("the items sequence stands at %d after two rows and two AssertIsolated calls; want 8: each call draws three ids, for the owner's row, the forged insert, and the intruder's re-assign row, that its rollback does not return", last)
	}
}

// TestAssertIsolatedFailsOnSeededFaults seeds each fault the proofs exist
// for, and requires that exactly the proofs that must catch it do, each
// saying what the server did. Every fault is removed again, and the
// assertions pass once more.
func TestAssertIsolatedFailsOnSeededFaults(t *testing.T) {
	policy := isolationPolicy(t)
	const recreate = `DROP POLICY tenant_isolation ON items`

	faults := []struct {
		name   string
		seed   []string
		undo   []string
		caught []string          // the proofs that must fail, in order
		said   map[string]string // their messages, where a fault has others than leakSaid
	}{
		{
			// The USING expression still hides the owner's row, so the
			// insert and the move-own-row update (both checked by WITH
			// CHECK alone) are let through.
			name:   "a permissive WITH CHECK",
			seed:   []string{recreate, edited(t, policy, "WITH CHECK ("+tenantMatches+")", "WITH CHECK (true)")},
			undo:   []string{recreate, policy},
			caught: []string{proofInsert, proofReassign},
		},
		{
			// The owner's row is now visible, so the update, the delete
			// and the upsert reach it; the insert is still refused by WITH
			// CHECK, and COPY still is because row-level security applies.
			name:   "a USING (true) policy",
			seed:   []string{recreate, edited(t, policy, "USING ("+tenantMatches+")", "USING (true)")},
			undo:   []string{recreate, policy},
			caught: []string{proofUpdate, proofDelete, proofUpsert},
		},
		{
			// The fault COPY FROM needs: PostgreSQL refuses it exactly when
			// the role's row-level security applies to the table, so only
			// switching that off gets it accepted — and lets every write
			// through with it. Without RLS the unqualified UPDATE in the
			// re-assign proof touches both the owner's and intruder's rows.
			name:   "row-level security disabled",
			seed:   []string{`ALTER TABLE items DISABLE ROW LEVEL SECURITY`},
			undo:   []string{`ALTER TABLE items ENABLE ROW LEVEL SECURITY`},
			caught: everyProof,
			said: map[string]string{
				proofReassign: `cross-tenant UPDATE (move own row): as tenant "globex": it moved its own row to tenant "acme" and the server raised no error (it answered UPDATE 2); want the policy's refusal, 42501`,
			},
		},
		{
			// A grant the tenant role lacks refuses the statement, and a
			// refusal is not "0 rows affected": it is not a proof.
			name:   "UPDATE and DELETE not granted",
			seed:   []string{`REVOKE UPDATE, DELETE ON items FROM tenant_app`},
			undo:   []string{`GRANT UPDATE, DELETE ON items TO tenant_app`},
			caught: []string{proofUpdate, proofDelete},
			said: map[string]string{
				proofUpdate: `cross-tenant UPDATE: as tenant "globex" on a row of tenant "acme": the server raised ERROR: permission denied for table items (SQLSTATE 42501); want UPDATE 0`,
				proofDelete: `cross-tenant DELETE: as tenant "globex" on a row of tenant "acme": the server raised ERROR: permission denied for table items (SQLSTATE 42501); want DELETE 0`,
			},
		},
	}

	for _, fault := range faults {
		t.Run(fault.name, func(t *testing.T) {
			h := tenancytest.New(t)
			migrateItems(t, h)

			// With the fault seeded, exactly the proofs that must catch it
			// fail, in the assertion's order, and each says what came back.
			exec(t, h, fault.seed)
			err := tenancytest.IsolationProblems(context.Background(), h, "items", acme, globex, itemRow)
			problems := requireProblems(t, err, len(fault.caught))
			for i, proof := range fault.caught {
				want := leakSaid[proof]
				if other, ok := fault.said[proof]; ok {
					want = other
				}
				if problems[i] != "items: "+want {
					t.Fatalf("failure %d says:\n%s\nwant:\n%s", i, problems[i], "items: "+want)
				}
			}
			for _, proof := range everyProof {
				if slices.Contains(fault.caught, proof) {
					continue
				}
				for _, problem := range problems {
					if strings.HasPrefix(problem, "items: "+proof+": ") {
						t.Fatalf("the %s proof reported a failure it must not:\n%s", proof, problem)
					}
				}
			}

			// Nothing the failing proofs wrote outlived the call, and its
			// transaction gave the connection back all the same.
			if total, _, _ := countItems(t, h); total != 0 {
				t.Fatalf("items holds %d rows after a failing AssertIsolated; it rolls back whatever it wrote", total)
			}
			requireConnectionReleased(t, h)

			// The fault removed, the table is isolated again.
			exec(t, h, fault.undo)
			requireIsolated(t, h)
		})
	}
}

// TestAssertIsolatedRefusesATableItCannotProve: a table the proofs cannot
// be run on is reported, never read as isolated. Each case is a way an
// application's table or call can fall outside what the proofs assume.
func TestAssertIsolatedRefusesATableItCannotProve(t *testing.T) {
	// A case leaves table empty for items and row nil for a well-formed
	// row of items.
	cases := []struct {
		name        string
		ddl         []string
		table       string
		emptyTenant bool // the intruder is given as no tenant at all
		same        bool // the intruder is the owner
		row         map[string]any
		want        string
	}{
		{
			name:  "a missing table",
			table: "missing",
			want:  `tenancytest: cannot prove that missing is isolated: it does not exist`,
		},
		{
			name:  "no primary key",
			ddl:   []string{`CREATE TABLE unkeyed (tenant_id text NOT NULL, name text NOT NULL)`},
			table: "unkeyed",
			want:  `tenancytest: cannot prove that unkeyed is isolated: it has no primary key; the proofs address the owner's row by one`,
		},
		{
			name:  "no tenant_id column",
			ddl:   []string{`CREATE TABLE untended (id bigint PRIMARY KEY, name text NOT NULL)`},
			table: "untended",
			want:  `tenancytest: cannot prove that untended is isolated: it has no tenant_id column`,
		},
		{
			name: "Row names a column the table does not have",
			row:  map[string]any{"name": "wrench", "colour": "red"},
			want: `Row names column "colour", which the table does not have`,
		},
		{
			name: "Row names tenant_id",
			row:  map[string]any{"tenant_id": "acme", "name": "wrench"},
			want: `Row names tenant_id; the two tenants supply it`,
		},
		{
			name: "Row names the generated key",
			row:  map[string]any{"id": int64(1), "name": "wrench"},
			want: `Row names column "id", which the table generates`,
		},
		{
			name: "Row leaves out a required column",
			row:  map[string]any{},
			want: `the owner "acme" cannot insert its own row: ERROR: null value in column "name"`,
		},
		{
			// Only the assertion's own guard stands between this call and a
			// pass: every proof would be a tenant acting on its own row.
			name: "the same tenant as owner and intruder",
			same: true,
			want: `its owner and intruder are both tenant "acme"`,
		},
		{
			name:        "no tenant at all",
			emptyTenant: true,
			want:        `it needs two tenants, and was given owner "acme" and intruder ""`,
		},
		{
			name: "a central role that cannot read the table",
			ddl:  []string{`DROP POLICY central_access ON items`},
			want: `the central role counts 0 rows of tenant "acme" and the row it just inserted among them 0 time(s)`,
		},
		{
			// The same 42501 the policy refuses with: told apart only
			// because the owner's own insert is tried first.
			name: "an owner that cannot insert",
			ddl:  []string{`REVOKE INSERT ON items FROM tenant_app`},
			want: `the owner "acme" cannot insert its own row: ERROR: permission denied for table items (SQLSTATE 42501)`,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := tenancytest.New(t)
			migrateItems(t, h)
			exec(t, h, c.ddl)

			intruder, table := globex, c.table
			switch {
			case c.emptyTenant:
				intruder = ""
			case c.same:
				intruder = acme
			}
			if table == "" {
				table = "items"
			}
			row := itemRow
			if c.row != nil {
				row = c.row
			}
			err := tenancytest.IsolationProblems(context.Background(), h, table, acme, intruder, row)
			if err == nil {
				t.Fatalf("AssertIsolated on %q passed; want it refused: %s", table, c.want)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("AssertIsolated on %q said:\n%s\nwant it to say %q", table, err, c.want)
			}
		})
	}
}

// TestAssertIsolatedProvesACompositeKeyAndAUuidTenant runs the proofs on a
// table shaped unlike items: the primary key holds tenant_id and a column
// the application supplies, and the tenant column is not text.
func TestAssertIsolatedProvesACompositeKeyAndAUuidTenant(t *testing.T) {
	h := tenancytest.New(t)
	exec(t, h, []string{
		`CREATE TABLE labels (
			tenant_id uuid NOT NULL,
			name text NOT NULL,
			color text NOT NULL,
			PRIMARY KEY (tenant_id, name)
		)`,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON labels TO tenant_app`,
		`GRANT SELECT ON labels TO tenant_admin`,
		`ALTER TABLE labels ENABLE ROW LEVEL SECURITY`,
		`ALTER TABLE labels FORCE ROW LEVEL SECURITY`,
		`CREATE POLICY tenant_isolation ON labels TO tenant_app
			USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
			WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)`,
		`CREATE POLICY central_access ON labels TO tenant_admin USING (true)`,
		`CREATE POLICY bare_login_deny ON labels AS RESTRICTIVE TO tenancytest_login USING (false)`,
	})

	const (
		maker  = tenancy.TenantID("11111111-1111-1111-1111-111111111111")
		rival  = tenancy.TenantID("22222222-2222-2222-2222-222222222222")
		policy = "tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid"
	)
	label := map[string]any{"name": "priority", "color": "red"}
	ctx := context.Background()

	prove := func() error {
		return tenancytest.IsolationProblems(ctx, h, "labels", maker, rival, label)
	}
	if err := prove(); err != nil {
		t.Fatalf("AssertIsolated on an isolated composite key failed:\n%v", err)
	}

	// A visible row is moved by its composite key and deleted by it. The
	// upsert is not among the failures, and cannot be: a key that holds
	// tenant_id keeps the intruder's row from conflicting with the owner's,
	// however permissive the policy, so the intruder only inserts its own.
	exec(t, h, []string{
		`DROP POLICY tenant_isolation ON labels`,
		`CREATE POLICY tenant_isolation ON labels TO tenant_app USING (true) WITH CHECK (` + policy + `)`,
	})
	problems := requireProblems(t, prove(), 2)
	for i, proof := range []string{proofUpdate, proofDelete} {
		if !strings.HasPrefix(problems[i], "labels: "+proof+": as tenant "+strconv.Quote(string(rival))+": it ") {
			t.Fatalf("failure %d is %q; want the %s proof's", i, problems[i], proof)
		}
	}

	exec(t, h, []string{
		`DROP POLICY tenant_isolation ON labels`,
		`CREATE POLICY tenant_isolation ON labels TO tenant_app USING (` + policy + `) WITH CHECK (` + policy + `)`,
	})
	if err := prove(); err != nil {
		t.Fatalf("AssertIsolated after the fault was removed failed:\n%v", err)
	}
	var n int
	if err := h.Central(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM labels`).Scan(&n)
	}); err != nil || n != 0 {
		t.Fatalf("labels holds %d rows after three AssertIsolated calls (err %v), want 0", n, err)
	}
}

// TestAssertIsolatedCatchesReassignWithStrictInsert verifies the move-own-row
// UPDATE proof catches a permissive UPDATE WITH CHECK even when INSERT is
// properly guarded.
func TestAssertIsolatedCatchesReassignWithStrictInsert(t *testing.T) {
	h := tenancytest.New(t)
	migrateItems(t, h)
	exec(t, h, []string{
		`DROP POLICY tenant_isolation ON items`,
		`CREATE POLICY tenant_select ON items FOR SELECT TO tenant_app USING (` + tenantMatches + `)`,
		`CREATE POLICY tenant_insert ON items FOR INSERT TO tenant_app WITH CHECK (` + tenantMatches + `)`,
		`CREATE POLICY tenant_update ON items FOR UPDATE TO tenant_app USING (` + tenantMatches + `) WITH CHECK (true)`,
		`CREATE POLICY tenant_delete ON items FOR DELETE TO tenant_app USING (` + tenantMatches + `)`,
	})

	err := tenancytest.IsolationProblems(context.Background(), h, "items", acme, globex, itemRow)
	problems := requireProblems(t, err, 1)
	want := "items: " + leakSaid[proofReassign]
	if problems[0] != want {
		t.Fatalf("failure says:\n%s\nwant:\n%s", problems[0], want)
	}
}

// TestAssertIsolatedWithTenantColumn verifies custom tenant column support.
func TestAssertIsolatedWithTenantColumn(t *testing.T) {
	h := tenancytest.New(t)
	exec(t, h, []string{
		`CREATE TABLE org_items (
			id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			org_id text NOT NULL,
			name text NOT NULL
		)`,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON org_items TO tenant_app`,
		`GRANT SELECT ON org_items TO tenant_admin`,
		`ALTER TABLE org_items ENABLE ROW LEVEL SECURITY`,
		`ALTER TABLE org_items FORCE ROW LEVEL SECURITY`,
		`CREATE POLICY tenant_isolation ON org_items TO tenant_app
			USING (org_id = NULLIF(current_setting('app.tenant_id', true), ''))
			WITH CHECK (org_id = NULLIF(current_setting('app.tenant_id', true), ''))`,
		`CREATE POLICY central_access ON org_items TO tenant_admin USING (true)`,
		`CREATE POLICY bare_login_deny ON org_items AS RESTRICTIVE TO tenancytest_login USING (false)`,
	})

	tenancytest.AssertIsolated(t, h, "org_items", acme, globex, itemRow, tenancytest.WithTenantColumn("org_id"))
}

// tenantMatches is the reference policy's expression: the tenant column
// against the session setting.
const tenantMatches = "tenant_id = NULLIF(current_setting('app.tenant_id', true), '')"

// isolationPolicy is the statement of the reference migration that
// protects items for the tenant role.
func isolationPolicy(t *testing.T) string {
	t.Helper()
	for _, stmt := range itemsMigration() {
		if strings.HasPrefix(stmt, "CREATE POLICY tenant_isolation ON ") {
			return stmt
		}
	}
	t.Fatal("itemsMigration no longer creates the tenant_isolation policy")
	return ""
}

// edited is stmt with old replaced by new; a stmt that does not carry old
// would seed no fault at all, which is a failure of the test and not a
// pass of the assertion.
func edited(t *testing.T, stmt, old, new string) string {
	t.Helper()
	edited := strings.Replace(stmt, old, new, 1)
	if edited == stmt {
		t.Fatalf("the reference policy no longer carries %q:\n%s", old, stmt)
	}
	return edited
}

// requireIsolated fails unless the proofs hold on items as the reference
// migration protects it.
func requireIsolated(t *testing.T, h *tenancytest.DB) {
	t.Helper()
	if err := tenancytest.IsolationProblems(context.Background(), h, "items", acme, globex, itemRow); err != nil {
		t.Fatalf("AssertIsolated on the reference schema failed:\n%v", err)
	}
}

// requireProblems fails unless err is the failure of exactly n proofs, and
// returns their messages.
func requireProblems(t *testing.T, err error, n int) []string {
	t.Helper()
	if err == nil {
		t.Fatalf("AssertIsolated passed; want the failure of %d proof(s)", n)
	}
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		t.Fatalf("AssertIsolated returned one failure where %d proofs were expected:\n%v", n, err)
	}
	var problems []string
	for _, problem := range joined.Unwrap() {
		problems = append(problems, problem.Error())
	}
	if len(problems) != n {
		t.Fatalf("%d proofs failed, want %d:\n%s", len(problems), n, strings.Join(problems, "\n"))
	}
	return problems
}

// seedItem inserts a row as the tenant itself, through the package.
func seedItem(t *testing.T, h *tenancytest.DB, tenant tenancy.TenantID, name string) {
	t.Helper()
	err := h.Tx(tenancy.WithTenant(context.Background(), tenant), func(tx tenancy.Tx) error {
		_, err := tx.Exec(context.Background(), `INSERT INTO items (tenant_id, name) VALUES ($1, $2)`, string(tenant), name)
		return err
	})
	if err != nil {
		t.Fatalf("seed an item for %q: %v", tenant, err)
	}
}

// countItems counts rows as the central role: every row, and each of the
// two tenants'.
func countItems(t *testing.T, h *tenancytest.DB) (total, mine, theirs int64) {
	t.Helper()
	err := h.Central(context.Background(), func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(),
			`SELECT count(*), count(*) FILTER (WHERE tenant_id = $1), count(*) FILTER (WHERE tenant_id = $2) FROM items`,
			string(acme), string(globex)).Scan(&total, &mine, &theirs)
	})
	if err != nil {
		t.Fatalf("count items as the central role: %v", err)
	}
	return total, mine, theirs
}

// exec runs schema statements through the pool that owns the schema.
func exec(t *testing.T, h *tenancytest.DB, stmts []string) {
	t.Helper()
	for _, stmt := range stmts {
		if _, err := h.Super.Exec(context.Background(), stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
}

// requireConnectionReleased gives pgxpool a moment to finish its
// asynchronous release, then requires that no connection is still held.
func requireConnectionReleased(t *testing.T, h *tenancytest.DB) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for h.Pool.Stat().AcquiredConns() > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if acquired := h.Pool.Stat().AcquiredConns(); acquired != 0 {
		t.Fatalf("%d connection(s) are still acquired after AssertIsolated returned; its transaction was left open", acquired)
	}
}
