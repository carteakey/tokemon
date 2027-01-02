## 0.8.0

Chart-led Insights and in-place dashboard navigation, `tokemon stats` on the
CLI, provider billing meter comparisons, accurate one-hour Claude cache pricing,
session resume commands, and Tokedex drag-and-drop.

**Before upgrading:** update the hub and its model catalog first, then every
agent. The hub database moves to schema v15 the first time it starts.

### Added

- **`tokemon stats` CLI command.** Read-only usage summary from the terminal
  mirroring the dashboard windows and breakdowns (`--period`, `--dimension`,
  `--json`).
- **Provider billing meter comparison.** Insights Plans reconciles provider
  dollar meters against the local API-equivalent ledger, leaving local
  estimates as Unknown when usage is not priced in USD.
- **Session resume commands.** A **Resume** copy button next to **Copy ID** on
  sessions copies the CLI resume command for the session's harness (`claude`,
  `codex`, `opencode`, `agy`, `vibe`, `zcode`, `muse`, `copilot`, `hermes`,
  `pi`), skipping opaque hashed IDs.
- **Tokedex drag-and-drop.** Drag active model cards across tiers or reorder
  them within a tier on the Tokedex board, saved locally alongside **Reset
  custom tiers**.

### Changed

- **Chart-led Insights and in-place navigation.** Insights leads with charts
  and starts Plans on active subscriptions; switching dashboard pages and
  Insights tabs updates the document in place without a full reload.
- **More compact Settings and lists.** Settings shows one task at a time,
  detected plan editors open one at a time, long plan/model/alias lists stay
  compact on larger hubs, and expanded quota and weekly tables scroll cleanly
  on phones.
- Recharging bar sample age moves to a tooltip instead of crowding the meter.
- Public front-page README with the hatched-egg launch trailer and Claude Code
  token accounting documentation (`docs/claude-token-accounting.md`).

### Fixed

- **One-hour cache writes use their own price.** Claude Code mostly writes to
  the one-hour cache, which Anthropic bills at twice the input price, but every
  write was priced at the five-minute rate. API values for Claude read too low.
  Agents re-read the transcripts they still have once, and existing events are
  updated, not duplicated. Older events, whose transcripts are gone, keep their
  old price.
- **Available-now windows stay paired.** Live five-hour and weekly limits keep
  their stable order, missing readings stay Unknown with clearer reset copy
  (`Reset · updates on next check`), and superseded Codex 30-day windows are
  dropped.
- **Cleaner account and plan detection.** Bare provider-only hint rows fold
  into keyed accounts, and fleet detected plans resolve by consensus rather
  than whichever heartbeat arrived last.
- **Insights "When you work" view toggle.** Navigating to Insights in place no
  longer stacks the Hour and Day histograms together.

## 0.7.0

Corrects Claude Code totals that read too high, keeps Codex accounts apart when
you switch between them, and adds limits and plans to the MCP server.

**Before upgrading:** update the hub and every agent. The Claude Code and Codex
fixes run in the agent. The hub database moves to schema v14 the first time it
starts, which removes duplicate Codex rate-limit samples.

### Fixed

- **Claude Code usage counts each message once.** Claude Code logs a row per
  content block and repeats the message's usage on every one, and agents counted
  them all, so totals could read two to three times too high. Usage already on
  the hub is not corrected. See `docs/claude-token-accounting.md`.
- **Codex rate-limit samples are stored once.** Switching accounts could record
  the same sample again under another account.
- A free Codex account that only has a 30-day limit is marked as free.
- Single sign-on works when you open the dashboard at a different address from the
  one in `TOKEMON_OIDC_REDIRECT_URL`. Sign-in moves to that address first.

### Added

- **Codex account switches.** The agent notices when Codex changes account and
  credits usage to the account active at the time. It keeps only timestamps and
  hashed account keys, in a file beside its state.
- **HTTPS proxies without sign-in.** `TOKEMON_TRUSTED_HTTPS_PROXY_CIDRS` lists
  proxies that only handle HTTPS, such as Tailscale Serve or Caddy. Tokemon then
  accepts logins and sets secure cookies behind them, without trusting
  `X-Forwarded-User`.
- **Three MCP tools:** `get_plans`, `get_available_limits` and
  `get_rate_limit_forensics`.

### Changed

- The Overview shows the 5-hour and weekly limits side by side.
- Changing the breakdown, period or filters on the Overview updates the page in
  place, without a full reload.

## 0.6.1

- Mistral Vibe and Muse Code usage now shows its project. Agents re-read the
  logs they still have once, and existing events are updated, not duplicated.
- Vibe helper sessions report the model they ran on instead of `unknown`.
- Prices for Claude Opus 5.6 and Sonnet 5.6, GPT-6.3 Astra, Gemini Helium,
  Mistral 5 Flash and Nano, and Nemotron 3 Ultra. OpenCode's free models count
  as $0. The hub prices past usage of these models when it starts.
- The README opens with a quick start for one machine.

## 0.6.0

A new look led by the creature, live Claude and Mistral quotas, Muse Code and
Mistral Vibe tracking, single sign-on, an MCP server, and a simpler Overview,
Insights and Sessions.

**Before upgrading:** Tokedex is now off by default, the Postgres profile is
gone, and an empty `TOKEMON_DASHBOARD_TOKEN` now closes token access. Details
are below.

### Added

- **Muse Code and Mistral Vibe** usage, both on by default.
- **Single sign-on.** The dashboard can use an OIDC provider, with allowlists for
  emails and groups. See DEPLOYMENT.md.
- **Read-only MCP server** over HTTP (`TOKEMON_ENABLE_MCP=true`) or stdio
  (`tokemon mcp`), so agents can ask about usage. Off by default.
- **Per-machine ingest tokens**, created and revoked in Settings.
- **`tokemon agent update`** installs a newer release after checking its
  checksum.
- **Daily summary** of usage metadata, from `tokemon insights daily` or the API.
- **Plan value.** Insights compares what each subscription costs with the work
  it did, and shows how full its 5-hour and weekly limits get.
- **Transcript vault.** An opt-in, separate database for chat transcripts. Off by
  default; the core hub still stores usage metadata only.
- **Mistral credits.** With `TOKEMON_MISTRAL_API_KEY` set on one agent, the
  Overview shows remaining Vibe and API credits for the month. Off by default.
  Quota samples gain an optional allowance and currency (schema v13).
  Without a key, `TOKEMON_MISTRAL_BROWSER=ardia`, `zen` or `firefox` uses that
  browser's Mistral sign-in instead.
- **Live Claude limits.** `TOKEMON_CLAUDE_LIMITS=true` on one agent reads the
  5-hour and 7-day limits with Claude Code's sign-in, even while Claude Code is
  idle. Off by default.

### Changed

- **Tokedex is off by default.** Set `TOKEMON_ENABLE_TOKEDEX=true` to keep the
  page.
- **New look, led by the creature.** The dashboard takes its plum and ember
  palette from the creature art. Fredoka replaces the pixel font, small all-caps
  labels are gone, and panels have pixel-stepped corners. The next form waits as
  a silhouette at the end of the evolution bar, quotas show as energy cells, and
  used-up quotas fold away under Recharging. The phone view no longer draws a
  handheld frame. The pixel-art stat icons are back, and the activity
  calendar is open by default.
- **Sessions on phones.** Two-line results, filters behind one button, and one
  Export menu. Going back from a session keeps the list's place.
- **Insights opens with findings.** Up to three lead Patterns, hours and weekdays
  share one "When you work" panel, and report actions live under Reports.
- **Four view groups replace the 43 view checkboxes.** Primary panels are always
  shown. Overview links to Settings when a machine needs attention.
- The dashboard reads only what its visible panels need.
- **Simpler "Available now".** One line per quota pool, showing the window that
  runs out first. Accounts without live data collapse into one list.
- **Codex thread totals now carry a residual.** Detailed rollout totals
  (`total_token_usage.total_tokens` deltas) remain the primary count. When a
  thread's `tokens_used` counter exceeds the detailed total, the gap is stored
  as an aggregate residual in the new `codex_thread_totals` table (schema v6),
  and lifetime per thread is `max(detailed, tokens_used)`. Archived or deleted
  rollouts no longer drop usage, and a stale counter no longer hides detailed
  data. See `docs/codex-token-accounting.md`.
- **Evolution forms naming and sprite cleanup pass.** Eliminated repeated
  prefixes and late-game sci-fi drift across 9 sealed evolution forms (`03
  Prompt Imp`, `04 Cache Cub`, `05 Vector Lynx`, `07 Agent Hound`, `11 Attention
  Seraph`, `12 Latent Core`, `15 Tensor Weaver`, `16 Lattice Spire`, `17
  Gradient Engine`) while keeping all 4 public forms unchanged. Cleaned 17
  chroma-key speckle artifacts and green fringe pixels from `stage-09.png` and
  padded it from `568×640` to `640×640` for a uniform square canvas across all
  19 stages; rescaled `stage-18.png` (`The Singularity`, +`stage-18.webp`) and
  `stage-01.png` (`Bitling`) cleanly via nearest-neighbor for better presence
  and readability.

### Fixed

- **Security: Go 1.26.12.** Fixes GO-2026-7037, 7039, 7049, 7051 and 7052 in
  `net/http` and `mime/multipart`, all reachable from the hub or the agent.
- Claude transcripts containing a very large request record no longer lose all
  their usage; only that record is skipped.
- Several dashboard loads at once could exhaust the read pool and hang.
- JSONL export and import reproduce the same totals and account keys, including
  Codex threads that are only partly covered by detailed events.
- A source shows as synced only after its usage reached the hub. Undelivered
  scans report the `undelivered` error class.
- Vibe usage is linked to the signed-in Mistral account. Existing events
  are updated once if Vibe still keeps their journals; older ones stay
  unlinked.
- The lifetime counter no longer clips its last digit on phones.
- Codex 30-day limit hits are no longer reported as weekly hits.
- Saved Insights views reopen on the tab they were saved from, and a failed
  save now says so. The Brief link keeps the active filters.
- Saving aliases is all-or-nothing.
- An empty `TOKEMON_DASHBOARD_TOKEN` now closes token access from the
  environment and server.env too, as documented. **Before upgrading**, remove
  empty assignments you want to keep inheriting, including
  `${TOKEMON_DASHBOARD_TOKEN:-}` in copied Compose files. See DEPLOYMENT.md.
- Antigravity's reported adapter version matches the one on its events.

### Removed

- The Postgres Compose profile and `TOKEMON_DATABASE_URL`; the hub never read
  either.

## 0.5.0

A major speed, UI/UX, and utility release: split SQLite read/write pools with
single-pass analytics and gzip/immutable asset delivery, shared dashboard chrome
with clickable drill-downs and live in-place updates, upgraded sessions and
Tokedex detail views, SQLite-backed editable quotas, Codex `.jsonl.zst` and
Antigravity `cache_read_tokens` / `reasoning_tokens` accuracy fixes, `tokemon
status` CLI, automated daily WAL-safe backups, and an authenticated
`/api/v1/card.svg` share card.

### Added

- **Slices 3–4 UI, investigation, and utility features.** Extracted shared
  `web/static/tokemon/base.css` and `internal/api/templates/chrome.html`
  partials across all 7 pages (#22), added clickable Overview/Analytics/heatmap/trend
  drill-downs, decluttered the Analytics filter bar with active filter pills and
  auto-submit, replaced the 60s full-page reload on `/` with ETag-driven in-place
  updates, upgraded `/sessions` with project filter, search, pagination, and a
  metadata-only `/sessions/<id>` detail page, added roving-tabindex 24h rhythm
  readouts on `/insights`, and upgraded `/settings` with usage-sorted filterable
  aliases, SQLite-backed editable quotas (schema v5), optional quota overage
  alerts, and last-backup age.
- **Analytics efficiency metrics, streaks, Tokedex detail, CLI status, and share
  card.** Added Estimated Cache Savings (`$X saved`), effective `$/1M` tokens,
  per-dimension cache hit rates, Activity Streaks (`current`/`longest` + peak
  day), custom `from`/`to` date ranges, `/tokedex/<model>` detail view with 30d
  what-if pricing, `tokemon status` (`--short`/`--json`), built-in daily WAL-safe
  automated backups, and authenticated aggregate-only `/api/v1/card.svg` (#21).
- **Codex `.jsonl.zst` archived rollouts & `claude-desktop` harness.** The Codex
  adapter now reads zstd-compressed archived rollouts alongside live JSONL logs,
  and the Claude adapter distinguishes `entrypoint=claude-desktop` sessions.
- **Opaque-box E2E suite (`internal/e2e/`, `//go:build e2e`).** Added 368 E2E
  tests (386 checks with subtests) covering all 4 slices and live workflows. See
  `docs/delivery-report-2026-11-24.md`.

### Performance

- **SQLite read/write pool split, incremental facets, single-pass Analytics, and
  HTTP/asset delivery.** Split writes (`SetMaxOpenConns(1)`) from a read-only
  pool (`?mode=ro`, `SetMaxOpenConns(4)`) with WAL PRAGMAs, updated `Facets`
  incrementally on ingest, merged `Analytics` summary/points/share into one
  streaming pass, deduplicated `Overview` `ByMachine` scans, capped `/` sessions
  to `LIMIT 8`, added SWR + coalescing to evolution, quotas (#38), sessions,
  Tokedex, and insights, guarded startup Codex dedup behind `user_version`,
  added outbound gzip compression, immutable `?v=` `/static/` caching, lossless
  PNG optimization, LCP `fetchpriority="high"`, and `content-visibility: auto`.

### Fixed

- **Antigravity captures `cache_read_tokens` and `reasoning_tokens` (`v0.3.0`).**
  `decodeStepMetadata` and `decodeGenerationMetadata` previously read only
  uncached input (field 2) and output (field 3 / legacy field 1), omitting
  `cache_read_tokens` (field 5) and `reasoning_tokens` (field 9). The adapter
  now decodes both fields, prefers actual output (field 3) on legacy records,
  honors incremental step offsets for `0.3.0` cursors, and rotates cursor
  identity so upgrading agents backfill cleanly while `Store.Ingest` replaces
  superseded pre-`sha256` UUID rows without double-counting. On the primary Mac
  hub this recovered 1.72B cached tokens across 327 conversations.
- **Dashboard hygiene fixes (Slice 1).** Grouped `machine_source_health` rows by
  adapter with collapsed `<details>` for stale/errored sources, fixed Analytics
  breakdown and Usage Share legend ignoring `MachineAliases`, localized "When"
  and "Last seen" timestamps to the configured reporting timezone with
  `<time datetime>`, pre-rendered hero `TokenComposition`, and respected
  `autoPaused()` in `pollLifetime`.
- **The dashboard server runs at interactive scheduling priority.** The macOS
  LaunchAgent was written with `ProcessType=Background`, so launchd scheduled
  the hub at priority 4 and stretched every request under load. The installer
  now writes `ProcessType=Interactive`, and the installer smoke asserts the
  plist value. On the live hub the process priority moved from 4 to 31:
  `/analytics` median 17ms → 8ms (max 2.5s → 18ms), `/sessions` median 450ms →
  70ms (max 3.1s → 115ms), `/healthz` max 669ms → 1.2ms. See
  `docs/analytics-latency.md`.
- **A valid session is no longer throttled.** `dashboardAuth` checked the login
  throttle before the session cookie, so a locked-out IP (a shared/NAT address,
  or anyone who mistyped a password earlier) got `429` even with a valid
  session. The cheap HMAC cookie is now validated first; the throttle runs only
  for requests that still present credential material, before any bcrypt work.
  Bare navigations no longer consume the login budget, and the `POST /login`
  throttle is unchanged. Fixes #40.
- **Analytics invalidations are coalesced behind a 2s window.** Every accepted
  ingest invalidated the analytics cache, so a steady stream started a ~0.5s
  refresh roughly once per ingest. An entry refreshed within
  `analyticsMinRefreshInterval` now defers its next refresh to the window's
  end, so a burst of N ingests starts at most one recompute. Stale-while-
  revalidate is unchanged; the cost is at most 2s of extra staleness after an
  ingest. Verified on a scratch instance: a single ingest appeared in 131ms, a
  10-event burst coalesced to one refresh and appeared after ~2.0s with no
  events lost.
- **Overlapping quotas no longer double-count.** `Store.QuotaStatus` measured
  every configured quota independently, so an event inside a provider+model
  quota also counted toward the provider quota and a catch-all, contradicting
  the documented "most specific matching quota applies" rule. Each event is now
  attributed to exactly one quota — the most specific match — and specificity
  ranks by the number of non-empty match fields, so a model-only quota beats a
  catch-all deterministically. Fixes #36.
- **`reset_day` 29–31 is accepted and clamps as documented.** `Validate`
  rejected anything above 28, so the documented "day 31 resets on Feb 28/29"
  clamping path was unreachable from config. `reset_day` now accepts 1–31 and
  the clamping is pinned by tests for February (leap and non-leap) and 30-day
  months. Fixes #37.
- **The dashboard pre-render is published with its overview entry.** The
  background overview refresh installed the new entry and only then rendered
  the page, so a `GET /` in that window missed the page cache and rebuilt it on
  the request path — including a `Sessions` query that queued behind the
  analytics refresh (756–934ms observed). The rendered page now rides on the
  overview entry and is built before the entry is published, so a fresh
  overview is never visible without its page and the two can never be stitched
  from different entries. Measured on a 20k-event synthetic database: 80.7ms
  median request-path rebuild vs 27.8µs for the pre-rendered page. Warm `/` on
  the live hub is 0.6–1.6ms. See `docs/analytics-latency.md`.

### Accessibility

- **Overflowing regions are keyboard-reachable.** The overview's daily activity,
  machine health, and recent sessions regions (and the analytics usage-share
  chart) scroll horizontally at common widths but had no `tabindex`, so a
  keyboard-only user could not scroll them. They now expose
  `tabindex="0" role="region"` with a descriptive label; the analytics
  dimension nav gets a `tabindex` only, so it keeps its navigation landmark.
- **The browser gate now renders three viewports.** Every gated page runs at
  1280×800, 768×900, and 390×844 with the shared invariants and the axe scan,
  so narrow-width accessibility is no longer unguarded. `/insights` and
  `/login` joined both gates; doing so surfaced and fixed two pre-existing
  `/insights` violations (insight cards missing a `role="list"` parent, and the
  Apply-filters button inheriting the UA button fill at 2.36:1 contrast). The
  axe allowlist stays empty.
- **Small consistency fixes:** the sessions export links are grouped instead of
  pushed to opposite ends of the header, and sortable session headers finally
  have a hover/focus/active style (`.session-sort` had no CSS rule at all).
- **Form controls meet the 3:1 non-text contrast floor.** Control borders used
  `--line-bright` (2.11:1 against the panel), below WCAG 1.4.11's requirement
  for UI component boundaries — and axe's A/AA tag set does not test it. A
  separate `--control-border` token (`#66705f`, 3.41:1) now applies to form
  fields and interactive buttons only; panels, cards, tables and pills keep the
  deliberate heavier border. `assertContrastPolicy` guards the token at ≥3:1.
- **Hero controls have real accessible names.** The lifetime counter announces
  "Lifetime tokens: N" instead of a bare number, and the evolution progressbar
  is named "Evolution progress" instead of reading as "42%". The settings form
  is named "Display name aliases" rather than borrowing the "Models" heading,
  and the active analytics dimension tab now carries `aria-current` plus an
  underline so it is not conveyed by colour alone.
- **The gate now catches document-level horizontal overflow** at every
  viewport. It immediately found a pre-existing 41px overflow on `/analytics`
  at 768px (the non-wrapping heading/export row); the heading now wraps below
  860px, leaving the desktop layout unchanged.
- **The heatmap is a real keyboard grid.** The overview's 53-week activity
  grid rendered one tab stop per active day (179 on the live hub, growing with
  the year) while its `role="grid"` promised arrow-key navigation. It now
  loads with exactly one tab stop — the most recent active day, chosen
  server-side so it holds without JS — and Left/Right move by day, Up/Down by
  week, Home/End to the row ends, carrying the tab stop with focus. Tooltips,
  labels, roles and geometry are unchanged.
- **Analytics charts are one tab stop each.** Every bucket was a Tab stop
  (60 at 30 days, ~180 at `period=all`). Each chart now renders one tab stop
  (the trend chart's peak bucket, else the first) with arrow-key navigation
  between buckets; the live readout, selection, tooltip and labels are
  unchanged.
- **Phone-width chrome and the 641px gap.** The gate gained a 641×900 viewport
  (one pixel above the 640px column breakpoint), which exposed a 2px overflow
  from the topbar gear on the pages where the Tokedex link makes four nav
  items; those templates now wrap up to 700px like analytics already did. Below
  500px the refresh and pause controls are icon-only with 32×32 touch targets
  and their `aria-label`/`aria-pressed` state intact, so the topbar no longer
  stacks to three rows.

### Tests

- **The release browser smoke now covers the login/session/logout flow.** It
  drives a real headless Chrome through the form, a rejected password (401 +
  `role="alert"`), a successful login (303 + session cookie), logout without
  the CSRF token (403), logout with it (303 + cookie cleared), and the
  signed-out redirect. This is the gap that let the v0.4.3 anonymous-HTML
  redirect regression reach the gate. Fixes #39.
- **The browser smoke gates the per-source connector health panel.** A
  dedicated subtest pins each seeded adapter to its expected state
  (Fresh/Stale/Unknown), asserts the state is announced as text rather than
  colour-only, covers the never-synced source and its inline error, and covers
  both empty states (a machine that reported no sources, and an empty
  database). Fixes #26.

## 0.4.4

A correctness-and-cost pass: the Tokedex MVP is complete behind its flag,
the catalog finally prices most of what the hub actually uses, warm analytics
renders stop queuing behind ingest, and CI runs again.

### Added

- **Tokedex MVP is complete** (still opt-in: `/tokedex` answers 404 until
  `TOKEMON_ENABLE_TOKEDEX` is set). The page now has a tier legend, honest
  empty/unknown states, and client-side sort / filter / search over the model
  cards — sort by tokens, events, or name within each tier, filter by tier,
  provider, and priced-vs-unknown, and free-text search over display names and
  aliases. No new endpoints; the controls are progressive enhancement over the
  fully server-rendered grid, and the page stays axe-clean.
- **Catalog pricing verification:** 24 of 35 models now carry `mode: standard`
  rates with a source URL and `verified_at` date, covering 97.3% of observed
  tokens on the live hub (up from 32.5%). Models whose providers publish only
  tiered, time-of-day, or promotional rates stay `mode: unknown` rather than
  guessing.

### Fixed

- **Warm `/analytics` no longer queues behind the ingest refresh.** The
  stale-while-revalidate path was serving the cached result in under a
  millisecond, but the handler's next store call (`DisplayAliases`) shared the
  store's single SQLite connection with the background analytics refresh and
  waited for its longest stage. Alias rows are now cached in the store and
  dropped on write, so a warm render does no database work at all. Live
  measurement under continuous ingest: 20 consecutive warm requests, median
  23ms, max 29ms (previously spikes of 0.3–1.2s and outliers to 4s). See
  `docs/analytics-latency.md`.
- **Security: Go 1.26.11.** GO-2026-6859 (HTTP/1 server crash from a
  `MaxBytesReader` header race in `net/http`) is reachable from the dashboard
  handler and the server's own `MaxBytesReader` use. Bumped `go.mod`, the
  container build image, and every workflow.
- **CI runs were cancelled on every push.** GitHub retired the macOS 14 images
  on 2026-11-02; a job targeting `macos-14` is cancelled one second in with no
  runner, which marks the whole run cancelled even when every other job passes.
  The installer matrix now uses `macos-15` for the Apple Silicon leg.
- The site's local quick-start snippet runs the server in the background and
  waits for `/healthz` before the agent's one-shot sync, so pasting it actually
  reaches the server.

## 0.4.3

A speed and account pass: pages stay fast across ingest cycles and cold
restarts, the dashboard gained a real login form with signed sessions, the
machine health panel gained per-source connector state, usage quotas became
trackable, and the release pipeline learned to check itself before tagging.

### Upgrade notes

- **Login form (new):** when a password account is configured
  (`TOKEMON_DASHBOARD_USERNAME` + `TOKEMON_DASHBOARD_PASSWORD_HASH`), browsers
  get a real login page and a `tokemon_session` cookie (HttpOnly,
  SameSite=Lax, Secure on TLS or trusted-proxy-terminated HTTPS, 12-hour
  lifetime) instead of the Basic Auth prompt. Only wrong credentials consume
  the login-throttle budget — expired or forged cookies are cleared and
  redirect without locking a human out. Sessions are stateless: there is no
  server-side revocation, so a copied cookie stays valid until TTL or
  credential rotation. Without a password account nothing changes (the form
  is a 404 and session cookies are never accepted); deployments with no
  dashboard token reset sessions on restart. Basic Auth, Bearer tokens, and
  trusted-proxy identities keep working unchanged.
- The Tokedex catalog UI ships opt-in: `/tokedex` and `/catalog` answer 404
  and drop out of the navigation until `tokemon serve --enable-tokedex` (or
  `TOKEMON_ENABLE_TOKEDEX`) is set. The catalog and models read APIs stay
  open.
- Usage-vs-quota tracking is off by default: point `tokemon serve --quotas`
  (or `TOKEMON_QUOTAS`) at a quotas YAML file defining monthly provider
  budgets; without a file nothing changes.
- The overview's unconditional 60-second meta refresh is replaced by an
  explicit control: "Refresh now" reloads on demand and "Pause auto-refresh"
  (remembered per session) stops the timer, per WCAG 2.2.1.

### Changes

- Sped up the dashboard and analytics pages under ingest churn: the overview
  serves a pre-rendered page that the background refresh rebuilds (warm
  requests drop from seconds to milliseconds), machine lifetime/today/week
  aggregates are computed with the cached overview instead of per render,
  and analytics results are cached per filter (bounded at 64 filters) and
  re-served stale while one refresh runs — no page load waits on a recompute
  after an ingest.
- Sped up cold starts: as the listener comes up, the server warms its caches
  in the background — the overview and its pre-rendered dashboard first, then
  the default analytics window, strictly in that order because the two full
  scans contend on the same SQLite database. Once the warm-up completes,
  readers get cached bytes immediately; a request arriving while a warm-up
  compute is still in flight joins it and pays the remaining time, so the
  very first page after a restart can still wait on part of the recompute.
- Fixed 500 "context canceled" errors when a reader reloaded mid-compute:
  shared cache computes run detached from the triggering request, and
  handlers no longer fail when the client goes away.
- Added a real login form for the password account: CSRF-protected form with
  same-origin Origin/Referer enforcement on login and logout, a signed
  stateless session cookie whose key is derived from the dashboard token
  (random per-process key when no token exists), an open-redirect-safe `next`
  parameter, and a login throttle shared with Basic/Bearer attempts that is
  checked before any bcrypt work.
- Added per-source connector health: heartbeats report each source's last
  successful sync and a coarse error class (never raw paths), the machine
  health panel shows a Fresh/Stale/Unknown pill per source, and the browser
  smoke covers the panel's four health shapes and the quota panel.
- Added the analytics Insights strip: four deterministic, usage-derived stats
  under the stat row with honest Unknown and omission states.
- Filled the model catalog: 23 new entries folding observed raw model forms
  into canonical names, and priced-coverage accounting that separates
  cataloged models with unpublished rates from genuinely uncataloged ones.
- Hardened dashboard authentication: constant-time username comparison, a
  bcrypt 72-byte input limit warning in `tokemon passwd`, and bounded rate
  limiting with backoff for failed login attempts.
- Improved dashboard accessibility and polish: the analytics trend chart is a
  labelled region, session/model IDs gained a click-to-copy affordance, the
  catalog help links to the how-to guide, and analytics "Unknown" buckets
  label themselves per dimension (Unknown project, model, machine, harness,
  provider).
- Rounded out CI: staticcheck, actionlint, markdownlint, and go mod tidy
  gates, plus a headless-browser smoke with an axe-core accessibility
  regression gate.
- Hardened the release pipeline: the container image bakes and asserts the
  real version and commit, and a pre-tag dry run (browser smoke, image
  identity, trivy scan, race suite) runs against a candidate commit before
  tagging.
- Agent internals: one SQLite handle cleanup path with reopen and evict
  debug logging (via `TOKEMON_LOG_LEVEL`) and a Close hook for future
  adapter shutdown wiring.

## 0.4.2

The dashboard quality release: authentication options, accessibility,
honest totals, and export tooling, on top of significant ingest and
rendering performance work.

### Upgrade notes

- `tokemon serve` now implements the documented `--dashboard-token`
  default: with no dashboard token configured, the ingest token
  authenticates the dashboard too. Environments that previously relied
  on the dashboard returning 401 without an explicit
  `TOKEMON_DASHBOARD_TOKEN` should set one (or an explicit empty value)
  to keep the web UI closed.
- Optional password accounts: generate a hash with `tokemon passwd` and
  set `TOKEMON_DASHBOARD_USERNAME` together with
  `TOKEMON_DASHBOARD_PASSWORD_HASH` (both or neither; the server refuses
  to start on a mismatch). Humans can then sign in without holding the
  raw ingest token.
- The first start after upgrading builds the new covering index over
  lifetime token totals; expect a one-time pause on large databases
  before ingest and rendering pick up the speedups.
- CSV exports (sessions and analytics breakdown) are additive; existing
  JSON export URLs are unchanged.

### Changes

- Added optional dashboard password authentication: `tokemon passwd` writes a bcrypt hash; configure it with `TOKEMON_DASHBOARD_USERNAME` and `TOKEMON_DASHBOARD_PASSWORD_HASH` to sign in with a username and password instead of the raw dashboard token. Token logins, CSRF, and the ingest token requirement are unchanged.
- Fixed dashboard WCAG AA contrast: the analytics Apply-filters button no longer renders accent text on the browser's default gray button background (2.54:1 → 8.43:1), and dimmed labels, footers, table headers, and axis text use a faint-gray token that passes on both card and page backgrounds (3.77–4.04:1 → 5.04–5.39:1).
- Stopped the overview breakdown tables from truncating share percentages such as 100.0% by widening the share column (16% → 25%) in the fixed table layout.
- Made dashboard keyboard focus visible: the settings gear keeps a solid accent outline instead of dropping it, and window links, selects, and action buttons show solid outlines on focus instead of ~16–22% alpha ones.
- Reduced overview keyboard tab stops from 374 to 20 by making token-activity heatmap cells focusable only on days with usage or unknown tokens; the tooltip continues to open on focus for the remaining cells.
- Exposed odometer values to screen readers via role=img and aria-label so assistive tech hears the formatted total instead of every digit-reel value.
- Added a covering index over lifetime token totals so ingest batches, evolution recomputes, and dashboard renders stop scanning the full usage history.
- Cached dashboard overview renders between ingests with the same bounded freshness window as the evolution summary, collapsing concurrent dashboard, analytics overview, and settings loads into one recompute; a compute that raced an ingest can no longer reinstall stale results.
- Stopped the agent from re-writing unchanged source cursors on every poll cycle.
- Added CSV export for the current analytics breakdown and for sessions alongside the existing JSON exports, so spreadsheets get the same filtered view the dashboard renders.
- Added server-side sortable columns (When, Total, Cost, Duration) to the session timeline; headers are links that expose aria-sort, and sort state rides in the URL so filtered, sorted views can be shared.
- Added a data-freshness pill to the overview Today card that reflects the age of the newest persisted event.
- Made session tables readable: `ses_…` identifiers collapse into a friendly display name, and the literal `unknown` model aggregate is labeled "Unknown model" in breakdowns and the Tokedex instead of surfacing the raw sentinel.
- Disclosed what was previously silent: unpriced tokens now appear on both cost cards instead of blending into estimates, and the Tokedex states pricing coverage plus a dedicated "Uncataloged models" section for models seen in usage but missing from the bundled catalog.
- Derived Claude project labels from the transcript cwd and the `.claude` projects folder so project breakdowns no longer depend on adapters reporting an explicit project; usage from providers that never report a project now buckets as "Unknown project" in the overview instead of being silently dropped, and displayed shares reconcile with lifetime totals.
- Sped up polling and rendering: per-source SQLite handles are reused across cycles instead of reopened, the Codex session metadata index survives polls, Codex session logs tail-parse incrementally instead of re-reading from byte 0 (benchmarks included), Overview's scalar queries collapsed into one pass, and the DailyUsage UTC fast path skips per-row timestamp parsing while validating calendar dates.
- Implemented the documented `--dashboard-token` fallback: serving with only `TOKEMON_INGEST_TOKEN` now authenticates the dashboard with it instead of returning 401, matching the README and 0.4.0 upgrade notes.
- Fixed Codex ingestion dropping a source's aggregate when a detailed event carried no total, and rewinding the Codex cursor over an unterminated final record so a partially written line cannot wedge the source.
- Documented dashboard authentication (token, password, precedence), standardized the unknown-value vocabulary across docs and UI, disclosed unknown markers in the dashboard README section, and recorded the known-gaps audit in `docs/project-unknowns-audit.md`.

## 0.4.1

- Added a metadata-only ZCode adapter reading `model_usage` from `~/.zcode/cli/db/db.sqlite`. Terminal CLI, desktop-app, and subagent sessions share that store, so one source covers every ZCode mode; usage aggregates per session and model with cache-aware input decomposition.
- Environments that pin `TOKEMON_ADAPTERS` must add `zcode` to the list to pick the adapter up; unset selections enable it by default.

## 0.4.0

The first signed Tokemon release and the first published release since 0.3.2.
It also ships the 0.3.3 changes, which were tagged but never published as a
GitHub Release.

### Upgrade notes

- `tokemon serve` now refuses to start without `TOKEMON_INGEST_TOKEN`. An empty token is accepted only with `--dev-loopback` (or `TOKEMON_DEV_LOOPBACK=true`) on an explicit loopback listen address.
- Dashboard pages, read APIs, and `/metrics` now require Basic auth (`tokemon:<token>`) or a Bearer token. The credential defaults to the ingest token; set `TOKEMON_DASHBOARD_TOKEN` for a separate one. `/healthz` stays unauthenticated.
- `deploy/install-agent.sh` rejects inline `--token` values; provide the token through `TOKEMON_INGEST_TOKEN` or `--token-stdin`.
- The installer now requires Cosign and accepts only signed release assets, so `--version` must name 0.4.0 or later.
- Release images are published to `ghcr.io/carteakey/tokemon` by semver and digest only; there is no `latest` tag.

### Changes

- Hardened the hub trust boundary with CSRF and same-origin checks on settings, constant-time token comparison, a restricted loopback bypass, an opt-in trusted-proxy boundary (`TOKEMON_TRUSTED_PROXY_CIDRS`), bounded request bodies, a 1,000-event ingest batch cap, and stricter event validation.
- Added one outbound privacy guard for `tokemon inspect` and every upload. It rejects content, credentials, tool arguments, full paths, titles, and unapproved metadata before a request opens, without advancing the cursor. Project labels are lowercase basenames, and `TOKEMON_INCLUDE_PROJECTS=false` omits them.
- Normalized path-like Copilot and OpenCode session IDs so one unsafe ID cannot block a batch.
- Added `tokemon backup create`, `verify`, and `restore` with WAL-safe versioned snapshots, retention, a pre-restore snapshot, and the `deploy/tokemon-backup.sh` scheduler wrapper.
- Added a bind-mount-safe database lock so `serve`, `import`, `export`, `purge`, and migrations never run concurrently.
- Added bounded HTTP timeouts and graceful shutdown (`TOKEMON_SERVER_*_TIMEOUT`), a SQLite-backed `/healthz` readiness probe, authenticated `/metrics` counters, credential-free JSON logs, and an agent request deadline (`TOKEMON_AGENT_REQUEST_TIMEOUT`).
- Added deployment preflight and postflight guards, a release-context guard for persistent data, and an incident-response runbook.
- Added the `/tokedex` model catalog, a filterable metadata-only `/sessions` timeline with export, machine health, and today/week context, plus timeline, sessions, machines, catalog, and models read APIs.
- Added an `/insights` page of deterministic aggregate cards. An optional AI recap runs only when `TOKEMON_INSIGHTS_OPENAI_API_KEY` is set and sends bounded aggregates with `store: false`. The page is not yet linked from the main navigation.
- Improved dashboard accessibility, mobile navigation, and readability.
- Fixed overlapping columns in the overview Machine health and Recent sessions tables, added labelled phone layouts for them and the Sessions timeline, unified navigation and headers across every page, and made model versions (`Opus 5.5`), costs (`$9,295.77`), and long durations (`21m 33s`) read naturally.
- Bounded JSONL record reads in the Claude, Copilot, generic, and OpenClaw adapters so one unterminated line cannot grow without limit.
- Kept agent backfills within the request deadline, split ingest batches by event count as well as size, and preserved token components when a provider total is inconsistent.
- Added a tag-driven release workflow that builds the four native archives, generates an SPDX SBOM, scans and publishes a multi-arch GHCR image, and signs every asset and the image with keyless Cosign.
- Added two-agent system and browser regression tests, a migration compatibility gate, cross-platform installer upgrade tests, malformed Hermes fixtures, and `tokemon art validate` for evolution art.
- Pinned Go 1.26.9 and digest-pinned base images across the module, CI, release workflow, and Docker build.
## 0.3.2

- Published the first MIT-licensed, public-ready Tokemon release.
- Added polished public documentation, deployment guidance, security policy, and release notes.
- Added CI coverage for race tests, static analysis, Compose validation, and all four release archives.
- Consolidated the current provider adapters, metadata-only privacy model, multi-machine dashboard, analytics views, and checksum-verified installers into one release line.

## 0.3.1

- Added authenticated downloads for private GitHub release assets.
- Preserved custom agent state paths during upgrades.
- Corrected default state and install paths for alternate homes.

## 0.3.0

- Added modular built-in provider adapters and per-machine adapter selection.
- Added metadata-only agent heartbeats and deployment diagnostics.
- Added version and build identity to the CLI and agent metadata.
- Added checksum-verified macOS and Linux release archives for arm64 and amd64.
- Added user-level launchd and systemd installation with preserved cursor state.
