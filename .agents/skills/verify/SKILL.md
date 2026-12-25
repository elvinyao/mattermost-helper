---
name: verify
description: >-
  End-to-end verification for mattermost-helper: runs the Docker Go vet/race
  unit gate (including Windows desktop tags and COM ABI guards), live Mattermost
  + PostgreSQL E2E suite when ingestion/sync/store changed, live headless demo
  browser check when UI changed, and mandatory Docker cleanup. Use before
  shipping or committing changes in mattermost-helper (skip live E2E/browser
  for docs-only changes).
---

# Verify `mattermost-helper`

Verify **what actually changed** and actively try to break it before shipping. Always execute Go/Make checks via `bash .agent/run.sh` (never run `go test`/`go vet` directly on the host).

## 1. Determine Scope

```bash
git status --short
git diff --stat
```

- **Docs / skills / rules only**: Confirm referenced paths/commands exist and skip Steps 3–4 (run Step 2 if unsure).
- **Backend / engine / sync / store / mm (`internal/mm/`, `internal/engine/`, `internal/sync/`, `internal/store/`)**: Run Step 2 **and** Step 3 (live Mattermost E2E).
- **Web API or Frontend (`internal/web/`)**: Run Step 2 **and** Step 4 (live browser demo check); also run Step 3 if API/sync behavior changed.
- **Windows desktop / tray / popup / notify (`*_windows.go`, `notify_*.go`, `popup_*.go`)**: Step 2 already validates cross-compiled `windows/amd64` + `windows/arm64` `-tags desktop,production` vet and AST callback ABI tests.

## 2. Automated Quality Gate (Zero Errors / Zero Warnings)

```bash
bash .agent/run.sh sh -lc 'set -e; make vet && make test'
```

(`make vet` covers default, `-tags e2e`, and Windows `amd64`/`arm64` `-tags desktop,production`; `make test` runs `go test -count=1 -race ./...`, including i18n parity and Win32/COM callback ABI AST checks.)

If any check fails, fix the root cause with a targeted regression test and re-run until green.

## 3. Live Mattermost E2E (When Ingestion, Sync, Store, or MM Client Changed)

Run the ephemeral Mattermost + PostgreSQL integration suite (`TC-01`–`TC-20` and 30-pattern notification matrix `P01`–`P30`, auto-tears down on exit):

```bash
make e2e
```

## 4. Live Browser UI Verification (When `internal/web/` Changed)

Start an isolated headless demo server (never mutate `./data/`):

```bash
AGENT_PORT=18787 bash .agent/run.sh go run . --demo --host 0.0.0.0 --port 18787 --data-dir /tmp/mm-verify
```

Delegate live UI checks to the `browser` subagent (`http://127.0.0.1:18787`):

1. **Health & Console**: Confirm 0 console errors, 0 uncaught exceptions, 0 HTTP 5xx, and build version renders in the footer.
2. **4+2 Views & i18n**: Switch `ja` / `en` / `zh`, verify primary (`Reply`, `Tasks`, `Waiting`, `FYI`) and secondary (`Snoozed`, `Done`) views render cleanly with no untranslated keys or layout overflow.
3. **Detail Drawer & Changed Paths**: Verify auto-scroll to latest, floating `↓ Latest` jump button when scrolled up, Markdown rendering (code Copy, no broken raw HTML/external images), `@mention` alias display + hover tooltip, 4-tab Settings, and IME-safe `Esc`.

Stop the temporary server task when done.

## 5. Cleanup Gate (Mandatory)

```bash
bash .agent/run.sh cleanup
```

Confirm zero leftover temporary containers/networks (`removed 0 container(s)` on a clean check).

## 6. Report

Summarize concisely:
- Checks executed (vet/test, live Mattermost E2E, live browser UI) and pass/fail results
- Any edge cases caught and fixed
- Confirmation that `bash .agent/run.sh cleanup` left 0 containers
