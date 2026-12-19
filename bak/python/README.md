# mattermost-helper

Local-first Action Inbox for Mattermost. Turns DMs, `@mentions`, tracked thread follow-ups, broadcasts, and your own emoji reactions into a keyboard-driven triage inbox (`Reply`, `Tasks`, `Waiting`, `FYI`, `Snoozed`, `Done`).

**Strictly local:** binds to `127.0.0.1:8787`, serves all assets locally with zero external CDNs/fonts/analytics, and makes zero outbound network calls except to your configured Mattermost server.

## Quickstart (Docker — recommended)

1. Copy `.env.example` to `.env` and set your Mattermost URL and Personal Access Token:

```bash
cp .env.example .env
```

```env
MM_URL=https://mattermost.example.com
MM_TOKEN=your-personal-access-token
```

2. Start the container:

```bash
docker compose up -d --build
```

3. Open `http://127.0.0.1:8787`.

Data is stored locally in `./data` (`mm_helper.db` and `settings.json`). `docker-compose.yml` binds `127.0.0.1:8787:8787` so the UI is never exposed to your LAN.

## Demo Mode (No Mattermost Required)

Preview the UI immediately with built-in multilingual sample data (zero network requests):

```bash
# With Docker Compose
MM_DEMO=1 docker compose up --build

# Or with uv (Python 3.13+)
uv sync
uv run mm-helper --demo
```

## Personal Access Token (PAT) Setup

1. In Mattermost, open **Profile → Security → Personal Access Tokens**.
2. Click **Create Token**, add a description (e.g. `mattermost-helper`), and copy the generated token into `MM_TOKEN`.
3. If your workspace requires an admin to enable PATs, ask your Mattermost admin to enable *Personal Access Tokens* in System Console.

> Behind a corporate proxy or internal CA? Set `HTTPS_PROXY` and/or `SSL_CERT_FILE` in `.env` (or `MM_VERIFY_SSL=false` as a last resort).

## Custom Emoji Rules

React to any Mattermost message with a configured emoji to capture or move it directly from Mattermost. Default rules (all customizable in Settings or `data/settings.json`):

| Emoji | Default Action |
| --- | --- |
| `:pushpin:` | Add to **Tasks** |
| `:white_check_mark:` | Mark **Done** |
| `:hourglass_flowing_sand:` | Move to **Waiting** |
| `:alarm_clock:` | **Snooze** (4 hours) |

Supported actions: `task`, `done`, `waiting`, `snooze`, `reply`, `fyi`, `ignore` (with optional `tag`, `priority`, and `snooze_hours`).

## Development

All project commands run inside the Python 3.13 Docker runner:

```bash
bash .agent/run.sh uv sync
bash .agent/run.sh uv run pytest
bash .agent/run.sh uv run ruff check src tests
```
