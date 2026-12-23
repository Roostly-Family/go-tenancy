# Security Policy

## Reporting a Vulnerability

Please report security vulnerabilities privately through
[GitHub Private Vulnerability Reporting](https://github.com/Roostly-Family/go-tenancy/security/advisories/new).
Do not open a public issue for a suspected isolation bypass, privilege escalation,
or verification blind spot.

Include a minimal reproduction (schema SQL, PostgreSQL version, and Go code or
test) when possible.

## Supported Versions

Security fixes are released on the latest minor version line:

| Version | Supported |
| --- | --- |
| `v0.6.x` | Yes |
| `< v0.6.0` | No |

## Threat Model & Scope

`go-tenancy` enforces PostgreSQL row-level security (RLS) isolation using
transaction-local `set_config(..., true)` role switches and tenant settings.

In scope:
- Tenant scope escaping a transaction, leaking across pooled connections, or
  being overwritten through `WithSettings`.
- `Batch`, `ReadOnlyBatch`, `CentralBatch`, `CentralReadOnlyBatch`, or `Scope`
  bypassing the scope or read-only mode.
- SQL injection in generated reference SQL (`ReferenceRolesSQL`,
  `ReferenceGrantsSQL`, `ProtectTableSQL`, `SharedTableSQL`).
- False passes in `Verify` / `VerifyAll` for documented checks.
- Bypassing `tenancy.Tx` compile-time separation or `Middleware` refusal
  uniformity.

Out of scope (application responsibilities):
- Arbitrary SQL injection inside a `db.Tx` callback when the login role holds
  `SET TRUE` on both `tenant_app` and `tenant_admin` (use `WithCentralPool`
  with separate database logins if your threat model includes SQL injection
  inside tenant transactions; note `Verify` and `tenancytest` do not support
  `WithCentralPool` yet, and `ReferenceRolesSQL` still grants `CentralRole`
  when called with a default `Config`).
- Missing `WHERE` clauses on shared (non-RLS) tables.
- Application-level authorization or membership checks inside `Validating`.
- Calling `tx.Conn()` or `tx.LargeObjects()` directly and bypassing row-level
  policies.
