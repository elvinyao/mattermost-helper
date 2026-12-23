# AGENTS.md

Repo-specific guide for coding agents working on `mattermost-helper`.

## Architecture & Layout

Single-binary Go 1.27 (`CGO_ENABLED=0`) local Mattermost triage workbench. Zero cloud telemetry; all state stays under `data/`.

- `main.go`, `run_desktop.go`, `run_headless.go` — CLI/server entrypoint; Wails v2 desktop host (`-tags desktop,production`) vs standalone HTTP server.
- `tray_*.go`, `notify_*.go`, `popup_*.go`, `rsrc_windows_*.syso`, `winres/` — Windows system tray (`fyne.io/systray`), native Win32 notifications, reusable WebView2 Mattermost popup, and embedded icons.
- `internal/mm/` — Mattermost v4 REST + WebSocket client (`model` types from `github.com/mattermost/mattermost/server/public`), typed errors, ID/emoji validation, secret redaction.
- `internal/engine/` — Pure message/reaction classification, trigger rules, mute/VIP filtering, attachment text extraction, and deep-link generation.
- `internal/sync/` — WS event stream, REST catch-up, backfill, maintenance ticks, lazy file enrichment, thread/channel context loading, direct reply/reaction actions, and file proxy streaming.
- `internal/store/` — Pure-Go SQLite (`modernc.org/sqlite`) persistence (`items`, `messages`, `tracked_threads`, `channels`).
- `internal/web/` — Gin REST + SSE API, same-origin CSRF guard, proxied file streaming, and embedded vanilla JS/CSS/HTML UI (`internal/web/static/`, no bundler).
- `internal/config/`, `internal/applog/`, `internal/trayicon/` — Settings/connection stores (`0600`), lazy sanitized `data/error.log`, PNG/ICO generation.
- `tests/e2e/` — `-tags e2e` live Mattermost integration suites (`TC-01`–`TC-20` and 30-pattern notification matrix `P01`–`P30`).
- `bak/` — Archived legacy Python prototype; do not modify unless explicitly requested.

## Build, Test & Release Commands

Always execute Go/Make/Git-write commands via `.agent/run.sh` (Docker image `mattermost-helper-agent:go1.27`). `Makefile` automatically switches to direct `sh -lc` when running inside Docker (`/.dockerenv`).

```sh
# Vet (default, e2e, windows/amd64 + windows/arm64 desktop) and full -race unit suite
bash .agent/run.sh sh -lc 'set -e; make vet && make test'

# Live Mattermost + Postgres E2E (run from host; auto-tears down containers)
make e2e

# Clean-SHA release tarballs + Windows .exe + SHA256SUMS.txt (commit first so VERSION has no -dirty)
bash .agent/run.sh sh -lc 'make clean && make package-all && (cd dist && sha256sum -c SHA256SUMS.txt)'

# Remove any leftover dev/E2E containers/networks (verify "removed 0 container(s)")
bash .agent/run.sh cleanup
```

## Non-Obvious Invariants & Traps

### 1. Windows Desktop, WebView2 & Win32 (`*_windows.go`)
- **Never import `github.com/wailsapp/go-webview2/pkg/webview2` or `github.com/wailsapp/go-webview2/pkg/edge`**:
  - `pkg/webview2` registers callbacks with 16-byte Go `string` params in `init()`, panicking before `main()` (silent failure on `-H windowsgui`).
  - `pkg/edge` calls `os.Exit(1)` on error.
  - Keep using the minimal ABI-exact COM bindings in `popup_webview2_windows.go` built on `go-webview2/pkg/combridge` + `webviewloader`.
- **Win32/COM callback ABI** (guarded by AST test `popup_session_test.go` on every `go test`):
  - Every `windows.NewCallback` / `combridge.RegisterVTable` target must take only pointer-sized scalar params and return one pointer-sized type (`uintptr`, `int`, `uint`, `*T`, `Handle`, `Pointer`).
  - COM `HRESULT` is 32-bit signed (`int32(uint32(hr)) < 0`, via `wv2HR`), never `int64(hr)`.
  - Never perform COM teardown or `DestroyWindow` re-entrantly inside `ProcessFailed` — defer via `PostMessage(wmCloseApp)`.
  - Never hijack `vkEscape` inside `AcceleratorKeyPressed` (breaks Japanese/Chinese IME and Mattermost modals) — minimize only on unhandled bubble-phase `Escape` in `popupEscapeInitScript`.
  - Mid-init STA abort must drain pending callbacks instead of tearing down mid-callback.
- **External URL launching (`internal/web/open_url_windows.go`)**: Always use Win32 `ShellExecuteW` directly — never `cmd /c start`, which triggers `%VAR%` expansion and breaks query strings (`&`), percent-encoded UTF-8 (`%`), and parentheses.
- **Native notifications (`notify_lifecycle.go` / `notify_windows.go`)**:
  - Keep state machine transitions in platform-neutral `notify_lifecycle.go` so Linux `-race` tests cover them.
  - `Shell_NotifyIconW(NIF_INFO)` hides its transient icon via `NIS_HIDDEN`; if `hideIcon` returns `false`, reset `iconAdded = false` so the next `Show()` recovers after Explorer restarts.

### 2. Mattermost Ingestion, Webhooks & Sync (`internal/engine/`, `internal/sync/`)
- **Webhook post types & attachment text**: Incoming webhooks with attachments arrive as `post.Type == "slack_attachment"` (or `custom_*`) with an empty `post.Message`. Always classify and preview via `IsIgnoredPostType(post)` and `EffectivePostText(post)` (which extracts `props.attachments` including `[]model.StringInterface` and numeric/bool scalars), never raw `post.Type != ""` or `post.Message`.
- **Webhook identity & filter symmetry**:
  - Webhooks carry the *creator's* `UserId` + `props.from_webhook == "true"`. Branch A (self-replies) MUST require `!fromWebhook` and allow `model.PostTypeMe` (`"me"`) while ignoring plugin/custom posts.
  - Resolve webhook names via `WebhookOverrideUsername(post.Props)` (`override_username` → `webhook_display_name`, skipping generic `"webhook"`).
  - `ignore_bots=true` still allows explicit `@me` (excluding quoted `> @me`), `isVIPChannel`, and `isVIPSender`. Persist `users.is_bot` in SQLite so bot filtering survives restarts and `Reload()`.
  - `muted_users` applies to 1:1 DMs only; for webhooks it matches `WebhookOverrideUsername`, never the human creator's mute status.
  - `muted_channels` suppresses broadcasts (`@all`/`@channel`/`@here`) and noise, allowing only direct human `@me` mentions.
  - Polite-closing suppression exempts both `reply` and `waiting` states so brief confirmations (`ok`/`好的`/`👍`) wake `waiting` items; waking a snoozed `waiting` item restores `waiting_since`.
- **Sync ordering & gap prevention**: Run one watermark catch-up on the first WS `hello` (`needsInitialSync = true` after initial `SyncNow`) so messages arriving during dial/backoff are never missed. Serialize WS post/reaction/delete mutations with `m.syncMu` and drain `syncMu`/tray sync before `db.Close()`.
- **Deep links**: Always construct `/<team_name>/pl/<post_id>` (works for channels, DMs, and GMs); use `/_redirect/pl/<post_id>` only when the user belongs to no team.
- **Backfill safety**: `ProcessPost` is not idempotent for incoming posts (replaying reopens `done` items and inflates `unread_count`). Backfill must skip posts already stored in `messages` or not newer than the item's latest activity, and cap its lookback window at `done_retention_days * 24h`.
- **File enrichment (`enrichStoredPostFiles`)**: Compare exact sorted file-ID sets (not slice lengths) so 2→1, 1→1 swaps, and attachment removals sync accurately. Cache fetched signatures in bounded `fileFetchSig` only after `UpdateMessageFiles` succeeds to avoid infinite re-fetches on posts with deleted files (`DeleteAt > 0`).
- **Context reaction budget (`LoadContext`)**: Compute `wantChannel` once, fetch surrounding posts up front, and reserve fallback `GetReactions` slots only for actual surrounding posts with `Metadata == nil` (max 10).

### 3. API, WebSocket & Security (`internal/mm/`, `internal/web/`, `internal/applog/`)
- **WebSocket HTTP/2 ALPN bug**: `http.Transport` with `ForceAttemptHTTP2` mutates a shared `tls.Config` to advertise `h2`. `DialWebSocket` MUST clone `tls.Config` and force `NextProtos = ["http/1.1"]`.
- **Typed errors & non-retry**: Keep `AuthError` (401), `PermissionError` (403), and `RateLimitError` (429) distinct. Never retry `CreatePost` on uncertain network errors — surface `OutcomeUnknownError` (HTTP 504 `outcome_unknown`) so replies are never duplicated.
- **Secret redaction & logging**: Sanitize every error log, HTTP error response, panic trace, and `applog` write with `mm.SanitizeSecret` (including both `Bearer` and `Token` auth schemes). `StdLogWriter` must persist full multi-line records when line 1 matches a persisted level/keyword so panic stack traces reach `data/error.log`. Keep `data/` (`0700`) and `mm_helper.db`/`settings.json`/`connection.json`/`error.log` (`0600`).
- **Web router boundaries**:
  - `requireAllowedHostMiddleware` rejects DNS-rebound `Host` headers on all routes before handlers run.
  - State-changing `/api/*` routes require `requireSameOriginMiddleware` (`Sec-Fetch-Site`, `Origin`/`Referer`) and `application/json` (including rejecting empty `Content-Type` on browser-originated requests; HTTP 415 otherwise).
  - `PUT /api/connection` and `ConnectionStore.Save` must NEVER carry an existing PAT across an origin change (`config.SameOriginURL`).
  - `POST /api/open-url` is gated to desktop mode (`cfg.DesktopMode || cfg.OpenURL != nil`); `POST /api/open-window` validates target URL against the configured Mattermost server origin (`validateSameOriginHTTPURL`).
  - `/api/files/:file_id` must keep `Cross-Origin-Resource-Policy: same-origin`, `Content-Security-Policy: default-src 'none'; sandbox`, `nosniff`, inline-image MIME allowlist, and `RouterConfig.MaxProxyFileBytes` (413 for known oversized files; `io.CopyN` + `panic(http.ErrAbortHandler)` to abort oversized chunked streams; no mutable package-level limit var).
  - Custom recovery middleware re-panics `http.ErrAbortHandler`, logs sanitized `debug.Stack()`, and checks `!c.Writer.Written()` before writing 500.
- **Frontend UI (`internal/web/static/`)**:
  - CSP forbids inline scripts/styles and external images (`img-src 'self' data:`); Markdown renderer must strip raw HTML and never emit external `<img>` tags.
  - Default locale is `ja`; keep `ja`/`en`/`zh` i18n keys in parity (checked by unit tests).
  - Guard `Esc` and keyboard shortcuts against IME composition (`isComposing` / `keyCode === 229`).
