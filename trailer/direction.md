# Tokemon trailer: direction sheet

34.0 s, 1920×1080, 60 fps, 120 BPM. A dense, tactile product walkthrough rendered in code: `scene.html` draws every frame as a pure function of time (`window.__seek(t)`), `build.mjs` renders frames through headless Chromium into `ffmpeg`, and `tools/mix.py` mixes the score with sound effects scheduled from `build/sfx.json`.

## Audience and promise

Developers running multiple coding agents (Claude Code, Codex, GitHub Copilot CLI, OpenCode, Antigravity, OpenClaw, Hermes Agent, ZCode) across more than one machine.

The film promises one concrete thing: **a local-first, metadata-only SQLite hub that collects usage across machines, enforces a strict privacy boundary, tracks calm analytics and plan quotas, and deterministically evolves a 16-bit creature as your lifetime tokens grow.**

It must work completely muted. Bold display lines, mechanical counters, real terminal output, and crisp creature reveals carry every beat without narration or audio.

## What may not change

- **Public evolution art only:** ONLY the four public forms from `site/public/tokemon/` may appear:
  - `00` **Egg** (`/site/public/tokemon/stage-00.webp`, 0 tokens)
  - `08` **Context Dragon** (`/site/public/tokemon/stage-08.webp`, 100,000,000 tokens)
  - `13` **Inference Leviathan** (`/site/public/tokemon/stage-13.webp`, 20,000,000,000 tokens)
  - `18` **The Singularity** (`/site/public/tokemon/stage-18.webp`, 1,000,000,000,000 tokens)
  - Plus `/site/public/tokemon/token-dex.png` and dashboard icons from `web/static/tokemon/icons/`.
- **Sealed stages stay sealed:** The 15 unrevealed forms (Early dossier `01–07`, Titan dossier `09–12`, Cosmic dossier `14–17`) appear ONLY as coarse silhouettes / locked slots. Never reference, import, display, or name any sealed stage asset anywhere in `trailer/`.
- **Pixel art fidelity:** Render all sprites and pixel icons with `image-rendering: pixelated` and crisp scaling. Never smooth, blur, or add glow halos.
- **Real Tokemon strings only:** Every command, error, and status block is lifted verbatim from `cmd/tokemon/main.go`, `internal/usage/privacy.go`, and `site/app/_components/content.ts`:
  - `go run ./cmd/tokemon serve --dev-loopback`
  - `tokemon serve`, `tokemon agent --once`, `tokemon inspect usage.jsonl`, `tokemon status`
  - Privacy refusal: `outbound payload contains disallowed sensitive content: field "prompt" is not approved`
  - `tokemon status` structure: `Stage 08 Context Dragon (...)`, `Lifetime:`, `Today:`, `Week:`, `Data: Fresh · ...`, `Machines: ... connected, ... stale, ... offline`
  - Privacy scope: usage metadata only — never prompts, responses, source code, repository contents, conversation titles, full repository paths, tool arguments, or credentials.

## Palette

Derived directly from `STYLE_GUIDE.md`. **No gradients, no glow, no blurred shadows.** Depth comes strictly from nested dark surfaces, crisp solid borders, and hard `0 10px 0 #060705` drop shadows.

| Token | Hex | Role |
| --- | --- | --- |
| `--bg` | `#10110f` | primary dark canvas |
| `--bg-deep` | `#0b0c0a` | terminal wells and hard blackout ground |
| `--surface` | `#171916` | panel body |
| `--surface-2` | `#1d201b` | raised cards and split-flap tiles |
| `--line` | `#30352d` | structural 1–3 px borders |
| `--line-bright` | `#485044` | emphasized panel borders |
| `--shadow` | `#060705` | hard drop shadow (`0 10px 0 #060705`, zero blur) |
| `--cream` | `#f0ede5` | main text on dark; title and end-card ground |
| `--muted` | `#a2a69b` | secondary text on dark |
| `--mutec` | `#5d6459` | secondary text on cream |
| `--sage` | `#9bbba0` | structural accent on dark (prompts, progress, input/cache, pass states) |
| `--sage-dark` | `#3c6b47` | sage accent on cream |
| `--amber` | `#d2a477` | scarce highlight on dark (output tokens, evolution milestones, plan quotas) |
| `--amber-dark` | `#8f5c2e` | amber accent on cream |
| `--err` | `#d86d60` | error and refusal ONLY (`tokemon inspect` rejection, `blocked.` stamp, 5h limit wall) |

Color restraint rule: sage is structural; amber is scarce; `--err` is reserved exclusively for refusal/limit walls. Never introduce extra semantic hues when sage, amber, cream, or muted text does the job.

## Typography

All four typefaces are SIL Open Font License 1.1 and bundled locally in `trailer/fonts/` with matching `OFL-*.txt` license files:

| Role | Face | Weights | File | Notes |
| --- | --- | --- | --- | --- |
| Display & wordmark | **Pixelify Sans** | 600–700 | `fonts/pixelify-sans-latin.woff2` | `TOKEMON` wordmark, creature names, hero display lines |
| Kickers & headers | **Silkscreen** | 400 | `fonts/silkscreen-400.woff2` | uppercase labels, badges (`METADATA ONLY`), tight tracking |
| Counters, terminals & JSON | **JetBrains Mono** | 500–700 | `fonts/jetbrainsmono.woff2` | `font-variant-numeric: tabular-nums` for split-flap odometer, CLI commands, payloads |
| Secondary lines (optional) | **Fredoka** | 500–600 | `fonts/fredoka.woff2` | compact supporting lines where monospace is too wide |

## Motion & timing

- **Grid:** 120 BPM (`0.5 s` / 30 frames per beat) at `60 fps` (`window.__FPS__ = 60`, `window.__TOTAL_DURATION__ = 34.0`). Cuts land on beats.
- **One hero move per shot:** Keep the focal action unmistakable; stagger secondary reveals rather than fading everything in at once.
- **Signature transition (used twice, nowhere else):** 8×8 Bayer pixel dissolve to cream (`#f0ede5`) in `24 px` blocks over `15 frames` (`0.25 s`) at `5.75–6.0 s` and `29.75–30.0 s`.
- **CRT power-cut & blackout:** Crisp 9-frame CRT collapse (`27.0–27.14 s`) into a solid `--bg-deep` (`#0b0c0a`) blackout (`27.14–27.25 s`) while the score tape-stops across `27.0–28.0 s`.
- **Sync:** Sound effect first peaks land one frame after their visual hit; `scene.html` exports `window.__SFX__` so `build.mjs` writes `build/sfx.json` for `tools/mix.py`.
- **Holds:** Text stays stationary while read; the end card holds for a full `4.0 s` (`30.0–34.0 s`).

## 34.0 s shot list (120 BPM, 60 fps)

| Time (s) | Shot | On-screen content & hero move |
| --- | --- | --- |
| `0.0–5.75` | **The blind spot** | 5 coding agents across 3 machines, scattered local logs (`~/.claude/projects`, `~/.codex/sessions`, `opencode.db`, etc.), climbing blind until the red (`--err`) 5h limit wall slams in at `4.5 s`. |
| `5.75–6.0` | **Bayer dissolve to cream** | 8×8 Bayer pixel dissolve to `--cream` (`#f0ede5`), `24 px` blocks, `15 frames`. |
| `6.0–8.0` | **Title** *(on the drop)* | `token-dex.png` + `TOKEMON` (`Pixelify Sans` 700) + *your coding tokens are evolving.* on cream (`poster.png` captured at `7.6 s`). |
| `8.0–12.0` | **Multi-machine collection** | `tokemon serve` + `tokemon agent --once`; 4 machine cards stream metadata-only envelopes into a single local `tokemon.db`. |
| `12.0–17.5` | **Privacy gate** | `tokemon inspect usage.jsonl` hits real refusal (`outbound payload contains disallowed sensitive content: field "prompt" is not approved`), terminal pane shakes and takes a hard `--err` `blocked.` stamp; next payload strips unapproved fields and passes `metadata only ✓` in `--sage`. |
| `17.5–23.0` | **Watch it evolve** *(README loop cut-down)* | Mechanical split-flap odometer clicks past `100,000,000`; Stage `00 Egg` evolves to Stage `08 Context Dragon`; 4-form public ladder (`00 Egg`, `08 Context Dragon`, `13 Inference Leviathan`, `18 The Singularity`) with 15 sealed silhouette slots. |
| `23.0–27.0` | **Calm analytics & plans** | Input/Output segmented meter (sage input, amber output), `91.7%` cache hit, 53-week pixel activity field, `/plans` 5h/7d quota pace bars, and `$0.16 eff. / task` (`4.8x` plan multiplier). |
| `27.0–27.25` | **CRT power-cut** | 9-frame CRT collapse into solid `--bg-deep` (`#0b0c0a`); score tape-stops across `27.0–28.0 s`. |
| `27.25–29.75` | **Own your data** | `no cloud.` / `one Go binary. one SQLite file.` alongside real `tokemon status` output. |
| `29.75–30.0` | **Bayer dissolve to cream** | 8×8 Bayer pixel dissolve to `--cream` (`#f0ede5`), `24 px` blocks, `15 frames`. |
| `30.0–34.0` | **End card** *(on final chord)* | `token-dex.png`, `TOKEMON`, *your coding tokens are evolving.*, `$ go run ./cmd/tokemon serve --dev-loopback`, and `tokemon.lol · github.com/carteakey/tokemon` (`endcard.png` captured at `33.5 s`). |

## Delivery formats

- **Master 16:9 (`build/tokemon-trailer.mp4`):** `1920×1080`, `60 fps`, `34.0 s`, H.264 High (`libx264`, bt709, `yuv420p`), AAC `256k` `48 kHz`, loudness-normalized to **`-14 LUFS`** / **`-1.5 dBTP`** true peak ceiling, `+faststart`.
- **Square 1:1 (`build/tokemon-trailer-square.mp4`):** `1080×1080`, `60 fps`, `square.html` frame (`#10110f`, 236 px top and bottom bands bordered by `3 px` `#30352d` hairlines) with the 16:9 master scaled to `1080×608` (Lanczos) overlaid at `y=236`, `-crf 18`, audio stream copied, `+faststart`.
- **README loop (`build/readme-loop.mp4`, `build/readme-loop.gif`):** `17.5–23.0 s` (`5.5 s`) silent slice of the odometer + `00 Egg` → `08 Context Dragon` sequence (`960 px` 30 fps `-crf 24` MP4; `720 px` 15 fps 48-color `stats_mode=diff` `dither=none` GIF).
- **Stills (`build/poster.png`, `build/endcard.png`, `build/social-preview.png`):** `1920×1080` title frame (`t=7.6 s`), `1920×1080` end card (`t=33.5 s`), and GitHub `1280×640` social preview cropped (`1920:960:0:60`) and Lanczos-scaled from `endcard.png`.

## Hard guardrails & banned list

- **Zero sealed stage references:** Never reference, bundle, or depict any sealed stage image or name (stages `01`–`07`, `09`–`12`, and `14`–`17` remain sealed silhouettes only). Only public forms `00 Egg`, `08 Context Dragon`, `13 Inference Leviathan`, and `18 The Singularity` are permitted.
- **Real strings only:** No invented CLI subcommands, fake flags, or unverified error messages; capture all copy from `cmd/tokemon/main.go`, `internal/usage/privacy.go`, and `site/app/_components/content.ts`.
- **No visual gimmicks:** No glow, no bloom, no lens flares, no gradients, no glassmorphism, no blurred drop shadows (hard `0 10px 0 #060705` shadows only).
- **No fake OS/IDE chrome:** No macOS traffic-light dots, no fake VS Code windows or faux browser chrome.
- **No franchise references:** Never mention or imitate Pokémon or The Pokémon Company marks, pokéballs, or game UI trademarks.
- **No corporate hype copy:** Ban empty buzzwords ("supercharge", "10x", "revolutionize", "AI-powered insights", "seamless observability"). Show the numbers and commands; let them speak.
- **Motion hygiene:** Never exceed 3 flashes per second; never move body text while the viewer is reading it; never animate opacity with spring overshoot.
