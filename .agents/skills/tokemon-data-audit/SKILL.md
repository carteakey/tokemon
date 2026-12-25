---
name: tokemon-data-audit
description: Audit Tokemon's stored usage against the local OpenCode, ZCode, Claude Code, Antigravity, Codex, and Hermes sources across the enrolled machines. Use before or after adapter/agent changes, when dashboard numbers look wrong, to validate a backfill, or to check for duplicate or missing events.
tags: [core]
---

# Tokemon data audit

Compare the hub's `usage_events` with each machine's raw sources, per
adapter and per session/file. The goal is to prove whether the stored numbers
match the source, and to explain any difference before changing code.

## Fleet

| Machine | Access | Role |
| --- | --- | --- |
| `Kartikeys-MacBook-Air` (m1) | local | hub: server + agent |
| `Kartikeys-MacBook-Air-2` (m2) | `ssh -i ~/.ssh/id_ed25519_kpc -o IdentitiesOnly=yes m2` | agent |
| `kpc-cachy` | `ssh kpc` | agent |
| `fx505` | `ssh fx505` | agent |
| `raspberrypi` | `ssh pi` (offline as of 2026-10) | agent |

The `m2` SSH config has no `IdentityFile`; pass the key explicitly. The hub DB
is `~/Library/Application Support/Tokemon/tokemon.db`; every agent posts to
`http://100.89.197.43:18787`.

## 1. Fleet state

```sh
sqlite3 "$HOME/Library/Application Support/Tokemon/tokemon.db" "
select id, agent_version, source_count, source_error_count, last_seen_at from machines order by last_seen_at desc;"
sqlite3 "$HOME/Library/Application Support/Tokemon/tokemon.db" "
select machine_id, adapter, count(*), max(timestamp) from usage_events group by 1,2 order by 1,2;"
sqlite3 "$HOME/Library/Application Support/Tokemon/tokemon.db" "
select machine_id, adapter, count(*), max(last_successful_sync), sum(last_error_class<>'') from machine_source_health group by 1,2;"
```

Check the running binary, not the file on disk: a launchd/systemd job can keep
an old inode alive for days.

```sh
~/.local/bin/tokemon version
ps -o pid,lstart,command -p $(launchctl print gui/$(id -u)/com.tokemon.agent | awk '/pid =/{print $3}')
ssh kpc '~/.local/bin/tokemon version; systemctl --user status tokemon-agent --no-pager | head -4'
```

## 2. Per-adapter source comparisons

Always compare **per session or per file**, not only lifetime totals: totals
hide a missing session and hide a duplicated one.

### OpenCode

Source: `~/.local/share/opencode/opencode.db`, table `session_v2` (fall back to
`session` on older installs). One event per session snapshot.

```sh
sqlite3 -header -column ~/.local/share/opencode/opencode.db "
select count(*) sessions,
       sum(tokens_input+tokens_output+tokens_reasoning+tokens_cache_read+tokens_cache_write) total
from session_v2
where tokens_input+tokens_output+tokens_reasoning+tokens_cache_read+tokens_cache_write>0;"
```

DB: `adapter='opencode'`, compare count and `sum(total_tokens)`. Expect
exactly equal; the live session can drift a little between the two queries.

### ZCode

Source: `~/.zcode/cli/db/db.sqlite`, table `model_usage`, grouped by
`session_id, model_id, provider_id`. **Do not sum the cache columns on top of
input**: ZCode's `input_tokens` already includes cache reads and writes. The
adapter stores non-cached input and a total of `input + output + reasoning`.

```sh
sqlite3 -header -column ~/.zcode/cli/db/db.sqlite "
select count(*) groups, sum(inp+outp+reas) total from (
  select session_id, model_id, provider_id,
         sum(input_tokens) inp, sum(output_tokens) outp, sum(reasoning_tokens) reas
  from model_usage group by 1,2,3
  having inp+outp+reas>0);"
```

Expect exactly equal.

### Claude Code (includes Claude Desktop coding sessions)

Source: `~/.claude/projects/**/*.jsonl`. One event per assistant message: Claude
Code writes a row per content block and repeats the usage on each, so count each
`message.id` once per file. Adapters before 0.3.0 stored every row, so their
events read high. Total = input + output + cache_read +
cache_creation (cache_creation can be nested `ephemeral_5m_input_tokens` /
`ephemeral_1h_input_tokens`). Use `scripts/claude_audit.py`:

```sh
python3 scripts/claude_audit.py > /tmp/claude.json   # run on the machine
```

Then group the hub DB by `session_id` for `adapter='claude-code'` and compare
per session. Expect exactly equal for sessions collected entirely by 0.3.0.

Check the source side against Claude's own daily totals too, in
`dailyModelTokens` of `~/.claude/stats-cache.json` (local days). Claude also
counts a message once across forked files, so days with forks read lower there.

A hub whose old history was corrected has fork copies removed too, so its forked
sessions read lower than their transcripts. See
`docs/claude-token-accounting.md`.

Desktop: records with `"entrypoint":"claude-desktop"` live in the same
transcripts and are already counted. Check with:

```sh
grep -rho '"entrypoint":"[^"]*"' ~/.claude/projects | sort | uniq -c
```

Do **not** dedupe identical usage across different session IDs: Claude Code
forks replay the parent's usage into the child transcript, and that is
per-session history.

### Antigravity

Source: `~/.gemini/antigravity-cli/conversations/*.db` (also
`antigravity/` and `antigravity-ide/`). Counters moved to
`steps.metadata` after 2026-08. For `step_type=15`:

- `metadata` field 1 = timestamp: field 1 seconds, field 2 nanos.
- `metadata` field 9 = usage: field 2 input, field 3 output.
- Field 1 is the configured max-output ceiling, **not** output.

Session identity: new events use `sha256:` + SHA-256 of the absolute DB path;
legacy events use the conversation filename UUID. Map each file to whichever
key exists. Use `scripts/antigravity_audit.py`.

Legacy (UUID) events over-state output because the old decoder used field 1;
expect their DB totals to be a few percent above the source. New step events
match the source.

### Codex

Source: `~/.codex/state_*.sqlite`, table `threads`
(`id, tokens_used, rollout_path`). The adapter derives events from rollout
JSONL. Compare per thread:

```sh
sqlite3 -csv ~/.codex/state_5.sqlite "select id,tokens_used from threads where tokens_used>0;"
```

Expect stored ≤ source. A shortfall means rollout coverage is incomplete, not
duplication. Known cause: `archived_sessions/*.jsonl.zst` is not read:

```sh
find ~/.codex/sessions -name '*.jsonl' | wc -l
find ~/.codex/archived_sessions -name '*.jsonl.zst' | wc -l
```

### Hermes

Source: `~/.hermes/state.db` (`sessions`, `session_model_usage`). The adapter
attributes per-model usage and adds a session residual; a naive SQL sum is not
directly comparable. Spot-check totals and treat it as lower priority.

## 3. Data-quality checks

```sh
sqlite3 "$HOME/Library/Application Support/Tokemon/tokemon.db" "pragma integrity_check;"

# Exact duplicate groups. Delete only same-session duplicates; identical
# content across sessions is usually a fork replay and must be kept.
sqlite3 -header -column "$HOME/Library/Application Support/Tokemon/tokemon.db" "
select adapter, count(*) dup_groups, sum(n-1) extra_rows, sum((n-1)*t) extra_tokens from (
  select adapter, machine_id, coalesce(session_id,'') s, timestamp,
         coalesce(input_tokens,-1) i, coalesce(output_tokens,-1) o,
         coalesce(cache_read_tokens,-1) r, coalesce(cache_write_tokens,-1) w,
         coalesce(reasoning_tokens,-1) re, coalesce(total_tokens,-1) t,
         coalesce(cost,-1) c, raw_model, count(*) n
  from usage_events group by 1,2,3,4,5,6,7,8,9,10,11,12
  having n>1) group by adapter;"
```

Before any delete: take a fresh backup and verify it.

```sh
~/.local/bin/tokemon backup create \
  --database "$HOME/Library/Application Support/Tokemon/tokemon.db" \
  --destination "$HOME/Library/Application Support/Tokemon/backups"
```

If a dedupe removes too much (the source has two legitimate identical
records), restore the missing rows from that backup by `event_id`, then redo a
narrowly scoped delete.

## 4. Reporting

Produce one row per adapter per machine:

| Adapter | Machine | Source | Stored | Verdict |
| --- | --- | --- | --- | --- |

Track: sessions/threads/groups, event counts, token totals. Call out live
drift, historical sessions whose transcripts were deleted, legacy decoding
bias, and any source the adapter cannot read yet. Keep the audit in the repo
under `docs/data-audit-<date>.md`, commit it, and list follow-ups.

## Deployment pitfalls

- After replacing the binary on macOS, `codesign --force --sign -` and
  `xattr -d com.apple.provenance`, then `launchctl bootout` + `bootstrap`.
  `kickstart -k` can return `EX_CONFIG 78` with a stale signature cache.
- The hub rejects heartbeats with more than 4096 source entries (was 256);
  m2 reports 297. Verify heartbeats return 200 after an agent update.
- OpenCode migrated `session` → `session_v2`; Antigravity moved counters into
  `steps`. When a source silently stops, check for a renamed table/column
  before assuming the user stopped working.
