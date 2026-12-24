(() => {
  "use strict";

  const {
    t,
    getLocale,
    hasUrlOverride,
    setLocale,
    onChange: onLocaleChange,
    applyDOM,
    formatRelativeAge,
    formatSnoozeRemaining,
    formatClock,
    formatExactTime,
    formatExactDate,
    formatDueDate,
  } = window.MMI18n;

  const STATES = ["reply", "task", "waiting", "fyi", "snoozed", "done"];
  const EMOJI_ACTIONS = ["task", "done", "waiting", "snooze", "reply", "fyi", "ignore"];
  const INDICATOR_KEYS = {
    high: "indicator.high",
    overdue: "indicator.overdue",
    "needs-reply": "indicator.needsReply",
  };
  const STATE_TOAST_KEYS = {
    reply: "toast.movedReply",
    task: "toast.movedTask",
    waiting: "toast.movedWaiting",
    snoozed: "toast.movedSnoozed",
    done: "toast.movedDone",
    fyi: "toast.movedFyi",
  };
  const CHIP_PLACEHOLDER_KEYS = {
    vip_users: "settings.vipUsersPlaceholder",
    vip_channels: "settings.vipChannelsPlaceholder",
    muted_channels: "settings.mutedChannelsPlaceholder",
    muted_users: "settings.mutedUsersPlaceholder",
  };
  const EMOJI_UNICODE_MAP = {
    pushpin: ["📌"],
    white_check_mark: ["✅"],
    hourglass_flowing_sand: ["⏳", "⌛"],
    hourglass: ["⏳", "⌛"],
    alarm_clock: ["⏰"],
    rocket: ["🚀"],
    eyes: ["👀"],
    bookmark: ["🔖"],
    fire: ["🔥"],
    star: ["⭐"],
    warning: ["⚠️", "⚠"],
    memo: ["📝"],
    bell: ["🔔"],
  };
  const EMOJI_GLYPH_MAP = {
    "+1": "👍",
    thumbsup: "👍",
    "-1": "👎",
    thumbsdown: "👎",
    eyes: "👀",
    white_check_mark: "✅",
    heavy_check_mark: "✔️",
    check: "✅",
    pushpin: "📌",
    hourglass_flowing_sand: "⏳",
    hourglass: "⌛",
    alarm_clock: "⏰",
    pray: "🙏",
    tada: "🎉",
    rocket: "🚀",
    fire: "🔥",
    heart: "❤️",
    "100": "💯",
    sparkles: "✨",
    thinking: "🤔",
    bulb: "💡",
    warning: "⚠️",
    bookmark: "🔖",
    memo: "📝",
    bell: "🔔",
    clap: "👏",
    raised_hands: "🙌",
    sob: "😭",
    laughing: "😆",
    smile: "😄",
    grinning: "😀",
    sweat_smile: "😅",
    joy: "😂",
    ok_hand: "👌",
    muscle: "💪",
    wave: "👋",
    star: "⭐",
    x: "❌",
    question: "❓",
    exclamation: "❗",
    coffee: "☕",
    wrench: "🔧",
    bug: "🐛",
    lock: "🔒",
  };
  const CORE_QUICK_EMOJIS = ["+1", "eyes", "white_check_mark", "pray", "tada"];
  const SAFE_RASTER_IMAGE_MIMES = new Set([
    "image/png",
    "image/jpeg",
    "image/gif",
    "image/webp",
    "image/bmp",
    "image/avif",
  ]);
  const VALID_EMOJI_NAME_RE = /^[a-z0-9_+-]{1,64}$/;

  const appState = {
    view: "reply",
    query: "",
    channelFilter: "",
    channelFilterLabel: "",
    tagFilter: "",
    items: [],
    counts: {},
    sync: { state: "connecting", error: null },
    buildInfo: { version: "", buildTime: "", buildCommit: "" },
    desktop: Boolean(window.__MM_DESKTOP__),
    windowOpen: false,
    windowClosing: false,
    namedTabWindow: null,
    selectedKey: null,
    openKey: null,
    openItem: null,
    openMessages: [],
    openContextMode: "",
    openFocalPostId: "",
    pinToBottom: false,
    lastDrawerScrollTop: 0,
    noteExpanded: false,
    replySending: false,
    threadLoading: false,
    threadLoadingMode: "",
    backfillRunning: false,
    clearDoneRunning: false,
    replyDrafts: new Map(),
    pendingReactions: new Set(),
    rxPopoverPostId: null,
    rxPopoverAnchor: null,
    lastUndo: null,
    settings: null,
    directory: { users: [], channels: [] },
    userNameMap: new Map(),
    lastDirectoryAt: 0,
    connection: { mm_url: "", has_token: false, token_hint: "", verify_ssl: true, source: "none" },
    connClearToken: false,
    localeBootSynced: false,
    loadSeq: 0,
    detailSeq: 0,
    threadLoadSeq: 0,
    refreshTimer: null,
    searchTimer: null,
    toastTimer: null,
  };

  const els = {
    syncPill: document.getElementById("sync-pill"),
    syncDot: document.getElementById("sync-dot"),
    syncText: document.getElementById("sync-text"),
    syncBtn: document.getElementById("sync-btn"),
    navButtons: Array.from(document.querySelectorAll(".nav-item")),
    filterChips: document.getElementById("filter-chips"),
    searchInput: document.getElementById("search-input"),
    searchKbd: document.getElementById("search-kbd"),
    searchClear: document.getElementById("search-clear"),
    clearFyiBtn: document.getElementById("clear-fyi-btn"),
    clearDoneBtn: document.getElementById("clear-done-btn"),
    itemList: document.getElementById("item-list"),
    emptyState: document.getElementById("empty-state"),
    drawer: document.getElementById("drawer"),
    drawerChannel: document.getElementById("drawer-channel"),
    drawerTime: document.getElementById("drawer-time"),
    drawerClose: document.getElementById("drawer-close"),
    drawerTitle: document.getElementById("drawer-title"),
    linkWindow: document.getElementById("link-window"),
    linkWindowLabel: document.getElementById("link-window-label"),
    linkWindowClose: document.getElementById("link-window-close"),
    linkWindowCloseLabel: document.getElementById("link-window-close-label"),
    linkWeb: document.getElementById("link-web"),
    railCloseWindow: document.getElementById("rail-close-window"),
    railCloseWindowLabel: document.getElementById("rail-close-window-label"),
    appVersion: document.getElementById("app-version"),
    drawerActions: Array.from(document.querySelectorAll(".drawer-actions .state-btn")),
    snoozeBar: document.getElementById("snooze-bar"),
    snoozeButtons: Array.from(document.querySelectorAll("#snooze-bar .chip-btn")),
    dueBar: document.getElementById("due-bar"),
    dueButtons: Array.from(document.querySelectorAll("#due-bar .due-chip[data-due]")),
    dueCustomBtn: document.getElementById("due-custom-btn"),
    dueDateInput: document.getElementById("due-date-input"),
    dueClearBtn: document.getElementById("due-clear-btn"),
    drawerLoadThread: document.getElementById("drawer-load-thread"),
    drawerLoadAround: document.getElementById("drawer-load-around"),
    drawerMessages: document.getElementById("drawer-messages"),
    drawerJumpLatest: document.getElementById("drawer-jump-latest"),
    drawerTag: document.getElementById("drawer-tag"),
    drawerPriority: document.getElementById("drawer-priority"),
    drawerNoteToggle: document.getElementById("drawer-note-toggle"),
    drawerNote: document.getElementById("drawer-note"),
    drawerReply: document.getElementById("drawer-reply"),
    replyRulePreview: document.getElementById("reply-rule-preview"),
    drawerReplySend: document.getElementById("drawer-reply-send"),
    replySendKbd: document.getElementById("reply-send-kbd"),
    settingsBtn: document.getElementById("settings-btn"),
    settingsModal: document.getElementById("settings-modal"),
    settingsClose: document.getElementById("settings-close"),
    settingsCancel: document.getElementById("settings-cancel"),
    settingsSave: document.getElementById("settings-save"),
    settingsError: document.getElementById("settings-error"),
    tabButtons: Array.from(document.querySelectorAll(".modal-tabs .tab-btn")),
    tabTriggers: document.getElementById("tab-triggers"),
    tabFocus: document.getElementById("tab-focus"),
    tabMute: document.getElementById("tab-mute"),
    tabSystem: document.getElementById("tab-system"),
    emojiRulesBody: document.getElementById("emoji-rules-body"),
    addRuleBtn: document.getElementById("add-rule-btn"),
    setTrackOutgoingWaiting: document.getElementById("set-track-outgoing-waiting"),
    setIgnoreBots: document.getElementById("set-ignore-bots"),
    setLanguage: document.getElementById("set-language"),
    setNotificationsEnabled: document.getElementById("set-notifications-enabled"),
    setLookbackHours: document.getElementById("set-lookback-hours"),
    btnBackfill: document.getElementById("btn-backfill"),
    setDoneRetentionDays: document.getElementById("set-done-retention-days"),
    setWaitingHours: document.getElementById("set-waiting-hours"),
    setFyiDays: document.getElementById("set-fyi-days"),
    setSnoozeHours: document.getElementById("set-snooze-hours"),
    connSource: document.getElementById("conn-source"),
    setConnUrl: document.getElementById("set-conn-url"),
    setConnToken: document.getElementById("set-conn-token"),
    btnClearToken: document.getElementById("btn-clear-token"),
    setConnVerifySSL: document.getElementById("set-conn-verify-ssl"),
    connDemoHint: document.getElementById("conn-demo-hint"),
    confirmModal: document.getElementById("confirm-modal"),
    confirmClose: document.getElementById("confirm-close"),
    confirmCount: document.getElementById("confirm-count"),
    confirmCancel: document.getElementById("confirm-cancel"),
    confirmOk: document.getElementById("confirm-ok"),
    shortcutsBtn: document.getElementById("shortcuts-btn"),
    shortcutsModal: document.getElementById("shortcuts-modal"),
    shortcutsClose: document.getElementById("shortcuts-close"),
    guideEmojiList: document.getElementById("guide-emoji-list"),
    guideOpenSettings: document.getElementById("guide-open-settings"),
    lightboxModal: document.getElementById("lightbox-modal"),
    lightboxName: document.getElementById("lightbox-name"),
    lightboxInfo: document.getElementById("lightbox-info"),
    lightboxDownload: document.getElementById("lightbox-download"),
    lightboxClose: document.getElementById("lightbox-close"),
    lightboxStage: document.getElementById("lightbox-stage"),
    lightboxImg: document.getElementById("lightbox-img"),
    rxPopover: document.getElementById("rx-popover"),
    rxQuickRow: document.getElementById("rx-quick-row"),
    rxCustomInput: document.getElementById("rx-custom-input"),
    toast: document.getElementById("toast"),
    tooltip: document.getElementById("tooltip"),
  };

  /* Instant Fixed-Portal Tooltip Controller */
  const tooltipCtrl = (() => {
    let activeTarget = null;
    let showTimer = null;
    let visible = false;
    let lastHideAt = 0;
    let lastPointerDownAt = 0;

    function hide(resetInstant = false) {
      if (showTimer !== null) {
        clearTimeout(showTimer);
        showTimer = null;
      }
      if (visible) {
        lastHideAt = resetInstant ? 0 : Date.now();
      } else if (resetInstant) {
        lastHideAt = 0;
      }
      visible = false;
      activeTarget = null;
      els.tooltip.classList.remove("visible");
      els.tooltip.classList.add("hidden");
    }

    function position(target) {
      if (!target || !target.isConnected) {
        hide(true);
        return;
      }
      const rect = target.getBoundingClientRect();
      if (rect.width === 0 && rect.height === 0) {
        hide(true);
        return;
      }

      els.tooltip.style.left = "0px";
      els.tooltip.style.top = "0px";
      els.tooltip.classList.remove("hidden");
      els.tooltip.classList.remove("visible");

      const tipRect = els.tooltip.getBoundingClientRect();
      const vw = window.innerWidth;
      const vh = window.innerHeight;
      const gap = 7;
      const pad = 8;
      const pref = target.getAttribute("data-tip-pos") || "auto";

      let x;
      let y;

      if (pref === "right") {
        x = rect.right + gap;
        y = rect.top + (rect.height - tipRect.height) / 2;
        if (x + tipRect.width + pad > vw) {
          x = rect.left + (rect.width - tipRect.width) / 2;
          y = rect.top - tipRect.height - gap;
          if (y < pad) y = rect.bottom + gap;
        }
      } else if (pref === "left") {
        x = rect.left - tipRect.width - gap;
        y = rect.top + (rect.height - tipRect.height) / 2;
        if (x < pad) {
          x = rect.left + (rect.width - tipRect.width) / 2;
          y = rect.top - tipRect.height - gap;
          if (y < pad) y = rect.bottom + gap;
        }
      } else if (pref === "bottom") {
        x = rect.left + (rect.width - tipRect.width) / 2;
        y = rect.bottom + gap;
        if (y + tipRect.height + pad > vh) {
          y = rect.top - tipRect.height - gap;
        }
      } else {
        x = rect.left + (rect.width - tipRect.width) / 2;
        y = rect.top - tipRect.height - gap;
        if (y < pad) {
          y = rect.bottom + gap;
        }
      }

      x = Math.max(pad, Math.min(x, vw - tipRect.width - pad));
      y = Math.max(pad, Math.min(y, vh - tipRect.height - pad));

      els.tooltip.style.left = `${Math.round(x)}px`;
      els.tooltip.style.top = `${Math.round(y)}px`;
      els.tooltip.classList.add("visible");
      visible = true;
    }

    function showNow(target) {
      if (!target || !target.isConnected) {
        hide(true);
        return;
      }
      const tipText = target.getAttribute("data-tip");
      if (!tipText) {
        hide(true);
        return;
      }

      els.tooltip.textContent = "";
      const textEl = document.createElement("span");
      textEl.className = "tooltip-text";
      textEl.textContent = tipText;
      els.tooltip.appendChild(textEl);

      const tipKbd = target.getAttribute("data-tip-kbd");
      if (tipKbd) {
        const kbdEl = document.createElement("kbd");
        kbdEl.className = "tooltip-kbd";
        kbdEl.textContent = tipKbd;
        els.tooltip.appendChild(kbdEl);
      }

      position(target);
    }

    function schedule(target) {
      if (!target || !target.getAttribute("data-tip")) {
        hide();
        return;
      }
      if (target === activeTarget && (visible || showTimer !== null)) {
        return;
      }
      if (showTimer !== null) {
        clearTimeout(showTimer);
        showTimer = null;
      }
      activeTarget = target;
      const instant = visible || Date.now() - lastHideAt < 220;
      if (instant) {
        showNow(target);
      } else {
        showTimer = setTimeout(() => {
          showTimer = null;
          if (activeTarget === target) showNow(target);
        }, 120);
      }
    }

    document.addEventListener("pointerover", (ev) => {
      const target = ev.target instanceof Element ? ev.target.closest("[data-tip]") : null;
      if (!target) {
        if (activeTarget) hide();
        return;
      }
      schedule(target);
    });

    document.addEventListener("pointerout", (ev) => {
      if (!activeTarget) return;
      const related = ev.relatedTarget instanceof Element ? ev.relatedTarget.closest("[data-tip]") : null;
      if (related === activeTarget) return;
      hide();
    });

    document.addEventListener(
      "pointerdown",
      () => {
        lastPointerDownAt = Date.now();
        hide(true);
      },
      true
    );

    document.addEventListener("click", () => hide(true), true);

    document.addEventListener("focusin", (ev) => {
      if (Date.now() - lastPointerDownAt < 300) return;
      const target = ev.target instanceof Element ? ev.target.closest("[data-tip]") : null;
      if (!target) return;
      if (typeof target.matches === "function" && !target.matches(":focus-visible")) return;
      schedule(target);
    });

    document.addEventListener("focusout", (ev) => {
      if (!activeTarget) return;
      const leaving = ev.target instanceof Element ? ev.target.closest("[data-tip]") : null;
      if (leaving === activeTarget) hide(true);
    });

    document.addEventListener("scroll", () => hide(true), { capture: true, passive: true });
    document.addEventListener("keydown", () => hide(true), true);
    window.addEventListener("resize", () => hide(true));
    window.addEventListener("blur", () => hide(true));

    return {
      hide,
      refreshIfActive(target) {
        if (visible && activeTarget === target) showNow(target);
      },
      cleanupDetached() {
        if (activeTarget && !activeTarget.isConnected) hide(true);
      },
    };
  })();

  /* Safe static SVG helper (only hardcoded paths, never untrusted input) */
  const ICON_PATHS = {
    open: [
      "M6.5 3.5H4a1.5 1.5 0 0 0-1.5 1.5v7A1.5 1.5 0 0 0 4 13.5h7a1.5 1.5 0 0 0 1.5-1.5V9.5",
      "M9 2.5h4.5V7M13.2 2.8 7.5 8.5",
    ],
    task: ["M3 4.5A1.5 1.5 0 0 1 4.5 3h7A1.5 1.5 0 0 1 13 4.5v7a1.5 1.5 0 0 1-1.5 1.5h-7A1.5 1.5 0 0 1 3 11.5v-7Z", "m5.5 8 1.7 1.7 3.3-3.4"],
    waiting: ["M8 2.5a5.5 5.5 0 1 0 0 11 5.5 5.5 0 0 0 0-11Z", "M8 5v3.2l2.1 1.3"],
    snooze: ["M12.8 9.8A5.3 5.3 0 0 1 6.2 3.2a5.5 5.5 0 1 0 6.6 6.6Z"],
    done: ["M3.2 8.3 6.5 11.5 12.8 4.8"],
    delete: ["m4.5 4.5 7 7m0-7-7 7"],
    download: ["M8 2.5v8m0 0-3-3m3 3 3-3", "M3 12.5h10"],
  };

  function makeSvg(name) {
    const ns = "http://www.w3.org/2000/svg";
    const svg = document.createElementNS(ns, "svg");
    svg.setAttribute("viewBox", "0 0 16 16");
    svg.setAttribute("fill", "none");
    svg.setAttribute("stroke", "currentColor");
    svg.setAttribute("stroke-width", "1.5");
    svg.setAttribute("stroke-linecap", "round");
    svg.setAttribute("stroke-linejoin", "round");
    svg.setAttribute("aria-hidden", "true");
    for (const d of ICON_PATHS[name] || []) {
      const path = document.createElementNS(ns, "path");
      path.setAttribute("d", d);
      svg.appendChild(path);
    }
    return svg;
  }

  function safeUrl(raw) {
    if (!raw || typeof raw !== "string") return null;
    try {
      const parsed = new URL(raw.trim());
      if (parsed.protocol === "https:" || parsed.protocol === "http:") {
        return parsed.href;
      }
    } catch {
      return null;
    }
    return null;
  }

  function channelMarker(item) {
    if (item.channel_type === "D") return "DM";
    if (item.channel_type === "G") return item.channel_name || t("channel.groupFallback");
    if (item.channel_name) return `#${item.channel_name}`;
    return "";
  }

  function channelFilterValue(item) {
    if (item.channel_type === "D") return "DM";
    return item.channel_name || "";
  }

  function hoursUntilTomorrowMorning() {
    const now = new Date();
    const target = new Date(now);
    target.setDate(target.getDate() + 1);
    target.setHours(9, 0, 0, 0);
    return Math.max(1, Math.round((target.getTime() - now.getTime()) / 3600000));
  }

  function endOfLocalDayMs(dateObj) {
    const d = new Date(dateObj.getFullYear(), dateObj.getMonth(), dateObj.getDate(), 23, 59, 59, 999);
    return d.getTime();
  }

  function computePresetDueDate(kind) {
    const now = new Date();
    const d = new Date(now.getFullYear(), now.getMonth(), now.getDate());
    if (kind === "today") return endOfLocalDayMs(d);
    if (kind === "tomorrow") {
      d.setDate(d.getDate() + 1);
      return endOfLocalDayMs(d);
    }
    if (kind === "week") {
      const day = d.getDay();
      if (day >= 1 && day <= 4) d.setDate(d.getDate() + (5 - day));
      else if (day === 5) d.setDate(d.getDate() + 2);
      else if (day === 6) d.setDate(d.getDate() + 1);
      else d.setDate(d.getDate() + 5);
      return endOfLocalDayMs(d);
    }
    return null;
  }

  function parseLocalDateInputMs(ymd) {
    const m = /^(\d{4})-(\d{2})-(\d{2})$/.exec((ymd || "").trim());
    if (!m) return null;
    const d = new Date(Number(m[1]), Number(m[2]) - 1, Number(m[3]), 23, 59, 59, 999);
    return Number.isNaN(d.getTime()) ? null : d.getTime();
  }

  function showToast(message, options = {}) {
    appState.lastUndo = null;
    els.toast.classList.remove("toast-warning");
    if (options && options.tone === "warning") {
      els.toast.classList.add("toast-warning");
    }
    els.toast.textContent = message;
    els.toast.classList.remove("hidden");
    clearTimeout(appState.toastTimer);
    const duration = options && Number(options.duration) > 0 ? Number(options.duration) : 2400;
    appState.toastTimer = setTimeout(() => {
      els.toast.classList.add("hidden");
      els.toast.classList.remove("toast-warning");
    }, duration);
  }

  function captureUndoSnapshot(item) {
    if (!item || !item.unit_key) return null;
    return {
      unit_key: item.unit_key,
      state: item.state,
      prev_state: item.prev_state || item.state,
      needs_reply: Boolean(item.needs_reply),
      waiting_since: item.waiting_since ?? null,
      snooze_until: item.snooze_until ?? null,
      waiting_overdue: Boolean(item.waiting_overdue),
      unread_count: Number(item.unread_count || 0),
    };
  }

  function showUndoToast(message, undoPayload) {
    appState.lastUndo = { ...undoPayload, expiresAt: Date.now() + 5000 };
    els.toast.classList.remove("toast-warning");
    els.toast.textContent = "";
    const msgEl = document.createElement("span");
    msgEl.textContent = message;

    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "toast-undo-btn";
    const label = document.createElement("span");
    label.textContent = t("toast.undoBtn");
    const kbd = document.createElement("kbd");
    kbd.className = "toast-kbd";
    kbd.textContent = "z";
    btn.appendChild(label);
    btn.appendChild(kbd);
    btn.addEventListener("click", (ev) => {
      ev.stopPropagation();
      performUndo();
    });

    els.toast.appendChild(msgEl);
    els.toast.appendChild(btn);
    els.toast.classList.remove("hidden");
    clearTimeout(appState.toastTimer);
    appState.toastTimer = setTimeout(() => {
      els.toast.classList.add("hidden");
      appState.lastUndo = null;
    }, 5000);
  }

  async function performUndo() {
    const undo = appState.lastUndo;
    if (!undo || Date.now() > undo.expiresAt) {
      appState.lastUndo = null;
      els.toast.classList.add("hidden");
      return;
    }
    appState.lastUndo = null;
    clearTimeout(appState.toastTimer);
    els.toast.classList.add("hidden");

    try {
      if (undo.type === "single" && undo.snapshot) {
        const s = undo.snapshot;
        await api(`/api/items/${encodeURIComponent(s.unit_key)}`, {
          method: "PATCH",
          body: JSON.stringify({
            state: s.state,
            prev_state: s.prev_state,
            needs_reply: s.needs_reply,
            waiting_since: s.waiting_since,
            snooze_until: s.snooze_until,
            waiting_overdue: s.waiting_overdue,
            unread_count: s.unread_count,
          }),
        });
      } else if (undo.type === "bulk" && Array.isArray(undo.snapshots) && undo.snapshots.length > 0) {
        await api("/api/items/bulk-restore", {
          method: "POST",
          body: JSON.stringify({ items: undo.snapshots }),
        });
      }
      await loadItems();
      showToast(t("toast.undone"));
    } catch (err) {
      showToast(err.message);
    }
  }

  async function api(path, options = {}) {
    const resp = await fetch(path, {
      headers: { "Content-Type": "application/json", ...(options.headers || {}) },
      ...options,
    });
    const text = await resp.text();
    let data = null;
    if (text) {
      try {
        data = JSON.parse(text);
      } catch {
        data = null;
      }
    }
    if (!resp.ok) {
      const detail =
        (data && (data.error || data.detail)) || t("error.requestFailed", { status: resp.status });
      const err = new Error(detail);
      err.status = resp.status;
      err.code = (data && data.code) || "";
      err.data = data;
      throw err;
    }
    return data;
  }

  function formatRateLimitToast(err) {
    const sec = Number(err && err.data && err.data.retry_after_sec);
    if (Number.isFinite(sec) && sec > 0) {
      return t("toast.rateLimitedRetry", { n: Math.ceil(sec) });
    }
    return t("toast.rateLimited");
  }

  /* External browser & reusable window link opening */
  function openUrl(rawUrl) {
    const clean = safeUrl(rawUrl);
    if (!clean) return;
    if (appState.desktop) {
      api("/api/open-url", {
        method: "POST",
        body: JSON.stringify({ url: clean }),
      }).catch((err) => showToast(err.message));
      return;
    }
    window.open(clean, "_blank", "noopener,noreferrer");
  }

  function openReusableWindow(rawUrl) {
    const clean = safeUrl(rawUrl);
    if (!clean) return;
    if (appState.desktop) {
      api("/api/open-window", {
        method: "POST",
        body: JSON.stringify({ url: clean }),
      })
        .then((res) => {
          appState.windowOpen =
            res && typeof res.window_open === "boolean" ? res.window_open : true;
          syncWindowOpenUI();
        })
        .catch((err) => showToast(err.message));
      return;
    }
    const w = window.open(clean, "mm_helper_mattermost");
    if (w) {
      appState.namedTabWindow = w;
      appState.windowOpen = !w.closed;
      if (typeof w.focus === "function") {
        w.focus();
      }
      syncWindowOpenUI();
    }
  }

  async function forceCloseWindow() {
    if (appState.windowClosing) return;
    tooltipCtrl.hide(true);
    if (appState.desktop) {
      appState.windowClosing = true;
      syncWindowOpenUI();
      try {
        const res = await api("/api/close-window", { method: "POST" });
        appState.windowOpen = Boolean(res && res.window_open);
        showToast(t("toast.windowClosed"));
      } catch (err) {
        showToast(err.message);
      } finally {
        appState.windowClosing = false;
        syncWindowOpenUI();
      }
      return;
    }
    if (appState.namedTabWindow) {
      try {
        if (!appState.namedTabWindow.closed) {
          appState.namedTabWindow.close();
        }
      } catch {
        // ignore browser close restrictions
      }
    }
    appState.namedTabWindow = null;
    appState.windowOpen = false;
    syncWindowOpenUI();
    showToast(t("toast.sameTabClosed"));
  }

  function openExternalLink(item) {
    const webUrl = safeUrl(item && item.web_url);
    if (!webUrl) return;
    if (appState.desktop) {
      openReusableWindow(webUrl);
      return;
    }
    openUrl(webUrl);
  }

  function syncOpenWindowUI() {
    const labelKey = appState.desktop ? "drawer.openWindow" : "drawer.openSameTab";
    const tipKey = appState.desktop ? "drawer.openWindowTip" : "drawer.openSameTabTip";
    if (els.linkWindowLabel) {
      els.linkWindowLabel.setAttribute("data-i18n", labelKey);
      els.linkWindowLabel.textContent = t(labelKey);
    }
    if (els.linkWindow) {
      els.linkWindow.setAttribute("data-i18n-tip", tipKey);
      els.linkWindow.setAttribute("data-tip", t(tipKey));
      tooltipCtrl.refreshIfActive(els.linkWindow);
    }
  }

  function syncWindowOpenUI() {
    if (!appState.desktop) {
      let open = false;
      if (appState.namedTabWindow) {
        try {
          open = !appState.namedTabWindow.closed;
        } catch {
          open = false;
        }
        if (!open) appState.namedTabWindow = null;
      }
      appState.windowOpen = open;
    }

    const closeLabelKey = appState.desktop ? "drawer.closeWindow" : "drawer.closeSameTab";
    const closeTipKey = appState.desktop ? "drawer.closeWindowTip" : "drawer.closeSameTabTip";
    const railLabelKey = appState.desktop ? "rail.windowRunning" : "rail.sameTabRunning";
    const railTipKey = appState.desktop ? "rail.closeWindowTip" : "rail.closeSameTabTip";

    if (els.linkWindowCloseLabel) {
      els.linkWindowCloseLabel.setAttribute("data-i18n", closeLabelKey);
      els.linkWindowCloseLabel.textContent = t(closeLabelKey);
    }
    if (els.linkWindowClose) {
      els.linkWindowClose.setAttribute("data-i18n-tip", closeTipKey);
      els.linkWindowClose.setAttribute("data-i18n-aria", closeTipKey);
      const closeTip = t(closeTipKey);
      els.linkWindowClose.setAttribute("data-tip", closeTip);
      els.linkWindowClose.setAttribute("aria-label", closeTip);
      const showDrawerClose =
        appState.windowOpen && Boolean(safeUrl(appState.openItem && appState.openItem.web_url));
      els.linkWindowClose.classList.toggle("hidden", !showDrawerClose);
      els.linkWindowClose.disabled = appState.windowClosing;
      tooltipCtrl.refreshIfActive(els.linkWindowClose);
    }

    if (els.railCloseWindowLabel) {
      els.railCloseWindowLabel.setAttribute("data-i18n", railLabelKey);
      els.railCloseWindowLabel.textContent = t(railLabelKey);
    }
    if (els.railCloseWindow) {
      els.railCloseWindow.setAttribute("data-i18n-tip", railTipKey);
      els.railCloseWindow.setAttribute("data-i18n-aria", railTipKey);
      const railTip = t(railTipKey);
      els.railCloseWindow.setAttribute("data-tip", railTip);
      els.railCloseWindow.setAttribute("aria-label", railTip);
      els.railCloseWindow.classList.toggle("hidden", !appState.windowOpen);
      els.railCloseWindow.disabled = appState.windowClosing;
      tooltipCtrl.refreshIfActive(els.railCloseWindow);
    }
  }

  /* Sync status */
  function renderSyncStatus(sync) {
    if (!sync) return;
    appState.sync = sync;
    const raw = (sync.state || "connecting").toLowerCase();
    const errorMsg =
      sync.error_code === "stream_disconnected" ? t("sync.streamDisconnected") : sync.error;
    let visual = "connecting";
    let pillLabel = t("sync.connecting");
    let tip = t("sync.connectingTip");
    let clickable = false;

    if (raw === "connected" || raw === "ok" || raw === "live") {
      visual = "connected";
      pillLabel = t("sync.connected");
      const who = sync.me && sync.me.username ? ` @${sync.me.username}` : "";
      const synced = sync.last_sync_at
        ? t("sync.lastSyncSegment", { time: formatClock(sync.last_sync_at) })
        : "";
      tip = t("sync.connectedTip", { who, synced });
    } else if (raw === "demo") {
      visual = "demo";
      pillLabel = t("sync.demo");
      tip = t("sync.demoTip");
    } else if (raw === "unconfigured") {
      visual = "unconfigured";
      pillLabel = t("sync.unconfigured");
      tip = t("sync.unconfiguredTip");
      clickable = true;
    } else if (raw === "reconnecting") {
      visual = "connecting";
      pillLabel = t("sync.connecting");
      tip = errorMsg ? t("sync.reconnectingErrorTip", { error: errorMsg }) : t("sync.reconnectingTip");
    } else if (raw === "auth_error") {
      visual = "error";
      pillLabel = t("sync.authError");
      tip = errorMsg ? t("sync.authErrorDetailTip", { error: errorMsg }) : t("sync.authErrorTip");
      clickable = true;
    } else if (raw === "error" || raw === "disconnected") {
      visual = "error";
      pillLabel = t("sync.offline");
      if (errorMsg && errorMsg.includes("MM_URL")) {
        tip = t("sync.offlineConfigTip");
        clickable = true;
      } else {
        tip = errorMsg ? t("sync.offlineErrorTip", { error: errorMsg }) : t("sync.offlineTip");
      }
    }

    els.syncPill.dataset.status = visual;
    els.syncPill.classList.toggle("clickable", clickable);
    if (clickable) {
      els.syncPill.setAttribute("role", "button");
    } else {
      els.syncPill.removeAttribute("role");
    }
    els.syncText.textContent = pillLabel;
    els.syncPill.setAttribute("data-tip", tip);
    els.syncPill.setAttribute("aria-label", tip);
    tooltipCtrl.refreshIfActive(els.syncPill);
    els.connDemoHint.classList.toggle("hidden", raw !== "demo");
  }

  function syncTopbarBulkButtons() {
    const hasItems = appState.items.length > 0;
    els.clearFyiBtn.classList.toggle("hidden", !(appState.view === "fyi" && hasItems));
    els.clearDoneBtn.classList.toggle("hidden", !(appState.view === "done" && hasItems));
  }

  function renderCounts(counts) {
    appState.counts = counts || {};
    for (const state of STATES) {
      const el = document.querySelector(`[data-count="${state}"]`);
      if (!el) continue;
      const n = Number(appState.counts[state] || 0);
      el.textContent = n > 0 ? String(n) : "";
    }
    syncTopbarBulkButtons();
  }

  /* Inline channel & tag filters */
  function hasActiveFilters() {
    return Boolean(appState.query || appState.channelFilter || appState.tagFilter);
  }

  function syncSearchControls() {
    const active = hasActiveFilters();
    els.searchClear.classList.toggle("hidden", !active);
    els.searchKbd.classList.toggle("hidden", active);
  }

  function renderFilterChips() {
    els.filterChips.textContent = "";
    const hasAny = Boolean(appState.channelFilter || appState.tagFilter);
    els.filterChips.classList.toggle("hidden", !hasAny);

    if (appState.channelFilter) {
      const chip = document.createElement("span");
      chip.className = "filter-chip";
      const label = document.createElement("span");
      label.textContent = appState.channelFilterLabel || appState.channelFilter;
      const del = document.createElement("button");
      del.type = "button";
      del.className = "filter-chip-del";
      del.textContent = "×";
      del.setAttribute("data-tip", t("filter.removeTip"));
      del.setAttribute("aria-label", t("filter.removeTip"));
      del.addEventListener("click", (ev) => {
        ev.stopPropagation();
        tooltipCtrl.hide(true);
        appState.channelFilter = "";
        appState.channelFilterLabel = "";
        renderFilterChips();
        loadItems();
      });
      chip.appendChild(label);
      chip.appendChild(del);
      els.filterChips.appendChild(chip);
    }

    if (appState.tagFilter) {
      const chip = document.createElement("span");
      chip.className = "filter-chip tag-chip";
      const label = document.createElement("span");
      label.textContent = appState.tagFilter;
      const del = document.createElement("button");
      del.type = "button";
      del.className = "filter-chip-del";
      del.textContent = "×";
      del.setAttribute("data-tip", t("filter.removeTip"));
      del.setAttribute("aria-label", t("filter.removeTip"));
      del.addEventListener("click", (ev) => {
        ev.stopPropagation();
        tooltipCtrl.hide(true);
        appState.tagFilter = "";
        renderFilterChips();
        loadItems();
      });
      chip.appendChild(label);
      chip.appendChild(del);
      els.filterChips.appendChild(chip);
    }

    syncSearchControls();
  }

  function toggleChannelFilter(value, label) {
    if (!value) return;
    if (appState.channelFilter.toLowerCase() === value.toLowerCase()) {
      appState.channelFilter = "";
      appState.channelFilterLabel = "";
    } else {
      appState.channelFilter = value;
      appState.channelFilterLabel = label || value;
    }
    renderFilterChips();
    loadItems();
  }

  function toggleTagFilter(tag) {
    if (!tag) return;
    if (appState.tagFilter.toLowerCase() === tag.toLowerCase()) {
      appState.tagFilter = "";
    } else {
      appState.tagFilter = tag;
    }
    renderFilterChips();
    loadItems();
  }

  /* List rendering */
  function itemIndicatorKind(item) {
    if (item.priority === "high") return "high";
    if (item.waiting_overdue) return "overdue";
    if (item.state === "task" && item.needs_reply) return "needs-reply";
    return null;
  }

  function itemPrimaryLabel(item) {
    if (item.title && item.title.trim()) return item.title.trim();
    return item.sender_name || t("item.unknownSender");
  }

  function renderList() {
    els.itemList.textContent = "";
    tooltipCtrl.cleanupDetached();
    const items = appState.items;
    const empty = items.length === 0;
    els.emptyState.textContent = hasActiveFilters() ? t("list.emptySearch") : t("list.empty");
    els.emptyState.classList.toggle("hidden", !empty);
    syncTopbarBulkButtons();

    if (empty) {
      appState.selectedKey = null;
      return;
    }

    if (appState.selectedKey && !items.some((it) => it.unit_key === appState.selectedKey)) {
      appState.selectedKey = null;
    }

    const frag = document.createDocumentFragment();
    for (const item of items) {
      const row = document.createElement("div");
      row.className = "item-row";
      row.dataset.key = item.unit_key;
      row.setAttribute("role", "option");
      const isSelected = item.unit_key === appState.selectedKey;
      if (isSelected) row.classList.add("selected");
      row.setAttribute("aria-selected", String(isSelected));

      const indicatorWrap = document.createElement("div");
      indicatorWrap.className = "row-indicator";
      const indKind = itemIndicatorKind(item);
      if (indKind) {
        const indTip = t(INDICATOR_KEYS[indKind]);
        indicatorWrap.setAttribute("data-tip", indTip);
        indicatorWrap.setAttribute("data-tip-pos", "right");
        const dot = document.createElement("span");
        dot.className = `indicator-dot ${indKind}`;
        dot.setAttribute("aria-label", indTip);
        indicatorWrap.appendChild(dot);
      }

      const main = document.createElement("div");
      main.className = "row-main";

      const top = document.createElement("div");
      top.className = "row-top";

      const title = document.createElement("span");
      title.className = "row-title";
      title.textContent = itemPrimaryLabel(item);
      top.appendChild(title);

      if (item.priority === "high") {
        const vipPill = document.createElement("span");
        vipPill.className = "row-vip-pill";
        vipPill.textContent = item.trigger_kind === "vip" ? t("item.vipBadge") : t("guide.highBadge");
        top.appendChild(vipPill);
      }

      const marker = channelMarker(item);
      if (marker) {
        const chVal = channelFilterValue(item);
        const ch = document.createElement("button");
        ch.type = "button";
        ch.className = "row-channel" + (item.channel_type === "D" ? " is-dm" : "");
        if (appState.channelFilter && chVal.toLowerCase() === appState.channelFilter.toLowerCase()) {
          ch.classList.add("filter-active");
        }
        ch.dataset.filterChannel = chVal;
        ch.textContent = marker;
        ch.setAttribute("data-tip", t("filter.channelTip"));
        ch.addEventListener("click", (ev) => {
          ev.stopPropagation();
          tooltipCtrl.hide(true);
          toggleChannelFilter(chVal, marker);
        });
        top.appendChild(ch);
      }

      if (item.tag) {
        const tag = document.createElement("button");
        tag.type = "button";
        tag.className = "row-tag";
        if (appState.tagFilter && item.tag.toLowerCase() === appState.tagFilter.toLowerCase()) {
          tag.classList.add("filter-active");
        }
        tag.dataset.filterTag = item.tag;
        tag.textContent = item.tag;
        tag.setAttribute("data-tip", t("filter.tagTip"));
        tag.addEventListener("click", (ev) => {
          ev.stopPropagation();
          tooltipCtrl.hide(true);
          toggleTagFilter(item.tag);
        });
        top.appendChild(tag);
      }

      const preview = document.createElement("div");
      preview.className = "row-preview";
      preview.textContent = formatPreviewMentions(item.preview || "");

      main.appendChild(top);
      main.appendChild(preview);

      const right = document.createElement("div");
      right.className = "row-right";

      const actions = document.createElement("div");
      actions.className = "row-actions";

      const actionSpecs = [
        { icon: "open", tip: t(appState.desktop ? "action.openMmWindow" : "action.openMm"), kbd: "o", fn: () => openExternalLink(item) },
        { icon: "task", tip: t("action.toTask"), kbd: "t", fn: () => patchItemState(item.unit_key, { state: "task" }) },
        { icon: "waiting", tip: t("action.toWaiting"), kbd: "w", fn: () => patchItemState(item.unit_key, { state: "waiting" }) },
        { icon: "snooze", tip: t("action.snooze"), kbd: "s", fn: () => snoozeDefault(item.unit_key) },
        { icon: "done", tip: t("action.toDone"), kbd: "e", fn: () => patchItemState(item.unit_key, { state: "done" }) },
      ];

      for (const spec of actionSpecs) {
        if (spec.icon === "open" && !safeUrl(item.web_url)) continue;
        const btn = document.createElement("button");
        btn.type = "button";
        btn.className = "icon-btn";
        btn.setAttribute("data-tip", spec.tip);
        btn.setAttribute("data-tip-kbd", spec.kbd);
        btn.setAttribute("aria-label", spec.tip);
        btn.appendChild(makeSvg(spec.icon));
        btn.addEventListener("click", (ev) => {
          ev.stopPropagation();
          spec.fn();
        });
        actions.appendChild(btn);
      }

      right.appendChild(actions);

      if (item.state === "snoozed" && item.snooze_until) {
        const ageEl = document.createElement("span");
        ageEl.className = "row-age";
        ageEl.textContent = formatSnoozeRemaining(item.snooze_until);
        ageEl.setAttribute(
          "data-tip",
          t("row.snoozeUntilTip", { time: formatExactTime(item.snooze_until) })
        );
        right.appendChild(ageEl);
      } else if (item.due_at && item.state !== "done") {
        const due = formatDueDate(item.due_at);
        const dueEl = document.createElement("span");
        dueEl.className = "row-due" + (due.tone ? ` ${due.tone}` : "");
        dueEl.textContent = due.text;
        dueEl.setAttribute(
          "data-tip",
          t(due.overdue ? "row.dueOverdueTip" : "row.dueTip", { date: due.exactDate })
        );
        right.appendChild(dueEl);
      } else {
        const ageEl = document.createElement("span");
        ageEl.className = "row-age";
        const ts = item.state === "waiting" && item.waiting_since ? item.waiting_since : item.last_activity_at;
        const age = formatRelativeAge(ts);
        ageEl.textContent = age.text;
        if (ts) {
          ageEl.setAttribute("data-tip", t("row.ageTip", { time: formatExactTime(ts) }));
        }
        if (age.tone && item.state !== "done" && item.state !== "fyi") {
          ageEl.classList.add(age.tone);
        }
        right.appendChild(ageEl);
      }

      row.appendChild(indicatorWrap);
      row.appendChild(main);
      row.appendChild(right);

      row.addEventListener("click", () => {
        appState.selectedKey = item.unit_key;
        syncRowSelection();
        openDetail(item.unit_key);
      });

      frag.appendChild(row);
    }

    els.itemList.appendChild(frag);
  }

  function syncRowSelection() {
    const rows = els.itemList.querySelectorAll(".item-row");
    for (const row of rows) {
      const selected = row.dataset.key === appState.selectedKey;
      row.classList.toggle("selected", selected);
      row.setAttribute("aria-selected", String(selected));
      if (selected) {
        row.scrollIntoView({ block: "nearest" });
      }
    }
  }

  function renderAppVersion() {
    if (!els.appVersion) return;
    const { version, buildTime, buildCommit } = appState.buildInfo || {};
    let label = "";
    let tipDetail = "";

    if (buildTime) {
      const d = new Date(buildTime);
      if (!Number.isNaN(d.getTime())) {
        const p2 = (n) => String(n).padStart(2, "0");
        const dateDot = `${d.getFullYear()}.${p2(d.getMonth() + 1)}.${p2(d.getDate())}`;
        const dateDash = `${d.getFullYear()}-${p2(d.getMonth() + 1)}-${p2(d.getDate())}`;
        const hm = `${p2(d.getHours())}:${p2(d.getMinutes())}`;
        label = `v${dateDot}-${hm}`;
        tipDetail = buildCommit && buildCommit !== "dev" ? `${dateDash} ${hm} · ${buildCommit}` : `${dateDash} ${hm}`;
      }
    }

    if (!label && version) {
      label = version;
      tipDetail = version;
    }

    if (!label) {
      els.appVersion.classList.add("hidden");
      return;
    }

    els.appVersion.textContent = label;
    els.appVersion.setAttribute("data-tip", t("footer.versionTip", { detail: tipDetail || label }));
    els.appVersion.classList.remove("hidden");
    tooltipCtrl.refreshIfActive(els.appVersion);
  }

  /* Data loading */
  async function loadHealth() {
    try {
      const data = await api("/api/health");
      const prevDesktop = appState.desktop;
      if (data && typeof data.desktop === "boolean") {
        appState.desktop = Boolean(window.__MM_DESKTOP__ || data.desktop);
      }
      if (data) {
        appState.buildInfo = {
          version: typeof data.version === "string" ? data.version.trim() : "",
          buildTime: typeof data.build_time === "string" ? data.build_time.trim() : "",
          buildCommit: typeof data.build_commit === "string" ? data.build_commit.trim() : "",
        };
        renderAppVersion();
      }
      if (appState.desktop && data && typeof data.window_open === "boolean") {
        appState.windowOpen = data.window_open;
      }
      syncOpenWindowUI();
      syncWindowOpenUI();
      if (appState.desktop !== prevDesktop) {
        if (appState.items.length > 0) renderList();
        if (appState.openItem) renderDrawer(false);
      }
      if (data && data.sync) {
        renderSyncStatus(data.sync);
      }
    } catch {
      // ignore transient boot error
    }
  }

  async function loadItems() {
    const seq = ++appState.loadSeq;
    const params = new URLSearchParams();
    params.set("state", appState.view);
    if (appState.query) params.set("q", appState.query);
    if (appState.channelFilter) params.set("channel", appState.channelFilter);
    if (appState.tagFilter) params.set("tag", appState.tagFilter);
    try {
      const data = await api(`/api/items?${params.toString()}`);
      if (seq !== appState.loadSeq) return;
      appState.items = data.items || [];
      renderCounts(data.counts);
      renderSyncStatus(data.sync);
      renderList();
      if (appState.openKey) {
        await refreshOpenDetail();
      }
    } catch (err) {
      if (seq === appState.loadSeq) showToast(err.message);
    }
  }

  function scheduleRefresh() {
    clearTimeout(appState.refreshTimer);
    appState.refreshTimer = setTimeout(() => {
      loadItems();
      if (Date.now() - appState.lastDirectoryAt > 30000) {
        loadDirectory();
      }
    }, 140);
  }

  /* Direct Reply & Trigger Preview (exact mirror of backend engine.MatchReplyRule) */
  const REPLY_ACTION_RANK = {
    task: 0,
    waiting: 1,
    snooze: 2,
    reply: 3,
    fyi: 4,
    done: 5,
    ignore: 6,
  };

  function stripCodeAndQuotes(text) {
    return String(text || "")
      .replace(/```[\s\S]*?```|~~~[\s\S]*?~~~/g, " ")
      .replace(/`[^`\n]+`/g, " ")
      .replace(/^[ \t\r\f\v]*>.*$/gm, " ");
  }

  function escapeRegex(s) {
    return s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  }

  function isASCIIWordChar(ch) {
    return /[A-Za-z0-9_]/.test(ch);
  }

  function matchesReplyKeyword(cleaned, cleanedLower, kw) {
    if (/^[A-Za-z0-9_.\-]+$/.test(kw)) {
      const re = new RegExp(escapeRegex(kw), "gi");
      let m;
      while ((m = re.exec(cleaned)) !== null) {
        const start = m.index;
        const end = start + m[0].length;
        const leftOk = start === 0 || !isASCIIWordChar(cleaned[start - 1]);
        const rightOk = end >= cleaned.length || !isASCIIWordChar(cleaned[end]);
        if (leftOk && rightOk) return true;
      }
      return false;
    }
    return cleanedLower.includes(kw.toLowerCase());
  }

  function matchReplyRule(text) {
    const cleaned = stripCodeAndQuotes(text);
    if (!cleaned.trim()) return null;
    const rawRules = (appState.settings && appState.settings.emoji_rules) || [];
    if (rawRules.length === 0) return null;

    const ordered = rawRules
      .map((rule, idx) => ({ rule, idx }))
      .sort((a, b) => {
        const ra = REPLY_ACTION_RANK[String(a.rule.action || "").toLowerCase()] ?? 99;
        const rb = REPLY_ACTION_RANK[String(b.rule.action || "").toLowerCase()] ?? 99;
        return ra !== rb ? ra - rb : a.idx - b.idx;
      })
      .map((entry) => entry.rule);

    const cleanedLower = cleaned.toLowerCase();
    for (const rule of ordered) {
      const keywords = Array.isArray(rule.reply_keywords) ? rule.reply_keywords : [];
      for (const kw of keywords) {
        const clean = String(kw || "").trim();
        if (!clean) continue;
        if (matchesReplyKeyword(cleaned, cleanedLower, clean)) {
          return { rule, token: clean };
        }
      }
      const emoji = String(rule.emoji || "").trim().replace(/^:+|:+$/g, "").toLowerCase();
      if (emoji) {
        const shortcode = `:${emoji}:`;
        if (cleanedLower.includes(shortcode)) {
          return { rule, token: shortcode };
        }
        const symbols = EMOJI_UNICODE_MAP[emoji] || [];
        for (const sym of symbols) {
          if (cleaned.includes(sym)) {
            return { rule, token: sym };
          }
        }
      }
    }
    return null;
  }

  function formatRuleActionLabel(rule) {
    if (!rule) return "";
    if (rule.action === "snooze") {
      return t("guide.snoozeHours", { n: rule.snooze_hours || 4 });
    }
    return t(`emojiAction.${rule.action}`);
  }

  function updateReplyComposerUI() {
    const val = els.drawerReply.value;
    const hasText = val.trim().length > 0;
    els.drawerReplySend.disabled = !hasText || appState.replySending || !appState.openKey;
    const sendLabel = els.drawerReplySend.querySelector("span");
    if (sendLabel) {
      sendLabel.textContent = appState.replySending ? t("drawer.replySending") : t("drawer.replySend");
    }
    const matched = matchReplyRule(val);
    if (!matched) {
      els.replyRulePreview.classList.add("hidden");
      els.replyRulePreview.textContent = "";
      return;
    }
    const actionLabel = formatRuleActionLabel(matched.rule);
    els.replyRulePreview.textContent = `⚡ ${t("drawer.rulePreview", { token: matched.token, action: actionLabel })}`;
    els.replyRulePreview.classList.remove("hidden");
  }

  async function sendDirectReply() {
    const unitKey = appState.openKey;
    if (!unitKey || appState.replySending) return;
    const message = els.drawerReply.value.trim();
    if (!message) return;

    appState.replySending = true;
    els.drawerReply.disabled = true;
    updateReplyComposerUI();
    try {
      const res = await api(`/api/items/${encodeURIComponent(unitKey)}/reply`, {
        method: "POST",
        body: JSON.stringify({ message }),
      });
      appState.replyDrafts.delete(unitKey);
      const stillOpen = appState.openKey === unitKey;
      if (stillOpen) {
        els.drawerReply.value = "";
      }
      if (res.counts) renderCounts(res.counts);
      if (res.matched_action && EMOJI_ACTIONS.includes(res.matched_action)) {
        const actionLabel = t(`emojiAction.${res.matched_action}`);
        showToast(t("toast.replySentRule", { action: actionLabel }));
      } else {
        showToast(t("toast.replySent"));
      }
      if (res.item) {
        if (stillOpen) {
          appState.openItem = res.item;
        }
        if (res.item.state !== appState.view) {
          appState.items = appState.items.filter((it) => it.unit_key !== unitKey);
          if (appState.selectedKey === unitKey) appState.selectedKey = null;
        } else {
          appState.items = appState.items.map((it) => (it.unit_key === unitKey ? res.item : it));
        }
        renderList();
      }
      if (stillOpen) {
        await refreshOpenDetail(false, { scrollToBottom: true });
      }
    } catch (err) {
      if (err && (err.code === "outcome_unknown" || err.status === 504)) {
        showToast(t("toast.replyOutcomeUnknown"), { tone: "warning", duration: 6500 });
      } else if (err && (err.code === "permission_denied" || err.status === 403)) {
        showToast(t("toast.replyPermissionDenied"), { duration: 4000 });
      } else if (err && (err.code === "rate_limited" || err.status === 429)) {
        showToast(formatRateLimitToast(err), { duration: 4000 });
      } else {
        showToast(err.message);
      }
    } finally {
      appState.replySending = false;
      els.drawerReply.disabled = false;
      updateReplyComposerUI();
      if (appState.openKey === unitKey) els.drawerReply.focus();
    }
  }

  function renderDueBar(item) {
    const todayYMD = formatExactDate(computePresetDueDate("today"));
    const tomorrowYMD = formatExactDate(computePresetDueDate("tomorrow"));
    const weekYMD = formatExactDate(computePresetDueDate("week"));
    const presetMap = { today: todayYMD, tomorrow: tomorrowYMD, week: weekYMD };

    const itemYMD = item && item.due_at ? formatExactDate(item.due_at) : "";
    const dueInfo = item && item.due_at ? formatDueDate(item.due_at) : null;

    let matchedPreset = false;
    for (const btn of els.dueButtons) {
      const kind = btn.dataset.due;
      const isActive = Boolean(itemYMD && presetMap[kind] === itemYMD);
      if (isActive) matchedPreset = true;
      btn.classList.toggle("active", isActive);
      btn.classList.toggle("today", isActive && kind === "today");
      btn.classList.toggle("overdue", false);
    }

    if (itemYMD && !matchedPreset) {
      els.dueCustomBtn.textContent = dueInfo ? dueInfo.text : itemYMD;
      els.dueCustomBtn.classList.add("active");
      els.dueCustomBtn.classList.toggle("overdue", Boolean(dueInfo && dueInfo.overdue));
      els.dueCustomBtn.classList.remove("today");
      els.dueCustomBtn.setAttribute("data-tip", itemYMD);
    } else {
      els.dueCustomBtn.textContent = t("due.custom");
      els.dueCustomBtn.classList.remove("active", "overdue", "today");
      els.dueCustomBtn.removeAttribute("data-tip");
    }

    els.dueDateInput.value = itemYMD;
    els.dueDateInput.classList.remove("fallback-open");
    els.dueClearBtn.classList.toggle("hidden", !itemYMD);
  }

  /* Detail Drawer */
  function normalizeEmojiShortcode(raw) {
    return String(raw || "")
      .trim()
      .replace(/^:+|:+$/g, "")
      .toLowerCase();
  }

  function emojiDisplay(name) {
    const norm = normalizeEmojiShortcode(name);
    const glyph = EMOJI_GLYPH_MAP[norm] || "";
    return {
      norm,
      glyph,
      text: glyph || `:${norm}:`,
      isShortcode: !glyph,
    };
  }

  function isSafeRasterImage(file) {
    if (!file || !file.id) return false;
    const mime = String(file.mime_type || "")
      .split(";")[0]
      .trim()
      .toLowerCase();
    return SAFE_RASTER_IMAGE_MIMES.has(mime);
  }

  function formatFileSize(bytes) {
    const n = Number(bytes);
    if (!Number.isFinite(n) || n <= 0) return "";
    if (n < 1024) return `${Math.round(n)} B`;
    if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
    return `${(n / (1024 * 1024)).toFixed(1)} MB`;
  }

  function fileExtBadgeText(file) {
    let ext = String((file && file.extension) || "").trim().replace(/^\.+/, "");
    if (!ext && file && file.name) {
      const idx = file.name.lastIndexOf(".");
      if (idx > 0 && idx < file.name.length - 1) {
        ext = file.name.slice(idx + 1).trim();
      }
    }
    ext = ext.replace(/[^A-Za-z0-9]/g, "").toUpperCase();
    if (!ext) return "FILE";
    return ext.slice(0, 4);
  }

  function mergeContextMessages(existing, fresh) {
    const contextMsgs = existing.filter((m) => Boolean(m && m.is_context));
    if (contextMsgs.length === 0) return fresh;
    const freshById = new Map();
    for (const m of fresh) {
      if (m && m.post_id) freshById.set(m.post_id, m);
    }
    const merged = [];
    const seen = new Set();
    for (const m of contextMsgs) {
      if (m.post_id && freshById.has(m.post_id)) continue;
      if (m.post_id) seen.add(m.post_id);
      merged.push(m);
    }
    for (const m of fresh) {
      if (m.post_id && seen.has(m.post_id)) continue;
      if (m.post_id) seen.add(m.post_id);
      merged.push(m);
    }
    merged.sort((a, b) => {
      const ta = Number(a.create_at || 0);
      const tb = Number(b.create_at || 0);
      if (ta !== tb) return ta - tb;
      return String(a.post_id || "").localeCompare(String(b.post_id || ""));
    });
    return merged;
  }

  function openLightbox(file) {
    if (!file || !file.id) return;
    closeReactionPopover();
    tooltipCtrl.hide(true);
    const idEnc = encodeURIComponent(file.id);
    const name = file.name || file.id;
    els.lightboxName.textContent = name;
    const infoParts = [];
    if (Number(file.width) > 0 && Number(file.height) > 0) {
      infoParts.push(`${file.width}×${file.height}`);
    }
    const sz = formatFileSize(file.size);
    if (sz) infoParts.push(sz);
    els.lightboxInfo.textContent = infoParts.join(" · ");
    els.lightboxDownload.href = `/api/files/${idEnc}?download=1`;
    els.lightboxDownload.setAttribute("download", name);
    els.lightboxImg.alt = name;
    els.lightboxImg.src = `/api/files/${idEnc}`;
    els.lightboxModal.classList.remove("hidden");
    els.lightboxClose.focus();
  }

  function closeLightbox() {
    if (els.lightboxModal.classList.contains("hidden")) return;
    els.lightboxModal.classList.add("hidden");
    els.lightboxImg.removeAttribute("src");
    tooltipCtrl.hide(true);
  }

  function closeReactionPopover() {
    if (appState.rxPopoverAnchor) {
      appState.rxPopoverAnchor.classList.remove("active");
      appState.rxPopoverAnchor.setAttribute("aria-expanded", "false");
    }
    appState.rxPopoverPostId = null;
    appState.rxPopoverAnchor = null;
    els.rxPopover.classList.add("hidden");
    els.rxCustomInput.value = "";
  }

  function positionReactionPopover(anchor) {
    if (!anchor || !anchor.isConnected) {
      closeReactionPopover();
      return;
    }
    const rect = anchor.getBoundingClientRect();
    els.rxPopover.style.left = "0px";
    els.rxPopover.style.top = "0px";
    els.rxPopover.classList.remove("hidden");

    const popRect = els.rxPopover.getBoundingClientRect();
    const vw = window.innerWidth;
    const vh = window.innerHeight;
    const pad = 10;
    const gap = 6;

    let x = rect.left;
    if (x + popRect.width + pad > vw) {
      x = rect.right - popRect.width;
    }
    x = Math.max(pad, Math.min(x, vw - popRect.width - pad));

    let y = rect.bottom + gap;
    if (y + popRect.height + pad > vh) {
      y = rect.top - popRect.height - gap;
    }
    y = Math.max(pad, Math.min(y, vh - popRect.height - pad));

    els.rxPopover.style.left = `${Math.round(x)}px`;
    els.rxPopover.style.top = `${Math.round(y)}px`;
  }

  function getMessageReactionsByPostId(postId) {
    const found = appState.openMessages.find((m) => m && m.post_id === postId);
    return Array.isArray(found && found.reactions) ? found.reactions : [];
  }

  function openReactionPopover(postId, anchor) {
    if (!postId || !anchor) return;
    if (appState.rxPopoverPostId === postId && !els.rxPopover.classList.contains("hidden")) {
      closeReactionPopover();
      return;
    }
    closeReactionPopover();
    tooltipCtrl.hide(true);
    appState.rxPopoverPostId = postId;
    appState.rxPopoverAnchor = anchor;
    anchor.classList.add("active");
    anchor.setAttribute("aria-expanded", "true");

    const existing = getMessageReactionsByPostId(postId);
    const mineSet = new Set(
      existing.filter((r) => Boolean(r && r.me)).map((r) => normalizeEmojiShortcode(r.emoji_name))
    );

    const candidates = [];
    const seen = new Set();
    const rules = (appState.settings && appState.settings.emoji_rules) || [];
    for (const rule of rules) {
      const norm = normalizeEmojiShortcode(rule && rule.emoji);
      if (!norm || seen.has(norm)) continue;
      seen.add(norm);
      candidates.push({ emoji: norm, rule });
    }
    for (const core of CORE_QUICK_EMOJIS) {
      const norm = normalizeEmojiShortcode(core);
      if (!norm || seen.has(norm)) continue;
      seen.add(norm);
      candidates.push({ emoji: norm, rule: null });
    }

    els.rxQuickRow.textContent = "";
    const frag = document.createDocumentFragment();
    for (const cand of candidates) {
      const disp = emojiDisplay(cand.emoji);
      const isMine = mineSet.has(cand.emoji);
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className =
        "rx-quick-btn" + (isMine ? " mine" : "") + (disp.isShortcode ? " is-shortcode" : "");
      btn.textContent = disp.text;
      if (cand.rule) {
        const bolt = document.createElement("span");
        bolt.className = "rx-rule-bolt";
        bolt.setAttribute("aria-hidden", "true");
        bolt.textContent = "⚡";
        btn.appendChild(bolt);
        btn.setAttribute("data-tip", `:${cand.emoji}: · ⚡ ${formatRuleActionLabel(cand.rule)}`);
      } else {
        btn.setAttribute(
          "data-tip",
          `:${cand.emoji}: · ${isMine ? t("reaction.removeTip") : t("reaction.addTip")}`
        );
      }
      btn.setAttribute("aria-label", `:${cand.emoji}:`);
      btn.addEventListener("click", (ev) => {
        ev.stopPropagation();
        closeReactionPopover();
        toggleMessageReaction(postId, cand.emoji, !isMine);
      });
      frag.appendChild(btn);
    }
    els.rxQuickRow.appendChild(frag);
    els.rxCustomInput.value = "";
    positionReactionPopover(anchor);
    els.rxCustomInput.focus({ preventScroll: true });
  }

  function applyLocalReactionDelta(reactions, emoji, add) {
    const list = Array.isArray(reactions) ? reactions.map((r) => ({ ...r })) : [];
    const idx = list.findIndex((r) => normalizeEmojiShortcode(r.emoji_name) === emoji);
    if (add) {
      if (idx >= 0) {
        if (!list[idx].me) {
          list[idx].count = Number(list[idx].count || 0) + 1;
          list[idx].me = true;
        }
      } else {
        list.push({ emoji_name: emoji, count: 1, me: true });
      }
    } else if (idx >= 0 && list[idx].me) {
      const nextCount = Number(list[idx].count || 1) - 1;
      if (nextCount <= 0) {
        list.splice(idx, 1);
      } else {
        list[idx].count = nextCount;
        list[idx].me = false;
      }
    }
    return list;
  }

  async function toggleMessageReaction(postId, rawEmoji, add) {
    const unitKey = appState.openKey;
    if (!unitKey || !postId) return;
    const emoji = normalizeEmojiShortcode(rawEmoji);
    if (!VALID_EMOJI_NAME_RE.test(emoji)) {
      showToast(t("reaction.invalidEmoji"));
      return;
    }
    const lockKey = `${postId}:${emoji}`;
    if (appState.pendingReactions.has(lockKey)) return;
    appState.pendingReactions.add(lockKey);

    try {
      const res = await api(`/api/items/${encodeURIComponent(unitKey)}/reactions`, {
        method: "POST",
        body: JSON.stringify({
          post_id: postId,
          emoji,
          action: add ? "add" : "remove",
        }),
      });
      if (appState.openKey !== unitKey) return;

      const updatedPostId = (res && res.post_id) || postId;
      const resEmoji = normalizeEmojiShortcode((res && res.emoji_name) || emoji);
      const serverReactions =
        res && res.reactions_known !== false && Array.isArray(res.reactions) ? res.reactions : null;
      appState.openMessages = appState.openMessages.map((m) => {
        if (!m || m.post_id !== updatedPostId) return m;
        if (!serverReactions) {
          return { ...m, reactions: applyLocalReactionDelta(m.reactions, resEmoji, add) };
        }
        return { ...m, reactions: serverReactions };
      });
      if (res && res.counts) renderCounts(res.counts);
      if (res && res.item) {
        appState.openItem = res.item;
        if (res.item.state !== appState.view) {
          appState.items = appState.items.filter((it) => it.unit_key !== unitKey);
          if (appState.selectedKey === unitKey) appState.selectedKey = null;
        } else {
          appState.items = appState.items.map((it) => (it.unit_key === unitKey ? res.item : it));
        }
        renderList();
        renderDrawer(false);
      } else {
        renderDrawerMessages();
      }

      if (res && res.matched_action && EMOJI_ACTIONS.includes(res.matched_action)) {
        const disp = emojiDisplay(res.emoji_name || emoji);
        const stateToastKey = STATE_TOAST_KEYS[res.matched_action];
        const actionText = stateToastKey
          ? t(stateToastKey)
          : t(`emojiAction.${res.matched_action}`);
        showToast(t("toast.reactionRule", { emoji: disp.text, action: actionText }));
      }
    } catch (err) {
      if (err && (err.code === "outcome_unknown" || err.status === 504)) {
        showToast(t("toast.reactionOutcomeUnknown"), { tone: "warning", duration: 6000 });
      } else if (err && (err.code === "permission_denied" || err.status === 403)) {
        showToast(t("toast.reactionPermissionDenied"), { duration: 4000 });
      } else if (err && (err.code === "rate_limited" || err.status === 429)) {
        showToast(formatRateLimitToast(err), { duration: 4000 });
      } else {
        showToast(err.message);
      }
    } finally {
      appState.pendingReactions.delete(lockKey);
    }
  }

  function buildFileCard(file) {
    const idEnc = encodeURIComponent(file.id);
    const name = file.name || file.id;
    const card = document.createElement("div");
    card.className = "att-file-card";

    const badge = document.createElement("span");
    badge.className = "att-ext-badge";
    badge.textContent = fileExtBadgeText(file);

    const info = document.createElement("div");
    info.className = "att-file-info";

    const nameEl = document.createElement("span");
    nameEl.className = "att-file-name";
    nameEl.textContent = name;
    nameEl.setAttribute("data-tip", name);
    info.appendChild(nameEl);

    const metaParts = [];
    const sz = formatFileSize(file.size);
    if (sz) metaParts.push(sz);
    if (Number(file.width) > 0 && Number(file.height) > 0) {
      metaParts.push(`${file.width}×${file.height}`);
    }
    if (metaParts.length > 0) {
      const metaEl = document.createElement("span");
      metaEl.className = "att-file-meta";
      metaEl.textContent = metaParts.join(" · ");
      info.appendChild(metaEl);
    }

    const dl = document.createElement("a");
    dl.className = "att-download-btn";
    dl.href = `/api/files/${idEnc}?download=1`;
    dl.setAttribute("download", name);
    dl.setAttribute("data-tip", t("attachment.downloadTip"));
    dl.setAttribute("aria-label", t("attachment.downloadTip"));
    dl.appendChild(makeSvg("download"));

    card.appendChild(badge);
    card.appendChild(info);
    card.appendChild(dl);
    return card;
  }

  function buildMessageAttachments(files) {
    const wrap = document.createElement("div");
    wrap.className = "msg-attachments";

    for (const file of files) {
      if (!file || !file.id) continue;
      if (isSafeRasterImage(file)) {
        const idEnc = encodeURIComponent(file.id);
        const name = file.name || file.id;
        const card = document.createElement("button");
        card.type = "button";
        card.className = "att-image-card";
        card.setAttribute("data-tip", t("attachment.previewTip"));

        const img = document.createElement("img");
        img.className = "att-thumb";
        img.loading = "lazy";
        img.src = `/api/files/${idEnc}/thumbnail`;
        img.alt = name;
        img.addEventListener("load", () => {
          if (!img.isConnected) return;
          if (appState.pinToBottom) snapDrawerToBottom();
          updateJumpLatestButton();
        });
        img.addEventListener("error", () => {
          if (card.isConnected) {
            card.replaceWith(buildFileCard(file));
            if (appState.pinToBottom) snapDrawerToBottom();
            updateJumpLatestButton();
          }
        });

        const caption = document.createElement("span");
        caption.className = "att-image-caption";
        const capName = document.createElement("span");
        capName.className = "att-image-caption-name";
        capName.textContent = name;
        caption.appendChild(capName);
        const sz = formatFileSize(file.size);
        if (sz) {
          const capSize = document.createElement("span");
          capSize.className = "att-image-caption-size";
          capSize.textContent = sz;
          caption.appendChild(capSize);
        }

        card.appendChild(img);
        card.appendChild(caption);
        card.addEventListener("click", () => openLightbox(file));
        wrap.appendChild(card);
      } else {
        wrap.appendChild(buildFileCard(file));
      }
    }
    return wrap;
  }

  function buildMessageReactions(msg) {
    const bar = document.createElement("div");
    const reactions = Array.isArray(msg.reactions) ? msg.reactions : [];
    bar.className = "msg-reactions" + (reactions.length === 0 ? " is-empty" : "");

    for (const rx of reactions) {
      if (!rx || !rx.emoji_name || Number(rx.count) <= 0) continue;
      const disp = emojiDisplay(rx.emoji_name);
      const isMine = Boolean(rx.me);
      const pill = document.createElement("button");
      pill.type = "button";
      pill.className = "rx-pill" + (isMine ? " mine" : "");
      pill.setAttribute("aria-pressed", String(isMine));
      pill.setAttribute(
        "data-tip",
        `:${disp.norm}: · ${isMine ? t("reaction.removeTip") : t("reaction.addTip")}`
      );

      const emojiSpan = document.createElement("span");
      emojiSpan.className = "rx-emoji" + (disp.isShortcode ? " is-shortcode" : "");
      emojiSpan.textContent = disp.text;

      const countSpan = document.createElement("span");
      countSpan.className = "rx-count";
      countSpan.textContent = String(rx.count);

      pill.appendChild(emojiSpan);
      pill.appendChild(countSpan);
      pill.addEventListener("click", (ev) => {
        ev.stopPropagation();
        closeReactionPopover();
        toggleMessageReaction(msg.post_id, disp.norm, !isMine);
      });
      bar.appendChild(pill);
    }

    const addBtn = document.createElement("button");
    addBtn.type = "button";
    addBtn.className = "rx-add-btn";
    addBtn.textContent = "+";
    addBtn.setAttribute("data-tip", t("reaction.addBtnTip"));
    addBtn.setAttribute("aria-label", t("reaction.addBtnTip"));
    addBtn.setAttribute("aria-expanded", "false");
    addBtn.addEventListener("click", (ev) => {
      ev.stopPropagation();
      openReactionPopover(msg.post_id, addBtn);
    });
    bar.appendChild(addBtn);

    return bar;
  }

  function makeContextDivider(label) {
    const div = document.createElement("div");
    div.className = "msg-context-divider";
    div.textContent = label;
    return div;
  }

  async function openDetail(unitKey) {
    const switching = appState.openKey !== unitKey;
    if (switching && appState.openKey) {
      const prevDraft = els.drawerReply.value;
      if (prevDraft) appState.replyDrafts.set(appState.openKey, prevDraft);
      else appState.replyDrafts.delete(appState.openKey);
    }
    appState.openKey = unitKey;
    if (switching) {
      closeReactionPopover();
      closeLightbox();
      appState.noteExpanded = false;
      appState.threadLoadSeq += 1;
      appState.threadLoading = false;
      appState.threadLoadingMode = "";
      appState.openContextMode = "";
      appState.openFocalPostId = "";
      els.drawerReply.value = appState.replyDrafts.get(unitKey) || "";
      updateReplyComposerUI();
      updateLoadThreadUI();
    }
    els.snoozeBar.classList.add("hidden");
    els.drawer.classList.remove("hidden");
    await refreshOpenDetail(true, { scrollToBottom: true });
  }

  async function refreshOpenDetail(forceFields = false, msgOpts = {}) {
    const targetKey = appState.openKey;
    if (!targetKey) return;
    const seq = ++appState.detailSeq;
    try {
      const data = await api(`/api/items/${encodeURIComponent(targetKey)}`);
      if (seq !== appState.detailSeq || appState.openKey !== targetKey) return;
      appState.openItem = data.item;
      const freshMsgs = data.messages || [];
      if (appState.openContextMode === "channel" && appState.openMessages.some((m) => m && m.is_context)) {
        appState.openMessages = mergeContextMessages(appState.openMessages, freshMsgs);
      } else {
        appState.openMessages = freshMsgs;
      }
      renderDrawer(forceFields, msgOpts);
    } catch {
      if (seq === appState.detailSeq && appState.openKey === targetKey) {
        closeDetail();
      }
    }
  }

  function closeDetail() {
    closeReactionPopover();
    closeLightbox();
    if (appState.openKey) {
      const draft = els.drawerReply.value;
      if (draft) appState.replyDrafts.set(appState.openKey, draft);
      else appState.replyDrafts.delete(appState.openKey);
    }
    appState.detailSeq += 1;
    appState.threadLoadSeq += 1;
    appState.threadLoading = false;
    appState.threadLoadingMode = "";
    appState.openKey = null;
    appState.openItem = null;
    appState.openMessages = [];
    appState.openContextMode = "";
    appState.openFocalPostId = "";
    appState.pinToBottom = false;
    appState.lastDrawerScrollTop = 0;
    appState.noteExpanded = false;
    els.snoozeBar.classList.add("hidden");
    els.drawer.classList.add("hidden");
    syncWindowOpenUI();
    updateJumpLatestButton();
    updateReplyComposerUI();
    updateLoadThreadUI();
    tooltipCtrl.hide(true);
  }

  function snapDrawerToBottom() {
    if (!els.drawerMessages) return;
    els.drawerMessages.scrollTop = els.drawerMessages.scrollHeight;
    appState.lastDrawerScrollTop = els.drawerMessages.scrollTop;
  }

  function updateJumpLatestButton() {
    if (!els.drawerJumpLatest || !els.drawerMessages) return;
    if (!appState.openKey || els.drawer.classList.contains("hidden")) {
      els.drawerJumpLatest.classList.add("hidden");
      return;
    }
    const remaining =
      els.drawerMessages.scrollHeight -
      els.drawerMessages.scrollTop -
      els.drawerMessages.clientHeight;
    els.drawerJumpLatest.classList.toggle("hidden", remaining <= 48);
  }

  function updateLoadThreadUI() {
    const item = appState.openItem;
    const isStandalone = Boolean(item && !item.root_id);
    const loadingAuto = appState.threadLoading && appState.threadLoadingMode !== "channel";
    const loadingAround = appState.threadLoading && appState.threadLoadingMode === "channel";

    if (els.drawerLoadThread) {
      els.drawerLoadThread.disabled = appState.threadLoading || !appState.openKey;
      els.drawerLoadThread.classList.toggle("loading", loadingAuto);
      const label = els.drawerLoadThread.querySelector("span");
      if (label) {
        label.textContent = loadingAuto
          ? t("drawer.loadingThread")
          : isStandalone
            ? t("drawer.loadContext")
            : t("drawer.loadThread");
      }
      els.drawerLoadThread.setAttribute(
        "data-tip",
        isStandalone ? t("drawer.loadContextTip") : t("drawer.loadThreadTip")
      );
    }

    if (els.drawerLoadAround) {
      const showAround = Boolean(item && (item.channel_type === "O" || item.channel_type === "P"));
      els.drawerLoadAround.classList.toggle("hidden", !showAround);
      els.drawerLoadAround.disabled = appState.threadLoading || !appState.openKey;
      els.drawerLoadAround.classList.toggle("loading", loadingAround);
      els.drawerLoadAround.classList.toggle("active", appState.openContextMode === "channel");
      const aroundLabel = els.drawerLoadAround.querySelector("span");
      if (aroundLabel) {
        aroundLabel.textContent = loadingAround ? t("drawer.loadingThread") : t("drawer.loadAround");
      }
    }
  }

  function renderDrawerMessages(opts = {}) {
    const item = appState.openItem;
    const prevScrollTop = els.drawerMessages.scrollTop;
    closeReactionPopover();
    els.drawerMessages.textContent = "";
    if (!item) {
      appState.pinToBottom = false;
      appState.lastDrawerScrollTop = 0;
      updateJumpLatestButton();
      return;
    }

    const msgs =
      appState.openMessages.length > 0
        ? appState.openMessages
        : item.preview
          ? [
              {
                post_id: item.latest_post_id || item.root_id || "",
                sender_name: item.sender_name,
                text: item.preview,
                create_at: item.last_activity_at,
                is_me: false,
              },
            ]
          : [];

    const hasContext = msgs.some((m) => Boolean(m && m.is_context));
    const focalId = appState.openFocalPostId || item.latest_post_id || item.root_id || "";
    const mdOpts = {
      onOpenLink: appState.desktop ? (href) => openUrl(href) : null,
      resolveMention: resolveMentionName,
      copyLabel: t("markdown.copy"),
      copiedLabel: t("markdown.copied"),
      copyTip: t("markdown.copyTip"),
      extImageTip: t("markdown.extImageTip"),
      formatLookalikeTip: (host) => t("markdown.lookalikeTip", { host }),
    };

    const frag = document.createDocumentFragment();
    let prevIsContext = null;

    for (let i = 0; i < msgs.length; i += 1) {
      const msg = msgs[i];
      const isCtx = Boolean(msg.is_context);

      if (hasContext) {
        if (i === 0 && isCtx) {
          frag.appendChild(makeContextDivider(t("drawer.contextBeforeDivider")));
        } else if (prevIsContext === true && !isCtx) {
          frag.appendChild(makeContextDivider(t("drawer.contextFocalDivider")));
        } else if (prevIsContext === false && isCtx) {
          frag.appendChild(makeContextDivider(t("drawer.contextAfterDivider")));
        }
      }
      prevIsContext = isCtx;

      const isFocal = Boolean(hasContext && !isCtx && msg.post_id && focalId && msg.post_id === focalId);
      const wrap = document.createElement("div");
      wrap.className =
        "msg-item" +
        (msg.is_me ? " mine" : "") +
        (isCtx ? " is-context" : "") +
        (isFocal ? " is-focal" : "");
      if (msg.post_id) wrap.dataset.postId = msg.post_id;

      const head = document.createElement("div");
      head.className = "msg-head";
      if (!msg.is_me && msg.sender_name) {
        const sender = document.createElement("span");
        sender.className = "msg-sender";
        sender.textContent = msg.sender_name;
        head.appendChild(sender);
      }
      if (msg.create_at) {
        const ts = document.createElement("span");
        ts.textContent = formatClock(msg.create_at);
        ts.setAttribute("data-tip", formatExactTime(msg.create_at));
        head.appendChild(ts);
      }

      const body = document.createElement("div");
      const hasText = Boolean(msg.text && msg.text.trim());
      const hasFiles = Array.isArray(msg.files) && msg.files.length > 0;
      body.className = "msg-body" + (!hasText && hasFiles ? " attachments-only" : "");

      if (hasText) {
        if (window.MMMarkdown && typeof window.MMMarkdown.render === "function") {
          const mdWrap = document.createElement("div");
          mdWrap.className = "msg-md";
          mdWrap.appendChild(window.MMMarkdown.render(msg.text, mdOpts));
          body.appendChild(mdWrap);
        } else {
          body.textContent = msg.text;
        }
      }

      if (hasFiles) {
        body.appendChild(buildMessageAttachments(msg.files));
      }

      wrap.appendChild(head);
      wrap.appendChild(body);
      if (msg.post_id) {
        wrap.appendChild(buildMessageReactions(msg));
      }
      frag.appendChild(wrap);
    }

    els.drawerMessages.appendChild(frag);

    if (opts && opts.scrollToBottom) {
      appState.pinToBottom = true;
      snapDrawerToBottom();
      requestAnimationFrame(() => {
        if (appState.pinToBottom) {
          snapDrawerToBottom();
          updateJumpLatestButton();
        }
      });
    } else if (opts && opts.scrollToFocal) {
      appState.pinToBottom = false;
      const focalEl =
        els.drawerMessages.querySelector(".msg-item.is-focal") ||
        els.drawerMessages.querySelector(".msg-item:not(.is-context)");
      if (focalEl && typeof focalEl.scrollIntoView === "function") {
        focalEl.scrollIntoView({ block: "center", behavior: "smooth" });
      }
      appState.lastDrawerScrollTop = els.drawerMessages.scrollTop;
    } else if (appState.pinToBottom) {
      snapDrawerToBottom();
    } else {
      els.drawerMessages.scrollTop = prevScrollTop;
      appState.lastDrawerScrollTop = els.drawerMessages.scrollTop;
    }
    updateJumpLatestButton();
  }

  async function loadFullThread(mode = "auto") {
    const targetKey = appState.openKey;
    if (!targetKey || appState.threadLoading) return;
    const seq = ++appState.threadLoadSeq;
    appState.threadLoading = true;
    appState.threadLoadingMode = mode;
    updateLoadThreadUI();
    try {
      const res = await api(`/api/items/${encodeURIComponent(targetKey)}/load-thread`, {
        method: "POST",
        body: JSON.stringify({ mode }),
      });
      if (seq !== appState.threadLoadSeq || appState.openKey !== targetKey) return;
      const msgs = Array.isArray(res && res.messages) ? res.messages : [];
      appState.openMessages = msgs;
      appState.openContextMode = (res && res.mode) || "";
      appState.openFocalPostId = (res && res.focal_post_id) || "";
      renderDrawerMessages({ scrollToFocal: appState.openContextMode === "channel" });
      const count = Number.isFinite(Number(res && res.count)) ? Number(res.count) : msgs.length;
      showToast(
        t(appState.openContextMode === "channel" ? "toast.contextLoaded" : "toast.threadLoaded", {
          n: count,
        })
      );
    } catch (err) {
      if (seq !== appState.threadLoadSeq || appState.openKey !== targetKey) return;
      if (err && (err.code === "permission_denied" || err.status === 403)) {
        showToast(t("toast.threadPermissionDenied"), { duration: 4000 });
      } else if (err && (err.code === "rate_limited" || err.status === 429)) {
        showToast(formatRateLimitToast(err), { duration: 4000 });
      } else {
        showToast(err.message);
      }
    } finally {
      if (seq === appState.threadLoadSeq) {
        appState.threadLoading = false;
        appState.threadLoadingMode = "";
        updateLoadThreadUI();
      }
    }
  }

  function renderDrawer(forceFields, msgOpts = {}) {
    const item = appState.openItem;
    if (!item) return;

    els.drawerChannel.textContent = channelMarker(item);
    els.drawerTime.textContent = formatClock(item.last_activity_at);
    if (item.last_activity_at) {
      els.drawerTime.setAttribute("data-tip", formatExactTime(item.last_activity_at));
    } else {
      els.drawerTime.removeAttribute("data-tip");
    }

    els.drawerTitle.textContent = item.title || item.sender_name || "";
    if (forceFields || document.activeElement !== els.drawerTag) {
      els.drawerTag.value = item.tag || "";
    }
    if (forceFields || document.activeElement !== els.drawerNote) {
      els.drawerNote.value = item.note || "";
    }

    const isHigh = item.priority === "high";
    els.drawerPriority.classList.toggle("active", isHigh);
    els.drawerPriority.setAttribute("aria-pressed", String(isHigh));

    const hasNote = Boolean(item.note && item.note.trim());
    els.drawerNoteToggle.classList.toggle("has-note", hasNote);
    els.drawerNoteToggle.classList.toggle("active", appState.noteExpanded);
    els.drawerNoteToggle.setAttribute("aria-expanded", String(appState.noteExpanded));
    els.drawerNote.classList.toggle("hidden", !appState.noteExpanded);

    syncOpenWindowUI();
    const webHref = safeUrl(item.web_url);
    if (webHref) {
      els.linkWeb.href = webHref;
      els.linkWeb.classList.remove("hidden");
      els.linkWindow.classList.remove("hidden");
    } else {
      els.linkWeb.removeAttribute("href");
      els.linkWeb.classList.add("hidden");
      els.linkWindow.classList.add("hidden");
    }
    syncWindowOpenUI();

    for (const btn of els.drawerActions) {
      const action = btn.dataset.action;
      const isActive = action === item.state || (action === "snooze-menu" && item.state === "snoozed");
      btn.classList.toggle("active", isActive);
    }

    renderDueBar(item);
    updateReplyComposerUI();
    updateLoadThreadUI();
    renderDrawerMessages(msgOpts);
  }

  /* Item mutations */
  async function patchItemState(unitKey, payload, keepDrawerIfMoved = false) {
    try {
      const prevIdx = appState.items.findIndex((it) => it.unit_key === unitKey);
      const prevItem =
        (prevIdx >= 0 ? appState.items[prevIdx] : null) ||
        (appState.openItem && appState.openItem.unit_key === unitKey ? appState.openItem : null);
      const isStateTransition = Boolean(payload.state || payload.snooze_hours);
      const undoSnapshot = isStateTransition ? captureUndoSnapshot(prevItem) : null;

      const data = await api(`/api/items/${encodeURIComponent(unitKey)}`, {
        method: "PATCH",
        body: JSON.stringify(payload),
      });
      if (data.counts) renderCounts(data.counts);

      const movedOut = Boolean(payload.state && payload.state !== appState.view);
      const snoozedOut = Boolean(payload.snooze_hours && appState.view !== "snoozed");
      if (movedOut || snoozedOut) {
        appState.items = appState.items.filter((it) => it.unit_key !== unitKey);
        const wasOpen = appState.openKey === unitKey;

        if (wasOpen && keepDrawerIfMoved) {
          appState.selectedKey = null;
          if (data.item) {
            appState.openItem = data.item;
            renderDrawer(false);
          }
          renderList();
        } else {
          if (unitKey === appState.selectedKey || wasOpen) {
            if (appState.items.length > 0) {
              const nextIdx = Math.min(Math.max(prevIdx, 0), appState.items.length - 1);
              appState.selectedKey = appState.items[nextIdx].unit_key;
            } else {
              appState.selectedKey = null;
            }
          }
          renderList();
          if (wasOpen) {
            if (appState.selectedKey) {
              openDetail(appState.selectedKey);
            } else {
              closeDetail();
            }
          }
        }
      } else {
        if (appState.openKey === unitKey && data.item) {
          appState.openItem = data.item;
          renderDrawer(false);
        }
        if (data.item) {
          appState.items = appState.items.map((it) => (it.unit_key === unitKey ? data.item : it));
          renderList();
        }
      }

      if (undoSnapshot) {
        const nextState = payload.snooze_hours ? "snoozed" : payload.state;
        const msgKey = STATE_TOAST_KEYS[nextState];
        if (msgKey && (undoSnapshot.state !== nextState || payload.snooze_hours)) {
          showUndoToast(t(msgKey), { type: "single", snapshot: undoSnapshot });
        }
      }
    } catch (err) {
      showToast(err.message);
    }
  }

  function snoozeDefault(unitKey, keepDrawerIfMoved = false) {
    const hours = (appState.settings && appState.settings.default_snooze_hours) || 4;
    return patchItemState(unitKey, { snooze_hours: hours }, keepDrawerIfMoved);
  }

  /* Clear Done Confirm Modal */
  function refreshConfirmModalCopy() {
    const count = Number(appState.counts.done || appState.items.length || 0);
    els.confirmCount.textContent = count > 0 ? t("confirm.clearDoneCount", { n: count }) : "";
    els.confirmOk.textContent = appState.clearDoneRunning ? t("confirm.deletingBtn") : t("confirm.deleteBtn");
    els.confirmOk.disabled = appState.clearDoneRunning;
    els.confirmCancel.disabled = appState.clearDoneRunning;
  }

  function openClearDoneConfirm() {
    tooltipCtrl.hide(true);
    refreshConfirmModalCopy();
    els.confirmModal.classList.remove("hidden");
    els.confirmCancel.focus();
  }

  function closeClearDoneConfirm() {
    if (appState.clearDoneRunning) return;
    els.confirmModal.classList.add("hidden");
    tooltipCtrl.hide(true);
  }

  async function executeBulkClearDone() {
    if (appState.clearDoneRunning) return;
    appState.clearDoneRunning = true;
    refreshConfirmModalCopy();
    try {
      const res = await api("/api/items/bulk-clear-done", { method: "POST" });
      if (res && res.counts) renderCounts(res.counts);
      if (appState.openItem && appState.openItem.state === "done") closeDetail();
      appState.clearDoneRunning = false;
      closeClearDoneConfirm();
      await loadItems();
      const deleted = Number(res && res.deleted) || 0;
      showToast(t("toast.clearedDone", { n: deleted }));
    } catch (err) {
      appState.clearDoneRunning = false;
      refreshConfirmModalCopy();
      showToast(err.message);
    }
  }

  /* Chip input helper with optional live directory autocomplete */
  const chipBoxes = {};

  function normalizeChipToken(raw, acKind) {
    let clean = String(raw || "").trim();
    if (acKind === "users") clean = clean.replace(/^@+/, "");
    if (acKind === "channels") clean = clean.replace(/^#+/, "");
    return clean.toLowerCase();
  }

  function createChipBox(container) {
    let values = [];
    let acMatches = [];
    let acIndex = -1;
    let acOpen = false;

    const fieldName = container.dataset.field || "";
    const acKind = container.dataset.autocomplete || "";
    const menuEl = acKind && container.parentElement ? container.parentElement.querySelector(".ac-menu") : null;

    const input = document.createElement("input");
    input.type = "text";
    input.id = "input-" + fieldName.replace(/_/g, "-");
    input.className = "chip-input";
    input.autocomplete = "off";
    input.spellcheck = false;
    if (acKind) {
      input.setAttribute("role", "combobox");
      input.setAttribute("aria-autocomplete", "list");
      input.setAttribute("aria-expanded", "false");
    }

    function getPlaceholder() {
      const key = CHIP_PLACEHOLDER_KEYS[fieldName] || "settings.chipPlaceholder";
      return t(key);
    }
    input.placeholder = getPlaceholder();

    function hasValue(val) {
      const norm = normalizeChipToken(val, acKind);
      if (!norm) return true;
      return values.some((existing) => normalizeChipToken(existing, acKind) === norm);
    }

    function closeMenu() {
      acOpen = false;
      acMatches = [];
      acIndex = -1;
      if (menuEl) {
        menuEl.classList.add("hidden");
        menuEl.textContent = "";
      }
      if (acKind) {
        input.setAttribute("aria-expanded", "false");
      }
    }

    function filterDirectory(rawQuery) {
      if (!acKind) return [];
      const q = normalizeChipToken(rawQuery, acKind);
      const results = [];

      if (acKind === "users") {
        const users = (appState.directory && appState.directory.users) || [];
        for (const u of users) {
          const uname = String(u.username || "").trim();
          const dname = String(u.display_name || "").trim();
          if (!uname || hasValue(uname)) continue;
          const uLow = uname.toLowerCase();
          const dLow = dname.toLowerCase();
          if (!q) {
            results.push({ value: uname, primary: `@${uname}`, secondary: dname && dLow !== uLow ? dname : "", badge: "", score: 2 });
          } else if (uLow.startsWith(q) || dLow.startsWith(q)) {
            results.push({ value: uname, primary: `@${uname}`, secondary: dname && dLow !== uLow ? dname : "", badge: "", score: 0 });
          } else if (uLow.includes(q) || dLow.includes(q)) {
            results.push({ value: uname, primary: `@${uname}`, secondary: dname && dLow !== uLow ? dname : "", badge: "", score: 1 });
          }
        }
      } else if (acKind === "channels") {
        const channels = (appState.directory && appState.directory.channels) || [];
        for (const ch of channels) {
          const slug = String(ch.name || "").trim();
          const dname = String(ch.display_name || "").trim();
          const team = String(ch.team_name || "").trim();
          const token = slug || dname;
          if (!token || hasValue(token) || (dname && hasValue(dname))) continue;
          const sLow = slug.toLowerCase();
          const dLow = dname.toLowerCase();
          const tLow = team.toLowerCase();
          const primary = `#${dname || slug}`;
          const secParts = [];
          if (slug && slug.toLowerCase() !== (dname || "").toLowerCase()) secParts.push(slug);
          if (team) secParts.push(team);
          const secondary = secParts.join(" · ");
          const badge = String(ch.type || "").toUpperCase() === "P" ? t("settings.acPrivateBadge") : "";

          if (!q) {
            results.push({ value: token, primary, secondary, badge, score: 2 });
          } else if (sLow.startsWith(q) || dLow.startsWith(q)) {
            results.push({ value: token, primary, secondary, badge, score: 0 });
          } else if (sLow.includes(q) || dLow.includes(q) || tLow.includes(q)) {
            results.push({ value: token, primary, secondary, badge, score: 1 });
          }
        }
      }

      results.sort((a, b) => (a.score !== b.score ? a.score - b.score : a.primary.localeCompare(b.primary)));
      return results.slice(0, 10);
    }

    function renderMenu() {
      if (!menuEl) return;
      acMatches = filterDirectory(input.value);
      if (acMatches.length === 0) {
        closeMenu();
        return;
      }

      if (acIndex >= acMatches.length) acIndex = acMatches.length - 1;
      if (acIndex < -1) acIndex = -1;

      menuEl.textContent = "";
      const frag = document.createDocumentFragment();
      acMatches.forEach((cand, idx) => {
        const btn = document.createElement("button");
        btn.type = "button";
        btn.className = "ac-item" + (idx === acIndex ? " active" : "");
        btn.setAttribute("role", "option");
        btn.setAttribute("aria-selected", String(idx === acIndex));

        const main = document.createElement("span");
        main.className = "ac-item-main";

        const prim = document.createElement("span");
        prim.className = "ac-primary";
        prim.textContent = cand.primary;
        main.appendChild(prim);

        if (cand.secondary) {
          const sec = document.createElement("span");
          sec.className = "ac-secondary";
          sec.textContent = cand.secondary;
          main.appendChild(sec);
        }

        btn.appendChild(main);

        if (cand.badge) {
          const badge = document.createElement("span");
          badge.className = "ac-badge";
          badge.textContent = cand.badge;
          btn.appendChild(badge);
        }

        btn.addEventListener("mousedown", (ev) => {
          ev.preventDefault();
          selectCandidate(cand.value);
        });
        btn.addEventListener("mouseenter", () => {
          acIndex = idx;
          syncMenuHighlight();
        });

        frag.appendChild(btn);
      });

      menuEl.appendChild(frag);
      menuEl.classList.remove("hidden");
      acOpen = true;
      input.setAttribute("aria-expanded", "true");
    }

    function syncMenuHighlight() {
      if (!menuEl) return;
      const items = menuEl.querySelectorAll(".ac-item");
      items.forEach((item, idx) => {
        const active = idx === acIndex;
        item.classList.toggle("active", active);
        item.setAttribute("aria-selected", String(active));
        if (active) item.scrollIntoView({ block: "nearest" });
      });
    }

    function selectCandidate(val) {
      const clean = String(val || "").trim();
      if (clean && !hasValue(clean)) {
        values.push(clean);
      }
      input.value = "";
      acIndex = -1;
      render();
      input.focus();
      renderMenu();
    }

    function render() {
      container.textContent = "";
      for (let i = 0; i < values.length; i += 1) {
        const chip = document.createElement("span");
        chip.className = "chip";
        const label = document.createElement("span");
        label.textContent = values[i];
        const del = document.createElement("button");
        del.type = "button";
        del.className = "chip-del";
        del.textContent = "×";
        del.setAttribute("data-tip", t("settings.chipRemove"));
        del.setAttribute("aria-label", t("settings.chipRemoveAria", { value: values[i] }));
        del.addEventListener("mousedown", (ev) => ev.preventDefault());
        del.addEventListener("click", (ev) => {
          ev.stopPropagation();
          values.splice(i, 1);
          render();
          if (acOpen) renderMenu();
        });
        chip.appendChild(label);
        chip.appendChild(del);
        container.appendChild(chip);
      }
      container.appendChild(input);
    }

    function commitRaw(raw) {
      const parts = raw
        .split(/[,，、\r\n]+/)
        .map((s) => s.trim())
        .filter(Boolean);
      for (const part of parts) {
        if (!hasValue(part)) values.push(part);
      }
      input.value = "";
      render();
    }

    if (acKind) {
      input.addEventListener("focus", () => {
        acIndex = -1;
        renderMenu();
      });
      input.addEventListener("input", () => {
        acIndex = 0;
        renderMenu();
      });
    }

    input.addEventListener("keydown", (ev) => {
      if (ev.isComposing || ev.keyCode === 229) return;
      if (acKind && ev.key === "ArrowDown") {
        ev.preventDefault();
        if (!acOpen) {
          acIndex = 0;
          renderMenu();
        } else if (acMatches.length > 0) {
          acIndex = (acIndex + 1) % acMatches.length;
          syncMenuHighlight();
        }
        return;
      }
      if (acKind && ev.key === "ArrowUp") {
        ev.preventDefault();
        if (!acOpen) {
          renderMenu();
          if (acMatches.length > 0) {
            acIndex = acMatches.length - 1;
            syncMenuHighlight();
          }
        } else if (acMatches.length > 0) {
          acIndex = acIndex <= 0 ? acMatches.length - 1 : acIndex - 1;
          syncMenuHighlight();
        }
        return;
      }
      if (acKind && ev.key === "Escape" && acOpen) {
        ev.preventDefault();
        ev.stopPropagation();
        closeMenu();
        return;
      }
      if (ev.key === "Enter" || ev.key === ",") {
        ev.preventDefault();
        if (ev.key === "Enter" && acOpen && acIndex >= 0 && acMatches[acIndex]) {
          selectCandidate(acMatches[acIndex].value);
          return;
        }
        if (input.value.trim()) {
          commitRaw(input.value);
          if (acOpen) renderMenu();
        }
      } else if (ev.key === "Backspace" && !input.value && values.length > 0) {
        values.pop();
        render();
        if (acOpen) renderMenu();
      }
    });

    input.addEventListener("blur", () => {
      closeMenu();
      if (input.value.trim()) commitRaw(input.value);
    });

    input.addEventListener("paste", (ev) => {
      const text = (ev.clipboardData || window.clipboardData).getData("text");
      if (text && /[,，、\r\n]/.test(text)) {
        ev.preventDefault();
        commitRaw(text);
      }
    });

    container.addEventListener("click", () => input.focus());
    render();

    return {
      set(list) {
        values = Array.isArray(list) ? list.filter((s) => typeof s === "string" && s.trim()) : [];
        input.value = "";
        closeMenu();
        render();
      },
      get() {
        closeMenu();
        if (input.value.trim()) commitRaw(input.value);
        return [...values];
      },
      refreshLocale() {
        input.placeholder = getPlaceholder();
        render();
        if (acOpen) renderMenu();
      },
      refreshAutocomplete() {
        if (document.activeElement === input && acKind) {
          renderMenu();
        }
      },
      isMenuOpen() {
        return acOpen;
      },
      closeMenu,
    };
  }

  for (const box of document.querySelectorAll(".chip-box")) {
    chipBoxes[box.dataset.field] = createChipBox(box);
  }

  function hasOpenAutocomplete() {
    return Object.values(chipBoxes).some((box) => box.isMenuOpen());
  }

  function closeAllAutocompletes() {
    for (const box of Object.values(chipBoxes)) {
      box.closeMenu();
    }
  }

  /* Settings & System Connection Modal */
  function selectSettingsTab(target) {
    closeAllAutocompletes();
    for (const b of els.tabButtons) {
      const active = b.dataset.tab === target;
      b.classList.toggle("active", active);
      b.setAttribute("aria-selected", String(active));
    }
    els.tabTriggers.classList.toggle("hidden", target !== "triggers");
    els.tabFocus.classList.toggle("hidden", target !== "focus");
    els.tabMute.classList.toggle("hidden", target !== "mute");
    els.tabSystem.classList.toggle("hidden", target !== "system");
  }

  function renderConnectionFields() {
    const conn = appState.connection || { mm_url: "", has_token: false, token_hint: "", verify_ssl: true, source: "none" };
    const source = conn.source || "none";
    els.connSource.dataset.source = source;
    if (source === "settings") {
      els.connSource.textContent = t("settings.connSourceSettings");
    } else if (source === "env") {
      els.connSource.textContent = t("settings.connSourceEnv");
    } else {
      els.connSource.textContent = t("settings.connSourceNone");
    }

    if (conn.has_token) {
      els.btnClearToken.classList.remove("hidden");
      if (appState.connClearToken) {
        els.setConnToken.placeholder = t("settings.connTokenClearingPlaceholder");
        els.btnClearToken.textContent = t("settings.connUndoClear");
        els.btnClearToken.setAttribute("data-tip", t("settings.connUndoClearTip"));
      } else {
        els.setConnToken.placeholder = t("settings.connTokenSavedPlaceholder", { hint: conn.token_hint || "••••" });
        els.btnClearToken.textContent = t("settings.connClearToken");
        els.btnClearToken.setAttribute("data-tip", t("settings.connClearTokenTip"));
      }
    } else {
      els.btnClearToken.classList.add("hidden");
      els.setConnToken.placeholder = t("settings.connTokenPlaceholder");
    }

    const rawSync = (appState.sync && appState.sync.state || "").toLowerCase();
    els.connDemoHint.classList.toggle("hidden", rawSync !== "demo");
  }

  function updateBackfillBtnUI() {
    els.btnBackfill.disabled = appState.backfillRunning;
    els.btnBackfill.textContent = appState.backfillRunning ? t("settings.backfillRunning") : t("settings.backfillNow");
  }

  async function runBackfillNow() {
    if (appState.backfillRunning) return;
    els.settingsError.classList.add("hidden");
    const hours = Number.parseInt(els.setLookbackHours.value, 10);
    if (!Number.isFinite(hours) || hours < 1 || hours > 720) {
      const msg = t("toast.backfillInvalidHours");
      els.settingsError.textContent = msg;
      els.settingsError.classList.remove("hidden");
      showToast(msg);
      return;
    }

    appState.backfillRunning = true;
    updateBackfillBtnUI();
    try {
      const res = await api("/api/sync/backfill", {
        method: "POST",
        body: JSON.stringify({ hours }),
      });
      if (res && res.sync) renderSyncStatus(res.sync);
      await loadItems();
      const result = (res && res.result) || {};
      if (result.mode === "demo" || (appState.sync && String(appState.sync.state).toLowerCase() === "demo")) {
        showToast(t("toast.backfillDemo"));
      } else {
        showToast(
          t("toast.backfillDone", {
            channels: Number(result.synced_channels || 0),
            items: Number(result.updated_items || 0),
          })
        );
      }
    } catch (err) {
      showToast(err.message, { duration: 4000 });
    } finally {
      appState.backfillRunning = false;
      updateBackfillBtnUI();
    }
  }

  function appendEmojiRuleRow(rule) {
    const tr = document.createElement("tr");

    const tdEmoji = document.createElement("td");
    tdEmoji.className = "col-emoji";
    const inEmoji = document.createElement("input");
    inEmoji.type = "text";
    inEmoji.dataset.role = "emoji";
    inEmoji.value = rule.emoji || "";
    inEmoji.placeholder = t("settings.emojiPlaceholder");
    tdEmoji.appendChild(inEmoji);

    const tdKeywords = document.createElement("td");
    tdKeywords.className = "col-keywords";
    const inKeywords = document.createElement("input");
    inKeywords.type = "text";
    inKeywords.dataset.role = "keywords";
    inKeywords.value = Array.isArray(rule.reply_keywords) ? rule.reply_keywords.join(", ") : "";
    inKeywords.placeholder = t("settings.keywordsPlaceholder");
    tdKeywords.appendChild(inKeywords);

    const tdAction = document.createElement("td");
    const selAction = document.createElement("select");
    selAction.dataset.role = "action";
    for (const act of EMOJI_ACTIONS) {
      const opt = document.createElement("option");
      opt.value = act;
      opt.textContent = t(`emojiAction.${act}`);
      if (act === (rule.action || "task")) opt.selected = true;
      selAction.appendChild(opt);
    }
    tdAction.appendChild(selAction);

    const tdTag = document.createElement("td");
    const inTag = document.createElement("input");
    inTag.type = "text";
    inTag.dataset.role = "tag";
    inTag.value = rule.tag || "";
    inTag.placeholder = t("settings.tagPlaceholder");
    inTag.maxLength = 64;
    tdTag.appendChild(inTag);

    const tdPriority = document.createElement("td");
    const selPriority = document.createElement("select");
    selPriority.dataset.role = "priority";
    for (const pr of ["normal", "high"]) {
      const opt = document.createElement("option");
      opt.value = pr;
      opt.textContent = t(`priority.${pr}`);
      if (pr === (rule.priority || "normal")) opt.selected = true;
      selPriority.appendChild(opt);
    }
    tdPriority.appendChild(selPriority);

    const tdHours = document.createElement("td");
    tdHours.className = "col-hours";
    const inHours = document.createElement("input");
    inHours.type = "number";
    inHours.dataset.role = "hours";
    inHours.min = "1";
    inHours.max = "720";
    let savedHours = String(rule.snooze_hours || 4);
    inHours.value = savedHours;
    tdHours.appendChild(inHours);

    const syncHoursState = () => {
      const isSnooze = selAction.value === "snooze";
      if (!isSnooze) {
        if (inHours.value.trim()) savedHours = inHours.value.trim();
        inHours.value = "";
        inHours.disabled = true;
      } else {
        inHours.disabled = false;
        inHours.value = savedHours || "4";
      }
    };
    selAction.addEventListener("change", syncHoursState);
    syncHoursState();

    const tdDel = document.createElement("td");
    tdDel.className = "col-del";
    const delBtn = document.createElement("button");
    delBtn.type = "button";
    delBtn.className = "icon-btn";
    delBtn.setAttribute("data-tip", t("settings.deleteRuleTip"));
    delBtn.setAttribute("aria-label", t("settings.deleteRuleTip"));
    delBtn.appendChild(makeSvg("delete"));
    delBtn.addEventListener("click", () => {
      tooltipCtrl.hide(true);
      tr.remove();
    });
    tdDel.appendChild(delBtn);

    tr.appendChild(tdEmoji);
    tr.appendChild(tdKeywords);
    tr.appendChild(tdAction);
    tr.appendChild(tdTag);
    tr.appendChild(tdPriority);
    tr.appendChild(tdHours);
    tr.appendChild(tdDel);

    els.emojiRulesBody.appendChild(tr);
  }

  function refreshEmojiRuleRowsLocale() {
    for (const tr of els.emojiRulesBody.querySelectorAll("tr")) {
      const inEmoji = tr.querySelector('[data-role="emoji"]');
      const inKeywords = tr.querySelector('[data-role="keywords"]');
      const selAction = tr.querySelector('[data-role="action"]');
      const inTag = tr.querySelector('[data-role="tag"]');
      const selPriority = tr.querySelector('[data-role="priority"]');
      if (inEmoji) inEmoji.placeholder = t("settings.emojiPlaceholder");
      if (inKeywords) inKeywords.placeholder = t("settings.keywordsPlaceholder");
      if (selAction) {
        for (const opt of selAction.options) opt.textContent = t(`emojiAction.${opt.value}`);
      }
      if (inTag) inTag.placeholder = t("settings.tagPlaceholder");
      if (selPriority) {
        for (const opt of selPriority.options) opt.textContent = t(`priority.${opt.value}`);
      }
      const delBtn = tr.querySelector(".col-del button");
      if (delBtn) {
        delBtn.setAttribute("data-tip", t("settings.deleteRuleTip"));
        delBtn.setAttribute("aria-label", t("settings.deleteRuleTip"));
      }
    }
  }

  function renderGuideEmojiRules() {
    els.guideEmojiList.textContent = "";
    const rules = (appState.settings && appState.settings.emoji_rules) || [];
    if (rules.length === 0) {
      const empty = document.createElement("div");
      empty.className = "guide-empty";
      empty.textContent = t("guide.emojiEmpty");
      els.guideEmojiList.appendChild(empty);
      return;
    }

    const frag = document.createDocumentFragment();
    for (const rule of rules) {
      const row = document.createElement("div");
      row.className = "emoji-guide-row";

      const triggers = document.createElement("span");
      triggers.className = "rule-triggers";

      const hasEmoji = Boolean(rule.emoji && rule.emoji.trim());
      const keywords = Array.isArray(rule.reply_keywords)
        ? rule.reply_keywords.map((s) => String(s || "").trim()).filter(Boolean)
        : [];

      if (hasEmoji) {
        const code = document.createElement("code");
        code.className = "emoji-code";
        const emojiToken = `:${rule.emoji}:`;
        code.textContent = emojiToken;
        code.setAttribute("data-tip", emojiToken);
        triggers.appendChild(code);
      }

      if (keywords.length > 0) {
        if (hasEmoji) {
          const sep = document.createElement("span");
          sep.className = "trigger-sep";
          sep.textContent = "/";
          triggers.appendChild(sep);
        }
        const kwSpan = document.createElement("span");
        kwSpan.className = "rule-keywords-text";
        const kwText = keywords.join(", ");
        kwSpan.textContent = kwText;
        kwSpan.setAttribute("data-tip", kwText);
        triggers.appendChild(kwSpan);
      }

      const effect = document.createElement("span");
      effect.className = "emoji-effect";

      const actionText = document.createElement("span");
      actionText.textContent = formatRuleActionLabel(rule);
      effect.appendChild(actionText);

      if (rule.priority === "high") {
        const badge = document.createElement("span");
        badge.className = "emoji-badge high";
        badge.textContent = t("guide.highBadge");
        effect.appendChild(badge);
      }

      if (rule.tag) {
        const tagBadge = document.createElement("span");
        tagBadge.className = "emoji-badge";
        tagBadge.textContent = `#${rule.tag}`;
        effect.appendChild(tagBadge);
      }

      row.appendChild(triggers);
      row.appendChild(effect);
      frag.appendChild(row);
    }
    els.guideEmojiList.appendChild(frag);
  }

  async function loadSettings() {
    const data = await api("/api/settings");
    appState.settings = data;
    if (!appState.localeBootSynced) {
      appState.localeBootSynced = true;
      if (!hasUrlOverride() && data && data.language && data.language !== getLocale()) {
        setLocale(data.language);
      }
    }
    renderGuideEmojiRules();
    updateReplyComposerUI();
    return data;
  }

  async function loadConnection() {
    const data = await api("/api/connection");
    appState.connection = data || { mm_url: "", has_token: false, token_hint: "", verify_ssl: true, source: "none" };
    return appState.connection;
  }

  const PREVIEW_MENTION_RE = /@(all|channel|here|[A-Za-z0-9][A-Za-z0-9._-]{0,63})(?![A-Za-z0-9._-])/g;

  function resolveMentionName(username) {
    if (!username) return "";
    const key = String(username).trim().toLowerCase();
    if (!key) return "";
    return appState.userNameMap.get(key) || "";
  }

  function formatPreviewMentions(text) {
    if (!text || appState.userNameMap.size === 0 || !text.includes("@")) {
      return text || "";
    }
    return text.replace(PREVIEW_MENTION_RE, (match, rawUser, offset, full) => {
      if (offset > 0 && /[A-Za-z0-9._%+-]/.test(full[offset - 1])) {
        return match;
      }
      const tok = rawUser.toLowerCase();
      if (tok === "all" || tok === "channel" || tok === "here") {
        return match;
      }
      const name = appState.userNameMap.get(tok);
      return name ? `@${name}` : match;
    });
  }

  function mapsEqual(a, b) {
    if (a.size !== b.size) return false;
    for (const [k, v] of a) {
      if (b.get(k) !== v) return false;
    }
    return true;
  }

  async function loadDirectory() {
    appState.lastDirectoryAt = Date.now();
    try {
      const data = await api("/api/directory");
      appState.directory = {
        users: Array.isArray(data && data.users) ? data.users : [],
        channels: Array.isArray(data && data.channels) ? data.channels : [],
      };
      const nextMap = new Map();
      for (const u of appState.directory.users) {
        const uname = String((u && u.username) || "").trim().toLowerCase();
        const dname = String((u && u.display_name) || "").trim();
        if (uname && dname && dname.toLowerCase() !== uname) {
          nextMap.set(uname, dname);
        }
      }
      const changed = !mapsEqual(appState.userNameMap, nextMap);
      appState.userNameMap = nextMap;
      for (const box of Object.values(chipBoxes)) {
        box.refreshAutocomplete();
      }
      if (changed) {
        if (appState.items.length > 0) renderList();
        if (appState.openItem) renderDrawerMessages();
      }
    } catch {
      // keep existing directory & userNameMap on transient error
    }
  }

  async function openSettingsModal(initialTab = null) {
    tooltipCtrl.hide(true);
    closeAllAutocompletes();
    els.settingsError.classList.add("hidden");
    if (initialTab) selectSettingsTab(initialTab);
    try {
      const [s, conn] = await Promise.all([loadSettings(), loadConnection()]);
      els.emojiRulesBody.textContent = "";
      for (const rule of s.emoji_rules || []) {
        appendEmojiRuleRow(rule);
      }
      els.setTrackOutgoingWaiting.checked = s.track_outgoing_waiting !== false;
      chipBoxes.vip_users.set(s.vip_users);
      chipBoxes.vip_channels.set(s.vip_channels);
      chipBoxes.keywords.set(s.keywords);
      chipBoxes.muted_channels.set(s.muted_channels);
      chipBoxes.muted_users.set(s.muted_users);
      els.setIgnoreBots.checked = Boolean(s.ignore_bots);
      chipBoxes.polite_closings.set(s.polite_closings);

      els.setLanguage.value = getLocale();
      els.setNotificationsEnabled.checked = s.notifications_enabled !== false;
      els.setLookbackHours.value = String(s.initial_lookback_hours ?? 72);
      els.setDoneRetentionDays.value = String(s.done_retention_days ?? 30);
      els.setWaitingHours.value = String(s.waiting_timeout_hours ?? 24);
      els.setFyiDays.value = String(s.fyi_auto_archive_days ?? 3);
      els.setSnoozeHours.value = String(s.default_snooze_hours ?? 4);
      updateBackfillBtnUI();

      appState.connClearToken = false;
      els.setConnUrl.value = conn.mm_url || "";
      els.setConnToken.value = "";
      els.setConnVerifySSL.checked = conn.verify_ssl !== false;
      renderConnectionFields();

      els.settingsModal.classList.remove("hidden");
      loadDirectory();
    } catch (err) {
      showToast(err.message);
    }
  }

  function closeSettingsModal() {
    closeAllAutocompletes();
    els.settingsModal.classList.add("hidden");
    tooltipCtrl.hide(true);
  }

  function collectSettingsForm() {
    const rules = [];
    for (const tr of els.emojiRulesBody.querySelectorAll("tr")) {
      const emoji = tr.querySelector('[data-role="emoji"]').value.trim().replace(/^:+|:+$/g, "").toLowerCase();
      const rawKeywords = tr.querySelector('[data-role="keywords"]').value;
      const replyKeywords = rawKeywords
        .split(/[,，、]/)
        .map((s) => s.trim())
        .filter(Boolean);
      if (!emoji && replyKeywords.length === 0) continue;
      rules.push({
        emoji,
        reply_keywords: replyKeywords,
        action: tr.querySelector('[data-role="action"]').value,
        tag: tr.querySelector('[data-role="tag"]').value.trim(),
        priority: tr.querySelector('[data-role="priority"]').value,
        snooze_hours: Number.parseInt(tr.querySelector('[data-role="hours"]').value, 10) || 4,
      });
    }
    return {
      emoji_rules: rules,
      track_outgoing_waiting: Boolean(els.setTrackOutgoingWaiting.checked),
      vip_users: chipBoxes.vip_users.get(),
      vip_channels: chipBoxes.vip_channels.get(),
      muted_channels: chipBoxes.muted_channels.get(),
      muted_users: chipBoxes.muted_users.get(),
      ignore_bots: Boolean(els.setIgnoreBots.checked),
      keywords: chipBoxes.keywords.get(),
      polite_closings: chipBoxes.polite_closings.get(),
      waiting_timeout_hours: Number.parseInt(els.setWaitingHours.value, 10),
      fyi_auto_archive_days: Number.parseInt(els.setFyiDays.value, 10),
      default_snooze_hours: Number.parseInt(els.setSnoozeHours.value, 10),
      initial_lookback_hours: Number.parseInt(els.setLookbackHours.value, 10),
      done_retention_days: Number.parseInt(els.setDoneRetentionDays.value, 10),
      notifications_enabled: Boolean(els.setNotificationsEnabled.checked),
      language: els.setLanguage.value || getLocale(),
    };
  }

  function isConnectionModified() {
    const prev = appState.connection || { mm_url: "", verify_ssl: true };
    const nextUrl = els.setConnUrl.value.trim().replace(/\/+$/, "");
    const prevUrl = (prev.mm_url || "").trim().replace(/\/+$/, "");
    const nextVerify = Boolean(els.setConnVerifySSL.checked);
    const prevVerify = prev.verify_ssl !== false;
    const tokenInput = els.setConnToken.value.trim();
    return nextUrl !== prevUrl || nextVerify !== prevVerify || tokenInput !== "" || appState.connClearToken;
  }

  async function saveSettings() {
    els.settingsError.classList.add("hidden");
    try {
      const payload = collectSettingsForm();
      const saved = await api("/api/settings", {
        method: "PUT",
        body: JSON.stringify(payload),
      });
      appState.settings = saved;
      renderGuideEmojiRules();
      updateReplyComposerUI();

      let connUpdated = false;
      if (isConnectionModified()) {
        const connPayload = {
          mm_url: els.setConnUrl.value.trim(),
          mm_token: appState.connClearToken ? "" : els.setConnToken.value.trim(),
          clear_token: appState.connClearToken,
          verify_ssl: Boolean(els.setConnVerifySSL.checked),
        };
        const connRes = await api("/api/connection", {
          method: "PUT",
          body: JSON.stringify(connPayload),
        });
        if (connRes && connRes.connection) {
          appState.connection = connRes.connection;
        }
        if (connRes && connRes.sync) {
          renderSyncStatus(connRes.sync);
        }
        appState.connClearToken = false;
        els.setConnToken.value = "";
        connUpdated = true;
      }

      closeSettingsModal();
      showToast(t(connUpdated ? "toast.connectionSaved" : "toast.settingsSaved"));
      if (connUpdated) scheduleRefresh();
    } catch (err) {
      els.settingsError.textContent = err.message;
      els.settingsError.classList.remove("hidden");
    }
  }

  /* View switching */
  function setView(state) {
    if (!STATES.includes(state)) return;
    appState.view = state;
    for (const btn of els.navButtons) {
      btn.classList.toggle("active", btn.dataset.state === state);
    }
    loadItems();
  }

  /* SSE */
  function connectEvents() {
    let hasConnectedOnce = false;
    const es = new EventSource("/api/events");
    es.onmessage = (ev) => {
      try {
        const msg = JSON.parse(ev.data);
        if (msg.sync) renderSyncStatus(msg.sync);
        if (
          (msg.type === "window" || msg.type === "connected") &&
          typeof msg.window_open === "boolean" &&
          appState.desktop
        ) {
          appState.windowOpen = msg.window_open;
          syncWindowOpenUI();
        }
        if (msg.type === "connected") {
          if (hasConnectedOnce) {
            scheduleRefresh();
          }
          hasConnectedOnce = true;
        } else if (msg.type === "refresh") {
          scheduleRefresh();
        }
      } catch {
        // ignore malformed keepalive
      }
    };
    es.onerror = () => {
      const curState = String((appState.sync && appState.sync.state) || "").toLowerCase();
      if (curState !== "demo" && curState !== "unconfigured" && curState !== "auth_error") {
        renderSyncStatus({ ...appState.sync, state: "reconnecting", error: null, error_code: "stream_disconnected" });
      }
    };
  }

  /* Event Listeners */
  for (const btn of els.navButtons) {
    btn.addEventListener("click", () => setView(btn.dataset.state));
  }

  els.syncPill.addEventListener("click", () => {
    if (els.syncPill.classList.contains("clickable")) {
      openSettingsModal("system");
    }
  });
  els.syncPill.addEventListener("keydown", (ev) => {
    if ((ev.key === "Enter" || ev.key === " ") && els.syncPill.classList.contains("clickable")) {
      ev.preventDefault();
      openSettingsModal("system");
    }
  });

  els.syncBtn.addEventListener("click", async () => {
    els.syncBtn.classList.add("spinning");
    try {
      const res = await api("/api/sync", { method: "POST" });
      if (res.sync) renderSyncStatus(res.sync);
      await Promise.all([loadItems(), loadDirectory()]);
    } catch (err) {
      showToast(err.message);
    } finally {
      els.syncBtn.classList.remove("spinning");
    }
  });

  let suppressShortcutSlash = false;
  let suppressSlashTimer = null;

  els.searchKbd.addEventListener("click", () => {
    els.searchInput.focus();
    els.searchInput.select();
  });

  els.searchInput.addEventListener("beforeinput", (ev) => {
    if (suppressShortcutSlash) {
      suppressShortcutSlash = false;
      if (ev.data === "/") {
        ev.preventDefault();
      }
    }
  });

  els.searchInput.addEventListener("input", () => {
    if (suppressShortcutSlash) {
      suppressShortcutSlash = false;
      if (els.searchInput.value === "/") {
        els.searchInput.value = "";
        return;
      }
    }
    const val = els.searchInput.value.trim();
    appState.query = val;
    syncSearchControls();
    clearTimeout(appState.searchTimer);
    appState.searchTimer = setTimeout(loadItems, 140);
  });

  els.searchInput.addEventListener("keydown", (ev) => {
    if (ev.isComposing || ev.keyCode === 229) return;
    if (ev.key === "Backspace" && els.searchInput.value === "") {
      if (appState.tagFilter) {
        ev.preventDefault();
        appState.tagFilter = "";
        renderFilterChips();
        loadItems();
      } else if (appState.channelFilter) {
        ev.preventDefault();
        appState.channelFilter = "";
        appState.channelFilterLabel = "";
        renderFilterChips();
        loadItems();
      }
    }
  });

  els.searchClear.addEventListener("click", () => {
    els.searchInput.value = "";
    appState.query = "";
    appState.channelFilter = "";
    appState.channelFilterLabel = "";
    appState.tagFilter = "";
    renderFilterChips();
    loadItems();
  });

  els.clearFyiBtn.addEventListener("click", async () => {
    const visibleFallback = appState.items
      .filter((it) => it.state === "fyi")
      .map(captureUndoSnapshot)
      .filter(Boolean);
    try {
      const res = await api("/api/items/bulk-clear-fyi", { method: "POST" });
      renderCounts(res.counts);
      if (appState.openItem && appState.openItem.state === "fyi") closeDetail();
      await loadItems();
      const snapshots =
        Array.isArray(res.cleared_items) && res.cleared_items.length > 0
          ? res.cleared_items.map(captureUndoSnapshot).filter(Boolean)
          : visibleFallback;
      if (res.cleared > 0 && snapshots.length > 0) {
        showUndoToast(t("toast.clearedFyi", { n: res.cleared }), {
          type: "bulk",
          snapshots,
        });
      }
    } catch (err) {
      showToast(err.message);
    }
  });

  els.clearDoneBtn.addEventListener("click", () => {
    openClearDoneConfirm();
  });
  els.confirmClose.addEventListener("click", closeClearDoneConfirm);
  els.confirmCancel.addEventListener("click", closeClearDoneConfirm);
  els.confirmOk.addEventListener("click", () => {
    executeBulkClearDone();
  });
  els.confirmModal.addEventListener("click", (ev) => {
    if (ev.target === els.confirmModal) closeClearDoneConfirm();
  });

  els.drawerClose.addEventListener("click", closeDetail);
  els.drawerLoadThread.addEventListener("click", () => {
    loadFullThread("auto");
  });
  els.drawerLoadAround.addEventListener("click", () => {
    loadFullThread("channel");
  });

  els.drawerMessages.addEventListener(
    "wheel",
    (ev) => {
      if (ev.deltaY < 0) appState.pinToBottom = false;
    },
    { passive: true }
  );
  els.drawerMessages.addEventListener(
    "touchstart",
    () => {
      appState.pinToBottom = false;
    },
    { passive: true }
  );
  els.drawerMessages.addEventListener(
    "pointerdown",
    (ev) => {
      if (ev.target === els.drawerMessages) appState.pinToBottom = false;
    },
    { passive: true }
  );
  els.drawerMessages.addEventListener("keydown", (ev) => {
    if (ev.key === "PageUp" || ev.key === "ArrowUp" || ev.key === "Home") {
      appState.pinToBottom = false;
    }
  });

  els.drawerMessages.addEventListener(
    "scroll",
    () => {
      if (!els.rxPopover.classList.contains("hidden")) closeReactionPopover();
      const curTop = els.drawerMessages.scrollTop;
      const remaining =
        els.drawerMessages.scrollHeight - curTop - els.drawerMessages.clientHeight;
      if (curTop < appState.lastDrawerScrollTop && remaining > 48) {
        appState.pinToBottom = false;
      } else if (curTop > appState.lastDrawerScrollTop && remaining <= 48) {
        appState.pinToBottom = true;
      }
      appState.lastDrawerScrollTop = curTop;
      updateJumpLatestButton();
    },
    { passive: true }
  );

  if (typeof ResizeObserver === "function" && els.drawerMessages) {
    const drawerMessagesObserver = new ResizeObserver(() => {
      updateJumpLatestButton();
    });
    drawerMessagesObserver.observe(els.drawerMessages);
  }

  els.drawerJumpLatest.addEventListener("click", () => {
    if (!els.drawerMessages) return;
    appState.pinToBottom = true;
    els.drawerMessages.scrollTo({
      top: els.drawerMessages.scrollHeight,
      behavior: "smooth",
    });
  });

  document.addEventListener("pointerdown", (ev) => {
    if (els.rxPopover.classList.contains("hidden")) return;
    const target = ev.target instanceof Element ? ev.target : null;
    if (target && (els.rxPopover.contains(target) || target.closest(".rx-add-btn"))) return;
    closeReactionPopover();
  });

  window.addEventListener("resize", () => {
    if (!els.rxPopover.classList.contains("hidden")) closeReactionPopover();
  });

  els.rxCustomInput.addEventListener("keydown", (ev) => {
    if (ev.isComposing || ev.keyCode === 229) return;
    if (ev.key === "Enter") {
      ev.preventDefault();
      const postId = appState.rxPopoverPostId;
      const emoji = normalizeEmojiShortcode(els.rxCustomInput.value);
      if (!emoji) return;
      if (!VALID_EMOJI_NAME_RE.test(emoji)) {
        showToast(t("reaction.invalidEmoji"));
        return;
      }
      const existing = getMessageReactionsByPostId(postId);
      const isMine = existing.some(
        (r) => Boolean(r && r.me) && normalizeEmojiShortcode(r.emoji_name) === emoji
      );
      closeReactionPopover();
      toggleMessageReaction(postId, emoji, !isMine);
    } else if (ev.key === "Escape") {
      ev.preventDefault();
      ev.stopPropagation();
      closeReactionPopover();
    }
  });

  els.lightboxClose.addEventListener("click", closeLightbox);
  els.lightboxModal.addEventListener("click", (ev) => {
    if (ev.target === els.lightboxModal || ev.target === els.lightboxStage) {
      closeLightbox();
    }
  });

  els.linkWindow.addEventListener("click", () => {
    if (!appState.openItem) return;
    openReusableWindow(appState.openItem.web_url);
  });

  els.linkWindowClose.addEventListener("click", () => {
    forceCloseWindow();
  });

  els.railCloseWindow.addEventListener("click", () => {
    forceCloseWindow();
  });

  window.addEventListener("focus", () => {
    syncWindowOpenUI();
  });

  document.addEventListener("visibilitychange", () => {
    if (!document.hidden) syncWindowOpenUI();
  });

  els.linkWeb.addEventListener("click", (ev) => {
    if (!appState.desktop) return;
    const href = els.linkWeb.getAttribute("href");
    if (!href) return;
    ev.preventDefault();
    openUrl(href);
  });

  for (const btn of els.drawerActions) {
    btn.addEventListener("click", () => {
      if (!appState.openKey) return;
      const action = btn.dataset.action;
      if (action === "snooze-menu") {
        els.snoozeBar.classList.toggle("hidden");
        return;
      }
      els.snoozeBar.classList.add("hidden");
      patchItemState(appState.openKey, { state: action }, true);
    });
  }

  for (const btn of els.snoozeButtons) {
    btn.addEventListener("click", () => {
      if (!appState.openKey) return;
      const spec = btn.dataset.snooze;
      const hours = spec === "tomorrow" ? hoursUntilTomorrowMorning() : Number.parseInt(spec, 10);
      els.snoozeBar.classList.add("hidden");
      patchItemState(appState.openKey, { snooze_hours: hours }, true);
    });
  }

  for (const btn of els.dueButtons) {
    btn.addEventListener("click", () => {
      if (!appState.openKey || !appState.openItem) return;
      const ts = computePresetDueDate(btn.dataset.due);
      if (!ts) return;
      const currentYMD = appState.openItem.due_at ? formatExactDate(appState.openItem.due_at) : "";
      const nextYMD = formatExactDate(ts);
      patchItemState(appState.openKey, { due_at: currentYMD === nextYMD ? null : ts }, true);
    });
  }

  els.dueCustomBtn.addEventListener("click", () => {
    if (!appState.openKey) return;
    if (typeof els.dueDateInput.showPicker === "function") {
      try {
        els.dueDateInput.showPicker();
        return;
      } catch {
        // fall back to inline date input
      }
    }
    els.dueDateInput.classList.toggle("fallback-open");
    if (els.dueDateInput.classList.contains("fallback-open")) {
      els.dueDateInput.focus();
    }
  });

  els.dueDateInput.addEventListener("change", () => {
    if (!appState.openKey) return;
    const ts = parseLocalDateInputMs(els.dueDateInput.value);
    els.dueDateInput.classList.remove("fallback-open");
    patchItemState(appState.openKey, { due_at: ts }, true);
  });

  els.dueClearBtn.addEventListener("click", () => {
    if (!appState.openKey) return;
    patchItemState(appState.openKey, { due_at: null }, true);
  });

  els.drawerNoteToggle.addEventListener("click", () => {
    appState.noteExpanded = !appState.noteExpanded;
    els.drawerNoteToggle.classList.toggle("active", appState.noteExpanded);
    els.drawerNoteToggle.setAttribute("aria-expanded", String(appState.noteExpanded));
    els.drawerNote.classList.toggle("hidden", !appState.noteExpanded);
    if (appState.noteExpanded) {
      els.drawerNote.focus();
    }
  });

  els.drawerReply.addEventListener("input", () => {
    if (appState.openKey) {
      appState.replyDrafts.set(appState.openKey, els.drawerReply.value);
    }
    updateReplyComposerUI();
  });

  els.drawerReply.addEventListener("keydown", (ev) => {
    if (ev.isComposing || ev.keyCode === 229) return;
    if (ev.key === "Enter" && (ev.metaKey || ev.ctrlKey)) {
      ev.preventDefault();
      sendDirectReply();
    }
  });

  els.drawerReplySend.addEventListener("click", () => {
    sendDirectReply();
  });

  const commitTag = () => {
    if (!appState.openItem) return;
    const next = els.drawerTag.value.trim();
    if (next !== (appState.openItem.tag || "")) {
      patchItemState(appState.openItem.unit_key, { tag: next });
    }
  };
  els.drawerTag.addEventListener("blur", commitTag);
  els.drawerTag.addEventListener("keydown", (ev) => {
    if (ev.isComposing || ev.keyCode === 229) return;
    if (ev.key === "Enter") {
      ev.preventDefault();
      els.drawerTag.blur();
    }
  });

  els.drawerPriority.addEventListener("click", () => {
    if (!appState.openItem) return;
    const next = appState.openItem.priority === "high" ? "normal" : "high";
    patchItemState(appState.openItem.unit_key, { priority: next });
  });

  const commitNote = () => {
    if (!appState.openItem) return;
    const next = els.drawerNote.value;
    if (next !== (appState.openItem.note || "")) {
      patchItemState(appState.openItem.unit_key, { note: next });
    }
  };
  els.drawerNote.addEventListener("blur", commitNote);
  els.drawerNote.addEventListener("keydown", (ev) => {
    if (ev.isComposing || ev.keyCode === 229) return;
    if (ev.key === "Enter" && (ev.metaKey || ev.ctrlKey)) {
      ev.preventDefault();
      commitNote();
      els.drawerNote.blur();
    }
  });

  /* Settings modal events */
  els.settingsBtn.addEventListener("click", () => openSettingsModal());
  els.settingsClose.addEventListener("click", closeSettingsModal);
  els.settingsCancel.addEventListener("click", closeSettingsModal);
  els.settingsSave.addEventListener("click", saveSettings);
  els.settingsModal.addEventListener("click", (ev) => {
    if (ev.target === els.settingsModal) closeSettingsModal();
  });

  for (const btn of els.tabButtons) {
    btn.addEventListener("click", () => selectSettingsTab(btn.dataset.tab));
  }

  els.addRuleBtn.addEventListener("click", () => {
    appendEmojiRuleRow({ emoji: "", reply_keywords: [], action: "task", tag: "", priority: "normal", snooze_hours: 4 });
    const lastInput = els.emojiRulesBody.querySelector("tr:last-child input");
    if (lastInput) lastInput.focus();
  });

  els.btnClearToken.addEventListener("click", () => {
    appState.connClearToken = !appState.connClearToken;
    if (appState.connClearToken) {
      els.setConnToken.value = "";
    }
    renderConnectionFields();
  });

  els.setConnToken.addEventListener("input", () => {
    if (els.setConnToken.value.trim() !== "" && appState.connClearToken) {
      appState.connClearToken = false;
      renderConnectionFields();
    }
  });

  els.btnBackfill.addEventListener("click", () => {
    runBackfillNow();
  });

  /* Language dropdown (live preview on change, persisted on Save) */
  els.setLanguage.addEventListener("change", () => {
    setLocale(els.setLanguage.value);
  });

  /* Guide & Shortcuts modal events */
  const toggleShortcuts = (force) => {
    const show = typeof force === "boolean" ? force : els.shortcutsModal.classList.contains("hidden");
    tooltipCtrl.hide(true);
    els.shortcutsModal.classList.toggle("hidden", !show);
    if (show) {
      renderGuideEmojiRules();
      if (!appState.settings) {
        loadSettings().catch(() => {});
      }
    }
  };
  els.shortcutsBtn.addEventListener("click", () => toggleShortcuts());
  els.shortcutsClose.addEventListener("click", () => toggleShortcuts(false));
  els.shortcutsModal.addEventListener("click", (ev) => {
    if (ev.target === els.shortcutsModal) toggleShortcuts(false);
  });
  els.guideOpenSettings.addEventListener("click", () => {
    toggleShortcuts(false);
    openSettingsModal("triggers");
  });

  /* Keyboard Navigation */
  function isEditable(target) {
    if (!target) return false;
    const tag = target.tagName;
    return tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT" || target.isContentEditable;
  }

  document.addEventListener("keydown", (ev) => {
    if (ev.isComposing || ev.keyCode === 229) return;
    if (ev.metaKey || ev.ctrlKey || ev.altKey) return;

    if (ev.key === "Escape") {
      if (!els.lightboxModal.classList.contains("hidden")) {
        closeLightbox();
        return;
      }
      if (!els.rxPopover.classList.contains("hidden")) {
        closeReactionPopover();
        return;
      }
      if (!els.confirmModal.classList.contains("hidden")) {
        closeClearDoneConfirm();
        return;
      }
      if (!els.shortcutsModal.classList.contains("hidden")) {
        toggleShortcuts(false);
        return;
      }
      if (hasOpenAutocomplete()) {
        closeAllAutocompletes();
        return;
      }
      if (!els.settingsModal.classList.contains("hidden")) {
        closeSettingsModal();
        return;
      }
      if (!els.snoozeBar.classList.contains("hidden")) {
        els.snoozeBar.classList.add("hidden");
        return;
      }
      if (document.activeElement === els.searchInput) {
        els.searchInput.blur();
        return;
      }
      if (!els.drawer.classList.contains("hidden")) {
        closeDetail();
        return;
      }
      return;
    }

    if (isEditable(ev.target)) return;
    if (!els.lightboxModal.classList.contains("hidden")) return;
    if (!els.confirmModal.classList.contains("hidden")) return;
    if (!els.settingsModal.classList.contains("hidden")) return;

    if (ev.key === "?") {
      ev.preventDefault();
      toggleShortcuts();
      return;
    }

    if (!els.shortcutsModal.classList.contains("hidden")) return;

    if (ev.key === "z" && appState.lastUndo) {
      ev.preventDefault();
      performUndo();
      return;
    }

    if (ev.key === "/") {
      ev.preventDefault();
      ev.stopPropagation();
      suppressShortcutSlash = true;
      clearTimeout(suppressSlashTimer);
      suppressSlashTimer = setTimeout(() => {
        suppressShortcutSlash = false;
      }, 120);
      els.searchInput.focus();
      els.searchInput.select();
      return;
    }

    if (ev.key >= "1" && ev.key <= "6") {
      ev.preventDefault();
      if (document.activeElement instanceof HTMLElement && document.activeElement.closest(".rail")) {
        document.activeElement.blur();
      }
      setView(STATES[Number(ev.key) - 1]);
      return;
    }

    const items = appState.items;
    const currentIdx = items.findIndex((it) => it.unit_key === appState.selectedKey);

    if (ev.key === "j" || ev.key === "ArrowDown") {
      if (items.length === 0) return;
      ev.preventDefault();
      const nextIdx = currentIdx < 0 ? 0 : Math.min(items.length - 1, currentIdx + 1);
      appState.selectedKey = items[nextIdx].unit_key;
      syncRowSelection();
      if (appState.openKey) openDetail(appState.selectedKey);
      return;
    }

    if (ev.key === "k" || ev.key === "ArrowUp") {
      if (items.length === 0) return;
      ev.preventDefault();
      const prevIdx = currentIdx < 0 ? 0 : Math.max(0, currentIdx - 1);
      appState.selectedKey = items[prevIdx].unit_key;
      syncRowSelection();
      if (appState.openKey) openDetail(appState.selectedKey);
      return;
    }

    const activeItem = currentIdx >= 0 ? items[currentIdx] : (appState.openItem || items[0]);
    if (!activeItem) return;

    if (ev.key === "Enter") {
      ev.preventDefault();
      if (items.some((it) => it.unit_key === activeItem.unit_key)) {
        appState.selectedKey = activeItem.unit_key;
        syncRowSelection();
      }
      openDetail(activeItem.unit_key);
    } else if (ev.key === "o") {
      ev.preventDefault();
      openExternalLink(activeItem);
    } else if (ev.key === "t") {
      ev.preventDefault();
      patchItemState(activeItem.unit_key, { state: "task" });
    } else if (ev.key === "w") {
      ev.preventDefault();
      patchItemState(activeItem.unit_key, { state: "waiting" });
    } else if (ev.key === "s") {
      ev.preventDefault();
      snoozeDefault(activeItem.unit_key);
    } else if (ev.key === "e") {
      ev.preventDefault();
      patchItemState(activeItem.unit_key, { state: "done" });
    }
  });

  document.addEventListener("keyup", (ev) => {
    if (ev.key === "/") {
      suppressShortcutSlash = false;
    }
  });

  onLocaleChange(() => {
    tooltipCtrl.hide(true);
    syncOpenWindowUI();
    syncWindowOpenUI();
    renderAppVersion();
    renderSyncStatus(appState.sync);
    renderFilterChips();
    renderList();
    if (appState.openItem) renderDrawer(false);
    renderGuideEmojiRules();
    renderConnectionFields();
    updateBackfillBtnUI();
    refreshConfirmModalCopy();
    for (const box of Object.values(chipBoxes)) box.refreshLocale();
    refreshEmojiRuleRowsLocale();
    updateReplyComposerUI();
    updateLoadThreadUI();
  });

  /* Periodic age refresh */
  setInterval(() => {
    if (appState.items.length > 0) renderList();
  }, 60000);

  /* Boot */
  const isMacPlatform = /mac|iphone|ipad/i.test(navigator.platform || navigator.userAgent || "");
  els.replySendKbd.textContent = isMacPlatform ? "⌘↵" : "Ctrl↵";
  applyDOM();
  syncOpenWindowUI();
  syncWindowOpenUI();
  renderFilterChips();
  renderSyncStatus(appState.sync);
  loadHealth();
  loadDirectory();
  loadSettings().catch(() => {});
  loadItems();
  connectEvents();
})();
