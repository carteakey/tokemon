---
name: deploy-tokemon-compose
description: Rebuild, deploy, and verify Tokemon in its existing Docker Compose stack. Use when the user asks to deploy, redeploy, rebuild, restart, or ship local Tokemon changes to the running Compose service.
tags: [core]
---

# Deploy Tokemon Compose

Deploy from the Tokemon repository root without recreating its persistent data.

## Workflow

1. Resolve the repository root with `git rev-parse --show-toplevel` and read its `AGENTS.md` plus the Compose section of `DEPLOYMENT.md`.
2. Confirm `deploy/docker-compose.yml` and `.env` exist. Never print `.env`, the ingest token, expanded Compose configuration, or shell environment.
3. Resolve executables with `command -v`. On macOS, also check `/usr/local/bin/docker`, `/opt/homebrew/bin/docker`, `/opt/homebrew/bin/go`, and `/opt/homebrew/bin/gofmt` because noninteractive PATHs may be incomplete.
4. Run the relevant tests before deployment. For ordinary code or catalog changes, run `go test ./...`. Stop if tests fail unless the user explicitly directs otherwise.
5. Validate configuration without emitting expanded secrets:

   ```text
   docker compose --env-file .env -f deploy/docker-compose.yml config --quiet
   ```

6. Rebuild and update the running service in place:

   ```text
   docker compose --env-file .env -f deploy/docker-compose.yml up -d --build
   ```

   Do not run `down`, remove volumes, prune images, or delete `data/tokemon.db`.

7. Verify the service:

   ```text
   docker compose --env-file .env -f deploy/docker-compose.yml ps
   curl --fail --silent --show-error http://127.0.0.1:${TOKEMON_PORT:-18787}/healthz
   ```

   Obtain `TOKEMON_PORT` from `.env` without displaying other values. Default to `18787`.
8. If verification fails, inspect only the Tokemon service's recent logs with `docker compose ... logs --tail 100 tokemon`, diagnose, and retry safe corrective steps. Do not expose secrets in the response.
9. Report the tests run, deployment result, health result, and dashboard URL.

Keep the existing Compose topology and security settings. Do not introduce a registry, alternate stack, or deployment system.
