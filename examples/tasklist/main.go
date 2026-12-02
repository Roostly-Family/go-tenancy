// Command tasklist is a complete multi-tenant service in one directory:
// the reference schema as a migration, the login-and-picker flow,
// membership-checked middleware, repositories that require a tenanted
// transaction, central administration across tenants, and a
// ForEachTenant background job.
//
// Start a database and run it (migrations use the admin DSN once; the
// service itself connects as the unprivileged application role). Any free
// port works; 55433 is used here:
//
//	docker run --rm -d --name tasklist-pg -p 55433:5432 \
//	    -e POSTGRES_PASSWORD=postgres postgres:17-alpine
//	ADMIN_DATABASE_URL=postgres://postgres:postgres@localhost:55433/postgres \
//	DATABASE_URL=postgres://app_user:app_user@localhost:55433/postgres \
//	    go run ./examples/tasklist
//
// Then:
//
//	curl -i -c jar -L 'localhost:8080/sso/login?hint=alice'
//	   → follows the whole SSO handshake and lands on /me:
//	     alice's tenants, acme and globex
//	curl -b jar -c jar -X POST 'localhost:8080/tenants/select?tenant=acme'
//	curl -b jar -X POST localhost:8080/tasks -d '{"title":"write the docs"}'
//	curl -b jar localhost:8080/tasks
//
// Carol belongs to globex only: selecting acme answers 404, and Acme's
// task ids are indistinguishable from nonexistent ones. The central
// routes are for operators — OPERATORS, a comma-separated list, "ops" by
// default — and answer anyone else with 404:
//
//	curl -i -c ops -L 'localhost:8080/sso/login?hint=ops'
//	curl -b ops localhost:8080/admin/stats
//
// BASE_URL says where the service is reached (http://localhost:8080 by
// default); the SSO handshake is built from it, and an https base URL
// makes every cookie Secure.
package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Roostly-Family/go-tenancy"
)

func main() {
	ctx := context.Background()

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Fatal("DATABASE_URL is required: the application's connection, as the unprivileged role (app_user)")
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		log.Fatalf("connect: %v", err)
	}
	defer pool.Close()

	db := tenancy.New(pool, tenancy.Config{})

	// One-time schema setup with more privileges than the runtime role.
	// In production this is your migration step, not a server boot flag.
	if admin := os.Getenv("ADMIN_DATABASE_URL"); admin != "" {
		adminPool, err := pgxpool.New(ctx, admin)
		if err != nil {
			log.Fatalf("connect admin: %v", err)
		}
		if err := migrate(ctx, adminPool, "app_user"); err != nil {
			log.Fatalf("migrate: %v", err)
		}
		if err := seedIfEmpty(ctx, adminPool); err != nil {
			log.Fatalf("seed: %v", err)
		}
		adminPool.Close()
	}

	// The loud startup check: if the database does not enforce tenancy,
	// refuse to serve.
	if err := verifyAtStartup(ctx, db); err != nil {
		log.Fatalf("tenancy is not enforced: %v", err)
	}

	base := os.Getenv("BASE_URL")
	if base == "" {
		base = "http://localhost:8080"
	}
	operators := []string{"ops"}
	if list := os.Getenv("OPERATORS"); list != "" {
		operators = strings.Split(list, ",")
	}
	srv := newServer(db, &TaskStore{db: db}, newSSO(base), serverConfig{BaseURL: base, Operators: operators})

	// Timeouts, so a slow or idle client cannot hold a connection open.
	httpServer := &http.Server{
		Addr:              ":8080",
		Handler:           srv.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	log.Println("tasklist listening on :8080")
	log.Fatal(httpServer.ListenAndServe())
}

// startupCheck is what the service verifies at startup: the loud startup
// check, and it takes the table list from the catalog rather than naming
// tables: one a later migration adds without protection is reported too.
// The control plane holds no tenant rows and is listed as shared;
// everything else is held to every check.
var startupCheck = tenancy.VerifyOptions{
	Shared: []string{"tenants", "members"},
}

func verifyAtStartup(ctx context.Context, db *tenancy.DB) error {
	return db.VerifyAll(ctx, startupCheck)
}
