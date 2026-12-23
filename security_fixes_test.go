package tenancy

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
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
		roles: roleSnapshot{login: roleName{name: "app_user"}, switched: [2]switchedRole{{actingRole: actingRole{name: DefaultTenantRole}}, {actingRole: actingRole{name: DefaultCentralRole}}}},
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
