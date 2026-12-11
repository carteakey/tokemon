# Tokemon trailer

A 34.0-second product trailer rendered from code: `scene.html` draws every frame as a pure function of time (`window.__seek(t)`), `build.mjs` drives headless Chromium and `ffmpeg` to render frames, mux audio, and export every companion cut, and `tools/mix.py` mixes the score with sound effects scheduled from `build/sfx.json`.

See [direction.md](direction.md) for the complete creative spec, palette, typography, 120 BPM shot list, and guardrails.

## Prerequisites

- **Node.js** (ESM support, Node 20+)
- **ffmpeg** in `PATH` (`libx264`, `aac`, `loudnorm`)
- **Playwright** installed in `K2` (defaults to `~/repos/k-squared`; override with `K2=/path/to/k-squared`)
- **Python audio environment** (when running `tools/mix.py` to build `build/mix.wav`)

`build.mjs` auto-discovers the Tokemon repository root by walking upward for `go.mod` + `site/public/tokemon/token-dex.png` (override with `TOKEMON_REPO=/path/to/tokemon`) and serves it over an ephemeral `127.0.0.1` HTTP port so `/site/public/tokemon/*.webp`, `/site/public/tokemon/token-dex.png`, `/web/static/tokemon/icons/*.png`, and `/trailer/fonts/*.woff2` all resolve cleanly.

## Scene contract

`trailer/build.mjs` expects `trailer/scene.html` to expose:

- `window.__ready` — `Promise` resolving once fonts and sprites are decoded
- `window.__TOTAL_DURATION__` — total runtime in seconds (`34.0`)
- `window.__FPS__` — frame rate (`60`)
- `window.__SFX__` — cue list serialized to `build/sfx.json`
- `window.__seek(t)` — deterministic render of frame at timestamp `t` (seconds)

`trailer/square.html` exposes `window.__ready` and renders the `1080×1080` transparent-middle frame (`236 px` top band, `608 px` transparent video cutout, `236 px` bottom band) used by `--extras`.

## Rebuild workflow

Run commands from the repository root (or inside `trailer/`):

```bash
# 1. Inspect key frames as PNG stills -> trailer/build/stills/
node trailer/build.mjs --at 0.3,4.8,7.6,10.0,15.0,19.5,25.0,28.5,33.5

# Optional: contact-sheet sample every Nth frame
node trailer/build.mjs --sample 30

# 2. Render full 1920x1080 60 fps video -> trailer/build/video.mp4 + trailer/build/sfx.json
node trailer/build.mjs --workers 5

# Optional range / fps override for partial checks:
# node trailer/build.mjs --from 17.5 --to 23.0 --fps 60

# 3. Mix score + SFX -> trailer/build/mix.wav (-14.0 LUFS; defaults to trim=2.0s for music/eleven-tokemon.flac, or pass --procedural offline)
~/repos/k-squared/.venv/bin/python trailer/tools/mix.py --stems
#    (If trailer/build/mix.wav is absent, --mux writes a silent master copy.)

# 4. Mux master -> trailer/build/tokemon-trailer.mp4 (-14 LUFS / -1.5 dBTP, AAC 256k 48 kHz)
node trailer/build.mjs --mux

# 5. Export square cut, README loops, poster, endcard, and GitHub social preview
node trailer/build.mjs --extras
```

You can also pass `--mux --extras` together to mux and export companion cuts in a single invocation.

### Live scrubbing

Serve the repository root with any static HTTP server and open `/trailer/scene.html` (or `/trailer/square.html`) in a browser to inspect layout and scrub timing interactively.

## Build outputs (`trailer/build/`, gitignored)

| File | Specs |
| --- | --- |
| `build/stills/t<time>.png` | Inspection stills from `--at` or `--sample` |
| `build/video.mp4` | Silent `1920×1080` `60 fps` H.264 render (`libx264 -preset medium -crf 12`, bt709) |
| `build/sfx.json` | Cue list exported from `window.__SFX__` for audio mixing |
| `build/mix.wav` | Mixed stereo score + SFX (produced by `tools/mix.py`) |
| `build/tokemon-trailer.mp4` | Master cut: `1920×1080`, `60 fps`, AAC `256k` `48 kHz`, `-14 LUFS` / `-1.5 dBTP`, `+faststart` |
| `build/square-frame.png` | `1080×1080` transparent-middle PNG captured from `square.html` |
| `build/tokemon-trailer-square.mp4` | Square `1080×1080` `60 fps` cut (`1080×608` master overlaid at `y=236`, `-crf 18`, copied audio, `+faststart`) |
| `build/readme-loop.mp4` | `17.5–23.0 s` (`5.5 s`) evolution loop, `960 px` wide, `30 fps`, `-crf 24`, silent |
| `build/readme-loop.gif` | `17.5–23.0 s` (`5.5 s`) evolution loop, `720 px` wide, `15 fps`, 48-color diff palette, no dither, silent |
| `build/poster.png` | `1920×1080` title frame captured via `window.__seek(7.6)` |
| `build/endcard.png` | `1920×1080` end card captured via `window.__seek(33.5)` |
| `build/social-preview.png` | `1280×640` GitHub social preview (`crop=1920:960:0:60,scale=1280:640:flags=lanczos` from `endcard.png`) |

## Fonts & licensing

All bundled fonts live in `trailer/fonts/` under the SIL Open Font License 1.1:

| Typeface | Font file | License |
| --- | --- | --- |
| Pixelify Sans | `fonts/pixelify-sans-latin.woff2` | `fonts/OFL-pixelify.txt` |
| Silkscreen | `fonts/silkscreen-400.woff2` | `fonts/OFL-silkscreen.txt` |
| JetBrains Mono | `fonts/jetbrainsmono.woff2` | `fonts/OFL-jetbrainsmono.txt` |
| Fredoka | `fonts/fredoka.woff2` | `fonts/OFL-fredoka.txt` |

`trailer/.gitignore` excludes `build/` as well as raw/unlicensed audio files (`music/*.flac`, `music/*.wav`, `music/*.mp3`) so rendered artifacts and score takes never enter git.

## Guardrails

- **Only public evolution forms:** `00 Egg`, `08 Context Dragon`, `13 Inference Leviathan`, and `18 The Singularity`. All 15 sealed stages (`01–07`, `09–12`, `14–17`) remain silhouette-only.
- **No gradients, glow, or blurred shadows:** Follow `STYLE_GUIDE.md` (`#10110f` dark canvas, `#f0ede5` cream, `#9bbba0` sage, `#d2a477` amber, `#d86d60` refusal/error only, hard `0 10px 0 #060705` shadows).
- **Real Tokemon strings only:** All CLI commands, refusal lines, and status output match `cmd/tokemon/main.go`, `internal/usage/privacy.go`, and `site/app/_components/content.ts`.
