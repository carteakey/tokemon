#!/usr/bin/env python3
"""Compose the Tokemon trailer score with ElevenLabs Music from music/plan.json.

Loads ELEVENLABS_API_KEY from the environment or a .env file passed via --env;
the key is never printed or written to disk. Outputs 48 kHz WAV or FLAC via ffmpeg.

usage:
  python3 tools/music.py [--plan music/plan.json] [--seed N] --out build/music/take1.wav [--env PATH] [--flac]
"""
import argparse
import json
import os
import subprocess
import tempfile
import time
import urllib.error
import urllib.request

HERE = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
API_URL = "https://api.elevenlabs.io/v1/music?output_format=mp3_48000_192"
SENSITIVE_HEADER_PARTS = ("key", "auth", "token", "secret", "cookie")


def load_env(path):
    with open(os.path.expanduser(path), encoding="utf-8") as fh:
        for line in fh:
            line = line.split("#", 1)[0].strip()
            if "=" in line:
                k, v = (s.strip().strip("\"'") for s in line.split("=", 1))
                if k.startswith("export "):
                    k = k[7:].strip()
                if k and v and k not in os.environ:
                    os.environ[k] = v


def compose(plan, seed=None):
    api_key = os.environ.get("ELEVENLABS_API_KEY", "").strip()
    if not api_key:
        raise SystemExit("ELEVENLABS_API_KEY is not set (export it or pass --env PATH)")
    chunks = [
        {
            "text": c["text"],
            "duration_ms": c["dur"],
            "positive_styles": plan["global"],
            "negative_styles": plan["negative"],
        }
        for c in plan["chunks"]
    ]
    body = {
        "composition_plan": {"chunks": chunks},
        "model_id": plan.get("model_id", "music_v2_5"),
    }
    if seed is not None:
        body["seed"] = seed
    req = urllib.request.Request(
        API_URL,
        data=json.dumps(body).encode("utf-8"),
        headers={
            "xi-api-key": api_key,
            "Content-Type": "application/json",
        },
    )
    try:
        with urllib.request.urlopen(req, timeout=600) as r:
            return r.read(), dict(r.headers)
    except urllib.error.HTTPError as e:
        raise SystemExit(f"HTTP {e.code}: {e.read().decode('utf-8', errors='replace')[:600]}")


def safe_headers(headers):
    out = {}
    for k, v in headers.items():
        kl = k.lower()
        if kl.startswith(("song", "x-", "character")) and not any(s in kl for s in SENSITIVE_HEADER_PARTS):
            out[k] = v
    return out


def transcode(src_mp3, dst_path, force_flac=False):
    cmd = ["ffmpeg", "-y", "-loglevel", "error", "-i", src_mp3, "-ar", "48000"]
    if force_flac or dst_path.lower().endswith(".flac"):
        cmd.extend(["-c:a", "flac"])
    cmd.append(dst_path)
    subprocess.run(cmd, check=True)


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--plan", default=os.path.join(HERE, "music", "plan.json"))
    ap.add_argument("--out", required=True)
    ap.add_argument("--seed", type=int)
    ap.add_argument("--env")
    ap.add_argument("--flac", action="store_true", help="write 48 kHz FLAC (in addition to WAV if --out ends in .wav)")
    a = ap.parse_args()

    if a.env:
        load_env(a.env)

    with open(a.plan, encoding="utf-8") as fh:
        plan = json.load(fh)

    out_path = a.out
    base, ext = os.path.splitext(out_path)
    if a.flac and not ext:
        out_path = base + ".flac"
        ext = ".flac"

    t0 = time.time()
    data, headers = compose(plan, a.seed)
    os.makedirs(os.path.dirname(os.path.abspath(out_path)), exist_ok=True)

    written = []
    with tempfile.NamedTemporaryFile(suffix=".mp3") as tmp:
        tmp.write(data)
        tmp.flush()
        transcode(tmp.name, out_path, force_flac=(a.flac and ext.lower() == ".flac"))
        written.append(out_path)
        if a.flac and ext.lower() != ".flac":
            flac_path = base + ".flac"
            transcode(tmp.name, flac_path, force_flac=True)
            written.append(flac_path)

    log = {
        "plan": a.plan,
        "seed": a.seed,
        "seconds": round(time.time() - t0, 1),
        "headers": safe_headers(headers),
    }
    with open(out_path + ".log.json", "w", encoding="utf-8") as fh:
        json.dump(log, fh, indent=2)
        fh.write("\n")

    print(f"wrote {', '.join(written)} in {log['seconds']} s")


if __name__ == "__main__":
    main()
