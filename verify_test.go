package tenancy

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// healthyRows scripts the QueryRow answers Verify receives for one
// correct table that holds rows: the login-role checks, the checks on the
// configured roles, the per-table catalog checks, the row count, and then
// the four dynamic probes. Positions matter: the failure table below fails
// one at a time.
func healthyRows() []rowResult {
	return []rowResult{
		{values: []any{"app_user", false, false, "app_user", 170012}}, // session_user, rolsuper, rolbypassrls, the name as SQL needs it, server_version_num
		{values: []any{true, true, "tenant_app"}},                     // the tenant role: a member, may switch into it, the name as SQL needs it
		{values: []any{true, true, "tenant_admin"}},                   // the central role: the same
		{values: []any{false, false, "tenant_app"}},                   // the tenant role: rolsuper, rolbypassrls, the name as SQL needs it
		{values: []any{false, false, "tenant_admin"}},                 // the central role: the same
		{values: []any{false}},                                        // the central role's privileges do not reach the tenant role
		{values: tableRead("r", "public")},                            // relkind, its schema, row security, forced, the owner, what each role holds
		{values: []any{1}},                                            // policies for the tenant role
		{values: []any{1}},                                            // policies for the central role
		{values: []any{0}},                                            // policies bound to PUBLIC
		{values: []any{1}},                                            // restrictive policies that apply to the login role
		{values: []any{int64(2)}},                                     // total rows
		{values: []any{"acme"}},                                       // a tenant to probe with
		{values: []any{int64(2)}},                                     // rows the central role counts for it
		{values: []any{int64(2)}},                                     // rows the tenant role sees
		{values: []any{int64(0)}},                                     // rows an unknown tenant sees
	}
}

// heldColumns scripts the tail of every read that reaches a relation: the
// owner as the catalog names it and as SQL needs it, then for the tenant,
// the central and the login role whether each can TRUNCATE it and whether
// each holds the privileges of its owner.
func heldColumns(owner string, h roleHolds) []any {
	return []any{owner, owner,
		h.tenant.truncate, h.tenant.owns,
		h.central.truncate, h.central.owns,
		h.login.truncate, h.login.owns}
}

// tableHeld scripts the read of a table of kind in schema with both flags
// set, owned by owner, on which the roles hold h. The schema is the one
// the lookup resolved the name to, which is what scopes the questions
// about the table's policies.
func tableHeld(kind, schema, owner string, h roleHolds) []any {
	return append([]any{kind, schema, true, true}, heldColumns(owner, h)...)
}

// tableRead scripts the read of a table in schema that is protected and
// that the roles hold nothing on.
func tableRead(kind, schema string) []any {
	return tableHeld(kind, schema, "postgres", roleHolds{})
}

// partitionHeld scripts one partition of a partition walk: its name, both
// flags set, and what the roles hold on it.
func partitionHeld(name, owner string, h roleHolds) []any {
	return append([]any{name, true, true}, heldColumns(owner, h)...)
}

// quietTable is healthyRows up to an empty table's row count: the role
// checks, the table's catalog answers, and no probes.
func quietTable() []rowResult {
	rows := healthyRows()[:12]
	rows[11] = rowResult{values: []any{int64(0)}}
	return rows
}

// TestVerifyOnHealthySchema is the control for the script: with every
// answer correct, Verify passes, consumes the whole script (so a query it
// did not expect would fail loudly), and wires the probes to the tenant
// it read and to a fresh unknown tenant.
func TestVerifyOnHealthySchema(t *testing.T) {
	fake := &fakeTx{rows: healthyRows()}
	pool := &fakePool{tx: fake}
	db := New(pool, Config{})

	if err := db.Verify(t.Context(), "widgets"); err != nil {
		t.Fatalf("Verify on a healthy schema: %v", err)
	}
	if len(fake.rows) != 0 {
		t.Fatalf("Verify made %d fewer queries than scripted", len(fake.rows))
	}

	// The roles are read in a transaction that switches into none. Then
	// come three central transactions (the catalog checks, the probe read,
	// the probe count), and one per tenant probe.
	got := scopes(t, pool)
	if len(got) != 6 || got[0] != nil {
		t.Fatalf("Verify ran %d transactions, want 6 with the first scoped to nothing", len(got))
	}
	tenantScope := []any{DefaultTenantRole, DefaultSetting, "acme"}
	if !reflect.DeepEqual(got[4].Arguments, tenantScope) {
		t.Fatalf("the tenant probe scoped to %v, want %v", got[4].Arguments, tenantScope)
	}
	if args := got[5].Arguments; args[2] == "acme" || !strings.HasPrefix(args[2].(string), "tenancy-verify-") {
		t.Fatalf("the unknown-tenant probe scoped to %v, want a fresh sentinel", args)
	}
}

// TestVerifyPropagatesQueryFailures fails each query Verify makes, one
// position at a time, and requires the failure to surface: wrapped (so
// errors.Is reaches the cause) and named, never swallowed into a pass.
func TestVerifyPropagatesQueryFailures(t *testing.T) {
	errBoom := errors.New("boom")
	cases := []struct {
		name string
		fail int // 1-based position, per healthyRows
		want string
	}{
		{"login role lookup", 1, "tenancy: verify: boom"},
		{"tenant role membership", 2, "tenancy: verify: boom"},
		{"central role membership", 3, "tenancy: verify: boom"},
		{"tenant role attributes", 4, "tenancy: verify: boom"},
		{"central role attributes", 5, "tenancy: verify: boom"},
		{"central role reaching the tenant role", 6, "tenancy: verify: boom"},
		{"table lookup", 7, `table "widgets": boom`},
		{"tenant role policies", 8, `table "widgets": boom`},
		{"central role policies", 9, `table "widgets": boom`},
		{"public policies", 10, `table "widgets": boom`},
		{"restrictive policies for the login role", 11, `table "widgets": boom`},
		{"row count", 12, `counting rows in table "widgets": boom`},
		{"probe tenant read", 13, "reading a probe tenant: boom"},
		{"probe tenant count", 14, "counting the probe tenant: boom"},
		{"tenant role probe", 15, "probing as the tenant role: boom"},
		{"unknown tenant probe", 16, "probing as an unknown tenant: boom"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows := healthyRows()
			rows[tc.fail-1] = rowResult{err: errBoom}
			db := New(&fakePool{tx: &fakeTx{rows: rows}}, Config{})

			err := db.Verify(t.Context(), "widgets")
			if !errors.Is(err, errBoom) {
				t.Fatalf("query %d failed: Verify returned %v, want the cause wrapped", tc.fail, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("query %d failed: Verify returned %q, want it to name the failure: %q", tc.fail, err, tc.want)
			}
			if strings.Contains(err.Error(), "tenancy: verify: tenancy:") {
				t.Fatalf("query %d failed: Verify prefixed the failure twice: %q", tc.fail, err)
			}
		})
	}
}

// TestVerifyPropagatesTransactionFailures covers the failures outside
// the queries: a transaction that cannot even begin must still come back
// with its cause reachable and its own context intact — once.
func TestVerifyPropagatesTransactionFailures(t *testing.T) {
	errBoom := errors.New("boom")
	db := New(&fakePool{err: errBoom}, Config{})

	err := db.Verify(t.Context(), "widgets")
	if !errors.Is(err, errBoom) {
		t.Fatalf("Verify with a pool that cannot begin: returned %v, want the cause wrapped", err)
	}
	if !strings.Contains(err.Error(), "begin transaction") {
		t.Fatalf("Verify returned %q, want it to keep the begin failure's context", err)
	}
	if strings.Contains(err.Error(), "tenancy: verify: tenancy:") {
		t.Fatalf("Verify prefixed the begin failure twice: %q", err)
	}
}

// onServer is quietTable on a server that reports version in
// server_version_num.
func onServer(version int) []rowResult {
	rows := quietTable()
	rows[0] = rowResult{values: []any{"app_user", false, false, "app_user", version}}
	return rows
}

// TestVerifyMembershipFollowsServerVersion: pg_has_role accepts 'SET' from
// PostgreSQL 16 and rejects the string before it, so the privilege asked
// for the right to switch into a role follows server_version_num. It is
// bound, as everything else is: the SQL reads alike on every version, and
// the argument says which privilege was asked for. Each configured role is
// asked alike, and membership is asked on every version.
func TestVerifyMembershipFollowsServerVersion(t *testing.T) {
	for _, tc := range []struct {
		name      string
		version   int
		privilege string // what the right to switch into a role is asked as
		below     bool   // the server is below the floor, which Verify reports as well
	}{
		{"PostgreSQL 15", 150020, "MEMBER", false},
		{"the last number before 16", 159999, "MEMBER", false},
		{"PostgreSQL 16.0", 160000, "SET", true},
		{"PostgreSQL 17", 170012, "SET", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeTx{rows: onServer(tc.version)}
			db := New(&fakePool{tx: fake}, Config{})

			err := db.Verify(t.Context(), "widgets")
			switch {
			case tc.below:
				// The first release of 16 asks for SET and is still below
				// the floor. Both are true of it, and only the floor is a
				// problem: a clean schema reports that alone.
				if err == nil || !strings.Contains(err.Error(), "older than 16.5, the release that fixed CVE-2024-10976") {
					t.Fatalf("Verify on PostgreSQL 16.0: got %v, want the server reported as below the floor", err)
				}
				if got := strings.Count(err.Error(), "tenancy: verify: "); got != 1 {
					t.Fatalf("Verify on PostgreSQL 16.0 reported %d findings, want the floor alone: %v", got, err)
				}
			case err != nil:
				t.Fatalf("Verify on a healthy schema: %v", err)
			}
			// The login lookup, then one read per configured role, then
			// the nine that follow them for an empty table.
			if len(fake.rowSQL) != 12 {
				t.Fatalf("Verify made %d row reads, want 12", len(fake.rowSQL))
			}
			for i, role := range []string{DefaultTenantRole, DefaultCentralRole} {
				// Membership is asked for its own sake, in the SQL.
				if sql := fake.rowSQL[1+i]; !strings.Contains(sql, `'MEMBER'`) || strings.Contains(sql, `'SET'`) {
					t.Fatalf("the membership of %q was read as %q, want the right to switch bound rather than written into the SQL", role, sql)
				}
				if want := []any{role, tc.privilege}; !reflect.DeepEqual(fake.rowArgs[1+i], want) {
					t.Fatalf("the right to switch into %q was asked for as %v, want %v", role, fake.rowArgs[1+i], want)
				}
			}
			if len(fake.rows) != 0 {
				t.Fatalf("Verify left %d answers unread", len(fake.rows))
			}
		})
	}
}

// TestVerifyRejectsAServerBelowTheFloor: before the fixes for
// CVE-2024-10976 a plan cached under one role could keep that role's policies
// when it ran under another, and this package switches roles in every
// transaction. Verify reports a server older than the fixed release of its
// branch, PostgreSQL 11 and older included, once — and the run goes on,
// so the rest is reported in the same error. Both sides of every boundary
// are injected as server_version_num.
func TestVerifyRejectsAServerBelowTheFloor(t *testing.T) {
	// How each finding says why it matters, and the upgrade it names.
	const why = `: on it a query planned under one role and reused under another can keep the first role's policies; this package switches roles in every transaction on connections that cache plans, so a tenant transaction can run under the central policies and read every row (upgrade to `
	for _, tc := range []struct {
		name    string
		version int
		want    string // the finding, when the server is below the floor
	}{
		{"PostgreSQL 9.6.24", 90624, `the server is PostgreSQL 9.6.24, and no release of its major version fixes CVE-2024-10976` + why + `12.21 or newer, the oldest release that has the fix)`},
		{"PostgreSQL 11.22", 110022, `the server is PostgreSQL 11.22, and no release of its major version fixes CVE-2024-10976` + why + `12.21 or newer, the oldest release that has the fix)`},
		{"PostgreSQL 12.20", 120020, `the server is PostgreSQL 12.20, older than 12.21, the release that fixed CVE-2024-10976` + why + `12.21 or newer)`},
		{"PostgreSQL 12.21", 120021, ""},
		{"PostgreSQL 13.16", 130016, `the server is PostgreSQL 13.16, older than 13.17, the release that fixed CVE-2024-10976` + why + `13.17 or newer)`},
		{"PostgreSQL 13.17", 130017, ""},
		{"PostgreSQL 14.13", 140013, `the server is PostgreSQL 14.13, older than 14.14, the release that fixed CVE-2024-10976` + why + `14.14 or newer)`},
		{"PostgreSQL 14.14", 140014, ""},
		{"PostgreSQL 15.8", 150008, `the server is PostgreSQL 15.8, older than 15.9, the release that fixed CVE-2024-10976` + why + `15.9 or newer)`},
		{"PostgreSQL 15.9", 150009, ""},
		{"PostgreSQL 16.4", 160004, `the server is PostgreSQL 16.4, older than 16.5, the release that fixed CVE-2024-10976` + why + `16.5 or newer)`},
		{"PostgreSQL 16.5", 160005, ""},
		{"PostgreSQL 17.0", 170000, `the server is PostgreSQL 17.0, older than 17.1, the release that fixed CVE-2024-10976` + why + `17.1 or newer)`},
		{"PostgreSQL 17.1", 170001, ""},
		{"PostgreSQL 18.0", 180000, ""},
		{"PostgreSQL 19.0", 190000, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A fault on the table rides along: a server below the floor
			// must not end the run before the tables are read.
			const tableFault = `table "widgets" has no restrictive policy for the login role "app_user"`
			rows := onServer(tc.version)
			rows[10] = rowResult{values: []any{0}}
			fake := &fakeTx{rows: rows}
			db := New(&fakePool{tx: fake}, Config{})

			err := db.Verify(t.Context(), "widgets")
			if err == nil || !strings.Contains(err.Error(), tableFault) {
				t.Fatalf("Verify returned %v, want the table's fault reported whatever the server version", err)
			}
			switch got := strings.Count(err.Error(), "CVE-2024-10976"); {
			case tc.want == "" && got != 0:
				t.Fatalf("Verify reported a server above the floor %d times: %v", got, err)
			case tc.want != "" && got != 1:
				t.Fatalf("Verify reported the server below the floor %d times, want once: %v", got, err)
			}
			// The finding is whole and stands on its own: nothing runs on
			// after it on the same line.
			if tc.want != "" && !strings.Contains(err.Error(), "tenancy: verify: "+tc.want+"\n") {
				t.Fatalf("Verify returned %q, want it to carry the whole finding: %q", err, tc.want)
			}
			// The whole script was read: the run went on to the table.
			if len(fake.rows) != 0 {
				t.Fatalf("Verify left %d answers unread", len(fake.rows))
			}
		})
	}
}

// TestVerifyAsksAboutThePoliciesOfTheResolvedSchema: a plain name is
// looked up as given, and the schema the lookup resolves it to is what
// scopes every question about the table's policies. The table read here
// answers a schema the name never carried.
func TestVerifyAsksAboutThePoliciesOfTheResolvedSchema(t *testing.T) {
	rows := quietTable()
	rows[6] = rowResult{values: tableHeld("r", "billing", "postgres", roleHolds{})}
	fake := &fakeTx{rows: rows}
	db := New(&fakePool{tx: fake}, Config{})

	if err := db.Verify(t.Context(), "widgets"); err != nil {
		t.Fatalf("Verify on a healthy schema: %v", err)
	}
	// The lookup is given the name as Verify was, with the two configured
	// roles, then each question about the policies names the table and the
	// schema the lookup resolved it to: the two configured roles, PUBLIC,
	// and the restrictive policies for the login role.
	want := [][]any{
		{"widgets", DefaultTenantRole, DefaultCentralRole},
		{"widgets", DefaultTenantRole, "billing"},
		{"widgets", DefaultCentralRole, "billing"},
		{"widgets", "billing"},
		{"widgets", "billing"},
	}
	for i, want := range want {
		if got := fake.rowArgs[6+i]; !reflect.DeepEqual(got, want) {
			t.Fatalf("read %d asked for %v, want %v", 7+i, got, want)
		}
	}
	if len(fake.rows) != 0 {
		t.Fatalf("Verify left %d answers unread", len(fake.rows))
	}
}

// TestVerifyReportsRolesAndPrivileges: each fault in the roles, and each
// thing a role may hold on the table, is reported on its own with what
// ends it — on an empty table, where the probes have nothing to measure.
func TestVerifyReportsRolesAndPrivileges(t *testing.T) {
	const switched = ", which bypasses every row-level security policy in each transaction that switches into it (ALTER ROLE "
	const truncates = `, which no row-level security policy filters: one statement empties it of every tenant's rows (REVOKE TRUNCATE ON widgets FROM `
	for _, tc := range []struct {
		name   string
		cfg    Config
		breaks func(rows []rowResult)
		want   []string
		absent []string // text the report must not carry
		once   bool     // the first wanted text must appear exactly once
		unread int      // answers left unread: a login that cannot switch into the central role ends the run at the roles
	}{
		{
			name:   "the tenant role is a superuser",
			cfg:    Config{},
			breaks: func(r []rowResult) { r[3] = rowResult{values: []any{true, false, "tenant_app"}} },
			want:   []string{`role "tenant_app" is a superuser` + switched + `tenant_app NOSUPERUSER)`},
		},
		{
			name:   "the tenant role has BYPASSRLS",
			cfg:    Config{},
			breaks: func(r []rowResult) { r[3] = rowResult{values: []any{false, true, "tenant_app"}} },
			want:   []string{`role "tenant_app" has BYPASSRLS` + switched + `tenant_app NOBYPASSRLS)`},
		},
		{
			name:   "the central role is a superuser",
			cfg:    Config{},
			breaks: func(r []rowResult) { r[4] = rowResult{values: []any{true, false, `"tenant_admin"`}} },
			want:   []string{`role "tenant_admin" is a superuser` + switched + `"tenant_admin" NOSUPERUSER)`},
		},
		{
			name:   "the central role has BYPASSRLS",
			cfg:    Config{},
			breaks: func(r []rowResult) { r[4] = rowResult{values: []any{false, true, "tenant_admin"}} },
			want:   []string{`role "tenant_admin" has BYPASSRLS` + switched + `tenant_admin NOBYPASSRLS)`},
		},
		{
			name: "a superuser login is not reported against the table",
			cfg:  Config{},
			breaks: func(r []rowResult) {
				r[0] = rowResult{values: []any{"app_user", true, false, "app_user", 170012}}
				r[6] = rowResult{values: tableHeld("r", "public", "postgres", roleHolds{
					tenant: holds{truncate: true},
					login:  holds{truncate: true, owns: true},
				})}
			},
			want: []string{
				`role "app_user" is a superuser, which bypasses every row-level security policy; connect as a non-superuser role`,
				`role "tenant_app" can TRUNCATE widgets` + truncates + `tenant_app)`,
			},
			// A superuser holds everything by definition. Said per
			// table, it would only suggest a revoke that does not exist.
			absent: []string{`"app_user" can TRUNCATE`, `"app_user" holds`},
		},
		{
			name: "a superuser tenant role is not reported against the table",
			cfg:  Config{},
			breaks: func(r []rowResult) {
				r[3] = rowResult{values: []any{true, false, "tenant_app"}}
				r[6] = rowResult{values: tableHeld("r", "public", "tenant_app", roleHolds{
					tenant:  holds{truncate: true, owns: true},
					central: holds{truncate: true},
				})}
			},
			want:   []string{`role "tenant_app" is a superuser` + switched + `tenant_app NOSUPERUSER)`, `role "tenant_admin" can TRUNCATE widgets`},
			absent: []string{`"tenant_app" can TRUNCATE`, `"tenant_app" owns`},
		},
		{
			name:   "the central role reaches the tenant role",
			cfg:    Config{},
			breaks: func(r []rowResult) { r[5] = rowResult{values: []any{true}} },
			want:   []string{`the central role "tenant_admin" reaches the tenant role "tenant_app", so the central policies apply inside every tenant transaction and a tenant reads every row (REVOKE tenant_admin FROM tenant_app)`},
		},
		{
			name:   "one role serves as both",
			cfg:    Config{TenantRole: "shared", CentralRole: "shared"},
			breaks: func(r []rowResult) { r[5] = rowResult{values: []any{true}} },
			want:   []string{`the tenant role and the central role are both "shared", so the central policies apply inside every tenant transaction and a tenant reads every row (configure a distinct role for each)`},
			// There is no membership to revoke, so none is suggested.
			absent: []string{"REVOKE"},
		},
		{
			name:   "the tenant role is not granted",
			cfg:    Config{},
			breaks: func(r []rowResult) { r[1] = rowResult{values: []any{false, false, "tenant_app"}} },
			want:   []string{`role "tenant_app" is not granted to "app_user"; SET ROLE will fail at runtime`},
			absent: []string{"SET option"},
		},
		{
			name:   "the central role is not granted",
			cfg:    Config{},
			breaks: func(r []rowResult) { r[2] = rowResult{values: []any{false, false, "tenant_admin"}} },
			want:   []string{`role "tenant_admin" is not granted to "app_user"; SET ROLE will fail at runtime`},
			absent: []string{"SET option"},
			unread: 6, // the run ends at the roles
		},
		{
			name:   "the tenant role is granted without the SET option",
			cfg:    Config{},
			breaks: func(r []rowResult) { r[1] = rowResult{values: []any{true, false, "tenant_app"}} },
			want:   []string{`role "tenant_app" is granted to "app_user" without the SET option; SET ROLE will fail at runtime (GRANT tenant_app TO app_user WITH SET TRUE)`},
			// The membership is there.
			absent: []string{"is not granted to"},
		},
		{
			name:   "the central role is granted without the SET option",
			cfg:    Config{},
			breaks: func(r []rowResult) { r[2] = rowResult{values: []any{true, false, `"tenant_admin"`}} },
			want:   []string{`role "tenant_admin" is granted to "app_user" without the SET option; SET ROLE will fail at runtime (GRANT "tenant_admin" TO app_user WITH SET TRUE)`},
			absent: []string{"is not granted to"},
			unread: 6, // the run ends at the roles
		},
		{
			name: "a grant without SET to a login role whose name needs quoting",
			cfg:  Config{},
			breaks: func(r []rowResult) {
				r[0] = rowResult{values: []any{"Mixed.Case", false, false, `"Mixed.Case"`, 170012}}
				r[1] = rowResult{values: []any{true, false, `"tenant_app"`}}
			},
			want: []string{`role "tenant_app" is granted to "Mixed.Case" without the SET option; SET ROLE will fail at runtime (GRANT "tenant_app" TO "Mixed.Case" WITH SET TRUE)`},
		},
		{
			name: "each role is judged on its own",
			// The tenant role is granted without the SET option and the
			// central role is not granted: two findings, each the one
			// for its case.
			cfg: Config{},
			breaks: func(r []rowResult) {
				r[1] = rowResult{values: []any{true, false, "tenant_app"}}
				r[2] = rowResult{values: []any{false, false, "tenant_admin"}}
			},
			want: []string{`role "tenant_app" is granted to "app_user" without the SET option`, `role "tenant_admin" is not granted to "app_user"`},
			// The run ends at the roles, after both were judged.
			unread: 6,
		},
		{
			name: "the tenant role can TRUNCATE the table",
			cfg:  Config{},
			breaks: func(r []rowResult) {
				r[6] = rowResult{values: tableHeld("r", "public", "postgres", roleHolds{tenant: holds{truncate: true}})}
			},
			want: []string{`role "tenant_app" can TRUNCATE widgets` + truncates + `tenant_app)`},
		},
		{
			name: "the central role can TRUNCATE the table",
			cfg:  Config{},
			breaks: func(r []rowResult) {
				r[6] = rowResult{values: tableHeld("r", "public", "postgres", roleHolds{central: holds{truncate: true}})}
			},
			want: []string{`role "tenant_admin" can TRUNCATE widgets` + truncates + `tenant_admin)`},
		},
		{
			name: "the login role can TRUNCATE the table",
			cfg:  Config{},
			breaks: func(r []rowResult) {
				r[6] = rowResult{values: tableHeld("r", "public", "postgres", roleHolds{login: holds{truncate: true}})}
			},
			want: []string{`role "app_user" can TRUNCATE widgets` + truncates + `app_user)`},
		},
		{
			name: "the tenant role owns the table",
			cfg:  Config{},
			breaks: func(r []rowResult) {
				r[6] = rowResult{values: tableHeld("r", "public", "tenant_app", roleHolds{tenant: holds{truncate: true, owns: true}})}
			},
			want: []string{`role "tenant_app" owns widgets, and an owner can switch its protection off (ALTER TABLE widgets OWNER TO a role that runs no request code)`},
		},
		{
			name: "the login role holds the privileges of the owner",
			cfg:  Config{},
			breaks: func(r []rowResult) {
				r[6] = rowResult{values: tableHeld("r", "public", "migrator", roleHolds{login: holds{truncate: true, owns: true}})}
			},
			want: []string{`role "app_user" holds the privileges of the owner of widgets, "migrator", and an owner can switch its protection off (REVOKE migrator FROM app_user)`},
		},
		{
			name:   "no restrictive policy for the login role",
			cfg:    Config{},
			breaks: func(r []rowResult) { r[10] = rowResult{values: []any{0}} },
			want:   []string{`table "widgets" has no restrictive policy for the login role "app_user": a query that skips the role switch matches the permissive policies through membership and reads every row (CREATE POLICY bare_login_deny ON widgets AS RESTRICTIVE TO app_user USING (false))`},
		},
		{
			name: "a login role whose name needs quoting",
			cfg:  Config{},
			breaks: func(r []rowResult) {
				r[0] = rowResult{values: []any{"Mixed.Case", false, false, `"Mixed.Case"`, 170012}}
				r[10] = rowResult{values: []any{0}}
			},
			want: []string{`(CREATE POLICY bare_login_deny ON widgets AS RESTRICTIVE TO "Mixed.Case" USING (false))`},
		},
		{
			name: "one name for all three roles",
			// The role is the login, the tenant role and the central
			// role at once: each fault is reported once, not three
			// times.
			cfg: Config{TenantRole: "app_user", CentralRole: "app_user"},
			breaks: func(r []rowResult) {
				r[3] = rowResult{values: []any{false, false, "app_user"}}
				r[4] = rowResult{values: []any{false, false, "app_user"}}
				r[5] = rowResult{values: []any{true}}
				r[6] = rowResult{values: tableHeld("r", "public", "app_user", roleHolds{
					tenant:  holds{truncate: true, owns: true},
					central: holds{truncate: true, owns: true},
					login:   holds{truncate: true, owns: true},
				})}
			},
			want: []string{`role "app_user" can TRUNCATE widgets` + truncates + `app_user)`, `role "app_user" owns widgets`},
			once: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := quietTable()
			tc.breaks(rows)
			fake := &fakeTx{rows: rows}
			db := New(&fakePool{tx: fake}, tc.cfg)

			err := db.Verify(t.Context(), "widgets")
			if err == nil {
				t.Fatal("Verify passed")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("Verify returned %q, want it to contain: %q", err, want)
				}
			}
			for _, absent := range tc.absent {
				if strings.Contains(err.Error(), absent) {
					t.Fatalf("Verify returned %q, which carries %q", err, absent)
				}
			}
			if got := strings.Count(err.Error(), tc.want[0]); tc.once && got != 1 {
				t.Fatalf("%q appears %d times in %q, want once", tc.want[0], got, err)
			}
			// The whole script was read: the fault was reported, not run
			// into — unless the login cannot switch into the central role,
			// when the run ends at the roles and the table is never read.
			if got := len(fake.rows); got != tc.unread || len(fake.queries) != 0 {
				t.Fatalf("Verify left %d answers unread, want %d", got, tc.unread)
			}
		})
	}
}

// TestVerifyCountsRowsInsideASavepoint: the row count is the one read of
// the catalog checks that touches a table, and the central role may hold
// no SELECT on it. Each count opens a savepoint, and a failed one rolls
// back to it, so that it costs its own finding and nothing else. A count
// that succeeds releases nothing: the commit does.
func TestVerifyCountsRowsInsideASavepoint(t *testing.T) {
	// A healthy table: the savepoint, and nothing else.
	fake := &fakeTx{rows: healthyRows()}
	if err := New(&fakePool{tx: fake}, Config{}).Verify(t.Context(), "widgets"); err != nil {
		t.Fatalf("Verify on a healthy schema: %v", err)
	}
	if got := strings.Join(fake.execSQL, "; "); got != "SAVEPOINT "+countSavepoint {
		t.Fatalf("Verify asked the transaction to run %q, want the savepoint alone", got)
	}

	// The faulty run: events counts, countless fails and rolls back, and
	// nocolumn counts after it. The two tables that are no tables never
	// reach a count.
	fake, tables := faultyVerify()
	err := New(&fakePool{tx: fake}, Config{}).Verify(t.Context(), tables...)
	if err == nil || err.Error() != verifyErrorText {
		t.Fatalf("Verify returned %q, want the golden text", err)
	}
	want := strings.Join([]string{
		"SAVEPOINT " + countSavepoint,
		"SAVEPOINT " + countSavepoint,
		"ROLLBACK TO SAVEPOINT " + countSavepoint,
		"SAVEPOINT " + countSavepoint,
	}, "; ")
	if got := strings.Join(fake.execSQL, "; "); got != want {
		t.Fatalf("Verify asked the transaction to run %q, want %q", got, want)
	}
}

// TestVerifyStopsWhenASavepointFails: a savepoint that cannot be set, or
// rolled back to, leaves a transaction that cannot go on. The run ends
// there with the cause, as it does for any read that fails, and returns
// no report.
func TestVerifyStopsWhenASavepointFails(t *testing.T) {
	errRollback := errors.New("rollback failed")
	for _, tc := range []struct {
		name   string
		breaks func(rows []rowResult, execs *[]error)
		want   string // text the error carries
		cause  error  // reachable through it
		unread int    // answers the run left, of the sixteen healthyRows scripts
	}{
		{
			name:   "the savepoint cannot be set",
			breaks: func(_ []rowResult, execs *[]error) { *execs = []error{errBoom} },
			want:   `table "widgets": boom`,
			cause:  errBoom,
			unread: 5, // the count and the four probes
		},
		{
			name: "the count fails and the rollback fails",
			breaks: func(rows []rowResult, execs *[]error) {
				rows[11] = rowResult{err: errBoom}
				*execs = []error{nil, errRollback}
			},
			want:   `table "widgets": the count failed (boom) and the rollback to its savepoint failed: rollback failed`,
			cause:  errRollback,
			unread: 4, // the probes
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := healthyRows()
			fake := &fakeTx{rows: rows}
			tc.breaks(fake.rows, &fake.execs)
			db := New(&fakePool{tx: fake}, Config{})

			report, err := db.VerifyWithReport(t.Context(), "widgets")
			if err == nil || !strings.Contains(err.Error(), tc.want) || !errors.Is(err, tc.cause) {
				t.Fatalf("Verify returned %v, want it to carry %q and its cause", err, tc.want)
			}
			if report != nil {
				t.Fatalf("Verify returned a report of %d findings from a run that stopped", len(report.Findings))
			}
			if got := len(fake.rows); got != tc.unread {
				t.Fatalf("%d answers left unread, want %d: nothing ran after the failure", got, tc.unread)
			}
		})
	}
}

// TestVerifyChecksPrivilegesOnPartitions: each partition is asked, on its
// own, what the roles hold on it. A grant on one and the ownership of
// another are reported against the partitions, with what ends them.
func TestVerifyChecksPrivilegesOnPartitions(t *testing.T) {
	rows := append(healthyRows()[:6:6], rowResult{values: tableRead("p", "public")})
	rows = append(rows, healthyRows()[7:12]...)
	rows[11] = rowResult{values: []any{int64(0)}}
	fake := &fakeTx{rows: rows, queries: []queryResult{{rows: [][]any{
		partitionHeld("public.events_a", "postgres", roleHolds{tenant: holds{truncate: true}}),
		partitionHeld("public.events_b", "app_user", roleHolds{login: holds{owns: true}}),
	}}}}
	db := New(&fakePool{tx: fake}, Config{})

	err := db.Verify(t.Context(), "events")
	for _, want := range []string{
		`role "tenant_app" can TRUNCATE public.events_a, which no row-level security policy filters: one statement empties it of every tenant's rows (REVOKE TRUNCATE ON public.events_a FROM tenant_app)`,
		`role "app_user" owns public.events_b, and an owner can switch its protection off (ALTER TABLE public.events_b OWNER TO a role that runs no request code)`,
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("Verify must report %q, got %v", want, err)
		}
	}
	// The walk asked for the table as it was named, then the two
	// configured roles, so that each partition can be asked about them.
	if calls := fake.queryCalls; len(calls) != 1 || !reflect.DeepEqual(calls[0].args, []any{"events", DefaultTenantRole, DefaultCentralRole}) {
		t.Fatalf("the partition walk asked for %v, want the table as it was named, then the two configured roles", calls)
	}
	if len(fake.rows) != 0 || len(fake.queries) != 0 {
		t.Fatalf("Verify left answers unused: %d rows, %d queries", len(fake.rows), len(fake.queries))
	}
}
