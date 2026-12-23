package river_test

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"

	"github.com/Roostly-Family/go-tenancy"
	"github.com/Roostly-Family/go-tenancy/tenancytest"
)

type SendEmailArgs struct {
	TenantID tenancy.TenantID `json:"tenant_id"`
	UserID   int64            `json:"user_id"`
}

func (SendEmailArgs) Kind() string { return "send_email" }

func TestRiverEnqueueInsideTenantTx(t *testing.T) {
	h := tenancytest.New(t)
	ctx := t.Context()

	driver := riverpgxv5.New(h.Super)
	migrator, err := rivermigrate.New(driver, nil)
	if err != nil {
		t.Fatalf("rivermigrate.New: %v", err)
	}
	if _, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		t.Fatalf("river migrate up: %v", err)
	}

	client, err := river.NewClient(riverpgxv5.New(nil), &river.Config{})
	if err != nil {
		t.Fatalf("river.NewClient: %v", err)
	}

	// Without a grant on river_job, enqueueing inside db.Tx fails with 42501.
	tctx := tenancy.WithTenant(ctx, "acme")
	err = h.Tx(tctx, func(tx tenancy.Tx) error {
		_, err := client.InsertTx(tctx, tx, SendEmailArgs{TenantID: tx.Tenant(), UserID: 7}, nil)
		return err
	})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("InsertTx before grant = %v, want SQLSTATE 42501", err)
	}

	// Granting river_job access to the tenant role allows transactional enqueue.
	h.ExecSuper(t, `GRANT SELECT, INSERT, UPDATE, DELETE ON river_job TO `+tenancy.DefaultTenantRole)
	h.ExecSuper(t, `GRANT USAGE, SELECT ON SEQUENCE river_job_id_seq TO `+tenancy.DefaultTenantRole)
	if err := h.Tx(tctx, func(tx tenancy.Tx) error {
		_, err := client.InsertTx(tctx, tx, SendEmailArgs{TenantID: tx.Tenant(), UserID: 7}, nil)
		return err
	}); err != nil {
		t.Fatalf("InsertTx after grant failed: %v", err)
	}
}
