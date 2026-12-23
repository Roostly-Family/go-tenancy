package tenancy

import (
	"slices"
	"strings"
	"testing"
)

func largeObjSnapshot(los ...largeObjectReach) *snapshot {
	return &snapshot{
		cfg:   Config{}.withDefaults(),
		roles: healthyRoles(),
		catalog: &catalogSnapshot{
			all:          true,
			schemas:      []string{"public"},
			existing:     []string{"public"},
			byOID:        map[uint32]*relation{},
			largeObjects: los,
		},
	}
}

func TestRuleLargeObjects(t *testing.T) {
	t.Run("none reachable records pass for tenant and login", func(t *testing.T) {
		findings, err := judge(largeObjSnapshot())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var lo []Finding
		for _, f := range findings {
			if f.Check == CheckLargeObjectPrivilege {
				lo = append(lo, f)
			}
		}
		if len(lo) != 2 || lo[0].Role != RoleTenant || lo[0].Outcome != OutcomePass || lo[1].Role != RoleLogin || lo[1].Outcome != OutcomePass {
			t.Fatalf("large_object_privilege findings = %+v, want pass for tenant and login", lo)
		}
	})

	t.Run("tenant owns object and login reaches through tenant is reported once", func(t *testing.T) {
		findings, err := judge(largeObjSnapshot(largeObjectReach{
			oid:        7,
			owner:      roleName{name: "tenant_app", quoted: "tenant_app"},
			tenantOwns: true,
			loginOwns:  true,
		}))
		if err == nil {
			t.Fatal("want error for large object owned by tenant_app")
		}
		if !strings.Contains(err.Error(), `role "tenant_app" owns large object 7`) {
			t.Fatalf("unexpected error: %v", err)
		}
		for _, f := range findings {
			if f.Check == CheckLargeObjectPrivilege && f.Role == RoleLogin {
				t.Fatalf("login must not have its own finding or pass when reaching through tenant_app: %+v", f)
			}
		}
	})

	t.Run("login owns independently of tenant", func(t *testing.T) {
		_, err := judge(largeObjSnapshot(largeObjectReach{
			oid:       9,
			owner:     roleName{name: "app_user", quoted: "app_user"},
			loginOwns: true,
		}))
		if err == nil || !strings.Contains(err.Error(), `role "app_user" owns large object 9`) {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("tenant holds owner privileges through another role", func(t *testing.T) {
		_, err := judge(largeObjSnapshot(largeObjectReach{
			oid:        11,
			owner:      roleName{name: "lo_owner", quoted: "lo_owner"},
			tenantOwns: true,
		}))
		if err == nil || !strings.Contains(err.Error(), `role "tenant_app" holds the privileges of the owner of large object 11, "lo_owner"`) {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("granted to role and PUBLIC", func(t *testing.T) {
		_, err := judge(largeObjSnapshot(
			largeObjectReach{
				oid:           13,
				owner:         roleName{name: "postgres", quoted: "postgres"},
				tenantGrantee: roleName{name: "tenant_app", quoted: "tenant_app"},
				loginGrantee:  roleName{name: "tenant_app", quoted: "tenant_app"},
			},
			largeObjectReach{
				oid:    14,
				owner:  roleName{name: "postgres", quoted: "postgres"},
				public: true,
			},
		))
		if err == nil {
			t.Fatal("want error for granted large objects")
		}
		if !strings.Contains(err.Error(), "large object 13 is granted to role \"tenant_app\"") ||
			!strings.Contains(err.Error(), "large object 14 is granted to PUBLIC") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("runs even when verified schema does not exist", func(t *testing.T) {
		s := largeObjSnapshot(largeObjectReach{
			oid:        21,
			owner:      roleName{name: "tenant_app", quoted: "tenant_app"},
			tenantOwns: true,
			loginOwns:  true,
		})
		s.catalog.existing = nil
		_, err := judge(s)
		if err == nil || !strings.Contains(err.Error(), `schema "public" does not exist`) || !strings.Contains(err.Error(), `large object 21`) {
			t.Fatalf("expected both missing schema and large object findings, got: %v", err)
		}
	})

	t.Run("respects Skip and SeverityWarning", func(t *testing.T) {
		s := largeObjSnapshot(largeObjectReach{
			oid:        31,
			owner:      roleName{name: "tenant_app", quoted: "tenant_app"},
			tenantOwns: true,
			loginOwns:  true,
		})
		ev := evaluate(s, VerifyOptions{Skip: []Check{CheckLargeObjectPrivilege}})
		if slices.ContainsFunc(ev.list, func(f Finding) bool { return f.Check == CheckLargeObjectPrivilege }) {
			t.Fatalf("skipped check still recorded: %+v", ev.list)
		}

		evWarn := evaluate(s, VerifyOptions{Severity: map[Check]Severity{CheckLargeObjectPrivilege: SeverityWarning}})
		if len(evWarn.problems) != 0 {
			t.Fatalf("warning produced error: %v", evWarn.problems)
		}
		if !slices.ContainsFunc(evWarn.list, func(f Finding) bool { return f.Check == CheckLargeObjectPrivilege && f.Outcome == OutcomeWarn }) {
			t.Fatalf("expected warn finding, got: %+v", evWarn.list)
		}
	})
}
