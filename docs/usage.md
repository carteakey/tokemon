# Using Tokemon

What each page shows, and how to read the same data from scripts. For setup and
sign-in, see the [deployment guide](../DEPLOYMENT.md).

## Pages

| Page | What it shows |
| --- | --- |
| **Overview** (`/`) | The creature and lifetime tokens, today and this week, remaining limits, the token trend, usage by project, tool, provider, model or machine, recent sessions and an activity calendar |
| **Insights** (`/insights`) | Patterns in when and how you work, efficiency, and what each subscription is worth |
| **Sessions** (`/sessions`) | Every session, with filters and sorting. Open one for its models and timeline |
| **Settings** (`/settings`) | Machine and connector health, names and aliases, subscriptions and display options |
| **Tokedex** (`/tokedex`) | The model catalog with tiers and prices. Off by default; set `TOKEMON_ENABLE_TOKEDEX=true` |

Filters change the period and lists you are looking at. The creature and lifetime
total always count everything.

Costs are estimates of what the same usage would cost through each provider's
API. They are not your bill.

## Budgets

Set monthly token or cost budgets in Settings or `quotas.yaml`, and the Overview
shows progress against each one. See [usage quotas](../DEPLOYMENT.md#usage-quotas).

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

## MCP

Agents can ask Tokemon about usage through a read-only MCP server, off by
default. See [how to turn it
on](architecture-opt-in-stack.md#opt-in-mcp-server-and-stdio-bridge).
