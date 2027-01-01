// Package tenancytest provides a test harness for applications using
// tenancy: a real PostgreSQL with the reference roles, a fresh database
// per harness, and a rollback mode that turns every tenant transaction
// into a savepoint so tests leave nothing behind.
//
// Importing this package pulls in testcontainers-go; keep it in test
// imports only. When TEST_DATABASE_URL points at a server the harness can
// administer (create roles and databases), that server is reused instead
// of starting a container.
package tenancytest

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/Roostly-Family/go-tenancy"
	"github.com/Roostly-Family/go-tenancy/internal/cataloglock"
)

// Login is the role the harness connects as, and LoginPassword its
// password. The name is the harness's own, so a server reused through
// TEST_DATABASE_URL never has an application's login altered: the
// harness creates and changes only roles it owns. Write it into the
// restrictive policy for the bare login, as tenancy.ProtectTableSQL does
// when it is given it.
const (
	Login                = "tenancytest_login"
	LoginPassword        = "tenancytest_login"
	CentralLogin         = "tenancytest_central"
	CentralLoginPassword = "tenancytest_central"
)

// DB is a test harness: the tenancy.DB plus the pools an application's
// tests need.
type DB struct {
	*tenancy.DB

	// Config is the configuration the harness's tenancy.DB runs with,
	// every default filled in.
	Config tenancy.Config

	// Pool is the application pool (the Login role) the harness runs on.
	// Tenant transactions run through it exactly as in production.
	Pool *pgxpool.Pool

	// Super connects with the privileges that own the schema. Run your
	// migrations — tables, RLS policies, grants — through it.
	Super *pgxpool.Pool

	// CentralPool connects as CentralLogin when the harness was created
	// with NewWithCentralPool; nil otherwise.
	CentralPool *pgxpool.Pool

	// SuperDSN, LoginDSN, and CentralDSN are the connection strings behind
	// Super, Pool, and CentralPool.
	SuperDSN, LoginDSN, CentralDSN string

	options *[]tenancy.Option // what DB was built with, for Rollback; a pointer keeps DB comparable
}

// New starts (or reuses) a PostgreSQL server, provisions the reference
// roles once per server, creates a fresh database, and returns a DB
// running against it with the default tenancy.Config.
//
// The database is dropped when the test finishes, so every New starts from
// a clean slate: apply your migrations through Super, then exercise the
// tenancy.DB as your application would. New is safe for parallel use: the
// server is shared, the database is not.
//
// Without TEST_DATABASE_URL the harness starts a throwaway container via
// testcontainers-go and needs Docker; TENANCYTEST_IMAGE picks its image
// (default postgres:19-alpine). With TEST_DATABASE_URL, the DSN must reach
// a server the harness may create roles and databases on. Under go test
// -short, New skips the test instead: a harness test is an integration
// test.
func New(tb testing.TB) *DB {
	tb.Helper()
	return NewWithConfig(tb, tenancy.Config{})
}

// NewWithConfig is New for an application that configures its own roles
// or setting, or passes options — hooks, settings — to tenancy.New: the
// roles are provisioned from cfg, and the tenancy.DB runs with cfg and
// opts, as does the one Rollback returns.
func NewWithConfig(tb testing.TB, cfg tenancy.Config, opts ...tenancy.Option) *DB {
	tb.Helper()
	server := ensureServer(tb, cfg)
	d, closeDB, err := openDB(context.Background(), server, cfg, opts, "", CopyStrategyDefault)
	if err != nil {
		tb.Fatalf("tenancytest: %v", err)
	}
	tb.Cleanup(closeDB)
	return d
}

// NewWithCentralPool starts (or reuses) a PostgreSQL server, provisions
// the tenant role, Login (with no central-role grant), and CentralLogin
// (LOGIN BYPASSRLS), creates a fresh database, and returns a DB whose
// embedded *tenancy.DB uses tenancy.WithCentralPool(d.CentralPool).
//
// Leave cfg.CentralRole empty: NewWithCentralPool fails the test if it is
// set, matching tenancy.New.
func NewWithCentralPool(tb testing.TB, cfg tenancy.Config, opts ...tenancy.Option) *DB {
	tb.Helper()
	if cfg.CentralRole != "" {
		tb.Fatalf("tenancytest: NewWithCentralPool requires cfg.CentralRole to be empty, got %q", cfg.CentralRole)
	}
	server := ensureCentralPoolServer(tb, cfg)
	ctx := context.Background()
	d, closeDB, err := openCentralPoolDB(ctx, server, cfg, opts)
	if err != nil {
		tb.Fatalf("tenancytest: %v", err)
	}
	tb.Cleanup(closeDB)
	return d
}

// ensureCentralPoolServer ensures a server is up and has separate-central
// roles provisioned for cfg.
func ensureCentralPoolServer(tb testing.TB, cfg tenancy.Config) string {
	tb.Helper()
	if testing.Short() {
		tb.Skip("skipping database test under -short")
	}
	servers.once.Do(func() {
		servers.dsn, _, servers.err = resolveServer(context.Background(), os.Getenv("TEST_DATABASE_URL"))
	})
	if servers.err != nil {
		tb.Fatalf("tenancytest: test server not ready (%v); set TEST_DATABASE_URL or start Docker", servers.err)
	}
	resolved := withTenantDefaults(cfg)
	servers.mu.Lock()
	defer servers.mu.Unlock()
	if servers.provisioned == nil {
		servers.provisioned = make(map[tenancy.Config]error)
	}
	if _, done := servers.provisioned[resolved]; !done {
		err := cataloglock.Lock(context.Background(), servers.dsn, func() error {
			conn, err := pgx.Connect(context.Background(), withDatabase(servers.dsn, "postgres"))
			if err != nil {
				return fmt.Errorf("connect maintenance database: %w", err)
			}
			defer conn.Close(context.Background())
			stmts := append(tenancy.ReferenceRolesSeparateCentralSQL(resolved, Login, CentralLogin),
				`ALTER ROLE `+pgx.Identifier{Login}.Sanitize()+` PASSWORD '`+LoginPassword+`'`,
				`ALTER ROLE `+pgx.Identifier{CentralLogin}.Sanitize()+` PASSWORD '`+CentralLoginPassword+`'`)
			for _, stmt := range stmts {
				if _, err := conn.Exec(context.Background(), stmt); err != nil {
					return fmt.Errorf("provision central-pool roles %.60q...: %w", stmt, err)
				}
			}
			return nil
		})
		if err != nil {
			tb.Fatalf("tenancytest: %v", err)
		}
		servers.provisioned[resolved] = nil
	}
	return servers.dsn
}

func withTenantDefaults(cfg tenancy.Config) tenancy.Config {
	if cfg.TenantRole == "" {
		cfg.TenantRole = tenancy.DefaultTenantRole
	}
	if cfg.Setting == "" {
		cfg.Setting = tenancy.DefaultSetting
	}
	return cfg
}

func openCentralPoolDB(ctx context.Context, serverDSN string, cfg tenancy.Config, opts []tenancy.Option) (*DB, func(), error) {
	dbName := "t_" + randomSuffix()
	if err := createDatabase(ctx, serverDSN, dbName, "", CopyStrategyDefault); err != nil {
		return nil, nil, err
	}
	resolved := withTenantDefaults(cfg)
	superDSN := withDatabase(serverDSN, dbName)
	loginDSN := withCredentials(superDSN, Login, LoginPassword)
	centralDSN := withCredentials(superDSN, CentralLogin, CentralLoginPassword)

	super, err := pgxpool.New(ctx, superDSN)
	if err != nil {
		dropDatabase(serverDSN, dbName)
		return nil, nil, fmt.Errorf("connect superuser pool: %w", err)
	}
	if _, err := super.Exec(ctx, "GRANT USAGE ON SCHEMA public TO "+
		pgx.Identifier{resolved.TenantRole}.Sanitize()+", "+pgx.Identifier{CentralLogin}.Sanitize()); err != nil {
		super.Close()
		dropDatabase(serverDSN, dbName)
		return nil, nil, fmt.Errorf("grant schema usage: %w", err)
	}
	app, err := pgxpool.New(ctx, loginDSN)
	if err != nil {
		super.Close()
		dropDatabase(serverDSN, dbName)
		return nil, nil, fmt.Errorf("connect application pool: %w", err)
	}
	central, err := pgxpool.New(ctx, centralDSN)
	if err != nil {
		app.Close()
		super.Close()
		dropDatabase(serverDSN, dbName)
		return nil, nil, fmt.Errorf("connect central pool: %w", err)
	}
	allOpts := append(slices.Clone(opts), tenancy.WithCentralPool(central))
	d := &DB{
		DB:          tenancy.New(app, resolved, allOpts...),
		Config:      resolved,
		options:     &allOpts,
		Pool:        app,
		Super:       super,
		CentralPool: central,
		SuperDSN:    superDSN,
		LoginDSN:    loginDSN,
		CentralDSN:  centralDSN,
	}
	return d, func() {
		central.Close()
		app.Close()
		super.Close()
		dropDatabase(serverDSN, dbName)
	}, nil
}

// Open is NewWithConfig for a harness that outlives one test, such as one
// a TestMain shares across a package: it returns the harness and the
// function that drops its database, which the caller runs once it is done.
func Open(ctx context.Context, cfg tenancy.Config, opts ...tenancy.Option) (*DB, func(), error) {
	server, err := serverFor(cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("tenancytest: test server not ready (%w); set TEST_DATABASE_URL or start Docker", err)
	}
	d, closeDB, err := openDB(ctx, server, cfg, opts, "", CopyStrategyDefault)
	if err != nil {
		return nil, nil, fmt.Errorf("tenancytest: %w", err)
	}
	return d, closeDB, nil
}

// openDB creates a fresh database on the server, as a copy of the
// template database made with strategy when one is named, and connects to it twice: as the
// superuser, and as the Login role.
func openDB(ctx context.Context, serverDSN string, cfg tenancy.Config, opts []tenancy.Option, template string, strategy CopyStrategy) (*DB, func(), error) {
	dbName := fmt.Sprintf("tenancytest_%s", randomSuffix())
	if err := createDatabase(ctx, serverDSN, dbName, template, strategy); err != nil {
		return nil, nil, err
	}
	drop := func() { dropDatabase(serverDSN, dbName) }
	// A copy has the template's grants, as its build left them.
	d, closePools, err := connect(ctx, serverDSN, dbName, cfg, opts, template == "")
	if err != nil {
		drop()
		return nil, nil, err
	}
	// The pools close before the database is dropped.
	return d, func() { closePools(); drop() }, nil
}

func createDatabase(ctx context.Context, serverDSN, name, template string, strategy CopyStrategy) error {
	if err := strategy.validate(); err != nil {
		return err
	}
	maint, err := pgx.Connect(ctx, withDatabase(serverDSN, "postgres"))
	if err != nil {
		return fmt.Errorf("connect maintenance database: %w", err)
	}
	defer maint.Close(context.WithoutCancel(ctx))
	if template != "" && strategy == CopyStrategyDefault {
		var version int
		var fsync bool
		if err := maint.QueryRow(ctx, "SELECT current_setting('server_version_num')::int, current_setting('fsync')::bool").Scan(&version, &fsync); err != nil {
			return fmt.Errorf("choose the copy strategy: %w", err)
		}
		strategy = defaultCopyStrategy(version, fsync)
	}
	stmt, err := createDatabaseSQL(name, template, strategy)
	if err != nil {
		return err
	}
	if _, err := maint.Exec(ctx, stmt); err != nil {
		return fmt.Errorf("create database: %w", err)
	}
	return nil
}

// createDatabaseSQL is the statement that creates a database, as a copy
// of template when one is named. An empty strategy leaves the choice to
// PostgreSQL.
func createDatabaseSQL(name, template string, strategy CopyStrategy) (string, error) {
	if err := strategy.validate(); err != nil {
		return "", err
	}
	stmt := "CREATE DATABASE " + pgx.Identifier{name}.Sanitize()
	if template == "" {
		return stmt, nil
	}
	stmt += " TEMPLATE " + pgx.Identifier{template}.Sanitize()
	if strategy != CopyStrategyDefault {
		stmt += " STRATEGY " + string(strategy)
	}
	return stmt, nil
}

// defaultCopyStrategy is what CopyStrategyDefault means on a server. The
// checkpoints FILE_COPY forces are cheap only with fsync off.
func defaultCopyStrategy(serverVersion int, fsync bool) CopyStrategy {
	if serverVersion >= 150000 && !fsync {
		return CopyStrategyFileCopy
	}
	return CopyStrategyDefault
}

func dropDatabase(serverDSN, name string) {
	ctx := context.Background()
	maint, err := pgx.Connect(ctx, withDatabase(serverDSN, "postgres"))
	if err != nil {
		return
	}
	defer maint.Close(ctx)
	_, _ = maint.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
}

// connect opens the harness's two pools on a database of the server. With
// grant it gives the configured roles the use of schema public.
func connect(ctx context.Context, serverDSN, dbName string, cfg tenancy.Config, opts []tenancy.Option, grant bool) (*DB, func(), error) {
	resolved := cfg
	if err := withDefaults(&resolved); err != nil {
		return nil, nil, err
	}
	superDSN := withDatabase(serverDSN, dbName)
	loginDSN := withCredentials(superDSN, Login, LoginPassword)
	super, err := pgxpool.New(ctx, superDSN)
	if err != nil {
		return nil, nil, fmt.Errorf("connect superuser pool: %w", err)
	}
	// Schema USAGE is per database: it is granted where the tables will
	// be, not in the maintenance database the roles were made from.
	if grant {
		if _, err := super.Exec(ctx, "GRANT USAGE ON SCHEMA public TO "+
			pgx.Identifier{resolved.TenantRole}.Sanitize()+", "+pgx.Identifier{resolved.CentralRole}.Sanitize()); err != nil {
			super.Close()
			return nil, nil, fmt.Errorf("grant schema usage: %w", err)
		}
	}
	app, err := pgxpool.New(ctx, loginDSN)
	if err != nil {
		super.Close()
		return nil, nil, fmt.Errorf("connect application pool: %w", err)
	}

	opts = slices.Clone(opts)
	d := &DB{
		DB:       tenancy.New(app, resolved, opts...),
		Config:   resolved,
		options:  &opts,
		Pool:     app,
		Super:    super,
		SuperDSN: superDSN,
		LoginDSN: loginDSN,
	}
	return d, func() { app.Close(); super.Close() }, nil
}

// CopyStrategy is how PostgreSQL copies a template database: the STRATEGY
// of CREATE DATABASE, which needs PostgreSQL 15 or newer.
type CopyStrategy string

const (
	// CopyStrategyDefault is FILE_COPY on PostgreSQL 15 or newer with
	// fsync off, as on the container the harness starts, and
	// PostgreSQL's own default anywhere else.
	CopyStrategyDefault CopyStrategy = ""

	// CopyStrategyWALLog writes the copy through the WAL, with no
	// checkpoint.
	CopyStrategyWALLog CopyStrategy = "WAL_LOG"

	// CopyStrategyFileCopy copies the files and forces checkpoints: the
	// faster one with fsync off, and far slower with fsync on.
	CopyStrategyFileCopy CopyStrategy = "FILE_COPY"
)

func (s CopyStrategy) validate() error {
	switch s {
	case CopyStrategyDefault, CopyStrategyWALLog, CopyStrategyFileCopy:
		return nil
	}
	return fmt.Errorf("unknown copy strategy %q", string(s))
}

// Template is a database the harness builds once on a server and copies
// for every NewFromTemplate, which costs far less than building a large
// schema again for each test.
type Template struct {
	// Name identifies what Build builds. The harness builds one database
	// per Name and configuration and keeps it on the server, so a Name
	// must change whenever Build would build something else: put a hash
	// of the migrations in it. A server reused through TEST_DATABASE_URL
	// keeps the templates of earlier Names.
	Name string

	// Build makes the template from a fresh harness: run the migrations
	// through d.Super. It runs once per server, in whichever process
	// asks first, and its connections are closed before the first copy.
	Build func(ctx context.Context, d *DB) error

	// Strategy is how each copy is made. It does not change what Build
	// builds, so templates that differ only in it share one database.
	Strategy CopyStrategy
}

// NewFromTemplate is NewWithConfig for a database that starts as a copy
// of tpl: every table, row, policy and grant its Build left. The copy is
// the test's own and is dropped when the test finishes. What PostgreSQL
// keeps outside a database (roles, ALTER DATABASE settings) is not
// copied.
func NewFromTemplate(tb testing.TB, tpl Template, cfg tenancy.Config, opts ...tenancy.Option) *DB {
	tb.Helper()
	if err := tpl.Strategy.validate(); err != nil {
		tb.Fatalf("tenancytest: template %q: %v", tpl.Name, err)
	}
	server := ensureServer(tb, cfg)
	ctx := context.Background()
	template, err := ensureTemplate(ctx, server, cfg, opts, tpl)
	if err != nil {
		tb.Fatalf("tenancytest: template %q: %v", tpl.Name, err)
	}
	d, closeDB, err := openDB(ctx, server, cfg, opts, template, tpl.Strategy)
	if err != nil {
		tb.Fatalf("tenancytest: %v", err)
	}
	tb.Cleanup(closeDB)
	return d
}

// templates are the template databases this process knows are built.
var templates struct {
	mu    sync.Mutex
	built map[string]error
}

// ensureTemplate returns the name of tpl's database on the server,
// building it first when no process has. An advisory lock in the
// maintenance database makes the processes sharing the server build it
// once: the others wait, and then find it.
func ensureTemplate(ctx context.Context, serverDSN string, cfg tenancy.Config, opts []tenancy.Option, tpl Template) (string, error) {
	if tpl.Name == "" || tpl.Build == nil {
		return "", errors.New("needs a Name and a Build")
	}
	resolved := cfg
	if err := withDefaults(&resolved); err != nil {
		return "", err
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%+v", tpl.Name, resolved))
	name := "tenancytest_tpl_" + hex.EncodeToString(sum[:8])

	templates.mu.Lock()
	defer templates.mu.Unlock()
	if err, done := templates.built[name]; done {
		return name, err
	}
	err := buildTemplate(ctx, serverDSN, name, cfg, opts, tpl)
	if err == nil {
		if templates.built == nil {
			templates.built = make(map[string]error)
		}
		templates.built[name] = nil
	}
	return name, err
}

func buildTemplate(ctx context.Context, serverDSN, name string, cfg tenancy.Config, opts []tenancy.Option, tpl Template) error {
	maint, err := pgx.Connect(ctx, withDatabase(serverDSN, "postgres"))
	if err != nil {
		return fmt.Errorf("connect maintenance database: %w", err)
	}
	defer maint.Close(context.WithoutCancel(ctx))
	// Closing the connection releases the lock.
	if _, err := maint.Exec(ctx, "SELECT pg_advisory_lock(hashtextextended($1, 0))", name); err != nil {
		return fmt.Errorf("lock: %w", err)
	}

	var ready bool
	err = maint.QueryRow(ctx, "SELECT datistemplate FROM pg_database WHERE datname = $1", name).Scan(&ready)
	switch {
	case err == nil && ready:
		return nil
	case err == nil:
		// A build that never finished left it: it is marked a template
		// only once Build has returned.
		dropDatabase(serverDSN, name)
	case !errors.Is(err, pgx.ErrNoRows):
		return fmt.Errorf("look for the template: %w", err)
	}

	if err := createDatabase(ctx, serverDSN, name, "", CopyStrategyDefault); err != nil {
		return err
	}
	d, closePools, err := connect(ctx, serverDSN, name, cfg, opts, true)
	if err != nil {
		dropDatabase(serverDSN, name)
		return err
	}
	err = tpl.Build(ctx, d)
	closePools()
	if err != nil {
		dropDatabase(serverDSN, name)
		return fmt.Errorf("build: %w", err)
	}
	// PostgreSQL copies a database only while nobody is connected to it.
	if _, err := maint.Exec(ctx, "ALTER DATABASE "+pgx.Identifier{name}.Sanitize()+
		" WITH IS_TEMPLATE true ALLOW_CONNECTIONS false"); err != nil {
		dropDatabase(serverDSN, name)
		return fmt.Errorf("mark the template: %w", err)
	}
	return nil
}

// withDefaults fills cfg's empty fields the way tenancy.New does, and
// rejects a configuration tenancy would.
func withDefaults(cfg *tenancy.Config) error {
	if cfg.Setting == "" {
		cfg.Setting = tenancy.DefaultSetting
	}
	if cfg.TenantRole == "" {
		cfg.TenantRole = tenancy.DefaultTenantRole
	}
	if cfg.CentralRole == "" {
		cfg.CentralRole = tenancy.DefaultCentralRole
	}
	return cfg.Validate()
}

// ExecSuper runs statements as the owner of the schema, and fails the
// test on the first that fails.
func (d *DB) ExecSuper(tb testing.TB, statements ...string) {
	tb.Helper()
	for _, stmt := range statements {
		if _, err := d.Super.Exec(context.Background(), stmt); err != nil {
			tb.Fatalf("tenancytest: as the owner of the schema, %.60q...: %v", stmt, err)
		}
	}
}

// TenantExec runs a statement inside one tenant's transaction, through
// the package, and returns the server's refusal if there was one as
// "SQLSTATE: message", so a test can tell a constraint from a policy or a
// privilege.
func (d *DB) TenantExec(tb testing.TB, tenant tenancy.TenantID, sql string, args ...any) error {
	tb.Helper()
	ctx := tenancy.WithTenant(context.Background(), tenant)
	err := d.Tx(ctx, func(tx tenancy.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return fmt.Errorf("%s: %w", pgErr.Code, pgErr)
	}
	return err
}

// TenantString is the one text value a query returns inside one tenant's
// transaction. The test fails when the query does.
func (d *DB) TenantString(tb testing.TB, tenant tenancy.TenantID, sql string, args ...any) string {
	tb.Helper()
	ctx := tenancy.WithTenant(context.Background(), tenant)
	var got string
	if err := d.Tx(ctx, func(tx tenancy.Tx) error {
		return tx.QueryRow(ctx, sql, args...).Scan(&got)
	}); err != nil {
		tb.Fatalf("tenancytest: as tenant %q, %.60q...: %v", tenant, sql, err)
	}
	return got
}

// CentralString is TenantString under the central role, which sees every
// tenant's rows.
func (d *DB) CentralString(tb testing.TB, sql string, args ...any) string {
	tb.Helper()
	ctx := context.Background()
	var got string
	if err := d.Central(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, sql, args...).Scan(&got)
	}); err != nil {
		tb.Fatalf("tenancytest: under the central role, %.60q...: %v", sql, err)
	}
	return got
}

// Rollback returns a tenancy.DB whose transactions are savepoints inside
// one outer transaction, rolled back when tb finishes. Code calling Tx,
// Central, or Verify works unchanged and still hits real row-level
// security, but nothing it writes persists: the fastest per-test
// isolation for sequential tests.
//
// A savepoint that is released keeps what set_config(..., true) set
// inside it until the outer transaction ends, where a real transaction's
// settings end with it. So each savepoint records the role and the tenant
// setting it began with and restores both before it is released: a
// transaction leaves no scope behind for the next, as in production.
//
// All transactions share one connection, so tests that need concurrent
// transactions (leak detectors, pool behavior) must use the harness's
// real pool instead. Transaction options are ignored in rollback mode.
// Rollback fails the test on a DB created with NewWithCentralPool, since
// its central pool runs outside the savepoint transaction.
func (d *DB) Rollback(tb testing.TB) *tenancy.DB {
	tb.Helper()
	if d.CentralPool != nil {
		tb.Fatalf("tenancytest: Rollback is not supported on a DB created with NewWithCentralPool")
	}

	outer, err := d.Pool.Begin(context.Background())
	if err != nil {
		tb.Fatalf("tenancytest: begin rollback transaction: %v", err)
	}
	tb.Cleanup(func() {
		// A fresh context: tb's own is already canceled by the time
		// cleanup runs.
		_ = outer.Rollback(context.Background())
	})

	return tenancy.New(savepointPool{outer: outer, setting: d.Config.Setting}, d.Config, d.rollbackOptions()...)
}

// savepointPool adapts the outer transaction to tenancy.Pool: every batch
// tenancy sends becomes a savepoint, released or rolled back with the
// tenancy.DB's own commit or rollback.
type savepointPool struct {
	outer   pgx.Tx
	setting string // the tenant setting, restored with the role on release
}

// SendBatch implements tenancy.Pool. tenancy sends two shapes of batch
// that begin a transaction with pgx.Batch.BeginTx: one with its scope
// statement after it, and one with nothing after it, for the read of the
// roles that begins every verification. The begin becomes a savepoint on
// the outer transaction, and the rest of the batch, when there is one,
// runs inside it. The options are ignored: savepoints have none.
//
// The third shape, from tenancy.DB.Batch and CentralBatch, begins no
// transaction: it is a pipeline, a transaction of its own until its
// Sync. It runs in a savepoint too, released with the scope restored when
// the results close without an error, and rolled back otherwise.
func (p savepointPool) SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	if len(b.QueuedQueries) == 0 || !strings.HasPrefix(strings.ToLower(b.QueuedQueries[0].SQL), "begin") {
		return p.sendPipeline(ctx, b)
	}
	sp, err := p.savepoint(ctx)
	if err != nil {
		return pgx.FailedBatchResults(b, err)
	}
	return &savepointBatchResults{
		BatchResults: sp.SendBatch(ctx, &pgx.Batch{QueuedQueries: b.QueuedQueries[1:]}),
		tx:           sp,
		owesBegin:    true,
	}
}

// savepoint begins a savepoint on the outer transaction that restores the
// role and tenant setting it began with before it is released.
func (p savepointPool) savepoint(ctx context.Context) (restoringTx, error) {
	sp, err := p.outer.Begin(ctx)
	if err != nil {
		return restoringTx{}, err
	}
	var role, tenant string
	if err := sp.QueryRow(ctx, `SELECT current_setting('role'), COALESCE(current_setting($1, true), '')`, p.setting).Scan(&role, &tenant); err != nil {
		_ = sp.Rollback(context.WithoutCancel(ctx))
		return restoringTx{}, err
	}
	return restoringTx{Tx: sp, setting: p.setting, role: role, tenant: tenant}, nil
}

// sendPipeline runs a batch that begins no transaction in a savepoint.
func (p savepointPool) sendPipeline(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	sp, err := p.savepoint(ctx)
	if err != nil {
		return pgx.FailedBatchResults(b, err)
	}
	return &pipelineBatchResults{BatchResults: sp.SendBatch(ctx, b), sp: sp, ctx: ctx}
}

// pipelineBatchResults end their savepoint when they close: released
// after a batch that succeeded, rolled back after one that failed, as the
// batch's own transaction would commit or roll back.
type pipelineBatchResults struct {
	pgx.BatchResults
	sp     restoringTx
	ctx    context.Context
	closed bool
	err    error
}

// Close implements pgx.BatchResults.
func (br *pipelineBatchResults) Close() error {
	if br.closed {
		return br.err
	}
	br.closed = true
	br.err = br.BatchResults.Close()
	if br.err != nil {
		_ = br.sp.Rollback(context.WithoutCancel(br.ctx))
		return br.err
	}
	br.err = br.sp.Commit(br.ctx)
	return br.err
}

// restoringTx is a savepoint that puts back the role and the tenant
// setting it began with before it is released.
type restoringTx struct {
	pgx.Tx
	setting, role, tenant string
}

// Commit restores the scope the savepoint began with, then releases it.
func (t restoringTx) Commit(ctx context.Context) error {
	if _, err := t.Tx.Exec(ctx, `SELECT set_config('role', $1, true), set_config($2, $3, true)`, t.role, t.setting, t.tenant); err != nil {
		_ = t.Tx.Rollback(context.WithoutCancel(ctx))
		return err
	}
	return t.Tx.Commit(ctx)
}

// savepointBatchResults presents the savepoint's batch as the results of
// the BEGIN tenancy asked for: the first read answers BEGIN, which the
// savepoint replaced, and Tx is the savepoint standing in for the
// transaction.
type savepointBatchResults struct {
	pgx.BatchResults
	tx        pgx.Tx
	owesBegin bool // the first read still owes the synthetic BEGIN
}

// errBeginNotARow rejects reading the synthetic BEGIN as a query: tenancy
// reads it with Exec.
var errBeginNotARow = errors.New("tenancytest: rollback mode answers the begin result with Exec")

// Exec implements pgx.BatchResults.
func (br *savepointBatchResults) Exec() (pgconn.CommandTag, error) {
	if br.owesBegin {
		br.owesBegin = false
		return pgconn.NewCommandTag("BEGIN"), nil
	}
	return br.BatchResults.Exec()
}

// Query implements pgx.BatchResults.
func (br *savepointBatchResults) Query() (pgx.Rows, error) {
	if br.owesBegin {
		return nil, errBeginNotARow
	}
	return br.BatchResults.Query()
}

// QueryRow implements pgx.BatchResults.
func (br *savepointBatchResults) QueryRow() pgx.Row {
	if br.owesBegin {
		return errRow{errBeginNotARow}
	}
	return br.BatchResults.QueryRow()
}

// Tx implements pgx.BatchResults.
func (br *savepointBatchResults) Tx() pgx.Tx { return br.tx }

// errRow is a pgx.Row that fails to scan.
type errRow struct{ err error }

func (r errRow) Scan(...any) error { return r.err }

// servers holds the test server of the process, resolved on first use,
// and the configurations whose roles were provisioned on it.
var servers struct {
	once sync.Once
	dsn  string
	err  error

	mu          sync.Mutex
	provisioned map[tenancy.Config]error
}

// ensureServer returns the superuser DSN of the test server, with the
// roles of cfg provisioned on it, or fails tb.
func ensureServer(tb testing.TB, cfg tenancy.Config) string {
	tb.Helper()
	if testing.Short() {
		tb.Skip("tenancytest: needs PostgreSQL; skipped under -short")
	}
	dsn, err := serverFor(cfg)
	if err != nil {
		tb.Fatalf("tenancytest: test server not ready (%v); set TEST_DATABASE_URL or start Docker", err)
	}
	return dsn
}

// serverFor resolves the test server once per process, and provisions the
// roles of cfg on it once per configuration. Role DDL runs under the
// server-wide catalog lock (cataloglock.Lock), so processes sharing a
// server never race on it.
//
// A throwaway container is shared by every test in the process, so it is
// never terminated here: no single test may stop it while others still
// use it. The testcontainers reaper removes the container once the
// process has exited — unless Ryuk is disabled
// (TESTCONTAINERS_RYUK_DISABLED=true), in which case it outlives the run.
func serverFor(cfg tenancy.Config) (string, error) {
	servers.once.Do(func() {
		servers.dsn, _, servers.err = resolveServer(context.Background(), os.Getenv("TEST_DATABASE_URL"))
	})
	if servers.err != nil {
		return "", servers.err
	}
	if err := withDefaults(&cfg); err != nil {
		return "", err
	}

	servers.mu.Lock()
	defer servers.mu.Unlock()
	if servers.provisioned == nil {
		servers.provisioned = make(map[tenancy.Config]error)
	}
	err, done := servers.provisioned[cfg]
	if !done {
		err = provisionRoles(context.Background(), servers.dsn, cfg)
		if err == nil {
			servers.provisioned[cfg] = nil
		}
	}
	return servers.dsn, err
}

// provisionRoles creates the reference roles of cfg, with Login as the
// login, from the maintenance database: roles are cluster-global. It runs
// under the server-wide catalog lock, since on a fresh server two
// processes that both pass the "if missing" guard make the loser fail
// with a duplicate key. Only the harness's own login is given a password.
func provisionRoles(ctx context.Context, serverDSN string, cfg tenancy.Config) error {
	return cataloglock.Lock(ctx, serverDSN, func() error {
		conn, err := pgx.Connect(ctx, withDatabase(serverDSN, "postgres"))
		if err != nil {
			return fmt.Errorf("connect maintenance database: %w", err)
		}
		defer conn.Close(ctx)

		statements := append(tenancy.ReferenceRolesSQL(cfg, Login),
			`ALTER ROLE `+pgx.Identifier{Login}.Sanitize()+` PASSWORD '`+LoginPassword+`'`)
		for _, stmt := range statements {
			if _, err := conn.Exec(ctx, stmt); err != nil {
				return fmt.Errorf("provision roles %.60q...: %w", stmt, err)
			}
		}
		return nil
	})
}

// resolveServer picks the server a process uses: dsn when it is given,
// otherwise a throwaway container. The returned terminate function stops
// the container; for a given DSN it does nothing.
func resolveServer(ctx context.Context, dsn string) (server string, terminate func(), err error) {
	if dsn != "" {
		return dsn, func() {}, nil
	}
	return startContainer(ctx)
}

// defaultImage is the server a throwaway container runs when
// TENANCYTEST_IMAGE does not name another.
const defaultImage = "postgres:19-alpine"

// startContainer boots the throwaway server: a PostgreSQL that lives only
// for the process that started it.
func startContainer(ctx context.Context) (dsn string, terminate func(), err error) {
	image := os.Getenv("TENANCYTEST_IMAGE")
	if image == "" {
		image = defaultImage
	}
	ctr, err := postgres.Run(ctx, image,
		postgres.WithDatabase("tenancytest"),
		postgres.WithUsername("postgres"),
		postgres.WithPassword("postgres"),
		testcontainers.WithWaitStrategy(
			wait.ForAll(
				wait.ForListeningPort("5432/tcp"),
				wait.ForLog("database system is ready to accept connections").
					WithOccurrence(2),
			).WithDeadline(60*time.Second),
		),
	)
	if err != nil {
		return "", nil, err
	}
	dsn, err = ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		_ = ctr.Terminate(context.Background())
		return "", nil, err
	}
	return dsn, func() { _ = ctr.Terminate(context.Background()) }, nil
}

func randomSuffix() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("tenancytest: rand: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

// withDatabase rewrites the DSN's database, keeping credentials and
// parameters. Supports both URL and libpq keyword/value DSNs.
func withDatabase(dsn, database string) string {
	return rewriteDSN(dsn, func(u *url.URL) { u.Path = "/" + database })
}

// withCredentials rewrites the DSN's user and password. Supports both URL
// and libpq keyword/value DSNs.
func withCredentials(dsn, user, password string) string {
	return rewriteDSN(dsn, func(u *url.URL) { u.User = url.UserPassword(user, password) })
}

// rewriteDSN converts either a postgres:// URL or a libpq keyword/value
// DSN to a URL, applies mutate, and returns the resulting URL string.
func rewriteDSN(dsn string, mutate func(*url.URL)) string {
	if u, err := url.Parse(dsn); err == nil && (u.Scheme == "postgres" || u.Scheme == "postgresql") {
		mutate(u)
		return u.String()
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		panic("tenancytest: parse DSN " + dsn + ": " + err.Error())
	}
	host := cfg.Host
	if cfg.Port != 0 {
		host = net.JoinHostPort(host, fmt.Sprint(cfg.Port))
	}
	q := url.Values{}
	for k, v := range cfg.RuntimeParams {
		q.Set(k, v)
	}
	for k, v := range extractLibpqTLSParams(dsn) {
		q.Set(k, v)
	}
	if cfg.TLSConfig == nil && q.Get("sslmode") == "" {
		q.Set("sslmode", "disable")
	}
	u := &url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(cfg.User, cfg.Password),
		Host:     host,
		Path:     "/" + cfg.Database,
		RawQuery: q.Encode(),
	}
	if cfg.Port == 0 && strings.HasPrefix(cfg.Host, "/") {
		q.Set("host", cfg.Host)
		u.Host = ""
		u.RawQuery = q.Encode()
	}
	mutate(u)
	return u.String()
}

// extractLibpqTLSParams reads TLS options from a libpq keyword/value DSN so
// rewriteDSN does not silently drop sslmode or certificate paths.
func extractLibpqTLSParams(dsn string) map[string]string {
	out := make(map[string]string)
	for i := 0; i < len(dsn); {
		for i < len(dsn) && (dsn[i] == ' ' || dsn[i] == '\t' || dsn[i] == '\n' || dsn[i] == '\r') {
			i++
		}
		if i >= len(dsn) {
			break
		}
		keyStart := i
		for i < len(dsn) && dsn[i] != '=' && dsn[i] != ' ' && dsn[i] != '\t' && dsn[i] != '\n' && dsn[i] != '\r' {
			i++
		}
		key := dsn[keyStart:i]
		for i < len(dsn) && (dsn[i] == ' ' || dsn[i] == '\t') {
			i++
		}
		if i >= len(dsn) || dsn[i] != '=' {
			break
		}
		i++
		for i < len(dsn) && (dsn[i] == ' ' || dsn[i] == '\t') {
			i++
		}
		var val string
		if i < len(dsn) && dsn[i] == '\'' {
			i++
			var b strings.Builder
			for i < len(dsn) {
				if dsn[i] == '\\' && i+1 < len(dsn) {
					i++
					b.WriteByte(dsn[i])
					i++
					continue
				}
				if dsn[i] == '\'' {
					i++
					break
				}
				b.WriteByte(dsn[i])
				i++
			}
			val = b.String()
		} else {
			valStart := i
			for i < len(dsn) && dsn[i] != ' ' && dsn[i] != '\t' && dsn[i] != '\n' && dsn[i] != '\r' {
				i++
			}
			val = dsn[valStart:i]
		}
		switch key {
		case "sslmode", "sslrootcert", "sslcert", "sslkey", "sslpassword", "sslnegotiation":
			out[key] = val
		}
	}
	return out
}

// rollbackOptions are the options DB was built with.
func (d *DB) rollbackOptions() []tenancy.Option {
	if d.options == nil {
		return nil
	}
	return *d.options
}
