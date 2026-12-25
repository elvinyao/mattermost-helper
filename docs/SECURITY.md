# Security & Threat Model (`mattermost-helper`)

## Deployment & Trust Boundary

- **Environment**: Single-user local workbench bound to `127.0.0.1` by default (ephemeral localhost port in desktop mode). Zero outbound network traffic except the user's configured Mattermost server; zero external CDNs, fonts, or analytics.
- **Untrusted Inputs**: Incoming Mattermost posts/webhooks/attachments, external links inside messages, proxied files, and other local browser tabs attempting CSRF or DNS rebinding against localhost.

## Mandatory Security Invariants

1. **Local Storage & Secret Hygiene**:
   - Keep `data/` permissions `0700` and `mm_helper.db`, `settings.json`, `connection.json`, `error.log` permissions `0600`.
   - Sanitize every error log, HTTP error response, panic stack trace, and `applog` write with `mm.SanitizeSecret` (covering both `Bearer` and `Token` auth schemes).
   - Keep `StdLogWriter` persisting full multi-line records when line 1 matches a persisted level/keyword so panic traces reach `data/error.log`.
2. **Host, Same-Origin CSRF & PAT Origin Isolation**:
   - `requireAllowedHostMiddleware` must reject DNS-rebound `Host` headers on **all** routes before handlers execute.
   - State-changing `/api/*` routes must enforce `requireSameOriginMiddleware` (`Sec-Fetch-Site`, `Origin`/`Referer`) and `application/json` (rejecting empty `Content-Type` on browser-originated requests with HTTP 415).
   - `PUT /api/connection` and `ConnectionStore.Save` must **never** carry an existing PAT across a server origin change (`config.SameOriginURL`).
3. **URL Launching & Popup Window Boundaries**:
   - `POST /api/open-url` must remain gated to desktop mode (`cfg.DesktopMode || cfg.OpenURL != nil`).
   - On Windows (`internal/web/open_url_windows.go`), launch external URLs directly via Win32 `ShellExecuteW` — **never** `cmd /c start` (prevents `%VAR%` expansion and broken `&`/`%`/parentheses).
   - `POST /api/open-window` must validate the target URL against the configured Mattermost server origin (`validateSameOriginHTTPURL`).
4. **Sandboxed File Proxy, Recovery & Frontend CSP**:
   - `/api/files/:file_id` must keep `Cross-Origin-Resource-Policy: same-origin`, `Content-Security-Policy: default-src 'none'; sandbox`, `X-Content-Type-Options: nosniff`, inline-image MIME allowlist (SVG/HTML/PDF forced to `attachment`), and `RouterConfig.MaxProxyFileBytes` (HTTP 413 for known oversized files; `io.CopyN` + `panic(http.ErrAbortHandler)` for oversized chunked streams; no mutable package-level limit var).
   - Custom recovery middleware must re-panic `http.ErrAbortHandler`, log sanitized `debug.Stack()`, and check `!c.Writer.Written()` before writing HTTP 500.
   - Frontend CSP must forbid inline scripts/styles and external images (`default-src 'self'`, `img-src 'self' data:`); Markdown renderer must strip raw HTML and never emit external `<img>` tags.

## Explicitly Out of Scope (Avoid Over-Engineering)

- No multi-user authentication/RBAC layer (the tool is a single-user local desktop/localhost app).
- No server-side TLS termination or cloud OAuth proxy.
