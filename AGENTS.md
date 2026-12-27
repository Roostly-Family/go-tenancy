# go-tenancy contributor instructions

This file summarizes the repository conventions for automated and human
contributors. See [CONTRIBUTING.md](CONTRIBUTING.md) for full details and
[README.md](README.md) for the library reference.

## Checks

Before pushing:

```sh
go mod tidy -diff
make lint
make test
make vulncheck
make apidiff
```

Use `make test-unit` when Docker is unavailable. Run one test with
`go test -run TestName ./...` (set `TEST_DATABASE_URL` or `TENANCYTEST_IMAGE`
to pick the server).

## Code Map & Invariants

- **One scope statement:** `db.scopeStatement` (`db.go`) builds the
  transaction-local `set_config(..., true)` statement for `Tx`, `Batch`,
  `Central`, and `Scope` using bind parameters only.
- **No `tenancy.Tx` escape:** `Central` and `Hooks` receive `managedTx`
  (`tx.go`), never `tenancy.Tx`. `Scope` refuses `Tx`/`managedTx` and
  `AfterBegin`/`BeforeCommit` hooks.
- **Read, then judge:** `verifysnapshot.go` reads the catalog into a
  snapshot; `verifyrules.go` evaluates pure rules with no DB access. Exact
  finding strings are pinned by `report_golden_test.go`.
- **Single-source SQL:** `reference.go` owns the reference role/grant/table
  SQL; reuse it instead of hand-rolling copies in tests or examples.
- **Harness coupling:** `tenancytest/tenancytest.go` matches the batch
  shapes emitted by `db.go` in savepoint rollback mode.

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
  **Do not use `## Unreleased`:** `scripts/apidiff.sh` parses the first
  `## v...` heading.
- Every consumer-visible change gets a `CHANGELOG.md` entry under the next
  `## v0.(x+1).0` heading.
- **Approval gates:** a maintainer decides when to cut/tag a release, accept
  an incompatible API change, or delete/weaken a test. Never push a release
  tag on your own.

## Reviews

Shared review prompts live in the tracker Library (`list_library` /
`read_library`). Run the reviews that apply before finishing a change, using
these `go-tenancy`-specific checks on top of the shared entry:

| Review | Library entry | Applies to | `go-tenancy` focus |
| --- | --- | --- | --- |
| code | `code-review` | every non-doc change | `db.scopeStatement` single-owner invariant, `managedTx` non-escape, `make apidiff` compatibility, `report_golden_test.go`, verified README snippets |
| security | `security-review` | Go code, SQL, scripts, CI, dependencies | bind-parameter-only scoping, no raw tenant ID interpolation, fail-closed checks, no leaked credentials |
| tenancy | `tenancy-review` | `db.go`, `tx.go`, `batch.go`, `tenancy.go`, `verify*.go`, `reference.go`, `tenancytest/**`, SQL/RLS tests | real PostgreSQL isolation proofs, `FuzzTenantIDIsInert` coverage, guard seen to fail once, both pass/fail halves for `verify*` checks |
