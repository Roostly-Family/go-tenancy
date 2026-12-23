//lint:file-ignore U1000 README snippets are compiled and matched verbatim, not called.
package tenancy_test

// The README's Go snippets, compiled. Each function's body, one tab
// dedented, is a block of the README verbatim: TestReadmeSnippetsCompile
// fails when the two drift apart. The functions are never run; the
// declarations at the bottom stand in for the application around them.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Roostly-Family/go-tenancy"
)

func snippetSetup(ctx context.Context) *tenancy.DB {
	pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		log.Fatal(err)
	}
	db := tenancy.New(pool, tenancy.Config{})
	return db
}

func snippetConfig(pool *pgxpool.Pool) *tenancy.DB {
	db := tenancy.New(pool, tenancy.Config{
		Setting:     "my.tenant",    // default "app.tenant_id"
		TenantRole:  "tenant_app",   // default "tenant_app"
		CentralRole: "tenant_admin", // default "tenant_admin"
	})
	return db
}

func snippetMiddleware(db *tenancy.DB, mux *http.ServeMux) {
	tenantScoped := tenancy.Middleware(
		tenancy.Validating(
			tenancy.Cookie("tenant"), // set by your tenant picker
			func(ctx context.Context, id tenancy.TenantID) error {
				// One Central query. A refusal wraps tenancy.ErrTenantDenied;
				// pgx.ErrNoRows from the lookup refuses as it is.
				return assertMembership(ctx, db, userFrom(ctx), id)
			},
		),
	)(authenticatedRoutes(db))

	mux.Handle("/api/", tenantScoped)
}

func snippetMiddlewareOptions(db *tenancy.DB, resolver tenancy.Resolver) func(http.Handler) http.Handler {
	tenantScoped := tenancy.MiddlewareWithOptions(tenancy.MiddlewareOptions{
		OnError: func(w http.ResponseWriter, r *http.Request, err error) {
			slog.ErrorContext(r.Context(), "resolving the tenant", "err", err)
			http.Error(w, "server error", http.StatusInternalServerError)
		},
	}, resolver)
	return tenantScoped
}

func snippetAssertMembership(ctx context.Context, db *tenancy.DB, user string, id tenancy.TenantID) error {
	return db.Central(ctx, func(tx pgx.Tx) error {
		var one int
		return tx.QueryRow(ctx,
			`SELECT 1 FROM members WHERE user_id = $1 AND tenant_id = $2`,
			user, string(id)).Scan(&one) // pgx.ErrNoRows: not a member, the uniform 404
	})
}

type InvoiceRepo struct{}

type Invoice struct {
	ID     int64
	Number string
}

func (r *InvoiceRepo) List(ctx context.Context, tx tenancy.Tx) ([]Invoice, error) {
	rows, err := tx.Query(ctx, `SELECT id, number FROM invoices ORDER BY number`)
	if err != nil {
		return nil, err
	}
	// The database has already filtered to the request's tenant.
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Invoice])
}

func snippetReadOnly(ctx context.Context, db *tenancy.DB, repo *InvoiceRepo) error {
	var invoices []Invoice
	err := db.TxWithOptions(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx tenancy.Tx) error {
		var err error
		invoices, err = repo.List(ctx, tx)
		return err
	})
	_ = invoices
	return err
}

func snippetBackground(ctx context.Context, db *tenancy.DB, job Job) error {
	ctx = tenancy.WithTenant(ctx, tenancy.TenantID(job.TenantID))
	err := db.Tx(ctx, func(tx tenancy.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE invoices SET paid = true WHERE id = $1`, job.InvoiceID)
		return err
	})
	return err
}

func snippetScope(ctx context.Context, pool *pgxpool.Pool, db *tenancy.DB) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)           // no-op once committed
	scoped, err := db.Scope(ctx, tx) // reads the tenant from ctx
	if err != nil {
		return err
	}
	_ = scoped // run tenant queries through scoped
	return tx.Commit(ctx)
}

func snippetCentral(ctx context.Context, db *tenancy.DB, userID string) ([]string, error) {
	var tenants []string
	err := db.Central(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx,
			`SELECT coalesce(array_agg(t.id ORDER BY t.id), '{}') FROM tenants t
			 JOIN members m ON m.tenant_id = t.id
			 WHERE m.user_id = $1`, userID).Scan(&tenants)
	})
	return tenants, err
}

type List struct {
	ID   int64
	Name string
}

func snippetBatch(ctx context.Context, db *tenancy.DB) ([]List, error) {
	var lists []List
	batch := &pgx.Batch{}
	batch.Queue(`SELECT id, name FROM lists ORDER BY name LIMIT 25`).Query(func(rows pgx.Rows) error {
		var err error
		lists, err = pgx.CollectRows(rows, pgx.RowToStructByPos[List])
		return err
	})
	err := db.ReadOnlyBatch(ctx, batch).Close() // Batch for one that writes
	return lists, err
}

func snippetForEachTenant(ctx context.Context, db *tenancy.DB, tenantIDs []tenancy.TenantID, mailer Mailer) error {
	err := db.ForEachTenant(ctx, tenantIDs, func(ctx context.Context, tx tenancy.Tx) error {
		return sendInvoices(ctx, tx, mailer) // ctx already carries the tenant
	})
	return err
}

func snippetOptions(pool *pgxpool.Pool) *tenancy.DB {
	db := tenancy.New(pool, tenancy.Config{},
		// Set beside the tenant, in the same statement: policies, triggers
		// and audit tables read them with current_setting.
		tenancy.WithSettings(func(ctx context.Context) []tenancy.Setting {
			return []tenancy.Setting{{Name: "app.user_id", Value: userFrom(ctx)}}
		}),
		tenancy.WithHooks(tenancy.Hooks{
			Done: func(ctx context.Context, s tenancy.Scope, err error) {
				slog.DebugContext(ctx, "transaction", "tenant", s.Tenant, "central", s.Central, "err", err)
			},
		}),
	)
	return db
}

func snippetVerifyAll(ctx context.Context, db *tenancy.DB) {
	if err := db.VerifyAll(ctx, tenancy.VerifyOptions{
		Shared: []string{"tenants", "members"}, // tables that hold no tenant rows
	}); err != nil {
		log.Fatalf("tenancy is not enforced: %v", err)
	}
}

func snippetVerifyOptions(ctx context.Context, db *tenancy.DB) error {
	err := db.VerifyAll(ctx, tenancy.VerifyOptions{
		Shared:       []string{"tenants", "members"},
		TenantColumn: "org_id", // the probes read it; default tenant_id
		// A policy that reads the setting through a function of its own:
		// report it, but do not fail on it.
		Severity: map[tenancy.Check]tenancy.Severity{
			tenancy.CheckPolicyUsing: tenancy.SeverityWarning,
		},
		Rules: []tenancy.Rule{{
			Check: "created_at_column",
			Run: func(ctx context.Context, c *tenancy.Catalog, tx pgx.Tx, emit func(tenancy.Finding)) error {
				for _, r := range c.Relations {
					if r.Kind == "table" && !r.Shared && !hasColumn(ctx, tx, r, "created_at") {
						emit(tenancy.Finding{Object: r.Name, Outcome: tenancy.OutcomeFail,
							Message: "table " + r.Name + " has no created_at column"})
					}
				}
				return nil
			},
		}},
	})
	return err
}

func snippetReport(ctx context.Context, db *tenancy.DB, opts tenancy.VerifyOptions) {
	report, err := db.VerifyAllWithReport(ctx, opts)
	if report != nil {
		encoded, _ := json.Marshal(report)
		archive(ctx, encoded) // whatever keeps evidence for you
	}
	if err != nil {
		log.Fatalf("tenancy is not enforced: %v", err)
	}
}

// What the snippets assume of the application around them.

type Job struct {
	TenantID  string
	InvoiceID int64
}

type Mailer interface{ Send(to, body string) error }

func assertMembership(ctx context.Context, db *tenancy.DB, user string, id tenancy.TenantID) error {
	return snippetAssertMembership(ctx, db, user, id)
}
func userFrom(context.Context) string                                         { return "" }
func authenticatedRoutes(*tenancy.DB) http.Handler                            { return http.NotFoundHandler() }
func sendInvoices(context.Context, tenancy.Tx, Mailer) error                  { return nil }
func hasColumn(context.Context, pgx.Tx, tenancy.CatalogRelation, string) bool { return true }
func archive(context.Context, []byte)                                         {}

func ExampleWithTenant() {
	ctx := tenancy.WithTenant(context.Background(), "acme")
	id, err := tenancy.FromContext(ctx)
	fmt.Println(id, err)
	// Output: acme <nil>
}

func ExampleConfig_Validate() {
	fmt.Println(tenancy.Config{}.Validate())
	fmt.Println(tenancy.Config{Setting: "role"}.Validate() != nil)
	// Output:
	// <nil>
	// true
}

func ExampleSubdomain() {
	r := httptest.NewRequest(http.MethodGet, "https://acme.example.com/invoices", nil)
	id, err := tenancy.Subdomain("example.com").ResolveTenant(r)
	fmt.Println(id, err)
	// Output: acme <nil>
}

func ExampleMiddleware() {
	handler := tenancy.Middleware(tenancy.Header("X-Tenant-ID"))(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id, _ := tenancy.FromContext(r.Context())
			fmt.Fprint(w, id)
		}),
	)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Tenant-ID", "acme")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	fmt.Println(rec.Code, rec.Body.String(), rec.Header().Get("Vary"))
	// Output: 200 acme X-Tenant-ID
}

func ExampleHeader() {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("X-Tenant-ID", "acme")
	id, err := tenancy.Header("X-Tenant-ID").ResolveTenant(r)
	fmt.Println(id, err)
	// Output: acme <nil>
}

func ExampleCookie() {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(&http.Cookie{Name: "tenant", Value: "acme"})
	id, err := tenancy.Cookie("tenant").ResolveTenant(r)
	fmt.Println(id, err)
	// Output: acme <nil>
}

func ExampleQueryParam() {
	r := httptest.NewRequest(http.MethodGet, "/?tenant=acme", nil)
	id, err := tenancy.QueryParam("tenant").ResolveTenant(r)
	fmt.Println(id, err)
	// Output: acme <nil>
}

func ExamplePathParam() {
	r := httptest.NewRequest(http.MethodGet, "/t/acme/tasks", nil)
	r.SetPathValue("tenant", "acme")
	id, err := tenancy.PathParam("tenant").ResolveTenant(r)
	fmt.Println(id, err)
	// Output: acme <nil>
}

func ExampleValidating() {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("X-Tenant-ID", "globex")
	res := tenancy.Validating(tenancy.Header("X-Tenant-ID"), func(_ context.Context, id tenancy.TenantID) error {
		if id != "acme" {
			return tenancy.ErrTenantDenied
		}
		return nil
	})
	_, err := res.ResolveTenant(r)
	fmt.Println(err == tenancy.ErrTenantDenied)
	// Output: true
}

func ExampleWithActor() {
	ctx := tenancy.WithActor(context.Background(), "staff-42")
	actor, ok := tenancy.ActorFromContext(ctx)
	fmt.Println(actor, ok)
	// Output: staff-42 true
}

func ExampleReport_OK() {
	var nilReport *tenancy.Report
	fmt.Println(nilReport.OK())
	fmt.Println((&tenancy.Report{}).OK())
	// Output:
	// false
	// true
}
