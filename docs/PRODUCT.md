# Product Principles (`mattermost-helper`)

## Purpose & Target User

`mattermost-helper` is a **local-first Mattermost Action Inbox** for an individual engineer, built as a single-binary **Go 1.27** (`CGO_ENABLED=0`) app with Gin, pure-Go SQLite (`modernc.org/sqlite`), embedded vanilla JS/CSS/HTML, and Wails v2 Windows desktop packaging.

## Core Principles

1. **Zero-Cloud, Single-Binary Simplicity**:
   - No cloud backend, no external telemetry, no frontend build step (no bundler/npm pipeline).
   - All persistent state lives locally under `data/` (`mm_helper.db`, `settings.json`, `connection.json`, `error.log`, optional `user_aliases.txt`).
2. **Low-Friction 4+2 Triage**:
   - Turn DMs, `@mentions`, tracked thread follow-ups, broadcasts, emoji reactions, and reply keywords into four primary views (`Reply`, `Tasks`, `Waiting`, `FYI`) plus two secondary views (`Snoozed`, `Done`).
   - Support OR-combined trigger rules (emoji reaction **or** reply keywords/inline emoji) so users can triage naturally even when reacting with an emoji is awkward.
   - Resolve `@username` mentions to human display names with **zero extra Mattermost API calls** via locally cached SQLite users overridden by `data/user_aliases.txt`.
3. **Safe Backfill & Non-Destructive Retention**:
   - On-demand Backfill must never reopen `done` items or inflate `unread_count`.
   - Retention cleanup (`done_retention_days`) always preserves noted, tagged, or due-dated items.
4. **Native Desktop Ergonomics**:
   - Windows `.exe` minimizes to system tray with unread/VIP badge dot, Quiet Mode, native Action Center notifications, and a reusable Mattermost popup window.

## Explicit Anti-Goals (Do Not Build)

- **No frontend build pipeline / SPA framework rewrite** (keep embedded vanilla JS/CSS/HTML in `internal/web/static/`).
- **No cloud relay, multi-user SaaS, or external CDN/font/analytics dependencies**.
- **No extra Mattermost API fan-out** for `@mention` name resolution when SQLite cache + `user_aliases.txt` handles it locally.
- **No edits to archived legacy prototype** under `bak/` unless explicitly requested.
