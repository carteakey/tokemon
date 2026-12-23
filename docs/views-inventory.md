# Tokemon View Inventory

Every UI section across Tokemon has a stable canonical ID (`<page>.<slug>`), registered in [`internal/api/views.go`](../internal/api/views.go), rendered on its root DOM element as `data-view-id="<id>"`, and documented here.

## Using the inventory

- **View-ID Inspector:** Click the viewfinder icon in the topbar (`#view-ids-toggle`) or toggle **Show view IDs on pages** in `/settings#views` to outline every view on-page with its ID badge. Persisted in SQLite `app_settings` (`views.show_ids`) via `POST /api/v1/views/inspector`.
- **Selectively enable / disable views:** Uncheck views in `/settings#views` (`POST /settings/views`) to hide them from rendering. Only disabled IDs are persisted (`views.disabled_json`), so newly added views default to enabled. Settings views (`set.*`) remain always enabled so management controls stay reachable.
- **Machine-readable inventory:** `GET /api/v1/views` returns the live registry along with `enabled`, `always_enabled`, and `show_view_ids` state.

## Overview (`/` and `/analytics`)

Template: `internal/api/templates/dashboard.html` · Handler: `Server.dashboard`

| ID | Title | Primary Data / DB Query | Related API | Toggleable |
| --- | --- | --- | --- | --- |
| `ov.hero` | Evolution hero | `Store.Overview` / `evolution.Evaluate` | `GET /api/v1/evolution` | Yes |
| `ov.stats` | Usage summary | `Store.Overview` (today, week, month, cost, cache, threads) | `GET /api/v1/analytics/overview` | Yes |
| `ov.limits` | Available now | `Store.AvailableLimits`, `Store.QuotaStatus` | `GET /api/v1/limits/available`, `GET /api/v1/quotas` | Yes |
| `ov.filters` | Analytics filters | `AnalyticsQuery`, `AnalyticsFacets` | `GET /api/v1/analytics` | Yes |
| `ov.insights-strip` | Usage insights strip | `buildAnalyticsInsights` from `Store.Analytics` | `GET /api/v1/analytics` | Yes |
| `ov.trend` | Token trend | `Store.Analytics` time-series points & period KPIs | `GET /api/v1/analytics` | Yes |
| `ov.breakdown` | Usage by dimension (Totals) | `Analytics.Breakdown` (projects, harnesses, providers, models, machines) | `GET /api/v1/analytics` | Yes |
| `ov.share` | Usage by dimension (Over time) | `Analytics.ShareSeries`, `Analytics.SharePoints` (toggled inside unified Usage panel) | `GET /api/v1/analytics` | Yes |
| `ov.recent-sessions` | Recent sessions | `Store.Sessions` (latest 5 rows) | `GET /api/v1/sessions` | Yes |
| `ov.activity` | Activity calendar | `Overview.Activity` 53-week heatmap & streaks (collapsed disclosure) | `GET /api/v1/analytics/overview` | Yes |

## Insights (`/insights` and `/plans`)

Template: `internal/api/templates/insights.html` · Handler: `Server.insightsPage` (and `plansPage`)

| ID | Title | Primary Data / DB Query | Related API | Toggleable |
| --- | --- | --- | --- | --- |
| `ins.filters` | Insights filters | `Store.Facets`, `InsightsDataQuality` | `GET /api/v1/insights` | Yes |
| `ins.rhythm-24h` | When you work: hour (Hour mode) | `InsightsResult.Hourly` | `GET /api/v1/insights` | Yes |
| `ins.weekday` | When you work: day (Day mode) | `InsightsResult.Weekdays` | `GET /api/v1/insights` | Yes |
| `ins.session-types` | Events per session | `Forensics.SessionArchetypes`, `ModelSwitches` | `GET /api/v1/insights` | Yes |
| `ins.evidence-cards` | Findings (top three, first on Patterns) | `InsightsResult.Cards` | `GET /api/v1/insights` | Yes |
| `ins.cache-survival` | Cache survival | `Forensics.CacheSurvival` | `GET /api/v1/insights` | Yes |
| `ins.context-bloat` | Context bloat | `Forensics.ContextGrowth` | `GET /api/v1/insights` | Yes |
| `ins.reasoning-cost` | Reasoning cost | `Forensics.ModelEconomics` | `GET /api/v1/insights` | Yes |
| `ins.quota-burn` | Quota burn | `Forensics.RateLimits.ModelBurn` | `GET /api/v1/insights` | Yes |
| `ins.fleet-summary` | Fleet completion & value | `FleetSummary` (avg weekly completion, cap hits, work value) | `GET /api/v1/plans` | Yes |
| `ins.plan-value` | Plan value | `Forensics.SubscriptionUtilization` | `GET /api/v1/plans`, `/api/v1/subscriptions` | Yes |
| `ins.harness-roi` | Harness ROI | `Forensics.HarnessEconomics` | `GET /api/v1/insights` | Yes |
| `ins.ai-recap` | AI recap | `InsightsRecapProvider` aggregate synthesis | `GET /api/v1/insights/brief` | Yes |
| `ins.reports` | Generated reports | `Store.ListInsightReports`, `Store.GetInsightReport` | `GET/POST /api/v1/insights/reports` | Yes |
| `ins.pinned-reports` | Pinned reports | `Store.ListInsightReports` (pinned) | `GET /api/v1/insights/reports` | Yes |
| `ins.saved-views` | Saved views | `Store.ListSavedViews` | `POST /insights/views` | Yes |

## Sessions (`/sessions` and `/sessions/{id}`)

Templates: `sessions.html`, `session_detail.html` · Handlers: `Server.sessionsPage`, `Server.sessionDetailPage`

| ID | Title | Template | Handler | Primary Data / API | Toggleable |
| --- | --- | --- | --- | --- | --- |
| `ses.filters` | Session filters | `sessions.html` | `sessionsPage` | `Store.Facets`, active filters | Yes |
| `ses.timeline` | Session timeline | `sessions.html` | `sessionsPage` | `Store.Sessions` · `GET /api/v1/sessions` | Yes |
| `ses.detail-summary` | Session token summary | `session_detail.html` | `sessionDetailPage` | `Store.SessionDetail` | Yes |
| `ses.detail-context` | Context metadata | `session_detail.html` | `sessionDetailPage` | `Store.SessionDetail` | Yes |
| `ses.detail-models` | Model breakdown | `session_detail.html` | `sessionDetailPage` | `SessionDetail.ModelBreakdown` | Yes |
| `ses.detail-events` | Event timeline | `session_detail.html` | `sessionDetailPage` | `SessionDetail.Timeline` | Yes |

## Tokedex (`/tokedex` and `/tokedex/{model}`)

Templates: `catalog.html`, `tokedex_detail.html` · Handlers: `Server.catalogPage`, `Server.tokedexDetailPage`

| ID | Title | Template | Handler | Primary Data / API | Toggleable |
| --- | --- | --- | --- | --- | --- |
| `dex.filters` | Catalog filters | `catalog.html` | `catalogPage` | Client filter controls | Yes |
| `dex.tier-board` | Tier board | `catalog.html` | `catalogPage` | `catalog.Catalog` + usage totals · `GET /api/v1/catalog` | Yes |
| `dex.archived` | Archived models | `catalog.html` | `catalogPage` | `CatalogPage.ArchivedModels` | Yes |
| `dex.uncataloged` | Uncataloged models | `catalog.html` | `catalogPage` | `CatalogPage.Uncataloged` | Yes |
| `dex.whatif` | What-if pricing | `catalog.html` | `catalogPage` | `CatalogPage.WhatIfRows`, `Recent30d` | Yes |
| `dex.legend` | Tier legend | `catalog.html` | `catalogPage` | `CatalogPage.TierLegend` | Yes |
| `dex.detail-summary` | Model usage summary | `tokedex_detail.html` | `tokedexDetailPage` | `Store.ModelDetail` | Yes |
| `dex.detail-meta` | Pricing & provenance | `tokedex_detail.html` | `tokedexDetailPage` | `ModelDetail.Pricing`, aliases | Yes |
| `dex.detail-trend` | 12-week usage trend | `tokedex_detail.html` | `tokedexDetailPage` | `ModelDetail.WeeklyTrend` | Yes |
| `dex.detail-machines` | Machine distribution | `tokedex_detail.html` | `tokedexDetailPage` | `ModelDetail.Machines` | Yes |
| `dex.detail-sessions` | Model recent sessions | `tokedex_detail.html` | `tokedexDetailPage` | `ModelDetail.RecentSessions` | Yes |

## Settings (`/settings`)

Template: `internal/api/templates/settings.html` · Handler: `Server.settings`

| ID | Title | Purpose / Mutation Endpoint | Toggleable |
| --- | --- | --- | --- |
| `set.sources` | Sources & aliases | Model, machine, and account display aliases (`POST /settings/aliases`, `/settings/machines/delete`) | Always enabled |
| `set.machine-health` | Machine health | Live agent heartbeat & connector health (`GET /api/v1/machines`) | Always enabled |
| `set.add-machine` | Add a machine | Per-machine ingest tokens (`GET/POST /api/v1/machines/tokens`) | Always enabled |
| `set.quotas` | Monthly quotas | Monthly token/USD budgets (`POST /settings/quotas`) | Always enabled |
| `set.subscriptions` | Subscriptions | Plan billing records (`POST /settings/subscriptions`, `/api/v1/subscriptions`) | Always enabled |
| `set.views` | Dashboard views | View inventory toggles & View-ID Inspector (`POST /settings/views`, `/api/v1/views`) | Always enabled |
| `set.ai-insights` | AI Insights | OpenAI-compatible recap endpoint (`POST /settings/ai`) | Always enabled |
| `set.backups` | Database backups | SQLite backup schedule & retention status | Always enabled |

## Adding or modifying a view

1. Add or update its `ViewSpec` entry in `internal/api/views.go`.
2. Set `data-view-id="<id>"` on the root HTML element of the view and gate toggleable views with `{{if .ViewEnabled "<id>"}}...{{end}}`.
3. Add a row to this inventory doc and run `go test -race ./...` (the registry integrity test verifies every registered ID exists as `data-view-id="<id>"` in its declared template).
