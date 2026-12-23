# go-tenancy contributor instructions

This file summarizes the repository conventions for automated and human
contributors. See [CONTRIBUTING.md](CONTRIBUTING.md) for full details and
[README.md](README.md) for the library reference.

## Checks

Before pushing:

```sh
gofmt -l .
go mod tidy -diff
make lint
make test
make vulncheck
make apidiff
```

Use `make test-unit` when Docker is unavailable.

## Tests

- **The isolation proof is the product.** Changes to how a scope is set,
  switched, or restored need a test against real PostgreSQL proving a
  cross-tenant read or write is refused.
- **Never weaken a test.** Fix the code when a test fails. Database tests skip
  only under `-short` or on a server too old for the feature.
- **A guard is seen to fail once.** Verify a new test of a protection actually
  fails when that protection is removed.
- **Verify checks need both halves:** a schema it passes on and a schema it
  reports.
- **Tenant IDs are untrusted input.** Add a case to `FuzzTenantIDIsInert` for
  any new path where a tenant ID reaches SQL.
- **README blocks stay verified:** keep Go snippets mirrored in
  `example_test.go`, and regenerate reference SQL with
  `go test -run TestReadmeReferenceSQL -update`.

## Docs

- Keep doc comments, `README.md`, and `CHANGELOG.md` concise: state what a
  caller needs to know once, in one place.

## API & Releases

- `make apidiff` compares the tree with the latest release tag. Additions pass;
  breaking changes require a minor version bump and a `### Breaking changes`
  entry in `CHANGELOG.md` naming every affected exported symbol in backticks.
- Every consumer-visible change gets a `CHANGELOG.md` entry under the next
  release heading.
- Releases are tagged on `main` after CI passes.
