package tenancy_test

import (
	"context"
	"errors"
	"io"
	"net/url"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Roostly-Family/go-tenancy"
)

// These are the fail-closed probes of roadmap 0.2.12: what the reference
// schema does when code inside a tenant transaction undoes its scope —
// RESET ROLE, RESET of the tenant setting — or when the catalog gives a
// connection a default for either, and what tx.LargeObjects() isolates.
// Each test states what PostgreSQL 17.12 does, closed or open, and the
// Security notes of the README say the same.

// seen is what a tenant transaction sees of a table after a statement ran
// inside it: every row, its own tenant's and another tenant's; and as
// which role, with which tenant identifier.
type seen struct {
	all, mine, theirs int64
	role, tenant      string // current_user, and current_setting('app.tenant_id', true)
}

// afterStatement runs statement inside one tenant transaction through d,
// scoped to tenant, then reads what the transaction sees of table. The
// transaction is rolled back, so a statement that reached the session
// leaves nothing on the pooled connection.
func afterStatement(t *testing.T, d *tenancy.DB, tenant, other tenancy.TenantID, table, statement string) seen {
	t.Helper()
	var s seen
	err := d.Tx(tenancy.WithTenant(t.Context(), tenant), func(tx tenancy.Tx) error {
		ctx := t.Context()
		if statement != "" {
			if _, err := tx.Exec(ctx, statement); err != nil {
				return err
			}
		}
		if err := tx.QueryRow(ctx, `SELECT current_user, current_setting('app.tenant_id', true)`).Scan(&s.role, &s.tenant); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&s.all); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+table+` WHERE tenant_id = $1`, string(tenant)).Scan(&s.mine); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+table+` WHERE tenant_id = $1`, string(other)).Scan(&s.theirs); err != nil {
			return err
		}
		return errRollback
	})
	if !errors.Is(err, errRollback) {
		t.Fatalf("running %q inside tenant %q's transaction on %s: %v", statement, tenant, table, err)
	}
	return s
}

// requireDeniedAfter runs statement inside one tenant transaction and
// asserts that reading table afterwards is refused with SQLSTATE 42501
// (as happens on a hardened NOINHERIT login with no table grants).
func requireDeniedAfter(t *testing.T, d *tenancy.DB, tenant tenancy.TenantID, table, statement string) {
	t.Helper()
	err := d.Tx(tenancy.WithTenant(t.Context(), tenant), func(tx tenancy.Tx) error {
		if _, err := tx.Exec(t.Context(), statement); err != nil {
			return err
		}
		var n int64
		return tx.QueryRow(t.Context(), `SELECT count(*) FROM `+table).Scan(&n)
	})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("after %q on %s as tenant %q: got %v, want SQLSTATE 42501", statement, table, tenant, err)
	}
}

// requireSeen fails unless what the transaction saw is want. Zero fields
// are zero rows and an empty setting, which is what most probes expect.
func requireSeen(t *testing.T, what string, got, want seen) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: the transaction runs as %q with the setting %q and sees %d rows (%d its own, %d the other tenant's), want %q, %q, %d, %d and %d",
			what, got.role, got.tenant, got.all, got.mine, got.theirs, want.role, want.tenant, want.all, want.mine, want.theirs)
	}
}

// seedTwoTenants gives tenant a two widgets and tenant b one in the
// reference table, and removes them when the test ends.
func seedTwoTenants(t *testing.T) (a, b tenancy.TenantID) {
	t.Helper()
	a, b = uniqueTenant(t, "a"), uniqueTenant(t, "b")
	insertWidget(t.Context(), t, a, "a1")
	insertWidget(t.Context(), t, a, "a2")
	insertWidget(t.Context(), t, b, "b1")
	execSchema(t, []string{`DELETE FROM widgets WHERE tenant_id IN ('` + string(a) + `', '` + string(b) + `')`}, nil)
	return a, b
}

// ownTable makes a table of the reference columns in a schema of this
// test's own, protects it with statements, and gives tenant a one row and
// tenant b one.
func ownTable(t *testing.T, schema string, a, b tenancy.TenantID, protect ...string) string {
	t.Helper()
	scratchSchema(t, schema)
	execSchema(t, nil, append([]string{`CREATE TABLE ` + pgx.Identifier{schema, "widgets"}.Sanitize() + ` (
		id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		tenant_id text NOT NULL,
		name text NOT NULL
	)`}, protect...))
	insertRow(t, schema, "widgets", a, "a1")
	insertRow(t, schema, "widgets", b, "b1")
	return schema + ".widgets"
}

// currentDatabase is the database the suite runs on.
func currentDatabase(t *testing.T) string {
	t.Helper()
	var name string
	if err := superPool.QueryRow(t.Context(), `SELECT current_database()`).Scan(&name); err != nil {
		t.Fatalf("reading the database's name: %v", err)
	}
	return name
}

// freshAppDB connects to the database as the login role now, so that the
// connection-time settings are whatever the catalog says at this moment.
// The shared pool logged in before the test ran. Create it after the
// ALTER ROLE it must see; its connections close before an earlier
// registered cleanup resets the role.
func freshAppDB(t *testing.T) *tenancy.DB {
	t.Helper()
	pool, err := pgxpool.New(t.Context(), appDSN)
	if err != nil {
		t.Fatalf("connecting as the login role: %v", err)
	}
	t.Cleanup(pool.Close)
	return tenancy.New(pool, tenancy.Config{})
}

// TestResetRoleInsideATenantTransactionSeesNothing: a tenant transaction
// that runs RESET ROLE goes on as the bare login, which still matches the
// tenant policy — and the central one — through its memberships. The
// restrictive deny leaves it nothing, and nothing else does: on a table
// with the reference policies and no deny, the same statement reads every
// tenant's rows.
func TestResetRoleInsideATenantTransactionSeesNothing(t *testing.T) {
	requireDB(t)
	a, b := seedTwoTenants(t)

	requireSeen(t, "an ordinary transaction of tenant a", afterStatement(t, db, a, b, "widgets", ""),
		seen{all: 2, mine: 2, role: "tenant_app", tenant: string(a)})
	requireDeniedAfter(t, db, a, "widgets", "RESET ROLE")
}

// TestResetTenantSettingInsideATenantTransactionSeesNothing: RESET of the
// tenant setting leaves the transaction in the tenant role with no tenant.
// With no default to fall back on, the setting then reads as the empty
// string — not NULL — and the policy's NULLIF is what turns that into no
// rows: a policy that reads the setting bare matches a row whose tenant_id
// is the empty string, such as a migration writes.
func TestResetTenantSettingInsideATenantTransactionSeesNothing(t *testing.T) {
	requireDB(t)
	a, b := seedTwoTenants(t)

	requireSeen(t, "after RESET app.tenant_id, on the reference table", afterStatement(t, db, a, b, "widgets", "RESET app.tenant_id"),
		seen{role: "tenant_app", tenant: ""})

	// Why: the NULLIF. The same policy without it.
	const schema = "failclosed_reset_setting"
	q := pgx.Identifier{schema, "widgets"}.Sanitize()
	bare := `tenant_id = current_setting('app.tenant_id', true)`
	table := ownTable(t, schema, a, b,
		`ALTER TABLE `+q+` ENABLE ROW LEVEL SECURITY`,
		`ALTER TABLE `+q+` FORCE ROW LEVEL SECURITY`,
		`CREATE POLICY tenant_isolation ON `+q+` TO tenant_app USING (`+bare+`) WITH CHECK (`+bare+`)`)
	// A row with no tenant: no tenant transaction can write one through
	// the policy, but a migration can.
	execSchema(t, nil, []string{`INSERT INTO ` + q + ` (tenant_id, name) VALUES ('', 'legacy')`})
	requireSeen(t, "an ordinary transaction of tenant a, through the policy without NULLIF", afterStatement(t, db, a, b, table, ""),
		seen{all: 1, mine: 1, role: "tenant_app", tenant: string(a)})
	requireSeen(t, "after RESET app.tenant_id, through the policy without NULLIF", afterStatement(t, db, a, b, table, "RESET app.tenant_id"),
		seen{all: 1, role: "tenant_app", tenant: ""})
}

// TestADefaultOnTheTenantRoleNeverReachesATenantTransaction: a default set
// on the tenant role with ALTER ROLE ... SET is applied at login only, and
// no connection logs in as that role. RESET inside a tenant transaction
// falls back to nothing, even on a connection that logged in while the
// default was in place.
func TestADefaultOnTheTenantRoleNeverReachesATenantTransaction(t *testing.T) {
	requireDB(t)
	a, b := seedTwoTenants(t)
	execSchema(t, []string{`ALTER ROLE tenant_app RESET app.tenant_id`},
		[]string{`ALTER ROLE tenant_app SET app.tenant_id = '` + string(b) + `'`})
	fresh := freshAppDB(t)

	requireSeen(t, "an ordinary transaction of tenant a", afterStatement(t, fresh, a, b, "widgets", ""),
		seen{all: 2, mine: 2, role: "tenant_app", tenant: string(a)})
	requireSeen(t, "after RESET app.tenant_id", afterStatement(t, fresh, a, b, "widgets", "RESET app.tenant_id"),
		seen{role: "tenant_app", tenant: ""})
	requireDeniedAfter(t, fresh, a, "widgets", "RESET ROLE")
}

// TestADefaultOnTheLoginRoleMakesResetReadAnotherTenant: a default set on
// the login role is a connection-time setting. db.Tx overrides it for the
// transaction, so an ordinary tenant transaction is unaffected; but RESET
// of the tenant setting restores the default, and tenant a's transaction
// goes on as tenant b. This fails open. Only a connection that logged in
// while the default was in place is given it.
func TestADefaultOnTheLoginRoleMakesResetReadAnotherTenant(t *testing.T) {
	requireDB(t)
	a, b := seedTwoTenants(t)
	// IN DATABASE keeps the default to this suite's database: the roles
	// are cluster-global, and the other test binaries share the server.
	database := pgx.Identifier{currentDatabase(t)}.Sanitize()
	execSchema(t, []string{`ALTER ROLE tenancytest_login IN DATABASE ` + database + ` RESET app.tenant_id`},
		[]string{`ALTER ROLE tenancytest_login IN DATABASE ` + database + ` SET app.tenant_id = '` + string(b) + `'`})

	requireSeen(t, "on a connection from before the default, after RESET app.tenant_id", afterStatement(t, db, a, b, "widgets", "RESET app.tenant_id"),
		seen{role: "tenant_app", tenant: ""})
	fresh := freshAppDB(t)
	requireSeen(t, "on a connection from since, an ordinary transaction of tenant a", afterStatement(t, fresh, a, b, "widgets", ""),
		seen{all: 2, mine: 2, role: "tenant_app", tenant: string(a)})
	requireSeen(t, "on a connection from since, after RESET app.tenant_id", afterStatement(t, fresh, a, b, "widgets", "RESET app.tenant_id"),
		seen{all: 1, theirs: 1, role: "tenant_app", tenant: string(b)})
	// The role is still the tenant role: the deny that closes RESET ROLE
	// does not reach this.
	requireDeniedAfter(t, fresh, a, "widgets", "RESET ROLE")
}

// TestADatabaseDefaultMakesResetReadAnotherTenant: ALTER DATABASE ... SET
// is a connection-time setting the same way. It is tried on a database of
// this test's own, since it would reach every connection to the suite's.
func TestADatabaseDefaultMakesResetReadAnotherTenant(t *testing.T) {
	requireDB(t)
	const database = "failclosed_default"
	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
	execSchema(t, []string{`DROP DATABASE IF EXISTS ` + database}, []string{`CREATE DATABASE ` + database})
	execSchema(t, []string{`ALTER DATABASE ` + database + ` RESET app.tenant_id`},
		[]string{`ALTER DATABASE ` + database + ` SET app.tenant_id = '` + string(b) + `'`})

	dsn, err := url.Parse(appDSN)
	if err != nil {
		t.Fatalf("parsing the suite's DSN: %v", err)
	}
	dsn.Path = "/" + database
	pool, err := pgxpool.New(t.Context(), dsn.String())
	if err != nil {
		t.Fatalf("connecting to %s as the login role: %v", database, err)
	}
	t.Cleanup(pool.Close)
	fresh := tenancy.New(pool, tenancy.Config{})

	setting := func(statement string) string {
		t.Helper()
		var read *string
		err := fresh.Tx(tenancy.WithTenant(t.Context(), a), func(tx tenancy.Tx) error {
			ctx := t.Context()
			if statement != "" {
				if _, err := tx.Exec(ctx, statement); err != nil {
					return err
				}
			}
			if err := tx.QueryRow(ctx, `SELECT current_setting('app.tenant_id', true)`).Scan(&read); err != nil {
				return err
			}
			return errRollback
		})
		if !errors.Is(err, errRollback) {
			t.Fatalf("running %q inside tenant %q's transaction: %v", statement, a, err)
		}
		if read == nil {
			return ""
		}
		return *read
	}
	if got := setting(""); got != string(a) {
		t.Fatalf("an ordinary transaction of tenant a carries the setting %q, want its own tenant", got)
	}
	if got := setting("RESET app.tenant_id"); got != string(b) {
		t.Fatalf("after RESET app.tenant_id tenant %q's transaction carries the setting %q, want the database default, which is tenant b's", a, got)
	}
}

// TestADefaultForTheRoleMakesResetRoleReadEveryTenant: a default of role
// on the login role is restored by RESET ROLE. With the central role as
// the default, one statement inside a tenant transaction reads every row
// of every tenant. This fails open, and no restrictive policy closes it:
// the central role is not the login the deny is written for.
func TestADefaultForTheRoleMakesResetRoleReadEveryTenant(t *testing.T) {
	requireDB(t)
	a, b := seedTwoTenants(t)
	database := pgx.Identifier{currentDatabase(t)}.Sanitize()
	execSchema(t, []string{`ALTER ROLE tenancytest_login IN DATABASE ` + database + ` RESET role`},
		[]string{`ALTER ROLE tenancytest_login IN DATABASE ` + database + ` SET role = tenant_admin`})
	fresh := freshAppDB(t)

	requireSeen(t, "an ordinary transaction of tenant a", afterStatement(t, fresh, a, b, "widgets", ""),
		seen{all: 2, mine: 2, role: "tenant_app", tenant: string(a)})
	requireSeen(t, "after RESET ROLE", afterStatement(t, fresh, a, b, "widgets", "RESET ROLE"),
		seen{all: superCount(t, "widgets"), mine: centralCount(t.Context(), t, a), theirs: centralCount(t.Context(), t, b), role: "tenant_admin", tenant: string(a)})
}

// sweepLargeObjects removes, as the superuser, every large object the
// reference roles own. A run that died before its cleanup leaves one
// behind on a server that outlives the run, and VerifyAll would report it
// from then on.
func sweepLargeObjects(t *testing.T) {
	t.Helper()
	rows, err := superPool.Query(t.Context(), `SELECT oid FROM pg_largeobject_metadata WHERE pg_get_userbyid(lomowner) IN ('tenant_app', 'tenant_admin', 'tenancytest_login')`)
	if err != nil {
		t.Fatalf("listing the large objects the reference roles own: %v", err)
	}
	var left []uint32
	for rows.Next() {
		var oid uint32
		if err := rows.Scan(&oid); err != nil {
			t.Fatalf("listing the large objects the reference roles own: %v", err)
		}
		left = append(left, oid)
	}
	rows.Close()
	for _, oid := range left {
		if _, err := superPool.Exec(t.Context(), `SELECT lo_unlink($1)`, oid); err != nil {
			t.Fatalf("removing the large object %d an earlier run left: %v", oid, err)
		}
	}
}

// writeLargeObject stores data in a new large object inside one tenant
// transaction through d, and commits: what tx.LargeObjects() is for. The
// object is removed when the test ends.
func writeLargeObject(t *testing.T, d *tenancy.DB, tenant tenancy.TenantID, data string) uint32 {
	t.Helper()
	var oid uint32
	err := d.Tx(tenancy.WithTenant(t.Context(), tenant), func(tx tenancy.Tx) error {
		// LargeObjects returns a value and Open takes a pointer, so the
		// one cannot be called off the other.
		large := tx.LargeObjects()
		id, err := large.Create(t.Context(), 0)
		if err != nil {
			return err
		}
		object, err := large.Open(t.Context(), id, pgx.LargeObjectModeWrite)
		if err != nil {
			return err
		}
		if _, err := object.Write([]byte(data)); err != nil {
			return err
		}
		oid = id
		return object.Close()
	})
	if err != nil {
		t.Fatalf("tenant %q writing a large object: %v", tenant, err)
	}
	t.Cleanup(func() { _, _ = superPool.Exec(context.Background(), `SELECT lo_unlink($1)`, oid) })
	return oid
}

// largeObjectAs reads a large object inside one tenant transaction
// through d. The error is the caller's to assert on.
func largeObjectAs(t *testing.T, d *tenancy.DB, tenant tenancy.TenantID, oid uint32) (string, error) {
	t.Helper()
	var data []byte
	err := d.Tx(tenancy.WithTenant(t.Context(), tenant), func(tx tenancy.Tx) error {
		return tx.QueryRow(t.Context(), `SELECT lo_get($1)`, oid).Scan(&data)
	})
	return string(data), err
}

// largeObjectBare reads a large object on a pooled connection that
// switched into no role: code that bypasses the package. The error is the
// caller's to assert on.
func largeObjectBare(t *testing.T, oid uint32) (string, error) {
	t.Helper()
	var data []byte
	err := appPool.QueryRow(t.Context(), `SELECT lo_get($1)`, oid).Scan(&data)
	return string(data), err
}

// largeObjectText is an oid as a finding names it.
func largeObjectText(oid uint32) string { return strconv.FormatUint(uint64(oid), 10) }

// TestATenantTransactionWritesALargeObjectTheTenantRoleOwns: lo_create
// gives a large object to the role that is current, and inside db.Tx that
// is the tenant role, which every tenant's transaction switches into. No
// tenant is stored with the object, and none can be enforced on it: the
// server refuses row-level security on pg_largeobject. The bare login
// reads the object too, as a member of the owner.
func TestATenantTransactionWritesALargeObjectTheTenantRoleOwns(t *testing.T) {
	requireDB(t)
	sweepLargeObjects(t)
	a := uniqueTenant(t, "a")
	const data = "tenant a's bytes"
	oid := writeLargeObject(t, db, a, data)

	var owner string
	if err := superPool.QueryRow(t.Context(), `SELECT pg_get_userbyid(lomowner) FROM pg_largeobject_metadata WHERE oid = $1`, oid).Scan(&owner); err != nil {
		t.Fatalf("reading the owner of large object %d: %v", oid, err)
	}
	if owner != "tenant_app" {
		t.Fatalf("the large object a transaction of tenant %q wrote is owned by %q, want the tenant role", a, owner)
	}

	// Every role may list the large objects and their owners.
	var listed int64
	if err := db.Tx(tenancy.WithTenant(t.Context(), a), func(tx tenancy.Tx) error {
		return tx.QueryRow(t.Context(), `SELECT count(*) FROM pg_largeobject_metadata`).Scan(&listed)
	}); err != nil || listed == 0 {
		t.Fatalf("a tenant transaction lists %d large objects (err %v), want every one in the database", listed, err)
	}

	// The hardened login (NOINHERIT) cannot read the tenant role's large
	// object without SET ROLE.
	_, err := largeObjectBare(t, oid)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("the bare login reading tenant_app's large object: got %v, want SQLSTATE 42501", err)
	}

	_, err = superPool.Exec(t.Context(), `ALTER TABLE pg_largeobject ENABLE ROW LEVEL SECURITY`)
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("ENABLE ROW LEVEL SECURITY on pg_largeobject as the superuser: got %v, want the refusal with 42501", err)
	}
}

// TestAnotherTenantReadsRewritesAndRemovesALargeObject: a large object one
// tenant's transaction wrote is owned by the tenant role, so another
// tenant's transaction — the same role — finds it, reads it both ways,
// overwrites it, empties it and removes it. Nothing refuses any of it.
func TestAnotherTenantReadsRewritesAndRemovesALargeObject(t *testing.T) {
	requireDB(t)
	sweepLargeObjects(t)
	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
	oid := writeLargeObject(t, db, a, "tenant a's bytes")

	// Finds it, with its owner.
	var owner string
	err := db.Tx(tenancy.WithTenant(t.Context(), b), func(tx tenancy.Tx) error {
		return tx.QueryRow(t.Context(), `SELECT pg_get_userbyid(lomowner) FROM pg_largeobject_metadata WHERE oid = $1`, oid).Scan(&owner)
	})
	if err != nil || owner != "tenant_app" {
		t.Fatalf("tenant b looks large object %d up (err %v) and finds the owner %q, want it listed with the tenant role as owner", oid, err, owner)
	}

	// Reads it, with lo_get.
	if got, err := largeObjectAs(t, db, b, oid); err != nil || got != "tenant a's bytes" {
		t.Fatalf("tenant b reads %q from tenant a's large object with lo_get (err %v), want tenant a's bytes and no error", got, err)
	}
	// Reads it, through the large-object API of the transaction.
	var through []byte
	err = db.Tx(tenancy.WithTenant(t.Context(), b), func(tx tenancy.Tx) error {
		large := tx.LargeObjects()
		object, err := large.Open(t.Context(), oid, pgx.LargeObjectModeRead)
		if err != nil {
			return err
		}
		through, err = io.ReadAll(object)
		if err != nil {
			return err
		}
		return object.Close()
	})
	if err != nil || string(through) != "tenant a's bytes" {
		t.Fatalf("tenant b reads %q from tenant a's large object through LargeObjects (err %v), want tenant a's bytes and no error", through, err)
	}

	// Overwrites it.
	err = db.Tx(tenancy.WithTenant(t.Context(), b), func(tx tenancy.Tx) error {
		_, err := tx.Exec(t.Context(), `SELECT lo_put($1, 0, $2)`, oid, []byte("tenant b was here!"))
		return err
	})
	if err != nil {
		t.Fatalf("tenant b overwriting tenant a's large object: %v, want no error", err)
	}
	if got, _ := largeObjectAs(t, db, a, oid); got != "tenant b was here!" {
		t.Fatalf("tenant a reads %q back from its large object, want what tenant b wrote", got)
	}

	// Empties it.
	err = db.Tx(tenancy.WithTenant(t.Context(), b), func(tx tenancy.Tx) error {
		var descriptor int32
		if err := tx.QueryRow(t.Context(), `SELECT lo_open($1, 131072)`, oid).Scan(&descriptor); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), `SELECT lo_truncate($1, 0), lo_close($1)`, descriptor)
		return err
	})
	if err != nil {
		t.Fatalf("tenant b truncating tenant a's large object: %v, want no error", err)
	}
	if got, _ := largeObjectAs(t, db, a, oid); got != "" {
		t.Fatalf("tenant a reads %q back from its truncated large object, want nothing", got)
	}

	// Removes it.
	err = db.Tx(tenancy.WithTenant(t.Context(), b), func(tx tenancy.Tx) error {
		_, err := tx.Exec(t.Context(), `SELECT lo_unlink($1)`, oid)
		return err
	})
	if err != nil {
		t.Fatalf("tenant b removing tenant a's large object: %v, want no error", err)
	}
	_, err = largeObjectAs(t, db, a, oid)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42704" {
		t.Fatalf("tenant a reading its removed large object: got %v, want the server to say it does not exist, with 42704", err)
	}
}
