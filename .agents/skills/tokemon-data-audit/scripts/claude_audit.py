#!/usr/bin/env python3
"""Aggregate Claude Code usage per session from ~/.claude/projects.

Reads only the numeric usage fields; prompts and responses are never printed.
Claude Code repeats a message's usage on each of its rows, so each message
counts once per file, at its last row's usage.
Output: JSON object keyed by session ID.

    python3 claude_audit.py > /tmp/claude.json

Compare each session with the hub DB:

    select session_id, count(*), sum(total_tokens)
    from usage_events
    where adapter='claude-code' and machine_id=? group by session_id;
"""
import glob
import hashlib
import json
import os

root = os.path.expanduser("~/.claude/projects")
agg = {}

for path in glob.glob(root + "/**/*.jsonl", recursive=True):
    try:
        handle = open(path, "rb")
    except OSError:
        continue
    messages = {}
    with handle:
        for number, line in enumerate(handle):
            try:
                record = json.loads(line)
            except Exception:
                continue
            if record.get("type") != "assistant":
                continue
            message = record.get("message") or {}
            usage = message.get("usage") or record.get("usage")
            if not isinstance(usage, dict):
                continue
            inp = usage.get("input_tokens")
            outp = usage.get("output_tokens")
            cache_read = usage.get("cache_read_input_tokens")
            cache_write = usage.get("cache_creation_input_tokens")
            if cache_write is None and isinstance(usage.get("cache_creation"), dict):
                cache_write = sum(
                    value
                    for key, value in usage["cache_creation"].items()
                    if key.endswith("input_tokens") and isinstance(value, int)
                )
            values = [v for v in (inp, outp, cache_read, cache_write) if isinstance(v, int)]
            if not values:
                continue
            session = record.get("sessionId") or record.get("session_id") or ""
            if not session:
                session = "sha256:" + hashlib.sha256(path.encode()).hexdigest()
            key = message.get("id") or number
            ts = messages[key][-1] if key in messages else record.get("timestamp")
            messages[key] = (session, sum(values), inp, outp, cache_read, cache_write, ts)
    for session, total, inp, outp, cache_read, cache_write, ts in messages.values():
        item = agg.setdefault(session, {
            "n": 0, "total": 0, "input": 0, "output": 0,
            "cache_read": 0, "cache_write": 0, "min": None, "max": None,
        })
        item["n"] += 1
        item["total"] += total
        item["input"] += inp or 0
        item["output"] += outp or 0
        item["cache_read"] += cache_read or 0
        item["cache_write"] += cache_write or 0
        if ts:
            item["min"] = ts if item["min"] is None else min(item["min"], ts)
            item["max"] = ts if item["max"] is None else max(item["max"], ts)

print(json.dumps(agg, separators=(",", ":")))
