# Plan Quota Presets (Verified 2026-12-11)

Reference presets for Tokemon subscription fields (`monthly_usd`, `five_hour_budget_usd`, `weekly_budget_usd`, `weekly_window`, `monthly_budget_usd`). Because multi-model plans share one weighted dollar allowance across models, single-number dollar windows in Tokemon are **estimates**.

## OpenCode Go / Go Plus / Go Teams

- **Sources:**
  - Plan rules & reset schedule: <https://opencode.ai/docs/go/>
  - Per-model monthly dollar allowances (`go.monthly_usage`): <https://opencode.ai/inference/go/v1/models>

### Published Plan Rules

| Plan | `monthly_usd` | 5-Hour Limit | Weekly Limit (`weekly_window`) | Monthly Allowance |
| --- | --- | --- | --- | --- |
| **OpenCode Go** | `10` | `20%` of monthly allowance (rolling 5h, starts on first use) | `50%` of monthly allowance (`calendar`, resets Monday 00:00 UTC) | Model-dependent (`$10`–`$200`/mo) |
| **OpenCode Go Plus** | `40` | `20%` of monthly allowance (rolling 5h, starts on first use) | `50%` of monthly allowance (`calendar`, resets Monday 00:00 UTC) | Model-dependent (`$40`–`$400`/mo) |
| **OpenCode Go Teams** | `20` / member | `20%` of monthly allowance (rolling 5h, starts on first use) | `50%` of monthly allowance (`calendar`, resets Monday 00:00 UTC) | Model-dependent (`$15`–`$205`/mo per member) |

### Per-Model Monthly Allowances (from `https://opencode.ai/inference/go/v1/models`)

Paid models draw from one shared weighted allowance; `monthly_budget_usd` (and `20%` / `50%` for 5h / weekly) should match the primary model tier you run on that plan:

| Model Tier Examples | Go (`monthly_budget_usd` / `weekly_budget_usd` / `five_hour_budget_usd`) | Go Plus (`monthly_budget_usd` / `weekly_budget_usd` / `five_hour_budget_usd`) | Go Teams (`monthly_budget_usd` / `weekly_budget_usd` / `five_hour_budget_usd`) |
| --- | --- | --- | --- |
| **Base models** (`kimi-k3`, `gpt-6-luna`, `claude-haiku-5-5`, `deepseek-v4-pro`, `glm-5.4`, `minimax-m4`, `gemini-4-argon`, `qwen3.8-max`, `qwen4-max`, `mimo-v2.6-pro`) | `15` / `7.50` / `3.00` | `60` / `30.00` / `12.00` | `20` / `10.00` / `4.00` |
| **Mid-tier** (`glm-5.3-flash`, `minimax-m3`, `qwen3.7-plus`, `step-5`) | `60` / `30.00` / `12.00` | `180` / `90.00` / `36.00` | `65` / `32.50` / `13.00` |
| **High-allowance flash** (`deepseek-v4.1-flash`, `hy4-flash`) | `100` / `50.00` / `20.00` | `200` / `100.00` / `40.00` | `105` / `52.50` / `21.00` |
| **Top-allowance** (`glm-5.3`) | `200` / `100.00` / `40.00` | `400` / `200.00` / `80.00` | `205` / `102.50` / `41.00` |
| **Decision & embedding models** (`jev-1.14`, `gemini-decision-1`, `gpt-6-luna-decision`, `text-embedding-3-small`, `qwen3-embedding-8b`, `gemini-embedding-2`) | `10` / `5.00` / `2.00` | `40` / `20.00` / `8.00` | `15` / `7.50` / `3.00` |

## Mistral Vibe Pro & Team

- **Source:** <https://mistral.ai/pricing/>

| Plan | `monthly_usd` | `five_hour_budget_usd` | `weekly_budget_usd` | `weekly_window` | `monthly_budget_usd` |
| --- | --- | --- | --- | --- | --- |
| **Mistral Vibe Pro** | `14.99` | Not published | Not published | Not published | Not published |
| **Mistral Vibe Team** | `24.99` / user | Not published | Not published | Not published | Not published |

Mistral publishes only qualitative capacity expansion ("expanded Mistral Vibe capacity") and optional PAYG credits on its pricing page; no numeric 5-hour, weekly, or monthly dollar caps are published.
