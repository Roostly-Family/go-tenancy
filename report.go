package tenancy

import (
	"errors"
	"time"
)

// Check names one thing that Verify or VerifyAll examines. A Finding
// carries the one it came from. The names are part of the package's API:
// a pipeline may key on them, so they change only by addition.
type Check string

// The checks, by what they examine. Each passes when what it examines is
// as it must be.
const (
	// The server.
	CheckServerFloor Check = "server_floor" // carries the fixes for CVE-2024-10976

	// The roles: the login, and the two the transactions switch into.
	CheckRoleSuperuser         Check = "role_superuser"          // is a superuser
	CheckRoleBypassRLS         Check = "role_bypassrls"          // has BYPASSRLS
	CheckRoleMembership        Check = "role_membership"         // the login is a member of the role
	CheckRoleSetOption         Check = "role_set_option"         // that membership allows SET ROLE
	CheckTenantInheritsCentral Check = "tenant_inherits_central" // the tenant role holds the central role's privileges
	CheckLoginDefaultRole      Check = "login_default_role"      // a connection starts as a role other than the login
	CheckLoginInherits         Check = "login_inherits"          // the login holds a configured role's privileges without switching

	// What a role holds on a relation: a table, a partition, a view or a
	// materialized view.
	CheckPrivilegeTruncate Check = "privilege_truncate" // can TRUNCATE it
	CheckPrivilegeOwner    Check = "privilege_owner"    // owns it, or holds its owner's privileges

	// A table, and each partition of a partitioned one.
	CheckTableExists       Check = "table_exists"          // the name resolves to a relation
	CheckTableKind         Check = "table_kind"            // a plain or partitioned table
	CheckRLSEnabled        Check = "rls_enabled"           // ENABLE ROW LEVEL SECURITY
	CheckRLSForced         Check = "rls_forced"            // FORCE ROW LEVEL SECURITY
	CheckPolicy            Check = "policy"                // a policy for the role
	CheckPolicyPublic      Check = "policy_public"         // no permissive policy applies to PUBLIC
	CheckPolicyUsing       Check = "policy_using"          // each tenant policy's USING reads the setting
	CheckPolicyWithCheck   Check = "policy_with_check"     // each tenant policy's WITH CHECK reads the setting
	CheckRestrictivePolicy Check = "restrictive_policy"    // a restrictive policy denies the login role every command
	CheckTenantIDColumn    Check = "tenant_id_column"      // the tenant column the probes read
	CheckProbeExisting     Check = "probe_existing_tenant" // an existing tenant sees its own rows and no other tenant's
	CheckProbeUnknown      Check = "probe_unknown_tenant"  // an unknown tenant sees none
	CheckRowCount          Check = "row_count"             // reported only as an error, when reading whether the table holds rows fails

	// What VerifyAll is given.
	CheckSchemaExists Check = "schema_exists" // the schema is in the catalog
	CheckSharedEntry  Check = "shared_entry"  // names tables in one schema, and at least one
	CheckSharedWrite  Check = "shared_write"  // the tenant role cannot write a shared table
	CheckViewInvoker  Check = "view_invoker"  // a view the tenant role reads over tenant tables runs as its reader
	CheckMatviewGrant Check = "matview_grant" // neither the tenant role nor the login holds SELECT on it

	// A large object, which belongs to no schema: the check runs wherever
	// VerifyAll reads the catalog.
	CheckLargeObjectPrivilege Check = "large_object_privilege" // the role reaches none: owns it, holds its owner's privileges, or is granted it

	// The run itself.
	CheckCatalogRead Check = "catalog_read" // reported only as an error, when the catalog could not be read
)

// Outcome is how a check came out.
type Outcome string

const (
	// OutcomePass: the check ran, and what it examines is as it must be.
	OutcomePass Outcome = "pass"
	// OutcomeFail: the check ran, and found a fault. The finding's
	// Message says which, with what ends it.
	OutcomeFail Outcome = "fail"
	// OutcomeError: the check could not decide, because a read failed.
	// Its Message carries the read's error. It is never a pass.
	OutcomeError Outcome = "error"
	// OutcomeWarn: the check found a fault, and VerifyOptions.Severity
	// downgraded it to a warning: the report carries it, the error does
	// not.
	OutcomeWarn Outcome = "warn"
)

// Severity is how much a check's fault weighs. VerifyOptions.Severity
// sets it per check; every check is SeverityError unless it says
// otherwise.
type Severity string

const (
	// SeverityError: a fault is a line of the error.
	SeverityError Severity = "error"
	// SeverityWarning: a fault is a finding with OutcomeWarn, and no line
	// of the error. Use it for a check that cannot see what your schema
	// does — a policy that reads the setting through a function of its
	// own — rather than skipping the check.
	SeverityWarning Severity = "warning"
)

// Role is which of the three roles a Finding is about: the login, the
// tenant role or the central role, by place and not by name. The names
// are in the Report.
type Role string

const (
	RoleLogin   Role = "login"
	RoleTenant  Role = "tenant"
	RoleCentral Role = "central"
)

// Finding is the outcome of one check on one thing.
type Finding struct {
	// Check is the check that ran.
	Check Check `json:"check"`

	// Object is what the check examined: a table, a partition, a view, a
	// materialized view, a schema, a shared entry, or a large object's oid,
	// as the call named it or the catalog lists it. Empty for a finding
	// about a role or the server.
	Object string `json:"object,omitempty"`

	// Role is the role the finding is about, and empty when no one of the
	// three is: a policy bound to PUBLIC concerns them all.
	Role Role `json:"role,omitempty"`

	// Outcome is how the check came out.
	Outcome Outcome `json:"outcome"`

	// Message is the finding's line of the error that Verify or VerifyAll
	// return for the same run, verbatim. Empty on a pass.
	Message string `json:"message,omitempty"`
}

// FindingError is one line of the error Verify and VerifyAll return: a
// finding that failed or could not decide. The error they return joins
// one per such finding, in order, so a caller can take them apart with
// errors.As, and errors.Is still reaches a failed read's own error.
type FindingError struct {
	Finding Finding
	err     error
}

// Error is the finding's Message.
func (e FindingError) Error() string {
	if e.err == nil {
		return ""
	}
	return e.err.Error()
}

// Unwrap is the error the finding was made from: a failed read's, for a
// finding with OutcomeError.
func (e FindingError) Unwrap() error { return errors.Unwrap(e.err) }

// ReportVersion is the version of the report's JSON shape. Version 2 is
// v0.2.0's: Version, Summary and the warn outcome were added, and Object
// and Role are left out when empty.
const ReportVersion = 2

// Summary counts a report's findings by outcome.
type Summary struct {
	Pass  int `json:"pass"`
	Fail  int `json:"fail"`
	Warn  int `json:"warn"`
	Error int `json:"error"`
}

// Report is what one verification found, in a form a pipeline can
// archive. VerifyWithReport and VerifyAllWithReport return it beside the
// error the same call without a report returns.
//
// Findings holds every check that ran, the passes included. A run that
// ends returns a report whose findings that are neither passes nor
// warnings are the lines of its error, in the error's order. One that
// could not read the roles returns no report, and the error says what
// stopped it; one that read the roles but not the catalog returns their
// findings and a catalog_read finding.
//
// The report encodes to JSON, and that shape is part of the API with the
// check names: a field or a check is added, never renamed.
type Report struct {
	// Version is the version of this shape: ReportVersion.
	Version int `json:"version"`

	// Time is when the verification began, in UTC.
	Time time.Time `json:"time"`

	// Server is the server's release as server_version_num reports it,
	// such as "17.12".
	Server string `json:"server"`

	// Login is the role the connection logged in as. TenantRole and
	// CentralRole are the configured roles, and a Finding's Role is one
	// of the three.
	Login       string `json:"login"`
	TenantRole  string `json:"tenant_role"`
	CentralRole string `json:"central_role"`
	Setting     string `json:"setting"` // the session setting a policy must read

	// Tables lists what Verify was named. Schemas and Shared list what
	// VerifyAll was asked for, the default schema included.
	Tables  []string `json:"tables,omitempty"`
	Schemas []string `json:"schemas,omitempty"`
	Shared  []string `json:"shared,omitempty"`

	// Summary counts Findings by outcome.
	Summary Summary `json:"summary"`

	Findings []Finding `json:"findings"`
}

// OK reports a run with no fault and no check that could not decide:
// the run whose error is nil. Warnings do not count against it.
func (r *Report) OK() bool { return r != nil && r.Summary.Fail == 0 && r.Summary.Error == 0 }
