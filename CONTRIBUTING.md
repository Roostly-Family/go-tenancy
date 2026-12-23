# Contributing

Thank you for contributing to `go-tenancy`.

## Running Checks

The full test suite starts PostgreSQL via `testcontainers-go` and requires
Docker. Unit tests run without Docker.

```sh
gofmt -l .
go mod tidy -diff
make lint
make test-unit   # fast, no Docker
make test        # full suite against PostgreSQL
make vulncheck
make apidiff     # compatibility check against the latest release tag
```

CI runs the unit tests on both `go.mod`'s minimum Go version and the latest
stable release, and runs the full integration suite against PostgreSQL 15 to 19.

## Rules

- **Isolation proofs matter.** Any change to how a scope is set, switched, or
  restored must include a test on a real PostgreSQL proving cross-tenant reads
  or writes are refused.
- **No silent skips.** Database tests skip only under `-short` or when the
  server is too old for the feature being tested.
- **Verify rules need both halves.** A `Verify` / `VerifyAll` check must have a
  schema it passes on and a schema it reports.
- **Tenant IDs are untrusted input.** New places where a tenant ID reaches SQL
  must be covered by `FuzzTenantIDIsInert`.
- **README Go blocks compile.** They mirror `example_test.go` verbatim. Run
  `go test -run TestReadmeReferenceSQL -update` after changing generated
  reference SQL.
- **API compatibility.** `make apidiff` compares against the latest tag.
  Additions pass; breaking changes before `v1.0.0` require a minor version bump
  and a `### Breaking changes` entry in `CHANGELOG.md` naming every changed
  symbol in backticks.
- **Changelog entries.** Any consumer-visible change gets an entry under the
  next release heading in `CHANGELOG.md`.

## Security Reports

See [SECURITY.md](SECURITY.md) for private vulnerability reporting.
