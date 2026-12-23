package tenancy_test

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Roostly-Family/go-tenancy"
)

// requireSQLState fails the test unless err is the server's refusal with
// the given SQLSTATE.
func requireSQLState(t *testing.T, err error, code, what string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != code {
		t.Fatalf("%s: got %v, want SQLSTATE %s", what, err, code)
	}
}

// readOnlyTx is read_only_sql_transaction: a write in a read-only
// transaction.
const readOnlyTx = "25006"

func TestReadOnlyBatchRefusesAWrite(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	a := uniqueTenant(t, "a")
	pk := insertWidget(ctx, t, a, "a1")
	tctx := tenancy.WithTenant(ctx, a)

	for what, queue := range map[string]func(*pgx.Batch){
		"insert": func(b *pgx.Batch) {
			b.Queue(`INSERT INTO widgets (tenant_id, name) VALUES ($1, 'written')`, string(a))
		},
		"update": func(b *pgx.Batch) { b.Queue(`UPDATE widgets SET name = 'written' WHERE id = $1`, pk) },
		"delete": func(b *pgx.Batch) { b.Queue(`DELETE FROM widgets WHERE id = $1`, pk) },
		"a write after a read": func(b *pgx.Batch) {
			b.Queue(`SELECT count(*) FROM widgets`)
			b.Queue(`DELETE FROM widgets`)
		},
	} {
		batch := &pgx.Batch{}
		queue(batch)
		requireSQLState(t, db.ReadOnlyBatch(tctx, batch).Close(), readOnlyTx, what+" in a read-only batch")
	}

	var name string
	var n int64
	if err := db.Tx(tctx, func(tx tenancy.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*), min(name) FROM widgets`).Scan(&n, &name)
	}); err != nil {
		t.Fatal(err)
	}
	if n != 1 || name != "a1" {
		t.Fatalf("after the refused writes the tenant has %d widgets, the first named %q, want its one a1", n, name)
	}
}

// TestReadOnlyBatchCannotTurnReadWrite: the batch's own statements cannot
// take the read-only mode off. PostgreSQL refuses the switch once the
// transaction has run a query, and the scope statement is one.
func TestReadOnlyBatchCannotTurnReadWrite(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	a := uniqueTenant(t, "a")
	tctx := tenancy.WithTenant(ctx, a)

	for _, turn := range []string{
		`SET TRANSACTION READ WRITE`,
		`SET LOCAL transaction_read_only = off`,
		`SELECT set_config('transaction_read_only', 'off', true)`,
	} {
		batch := &pgx.Batch{}
		batch.Queue(turn)
		batch.Queue(`INSERT INTO widgets (tenant_id, name) VALUES ($1, 'written')`, string(a))
		if err := db.ReadOnlyBatch(tctx, batch).Close(); err == nil {
			t.Fatalf("a read-only batch that queued %q wrote a row", turn)
		}
	}
	if got := centralCount(ctx, t, a); got != 0 {
		t.Fatalf("the tenant has %d widgets, want 0: no queued statement makes a read-only batch writable", got)
	}
}

func TestReadOnlyBatchReadsOnlyItsTenant(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
	insertWidget(ctx, t, a, "a1")
	otherPK := insertWidget(ctx, t, b, "b1")
	tdb, _, rt := singleConnDB(t)

	var user, tenant, readOnly string
	var own, other, byPK int64
	batch := &pgx.Batch{}
	batch.Queue(scopeOf).QueryRow(func(row pgx.Row) error { return row.Scan(&user, &tenant) })
	batch.Queue(`SHOW transaction_read_only`).QueryRow(func(row pgx.Row) error { return row.Scan(&readOnly) })
	batch.Queue(`SELECT count(*) FROM widgets`).QueryRow(func(row pgx.Row) error { return row.Scan(&own) })
	batch.Queue(`SELECT count(*) FROM widgets WHERE tenant_id = $1`, string(b)).QueryRow(func(row pgx.Row) error { return row.Scan(&other) })
	batch.Queue(`SELECT count(*) FROM widgets WHERE id = $1`, otherPK).QueryRow(func(row pgx.Row) error { return row.Scan(&byPK) })
	if err := tdb.ReadOnlyBatch(tenancy.WithTenant(ctx, a), batch).Close(); err != nil {
		t.Fatalf("ReadOnlyBatch: %v", err)
	}
	if user != "tenant_app" || tenant != string(a) || readOnly != "on" {
		t.Fatalf("the batch ran as %q for tenant %q with transaction_read_only %s, want tenant_app for %q, on", user, tenant, readOnly, a)
	}
	if own != 1 || other != 0 || byPK != 0 {
		t.Fatalf("tenant a counted %d of its own widgets, %d of b's and %d by b's key, want 1, 0 and 0", own, other, byPK)
	}
	if n, q := rt.batches.Load(), rt.queries.Load(); n != 1 || q != 0 {
		t.Fatalf("the batch took %d batches and %d lone queries, want one round trip", n, q)
	}
}

func TestReadOnlyBatchEndsWithTheBatch(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	a := uniqueTenant(t, "a")
	tdb, pool, _ := singleConnDB(t)
	tctx := tenancy.WithTenant(ctx, a)

	refused := &pgx.Batch{}
	refused.Queue(`INSERT INTO widgets (tenant_id, name) VALUES ($1, 'written')`, string(a))
	requireSQLState(t, tdb.ReadOnlyBatch(tctx, refused).Close(), readOnlyTx, "insert in a read-only batch")
	if err := tdb.ReadOnlyBatch(tctx, &pgx.Batch{}).Close(); err != nil {
		t.Fatalf("ReadOnlyBatch: %v", err)
	}

	var user, tenant, readOnly string
	if err := pool.QueryRow(ctx, scopeOf+`, current_setting('transaction_read_only')`).Scan(&user, &tenant, &readOnly); err != nil {
		t.Fatal(err)
	}
	if user != loginRole || tenant != "" || readOnly != "off" {
		t.Fatalf("after the read-only batches the connection runs as %q with tenant %q and transaction_read_only %s, want the bare login, none, off", user, tenant, readOnly)
	}

	write := &pgx.Batch{}
	write.Queue(`INSERT INTO widgets (tenant_id, name) VALUES ($1, 'kept')`, string(a))
	if err := tdb.Batch(tctx, write).Close(); err != nil {
		t.Fatalf("a Batch on the connection a read-only batch used: %v", err)
	}
}

func TestCentralReadOnlyBatchSeesEveryTenantAndRefusesAWrite(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	a, b := uniqueTenant(t, "a"), uniqueTenant(t, "b")
	insertWidget(ctx, t, a, "a1")
	insertWidget(ctx, t, b, "b1")

	var user string
	var n int64
	batch := &pgx.Batch{}
	batch.Queue(`SELECT current_user`).QueryRow(func(row pgx.Row) error { return row.Scan(&user) })
	batch.Queue(`SELECT count(*) FROM widgets WHERE tenant_id IN ($1, $2)`, string(a), string(b)).
		QueryRow(func(row pgx.Row) error { return row.Scan(&n) })
	if err := db.CentralReadOnlyBatch(ctx, batch).Close(); err != nil {
		t.Fatalf("CentralReadOnlyBatch: %v", err)
	}
	if user != "tenant_admin" || n != 2 {
		t.Fatalf("CentralReadOnlyBatch ran as %q and saw %d widgets, want tenant_admin and 2", user, n)
	}

	write := &pgx.Batch{}
	write.Queue(`DELETE FROM widgets WHERE tenant_id = $1`, string(a))
	requireSQLState(t, db.CentralReadOnlyBatch(ctx, write).Close(), readOnlyTx, "delete in a central read-only batch")
}

// TestCentralReadOnlyBatchOnTheCentralPool: the central pool's login can
// write to widgets and its scope sets no role, so the read-only mode is
// all that stands between this batch and the row.
func TestCentralReadOnlyBatchOnTheCentralPool(t *testing.T) {
	requireDB(t)
	ctx := t.Context()
	a := uniqueTenant(t, "a")
	insertWidget(ctx, t, a, "a1")
	cdb := tenancy.New(appPool, tenancy.Config{}, tenancy.WithCentralPool(centralPool(t)))

	var user string
	var n int64
	read := &pgx.Batch{}
	read.Queue(`SELECT current_user`).QueryRow(func(row pgx.Row) error { return row.Scan(&user) })
	read.Queue(`SELECT count(*) FROM widgets WHERE tenant_id = $1`, string(a)).QueryRow(func(row pgx.Row) error { return row.Scan(&n) })
	if err := cdb.CentralReadOnlyBatch(ctx, read).Close(); err != nil {
		t.Fatalf("CentralReadOnlyBatch: %v", err)
	}
	if user != centralLogin || n != 1 {
		t.Fatalf("CentralReadOnlyBatch ran as %q and saw %d widgets, want %q and 1", user, n, centralLogin)
	}

	write := &pgx.Batch{}
	write.Queue(`DELETE FROM widgets WHERE tenant_id = $1`, string(a))
	requireSQLState(t, cdb.CentralReadOnlyBatch(ctx, write).Close(), readOnlyTx, "delete in a read-only batch on the central pool")
	if got := centralCount(ctx, t, a); got != 1 {
		t.Fatalf("the tenant has %d widgets after the refused delete, want 1", got)
	}
}
