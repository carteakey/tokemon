# Tokemon

<img src="web/static/tokemon/token-dex.png" alt="Tokemon token-dex icon" width="96">

> A local-first token garden for your coding agents.

[![Tokemon trailer: an egg eats token counts, hatches, and evolves into the Context Dragon at 100M tokens](docs/media/tokemon-trailer.gif)](docs/media/tokemon-trailer.mp4)

[Watch the full 34-second trailer, with sound](docs/media/tokemon-trailer.mp4)

Tokemon turns usage metadata into a small evolving creature and a calm dashboard for seeing where your tokens go. It runs locally, keeps its data in SQLite, and can collect from more than one machine.

Privacy is the point: Tokemon stores usage metadata only. It does not collect prompts, responses, source code, conversation titles, or full repository paths by default.

Tokemon is an independent project made just for fun and is not affiliated with, endorsed by, or connected to Pokémon or The Pokémon Company.

![Tokemon dashboard showing the evolving creature, lifetime token counter, next evolution, and remaining quotas using representative sample data](docs/tokemon-dashboard.png)

## Supported providers

Claude Code · Codex · GitHub Copilot CLI · OpenCode · Antigravity · OpenClaw · Hermes Agent · ZCode · Muse Code · Mistral Vibe

Tools without a native provider can use Tokemon's generic event import path.

## Quick start

Try it on one Linux or macOS machine. This downloads the release, starts the
dashboard on localhost only, and reads the usage logs already on that machine:

```bash
v=0.7.0
os=$(uname -s | tr '[:upper:]' '[:lower:]')
arch=$(uname -m | sed 's/x86_64/amd64/; s/aarch64/arm64/')
mkdir -p tokemon-quickstart && cd tokemon-quickstart
curl -fL "https://github.com/carteakey/tokemon/releases/download/v$v/tokemon_${v}_${os}_${arch}.tar.gz" | tar -xz
./tokemon serve --addr 127.0.0.1:8080 --dev-loopback --database ./tokemon.db
```

In a second terminal, from the same folder, send your usage to it:

```bash
./tokemon agent --server http://127.0.0.1:8080 --once
```

Open [localhost:8080](http://localhost:8080). To remove it, stop the server and
delete the folder. For a hub that stays on, several machines, or a verified
download, use the steps below.

## Install

The latest release is v0.7.0. Release artifacts are Cosign-signed; see
[release integrity and safe upgrades](DEPLOYMENT.md#release-integrity-and-safe-upgrades).

### Docker Compose hub (public image)

The hub image is published at `ghcr.io/carteakey/tokemon:<version>`. The release
overlay `deploy/docker-compose.release.yml` requires both `TOKEMON_VERSION` and
`TOKEMON_IMAGE_DIGEST` (there is deliberately no `latest` tag). Run it from a
checkout of this repository, since the Compose files mount `./data` and the
model catalog from it:

```bash
git clone https://github.com/carteakey/tokemon.git && cd tokemon
git checkout v0.7.0

export TOKEMON_INGEST_TOKEN="$(openssl rand -hex 32)"
export TOKEMON_UID="$(id -u)"
export TOKEMON_GID="$(id -g)"
export TOKEMON_VERSION=0.7.0
# The release's image-digest.txt asset reads ghcr.io/carteakey/tokemon@sha256:<digest>
export TOKEMON_IMAGE_DIGEST=sha256:<digest-from-image-digest.txt>

docker compose \
  -f deploy/docker-compose.yml -f deploy/docker-compose.release.yml \
  up -d --no-build
curl --fail http://localhost:18787/healthz
```

### Release archives

Each release publishes `tokemon_<version>_<os>_<arch>.tar.gz` for darwin and
linux on amd64 and arm64, plus `checksums.txt` and Cosign signatures (`.sig` and
`.pem`) for every asset. For example, on Linux amd64:

```bash
v=0.7.0
base=https://github.com/carteakey/tokemon/releases/download/v$v
curl -fLO "$base/tokemon_${v}_linux_amd64.tar.gz"
curl -fLO "$base/checksums.txt"
curl -fLO "$base/checksums.txt.sig"
curl -fLO "$base/checksums.txt.pem"

cosign verify-blob \
  --certificate checksums.txt.pem --signature checksums.txt.sig \
  --certificate-identity "https://github.com/carteakey/tokemon/.github/workflows/release.yml@refs/tags/v$v" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  checksums.txt
grep "tokemon_${v}_linux_amd64.tar.gz" checksums.txt | sha256sum -c -   # macOS: shasum -a 256 -c -
tar -xzf "tokemon_${v}_linux_amd64.tar.gz" && ./tokemon version
```

To install a verified agent as a launchd or systemd user service, use
`deploy/install-agent.sh --version 0.7.0`; see
[Install an agent](DEPLOYMENT.md#install-an-agent).

### Build from source

The source path below is for development or unreleased changes.

## Run locally (from source)

Requires Go 1.26.12 or newer.

Start the dashboard:

```bash
go run ./cmd/tokemon serve --addr 127.0.0.1:8080 --dev-loopback --database ./data/tokemon.db
```

`--dev-loopback` is an explicit local-development exception: it permits an
empty ingest token only when the server listens on loopback. A non-loopback
listener must set `TOKEMON_INGEST_TOKEN`; the server fails closed otherwise.

Open [localhost:8080](http://localhost:8080), then sync the current machine once:

```bash
go run ./cmd/tokemon agent --server http://127.0.0.1:8080 --once
```

Leave off `--once` to keep the agent polling. For a multi-machine hub, set a
strong `TOKEMON_INGEST_TOKEN`; the same secret (or
`TOKEMON_DASHBOARD_TOKEN`) is required for dashboard and read-API access via
Basic auth (`tokemon:<token>`) or Bearer auth. Keep the hub on Tailscale,
WireGuard, or an authenticated reverse proxy. Direct public-internet exposure
is unsupported.

### Dashboard sign-in

The dashboard accepts either credential:

- **Dashboard token** — any Basic auth username with the dashboard token as
  the password (`tokemon:<dashboard-token>`), or `Authorization: Bearer
  <dashboard-token>`. With no dashboard token configured it defaults to the
  ingest token; `--dashboard-token` / `TOKEMON_DASHBOARD_TOKEN` overrides
  it, and setting it explicitly empty closes token access.
- **Password account** — for humans who should not hold the raw token.
  Generate a bcrypt hash and set the pair:

  ```bash
  tokemon passwd            # prompts on the terminal
  tokemon passwd --stdin < secret.txt
  ```

  then set `TOKEMON_DASHBOARD_USERNAME` and
  `TOKEMON_DASHBOARD_PASSWORD_HASH` (both together; the server refuses to
  start with only one). Sign in as that username with the plaintext password.
  Passwords are capped at bcrypt's 72-byte input limit — `tokemon passwd`
  warns and refuses longer ones rather than silently hashing only the first
  72 bytes.

Failed dashboard sign-in attempts are throttled per remote address: five
failures within five minutes lock that address out for 15 seconds, doubling
per further failure up to ten minutes; a successful sign-in clears the count.
Point uptime monitors at `/healthz`, which stays outside this throttle.

Precedence for each setting is command-line flag, then environment variable,
then the `--config` server.env file. See DEPLOYMENT.md for the deployment
keys.

The overview shows lifetime tokens, today/week context with a data-freshness pill, token mix, a 53-week activity field, machine health, recent metadata-only sessions, and breakdowns by project, provider, model, and machine. Open `/analytics` for trends, comparisons, filters, selected-breakdown share over time, and JSON or CSV export. `/tokedex` (opt-in via `TOKEMON_ENABLE_TOKEDEX`, default off while the UI matures — see `docs/tokedex-roadmap.md`) renders the bundled YAML model tiers, aliases, pricing provenance, and observed usage context (including uncataloged models); `/sessions` provides a filterable, sortable metadata-only session timeline with JSON and CSV export.

Operator-defined usage budgets (`quotas.yaml`) render on `/analytics` as a quota panel: the current period's cumulative usage against each budget with a linear-pace projection and an overage date; without a quotas file the page simply omits the panel. See DEPLOYMENT.md for the schema.

The machine-health panel breaks connector status down per source: one line per discovered source with a Fresh/Stale/Unknown pill for that source's last successful sync and, when collection failed, the error class — `missing`, `permission`, `timeout`, `other`, or `undelivered` (read locally, but the upload was not confirmed) — so a single quiet connector is visible even while another stays active. Sources are identified by a hash only; local paths never leave the machine.

Read APIs include `/api/v1/analytics/timeline`, `/api/v1/sessions` (plus `/api/v1/sessions/export`), `/api/v1/machines`, `/api/v1/catalog`, and `/api/v1/models`. Filters affect only the requested analytics/session view; lifetime evolution and the primary token counter remain global.

The agent rejects sensitive or unknown outbound fields before upload, and
`tokemon inspect` applies the same check locally. Project labels are normalized
basenames (never full paths); set `TOKEMON_INCLUDE_PROJECTS=false` or pass
`--include-projects=false` when a basename could disclose a sensitive project.
Use `TOKEMON_ADAPTERS` as a provider allowlist and configure generic JSONL only
through explicit paths.

Open `/insights` for evidence-backed momentum, concentration, token-mix, weekday, and time-of-day patterns. Insights are deterministic and local by default; an optional AI recap can be enabled with `TOKEMON_INSIGHTS_OPENAI_API_KEY`. Tokemon then sends only a bounded aggregate card to the OpenAI Responses API, with `store: false`. Raw events, exact timestamps, session IDs, project and machine names, model and provider names, prompts, responses, code, titles, paths, and repository contents are excluded. The model defaults to `gpt-5.6-luna` and can be changed with `TOKEMON_INSIGHTS_OPENAI_MODEL`; compatible gateways can use `TOKEMON_INSIGHTS_OPENAI_BASE_URL`.

## Deploy with Docker Compose

Compose runs Tokemon as a persistent dashboard hub with SQLite data stored under `./data`.

From the repository root:

```bash
export TOKEMON_INGEST_TOKEN="$(openssl rand -hex 32)"
export TOKEMON_UID="$(id -u)"
export TOKEMON_GID="$(id -g)"

docker compose -f deploy/docker-compose.yml up -d --build
curl --fail http://localhost:18787/healthz
```

Then open [localhost:18787](http://localhost:18787). To follow logs or stop the hub:

```bash
docker compose -f deploy/docker-compose.yml logs -f tokemon
docker compose -f deploy/docker-compose.yml down
```

The default port is `18787`; set `TOKEMON_PORT` to change it. Compose requires
`TOKEMON_INGEST_TOKEN` and binds the dashboard to a private network. A reverse
proxy may assert an authenticated identity with `X-Forwarded-User` only when
its source CIDR is configured in `TOKEMON_TRUSTED_PROXY_CIDRS`; strip that
header from untrusted requests. The server applies bounded read, header, write,
idle, and shutdown timeouts; override them with
`TOKEMON_SERVER_READ_TIMEOUT`, `TOKEMON_SERVER_READ_HEADER_TIMEOUT`,
`TOKEMON_SERVER_WRITE_TIMEOUT`, `TOKEMON_SERVER_IDLE_TIMEOUT`, and
`TOKEMON_SERVER_SHUTDOWN_TIMEOUT` (or the matching `serve` flags). `SIGTERM`
and `SIGINT` stop new work, drain in-flight requests for the bounded shutdown
window, and close SQLite before exit. `/healthz` performs a read-only SQLite
probe and returns `503` while the database is unavailable. Authenticated
`GET /metrics` exposes deterministic request, ingest, source-error, stale-agent,
and SQLite latency counters; it never includes event payloads or credentials.
See the [public deployment guide](DEPLOYMENT.md) for multi-machine agents,
macOS supervisors, and release installation.

For WAL-safe, versioned SQLite snapshots, run `tokemon backup create` with an
off-host destination (or schedule `deploy/tokemon-backup.sh`). See the
[backup and restore runbook](DEPLOYMENT.md#back-up-and-restore-sqlite) for
retention, integrity verification, and offline restore steps.

Versioned releases publish architecture-specific, checksum- and Cosign-signed
archives plus an SPDX SBOM. Installers reject unsigned or tampered assets; the
release deployment overlay requires a semver image digest and never uses a
mutable `latest` tag. See [release integrity and safe upgrades](DEPLOYMENT.md#release-integrity-and-safe-upgrades).

## Roadmap

- **Current:** reliable multi-machine collection, metadata-only privacy, analytics, the evolving Tokemon dashboard, and signed macOS and Linux releases.
- **Next:** broader provider fixtures and a smoother install path.
- **Later:** more providers and deeper evolution art.

## Develop

```bash
go test ./...
go run ./cmd/tokemon catalog validate --catalog catalog/models.yaml
go run ./cmd/tokemon art validate --dir web/static/tokemon
```

Run `go run ./cmd/tokemon --help` for the full command list. See
[CONTRIBUTING.md](CONTRIBUTING.md) for the full development workflow.

## Documentation

- [Contributing guide](CONTRIBUTING.md)
- [v0.2 product spec](https://github.com/carteakey/tokemon/blob/main/docs/tokemon-spec-v0.2.md)
- [Visual style guide](https://github.com/carteakey/tokemon/blob/main/STYLE_GUIDE.md)
- [Evolution art QA and release checklist](docs/evolution-art-qa.md)
- [Changelog](CHANGELOG.md)
- [Incident-response runbook](docs/incident-response.md)

## License

Tokemon is released under the [MIT License](LICENSE).
