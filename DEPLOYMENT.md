# Tokemon deployment

This guide covers the supported public deployment paths for Tokemon: a persistent dashboard hub and optional agents on other trusted machines.

Tokemon has two roles:

- **Hub:** stores usage metadata in SQLite, serves the dashboard, and accepts authenticated agent uploads.
- **Agent:** reads supported local provider metadata, keeps local sync state, and sends metadata-only batches to the hub.

Agents are outbound-only. The hub is the only component that needs a reachable port.

## Choose a setup

| Setup | Best for |
| --- | --- |
| Docker Compose hub | A persistent local or private-network dashboard |
| Native agent installer | Syncing a macOS or Linux machine to an existing hub |
| macOS LaunchAgent scripts | Running a locally built binary under launchd |

Keep the hub behind a private network such as Tailscale or WireGuard, or an
authenticated reverse proxy. The ingest token is required for every
non-loopback deployment. Dashboard and read APIs require Basic auth
(`tokemon:<token>`) or a Bearer token; set `TOKEMON_DASHBOARD_TOKEN` for a
separate credential. Direct public-internet exposure remains unsupported.

For a supported containerized agent with read-only provider mounts, see
[`deploy/agent-container.md`](deploy/agent-container.md) and its Compose
example. The hub Compose service remains the default deployment for the
dashboard.

## Requirements

For the hub, install Docker Engine or Docker Desktop with Compose support. For native agents, use macOS or Linux on arm64 or amd64. Building from source requires Go 1.26.12 or newer; CI and release builds use Go 1.26.12.

## Run the hub with Docker Compose

Run the published image from a checkout of its release. The Compose files use the
model catalog and `./data` folder in that checkout:

```bash
git clone --branch v0.7.0 https://github.com/carteakey/tokemon.git && cd tokemon

export TOKEMON_VERSION=0.7.0
# image-digest.txt reads ghcr.io/carteakey/tokemon@sha256:<digest>
export TOKEMON_IMAGE_DIGEST="$(curl -fsSL "https://github.com/carteakey/tokemon/releases/download/v$TOKEMON_VERSION/image-digest.txt" | sed 's/.*@//')"
export TOKEMON_INGEST_TOKEN="$(openssl rand -hex 32)"
export TOKEMON_UID="$(id -u)"
export TOKEMON_GID="$(id -g)"

mkdir -p data   # create it yourself, or Docker makes it owned by root
docker compose \
  -f deploy/docker-compose.yml -f deploy/docker-compose.release.yml \
  up -d --no-build
curl --fail http://localhost:18787/healthz
# Authenticated dashboard smoke check (do not print the token):
curl --fail -u "tokemon:${TOKEMON_INGEST_TOKEN}" http://localhost:18787/
# Authenticated operational counters (metadata only):
curl --fail -u "tokemon:${TOKEMON_INGEST_TOKEN}" http://localhost:18787/metrics
```

Keep the ingest token somewhere safe: agents need it, and so does Compose the
next time you run it.

To build the image from your checkout instead, run
`docker compose -f deploy/docker-compose.yml up -d --build`.

Open [localhost:18787](http://localhost:18787) to view the dashboard. The default host port is `18787`; set `TOKEMON_PORT` before starting Compose to use another port.

## Composable profiles and agent self-update

The default Compose file passes through the dashboard login settings
(`TOKEMON_DASHBOARD_USERNAME`, `TOKEMON_DASHBOARD_PASSWORD_HASH`), the
Tokedex toggle (`TOKEMON_ENABLE_TOKEDEX`), and the opt-in extension
points (`TOKEMON_ENABLE_MCP`, `TOKEMON_ENABLE_TRANSCRIPTS`,
`TOKEMON_TRANSCRIPTS_DATABASE`). A reference
stack with profile-guarded extensions lives in
[`deploy/docker-compose.profiles.example.yml`](deploy/docker-compose.profiles.example.yml):

```bash
TOKEMON_INGEST_TOKEN=dummy docker compose \
  -f deploy/docker-compose.profiles.example.yml \
  --profile mcp --profile transcripts config --quiet
```

The `mcp` profile adds a sidecar bridge on the Compose network,
and the `transcripts` profile adds the isolated `/transcripts` vault
volume that Cartebase mounts read-only. Both are off by default; see
[docs/architecture-opt-in-stack.md](docs/architecture-opt-in-stack.md)
for the topology and the current support boundary for each profile.

Installed native agents can check for and install a newer release
binary without rerunning the installer:

```bash
tokemon agent update --check           # report whether an update is available
tokemon agent update --version 0.7.0   # install a pinned release
tokemon agent update --dry-run         # verify the download, change nothing
```

`agent update` verifies the release `checksums.txt` SHA-256 before
replacing the binary atomically; agent configuration and local sync
state are preserved.

## Dashboard login form

When a password account is configured (`TOKEMON_DASHBOARD_USERNAME` +
`TOKEMON_DASHBOARD_PASSWORD_HASH`), browsers get a real login page instead of
the Basic Auth prompt:

- `GET /login` renders a CSRF-protected form; `POST /login` verifies against
  the bcrypt hash with the same constant-time username compare and per-IP
  login throttle that protects every dashboard route. The login page returns
  404 when no password account is configured.
- Successful sign-ins set a `tokemon_session` cookie: HttpOnly, SameSite=Lax,
  Secure on TLS (including trusted-proxy-terminated HTTPS), 12-hour lifetime,
  reissued fresh on every login. Changing the username, the password hash, or
  the dashboard token invalidates all sessions.
- The session-signing key is derived from the dashboard token (explicit or
  the ingest-token fallback). A deployment with no dashboard token at all
  uses a random per-process signing key instead: sessions then reset on
  restart, so prefer setting an explicit token when sessions must survive
  one.
- `POST /logout` (button in the dashboard header) clears the cookie. Sessions
  are stateless: there is no server-side revocation, so a copied cookie stays
  valid until TTL or credential rotation.
- Only wrong credentials consume the login-throttle budget; expired or forged
  cookies are cleared and redirect without locking the human out.
- Basic Auth, Bearer tokens, and trusted-proxy identities keep working as
  before — the form is additive. HTML navigations without any credentials
  redirect to `/login`; API callers without credentials still get `401` with
  the Basic challenge.

## Single sign-on (OIDC / Pocket ID)

Tokemon supports standard OpenID Connect Authorization Code flow with PKCE
(`S256`), including [Pocket ID](https://pocket-id.org/), Authelia, Authentik,
and Keycloak. Both confidential clients (`client_secret`) and public PKCE-only
clients are supported:

| Setting | Flag | Purpose |
| --- | --- | --- |
| `TOKEMON_OIDC_ISSUER_URL` | `--oidc-issuer-url` | Provider issuer URL (serves `/.well-known/openid-configuration`) |
| `TOKEMON_OIDC_CLIENT_ID` | `--oidc-client-id` | OIDC client ID (must be set with issuer URL) |
| `TOKEMON_OIDC_CLIENT_SECRET` | `--oidc-client-secret` | Optional client secret for confidential clients |
| `TOKEMON_OIDC_REDIRECT_URL` | `--oidc-redirect-url` | Optional explicit callback URL (defaults to `<scheme>://<host>/auth/oidc/callback`) |
| `TOKEMON_OIDC_PROVIDER_NAME` | `--oidc-provider-name` | Button label on `/login` (defaults to `SSO`) |
| `TOKEMON_OIDC_SCOPES` | `--oidc-scopes` | Space- or comma-separated scopes (defaults to `openid profile email`; `groups` is added automatically when `TOKEMON_OIDC_ALLOWED_GROUPS` is set) |
| `TOKEMON_OIDC_ALLOWED_EMAILS` | `--oidc-allowed-emails` | Optional comma-separated list of allowed verified emails |
| `TOKEMON_OIDC_ALLOWED_GROUPS` | `--oidc-allowed-groups` | Optional comma-separated list of allowed group names |

Pocket ID setup:

1. Create an OIDC client in Pocket ID and register the callback URL
   `<tokemon-url>/auth/oidc/callback` (for example,
   `https://tokemon.example.ts.net/auth/oidc/callback` or your private-network URL).
2. Set `TOKEMON_OIDC_ISSUER_URL`, `TOKEMON_OIDC_CLIENT_ID`, optionally
   `TOKEMON_OIDC_CLIENT_SECRET`, and `TOKEMON_OIDC_PROVIDER_NAME=Pocket ID` in
   `.env` (or `server.env`), plus `TOKEMON_OIDC_ALLOWED_EMAILS` or
   `TOKEMON_OIDC_ALLOWED_GROUPS` if your IdP exposes shared accounts.
3. Restart the hub (`docker compose --env-file .env -f deploy/docker-compose.yml up -d`).

OIDC can be used alone (hiding the username/password form) or alongside a
password account; `POST /logout` and Basic/Bearer API tokens keep working as
before.

## Usage quotas

Optional: define monthly usage budgets and the dashboard plots the current
period against them on `/analytics` (cumulative per-day line, quota marker,
linear-pace projection with an overage date). Quotas are operator-defined in
a static YAML file — providers do not report quota data, and Tokemon never
invents provider-reported numbers:

| Setting | Flag | Purpose |
| --- | --- | --- |
| `TOKEMON_QUOTAS` | `--quotas` | Path to `quotas.yaml`; unset (the default) disables quota tracking |

Example `quotas.yaml`:

```yaml
schema_version: 1
quotas:
  - provider: openai
    label: OpenAI monthly cap
    reset_day: 1
    budget:
      tokens_per_month: 50000000
  - provider: anthropic
    model: claude-opus-5-5
    label: Opus cap
    reset_day: 15
    budget:
      cost_per_month: 250
```

`reset_day` is the day of month the period restarts (1–31; day 29+ clamps to
each month's last day, the standard billing-cycle convention) in the hub's
configured analytics timezone. A `model` field narrows a quota to one model;
omitting `provider` makes a catch-all. Where quotas overlap, each event is
counted by its most specific matching quota only, so a provider+model budget
never shares events with the provider or catch-all budget. Cost
budgets measure priced usage only — a cost quota with no priced rows reads
Unknown, never zero. The same data is available at `/api/v1/quotas`.

## Dashboard authentication

The dashboard (and the read API) accept two credential kinds; configure either
or both:

| Setting | Flag | Purpose |
| --- | --- | --- |
| `TOKEMON_INGEST_TOKEN` | `--ingest-token` | Agent upload credential; also the dashboard token when no dashboard token is set |
| `TOKEMON_DASHBOARD_TOKEN` | `--dashboard-token` | Dashboard + read-API token (Basic auth `tokemon:<token>` or `Bearer <token>`) |
| `TOKEMON_DASHBOARD_USERNAME` | `--dashboard-username` | Human sign-in username; must be set together with the hash |
| `TOKEMON_DASHBOARD_PASSWORD_HASH` | `--dashboard-password-hash` | bcrypt hash of the human password |
| `TOKEMON_ENABLE_TOKEDEX` | `--enable-tokedex` | Expose the `/tokedex` catalog page and its navigation link (default off) |

Generate the password hash with `tokemon passwd` (prompts on the terminal) or
`tokemon passwd --stdin`; the username and hash must be set together or the
server refuses to start. Sign in with Basic auth as that username and the
plaintext password. Passwords are capped at bcrypt's 72-byte input limit:
`tokemon passwd` warns and refuses longer passwords instead of silently
hashing only the first 72 bytes.

Tokedex is opt-in: by default the `/tokedex` and `/catalog` pages answer 404
and no navigation link advertises them, while the catalog read API
(`/api/v1/catalog`) keeps working. Set `TOKEMON_ENABLE_TOKEDEX=true` (or
`--enable-tokedex`) once your deployment wants the page; see
[docs/tokedex-roadmap.md](docs/tokedex-roadmap.md) for what the UI still
needs before it is considered finished.

Failed dashboard sign-in attempts are throttled per remote address: five
failures within five minutes lock that address out for 15 seconds, doubling
per further failure up to ten minutes, and a successful sign-in clears the
count. This bounds password guessing without touching token-authenticated
agent upload or `/healthz`; point uptime monitors at `/healthz`.

Precedence for every setting: command-line flag first, then the environment
variable, then the `--config` server.env file.

Dashboard token access has three states, shown on Settings:

| `TOKEMON_DASHBOARD_TOKEN` | Result |
| --- | --- |
| not set anywhere | Inherited: the ingest token also opens the dashboard and read APIs |
| set to a value | Separate: only that token opens them |
| set, but empty | Closed: no token opens them; agent upload keeps working |

The first source that sets it wins, so an empty environment variable overrides a
value in server.env. A configured password account, OIDC or trusted proxy still
signs in when token access is closed. `--dev-loopback` with no ingest token
still admits loopback requests.

Upgrading: an empty `TOKEMON_DASHBOARD_TOKEN` in the environment or server.env
previously inherited the ingest token and now closes access. Remove the line to
keep inheriting. In a copied Compose file, replace
`TOKEMON_DASHBOARD_TOKEN: ${TOKEMON_DASHBOARD_TOKEN:-}` with a bare
`TOKEMON_DASHBOARD_TOKEN:`, which passes the variable only when it is set.
The server logs `dashboard_token_closed` at startup in the closed state.

The server uses bounded HTTP read, header, write, idle, and graceful-shutdown
timeouts. Set `TOKEMON_SERVER_READ_TIMEOUT`,
`TOKEMON_SERVER_READ_HEADER_TIMEOUT`, `TOKEMON_SERVER_WRITE_TIMEOUT`,
`TOKEMON_SERVER_IDLE_TIMEOUT`, or `TOKEMON_SERVER_SHUTDOWN_TIMEOUT` in the
Compose environment when the defaults do not fit a trusted proxy. `SIGTERM`
and `SIGINT` stop accepting new requests, drain in-flight work for the bounded
shutdown window, and close SQLite. `/healthz` is an unauthenticated readiness
probe backed by `SELECT 1`: it returns `200` only when SQLite is available and
`503` otherwise. `GET /metrics` requires dashboard authentication and reports
process-local request/ingest/source-error counters plus SQLite-derived stale
agents and DB latency; logs are JSON and omit credentials, query strings,
request bodies, and local paths.
Compose binds the dashboard to `127.0.0.1` by default. For remote agents, set
`TOKEMON_BIND_ADDRESS` to the host's private-network bind address (for example
`0.0.0.0`) and keep the port behind Tailscale, WireGuard, or an authenticated
reverse proxy:

```bash
export TOKEMON_BIND_ADDRESS=0.0.0.0
docker compose -f deploy/docker-compose.yml up -d --build
```

The SQLite database persists at `./data/tokemon.db`. The Compose service mounts the model catalog read-only, runs without root privileges by default, and keeps its root filesystem read-only. If the host data directory is owned by a different user, set `TOKEMON_UID` and `TOKEMON_GID` as shown above so SQLite can write its database and WAL files.

Useful service commands:

```bash
docker compose -f deploy/docker-compose.yml ps
docker compose -f deploy/docker-compose.yml logs --tail=100 tokemon
docker compose -f deploy/docker-compose.yml down
```

## Release integrity and safe upgrades

### Pre-tag dry run

Tag only release-ready commits. Before creating `v<VERSION>`, check out the
candidate commit and run the release gates against it:

```bash
git checkout <candidate-sha>
bash deploy/release-check.sh
```

or dispatch the **Release check** workflow with the candidate SHA. The check
runs the headless browser smoke and accessibility regression, builds the image
with the release build args and asserts its `version`/`commit` identity, runs
the trivy HIGH/CRITICAL container gate, and the full test suite with the race
detector. v0.4.2 had to re-point its tag because the container gate first ran
after tagging; this check exists so that failure happens before the tag
exists.

Release artifacts are four architecture-specific archives (macOS/Linux,
amd64/arm64), `checksums.txt`, and an SPDX JSON SBOM. The release workflow
signs the checksums, every archive, and the SBOM with Cosign's keyless GitHub
Actions identity. No private signing key is stored in this repository. The
installer requires Cosign, verifies the certificate identity
`https://github.com/carteakey/tokemon/.github/workflows/release.yml@refs/tags/v<VERSION>`
and the Sigstore OIDC issuer, then checks the archive hash and embedded
`tokemon version` before installation. Missing signatures, a changed archive,
or a mismatched version is a hard failure.

### Download and verify by hand

This needs [Cosign](https://docs.sigstore.dev/cosign/system_config/installation/).
For example, on Linux amd64:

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

### Upgrade a running hub

For an immutable GHCR deployment, use the release overlay with the digest
recorded by CI (there is deliberately no `latest` tag):

```bash
export TOKEMON_VERSION=VERSION_FROM_PUBLISHED_RELEASE
export TOKEMON_IMAGE_DIGEST=sha256:<digest-from-release-image-digest.txt>
docker compose --env-file .env \
  -f deploy/docker-compose.yml -f deploy/docker-compose.release.yml \
  config --quiet
docker compose --env-file .env \
  -f deploy/docker-compose.yml -f deploy/docker-compose.release.yml \
  up -d --no-build
```

Before replacing a running hub, run a read-only release preflight: confirm the
database begins with the SQLite header, `PRAGMA integrity_check` is `ok`, the
schema is supported, and event/token counts are recorded. Create and verify a
WAL-safe off-host snapshot immediately before recreation. If any check fails,
do not run Compose; stop only the Tokemon service and escalate with the
preserved database and snapshot hashes. After start, repeat the integrity,
schema, count, `/healthz`, authenticated dashboard, and metrics checks. A
post-start mismatch is a failed deployment and must not be hidden by an
automatic restart loop.

The portable guards implement this contract without printing row data:

```bash
deploy/deploy-guard.sh preflight \
  --database /var/lib/tokemon/data/tokemon.db \
  --backup-destination /mnt/tokemon-off-host
docker compose --env-file .env \
  -f deploy/docker-compose.yml -f deploy/docker-compose.release.yml \
  up -d --no-build
deploy/deploy-guard.sh postflight \
  --database /var/lib/tokemon/data/tokemon.db \
  --health http://127.0.0.1:18787/healthz
```

Preflight canonicalizes both paths and refuses a backup destination that is
the live database directory, the database itself, or any nested/symlinked path
under that directory. Use a separate mounted/off-host destination; a merely
non-empty path is not sufficient.

`deploy/check-database.sh` refuses a zeroed/non-SQLite file before any Compose
operation. `deploy/test-database-guard.sh` is the regression test for the
incident failure mode.

The upgrade/rollback contract is:

1. Keep the previous immutable image digest and the verified off-host SQLite
   snapshot.
2. Deploy the new semver+digest image with the persistent data mount unchanged.
3. Let the normal schema migration run only after the preflight passes; a
   migration must preserve its versioned before/after snapshot.
4. If health or counts fail, stop the service, restore the last verified
   snapshot using the offline restore procedure, and redeploy the previous
   image digest. Never delete the data directory or Compose volume.

The migration compatibility gate runs on every pull request and release. It
opens a representative old-schema fixture, verifies that the migration keeps
metadata rows and records the rollback snapshot, and exercises the current
WAL mode. Persistent databases, WAL/SHM sidecars, backups, incidents, and
private fixtures are excluded from Git, Docker, and release contexts by
`deploy/release-guard.sh`; the guard fails closed if one is ever tracked or
present in a build context.

Stopping the service does not remove `./data`. Back up the database before making manual repairs or moving it to another host, and never replace it while Tokemon is running.

## Back up and restore SQLite

Use the built-in backup command for a standalone, versioned snapshot:

```bash
tokemon backup create \
  --database ./data/tokemon.db \
  --destination /mnt/tokemon-off-host \
  --retention 10
tokemon backup verify /mnt/tokemon-off-host/tokemon-backup-v4-20260810T000000.000000000Z.db
```

`backup create` uses SQLite `VACUUM INTO`, so committed rows still in the
source WAL are included. It never copies `tokemon.db` or its `-wal`/`-shm`
sidecars. Files are named with the schema version and a UTC timestamp, and
only the newest `--retention` files for that backup destination are retained.
The destination should be an encrypted, mounted off-host volume or another
operator-managed replication target; a successful command exits zero and a
failed destination, integrity check, or equivalence check exits non-zero.

For a repeatable scheduled job, use the portable wrapper and make the
destination available before the scheduler runs it:

```bash
TOKEMON_DATABASE=/var/lib/tokemon/data/tokemon.db \
TOKEMON_BACKUP_DESTINATION=/mnt/tokemon-off-host \
TOKEMON_BACKUP_RETENTION=10 \
  deploy/tokemon-backup.sh
```

For example, a daily cron entry can call the same script (with absolute paths)
and alert on its exit status:

```cron
17 2 * * * TOKEMON_DATABASE=/var/lib/tokemon/data/tokemon.db TOKEMON_BACKUP_DESTINATION=/mnt/tokemon-off-host /var/lib/tokemon/deploy/tokemon-backup.sh >>/var/log/tokemon-backup.log 2>&1
```

Restore only while the service is stopped so the destination lock can be
acquired. Verify the source first, then require `--force` to replace an
existing database:

```bash
docker compose --env-file .env -f deploy/docker-compose.yml stop tokemon
tokemon backup verify /mnt/tokemon-off-host/tokemon-backup-v4-20260810T000000.000000000Z.db
tokemon backup restore \
  --source /mnt/tokemon-off-host/tokemon-backup-v4-20260810T000000.000000000Z.db \
  --database ./data/tokemon.db --force
docker compose --env-file .env -f deploy/docker-compose.yml up -d
curl --fail http://localhost:18787/healthz
```

Before a forced restore, Tokemon creates a verified
`data/backups/tokemon-before-restore-*.db` snapshot. CAR-79 migration snapshots
(`tokemon-v<old>-before-v<new>-*.db`) remain separate and are never pruned by
scheduled-backup retention. A restored older schema is migrated on the next
`serve`/CLI open, with the existing pre-migration snapshot and integrity check
preserved; this is the supported rollback path.

### Database process and retention policy

File-backed Tokemon opens hold an advisory `<database>.lock` for the lifetime
of the server or CLI process. `serve`, `import`, `export`, `purge`, and schema
migrations therefore serialize and deterministically reject a concurrent
database process. Stop the service before restore or other external file
replacement. `backup create` and `backup verify` are read-only SQLite
operations and can run while the server is serving.

`purge --before YYYY-MM-DD` interprets the boundary as midnight UTC and deletes
only events strictly before it. Evolution is derived from the remaining event
total, so deleting history can lower the displayed evolution stage; that is
expected and is covered by the restore/purge checks. Purging events does not
delete any SQLite or off-host backup, so retention cleanup remains an explicit
backup policy rather than an implicit data deletion.

## Install an agent

Use the shared installer to install a checksum-verified release binary and a user-level supervisor:

```bash
bash deploy/install-agent.sh \
  --version 0.7.0 \
  --server https://tokemon.example.ts.net \
  --machine-id laptop \
  --adapters claude-code,codex \
  --token-stdin <<'TOKEN'
replace-with-a-generated-secret
TOKEN
```

The installer selects the matching macOS or Linux architecture, writes a mode-`0600` configuration, preserves the local state database across upgrades, and installs launchd or systemd without requiring root. Use a private server base URL; the installer adds the API paths itself.

For a locally built binary, replace `--version 0.7.0` with `--binary ./tokemon`:

```bash
bash deploy/install-agent.sh \
  --binary ./tokemon \
  --server https://tokemon.example.ts.net \
  --adapters claude-code,codex \
  --token-stdin <<'TOKEN'
replace-with-a-generated-secret
TOKEN
```

Use `--no-supervisor` when another process manager owns the agent. Remove the user-level service and its configuration with:

```bash
bash deploy/install-agent.sh --uninstall
```

The local cursor database is preserved by uninstall so reinstalling the agent does not require a full rescan. For noninteractive installs, provide `TOKEMON_INGEST_TOKEN` in the environment or pipe one line to `--token-stdin`; inline token arguments are rejected so secrets never appear in process arguments.

## macOS-specific installation

For a locally built hub or agent managed by launchd, see the [macOS installer guide](deploy/macos/README.md).

The server installer creates a user-level `com.tokemon.server` LaunchAgent. The agent installer creates `com.tokemon.agent`. Both run as the logged-in user and keep secrets in mode-`0600` configuration files rather than in supervisor arguments.

## Agent configuration

The most common settings are:

```env
TOKEMON_SERVER_URL=https://tokemon.example.ts.net
TOKEMON_INGEST_TOKEN=replace-with-a-generated-secret
TOKEMON_MACHINE_ID=laptop
TOKEMON_SCAN_INTERVAL=1m
TOKEMON_ADAPTERS=claude-code,codex
# Optional: set false to omit even normalized project basenames.
TOKEMON_INCLUDE_PROJECTS=false
TOKEMON_STATE=/Users/example/.local/share/tokemon/state.db
TOKEMON_AGENT_REQUEST_TIMEOUT=30s
# Optional: read Mistral Vibe and API credit balances.
TOKEMON_MISTRAL_API_KEY=replace-with-a-mistral-api-key
# Or, without a key: use a browser's Mistral sign-in (ardia, zen, or firefox).
# TOKEMON_MISTRAL_BROWSER=ardia
# Live Claude 5h/7d limits with this machine's Claude Code sign-in.
# TOKEMON_CLAUDE_LIMITS=true
```

`TOKEMON_MISTRAL_API_KEY` is off by default. When set, the agent asks
`api.mistral.ai` for the account's monthly budget every five minutes and
uploads only the percentage used, the allowance, its currency, and the reset
time. The key stays on that machine. Set it on one agent that is signed in to
the same account in Vibe; the budget is account-wide. The key needs permission
to view organization usage, otherwise the balance stays unknown.

Without a key, set `TOKEMON_MISTRAL_BROWSER` to `ardia`, `zen`, or `firefox` and
sign in at `admin.mistral.ai` in that browser, with the account Vibe uses. The
agent then reads both allowances from the subscription page every five minutes.
If the page changes or the session expires, the balance stays unknown. A key
wins if both are set.

- **Ardia** loads the page in a background tab through its `ardia` command and
  closes it. Ardia must be running, with command control on in its settings.
- **Zen and Firefox**: the agent reads only Mistral's session cookie, which
  gives access to the whole Mistral account, sends it only to
  `admin.mistral.ai`, and never stores, logs, or uploads it. After signing in, a
  running browser can take a while to save the session; restarting it saves it
  at once.

`TOKEMON_CLAUDE_LIMITS=true` asks Anthropic for the account's 5-hour and 7-day
limits every ten minutes, using the Claude Code sign-in in
`~/.claude/.credentials.json`. It is off by default. The sign-in is sent only to
`api.anthropic.com` and is never renewed by Tokemon, so readings pause when it
expires and resume the next time Claude Code runs. Limits are account-wide: set
it on one agent that uses Claude Code often. On macOS, Claude Code may keep its
sign-in in the Keychain, which Tokemon does not read; use
`tokemon claude-statusline` there.

Explicit command-line flags override environment variables. The agent state contains cursors and sync metadata only. Provider files are read locally and are never uploaded as source content.

### Privacy boundary and project labels

The agent applies one outbound guard to both `tokemon inspect` and every event
upload. Unknown event fields, prompt/response text, source code, credentials,
tool arguments, full paths, conversation titles, and unapproved metadata are
rejected before the first request is opened. A rejected batch does not advance
the local cursor or change the hub database.

Provider adapters normalize a working directory to a lowercase basename (for
example, `/Users/alice/work/SecretClient` becomes `secretclient`). This avoids
disclosing a full path, but the basename itself can still identify a sensitive
project. Set `TOKEMON_INCLUDE_PROJECTS=false` (or pass
`--include-projects=false`) to omit project labels while retaining token and
provider totals. You can also use `TOKEMON_ADAPTERS` as an explicit provider
allowlist and leave `TOKEMON_JSONL_PATHS` empty; generic JSONL is never scanned
unless a path is configured. Extension metadata must use the documented
`tokemon_` namespace and must not contain content, path, credential, or URL
values.

## Optional AI insight recap

The `/insights` page always works without an AI provider. To add a short, non-persistent interpretation of its deterministic cards, set these on the hub:

```env
TOKEMON_INSIGHTS_OPENAI_API_KEY=replace-with-a-dedicated-api-key
TOKEMON_INSIGHTS_OPENAI_MODEL=gpt-5.6-luna
```

`TOKEMON_INSIGHTS_OPENAI_BASE_URL` may point at a compatible Responses API endpoint. This is an explicit outbound data flow: the hub sends a bounded aggregate card only, requests structured output with `store: false`, and keeps the result in memory for five minutes. It does not send raw events, exact timestamps, session IDs, project or machine names, provider/model/tool identifiers, prompts, responses, source code, titles, paths, or repository contents. Leave the API key unset to keep Insights fully local and deterministic.

Before each collection pass, the agent checks the hub's `/healthz` endpoint. If the hub is offline, the agent applies its bounded failure backoff without scanning provider histories; cursor state remains unchanged and collection resumes when the hub is healthy.

Health, heartbeat, and ingest calls each use the configured request deadline
(`TOKEMON_AGENT_REQUEST_TIMEOUT`, or `--request-timeout`). A failed or timed
out ingest never commits the local source cursor or event fingerprint, so the
next pass retries the same metadata batch safely.

## Verify a deployment

After starting the hub:

1. Check that `/healthz` returns successfully.
2. Confirm the dashboard loads from the private hub address.
3. Run one agent sync and confirm that the machine appears in the dashboard.
4. Run the next sync and confirm that existing usage is refreshed rather than duplicated.

For a one-time local sync:

```bash
go run ./cmd/tokemon agent \
  --server https://tokemon.example.ts.net \
  --once
```

For a managed agent, inspect the native supervisor logs after installation. The agent reports source health and deployment metadata through its authenticated heartbeat without sending local paths or provider record content.

## Per-source connector health

Every agent heartbeat carries a `sources` list alongside the machine totals:
one entry per discovered source with the adapter name, a `sha256` identity
hash (local paths never leave the machine), the time of the last successful
sync, and — when the latest collection attempt failed — a coarse error class:
`missing` (source absent), `permission` (unreadable), `timeout`, `undelivered`
(read locally, but the upload was not confirmed), or `other`.
Error text is never sent because it can contain local paths.

The dashboard's machine-health panel shows one pill per source: Fresh within
30 minutes of that source's last successful sync, Stale after that, and
Unknown when the source has never synced. A currently failing source reports
its previous successful sync, so a down connector appears as a stale pill
plus its error class instead of disappearing behind the global freshness
number. Agents older than per-source health keep their last reported rows
until a health-aware agent replaces them.

## Upgrade and stop

To rebuild the Compose hub from the current checkout:

```bash
docker compose -f deploy/docker-compose.yml up -d --build
```

To upgrade a native agent, run `tokemon agent update` (see above), or rerun `deploy/install-agent.sh` with the new release version. The installer keeps the existing state database and configuration path.

### First start after upgrading builds covering indexes

Recent releases add covering indexes over `usage_events` so the dashboard's
lifetime-token sum and its by-model and by-project aggregates become
index-only scans instead of full-table scans. The indexes are created
automatically by the migration step (`CREATE INDEX IF NOT EXISTS` under the
database lock, before `serve` starts accepting requests); no operator action
is required.

Expect a one-time build on the first start after upgrading. The cost scales
with history size: on a 118k-event production-shaped copy the
`idx_usage_events_total_tokens` partial index built in ~0.2s and added ~1.3MB;
the two wider aggregate indexes (`idx_usage_events_model_sessions`,
`idx_usage_events_project_sessions`) take longer to build and add proportionally
more disk. Large databases may need a few extra seconds of startup time, and
the database file grows accordingly. Later restarts skip the build, and the
indexes are ordinary SQLite objects covered by `tokemon backup create` and
`restore` like the rest of the schema.

To stop the Compose hub:

```bash
docker compose -f deploy/docker-compose.yml down
```

## Security and privacy

For lost/corrupt data, credential rotation, privacy reports, evidence
preservation, and a disposable recovery tabletop, use the public
[incident-response runbook](docs/incident-response.md).

- Keep the hub on a private network or behind an authenticated proxy.
- Set a strong `TOKEMON_INGEST_TOKEN` for every multi-machine deployment.
- Health is intentionally unauthenticated for liveness checks; protect every
  other route with the dashboard credential. If a reverse proxy terminates TLS
  without forward-auth (such as Tailscale Serve, Cloudflare Tunnel, Caddy, or
  Nginx), configure its source CIDR in `TOKEMON_TRUSTED_HTTPS_PROXY_CIDRS` so
  Tokemon honors `X-Forwarded-Proto: https` for same-origin CSRF checks,
  `Secure` cookies, and OIDC callbacks without trusting `X-Forwarded-User`.
  Only add a proxy CIDR to `TOKEMON_TRUSTED_PROXY_CIDRS` when the proxy
  authenticates users via `X-Forwarded-User` and strips client-supplied copies.
- Event requests are bounded before SQLite mutation: compressed body 10 MiB,
  decompressed body 8 MiB, serialized event batch 4 MiB, and 1,000 events.
  Invalid IDs/timestamps/currency/cost/components or sensitive/oversized
  metadata are rejected as a whole batch, preserving the previous database
  state.
- Store tokens in mode-`0600` files or a platform secret store; do not commit them or bake them into images.
- Run native agents as the local user and containers as non-root.
- Mount provider data read-only when using containers.
- Tokemon collects usage metadata only; prompts, responses, source code, conversation titles, and full repository paths are not part of the default event payload.
