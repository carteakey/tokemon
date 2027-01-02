# Using Tokemon

What each page shows, and how to read the same data from scripts. For setup and
sign-in, see the [deployment guide](../DEPLOYMENT.md).

## Pages

| Page | What it shows |
| --- | --- |
| **Overview** (`/`) | The creature and lifetime tokens, today and this week, remaining limits, the token trend, usage by project, tool, provider, model or machine, recent sessions and an activity calendar |
| **Insights** (`/insights`) | Usage patterns, cache and context trends, subscriptions, plan value and saved reports |
| **Sessions** (`/sessions`) | Every session, with filters and sorting. Open one for its models and timeline |
| **Settings** (`/settings`) | Machine and connector health, names and aliases, budgets and display options |
| **Tokedex** (`/tokedex`) | The model catalog with tiers and prices. Off by default; set `TOKEMON_ENABLE_TOKEDEX=true` |

Filters change the period and lists you are looking at. The creature and lifetime
total always count everything.

On **Available now**, pools that report a live five-hour or weekly limit always
show the two windows in that order. If one reading is missing or has expired,
that slot says **Unknown** (and may still show its reset status), and it is never
treated as zero. Monthly and other standalone limits keep their own layout.

Costs are estimates of what the same usage would cost through each provider's
API. They are not your bill.

With JavaScript enabled, dashboard links, Insights tabs and time windows, and
Sessions filters, sort order and pagination update in place. Bookmark the URL
or use Back and Forward to revisit a view. Links and forms still work through
ordinary page loads without JavaScript.

## Reading Insights

- **Patterns** opens with up to three **Suggestions**: deterministic,
  metadata-only actions ranked by the tokens they involve (for example
  starting fresh sooner when requests carry very large prompts, or trimming
  what loads at startup). Each card shows its evidence and links to the
  sessions behind it. The section stays hidden when the evidence is thin.
  Below it, hourly token volume in the hub’s time zone. Switch
  to Day to compare weekdays. Select a bar for the exact total and event count.
  Open **Findings** below the charts for up to three observations and their evidence.
- **Events per session** compares each group’s share of sessions with its share
  of known tokens. A longer token bar means the group averaged more recorded
  tokens per session than the full set. Some tools combine several turns into one
  event.
- **Efficiency** shows how cache hits vary with idle time and how much context
  requests carry as sessions grow. Use the model table to compare cache and
  reasoning shares where the tool reports them. Expand **Quota burn** for
  the estimated cost of a million tokens against a five-hour limit.
- **Plans** shows active subscriptions and their monthly fees. Select a plan
  to edit it or see its usage. Open **Compare usage and value** for weekly
  charts, account filters and the tool cost estimator.
- **Reports** lists saved reports. Select one to read it, or choose **AI recap**
  for a summary of the current filters if a provider is configured. Opening the
  library does not request a recap. The CLI also supports
  `tokemon insights generate --runner api --period 30d`, `tokemon insights brief`
  and `tokemon insights publish`.

## Plans

Open **Insights → Plans** (`/plans`). The monthly total covers active monthly
subscriptions. The yearly estimate assumes the same price for twelve months.
Usage filters affect the comparison and leave your subscription list intact.
Pay-per-use accounts, trials, free plans and past periods are listed separately.

Choose **Add plan**, then pick a detected account or enter the details manually.
Review any suggested price and start date. If only the first recorded usage is
known, you can use that date as an estimate. Leave the last day blank for a
renewing subscription. An end date includes that day. **Schedule a plan change**
keeps the old price in earlier comparisons.

Detected accounts stay unconfirmed until you save a plan with a start date
and, for a monthly subscription, a price. You can hide suggestions and restore
them later in the same browser. The old `/settings#subscriptions` link opens
Plans when JavaScript is enabled.

## Settings

Settings opens on **Machines**. Use **Names** for aliases, **Budgets** for
monthly targets, **Dashboard** for visible panels and diagnostics, **AI**
for the recap endpoint and **Backups** for snapshot status. Each section has a
direct link, such as `/settings#quotas`. Switching sections preserves
unsaved edits on the page. Without JavaScript, all sections appear in one list.

## Budgets

A **budget** is a target you set. In **Settings → Budgets**, enter a token count,
an estimated API cost in USD, or both. For example, a $50 target tracks usage
at API rates even if you pay a flat $20 subscription. It never blocks requests
or changes your bill.

Check **Overview → Available now → Monthly budgets** for progress. If you set
both targets, the bar shows the higher percentage used. The default
covers all usage and resets on the first of each month. You can also choose a
provider, model or different reset day. See [usage quotas](../DEPLOYMENT.md#usage-quotas)
for overlapping budgets and YAML configuration.

## Connector health

Settings shows each log source as fresh, stale or unknown, so one quiet tool is
easy to spot. See [what each status and error
means](../DEPLOYMENT.md#per-source-connector-health).

## Export

Overview and Sessions export JSON and CSV. `tokemon export` writes events from
the database as JSONL.

## Read API

Every endpoint needs the same sign-in as the dashboard. With a token:

```bash
curl --fail -H "Authorization: Bearer $TOKEMON_DASHBOARD_TOKEN" \
  http://localhost:18787/api/v1/analytics/overview
```

If you have not set a separate dashboard token, use the ingest token.

| Endpoint | Returns |
| --- | --- |
| `GET /api/v1/analytics/overview` | Lifetime, today and this week |
| `GET /api/v1/analytics` | Trends and breakdowns |
| `GET /api/v1/analytics/timeline` | Usage over time |
| `GET /api/v1/sessions` | Sessions; `/api/v1/sessions/export` downloads them |
| `GET /api/v1/insights` | Insights |
| `GET /api/v1/plans` | Subscription value |
| `GET /api/v1/limits/available` | Remaining provider limits |
| `GET /api/v1/quotas` | Budget progress |
| `GET /api/v1/machines` | Machines and their health |
| `GET /api/v1/catalog`, `GET /api/v1/models` | The model catalog |

## CLI

`tokemon stats` reads the SQLite database directly, so scripts and notes match
dashboard numbers without a running hub or a dashboard token. It opens the
database read-only and uses the same window, deduplication and pricing logic as
the dashboard:

```bash
tokemon stats --period 7d
tokemon stats --db /opt/tokemon/tokemon.db --dimension projects --json
tokemon stats --from 2026-12-01 --to 2026-12-15 --harness claude-code
```

`--period` accepts the dashboard presets (`24h`, `7d`, `30d`, `90d`, `all`).
`--from`/`--to` take `YYYY-MM-DD` or RFC3339 dates and override the period.
Filters are `--project`, `--machine`, `--provider`, `--model` and `--harness`.
`--dimension` adds a breakdown table for `projects`, `models`, `providers`,
`machines` or `harnesses`. `--json` prints the same summary as stable JSON;
missing pricing and cache data stay absent instead of becoming zero.

## MCP

Agents can ask Tokemon about usage through a read-only MCP server, off by
default. See [how to turn it
on](architecture-opt-in-stack.md#opt-in-mcp-server-and-stdio-bridge).
`get_usage_suggestions` returns the same structured suggestions as the
Insights Suggestions section for the same period and filters, including each
suggestion’s evidence, tokens involved, and filtered sessions URL.
