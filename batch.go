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
		return failedBatch(b, err)
	}
	if err := db.checkTenantGuard(ctx, tenant); err != nil {
		return failedBatch(b, err)
	}
	return db.sendScoped(ctx, Scope{Tenant: tenant, Role: db.cfg.TenantRole}, false, b)
}

// ReadOnlyBatch sends b as Batch does, in a read-only transaction and
// still in one round trip: PostgreSQL refuses a write the batch queues
// (SQLSTATE 25006), and the batch cannot turn the mode off. Use it for a
// batch that is meant only to read.
func (db *DB) ReadOnlyBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	tenant, err := FromContext(ctx)
	if err != nil {
		return failedBatch(b, err)
	}
	if err := db.checkTenantGuard(ctx, tenant); err != nil {
		return failedBatch(b, err)
	}
	return db.sendScoped(ctx, Scope{Tenant: tenant, Role: db.cfg.TenantRole}, true, b)
}

// CentralBatch sends b in one round trip under the central scope, as
// Batch does under a tenant's: the central role (or, with
// WithCentralPool, that pool's login), then b's queries, in one implicit
// transaction. Everything Central says about the rows it sees applies.
func (db *DB) CentralBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	if err := db.checkCentralGate(ctx); err != nil {
		return failedBatch(b, err)
	}
	return db.sendScoped(ctx, Scope{Role: db.cfg.CentralRole, Central: true}, false, b)
}

// CentralReadOnlyBatch is ReadOnlyBatch for the central scope.
func (db *DB) CentralReadOnlyBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	if err := db.checkCentralGate(ctx); err != nil {
		return failedBatch(b, err)
	}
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
		return failedBatch(b, err)
	}
	if b == nil {
		return fail(errors.New("tenancy: batch: nil batch"))
	}
	if h.AfterBegin != nil || h.BeforeCommit != nil {
		return fail(errBatchHooks)
	}
	for _, q := range b.QueuedQueries {
		if q != nil && hasTxControl(q.SQL) {
			return fail(errors.New("tenancy: batch: the batch contains transaction-control SQL; queue only its statements"))
		}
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
		if scope.Role == "" {
			return fail(fmt.Errorf("tenancy: batch: set scope (central pool): %w", err))
		}
		return fail(fmt.Errorf("tenancy: batch: set scope (role %q): %w", scope.Role, err))
	}
	return &scopedBatchResults{BatchResults: br, done: done}
}

// hasTxControl reports whether any top-level statement in sql starts with a
// PostgreSQL transaction-control keyword, skipping whitespace, comments,
// quoted strings/identifiers, and dollar-quoted bodies.
func hasTxControl(sql string) bool {
	s := sql
	for {
		s = stripLeadingComments(s)
		if s == "" {
			return false
		}
		if startsWithTxControl(s) {
			return true
		}
		next := skipToNextStatement(s)
		if next == "" {
			return false
		}
		s = next
	}
}

func startsWithTxControl(s string) bool {
	end := 0
	for end < len(s) && ((s[end] >= 'a' && s[end] <= 'z') || (s[end] >= 'A' && s[end] <= 'Z')) {
		end++
	}
	if end == 0 {
		return false
	}
	switch strings.ToLower(s[:end]) {
	case "begin", "start", "commit", "end", "rollback", "abort", "prepare":
		return end == len(s) || s[end] == ';' || s[end] == ' ' || s[end] == '\t' || s[end] == '\n' || s[end] == '\r' || s[end] == '\f' || s[end] == '\v' || s[end] == '/' || s[end] == '-'
	}
	return false
}

// skipToNextStatement advances past the next top-level semicolon, ignoring
// semicolons inside comments, single/double quotes, and dollar-quoted text.
func skipToNextStatement(s string) string {
	for i := 0; i < len(s); {
		switch s[i] {
		case ';':
			return s[i+1:]
		case '\'':
			i = skipQuoted(s, i, '\'')
		case '"':
			i = skipQuoted(s, i, '"')
		case '-':
			if i+1 < len(s) && s[i+1] == '-' {
				if nl := strings.IndexByte(s[i+2:], '\n'); nl >= 0 {
					i = i + 2 + nl + 1
					continue
				}
				return ""
			}
			i++
		case '/':
			if i+1 < len(s) && s[i+1] == '*' {
				depth := 1
				i += 2
				for i < len(s) && depth > 0 {
					switch {
					case i+1 < len(s) && s[i] == '/' && s[i+1] == '*':
						depth++
						i += 2
					case i+1 < len(s) && s[i] == '*' && s[i+1] == '/':
						depth--
						i += 2
					default:
						i++
					}
				}
				continue
			}
			i++
		case '$':
			if tag := dollarQuoteTag(s[i:]); tag != "" {
				if closeIdx := strings.Index(s[i+len(tag):], tag); closeIdx >= 0 {
					i = i + len(tag) + closeIdx + len(tag)
					continue
				}
				return ""
			}
			i++
		default:
			i++
		}
	}
	return ""
}

func skipQuoted(s string, start int, quote byte) int {
	for i := start + 1; i < len(s); i++ {
		if s[i] == quote {
			if i+1 < len(s) && s[i+1] == quote {
				i++
				continue
			}
			return i + 1
		}
	}
	return len(s)
}

func dollarQuoteTag(s string) string {
	if len(s) < 2 || s[0] != '$' {
		return ""
	}
	if s[1] == '$' {
		return "$$"
	}
	if (s[1] < 'a' || s[1] > 'z') && (s[1] < 'A' || s[1] > 'Z') && s[1] != '_' {
		return ""
	}
	for i := 2; i < len(s); i++ {
		c := s[i]
		if c == '$' {
			return s[:i+1]
		}
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return ""
		}
	}
	return ""
}

func stripLeadingComments(s string) string {
	for {
		s = strings.TrimLeft(s, " \t\n\r\f\v")
		switch {
		case strings.HasPrefix(s, "--"):
			if i := strings.IndexByte(s, '\n'); i >= 0 {
				s = s[i+1:]
				continue
			}
			return ""
		case strings.HasPrefix(s, "/*"):
			depth := 1
			i := 2
			for i < len(s) && depth > 0 {
				switch {
				case i+1 < len(s) && s[i] == '/' && s[i+1] == '*':
					depth++
					i += 2
				case i+1 < len(s) && s[i] == '*' && s[i+1] == '/':
					depth--
					i += 2
				default:
					i++
				}
			}
			if depth > 0 {
				return ""
			}
			s = s[i:]
		default:
			return s
		}
	}
}

func failedBatch(b *pgx.Batch, err error) pgx.BatchResults {
	if b == nil {
		b = &pgx.Batch{}
	}
	return pgx.FailedBatchResults(b, err)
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
