# go-tenancy contributor instructions

Anthony's global instructions (`~/.claude/CLAUDE.md`) own the generic
defaults. This file holds what is specific to go-tenancy. The README is
the reference for what the package does and how its tests are laid out.

go-tenancy is a public library with releases: roostly-api and other
applications build on its API and on `tenancytest`.

## Running the checks

The Mac has no Go. Run the Makefile's commands in a `golang` container,
with the host's Docker socket so that testcontainers can start
PostgreSQL:

```
docker run --rm -v "$PWD":/src -w /src \
  -v "$HOME/.orbstack/run/docker.sock":/var/run/docker.sock \
  -v gotenancy-gomod:/go/pkg/mod -v gotenancy-gocache:/root/.cache/go-build \
  -e GOTOOLCHAIN=local -e TESTCONTAINERS_HOST_OVERRIDE=host.docker.internal \
  golang:1.26 make test
```

- Before a push: `gofmt -l .`, `go mod tidy -diff`, `make lint`,
  `make test` and `make apidiff`.
- `TestTenantIsolationBehindPgBouncer` dials `localhost` and fails
  inside a container. Report it as unverified locally: CI runs it on the
  host, on PostgreSQL 15 to 19.
- `make apidiff` needs `git config --global --add safe.directory /src`
  in the container first.

## Tests

- **The isolation proof is the product.** A change to how a scope is
  set, switched or restored comes with a test that reads or writes across
  tenants on a real PostgreSQL and is refused.
- **A real PostgreSQL.** A database test calls `requireDB` (the root
  package) or `tenancytest.New`, and so skips under `-short`:
  `make test-unit` is the unit line. A test that cannot reach its
  database fails. A skip is for `-short` or a server too old for the
  feature, and nothing else: a skipped proof reads as a passed one.
- **A guard is seen to fail once.** Before trusting a new test of a
  protection, take the protection out and watch the test fail. Say in
  the commit message what was broken and what the test printed.
- **Never weaken a test.** A failing test is fixed in the code. Deleting
  one needs Anthony's approval.
- **A `VerifyAll` check has both halves:** a schema it passes on and a
  schema it reports, in `verifydetects_integration_test.go` or beside
  the check.
- **Tenant ids are untrusted input.** A new place where one reaches SQL
  gets a case in `FuzzTenantIDIsInert`.
- **Every Go block in the README compiles:** it is, verbatim, a stretch
  of `example_test.go`. Add the code there first, then paste it.
  `go test -run TestReadmeReferenceSQL -update` rewrites the README's
  generated SQL.

## Docs

- **Docs stay slim.** A doc comment, README passage or CHANGELOG entry
  carries what a caller needs to use the thing: what it does and when to
  reach for it, said once, in one place. A variant of an existing
  feature gets a sentence beside it. Rationale, test results and edge
  cases a caller must go out of their way to hit go in the commit
  message. Each addition to a doc looks for a line it can replace.

## The API

- **An exported name is a promise.** `make apidiff` compares the tree
  with the latest tag. An addition passes. A break needs Anthony's
  approval, the next minor version, and its own entry under "Breaking
  changes" in `CHANGELOG.md` that names it in backticks.
- **Every change a consumer can see has a CHANGELOG entry** under the
  next release's heading, written for someone who uses the package: what
  it does, when to reach for it, and what it leaves alone.
- **A release is a tag on `main`'s merge commit** (`v0.4.0`), after the
  pull request's CI has passed. Anthony says when.
