# homepage-agy-usage

`homepage-agy-usage` is a zero-dependency static Go HTTP server for `antigravity-headless`.
It polls `agy usage --json` in the background and serves flat JSON for Homepage (`gethomepage.dev`) `customapi` widgets.

## Endpoints

### `GET /usage`

Returns a flat JSON object from the in-memory cache.
HTTP handlers do not execute `agy`.

```json
{
  "gemini_5h_percent": 89,
  "gemini_5h_reset": "4h 34m",
  "gemini_5h_reset_at": "2026-12-26T08:34:13Z",
  "gemini_5h_summary": "89% (4h 34m)",
  "gemini_weekly_percent": 64,
  "gemini_weekly_reset": "3d 18h",
  "gemini_weekly_reset_at": "2026-12-29T22:25:48Z",
  "gemini_weekly_summary": "64% (3d 18h)",
  "third_party_5h_percent": 100,
  "third_party_5h_reset": "--",
  "third_party_5h_reset_at": "",
  "third_party_5h_summary": "100%",
  "third_party_weekly_percent": 100,
  "third_party_weekly_reset": "--",
  "third_party_weekly_reset_at": "",
  "third_party_weekly_summary": "100%",
  "status": "ok",
  "updated_at": "2026-12-26T04:00:00Z"
}
```

- Countdowns update on every HTTP read against the current wall clock (`3d 21h`, `2h 21m`, `14m`, `<1m`, `Now`, or `--`).
- On poll failure, the server keeps the last valid snapshot until `CACHE_TTL` expires.
- Before the first valid poll or after `CACHE_TTL` expires, `status` is `"error"` and reset/summary fields are `"--"`.

### `GET /healthz`

Returns server health and version metadata:

```json
{"status":"ok","version":"v0.1.0"}
```

## Configuration

CLI flags override environment variables.
Environment variables override `.env` values.
`.env` values do not override environment variables that are already set.

| Env Var | CLI Flag | Default | Description |
| --- | --- | --- | --- |
| `PORT` | `--port` | `8080` | HTTP listen port (`1` to `65535`). |
| `AGY_BIN` | `--agy-bin` | `/root/.local/bin/agy` or `agy` | Path to the `agy` binary. Uses `/root/.local/bin/agy` when executable, otherwise falls back to `agy` on `PATH`. |
| `POLL_INTERVAL` | `--poll-interval` | `5m` | Interval between background `agy usage --json` polls. |
| `CACHE_TTL` | `--cache-ttl` | `15m` | Maximum age of a valid snapshot before `status` becomes `"error"`. |
| `CMD_TIMEOUT` | `--cmd-timeout` | `30s` | Maximum execution time for each `agy` invocation. |

Additional CLI flags:

- `--version`: Print `homepage-agy-usage <version> (<commit>, <date>)` and exit.
- `--upgrade`: Download the latest GitHub Release archive, verify its SHA-256 checksum, verify provenance when `gh` is available, and replace the running binary atomically.
- `--from-source`: Use with `--upgrade` to run `go install github.com/ramayac/homepage-agy-usage@<tag>`.
- `--require-attestation`: Use with `--upgrade` to fail if provenance attestation is unavailable.

## Setup in `antigravity-headless`

Install the binary in your `antigravity-headless` `Dockerfile`:

```dockerfile
RUN go install github.com/ramayac/homepage-agy-usage@latest
```

Start the server in the background from your `docker-compose.yml` command:

```yaml
services:
  antigravity-headless:
    command:
      - /bin/sh
      - -c
      - |
        homepage-agy-usage &
        exec <your-main-entrypoint>
```

## Homepage Widget Examples (`services.yaml`)

### Option 1: Four-Tile Percent Layout

```yaml
- Antigravity Quota:
    icon: google-gemini.svg
    description: Antigravity model limits
    widget:
      type: customapi
      url: http://antigravity-headless:8080/usage
      refreshInterval: 60000
      mappings:
        - field: gemini_5h_percent
          label: Gemini 5h
          format: percent
        - field: gemini_weekly_percent
          label: Gemini Weekly
          format: percent
        - field: third_party_5h_percent
          label: 3P 5h
          format: percent
        - field: third_party_weekly_percent
          label: 3P Weekly
          format: percent
```

### Option 2: List Layout with Reset Countdowns

```yaml
- Antigravity Quota:
    icon: google-gemini.svg
    description: Antigravity model limits
    widget:
      type: customapi
      url: http://antigravity-headless:8080/usage
      refreshInterval: 60000
      display: list
      mappings:
        - field: gemini_5h_summary
          label: Gemini 5h
        - field: gemini_weekly_summary
          label: Gemini Weekly
        - field: third_party_5h_summary
          label: 3P 5h
        - field: third_party_weekly_summary
          label: 3P Weekly
```

## Development

```sh
make build
make test
make lint
make vuln
make fuzz
```
