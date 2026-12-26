# AGENTS.md — `homepage-agy-usage`

## Purpose

`homepage-agy-usage` is a static Go HTTP server for `antigravity-headless`.
It runs `agy usage --json` in the background and exposes flat JSON on `GET /usage` for Homepage `customapi` widgets.

Keep this repository simple:
- Use the Go standard library only. Do not add external dependencies to `go.mod`.
- Build a static binary with `CGO_ENABLED=0` for 64-bit Linux and macOS.
- Run one initial `agy` poll synchronously before serving HTTP, then poll in the background only. HTTP handlers must read from the in-memory cache only.

## Architecture

- `main.go`: CLI entry point (`--help`, `--version`), initial synchronous poll, HTTP server (`GET /usage`, `GET /healthz`), timeouts, and graceful shutdown.
- `config.go`: Regular-file `.env` reader (64 KiB cap, allowlisted `AGY_USAGE_*` config keys only) and `ParseConfig(args, getenv)` configuration parser (`AGY_USAGE_CACHE_TTL >= AGY_USAGE_POLL_INTERVAL`).
- `usage.go`: `agy usage --json` runner with 1 MiB stream limits on both stdout and stderr, JSON parser, countdown and summary formatters, and `sync.RWMutex` snapshot cache.
- `main_test.go`: Unit tests and fuzz tests (`FuzzParseUsageJSON`, `FuzzParseConfig`).
- `e2e_test.go`: Real-binary end-to-end test (`CGO_ENABLED=0`) using a temporary mock `agy` script and `SIGTERM`.

## Security Rules

- Bound `agy` stdout and stderr separately with 1 MiB limits and cancel the subprocess on overflow.
- Accept only regular `.env` files up to 64 KiB and read only allowlisted service config keys without mutating global process environment variables.
- Never log tokens, credentials, or raw environment variables.
- Keep all GitHub Actions pinned to 40-character commit SHAs.

## Governance and CI

- `.github/CODEOWNERS` assigns `@ramayac` as owner of all files, with scoped exclusions for Dependabot auto-merge.
- `.github/workflows/ci.yml` runs `ramayac/go-ci` (`ci / verify`, `ci / govulncheck`, `ci / security`).
- `.github/workflows/release.yml` and `.goreleaser.yaml` publish `.tar.gz` archives and `checksums.txt` on `v*` tags (`main.version` standardized on `v`-prefixed `{{.Tag}}`).

## Commands

- Build static binary: `make build`
- Run unit and E2E tests: `make test`
- Run vet and format checks: `make lint`
- Run vulnerability scan: `make vuln`
- Run fuzz tests: `make fuzz`
