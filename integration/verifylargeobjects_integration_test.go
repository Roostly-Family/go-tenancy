package tenancy_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Roostly-Family/go-tenancy"
)

// These tests run the large-object check of VerifyAll against a real
// catalog: each way the tenant role or the login role can reach a large
// object is confirmed as an exposure first, then reported, then ended by
// the statement the finding names. On the reference schema no role
// reaches a large object, so VerifyAll passes before each fault.

// createLargeObject makes an empty large object as the superuser, which
// owns it, and removes it when the test ends.
func createLargeObject(t *testing.T) uint32 {
	t.Helper()
	var oid uint32
	if err := superPool.QueryRow(t.Context(), `SELECT lo_create(0)`).Scan(&oid); err != nil {
		t.Fatalf("creating a large object as the superuser: %v", err)
	}
	t.Cleanup(func() { _, _ = superPool.Exec(context.Background(), `SELECT lo_unlink($1)`, oid) })
	return oid
}

// requireRefused fails unless err is the server's refusal with SQLSTATE
// code.
func requireRefused(t *testing.T, err error, code, what string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != code {
		t.Fatalf("%s: got %v, want the refusal with SQLSTATE %s", what, err, code)
	}
}

// largeObjectFaults returns the findings of the check that are not
// passes.
func largeObjectFaults(t *testing.T, report *tenancy.Report) []tenancy.Finding {
	t.Helper()
	var faults []tenancy.Finding
	for _, f := range report.Findings {
		if f.Check == tenancy.CheckLargeObjectPrivilege && f.Outcome != tenancy.OutcomePass {
			faults = append(faults, f)
		}
	}
	return faults
}

// TestVerifyAllReportsALargeObjectATenantTransactionWrote: a tenant
// transaction that stores a tenant's bytes in a large object has handed
// them to every tenant, and nothing refused it. VerifyAll reads the
// catalog, finds the tenant role owning the object and names the change
// of hands. Once the object changes hands the next tenant is refused, and
// VerifyAll passes with both roles recorded as reaching nothing.
func TestVerifyAllReportsALargeObjectATenantTransactionWrote(t *testing.T) {
	requireDB(t)
	sweepLargeObjects(t)
	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
	opts := tenancy.VerifyOptions{}

	if err := db.VerifyAll(t.Context(), opts); err != nil {
		t.Fatalf("VerifyAll on the reference schema before the fault: %v", err)
	}

	// The fault: a tenant's bytes, stored through the transaction's
	// large-object API, and committed.
	const data = "tenant a's bytes"
	number := writeLargeObject(t, db, a, data)
	oid := largeObjectText(number)
	// The exposure: tenant b reads them.
	if got, err := largeObjectAs(t, db, b, number); err != nil || got != data {
		t.Fatalf("tenant b reads %q from tenant a's large object (err %v), want %q and no error: the exposure this check is for", got, err, data)
	}

	// The finding, with the statement that ends it, and nothing else.
	finding := `tenancy: verify: role "tenant_app" owns large object ` + oid + `: no row-level security policy filters a large object, so every tenant's transaction reads and rewrites it, whoever wrote it (ALTER LARGE OBJECT ` + oid + ` OWNER TO a role that runs no request code)`
	if err := db.VerifyAll(t.Context(), opts); err == nil || err.Error() != finding {
		t.Fatalf("VerifyAll with a large object the tenant role owns must report it alone, with its fix, got %v", err)
	}
	report, err := db.VerifyAllWithReport(t.Context(), opts)
	if report == nil || err == nil || err.Error() != finding {
		t.Fatalf("VerifyAllWithReport must return the finding beside a report, got %v", err)
	}
	want := []tenancy.Finding{{Check: tenancy.CheckLargeObjectPrivilege, Object: oid, Role: tenancy.RoleTenant, Outcome: tenancy.OutcomeFail, Message: finding}}
	if got := largeObjectFaults(t, report); len(got) != 1 || got[0] != want[0] {
		t.Fatalf("the report holds %+v for the check, want %+v", got, want)
	}
	// The hardened NOINHERIT login does not inherit tenant_app's ownership,
	// so it records a pass on RoleLogin.
	for _, f := range report.Findings {
		if f.Check == tenancy.CheckLargeObjectPrivilege && f.Role == tenancy.RoleLogin && f.Outcome != tenancy.OutcomePass {
			t.Fatalf("the NOINHERIT login is recorded on the large object as %+v, want pass", f)
		}
	}

	// The fix clears it: the object changes hands, and tenant b is
	// refused what it read a moment ago.
	execSchema(t, nil, []string{`ALTER LARGE OBJECT ` + oid + ` OWNER TO postgres`})
	_, err = largeObjectAs(t, db, b, number)
	requireRefused(t, err, "42501", "tenant b reading the large object after it changed hands")
	if err := db.VerifyAll(t.Context(), opts); err != nil {
		t.Fatalf("VerifyAll after the fix: %v", err)
	}
	report, err = db.VerifyAllWithReport(t.Context(), opts)
	if err != nil {
		t.Fatalf("VerifyAll after the fix: %v", err)
	}
	for _, want := range []tenancy.Finding{
		{Check: tenancy.CheckLargeObjectPrivilege, Role: tenancy.RoleTenant, Outcome: tenancy.OutcomePass},
		{Check: tenancy.CheckLargeObjectPrivilege, Role: tenancy.RoleLogin, Outcome: tenancy.OutcomePass},
	} {
		found := false
		for _, f := range report.Findings {
			found = found || f == want
		}
		if !found {
			t.Fatalf("the report does not record %+v after the fix", want)
		}
	}
}

// TestVerifyAllReportsEachWayARoleReachesALargeObject: ownership is the
// way a tenant transaction creates; a grant is the way an operator does.
// A large object nobody else can read becomes an exposure by each grant
// or change of hands, VerifyAll names the statement that undoes it, and
// the server refuses what it allowed once that runs.
func TestVerifyAllReportsEachWayARoleReachesALargeObject(t *testing.T) {
	requireDB(t)
	b := uniqueTenant(t, "b")

	for _, tc := range []struct {
		name string
		seed func(oid string) string
		// What is an exposure once the fault is seeded.
		tenantReads, bareReads bool
		role                   tenancy.Role // of the finding; "" when PUBLIC is the grantee
		line                   func(oid string) string
		fix                    func(oid string) string
	}{
		{
			name:        "it is granted to the tenant role",
			seed:        func(oid string) string { return `GRANT SELECT ON LARGE OBJECT ` + oid + ` TO tenant_app` },
			tenantReads: true, bareReads: false,
			role: tenancy.RoleTenant,
			line: func(oid string) string {
				return `tenancy: verify: large object ` + oid + ` is granted to role "tenant_app": no row-level security policy filters a large object, so every tenant's transaction reads and rewrites it, whoever wrote it (REVOKE SELECT, UPDATE ON LARGE OBJECT ` + oid + ` FROM tenant_app)`
			},
			fix: func(oid string) string { return `REVOKE SELECT, UPDATE ON LARGE OBJECT ` + oid + ` FROM tenant_app` },
		},
		{
			name:        "it is granted to PUBLIC",
			seed:        func(oid string) string { return `GRANT SELECT ON LARGE OBJECT ` + oid + ` TO PUBLIC` },
			tenantReads: true, bareReads: true,
			line: func(oid string) string {
				return `tenancy: verify: large object ` + oid + ` is granted to PUBLIC: no row-level security policy filters a large object, so every tenant's transaction and any connection outside db.Tx read and rewrite it (REVOKE SELECT, UPDATE ON LARGE OBJECT ` + oid + ` FROM PUBLIC)`
			},
			fix: func(oid string) string { return `REVOKE SELECT, UPDATE ON LARGE OBJECT ` + oid + ` FROM PUBLIC` },
		},
		{
			name: "the login role owns it",
			// Handed to the login role, as an object written on a bare
			// connection would be: lo_create gives it to the role that is
			// current.
			seed:        func(oid string) string { return `ALTER LARGE OBJECT ` + oid + ` OWNER TO tenancytest_login` },
			tenantReads: false, bareReads: true,
			role: tenancy.RoleLogin,
			line: func(oid string) string {
				return `tenancy: verify: role "tenancytest_login" owns large object ` + oid + `: no row-level security policy filters a large object, so any connection outside db.Tx reads and rewrites it (ALTER LARGE OBJECT ` + oid + ` OWNER TO a role that runs no request code)`
			},
			fix: func(oid string) string { return `ALTER LARGE OBJECT ` + oid + ` OWNER TO postgres` },
		},
		{
			name:        "the central role owns it",
			seed:        func(oid string) string { return `ALTER LARGE OBJECT ` + oid + ` OWNER TO tenant_admin` },
			tenantReads: false, bareReads: false,
			role: "",
			line: nil,
			fix:  func(oid string) string { return `ALTER LARGE OBJECT ` + oid + ` OWNER TO postgres` },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sweepLargeObjects(t)
			opts := tenancy.VerifyOptions{}
			number := createLargeObject(t)
			oid := largeObjectText(number)

			// Owned by the superuser with no grant, the object is out of
			// reach, and VerifyAll says so.
			_, err := largeObjectAs(t, db, b, number)
			requireRefused(t, err, "42501", "a tenant transaction reading a large object the superuser owns")
			_, err = largeObjectBare(t, number)
			requireRefused(t, err, "42501", "the bare login reading a large object the superuser owns")
			if err := db.VerifyAll(t.Context(), opts); err != nil {
				t.Fatalf("VerifyAll before the fault: %v", err)
			}

			execSchema(t, nil, []string{tc.seed(oid)})
			// The exposure, as the server now decides it.
			_, err = largeObjectAs(t, db, b, number)
			if tc.tenantReads && err != nil {
				t.Fatalf("a tenant transaction cannot read the large object after the fault: %v", err)
			}
			if !tc.tenantReads {
				requireRefused(t, err, "42501", "a tenant transaction reading the large object")
			}
			_, err = largeObjectBare(t, number)
			if tc.bareReads && err != nil {
				t.Fatalf("the bare login cannot read the large object after the fault: %v", err)
			}
			if !tc.bareReads {
				requireRefused(t, err, "42501", "the bare login reading the large object")
			}

			// The finding, with the statement that ends it, and nothing else.
			// When line is nil (central role on a NOINHERIT login), VerifyAll
			// must stay clean.
			if tc.line == nil {
				if err := db.VerifyAll(t.Context(), opts); err != nil {
					t.Fatalf("VerifyAll must stay clean for NOINHERIT login: %v", err)
				}
				return
			}
			finding := tc.line(oid)
			if err := db.VerifyAll(t.Context(), opts); err == nil || err.Error() != finding {
				t.Fatalf("VerifyAll must report the large object alone, with its fix, got %v", err)
			}
			report, err := db.VerifyAllWithReport(t.Context(), opts)
			if report == nil || err == nil {
				t.Fatalf("VerifyAllWithReport must return the finding beside a report, got %v", err)
			}
			want := tenancy.Finding{Check: tenancy.CheckLargeObjectPrivilege, Object: oid, Role: tc.role, Outcome: tenancy.OutcomeFail, Message: finding}
			if got := largeObjectFaults(t, report); len(got) != 1 || got[0] != want {
				t.Fatalf("the report holds %+v for the check, want %+v", got, want)
			}

			// The fix clears it: the server refuses what it allowed.
			execSchema(t, nil, []string{tc.fix(oid)})
			_, err = largeObjectAs(t, db, b, number)
			requireRefused(t, err, "42501", "a tenant transaction reading the large object after the fix")
			_, err = largeObjectBare(t, number)
			requireRefused(t, err, "42501", "the bare login reading the large object after the fix")
			if err := db.VerifyAll(t.Context(), opts); err != nil {
				t.Fatalf("VerifyAll after the fix: %v", err)
			}
		})
	}
}

// TestVerifyAllReadsAMembershipWithoutInheritAsReachingNothing: the
// catalog is asked who holds the owner's privileges with pg_has_role's
// USAGE, which is the server's own ownership check. A tenant role made a
// member of an owner without INHERIT is refused the object and is not
// reported; with INHERIT it reads the object and is reported, with the
// change of hands that ends it. The decision is pinned on both sides.
func TestVerifyAllReadsAMembershipWithoutInheritAsReachingNothing(t *testing.T) {
	requireDB(t)
	var version int
	if err := superPool.QueryRow(t.Context(), `SELECT current_setting('server_version_num')::int`).Scan(&version); err != nil {
		t.Fatalf("server_version_num: %v", err)
	}
	if version < 160000 {
		t.Skip("GRANT ... WITH INHERIT requires PostgreSQL 16+")
	}
	sweepLargeObjects(t)
	const owner = "verify_large_object_owner"
	// Registered before anything the role comes to own, so its cleanup
	// runs after the object is gone.
	execSchema(t,
		[]string{`REVOKE ` + owner + ` FROM tenant_app`, `DROP ROLE IF EXISTS ` + owner},
		[]string{`CREATE ROLE ` + owner + ` NOLOGIN`})
	b := uniqueTenant(t, "b")
	opts := tenancy.VerifyOptions{}
	number := createLargeObject(t)
	oid := largeObjectText(number)
	execSchema(t, nil, []string{
		`ALTER LARGE OBJECT ` + oid + ` OWNER TO ` + owner,
		`GRANT ` + owner + ` TO tenant_app WITH INHERIT FALSE, SET TRUE`,
	})

	_, err := largeObjectAs(t, db, b, number)
	requireRefused(t, err, "42501", "a tenant transaction reading a large object its role holds without INHERIT")
	if err := db.VerifyAll(t.Context(), opts); err != nil {
		t.Fatalf("VerifyAll with a membership without INHERIT: %v", err)
	}

	execSchema(t, nil, []string{`GRANT ` + owner + ` TO tenant_app WITH INHERIT TRUE, SET TRUE`})
	if _, err := largeObjectAs(t, db, b, number); err != nil {
		t.Fatalf("a tenant transaction cannot read a large object its role holds with INHERIT: %v", err)
	}
	finding := `tenancy: verify: role "tenant_app" holds the privileges of the owner of large object ` + oid + `, "` + owner + `": no row-level security policy filters a large object, so every tenant's transaction reads and rewrites it, whoever wrote it (ALTER LARGE OBJECT ` + oid + ` OWNER TO a role that runs no request code)`
	if err := db.VerifyAll(t.Context(), opts); err == nil || err.Error() != finding {
		t.Fatalf("VerifyAll must report the membership with its fix, got %v", err)
	}
}
