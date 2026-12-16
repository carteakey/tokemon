#!/usr/bin/env python3
"""Aggregate Antigravity usage per conversation database.

Reads only steps.metadata (protobuf) fields: timestamp and input/output token
counters. Transcript/payload tables are never queried.

    python3 antigravity_audit.py > /tmp/antigravity.json

Output: JSON array with one object per conversation DB:
  session   sha256:<sha256(absolute path)>
  uuid      conversation filename UUID (legacy session key)
  steps     number of type-15 steps with counters
  input, output, total

Compare against the hub DB by `session` for new events, or by `uuid` for
legacy events (the pre-migration adapter used the conversation UUID).
"""
import glob
import hashlib
import json
import os
import sqlite3


def varint(data, index):
    value = shift = 0
    while index < len(data):
        byte = data[index]
        index += 1
        value |= (byte & 0x7F) << shift
        if not byte & 0x80:
            return value, index
        shift += 7
    return None, index


def fields(data):
    if not data:
        return []
    index = 0
    result = []
    while index < len(data):
        key, index = varint(data, index)
        if key is None:
            break
        field, wire = key >> 3, key & 7
        if wire == 0:
            value, index = varint(data, index)
            if value is None:
                break
            result.append((field, wire, value))
        elif wire == 2:
            length, index = varint(data, index)
            if length is None or index + length > len(data):
                break
            result.append((field, wire, data[index:index + length]))
            index += length
        elif wire == 1:
            index += 8
            result.append((field, wire, None))
        elif wire == 5:
            index += 4
            result.append((field, wire, None))
        else:
            break
    return result


def field_value(data, wanted, wire):
    for field, field_wire, value in fields(data):
        if field == wanted and field_wire == wire:
            return value
    return None


roots = [
    "~/.gemini/antigravity-cli/conversations",
    "~/.gemini/antigravity/conversations",
    "~/.gemini/antigravity-ide/conversations",
]
paths = []
for root in roots:
    paths.extend(sorted(glob.glob(os.path.expanduser(root) + "/*.db")))

out = []
for path in paths:
    try:
        db = sqlite3.connect(f"file:{path}?mode=ro", uri=True)
        rows = db.execute(
            "select metadata from steps where step_type=15 and metadata is not null"
        ).fetchall()
    except Exception as exc:
        out.append({"path": path, "error": str(exc)})
        continue
    steps = inp = outp = 0
    for (metadata,) in rows:
        usage = field_value(metadata, 9, 2)
        if not usage:
            continue
        # Field 2 is input, field 3 is the generated output. Field 1 is the
        # configured output ceiling and is constant for a conversation.
        input_tokens = field_value(usage, 2, 0)
        output_tokens = field_value(usage, 3, 0)
        if input_tokens is None or output_tokens is None:
            continue
        inp += input_tokens
        outp += output_tokens
        steps += 1
    out.append({
        "session": "sha256:" + hashlib.sha256(path.encode()).hexdigest(),
        "uuid": os.path.basename(path)[:-3],
        "path": path,
        "steps": steps,
        "input": inp,
        "output": outp,
        "total": inp + outp,
    })

print(json.dumps(out, separators=(",", ":")))
