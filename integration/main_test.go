package tenancy_test

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Roostly-Family/go-tenancy"
	"github.com/Roostly-Family/go-tenancy/tenancytest"
)

// The package's integration tests run on the harness it ships: one
// tenancytest database, shared by the package's tests and opened by the
// first test that needs it. The fake-based unit tests in the same binary
// need none, so `go test -short` runs them without Docker.
//
// The schema is the README's reference schema for one table, widgets,
// built from the same functions the README's SQL comes from.
func schemaStatements() []string {
	return append([]string{
		`CREATE TABLE widgets (
			id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			tenant_id text NOT NULL,
			name text NOT NULL
		)`,
		`CREATE INDEX widgets_tenant_idx ON widgets (tenant_id, id)`,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON widgets TO tenant_app`,
		`GRANT SELECT ON widgets TO tenant_admin`,
	}, tenancy.ProtectTableSQL(tenancy.Config{}, loginRole, "widgets")...)
}

// loginRole is the role the harness connects as: the login of the
// reference schema.
const loginRole = tenancytest.Login

var (
	harness   *tenancytest.DB
	db        *tenancy.DB
	appPool   *pgxpool.Pool
	superPool *pgxpool.Pool
	superDSN  string
	appDSN    string

	openOnce  sync.Once
	openErr   error
	closeOnce func()
)

func TestMain(m *testing.M) {
	code := m.Run()
	if closeOnce != nil {
		closeOnce()
	}
	os.Exit(code)
}

// requireDB opens the shared test database on first use. Under -short an
// integration test is skipped, which is what lets the unit tests run
// without Docker. Otherwise an unusable database fails the test: the
// isolation proof is the core of this suite, and a skipped proof reads as
// a passed one.
func requireDB(tb testing.TB) {
	tb.Helper()
	if testing.Short() {
		tb.Skip("integration test: skipped under -short")
	}
	openOnce.Do(func() {
		var h *tenancytest.DB
		h, closeOnce, openErr = tenancytest.Open(context.Background(), tenancy.Config{})
		if openErr != nil {
			return
		}
		for _, stmt := range schemaStatements() {
			if _, err := h.Super.Exec(context.Background(), stmt); err != nil {
				openErr = fmt.Errorf("apply test schema %.60q...: %w", stmt, err)
				return
			}
		}
		harness, db, appPool, superPool = h, h.DB, h.Pool, h.Super
		superDSN, appDSN = h.SuperDSN, h.LoginDSN
	})
	if openErr != nil {
		tb.Fatalf("test database unavailable: %v (start Docker, or set TEST_DATABASE_URL to a server the suite may create roles and databases on)", openErr)
	}
}

// withCredentials rewrites the DSN's user and password, keeping host, port,
// database, and parameters.
func withCredentials(dsn, user, password string) string {
	u, err := url.Parse(dsn)
	if err != nil {
		log.Fatalf("parse DSN %q: %v", dsn, err)
	}
	u.User = url.UserPassword(user, password)
	return u.String()
}
