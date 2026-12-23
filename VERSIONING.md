# Versioning & Compatibility

## Modules

| Module | Stability | Versioning |
| --- | --- | --- |
| `github.com/Roostly-Family/go-tenancy` (includes `tenancyslog`) | Stable from `v1.0.0` | SemVer (`vX.Y.Z`); additive-only minor releases, enforced by `make apidiff`. |
| `github.com/Roostly-Family/go-tenancy/tenancytest` | Test harness | Independently tagged (`tenancytest/vX.Y.Z`); may bump major version if `testcontainers-go` requires it without forcing a root major bump. |
| `integration/`, `examples/`, `examples/routers/`, `examples/river/` | Non-public | Not importable stability commitments; used for CI and documentation. |

## Frozen Interfaces

`Pool` and `Resolver` are frozen one-method interfaces. After `v1.0.0`, no
method will be added to either interface; new capabilities arrive only via
separate optional interfaces detected by type assertion (following the `Varyer`
precedent).

## Go & `pgx` Compatibility

- The root module targets **`go 1.26.0`** minimum (matching `pgx/v5`'s floor)
  and CI tests both the minimum and latest stable Go releases.
- `github.com/jackc/pgx/v5` is part of the public API (`pgx.Tx`, `pgx.Batch`,
  `pgx.TxOptions`, `pgx.BatchResults`). A future `pgx/v6` release would require
  a new major version of `go-tenancy` (`v2`).

## Security Fixes

Security fixes ship on the latest minor release line — see
[SECURITY.md](SECURITY.md). In rare cases where closing an isolation bypass
requires a behaviour change (for example, `v0.5.1` switching `Central` and
`Hooks` to an unexported `managedTx`), it is documented prominently in
[CHANGELOG.md](CHANGELOG.md).
