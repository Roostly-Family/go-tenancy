package tenancy_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Roostly-Family/go-tenancy"
)

// These tests cover the corners where row-level security behaves in ways
// that surprise people: upserts on invisible rows, RETURNING clauses,
// COPY FROM, savepoints, cancellation, and a full membership-checked
// middleware flow.

func TestUpsertCannotTouchInvisibleRows(t *testing.T) {
	requireDB(t)

	// The sku is fixed and globally unique, so each way gets the table to
	// itself.
	bothWays(t, func(t *testing.T, run scopedRun) {
		ctx := t.Context()

		execSchema(t,
			[]string{`DROP TABLE IF EXISTS upsert_widgets`},
			[]string{
				`CREATE TABLE upsert_widgets (
					id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
					tenant_id text NOT NULL,
					sku text NOT NULL
				)`,
				// A globally unique sku: a conflict between tenants is possible.
				`CREATE UNIQUE INDEX upsert_widgets_sku_uniq ON upsert_widgets (sku)`,
				`ALTER TABLE upsert_widgets ENABLE ROW LEVEL SECURITY`,
				`ALTER TABLE upsert_widgets FORCE ROW LEVEL SECURITY`,
				`GRANT SELECT, INSERT, UPDATE, DELETE ON upsert_widgets TO tenant_app`,
				`GRANT SELECT ON upsert_widgets TO tenant_admin`,
				`CREATE POLICY tenant_isolation ON upsert_widgets TO tenant_app
					USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
					WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))`,
				`CREATE POLICY central_access ON upsert_widgets TO tenant_admin USING (true)`,
				`CREATE POLICY bare_login_deny ON upsert_widgets AS RESTRICTIVE TO tenancytest_login USING (false)`,
			})

		a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")

		// Tenant a owns the sku.
		err := run(tenancy.WithTenant(ctx, a), func(tx tenancy.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO upsert_widgets (tenant_id, sku) VALUES ($1, 'shared-sku')`, string(a))
			return err
		})
		if err != nil {
			t.Fatalf("tenant a insert: %v", err)
		}

		// Tenant b upserts the same sku. The conflicting row exists but is
		// invisible to b, so the upsert must neither read nor modify it.
		var rowsAffected int64
		err = run(tenancy.WithTenant(ctx, b), func(tx tenancy.Tx) error {
			tag, err := tx.Exec(ctx,
				`INSERT INTO upsert_widgets (tenant_id, sku) VALUES ($1, 'shared-sku')
				 ON CONFLICT (sku) DO UPDATE SET sku = 'stolen'`, string(b))
			rowsAffected = tag.RowsAffected()
			return err
		})
		if err == nil && rowsAffected != 0 {
			t.Fatalf("cross-tenant upsert affected %d rows; it must error or affect none", rowsAffected)
		}

		// Tenant a's row is untouched and tenant b gained nothing.
		var owner, sku string
		err = db.Central(ctx, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT tenant_id, sku FROM upsert_widgets WHERE sku IN ('shared-sku', 'stolen')`).Scan(&owner, &sku)
		})
		if err != nil || owner != string(a) || sku != "shared-sku" {
			t.Fatalf("tenant a's row was altered by a cross-tenant upsert: owner=%q sku=%q err=%v", owner, sku, err)
		}
		var n int64
		if err := db.Central(ctx, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM upsert_widgets WHERE tenant_id = $1`, string(b)).Scan(&n)
		}); err != nil || n != 0 {
			t.Fatalf("tenant b gained %d rows from a rejected upsert (err=%v)", n, err)
		}
	})
}

func TestUpdateReturningCrossTenant(t *testing.T) {
	requireDB(t)

	bothWays(t, func(t *testing.T, run scopedRun) {
		ctx := t.Context()

		a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
		insertWidget(ctx, t, a, "a1")
		pkB := insertWidget(ctx, t, b, "b1")

		var stolen, updated []int64
		err := run(tenancy.WithTenant(ctx, b), func(tx tenancy.Tx) error {
			// Its own row comes back to it: the empty result below is
			// isolation, not a transaction shut out of the table.
			own, err := tx.Query(ctx, `UPDATE widgets SET name = 'b1-renamed' WHERE id = $1 RETURNING id`, pkB)
			if err != nil {
				return err
			}
			defer own.Close()
			for own.Next() {
				var id int64
				if err := own.Scan(&id); err != nil {
					return err
				}
				updated = append(updated, id)
			}
			if err := own.Err(); err != nil {
				return err
			}

			rows, err := tx.Query(ctx, `UPDATE widgets SET name = 'stolen' WHERE tenant_id = $1 RETURNING id`, string(a))
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id int64
				if err := rows.Scan(&id); err != nil {
					return err
				}
				stolen = append(stolen, id)
			}
			return rows.Err()
		})
		if err != nil {
			t.Fatalf("cross-tenant update-returning: %v", err)
		}
		if len(updated) != 1 {
			t.Fatalf("tenant b updated and returned %d of its own rows, want 1: the transaction is not scoped to b", len(updated))
		}
		if len(stolen) != 0 {
			t.Fatalf("tenant b updated and returned %d of tenant a's rows: %v", len(stolen), stolen)
		}
		if centralCount(ctx, t, a) != 1 {
			t.Fatal("tenant a's row was altered by a cross-tenant update")
		}
	})
}

func TestCopyFromRejectedOnRLSTables(t *testing.T) {
	requireDB(t)
	ctx := t.Context()

	ten := uniqueTenant(t, "a")

	// PostgreSQL does not support COPY FROM on tables with row-level
	// security (SQLSTATE 0A000), for any role the policies apply to. This
	// is a server limitation, not a policy decision: bulk writes must use
	// multi-row INSERT or SendBatch inside Tx. The test pins the behavior
	// so a future PostgreSQL that supports it becomes a deliberate
	// decision rather than a silent assumption.
	rows := pgx.CopyFromRows([][]any{
		{string(ten), "c1"},
		{string(ten), "c2"},
	})
	err := db.Tx(tenancy.WithTenant(ctx, ten), func(tx tenancy.Tx) error {
		_, err := tx.CopyFrom(ctx, pgx.Identifier{"widgets"}, []string{"tenant_id", "name"}, rows)
		return err
	})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "0A000" {
		t.Fatalf("COPY FROM on an RLS table: got %v, want feature-not-supported 0A000", err)
	}
	if got := centralCount(ctx, t, ten); got != 0 {
		t.Fatalf("rejected COPY landed %d rows", got)
	}
}

func TestSavepointInsideTx(t *testing.T) {
	requireDB(t)

	bothWays(t, func(t *testing.T, run scopedRun) {
		ctx := t.Context()

		ten := uniqueTenant(t, "a")

		// Savepoints inside the tenanted transaction inherit the tenant
		// scope, whichever way applied it: committing one releases its rows
		// into the outer transaction, rolling one back discards them.
		err := run(tenancy.WithTenant(ctx, ten), func(tx tenancy.Tx) error {
			kept, err := tx.Begin(ctx) // savepoint
			if err != nil {
				return err
			}
			if _, err := kept.Exec(ctx, `INSERT INTO widgets (tenant_id, name) VALUES ($1, 'kept')`, string(ten)); err != nil {
				return err
			}
			if err := kept.Commit(ctx); err != nil {
				return err
			}

			discarded, err := tx.Begin(ctx) // savepoint
			if err != nil {
				return err
			}
			if _, err := discarded.Exec(ctx, `INSERT INTO widgets (tenant_id, name) VALUES ($1, 'discarded')`, string(ten)); err != nil {
				return err
			}
			return discarded.Rollback(ctx)
		})
		if err != nil {
			t.Fatalf("transaction with savepoints: %v", err)
		}

		if got := centralCount(ctx, t, ten); got != 1 {
			t.Fatalf("tenant has %d widgets, want exactly the committed savepoint's row", got)
		}
	})
}

func TestTxCancellationRecoversCleanly(t *testing.T) {
	requireDB(t)

	tenant := uniqueTenant(t, "a")

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	time.AfterFunc(200*time.Millisecond, cancel)

	err := db.Tx(tenancy.WithTenant(ctx, tenant), func(tx tenancy.Tx) error {
		_, err := tx.Exec(ctx, `SELECT pg_sleep(5)`)
		return err
	})
	if err == nil {
		t.Fatal("the canceled transaction must fail")
	}

	// The pool must keep serving tenant work immediately: the canceled
	// transaction released its connection, and although pgx closes a
	// connection canceled mid-query (it cannot trust the protocol state),
	// that is invisible to the next caller.
	insertWidget(t.Context(), t, tenant, "after-cancel")
	if got := centralCount(t.Context(), t, tenant); got != 1 {
		t.Fatalf("tenant has %d widgets after recovery, want 1", got)
	}

	// And the acquired connection must be fully accounted for shortly
	// after: pgxpool finalizes the release asynchronously.
	deadline := time.Now().Add(5 * time.Second)
	for appPool.Stat().AcquiredConns() > 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if acquired := appPool.Stat().AcquiredConns(); acquired != 0 {
		t.Fatalf("connection still acquired %v after a canceled transaction: %d", time.Since(deadline.Add(-5*time.Second)), acquired)
	}
}

// TestValidatingEndToEnd wires the whole recommended middleware shape:
// a client-controlled header, a membership check through Central, and the
// uniform 404 for strangers.
func TestValidatingEndToEnd(t *testing.T) {
	requireDB(t)
	ctx := t.Context()

	execSchema(t,
		[]string{`DROP TABLE IF EXISTS members`},
		[]string{
			`CREATE TABLE members (user_id text NOT NULL, tenant_id text NOT NULL)`,
			// A central table: no RLS, readable through the central role.
			`GRANT SELECT ON members TO tenant_admin`,
		})

	memberTenant, strangerTenant := uniqueTenant(t, "member"), uniqueTenant(t, "stranger")
	if _, err := superPool.Exec(ctx, `INSERT INTO members (user_id, tenant_id) VALUES ($1, $2)`, "user-1", string(memberTenant)); err != nil {
		t.Fatalf("fixture: %v", err)
	}

	// The check hardcodes the fixture's user, standing in for whatever the
	// auth middleware stored in the request context.
	resolver := tenancy.Validating(tenancy.Header("X-Tenant-ID"), func(ctx context.Context, id tenancy.TenantID) error {
		var member bool
		err := db.Central(ctx, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM members WHERE user_id = $1 AND tenant_id = $2)`,
				"user-1", string(id)).Scan(&member)
		})
		if err != nil {
			return err
		}
		if !member {
			return fmt.Errorf("not a member of %q: %w", id, tenancy.ErrTenantDenied)
		}
		return nil
	})

	var writes int
	handler := tenancy.Middleware(resolver)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := db.Tx(r.Context(), func(tx tenancy.Tx) error {
			_, err := tx.Exec(r.Context(), `INSERT INTO widgets (tenant_id, name) VALUES ($1, 'member-write')`, string(tx.Tenant()))
			return err
		}); err != nil {
			http.Error(w, "server error", http.StatusInternalServerError)
			return
		}
		writes++
		w.WriteHeader(http.StatusOK)
	}))

	// A member's request passes and its write lands.
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Tenant-ID", string(memberTenant))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("member request: status %d, want 200", w.Code)
	}

	// Strangers and header-less requests get the same 404, nothing written.
	for _, tc := range []struct{ name, header string }{
		{"stranger", string(strangerTenant)},
		{"no header", ""},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		if tc.header != "" {
			r.Header.Set("X-Tenant-ID", tc.header)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusNotFound {
			t.Fatalf("%s: status %d, want 404", tc.name, w.Code)
		}
	}

	if writes != 1 {
		t.Fatalf("handler wrote %d times, want 1", writes)
	}
	if got := centralCount(ctx, t, memberTenant); got != 1 {
		t.Fatalf("member tenant has %d widgets, want 1", got)
	}
	if got := centralCount(ctx, t, strangerTenant); got != 0 {
		t.Fatalf("stranger tenant has %d widgets, want 0", got)
	}
}
