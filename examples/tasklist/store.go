package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Roostly-Family/go-tenancy"
)

// ErrNotFound is returned when a task id does not exist — which, under
// RLS, includes every other tenant's task ids.
var ErrNotFound = errors.New("task not found")

// TaskStore is the repository. Its tenant-scoped methods take tenancy.Tx,
// not pgx.Tx: it is a compile error to pass a tenantless or central
// transaction where a tenanted one is required. The central methods run
// their own transactions through tenancy.DB.
type TaskStore struct {
	db *tenancy.DB
}

type Task struct {
	ID     int64  `json:"id"`
	Tenant string `json:"tenant"`
	Title  string `json:"title"`
	Done   bool   `json:"done"`
}

type Tenant struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type TenantStats struct {
	Tenant string `json:"tenant"`
	Open   int64  `json:"open"`
	Done   int64  `json:"done"`
}

// Create inserts a task for the transaction's tenant: tx.Tenant() carries
// the identity, so no WHERE clause can be forgotten.
func (s *TaskStore) Create(ctx context.Context, tx tenancy.Tx, title string) (Task, error) {
	t := Task{Title: title, Tenant: string(tx.Tenant())}
	err := tx.QueryRow(ctx,
		`INSERT INTO tasks (tenant_id, title) VALUES ($1, $2) RETURNING id, done`,
		string(tx.Tenant()), title).Scan(&t.ID, &t.Done)
	return t, err
}

// List returns the transaction's tenant's tasks. No tenant filter in the
// SQL: the database scopes it.
func (s *TaskStore) List(ctx context.Context, tx tenancy.Tx) ([]Task, error) {
	rows, err := tx.Query(ctx, `SELECT id, tenant_id, title, done FROM tasks ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	tasks := []Task{} // encode as [] rather than null
	for rows.Next() {
		var t Task
		if err := rows.Scan(&t.ID, &t.Tenant, &t.Title, &t.Done); err != nil {
			return nil, err
		}
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}

// Complete marks a task done. An id from another tenant updates zero rows
// and reads as not found.
func (s *TaskStore) Complete(ctx context.Context, tx tenancy.Tx, id int64) error {
	tag, err := tx.Exec(ctx, `UPDATE tasks SET done = true WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// TenantsForUser is the picker's data source: a central query across the
// membership table.
func (s *TaskStore) TenantsForUser(ctx context.Context, user string) ([]Tenant, error) {
	var tenants []Tenant
	err := s.db.Central(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx,
			`SELECT t.id, t.name FROM tenants t
			 JOIN members m ON m.tenant_id = t.id
			 WHERE m.user_id = $1 ORDER BY t.id`, user)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var t Tenant
			if err := rows.Scan(&t.ID, &t.Name); err != nil {
				return err
			}
			tenants = append(tenants, t)
		}
		return rows.Err()
	})
	return tenants, err
}

// IsMember answers the membership question both the picker and the
// middleware ask: an active membership in an active tenant.
func (s *TaskStore) IsMember(ctx context.Context, user string, tenant tenancy.TenantID) (bool, error) {
	var member bool
	err := s.db.Central(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx,
			`SELECT EXISTS (
				SELECT 1 FROM members m
				JOIN tenants t ON t.id = m.tenant_id
				WHERE m.user_id = $1 AND m.tenant_id = $2 AND t.status = 'active'
			)`,
			user, string(tenant)).Scan(&member)
	})
	return member, err
}

// IsActive reports whether tenant exists and has status 'active'.
func (s *TaskStore) IsActive(ctx context.Context, tenant tenancy.TenantID) (bool, error) {
	var active bool
	err := s.db.Central(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM tenants WHERE id = $1 AND status = 'active')`,
			string(tenant)).Scan(&active)
	})
	return active, err
}

// checkMembership is what the tenancy.Validating hook asks: whether user,
// whom the auth middleware signed in, belongs to the tenant, before the
// tenant reaches the database. A refusal wraps tenancy.ErrTenantDenied, which
// the middleware answers with the uniform 404; a failed lookup is
// returned as it is, and answered with a 500.
func (s *TaskStore) checkMembership(ctx context.Context, user string, id tenancy.TenantID) error {
	member, err := s.IsMember(ctx, user, id)
	if err != nil {
		return err
	}
	if !member {
		return fmt.Errorf("user %q is not a member of tenant %q: %w", user, id, tenancy.ErrTenantDenied)
	}
	return nil
}

// Stats aggregates every tenant in one central query.
func (s *TaskStore) Stats(ctx context.Context) ([]TenantStats, error) {
	var stats []TenantStats
	err := s.db.Central(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx,
			`SELECT tenant_id,
			        count(*) FILTER (WHERE NOT done),
			        count(*) FILTER (WHERE done)
			 FROM tasks GROUP BY tenant_id ORDER BY tenant_id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var st TenantStats
			if err := rows.Scan(&st.Tenant, &st.Open, &st.Done); err != nil {
				return err
			}
			stats = append(stats, st)
		}
		return rows.Err()
	})
	return stats, err
}

// RemindAll is the background-job shape: the tenant list comes from a
// central query, then ForEachTenant visits each tenant in its own
// transaction.
func (s *TaskStore) RemindAll(ctx context.Context) (map[string]int64, error) {
	var ids []tenancy.TenantID
	err := s.db.Central(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id FROM tenants ORDER BY id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, tenancy.TenantID(id))
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	open := map[string]int64{}
	err = s.db.ForEachTenant(ctx, ids, func(ctx context.Context, tx tenancy.Tx) error {
		var n int64
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE NOT done`).Scan(&n); err != nil {
			return err
		}
		open[string(tx.Tenant())] = n
		return nil
	})
	return open, err
}
