# mattermost-helper

Local-first Action Inbox for Mattermost built in **Go 1.27** + **Gin** + **Mattermost Go SDK** + pure-Go **SQLite** + **Wails v2** (single-binary Windows `.exe`).

Turns DMs, `@mentions`, tracked thread follow-ups, broadcasts, emoji reactions, and your own reply keywords into a keyboard-driven triage inbox (`Reply`, `Tasks`, `Waiting`, `FYI`, `Snoozed`, `Done`) with Japanese, English, and Chinese UI support.

**Highlights:**
- **Unified Trigger Rules:** trigger actions from Mattermost emoji reactions **or** keywords / inline emoji in your replies, with optional proactive tracking when your outgoing message matches a `Waiting` rule.
- **Direct Reply, Full Thread History & Live Rule Preview:** reply straight to Mattermost threads/DMs from the detail drawer (`⌘/Ctrl+Enter`) with a real-time preview of any matched trigger rule, zero-retry duplicate-send protection, and one-click **Load full thread** history fetching.
- **Task Due Dates, Inline Filters & Undo:** quick due-date chips (`Today`, `Tomorrow`, `This week`, date picker) with overdue-first task sorting, clickable `#channel` / `tag` filter chips, and a 5-second Undo (`z`) toast for single or bulk transitions.
- **Windows 11 System Tray:** pure-Go taskbar icon with quiet unread/VIP badge dot, close-to-tray background monitoring, live localized tray menu, and a **Quiet Mode** toggle.

**Strictly local & hardened:** binds to `127.0.0.1`, enforces localhost same-origin CSRF protection (`Sec-Fetch-Site` / `Origin` / `Referer` + `application/json` content-type checks) and strict `default-src 'self'` CSP, embeds all static assets into the binary with zero external CDNs/fonts/analytics, and makes zero outbound network calls except to your configured Mattermost server.

## Quickstart

### 1. Windows Desktop App (Single Binary `.exe`)

Build the self-contained Windows desktop binary (uses the built-in WebView2 runtime, no CGO required):

```bash
bash .agent/run.sh sh -lc \
  'CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -tags desktop,production -ldflags="-w -s -H windowsgui" -o dist/mm-helper-windows-amd64.exe .'
```

Double-click `dist/mm-helper-windows-amd64.exe` on Windows:

- On first launch, click the top-left status badge (or open **Settings → System**) to enter your **Mattermost URL** and **Personal Access Token (PAT)** — saved locally in `data/connection.json` (`0600`) and hot-reloaded immediately without restarting.
- Closing the window hides it to the Windows system tray so WebSocket monitoring continues in the background; left-click the tray icon to restore, right-click for **Sync Now**, **Quiet Mode**, or **Quit**.
- Switch UI language (`日本語` / `EN` / `中文`) anytime under **Settings → System**.
- Pass `--demo` to preview offline with built-in sample data, or `--headless` to run as a local web server without opening a desktop window.

### 2. Local Headless / Browser Mode (Docker Dev Runner)

All Go builds and tests run inside the Go 1.27 Docker runner (`.agent/run.sh`):

```bash
# Run headless server with built-in demo data on http://127.0.0.1:8787
AGENT_PORT=8787 bash .agent/run.sh go run . --demo --host 0.0.0.0 --port 8787
```

Or copy `.env.example` to `.env`, set `MM_URL` and `MM_TOKEN`, and run:

```bash
cp .env.example .env
AGENT_PORT=8787 bash .agent/run.sh go run . --host 0.0.0.0 --port 8787
```

Open `http://127.0.0.1:8787` in your browser. (`AGENT_PORT` forwards to `127.0.0.1` only so the UI is never exposed to your LAN; set `AGENT_NETWORK=<docker-network>` if connecting to a Mattermost container on a shared Docker network.)

## Personal Access Token (PAT) Setup

1. In Mattermost, open **Profile → Security → Personal Access Tokens**.
2. Click **Create Token**, add a description (e.g. `mattermost-helper`), and copy the generated token.
3. Paste the server URL and token into **Settings → System** inside the app (recommended), or place them in `.env` (`MM_URL` and `MM_TOKEN`).
4. If PAT creation is disabled in your workspace, ask your Mattermost admin to enable *Personal Access Tokens* in System Console.

> Behind a corporate proxy or internal CA? Set `HTTPS_PROXY` and/or `SSL_CERT_FILE` in `.env` (or disable **Verify TLS Certificate** in **Settings → System** / `MM_VERIFY_SSL=false` as a last resort).

## Trigger Rules (Emoji & Reply Keywords)

React with an emoji **or** include matching keywords / inline emoji in your own Mattermost reply (from Mattermost or directly from the app drawer) to capture or transition items automatically. Default rules (customizable in **Settings → Trigger Rules** or `data/settings.json`):

| Emoji | Reply Keywords (OR) | Default Action |
| --- | --- | --- |
| `:pushpin:` | `我看下`, `確認します` | Add to **Tasks** |
| `:hourglass_flowing_sand:` | `麻烦确认`, `お願いします` | Move to **Waiting** |
| `:alarm_clock:` | `明天再看`, `明日確認` | **Snooze** (4 hours) |
| `:white_check_mark:` | — | Mark **Done** |

Supported actions: `task`, `done`, `waiting`, `snooze`, `reply`, `fyi`, `ignore` (with optional `tag`, `priority`, `snooze_hours`, and `track_outgoing_waiting`).

## CLI Flags

- `--demo` — run offline with realistic multilingual sample data (zero network requests)
- `--host` — bind host (overrides `MM_HOST`, default `127.0.0.1`)
- `--port` — bind port (overrides `MM_PORT`, default `8787`; desktop mode uses an ephemeral local port unless explicitly set)
- `--data-dir` — directory for `mm_helper.db`, `settings.json`, and `connection.json` (overrides `MM_DATA_DIR`)
- `--headless` — disable desktop window in `desktop`-tagged builds and serve HTTP only

## Development & Verification

```bash
# Run unit tests with race detector
bash .agent/run.sh go test -count=1 -race ./...

# Run static checks
bash .agent/run.sh go vet ./...

# Build Linux headless binary
bash .agent/run.sh go build -o dist/mm-helper .

# Cross-compile Windows single-binary Wails desktop .exe
bash .agent/run.sh sh -lc \
  'CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -tags desktop,production -ldflags="-w -s -H windowsgui" -o dist/mm-helper-windows-amd64.exe .'
```

### Live Mattermost End-to-End Tests

Run the full E2E suite ([`tests/e2e/live_mattermost_test.go`](tests/e2e/live_mattermost_test.go)) against a real ephemeral local Mattermost + PostgreSQL stack managed by `.agent/run.sh`:

```bash
bash .agent/run.sh mm-e2e-up
AGENT_NETWORK=mattermost-helper-e2e-net bash .agent/run.sh \
  env MM_E2E_URL=http://mattermost:8065 go test -race -tags e2e -count=1 -v ./tests/e2e/...
bash .agent/run.sh mm-e2e-down
```

## Archived Python Version

The previous Python 3.13 + FastAPI implementation is archived intact in [`bak/python/`](bak/python/) for reference.
