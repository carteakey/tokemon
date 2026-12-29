# Tokemon

<img src="web/static/tokemon/token-dex.png" alt="Tokemon token-dex icon" width="96">

**See where your AI coding tokens go, and raise a creature along the way.**

Tokemon is a free, self-hosted dashboard for Claude Code, Codex and eight more
coding tools. It reads the usage logs they already keep, on every machine you
use, and shows your tokens, estimated cost and remaining limits in one place.
The more you use, the further your creature evolves.

[![Tokemon trailer: an egg eats token counts, hatches, and evolves into the Context Dragon at 100M tokens](docs/media/tokemon-trailer.gif)](docs/media/tokemon-trailer.mp4)

[Watch the full 34-second trailer, with sound](docs/media/tokemon-trailer.mp4)

- **Every tool and machine in one place.** Tokens and estimated API cost by
  project, model, tool and machine.
- **Know what you have left.** See 5-hour and weekly limits for the plans that
  report them, and whether each subscription is worth its price.
- **Private by default.** Tokemon stores usage counts, not prompts, responses,
  code or full paths. There is no hosted service and no sign-up.
- **Small.** One Go binary and a SQLite file.

![Tokemon dashboard with sample data: the evolving creature, lifetime token counter, next evolution and remaining limits](docs/tokemon-dashboard.png)

## Quick start

Try it on one Linux or macOS machine:

```bash
v=0.7.0
os=$(uname -s | tr '[:upper:]' '[:lower:]')
arch=$(uname -m | sed 's/x86_64/amd64/; s/aarch64/arm64/')
mkdir -p tokemon-quickstart && cd tokemon-quickstart
curl -fL "https://github.com/carteakey/tokemon/releases/download/v$v/tokemon_${v}_${os}_${arch}.tar.gz" | tar -xz
./tokemon serve --addr 127.0.0.1:8080 --dev-loopback --database ./tokemon.db
```

In a second terminal, from the same folder, send it your usage:

```bash
./tokemon agent --server http://127.0.0.1:8080 --once
```

Open [localhost:8080](http://localhost:8080). To remove it, stop the server and
delete the folder.

## Supported tools

Claude Code · Codex · GitHub Copilot CLI · OpenCode · Antigravity · OpenClaw ·
Hermes Agent · ZCode · Muse Code · Mistral Vibe

Anything else can send usage through the
[generic JSONL import](DEPLOYMENT.md#agent-configuration).

## Run it for real

A lasting setup is one **hub**, which holds the dashboard and database, and a
small **agent** on each machine you code on.

1. [Start the hub](DEPLOYMENT.md#run-the-hub-with-docker-compose) with Docker
   Compose.
2. [Install an agent](DEPLOYMENT.md#install-an-agent) on each machine.
3. [Choose how you sign in](DEPLOYMENT.md#dashboard-authentication): token,
   password or single sign-on.

Keep the hub on Tailscale, WireGuard or behind an authenticated reverse proxy.
It is not built for the open internet. Releases are signed; here is
[how to verify one](DEPLOYMENT.md#release-integrity-and-safe-upgrades).

## Privacy

Agents check every record before sending it and reject unknown or sensitive
fields. Run `tokemon inspect` to see what would leave your machine. Projects are
sent as folder names only, and you can
[turn that off](DEPLOYMENT.md#privacy-boundary-and-project-labels).

Some features go further, and each is off until you enable it: the
[AI recap](DEPLOYMENT.md#optional-ai-insight-recap) sends totals to a model
provider, [live limits](DEPLOYMENT.md#agent-configuration) use your existing
Claude or Mistral sign-in, and the [transcript vault](docs/transcripts-vault.md)
stores chats in a separate database.

## Documentation

- [Deployment guide](DEPLOYMENT.md): setup, sign-in, backups and upgrades
- [Using the dashboard and API](docs/usage.md)
- [Changelog](CHANGELOG.md)
- [Contributing](CONTRIBUTING.md), including building from source
- [Security policy](SECURITY.md)

## License

[MIT](LICENSE). Tokemon is an independent project made just for fun. It is not
affiliated with, endorsed by, or connected to Pokémon or The Pokémon Company.
