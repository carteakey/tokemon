# Opt-in stack architecture

Tokemon has one small core and several opt-in extensions. The core is a
hub that stores usage metadata and serves the dashboard, plus native
agents on each machine that scan local provider logs and upload
metadata-only batches. Everything beyond that core — an MCP server, a
transcript vault, an external Postgres database — is opt-in, off by
default, and wired with Compose profiles in
[`deploy/docker-compose.profiles.example.yml`](../deploy/docker-compose.profiles.example.yml).

## Topology

```text
machine A ──tokemon agent (native)──┐
machine B ──tokemon agent (native)──┼──► hub (Docker Compose) ──► dashboard
machine C ──tokemon agent (native)──┘         │
                                              ├─ --enable-mcp / --profile mcp ────────► POST /mcp + stdio bridge
                                              ├─ --enable-transcripts / transcripts  ► isolated /transcripts vault
                                              └─ --profile postgres ─────────────────► Postgres service (future)
```

The hub is the only component that needs a reachable port, and Compose
binds it to loopback by default. Agents are outbound-only: they poll the
hub, never the other way around. Optional services stay disabled or
unbound on public interfaces unless explicitly enabled.

## Hub in Docker, agents on hosts

The supported shape stays asymmetric, as in Beszel-style setups: one
central hub, many lightweight agents.

- **Hub in Docker.** `deploy/docker-compose.yml` runs the hub from the
  pinned image with a read-only root filesystem, a dropped capability
  set, a non-root user, and the bind-mounted SQLite database at
  `./data/tokemon.db`. Environment passthroughs cover the dashboard
  login (`TOKEMON_DASHBOARD_USERNAME`,
  `TOKEMON_DASHBOARD_PASSWORD_HASH`), the Tokedex toggle
  (`TOKEMON_ENABLE_TOKEDEX`), and the opt-in extensions
  (`TOKEMON_ENABLE_MCP`, `TOKEMON_ENABLE_TRANSCRIPTS`,
  `TOKEMON_TRANSCRIPTS_DATABASE`, `TOKEMON_DATABASE_URL`).
- **Agents native.** Each enrolled machine runs the `tokemon` binary
  directly — installed by `deploy/install-agent.sh` under launchd or
  systemd, or in a container with read-only provider mounts
  (`deploy/agent-container.md`). Native agents keep their cursor state
  in a local SQLite database and upload metadata only.

Onboarding follows a Beszel-style flow in Settings: create a scoped
per-machine ingest token (stored only as a SHA-256 hash in `tokemon.db`),
and paste the generated `install-agent.sh --token-stdin` or Compose
snippet on the target host.

## Agent self-update

`tokemon agent update` gives an installed agent a Beszel-style upgrade
path without rerunning the installer:

```bash
tokemon agent update --check            # report whether a newer release exists
tokemon agent update --version 0.5.0    # install a pinned release
tokemon agent update --dry-run          # verify the download, change nothing
```

The update resolves the target release (the latest GitHub release, or
the pinned `--version`), downloads `checksums.txt` and the
platform archive (`tokemon_<version>_<os>_<arch>.tar.gz`), and refuses
to install anything whose SHA-256 does not match `checksums.txt`. The
verified binary is written to a temporary file in the executable's
directory and renamed over it atomically, preserving the existing file
mode, so an interrupted update never leaves a truncated binary. The
local cursor state database and agent configuration are untouched;
only the binary is replaced. `--dry-run` performs the download and
checksum verification and then stops before the replacement.

## Opt-in database: SQLite or Postgres

The shipped hub uses SQLite (`--database`), and that remains the
default. The `--profile postgres` service in the reference stack shows
the Compose wiring for running Postgres alongside Tokemon via
`TOKEMON_DATABASE_URL`, pending a future hub Postgres storage driver
(the current binary continues using SQLite `--database`).

| | SQLite (default) | Postgres (opt-in profile) |
| --- | --- | --- |
| Topology | One file on the hub host | Database service on the Compose network |
| Concurrency | One writer process; the file lock serializes access | Concurrent readers and writers |
| Backup | `tokemon backup create` (`VACUUM INTO`) snapshots, off-host copy | Volume snapshots plus logical dumps; operator-owned |
| Operations | Nothing extra to run or upgrade | Another service to patch, tune, and monitor |
| Fit | Single-operator homelab hub (the supported default) | Larger or shared deployments that outgrow a single file |

## Opt-in MCP server and stdio bridge

Enabling `--enable-mcp` (`TOKEMON_ENABLE_MCP=true`) exposes the read-only
MCP JSON-RPC endpoint at `POST /mcp` on the hub behind dashboard auth
(returning `404` when disabled). It exposes metadata-only tools
(`get_daily_summary`, `get_quota_status`, `get_usage_overview`,
`get_usage_breakdown`, `list_recent_sessions`, `list_machines`).

With `--profile mcp`, `tokemon-mcp` runs the `tokemon mcp` stdio bridge
against the hub (`TOKEMON_SERVER_URL=http://tokemon:8080`, `TOKEMON_MCP_TOKEN`
or `TOKEMON_DASHBOARD_TOKEN`) using `docker compose run --rm -i tokemon-mcp`,
or standalone via `tokemon mcp --local --database <path>`.

## Transcript vault (Cartebase boundary)

Both agent capture (`TOKEMON_CAPTURE_TRANSCRIPTS=true`) and hub storage
(`--enable-transcripts` / `TOKEMON_ENABLE_TRANSCRIPTS=true` paired with
a distinct `--transcripts-database` / `TOKEMON_TRANSCRIPTS_DATABASE` path)
are fail-closed off by default; see
[`docs/transcripts-vault.md`](transcripts-vault.md).

`--profile transcripts` demonstrates running the vault into an isolated
named volume (`transcripts-data`, mounted at `/transcripts/transcripts.db`).
This is the Option 1 boundary with Cartebase:

- Tokemon writes redacted, project-filtered chat transcripts to
  `/transcripts/transcripts.db` only when double-opted-in.
- Cartebase reads the same volume **read-only** from its own stack —
  for example a Datasette or DuckDB service mounting
  `transcripts-data:/transcripts:ro`.
- The hub's telemetry database (`/data/tokemon.db`) and the transcript
  vault stay physically separate files with separate lifetimes.

## Defaults summary

| Capability | Default | Opt-in |
| --- | --- | --- |
| Per-machine ingest tokens | Enabled alongside global `TOKEMON_INGEST_TOKEN` | Create scoped tokens in Settings |
| Hub database | SQLite file | `--profile postgres` (infra skeleton for future `TOKEMON_DATABASE_URL`) |
| MCP server & bridge | Off (`TOKEMON_ENABLE_MCP=false`, `404`) | `--enable-mcp` + `--profile mcp` / `tokemon mcp` |
| Transcript vault | Off (`TOKEMON_ENABLE_TRANSCRIPTS=false`, `404`) | `TOKEMON_CAPTURE_TRANSCRIPTS=true` + `--enable-transcripts --transcripts-database ...` |
| Tokedex page | Off (`TOKEMON_ENABLE_TOKEDEX=false`) | Set env var to `true` |
| Agent binary | Installer-managed | `tokemon agent update` |
