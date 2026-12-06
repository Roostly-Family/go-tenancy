package tenancy

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Batch sends b in one round trip, scoped to the tenant in ctx: the scope
// statement Tx begins with, then b's queries, all in the implicit
// transaction PostgreSQL runs a pipeline in until its Sync. The scope is
// transaction-local, as in Tx, so it ends with the batch: it commits when
// every query succeeds, and nothing persists when one fails.
//
// Read the results as from pgx's SendBatch, in queue order or through the
// callbacks QueuedQuery.Query, QueryRow and Exec register, and always call
// Close. A batch is for work that needs no Go logic between its
// statements. A transaction that must read, decide, then write belongs in
// Tx.
//
// b must not begin a transaction of its own (pgx.Batch.BeginTx, or a
// queued BEGIN): the results fail with an error. Batch fails with
// ErrNoTenant, without touching the database, when ctx carries no tenant.
// The AfterBegin and BeforeCommit hooks take a transaction that a batch
// does not have, so a DB with either set refuses batches; Done runs when
// the results are closed.
func (db *DB) Batch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	tenant, err := FromContext(ctx)
	if err != nil {
		return pgx.FailedBatchResults(b, err)
	}
	return db.sendScoped(ctx, Scope{Tenant: tenant, Role: db.cfg.TenantRole}, false, b)
}

// ReadOnlyBatch sends b as Batch does, in a read-only transaction: the
// scope statement also turns transaction_read_only on, so PostgreSQL
// refuses a write the batch queues (SQLSTATE 25006) on top of the
// row-level security checks, and the round trip stays one. Use it for a
// batch that is meant only to read, where a write would be a bug.
//
// No statement of the batch can take the mode off: PostgreSQL refuses to
// turn a transaction read-write once it has run a query, and the scope
// statement is one. Read-only is PostgreSQL's meaning of it: a statement
// may still write to a temporary table, and a function may still have
// effects outside the database.
func (db *DB) ReadOnlyBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	tenant, err := FromContext(ctx)
	if err != nil {
		return pgx.FailedBatchResults(b, err)
	}
	return db.sendScoped(ctx, Scope{Tenant: tenant, Role: db.cfg.TenantRole}, true, b)
}

// CentralBatch sends b in one round trip under the central scope, as
// Batch does under a tenant's: the central role (or, with
// WithCentralPool, that pool's login), then b's queries, in one implicit
// transaction. Everything Central says about the rows it sees applies.
func (db *DB) CentralBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	return db.sendScoped(ctx, Scope{Role: db.cfg.CentralRole, Central: true}, false, b)
}

// CentralReadOnlyBatch sends b as CentralBatch does, in a read-only
// transaction, as ReadOnlyBatch does for a tenant: a report across
// tenants that must not write.
func (db *DB) CentralReadOnlyBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	return db.sendScoped(ctx, Scope{Role: db.cfg.CentralRole, Central: true}, true, b)
}

// errBatchHooks refuses a batch on a DB whose hooks need a transaction.
var errBatchHooks = errors.New("tenancy: batch: the AfterBegin and BeforeCommit hooks need a transaction, which a batch does not have: use Tx or Central")

// sendScoped queues the scope statement ahead of b's queries, sends them
// as one batch and hands back the results positioned at b's first query.
// A readOnly batch's scope statement also makes its transaction
// read-only.
func (db *DB) sendScoped(ctx context.Context, scope Scope, readOnly bool, b *pgx.Batch) pgx.BatchResults {
	h := db.opts.hooks
	done := func(err error) {
		if h.Done != nil {
			h.Done(ctx, scope, err)
		}
	}
	fail := func(err error) pgx.BatchResults {
		done(err)
		return pgx.FailedBatchResults(b, err)
	}
	if h.AfterBegin != nil || h.BeforeCommit != nil {
		return fail(errBatchHooks)
	}
	if len(b.QueuedQueries) > 0 && beginsTx(b.QueuedQueries[0].SQL) {
		return fail(errors.New("tenancy: batch: the batch begins a transaction of its own; queue only its statements"))
	}
	settings, err := db.settingsFor(ctx)
	if err != nil {
		return fail(err)
	}
	sql, args := db.scopeStatement(scope, settings, readOnly)
	if sql == "" {
		return &scopedBatchResults{BatchResults: db.poolFor(scope).SendBatch(ctx, b), done: done}
	}
	queries := make([]*pgx.QueuedQuery, 0, len(b.QueuedQueries)+1)
	queries = append(queries, &pgx.QueuedQuery{SQL: sql, Arguments: args})
	queries = append(queries, b.QueuedQueries...)
	br := db.poolFor(scope).SendBatch(ctx, &pgx.Batch{QueuedQueries: queries})
	if _, err := br.Exec(); err != nil {
		_ = br.Close()
		return fail(fmt.Errorf("tenancy: batch: set scope (role %q): %w", scope.Role, err))
	}
	return &scopedBatchResults{BatchResults: br, done: done}
}

// beginsTx reports whether sql begins a transaction, as pgx's BeginTx and
// a queued BEGIN or START TRANSACTION do.
func beginsTx(sql string) bool {
	s := strings.ToLower(strings.TrimSpace(sql))
	return strings.HasPrefix(s, "begin") || strings.HasPrefix(s, "start")
}

// scopedBatchResults are a scoped batch's results past the scope
// statement. Close reports the outcome to the Done hook, once.
type scopedBatchResults struct {
	pgx.BatchResults
	done   func(error)
	closed bool
}

// Close implements pgx.BatchResults.
func (br *scopedBatchResults) Close() error {
	err := br.BatchResults.Close()
	if !br.closed {
		br.closed = true
		br.done(err)
	}
	return err
}
