# Design & UX Principles (`mattermost-helper`)

## Visual & Copy Philosophy

1. **Minimalist, High-Signal Personal Workbench**:
   - Avoid unnecessary secondary labels, verbose helper prose, and redundant badges. Let layout, icons, concise tooltips, and status indicators explain themselves.
   - Always render the build date/time version in the UI footer (and `/api/health`) so the user can tell immediately which build is running.
2. **Japanese-First, Trilingual Parity**:
   - Default locale is `ja`; maintain **100% `ja` / `en` / `zh` i18n key parity** across UI controls, tooltips, modals, and errors (guarded by unit tests).

## Action Inbox & Detail Drawer Patterns

- **4+2 View Separation**: Keep primary triage (`Reply`, `Tasks`, `Waiting`, `FYI`) visually distinct from `Snoozed` and `Done`; support clickable `#channel`/`tag` filters and 5-second Undo (`z`).
- **Detail Drawer Scrolling**: Auto-scroll to the latest message on open, show a floating **↓ Latest** jump button whenever scrolled up, and **never yank scroll position** on background SSE/refresh updates.
- **Safe Rich Rendering**:
  - Render DOM-only Markdown (fenced code blocks with 1-click Copy, lists/checklists, quotes, `@mentions`, lookalike-domain link badges, privacy-preserving external image pills — never raw HTML or external `<img>`).
  - Render matched `@mentions` as `@DisplayName` with hover tooltip `@username` in **both** the Detail Drawer body and left list preview; keep unmatched IDs as `@id`.
  - Load full threads and surrounding channel context (5 messages before/after with focal highlight), inline emoji reactions (Trigger Rule shortcuts + custom `:shortcode:`), and proxied image thumbnails/Lightbox.
- **Direct Reply Safety**: Support `⌘/Ctrl+Enter` direct reply with live trigger-rule preview and explicit feedback if delivery outcome is uncertain (`504 outcome_unknown`, never silently duplicated).

## Windowing, Settings & Keyboard/IME Rules

- **Reusable Mattermost Window**: Default quick-open (`o` / row action) opens the reusable dedicated Mattermost window (WebView2 matching main window bounds on Windows `.exe`; reusable named tab in browser) with live Force Close / Close Tab controls.
- **4-Tab Settings**: Organize settings cleanly into `Triggers`, `Focus`, `Mute`, and `System` with live directory autocomplete (avoid free-text guesswork where directory lookup exists).
- **IME-Safe Shortcuts**: Guard `Esc` and keyboard shortcuts against IME composition (`isComposing` / `keyCode === 229`). On Windows WebView2, never hijack `vkEscape` inside `AcceleratorKeyPressed` (breaks JA/ZH IME and Mattermost modals) — minimize only on unhandled bubble-phase `Escape`.
