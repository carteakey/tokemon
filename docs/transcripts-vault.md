# Opt-in isolated chat transcript vault

Tokemon's default contract is metadata only: `tokemon.db` stores usage
counts and never prompts, responses, source code, or conversation titles.
The transcript vault is a separate, opt-in feature for deployments that
*also* want searchable chat bodies locally (for example, to mount read-only
in Cartebase's Datasette/DuckDB Studio) without compromising that default.

The vault is a second SQLite database (`tokemon-transcripts.db` by
convention) in its own file, opened only when explicitly enabled. Nothing
transcript-shaped is ever written to `tokemon.db`.

## Double opt-in (fail-closed, off by default)

Both sides must opt in independently; either side off means no capture.

| Side | Setting | Default | Effect when off |
| --- | --- | --- | --- |
| Agent | `TOKEMON_CAPTURE_TRANSCRIPTS` | `false` | The uploader is a strict no-op: no filtering product is sent and no HTTP request is made. |
| Hub | `TOKEMON_ENABLE_TRANSCRIPTS` + `TOKEMON_TRANSCRIPTS_DATABASE` | `false` / empty | Transcript routes answer `404` and the vault file is never opened or created. |

Hub flags mirror the env vars: `--enable-transcripts` and
`--transcripts-database <path>`. When the hub is enabled, startup fails if
the transcripts path is empty or resolves to the same file as the telemetry
database (`--database` / `TOKEMON_DATABASE`). Isolation is physical — a
separate file — not just a separate table.

## Agent capture

`internal/agent` exposes `Client.UploadTranscripts` with a
`TranscriptConfig` built from the environment
(`TranscriptConfigFromEnv`):

- `TOKEMON_TRANSCRIPT_ALLOW_PROJECTS` / `TOKEMON_TRANSCRIPT_DENY_PROJECTS`
- `TOKEMON_TRANSCRIPT_ALLOW_PATHS` / `TOKEMON_TRANSCRIPT_DENY_PATHS`

Lists are comma-separated. Patterns match case-insensitively by exact
name, base name, directory prefix, or `*` glob, against the session's
project and path. Deny always wins; a non-empty allowlist requires a match.

Before upload, the agent filters sessions (and their messages) and redacts
every message body locally. Current built-in adapters remain metadata-only
and do not feed chat bodies into this hook; a future adapter integration
would call the same uploader.

## Redaction (both sides)

Redaction is applied by the agent before upload **and** again by the hub
before storage, so no client can store unscrubbed material through the API.
Scrubbed shapes include:

- PEM private key blocks
- `Bearer ...` tokens
- `sk-...`, `ghp_...`/`github_pat_...`, `xox[bpras]-...` tokens
- `*_API_KEY=...`-style assignments and JSON `"password": "..."` fields
- URL query credentials (`?token=...`)
- AWS access key IDs and JWTs

This is best-effort defense in depth, not a guarantee: arbitrary secrets in
free text can still slip through. Treat the vault file as sensitive raw
material equivalent to the chats themselves.

## Hub endpoints

All routes live under `/api/v1/transcripts/` and exist only when enabled:

- `POST /api/v1/transcripts/batch` — ingest token required (same trust
  boundary as event ingestion). Body: `{"sessions": [...], "messages":
  [...]}`. Re-uploading a `(session_id, message_id)` pair is a duplicate,
  not an error.
- `GET /api/v1/transcripts/search?q=...&limit=20` — dashboard auth.
  Full-text search over message bodies (FTS5 with bm25 ranking and
  snippets; the pinned `modernc.org/sqlite` build ships FTS5).
- `GET /api/v1/transcripts/sessions/{id}` — dashboard auth. One session
  with messages in conversation order.

When disabled, all three answer `404` without touching any transcript
database file.

## Schema (vault file only)

- `transcript_sessions(session_id PK, machine_id, provider, model, tool,
  project, project_path, started_at, ended_at, message_count, created_at,
  updated_at)` — metadata only, no titles.
- `transcript_messages(id PK, session_id FK, message_id, seq, role, content,
  created_at, UNIQUE(session_id, message_id))` — the bodies.
- `transcript_messages_fts` — FTS5 index over `content` (joined back by
  row id), plus a `(session_id, seq)` index for ordered reads.

The vault is WAL-mode SQLite, like the telemetry store. It is **not**
covered by the telemetry backup job; back it up (or intentionally don't)
as its own sensitive artifact.

## Read-only Cartebase mount recipe

Mount only the vault file, read-only. Never mount `tokemon.db` for
transcript queries, and never point Datasette/DuckDB at the live telemetry
database.

DuckDB Studio / DuckDB CLI:

```sql
ATTACH 'path/to/tokemon-transcripts.db' AS transcripts (READ_ONLY);
SELECT * FROM transcripts.transcript_messages_fts
WHERE transcript_messages_fts MATCH 'quokka';
```

Datasette (reads the file without writing to it):

```bash
datasette serve path/to/tokemon-transcripts.db --host 127.0.0.1 --port 8001
```

WAL caveat: a read-only open of a WAL database needs the `-wal` sidecar
reachable (or a checkpointed clean close) to see the newest commits. If
your reader cannot open the WAL, checkpoint the vault (`PRAGMA
wal_checkpoint(TRUNCATE)` via a writer-side connection) or copy the
database trio (`db`, `db-wal`, `db-shm`) together before mounting the copy
read-only. Keeping the vault on the same host as the hub and serving it
loopback/Tailscale-only, like the dashboard, is the intended posture.
