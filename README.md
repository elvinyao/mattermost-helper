# mattermost-helper

Local-first Action Inbox for Mattermost built in **Go 1.27** + **Gin** + **Mattermost Go SDK** + pure-Go **SQLite** + **Wails v2** (single-binary Windows `.exe`).

Turns DMs, `@mentions`, tracked thread follow-ups, broadcasts, emoji reactions, and your own reply keywords into a keyboard-driven **4+2** triage inbox (`Reply`, `Tasks`, `Waiting`, `FYI` | `Snoozed`, `Done`) with Japanese-first default UI and instant `日本語 / English / 中文` switching.

**Highlights:**
- **4+2 Action Inbox & Rich Detail Drawer:** streamlined primary views (`Reply`, `Tasks`, `Waiting`, `FYI`) separated cleanly from `Snoozed` and `Done`, side-by-side **Open in Window** (reusable dedicated Mattermost WebView2 window on Windows `.exe` matching the main window's full bounds/maximized state, minimizing back to the app on `Esc`/`×`, with live **Force Close** in the drawer and a **Mattermost Open ×** sidebar pill to terminate WebView2 and free memory anytime — or a reusable named tab + **Close Tab** control in browser mode; also the default for `o` & row quick-open) and **Open in browser ↗**, direct reply (`⌘/Ctrl+Enter`) with live rule preview and zero-retry duplicate-send protection, task due dates, clickable `#channel`/`tag` filters, and 5-second Undo (`z`). The Detail Drawer features a clean read-only header, auto-scrolls to the latest message on open with a floating **↓ Latest** jump button when scrolled up (without yanking scroll position on background refreshes), renders **safe DOM-only Markdown** (fenced code blocks with 1-click Copy, lists/checklists, quotes, `@mentions`, lookalike-domain link badges, and privacy-preserving external image pills), loads **full threads and surrounding channel context** (5 messages before/after with focal highlight), supports **inline emoji reactions** (quick popover with Trigger Rule shortcuts + custom `:shortcode:` input), and serves **proxied image thumbnails, full-size Lightbox preview, and sandboxed attachment downloads** (50 MiB proxy cap, SVG/HTML/PDF forced to `attachment`).
- **4-Tab Settings with Live Directory Autocomplete:** organized into **Triggers**, **Focus** (`vip_users`, `vip_channels`, `keywords`), **Mute** (`muted_channels`, `muted_users` 1v1 DM mute, `ignore_bots`, `polite_closings`), and **System** (`日本語 / English / 中文` `<select>`, connection, notifications, lookback/backfill, and retention).
- **Safe Backfill & Done Retention:** configure `initial_lookback_hours` (`1–720`h) and trigger on-demand **Backfill** without reopening `done` items or duplicating unread counts; auto-purge unprotected `done` items after `done_retention_days` (`0` = keep forever; noted/tagged/dated items are preserved) or clear all done items via the **Clear done** confirmation modal.
- **Native Windows Desktop Experience:** embedded 4×-supersampled multi-resolution app/taskbar/titlebar icon (`winres/` + `.syso`), crisp system tray icon with unread/VIP badge dot & **Quiet Mode**, and pure-Go Windows 10/11 native Action Center desktop notifications (click-to-focus, respects both Settings toggle and tray Quiet Mode).
- **Diagnostics & Strict Local Hardening:** lazy secret-redacted `data/error.log` (5 MB rotation), `127.0.0.1`-only binding, same-origin CSRF & `application/json` checks, strict `default-src 'self'` CSP and `Cross-Origin-Resource-Policy: same-origin`, Mattermost-origin-scoped WebView2 window navigation, zero external CDNs/fonts/analytics, and zero outbound requests except your configured Mattermost server.

## Quickstart

### 1. Windows Desktop App (Single Binary `.exe`)

Build the self-contained Windows desktop binary (embeds WebView2 launcher + Windows icon/manifest resources, no CGO required):

```bash
# On host (uses host Go toolchain by default)
make build-windows-amd64

# Or inside the Go 1.27 Docker runner
make build-windows-amd64 BUILD_USE_DOCKER=1
```

Double-click `dist/mm-helper-windows-amd64.exe` on Windows:

- Launches in Japanese (`日本語`) by default; click the top-left status badge or open **設定 → システム** (**Settings → System**) to switch language (`日本語` / `English` / `中文`) and enter your **Mattermost URL** and **Personal Access Token (PAT)** — saved locally in `data/connection.json` (`0600`) and hot-reloaded immediately.
- Closing the window minimizes to the Windows system tray; left-click restores the window, right-click offers **Sync Now**, **Quiet Mode** (hides badge dot and pauses desktop notifications), and **Quit**.
- Clicking a native Windows desktop notification banner restores and focuses the app window.
- Pass `--demo` to preview offline with built-in sample data, or `--headless` to serve local HTTP only.

### 2. Local Headless / Browser Mode (Docker Dev Runner)

```bash
# Run headless server with built-in demo data on http://127.0.0.1:8787
AGENT_PORT=8787 bash .agent/run.sh go run . --demo --host 0.0.0.0 --port 8787
```

Or copy `.env.example` to `.env`, set `MM_URL` and `MM_TOKEN`, and run:

```bash
cp .env.example .env
AGENT_PORT=8787 bash .agent/run.sh go run . --host 0.0.0.0 --port 8787
```

Open `http://127.0.0.1:8787` in your browser. (`AGENT_PORT` forwards to `127.0.0.1` only; set `AGENT_NETWORK=<docker-network>` when connecting to a Mattermost container on a shared Docker network.)

## Personal Access Token (PAT) Setup

1. In Mattermost, open **Profile → Security → Personal Access Tokens**.
2. Click **Create Token**, add a description (e.g. `mattermost-helper`), and copy the generated token.
3. Paste the server URL and token into **Settings → System** inside the app (recommended), or place them in `.env` (`MM_URL` and `MM_TOKEN`).
4. If PAT creation is disabled in your workspace, ask your Mattermost admin to enable *Personal Access Tokens* in System Console.

> Behind a corporate proxy or internal CA? Set `HTTPS_PROXY` and/or `SSL_CERT_FILE` in `.env` (or disable **Verify TLS Certificate** in **Settings → System** / `MM_VERIFY_SSL=false` as a last resort).

## Trigger Rules (Emoji & Reply Keywords)

React with an emoji **or** include matching keywords / inline emoji in your own Mattermost reply (from Mattermost or directly from the app drawer) to capture or transition items automatically. Default rules (customizable in **Settings → Triggers** or `data/settings.json`):

| Emoji | Reply Keywords (OR) | Default Action |
| --- | --- | --- |
| `:pushpin:` | `我看下`, `確認します` | Add to **Tasks** |
| `:hourglass_flowing_sand:` | `麻烦确认`, `お願いします` | Move to **Waiting** |
| `:alarm_clock:` | `明天再看`, `明日確認` | **Snooze** (4 hours) |
| `:white_check_mark:` | — | Mark **Done** |

Supported actions: `task`, `done`, `waiting`, `snooze`, `reply`, `fyi`, `ignore` (with optional `tag`, `priority`, `snooze_hours`, and `track_outgoing_waiting`).

## CLI Flags & Local Data Files

- `--demo` — run offline with realistic multilingual sample data (zero network requests)
- `--host` — bind host (overrides `MM_HOST`, default `127.0.0.1`)
- `--port` — bind port (overrides `MM_PORT`, default `8787`; desktop mode uses an ephemeral local port unless explicitly set)
- `--data-dir` — directory for `mm_helper.db`, `settings.json`, `connection.json`, `error.log`, and optional `user_aliases.txt` (overrides `MM_DATA_DIR`)
- `--headless` — disable desktop window in `desktop`-tagged builds and serve HTTP only

Optional local `@mention` name mapping (zero extra Mattermost API calls): create `<data_dir>/user_aliases.txt` (UTF-8, one `username,Display Name` per line, e.g. `nts03174,张三`; supports `,`, `，`, or tab delimiters and `#` comments). Entries merge with and override locally cached SQLite user display names so `@nts03174` renders as `@张三` (hovering shows `@nts03174`) in both the Detail Drawer and the left item preview; unmatched IDs stay `@id`.

Warnings, errors, and panics are written lazily (with secrets redacted) to `<data_dir>/error.log` (`0600`, rotates to `error.log.1` at 5 MB).

## Make / Multi-Platform Build & Packaging

[`Makefile`](Makefile) runs `build` and `build-<os>-<arch>` on the host by default (`BUILD_USE_DOCKER=1` to build inside Docker), while `test`, `vet`, and `package-*` use `.agent/run.sh` by default (`USE_DOCKER=0` to run on host). Inside Docker (`IN_DOCKER=1`), all targets execute directly.

```bash
make help                                  # List all build, packaging, test, and cleanup targets
make build-windows-amd64                   # Fast host build (embeds rsrc_windows_amd64.syso icon/manifest)
make build-all BUILD_USE_DOCKER=1          # Cross-compile all 6 platforms in Docker (CGO_ENABLED=0)
bash .agent/run.sh make package-all VERSION=v0.3.0
make test                                  # Run unit tests with -race (Docker)
make vet                                   # Run go vet across default, e2e, and Windows amd64/arm64 desktop tags
make e2e                                   # Start ephemeral Mattermost stack, run live E2E, auto-teardown
make clean                                 # Remove dist/
make cleanup                               # Remove temporary Docker containers/networks via .agent/run.sh
```

| Target | Archive (`dist/mattermost-helper-<version>-<os>-<arch>.tar.gz`) | Binary Type |
| --- | --- | --- |
| `package-windows-amd64` | `windows-amd64` (also copies `dist/mm-helper-windows-amd64.exe`) | Wails v2 Desktop + Icon + Tray + Notifications (`mm-helper.exe`) |
| `package-windows-arm64` | `windows-arm64` | Wails v2 Desktop + Icon + Tray + Notifications (`mm-helper.exe`) |
| `package-darwin-arm64` | `darwin-arm64` | Standalone embedded-Web binary (`mm-helper`) |
| `package-darwin-amd64` | `darwin-amd64` | Standalone embedded-Web binary (`mm-helper`) |
| `package-linux-amd64` | `linux-amd64` | Standalone embedded-Web binary (`mm-helper`) |
| `package-linux-arm64` | `linux-arm64` | Standalone embedded-Web binary (`mm-helper`) |

Each release `.tar.gz` bundles the platform binary (`mm-helper.exe` or `mm-helper`), `.env.example`, [`HELP.md`](HELP.md) (trilingual end-user guide covering all 4 Settings tabs, workflows, shortcuts, and diagnostics), and `README.md`.

## WSL2 / Corporate Proxy Support (`.agent/run.sh`)

`.agent/run.sh` works smoothly behind corporate proxies and WSL2:
- Forwards `HTTP_PROXY`, `HTTPS_PROXY`, `NO_PROXY`, `http_proxy`, `https_proxy`, `no_proxy`, `GOPROXY`, `GONOSUMDB`, `GOPRIVATE`, and `GOINSECURE` **by name** (secret values never appear in argv).
- Automatically mounts `AGENT_CA_BUNDLE` (or `/etc/ssl/certs/ca-certificates.crt` when present on Linux/WSL2) read-only as `SSL_CERT_FILE`.
- Marks `/workspace` as a Git `safe.directory` and defaults to `--network host` whenever `AGENT_PORT` and `AGENT_NETWORK` are unset.

## Development & Verification

```bash
# Run unit tests with race detector
bash .agent/run.sh go test -count=1 -race ./...

# Run static checks (default, e2e, and Windows amd64/arm64 desktop builds)
bash .agent/run.sh make vet

# Build & package all 6 platforms + SHA256SUMS.txt
bash .agent/run.sh make package-all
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
