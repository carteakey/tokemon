# Contributing to Tokemon

Thanks for helping. Tokemon stores usage metadata only; read `AGENTS.md` and
`docs/tokemon-spec-v0.2.md` (authoritative) before changing behavior. Never
add collection of prompts, responses, source code, repository contents, or
conversation titles.

Planned work lives in [GitHub Issues](https://github.com/carteakey/tokemon/issues).
Please open or find an issue before starting anything larger than a small fix.

## Development setup

- Go 1.26.12 or newer (the version in `go.mod`, used by CI and the Dockerfile).
- Docker, only if you want to try the Compose hub or run `deploy/release-check.sh`.
- Headless-capable Chrome or Chromium, only for the browser smoke test.

```bash
git clone https://github.com/carteakey/tokemon.git && cd tokemon
go run ./cmd/tokemon serve --addr 127.0.0.1:8080 --dev-loopback --database ./data/tokemon.db
go run ./cmd/tokemon agent --server http://127.0.0.1:8080 --once
```

Then open [localhost:8080](http://localhost:8080). `--dev-loopback` allows an
empty ingest token, and only when the server listens on loopback. Leave off
`--once` to keep the agent polling. `go run ./cmd/tokemon --help` lists every
command.

See [DEPLOYMENT.md](DEPLOYMENT.md) for sign-in, the Compose hub and agents.

## Project docs

- [Product spec](docs/tokemon-spec-v0.2.md)
- [Visual style guide](STYLE_GUIDE.md) and
  [design language](docs/design-language.md)
- [Evolution art checklist](docs/evolution-art-qa.md)
- [Incident-response runbook](docs/incident-response.md)

## Checks to run before a pull request

CI runs these on every pull request (see `.github/workflows/ci.yml`):

```bash
go test -race ./...
go vet ./...
gofmt -l .            # must print nothing; fix with gofmt -w <file>
go mod tidy -diff
go run ./cmd/tokemon catalog validate --catalog catalog/models.yaml
go run ./cmd/tokemon art validate --dir web/static/tokemon
```

For quicker local iteration, `go test ./...` (optionally `-p 4` to limit
parallelism on a small machine) is enough; run the race suite before pushing.
CI also runs staticcheck, actionlint, and markdownlint for `README.md`,
`DEPLOYMENT.md`, and `docs/**/*.md`.

### Browser tests

`internal/browsercheck` drives headless Chrome (via chromedp) over the
dashboard pages and runs an axe-core accessibility check. It is skipped by
default so that plain `go test ./...` needs no browser. To run it, install
Chrome or Chromium and set `TOKEMON_BROWSER_SMOKE=1`:

```bash
TOKEMON_BROWSER_SMOKE=1 go test ./internal/browsercheck -v -count=1
```

Run it when you change templates, CSS, or static assets under `web/`.

## Pull requests

- Branch from `main` and keep each pull request focused on one change.
- Use conventional commit messages (`fix:`, `feat:`, `docs:`, `chore:`,
  `test:`), matching the existing history.
- Add or update tests with the behavior change; use synthetic fixtures, never
  real usage data, prompts, or credentials.
- Keep provider quirks inside adapters and preserve unknown values as unknown.
- Update `README.md`, `DEPLOYMENT.md`, and `CHANGELOG.md` when user-visible
  behavior changes.
- Make sure CI is green, including the gofmt check, before requesting review.
- Describe what changed and how you verified it in the pull request body.

## Releases

Maintainers tag only release-ready commits: run `bash deploy/release-check.sh`
on the candidate commit first. See "Release integrity and safe upgrades" in
DEPLOYMENT.md.

## Security

Report vulnerabilities privately as described in [SECURITY.md](SECURITY.md),
not in a public issue.
