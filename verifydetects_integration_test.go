package tenancy_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Roostly-Family/go-tenancy"
)

// TestVerifyDetects: each case builds one schema on a real server, broken
// in one way or deliberately in order, and requires the findings by check:
// what fails, on what, for which role. The cases are the setups the
// reviews of v0.1 found Verify passing while they leaked, and the correct
// ones it failed.
func TestVerifyDetects(t *testing.T) {
	requireDB(t)

	type want struct {
		check  tenancy.Check
		role   tenancy.Role
		object string // a suffix of the finding's Object; empty matches any
	}
	for _, tc := range []struct {
		name string
		// setup builds the schema and returns what to verify, and through
		// which DB; a nil DB is the suite's.
		setup  func(t *testing.T, schema string) (tenancy.VerifyOptions, *tenancy.DB)
		fails  []want // nil: the run must pass
		probed bool   // the probes must have measured the table and passed
	}{
		{
			// A deny that covers SELECT alone leaves UPDATE and DELETE to
			// the permissive policies, which the login matches through
			// membership when it inherits.
			name: "a bare-login deny for SELECT only",
			setup: func(t *testing.T, schema string) (tenancy.VerifyOptions, *tenancy.DB) {
				table := schema + ".widgets"
				createTable(t, schema, "widgets")
				execSchema(t, nil, []string{
					`DROP POLICY bare_login_deny ON ` + table,
					`CREATE POLICY bare_login_deny ON ` + table + ` AS RESTRICTIVE FOR SELECT TO ` + loginRole + ` USING (false)`,
				})
				return tenancy.VerifyOptions{Tables: []string{table}}, nil
			},
			fails: []want{{tenancy.CheckRestrictivePolicy, tenancy.RoleLogin, ".widgets"}},
		},
		{
			// WITH CHECK (true): a tenant writes rows for another tenant,
			// or moves its own to one. The table is empty, so only the
			// catalog can tell.
			name: "a tenant policy WITH CHECK (true)",
			setup: func(t *testing.T, schema string) (tenancy.VerifyOptions, *tenancy.DB) {
				table := schema + ".widgets"
				createTable(t, schema, "widgets")
				execSchema(t, nil, []string{
					`DROP POLICY tenant_isolation ON ` + table,
					`CREATE POLICY tenant_isolation ON ` + table + ` TO tenant_app
						USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
						WITH CHECK (true)`,
				})
				return tenancy.VerifyOptions{Tables: []string{table}}, nil
			},
			fails: []want{{tenancy.CheckPolicyWithCheck, tenancy.RoleTenant, ".widgets"}},
		},
		{
			// Permissive policies are OR'ed: a second one of USING (true)
			// hands the tenant role every row, whatever the first says.
			name: "a second permissive policy USING (true)",
			setup: func(t *testing.T, schema string) (tenancy.VerifyOptions, *tenancy.DB) {
				table := schema + ".widgets"
				createTable(t, schema, "widgets")
				execSchema(t, nil, []string{`CREATE POLICY open_read ON ` + table + ` FOR SELECT TO tenant_app USING (true)`})
				return tenancy.VerifyOptions{Tables: []string{table}}, nil
			},
			fails: []want{{tenancy.CheckPolicyUsing, tenancy.RoleTenant, ".widgets"}},
		},
		{
			// A partition queried by name answers with its own policies.
			name: "a partition with a policy of its own USING (true)",
			setup: func(t *testing.T, schema string) (tenancy.VerifyOptions, *tenancy.DB) {
				partitioned(t, schema)
				execSchema(t, nil, []string{
					`CREATE POLICY bare_login_deny ON ` + schema + `.events_a AS RESTRICTIVE TO ` + loginRole + ` USING (false) WITH CHECK (false)`,
					`CREATE POLICY open_read ON ` + schema + `.events_a TO tenant_app USING (true)`,
				})
				return tenancy.VerifyOptions{Schemas: []string{schema}}, nil
			},
			fails: []want{{tenancy.CheckPolicyUsing, tenancy.RoleTenant, ".events_a"}},
		},
		{
			name: "a partition with a policy of its own TO PUBLIC",
			setup: func(t *testing.T, schema string) (tenancy.VerifyOptions, *tenancy.DB) {
				partitioned(t, schema)
				execSchema(t, nil, []string{
					`CREATE POLICY bare_login_deny ON ` + schema + `.events_b AS RESTRICTIVE TO ` + loginRole + ` USING (false) WITH CHECK (false)`,
					`CREATE POLICY anyone ON ` + schema + `.events_b USING (true)`,
				})
				return tenancy.VerifyOptions{Schemas: []string{schema}}, nil
			},
			fails: []want{{tenancy.CheckPolicyPublic, "", ".events_b"}},
		},
		{
			// A restrictive policy for PUBLIC only narrows: it is no leak.
			name: "a restrictive policy TO PUBLIC",
			setup: func(t *testing.T, schema string) (tenancy.VerifyOptions, *tenancy.DB) {
				table := schema + ".widgets"
				createTable(t, schema, "widgets")
				execSchema(t, nil, []string{`CREATE POLICY no_deletes ON ` + table + ` AS RESTRICTIVE FOR DELETE USING (false)`})
				return tenancy.VerifyOptions{Tables: []string{table}}, nil
			},
		},
		{
			// A policy applies through membership: the central role reads
			// through one written for a group it belongs to.
			name: "a central policy written for a group the central role belongs to",
			setup: func(t *testing.T, schema string) (tenancy.VerifyOptions, *tenancy.DB) {
				table := schema + ".widgets"
				group := schema + "_readers"
				createTable(t, schema, "widgets")
				insertRow(t, schema, "widgets", uniqueTenant(t, "a"), "a1")
				execSchema(t,
					[]string{`DROP POLICY IF EXISTS central_access ON ` + table, `DROP ROLE IF EXISTS ` + group},
					[]string{
						`CREATE ROLE ` + group + ` NOLOGIN`,
						`GRANT ` + group + ` TO tenant_admin`,
						`DROP POLICY central_access ON ` + table,
						`CREATE POLICY central_access ON ` + table + ` FOR SELECT TO ` + group + ` USING (true)`,
					})
				return tenancy.VerifyOptions{Tables: []string{table}}, nil
			},
		},
		{
			// No policy keeps a write to a shared table inside one tenant.
			name: "a shared table the tenant role can write",
			setup: func(t *testing.T, schema string) (tenancy.VerifyOptions, *tenancy.DB) {
				execSchema(t, nil, []string{`CREATE TABLE ` + schema + `.tenants (id text PRIMARY KEY)`})
				return tenancy.VerifyOptions{Schemas: []string{schema}, Shared: []string{"tenants"}}, nil
			},
			fails: []want{{tenancy.CheckSharedWrite, tenancy.RoleTenant, ".tenants"}},
		},
		{
			name: "a shared table the tenant role can only read",
			setup: func(t *testing.T, schema string) (tenancy.VerifyOptions, *tenancy.DB) {
				execSchema(t, nil, append([]string{`CREATE TABLE ` + schema + `.tenants (id text PRIMARY KEY)`},
					tenancy.SharedTableSQL(tenancy.Config{}, schema+".tenants")...))
				return tenancy.VerifyOptions{Schemas: []string{schema}, Shared: []string{"tenants"}}, nil
			},
		},
		{
			// A uuid column, and a policy that casts the setting to it:
			// a text sentinel would fail the cast and the probe with it.
			name: "a uuid tenant column",
			setup: func(t *testing.T, schema string) (tenancy.VerifyOptions, *tenancy.DB) {
				return typedTenant(t, schema, "uuid", `gen_random_uuid()`), nil
			},
			probed: true,
		},
		{
			name: "a bigint tenant column",
			setup: func(t *testing.T, schema string) (tenancy.VerifyOptions, *tenancy.DB) {
				return typedTenant(t, schema, "bigint", `(random() * 1000000)::bigint + 1`), nil
			},
			probed: true,
		},
		{
			// The tenant column is named by the caller.
			name: "a tenant column of another name",
			setup: func(t *testing.T, schema string) (tenancy.VerifyOptions, *tenancy.DB) {
				table := schema + ".widgets"
				match := `org_id = NULLIF(current_setting('app.tenant_id', true), '')`
				execSchema(t, nil, []string{
					`CREATE TABLE ` + table + ` (id bigint, org_id text NOT NULL)`,
					`ALTER TABLE ` + table + ` ENABLE ROW LEVEL SECURITY`,
					`ALTER TABLE ` + table + ` FORCE ROW LEVEL SECURITY`,
					`CREATE POLICY tenant_isolation ON ` + table + ` TO tenant_app USING (` + match + `) WITH CHECK (` + match + `)`,
					`CREATE POLICY central_access ON ` + table + ` FOR SELECT TO tenant_admin USING (true)`,
					`CREATE POLICY bare_login_deny ON ` + table + ` AS RESTRICTIVE TO ` + loginRole + ` USING (false) WITH CHECK (false)`,
					`INSERT INTO ` + table + ` VALUES (1, 'acme'), (2, 'globex')`,
				})
				return tenancy.VerifyOptions{Tables: []string{table}, TenantColumn: "org_id"}, nil
			},
			probed: true,
		},
		{
			// A role option in the connection string: every connection
			// starts as the central role, and a query that skips the
			// package reads as it.
			name: "a connection that starts as another role",
			setup: func(t *testing.T, schema string) (tenancy.VerifyOptions, *tenancy.DB) {
				createTable(t, schema, "widgets")
				cfg, err := pgxpool.ParseConfig(appDSN)
				if err != nil {
					t.Fatalf("parse the login's DSN: %v", err)
				}
				cfg.ConnConfig.RuntimeParams["role"] = "tenant_admin"
				pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
				if err != nil {
					t.Fatalf("connect as the login, starting as tenant_admin: %v", err)
				}
				t.Cleanup(pool.Close)
				return tenancy.VerifyOptions{Tables: []string{schema + ".widgets"}}, tenancy.New(pool, tenancy.Config{})
			},
			fails: []want{{tenancy.CheckLoginDefaultRole, tenancy.RoleLogin, ""}},
		},
		{
			// The login reads a materialized view outside any tenant
			// transaction, and no policy filters it.
			name: "a materialized view the login reads",
			setup: func(t *testing.T, schema string) (tenancy.VerifyOptions, *tenancy.DB) {
				createTable(t, schema, "widgets")
				view := schema + ".widget_count"
				execSchema(t, nil, []string{
					`CREATE MATERIALIZED VIEW ` + view + ` AS SELECT tenant_id, count(*) FROM ` + schema + `.widgets GROUP BY tenant_id`,
					`REVOKE SELECT ON ` + view + ` FROM tenant_app`,
					`GRANT SELECT ON ` + view + ` TO ` + loginRole,
				})
				return tenancy.VerifyOptions{Schemas: []string{schema}}, nil
			},
			fails: []want{{tenancy.CheckMatviewGrant, tenancy.RoleLogin, ".widget_count"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schema := "verify_detect_" + strings.NewReplacer(" ", "_", "-", "_", "(", "", ")", "").Replace(strings.ToLower(tc.name))
			if len(schema) > 63 {
				schema = schema[:63]
			}
			scratchSchema(t, schema)
			execSchema(t, nil, []string{`GRANT USAGE ON SCHEMA ` + pgx.Identifier{schema}.Sanitize() + ` TO ` + loginRole})
			opts, d := tc.setup(t, schema)
			if d == nil {
				d = db
			}
			report, err := d.VerifyAllWithReport(t.Context(), opts)
			if report == nil {
				t.Fatalf("no report: %v", err)
			}
			var faults []tenancy.Finding
			for _, f := range report.Findings {
				if f.Outcome != tenancy.OutcomePass {
					faults = append(faults, f)
				}
			}
			if tc.probed {
				for _, check := range []tenancy.Check{tenancy.CheckProbeExisting, tenancy.CheckProbeUnknown} {
					if !slices.ContainsFunc(report.Findings, func(f tenancy.Finding) bool { return f.Check == check && f.Outcome == tenancy.OutcomePass }) {
						t.Fatalf("no passing %s: the probes did not measure the table", check)
					}
				}
			}
			if tc.fails == nil {
				if err != nil {
					t.Fatalf("Verify on a setup that is in order: %v", err)
				}
				return
			}
			for _, w := range tc.fails {
				found := false
				for _, f := range faults {
					if f.Check == w.check && f.Role == w.role && f.Outcome == tenancy.OutcomeFail && strings.HasSuffix(f.Object, w.object) {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("no %s failure for role %q on %q; the faults were:\n%v", w.check, w.role, w.object, err)
				}
			}
			if len(faults) != len(tc.fails) {
				t.Fatalf("%d faults, want %d:\n%v", len(faults), len(tc.fails), err)
			}
		})
	}
}

// partitioned makes events, a tenant table partitioned in two, each
// partition with its own flags, as the reference setup requires.
func partitioned(t *testing.T, schema string) {
	t.Helper()
	createPartitionedTableWith(t, schema, "events", map[string][]string{"events_a": {"a"}, "events_b": nil}, tenantTableDDL)
	execSchema(t, nil, append(tenancy.ProtectPartitionSQL(schema+".events_a"), tenancy.ProtectPartitionSQL(schema+".events_b")...))
}

// typedTenant makes a tenant table whose tenant column has type typ and a
// policy that casts the setting to it, holding rows for two tenants made
// by gen, and returns the options that verify it.
func typedTenant(t *testing.T, schema, typ, gen string) tenancy.VerifyOptions {
	t.Helper()
	table := schema + ".widgets"
	match := `tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::` + typ
	execSchema(t, nil, []string{
		`CREATE TABLE ` + table + ` (id bigint GENERATED ALWAYS AS IDENTITY, tenant_id ` + typ + ` NOT NULL)`,
		`ALTER TABLE ` + table + ` ENABLE ROW LEVEL SECURITY`,
		`ALTER TABLE ` + table + ` FORCE ROW LEVEL SECURITY`,
		`CREATE POLICY tenant_isolation ON ` + table + ` TO tenant_app USING (` + match + `) WITH CHECK (` + match + `)`,
		`CREATE POLICY central_access ON ` + table + ` FOR SELECT TO tenant_admin USING (true)`,
		`CREATE POLICY bare_login_deny ON ` + table + ` AS RESTRICTIVE TO ` + loginRole + ` USING (false) WITH CHECK (false)`,
		`INSERT INTO ` + table + ` (tenant_id) SELECT ` + gen + ` FROM generate_series(1, 2)`,
	})
	return tenancy.VerifyOptions{Tables: []string{table}}
}
