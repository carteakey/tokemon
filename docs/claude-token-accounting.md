# Claude Code token accounting

Claude Code writes one transcript row per content block (thinking, text, tool
call) and repeats the whole message's `usage` on every row. Adding up rows
counts the same message several times.

## Rule: one event per message

The adapter (0.3.0 and later) stores one event per `message.id` per transcript:

| Field | Taken from |
| --- | --- |
| Event ID, line, timestamp | The message's first row |
| Tokens and cost | The message's last row, whose output count is final |
| Tool calls | Added up over all its rows |

The agent keeps the last message open in its cursor state. If a poll ends in
the middle of a message, the next poll updates the same event.

Total = input + output + cache read + cache write.

## What went wrong before

Adapter 0.2.0 and earlier stored an event for every row, so Claude totals could
read two to three times too high. The audit script counted rows the same way
and so agreed with the wrong total.

Claude Code had the same bug in its own `/usage` stats and fixed it in 2.1.354.
It corrected saved days only where the transcripts were still on disk, so older
days in `~/.claude/stats-cache.json` can still be too high.

## Forked chats

A forked chat copies earlier messages into a new transcript.

- Claude Code's stats count a copied message once.
- The adapter counts it once in each transcript, so days with forks can read
  higher than Claude's.

Counting it once per machine is not implemented. The adapter reads one file at
a time and the hub does not store message IDs.

## Hubs with older history

Updating agents fixes new usage only. Rows already on the hub stay inflated,
and there is no built-in command to correct them. A one-off correction needs
to:

1. Update every agent first, or old agents keep adding repeats.
2. Work out which stored rows share a message. The hub has no message IDs, but
   each event ID is a hash of machine, adapter, file identity, line, timestamp
   and session. Recompute it from the transcripts to find each row's message.
3. Match rows without a transcript only on identical usage within one session.
   This is an estimate: it can leave a few repeats behind.
4. Keep the first row's event ID, so a later rescan refreshes that row instead
   of adding another.
5. Back up, rehearse on a copy, and stop the hub before writing. SQLite locks
   are not reliable between a macOS host and a container's virtual machine.

A full rescan can bring back fork copies that a correction removed.

## Checking it

Compare each day with `dailyModelTokens` in `~/.claude/stats-cache.json`. Those
are local days. They should be equal, except for days with forks and old days
whose transcripts were deleted before Claude Code's fix. The steps are in the
`tokemon-data-audit` skill.
