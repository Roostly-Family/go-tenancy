package tenancy_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/Roostly-Family/go-tenancy"
	"github.com/Roostly-Family/go-tenancy/internal/cataloglock"
)

// The fuzz target's own copy of the reference schema, in its own schema
// so that other tests working in public cannot touch it while
// `go test -fuzz` worker processes are iterating.
func fuzzSchemaStatements() []string {
	return append([]string{
		`CREATE SCHEMA IF NOT EXISTS fuzz`,
		`GRANT USAGE ON SCHEMA fuzz TO tenant_app, tenant_admin`,
		`CREATE TABLE IF NOT EXISTS fuzz.widgets (
			id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			tenant_id text NOT NULL,
			name text NOT NULL
		)`,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON fuzz.widgets TO tenant_app`,
		`GRANT SELECT ON fuzz.widgets TO tenant_admin`,
	}, tenancy.ProtectTableSQL(tenancy.Config{}, loginRole, "fuzz.widgets")...)
}

// fuzzVictim owns one row that no fuzzed tenant may ever see.
const fuzzVictim = "fuzz-victim"

// FuzzTenantIDIsInert is the property form of TestHostileTenantIDIsInert:
// for any byte string used as a tenant ID, the tenant sees exactly the
// rows stored under that exact byte sequence — never another tenant's.
// A value Postgres text cannot represent (NUL, invalid UTF-8 on the
// reference UTF8 server) must be refused loudly and leave nothing behind.
//
// Without -fuzz the seed corpus runs as part of the normal suite; `make
// fuzz` searches for counterexamples.
func FuzzTenantIDIsInert(f *testing.F) {
	requireDB(f)
	if err := fuzzSchema(f.Context()); err != nil {
		f.Fatalf("fuzz schema: %v", err)
	}
	tag := fuzzTag()

	for _, seed := range []string{
		`Robert'); DROP TABLE widgets;--'`,
		"acme",
		" acme",
		"acme ",
		`"acme"`,
		`'acme'`,
		`$1'); SELECT 1; --`,
		`\`,
		"%s%d{0}",
		"tenant-租户-🙂",
		strings.Repeat("x", 10_000),
		"nul\x00byte",
		"\xff\xfe invalid utf-8",
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, id string) {
		ctx := t.Context()
		tenant := tenancy.TenantID(tag + id)

		if !utf8.ValidString(id) || strings.ContainsRune(id, 0) {
			// The scope statement binds the ID as a text parameter, so
			// Postgres refuses it before any statement runs. The check
			// counts by tag prefix: the bad bytes cannot be sent as a
			// parameter even to count them.
			before := fuzzTaggedCount(ctx, t, tag)
			err := db.Tx(tenancy.WithTenant(ctx, tenant), func(tx tenancy.Tx) error {
				_, err := tx.Exec(ctx, `INSERT INTO fuzz.widgets (tenant_id, name) VALUES ($1, 'own')`, string(tenant))
				return err
			})
			if err == nil {
				t.Fatalf("unrepresentable tenant ID %q was accepted", id)
			}
			if err := db.ReadOnlyBatch(tenancy.WithTenant(ctx, tenant), &pgx.Batch{}).Close(); err == nil {
				t.Fatalf("a read-only batch accepted the unrepresentable tenant ID %q", id)
			}
			rawTx, err := appPool.Begin(ctx)
			if err != nil {
				t.Fatalf("begin raw tx for Scope with unrepresentable tenant ID %q: %v", id, err)
			}
			_, scopeErr := db.Scope(tenancy.WithTenant(ctx, tenant), rawTx)
			_ = rawTx.Rollback(ctx)
			if scopeErr == nil {
				t.Fatalf("Scope accepted the unrepresentable tenant ID %q", id)
			}
			if after := fuzzTaggedCount(ctx, t, tag); after != before {
				t.Fatalf("unrepresentable tenant ID %q left %d row(s) behind", id, after-before)
			}
			return
		}

		// Clear any earlier row for this exact ID (one input can run more
		// than once in a process), then store exactly one.
		err := db.Tx(tenancy.WithTenant(ctx, tenant), func(tx tenancy.Tx) error {
			if _, err := tx.Exec(ctx, `DELETE FROM fuzz.widgets`); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO fuzz.widgets (tenant_id, name) VALUES ($1, 'own')`, string(tenant))
			return err
		})
		if err != nil {
			t.Fatalf("store a row for tenant %q: %v", id, err)
		}

		if got := fuzzCount(ctx, t, tenant); got != 1 {
			t.Fatalf("tenant %q sees %d rows, want exactly its own 1", id, got)
		}
		// The read-only batch's scope statement is its own: the same ID
		// through it sees the same one row.
		var seen int64
		read := &pgx.Batch{}
		read.Queue(`SELECT count(*) FROM fuzz.widgets`).QueryRow(func(row pgx.Row) error { return row.Scan(&seen) })
		if err := db.ReadOnlyBatch(tenancy.WithTenant(ctx, tenant), read).Close(); err != nil {
			t.Fatalf("read-only batch for tenant %q: %v", id, err)
		}
		if seen != 1 {
			t.Fatalf("tenant %q sees %d rows in a read-only batch, want exactly its own 1", id, seen)
		}
		// Scope has its own execution path: the same ID through it sees
		// the same one row.
		rawTx, err := appPool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin raw tx for Scope with tenant %q: %v", id, err)
		}
		scoped, err := db.Scope(tenancy.WithTenant(ctx, tenant), rawTx)
		if err == nil {
			err = scoped.QueryRow(ctx, `SELECT count(*) FROM fuzz.widgets`).Scan(&seen)
		}
		_ = rawTx.Rollback(ctx)
		if err != nil {
			t.Fatalf("Scope for tenant %q: %v", id, err)
		}
		if seen != 1 {
			t.Fatalf("tenant %q sees %d rows via Scope, want exactly its own 1", id, seen)
		}
		if got := fuzzCount(ctx, t, fuzzVictim); got != 1 {
			t.Fatalf("victim sees %d rows, want 1: tenant %q leaked into its view", got, id)
		}

		// Leave nothing behind: a long fuzz run would otherwise pile up
		// one row per execution.
		err = db.Tx(tenancy.WithTenant(ctx, tenant), func(tx tenancy.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM fuzz.widgets`)
			return err
		})
		if err != nil {
			t.Fatalf("clean up tenant %q: %v", id, err)
		}
	})
}

// fuzzSchema provisions the target's schema once per process and seeds
// the victim row. The DDL runs under the server-wide catalog lock so the
// coordinator and concurrently starting workers serialize, and it is
// skipped entirely once the table is ready: a DROP/CREATE POLICY
// replayed mid-run would open a window in which another process's tenant
// role has no policy and sees nothing.
func fuzzSchema(ctx context.Context) error {
	return cataloglock.Lock(ctx, superDSN, func() error {
		var ready bool
		err := superPool.QueryRow(ctx,
			`SELECT relrowsecurity AND relforcerowsecurity FROM pg_class WHERE oid = to_regclass('fuzz.widgets')`,
		).Scan(&ready)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("probe fuzz schema: %w", err)
		}
		if !ready {
			for _, stmt := range fuzzSchemaStatements() {
				if _, err := superPool.Exec(ctx, stmt); err != nil {
					return fmt.Errorf("fuzz schema %.60q...: %w", stmt, err)
				}
			}
		}

		// Inserted only when missing, never deleted: a worker starting
		// mid-run cannot make the victim disappear from under a
		// concurrent iteration.
		if _, err := superPool.Exec(ctx,
			`INSERT INTO fuzz.widgets (tenant_id, name)
			 SELECT $1, 'victim' WHERE NOT EXISTS (SELECT 1 FROM fuzz.widgets WHERE tenant_id = $1)`,
			fuzzVictim,
		); err != nil {
			return fmt.Errorf("seed victim: %w", err)
		}
		return nil
	})
}

// fuzzTag prefixes every tenant ID this process produces. The
// coordinator and each `go test -fuzz` worker are separate processes on
// the same server; the tag keeps their tenants disjoint.
func fuzzTag() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("fuzz tag: " + err.Error())
	}
	return "fuzz-" + hex.EncodeToString(b[:]) + "/"
}

// fuzzCount counts the fuzz table as the given tenant sees it.
func fuzzCount(ctx context.Context, t *testing.T, id tenancy.TenantID) int64 {
	t.Helper()
	var n int64
	err := db.Tx(tenancy.WithTenant(ctx, id), func(tx tenancy.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM fuzz.widgets`).Scan(&n)
	})
	if err != nil {
		t.Fatalf("count fuzz.widgets as %q: %v", id, err)
	}
	return n
}

// fuzzTaggedCount counts every row under a tag through the central role.
func fuzzTaggedCount(ctx context.Context, t *testing.T, tag string) int64 {
	t.Helper()
	var n int64
	err := db.Central(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx,
			`SELECT count(*) FROM fuzz.widgets WHERE starts_with(tenant_id, $1)`, tag).Scan(&n)
	})
	if err != nil {
		t.Fatalf("count fuzz.widgets under tag %q: %v", tag, err)
	}
	return n
}
