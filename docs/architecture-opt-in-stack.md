# Opt-in stack architecture

Tokemon has one small core and several opt-in extensions. The core is a
hub that stores usage metadata and serves the dashboard, plus native
agents on each machine that scan local provider logs and upload
metadata-only batches. Everything beyond that core — an MCP bridge, a
transcript vault, an external Postgres database — is opt-in, off by
default, and wired with Compose profiles in
[`deploy/docker-compose.profiles.example.yml`](../deploy/docker-compose.profiles.example.yml).

## Topology

```text
machine A ──tokemon agent (native)──┐
machine B ──tokemon agent (native)──┼──► hub (Docker Compose) ──► dashboard
machine C ──tokemon agent (native)──┘         │
                                              ├─ --profile mcp ───────► MCP bridge sidecar
                                              ├─ --profile transcripts ► transcript vault volume
                                              └─ --profile postgres ───► Postgres service
```

The hub is the only component that needs a reachable port, and Compose
binds it to loopback by default. Agents are outbound-only: they poll the
hub, never the other way around. The MCP sidecar and the database
service publish no ports and are reachable only on the Compose network.

## Hub in Docker, agents on hosts

The supported shape stays asymmetric, as in Beszel-style setups: one
central hub, many lightweight agents.

- **Hub in Docker.** `deploy/docker-compose.yml` runs the hub from the
  pinned image with a read-only root filesystem, a dropped capability
  set, a non-root user, and the bind-mounted SQLite database at
  `./data/tokemon.db`. Environment passthroughs cover the dashboard
  login (`TOKEMON_DASHBOARD_USERNAME`,
  `TOKEMON_DASHBOARD_PASSWORD_HASH`), the Tokedex toggle
  (`TOKEMON_ENABLE_TOKEDEX`), and the opt-in extension points
  (`TOKEMON_ENABLE_MCP`, `TOKEMON_ENABLE_TRANSCRIPTS`,
  `TOKEMON_TRANSCRIPTS_DATABASE`, `TOKEMON_DATABASE_URL`).
- **Agents native.** Each enrolled machine runs the `tokemon` binary
  directly — installed by `deploy/install-agent.sh` under launchd or
  systemd, or in a container with read-only provider mounts
  (`deploy/agent-container.md`). Native agents keep their cursor state
  in a local SQLite database and upload metadata only.

Onboarding follows the same pattern as Beszel: start the hub, generate
one ingest token, and install the agent with the hub URL, token, and
machine ID. There is no per-agent account to create.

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
the wiring for running the database as a separate Compose service,
selected through `TOKEMON_DATABASE_URL`. A hub build must accept that
URL before the profile has any effect; until then the passthrough is
inert and the hub keeps using its SQLite file.

| | SQLite (default) | Postgres (opt-in profile) |
| --- | --- | --- |
| Topology | One file on the hub host | Database service on the Compose network |
| Concurrency | One writer process; the file lock serializes access | Concurrent readers and writers |
| Backup | `tokemon backup create` (`VACUUM INTO`) snapshots, off-host copy | Volume snapshots plus logical dumps; operator-owned |
| Operations | Nothing extra to run or upgrade | Another service to patch, tune, and monitor |
| Fit | Single-operator homelab hub (the supported default) | Larger or shared deployments that outgrow a single file |

Neither choice changes what agents send or what the dashboard reads;
they differ only in where usage metadata is stored and how it is
backed up. Switching stores is a hub-side migration, not an agent
change.

## Opt-in MCP bridge

With `--profile mcp`, a `tokemon-mcp` sidecar joins the Compose
network next to the hub. It publishes no ports, receives the hub
credentials through the environment, and runs with the same
read-only, non-root, capability-dropped posture as the hub. The
profile is the seam where an MCP server plugs in: the sidecar skeleton
expects an MCP entrypoint in the deployed build and fails fast until
one is paired, so enabling the profile on a build without MCP support
cannot silently expose a half-wired service. MCP access stays
opt-in because it widens the hub's read surface beyond the dashboard.

## Transcript vault (Cartebase boundary)

`--profile transcripts` creates an isolated named volume,
`transcripts-data`, mounted at `/transcripts`. This is the Option 1
boundary with Cartebase:

- Tokemon-side writers mount the volume read-write and write
  transcript-derived metadata to
  `TOKEMON_TRANSCRIPTS_DATABASE` (`/transcripts/transcripts.db`).
- Cartebase reads the same volume **read-only** from its own stack —
  for example a Datasette or DuckDB service mounting
  `transcripts-data:/transcripts:ro` — and no Tokemon component ever
  serves Cartebase's queries or renders its datasets.
- The hub's own usage database (`/data/tokemon.db`) and the transcript
  vault are separate stores with separate lifetimes; deleting or
  purging hub usage never touches the vault, and vice versa.

Keeping the vault a volume rather than a hub feature preserves the
privacy boundary in the other direction too: raw transcript content
stays in Cartebase's world, while Tokemon continues to collect usage
metadata only.

## Defaults summary

| Capability | Default | Opt-in |
| --- | --- | --- |
| Hub database | SQLite file | `--profile postgres` + `TOKEMON_DATABASE_URL` |
| MCP bridge | Off (`TOKEMON_ENABLE_MCP=false`) | `--profile mcp` |
| Transcript vault | Off (`TOKEMON_ENABLE_TRANSCRIPTS=false`) | `--profile transcripts` |
| Tokedex page | Off (`TOKEMON_ENABLE_TOKEDEX=false`) | Set the env var to `true` |
| Agent binary | Installer-managed | `tokemon agent update` |
