# AGENTS.md

Concise engineering guide and code-level invariants for `mattermost-helper`.

## Guiding Docs & Verification

Read these short docs before making product, UI, or security decisions:
- [docs/PRODUCT.md](docs/PRODUCT.md) — Target user, local-first principles, and explicit anti-goals.
- [docs/DESIGN.md](docs/DESIGN.md) — Workbench UX rules, 4+2 inbox, Detail Drawer scrolling, trilingual parity, and IME/Esc rules.
- [docs/SECURITY.md](docs/SECURITY.md) — Localhost threat model, secret redaction, Host/CSRF/PAT guards, `ShellExecuteW`, file proxy & CSP invariants.
- [.agents/skills/verify/SKILL.md](.agents/skills/verify/SKILL.md) — Mandatory verification runbook (Docker vet/race tests, live Mattermost E2E, browser demo check, cleanup).

## Architecture & Layout

Single-binary Go 1.27 (`CGO_ENABLED=0`) local Mattermost triage workbench. All state stays under `data/`.

- `main.go`, `run_desktop.go`, `run_headless.go` — Entrypoint; Wails v2 desktop (`-tags desktop,production`) vs standalone HTTP server.
- `tray_*.go`, `notify_*.go`, `popup_*.go`, `rsrc_windows_*.syso`, `winres/` — Windows tray (`fyne.io/systray`), Win32 notifications, reusable WebView2 popup, icons.
- `internal/mm/` — Mattermost v4 REST + WebSocket client (`github.com/mattermost/mattermost/server/public`), typed errors, validation, secret redaction.
- `internal/engine/` — Pure message/reaction classification, trigger rules, mute/VIP filtering, attachment extraction, deep links.
- `internal/sync/` — WS stream, REST catch-up, backfill, maintenance ticks, lazy file enrichment, context loading, reply/reaction actions, file proxy.
- `internal/store/` — Pure-Go SQLite (`modernc.org/sqlite`) persistence (`items`, `messages`, `tracked_threads`, `channels`).
- `internal/web/` — Gin REST + SSE API, Host/CSRF guards, file proxy, embedded vanilla JS/CSS/HTML (`internal/web/static/`, no bundler).
- `internal/config/`, `internal/applog/`, `internal/trayicon/` — Settings/connection stores (`0600`), lazy sanitized `data/error.log`, icon generation.
- `tests/e2e/` — `-tags e2e` live Mattermost suites (`TC-01`–`TC-20` + 30-pattern notification matrix `P01`–`P30`).
- `bak/` — Archived legacy Python prototype; do not modify unless explicitly requested.

## Core Commands (via Docker `.agent/run.sh`)

```sh
bash .agent/run.sh sh -lc 'set -e; make vet && make test'                                   # Vet (all tags/Windows) + -race unit tests
make e2e                                                                                    # Live Mattermost + Postgres E2E (host, auto-teardown)
bash .agent/run.sh sh -lc 'make clean && make package-all && (cd dist && sha256sum -c SHA256SUMS.txt)'  # Clean-SHA release (commit first)
bash .agent/run.sh cleanup                                                                  # Remove temp containers/networks (0 left)
```

## Non-Obvious Code & Platform Traps

### 1. Windows Desktop, WebView2 & Win32 (`*_windows.go`)
- **Never import `go-webview2/pkg/webview2` or `go-webview2/pkg/edge`**: `pkg/webview2` panics in `init()` (16-byte `string` callback param, silent crash on `-H windowsgui`); `pkg/edge` calls `os.Exit(1)`. Keep using minimal ABI-exact COM bindings in `popup_webview2_windows.go` (`combridge` + `webviewloader`).
- **Win32/COM callback ABI** (enforced by AST test `popup_session_test.go`): `windows.NewCallback` / `combridge.RegisterVTable` targets must take/return pointer-sized scalars only. Check COM `HRESULT` as 32-bit signed (`int32(uint32(hr)) < 0`, via `wv2HR`). Defer teardown inside `ProcessFailed` via `PostMessage(wmCloseApp)`; drain pending callbacks on mid-init STA abort.
- **Native notifications**: Keep state machine logic in platform-neutral `notify_lifecycle.go` (covered by Linux `-race` tests). Reset `iconAdded = false` if `hideIcon` fails so `Show()` recovers after Explorer restarts.

### 2. Mattermost Webhooks, Filtering & Sync (`internal/engine/`, `internal/sync/`)
- **Webhooks & attachment text**: Incoming webhooks arrive as `post.Type == "slack_attachment"` (or `custom_*`) with empty `post.Message`. Always use `IsIgnoredPostType(post)` and `EffectivePostText(post)` (handles `[]model.StringInterface` and scalar props), never raw `post.Type != ""` or `post.Message`.
- **Identity & filter symmetry**:
  - Webhooks carry creator `UserId` + `props.from_webhook == "true"`: self-reply Branch A requires `!fromWebhook` and allows `model.PostTypeMe` (`"me"`). Resolve webhook names via `WebhookOverrideUsername(post.Props)`.
  - `ignore_bots=true` still allows explicit `@me` (not quoted `> @me`), `isVIPChannel`, and `isVIPSender`; persist `users.is_bot` in SQLite.
  - `muted_users` applies to 1:1 DMs only (matching `WebhookOverrideUsername` for webhooks). `muted_channels` suppresses broadcasts/noise, allowing only direct human `@me`.
  - Polite-closing suppression exempts `reply` and `waiting`; waking a snoozed `waiting` item restores `waiting_since`.
- **Sync ordering & backfill safety**: Run one watermark catch-up on first WS `hello` (`needsInitialSync = true`), serialize WS mutations with `m.syncMu`, and drain `syncMu`/tray sync before `db.Close()`. `ProcessPost` is not idempotent: backfill must skip already-stored/non-newer posts and cap lookback at `done_retention_days * 24h`.
- **Deep links, files & context budget**: Construct `/<team_name>/pl/<post_id>` (fallback `/_redirect/pl/<post_id>` only if no team). In `enrichStoredPostFiles`, compare exact sorted file-ID sets and cache `fileFetchSig` only after `UpdateMessageFiles` succeeds. In `LoadContext`, reserve fallback `GetReactions` slots (max 10) only for surrounding posts with `Metadata == nil`.

### 3. Transport & Retry Boundaries (`internal/mm/`)
- **WS HTTP/2 ALPN**: `http.Transport` with `ForceAttemptHTTP2` mutates shared `tls.Config` to advertise `h2`; `DialWebSocket` must clone `tls.Config` and force `NextProtos = ["http/1.1"]`.
- **Typed errors & no duplicate sends**: Keep `AuthError` (401), `PermissionError` (403), `RateLimitError` (429) distinct. Never retry `CreatePost` on uncertain network errors — return `OutcomeUnknownError` (HTTP 504 `outcome_unknown`).
