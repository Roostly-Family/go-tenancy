package tenancy

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestWithSettingsRejectsCaseVariantTenantSetting(t *testing.T) {
	db := New(&fakePool{}, Config{}, WithSettings(func(context.Context) []Setting {
		return []Setting{{Name: "APP.TENANT_ID", Value: "evil"}}
	}))
	_, err := db.settingsFor(context.Background())
	if err == nil || !strings.Contains(err.Error(), "tenant") {
		t.Fatalf("expected error for APP.TENANT_ID override, got %v", err)
	}
}

func TestHasTxControl(t *testing.T) {
	reject := []string{
		"BEGIN",
		"begin;",
		"START TRANSACTION",
		"COMMIT",
		"ROLLBACK",
		"END",
		"ABORT",
		"PREPARE TRANSACTION 'x'",
		"  -- leading comment\nCOMMIT",
		"/* outer /* nested */ comment */ ROLLBACK",
		"/* comment */ BEGIN",
		"SELECT 1; COMMIT",
		"SELECT 1; /* mid */ ROLLBACK; SELECT 2",
		"SELECT 'ok'; -- comment\nBEGIN",
	}
	for _, sql := range reject {
		if !hasTxControl(sql) {
			t.Errorf("hasTxControl(%q) = false, want true", sql)
		}
	}
	allow := []string{
		"SELECT 1",
		"SELECT beginning FROM items",
		"UPDATE orders SET endpoint = 'x'",
		"INSERT INTO t (a) VALUES (1)",
		"/* unclosed comment",
		"-- only a comment",
		"INSERT INTO t (note) VALUES ('a; COMMIT; b')",
		"SELECT $$x; ROLLBACK; y$$",
		"SELECT $tag$x; BEGIN; y$tag$",
	}
	for _, sql := range allow {
		if hasTxControl(sql) {
			t.Errorf("hasTxControl(%q) = true, want false", sql)
		}
	}
}

func TestBatchRejectsNilAndMidBatchTxControl(t *testing.T) {
	db := New(&fakePool{}, Config{})
	ctx := WithTenant(context.Background(), "acme")

	if err := db.Batch(ctx, nil).Close(); err == nil {
		t.Fatal("expected error for nil batch")
	}

	b := &pgx.Batch{}
	b.Queue("SELECT 1")
	b.Queue("/* sneaking out */ COMMIT")
	b.Queue("DELETE FROM widgets")
	if err := db.ReadOnlyBatch(ctx, b).Close(); err == nil || !strings.Contains(err.Error(), "transaction-control") {
		t.Fatalf("expected transaction-control error, got %v", err)
	}
}

func TestReferenceRolesSQLSafeDollarQuote(t *testing.T) {
	role := "x$do$; DROP TABLE users; --"
	stmts := ReferenceRolesSQL(Config{TenantRole: role}, "app_user")
	if len(stmts) == 0 {
		t.Fatal("expected statements")
	}
	if !strings.HasPrefix(stmts[0], "DO $do1$") {
		t.Fatalf("expected collision-free $do1$ tag, got prefix %q", stmts[0][:min(20, len(stmts[0]))])
	}
}

func TestManagedTxIsNotTenancyTx(t *testing.T) {
	var raw pgx.Tx
	mtx := pgx.Tx(managedTx{pgxTx: raw})
	if _, ok := mtx.(Tx); ok {
		t.Fatal("managedTx must not type-assert to tenancy.Tx")
	}
	if !errors.Is(mtx.Commit(context.Background()), ErrManagedTx) {
		t.Fatal("managedTx.Commit must return ErrManagedTx")
	}
	if !errors.Is(mtx.Rollback(context.Background()), ErrManagedTx) {
		t.Fatal("managedTx.Rollback must return ErrManagedTx")
	}
}

func TestMiddlewareAndResolverDefensivePanics(t *testing.T) {
	assertPanics := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s did not panic", name)
			}
		}()
		fn()
	}
	assertPanics("New nil Option", func() { New(&fakePool{}, Config{}, nil) })
	assertPanics("Middleware nil resolver", func() { Middleware(nil) })
	assertPanics("Validating nil inner", func() { Validating(nil, func(context.Context, TenantID) error { return nil }) })
	assertPanics("Validating nil fn", func() { Validating(Header("X-Tenant-ID"), nil) })
	assertPanics("Subdomain empty", func() { Subdomain("") })
	assertPanics("Subdomain dots only", func() { Subdomain("...") })

	sub := Subdomain(".example.com.")
	req, _ := http.NewRequest("GET", "http://acme.example.com/", nil)
	if id, err := sub.ResolveTenant(req); err != nil || id != "acme" {
		t.Errorf("Subdomain(.example.com.) resolved (%q, %v), want (\"acme\", nil)", id, err)
	}
}

func TestReportAndFindingErrorNilSafe(t *testing.T) {
	var r *Report
	if r.OK() {
		t.Error("nil Report.OK() should be false")
	}
	var fe FindingError
	if fe.Error() != "" {
		t.Errorf("zero FindingError.Error() = %q, want empty", fe.Error())
	}
}

func TestVerifyCustomOutcomesAndNilRule(t *testing.T) {
	s := &snapshot{
		cfg:   Config{Setting: DefaultSetting, TenantRole: DefaultTenantRole, CentralRole: DefaultCentralRole}.withDefaults(),
		roles: healthyRoles(),
		catalog: &catalogSnapshot{
			all: true,
		},
		custom: []customFinding{
			{Finding: Finding{Check: "c_warn", Outcome: OutcomeWarn, Message: "heads up"}},
			{Finding: Finding{Check: "c_err", Outcome: OutcomeError, Message: "boom"}},
			{Finding: Finding{Check: "c_pass", Outcome: OutcomePass}},
		},
	}
	e := evaluate(s, VerifyOptions{})
	got := map[Check]Outcome{}
	for _, f := range e.list {
		got[f.Check] = f.Outcome
	}
	if got["c_warn"] != OutcomeWarn || got["c_err"] != OutcomeError || got["c_pass"] != OutcomePass {
		t.Fatalf("unexpected custom outcomes: %+v", got)
	}
	var fe FindingError
	if len(e.problems) != 1 || !errors.As(e.problems[0], &fe) || fe.Finding.Check != "c_err" {
		t.Fatalf("expected only c_err in problems (not OutcomeWarn), got %+v", e.problems)
	}
}

func TestReadsSettingCaseInsensitive(t *testing.T) {
	e := &evaluation{s: &snapshot{cfg: Config{Setting: "app.tenant_id"}}}
	if !e.readsSetting(`((tenant_id)::text = current_setting('APP.TENANT_ID'::text, true))`) {
		t.Error("expected case-insensitive match for APP.TENANT_ID")
	}
}

func TestSharedPartitionAndViewInvokerFixes(t *testing.T) {
	// Shared partition must fail CheckSharedWrite when writable.
	parent := &relation{oid: 1, qualified: "public.shared", display: "public.shared", kind: kindPartitioned}
	part := &relation{oid: 2, qualified: "public.shared_p1", display: "public.shared_p1", kind: kindTable, partition: true, parent: 1, writable: true}
	s := &snapshot{
		cfg:   Config{Setting: DefaultSetting, TenantRole: DefaultTenantRole, CentralRole: DefaultCentralRole}.withDefaults(),
		roles: roleSnapshot{login: roleName{name: "app_user"}, switched: [2]switchedRole{{actingRole: actingRole{name: DefaultTenantRole}}, {actingRole: actingRole{name: DefaultCentralRole}}}},
		catalog: &catalogSnapshot{
			all:      true,
			existing: []string{"public"},
			rels:     []*relation{parent, part},
			byOID:    map[uint32]*relation{1: parent, 2: part},
			exempt:   map[uint32]bool{1: true},
		},
	}
	e := evaluate(s, VerifyOptions{})
	found := false
	for _, f := range e.list {
		if f.Check == CheckSharedWrite && f.Object == "public.shared_p1" && f.Outcome == OutcomeFail {
			found = true
		}
	}
	if !found {
		t.Errorf("expected CheckSharedWrite failure on writable shared partition, got %+v", e.list)
	}
}

func TestHooksDoneReportsPanic(t *testing.T) {
	var doneErr error
	var ops []string
	db := New(&fakePool{tx: &fakeTx{ops: &ops}}, Config{}, WithHooks(Hooks{
		Done: func(_ context.Context, _ Scope, err error) {
			doneErr = err
		},
	}))
	func() {
		defer func() { _ = recover() }()
		_ = db.beginWith(context.Background(), pgx.TxOptions{}, Scope{Tenant: "acme", Role: DefaultTenantRole}, func(pgx.Tx) error {
			panic("boom")
		})
	}()
	if !errors.Is(doneErr, errTxPanicked) {
		t.Fatalf("Hooks.Done err = %v, want %v", doneErr, errTxPanicked)
	}
}

func TestViewsLoginOnlyAttribution(t *testing.T) {
	tbl := &relation{oid: 1, qualified: "public.widgets", display: "public.widgets", kind: kindTable}
	view := &relation{oid: 2, qualified: "public.widget_view", display: "public.widget_view", kind: kindView, loginReadable: true}
	for _, server := range []int{140014, 170002} {
		s := &snapshot{
			cfg:   Config{Setting: DefaultSetting, TenantRole: DefaultTenantRole, CentralRole: DefaultCentralRole}.withDefaults(),
			roles: roleSnapshot{server: server, login: roleName{name: "app_user", quoted: "app_user"}, switched: [2]switchedRole{{actingRole: actingRole{name: DefaultTenantRole}}, {actingRole: actingRole{name: DefaultCentralRole}}}},
			catalog: &catalogSnapshot{
				all:      true,
				existing: []string{"public"},
				rels:     []*relation{tbl, view},
				byOID:    map[uint32]*relation{1: tbl, 2: view},
				reaches:  map[uint32][]uint32{2: {1}},
			},
		}
		e := evaluate(s, VerifyOptions{})
		var found []Finding
		for _, f := range e.list {
			if f.Check == CheckViewInvoker && f.Object == "public.widget_view" {
				found = append(found, f)
			}
		}
		if len(found) != 1 || found[0].Role != RoleLogin || found[0].Outcome != OutcomeFail {
			t.Fatalf("server %d: got %+v, want single RoleLogin fail", server, found)
		}
		if server < 150000 && !strings.Contains(found[0].Message, "NOINHERIT") {
			t.Fatalf("PG < 15 login-only view fix hint should mention NOINHERIT, got %q", found[0].Message)
		}
	}
}

func TestRuleLargeObjectsGroupedAndDeduplicated(t *testing.T) {
	var los []largeObjectReach
	for oid := uint32(1); oid <= 8; oid++ {
		los = append(los, largeObjectReach{
			oid:        oid,
			owner:      roleName{name: "tenant_app", quoted: "tenant_app"},
			tenantOwns: true,
			loginOwns:  true,
		})
	}
	s := &snapshot{
		cfg:   Config{}.withDefaults(),
		roles: healthyRoles(),
		catalog: &catalogSnapshot{
			all:          true,
			schemas:      []string{"public"},
			existing:     []string{"public"},
			byOID:        map[uint32]*relation{},
			largeObjects: los,
		},
	}
	e := evaluate(s, VerifyOptions{})
	var lo []Finding
	for _, f := range e.list {
		if f.Check == CheckLargeObjectPrivilege {
			lo = append(lo, f)
		}
	}
	if len(lo) != 1 || lo[0].Outcome != OutcomeFail || !strings.Contains(lo[0].Message, "8 large objects") || !strings.Contains(lo[0].Message, "e.g. oids 1, 2, 3, 4, 5, ...") {
		t.Fatalf("expected 1 grouped finding for 8 large objects, got %+v", lo)
	}

	// Same role for tenant and login emits only one OutcomePass.
	sPass := &snapshot{
		cfg:   Config{TenantRole: "shared_role"}.withDefaults(),
		roles: roleSnapshot{server: 170002, login: roleName{name: "shared_role", quoted: "shared_role"}, switched: [2]switchedRole{{actingRole: actingRole{name: "shared_role"}}, {actingRole: actingRole{name: DefaultCentralRole}}}},
		catalog: &catalogSnapshot{
			all:      true,
			schemas:  []string{"public"},
			existing: []string{"public"},
			byOID:    map[uint32]*relation{},
		},
	}
	ePass := evaluate(sPass, VerifyOptions{})
	passCount := 0
	for _, f := range ePass.list {
		if f.Check == CheckLargeObjectPrivilege && f.Outcome == OutcomePass {
			passCount++
		}
	}
	if passCount != 1 {
		t.Fatalf("expected 1 deduplicated pass when tenantRole == loginRole, got %d", passCount)
	}
}

func TestVerifyAllRejectsTablesWithSchemasOrShared(t *testing.T) {
	db := New(&fakePool{}, Config{})
	if _, err := db.VerifyAllWithReport(context.Background(), VerifyOptions{Tables: []string{"widgets"}, Schemas: []string{"public"}}); err == nil {
		t.Fatal("expected error combining Tables and Schemas")
	}
	if _, err := db.VerifyAllWithReport(context.Background(), VerifyOptions{Tables: []string{"widgets"}, Shared: []string{"tenants"}}); err == nil {
		t.Fatal("expected error combining Tables and Shared")
	}
}

type failingSavepointTx struct {
	fakeTx
	failRollback bool
}

func (t *failingSavepointTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if t.failRollback && strings.HasPrefix(sql, "ROLLBACK TO SAVEPOINT") {
		return pgconn.CommandTag{}, errors.New("connection lost")
	}
	return t.fakeTx.Exec(ctx, sql, args...)
}

func TestRunRulesGuardsEmitAndStopsOnRollbackError(t *testing.T) {
	var leakedEmit func(Finding)
	var ops []string
	secondRan := false
	tx := &failingSavepointTx{fakeTx: fakeTx{ops: &ops}, failRollback: true}
	s := &snapshot{
		cfg:     Config{}.withDefaults(),
		roles:   healthyRoles(),
		catalog: &catalogSnapshot{all: true, byOID: map[uint32]*relation{}},
	}
	s.runRules(context.Background(), tx, []Rule{
		{
			Check: "r1",
			Run: func(_ context.Context, _ *Catalog, _ pgx.Tx, emit func(Finding)) error {
				leakedEmit = emit
				return errors.New("rule boom")
			},
		},
		{
			Check: "r2",
			Run: func(_ context.Context, _ *Catalog, _ pgx.Tx, _ func(Finding)) error {
				secondRan = true
				return nil
			},
		},
	})
	if secondRan {
		t.Fatal("second rule must not run after ROLLBACK TO SAVEPOINT fails")
	}
	before := len(s.custom)
	leakedEmit(Finding{Check: "r1", Outcome: OutcomeFail, Message: "late"})
	if len(s.custom) != before {
		t.Fatal("emit called after Rule.Run returned must be ignored")
	}
	if len(s.custom) != 1 || !strings.Contains(s.custom[0].err.Error(), "rollback to savepoint failed") {
		t.Fatalf("unexpected custom findings: %+v", s.custom)
	}
}
