package main

import (
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"

	syncmgr "mattermost-helper/internal/sync"
)

const (
	maxNotifyTitleRunes      = 60
	maxNotifyBodyRunes       = 180
	defaultUnitCooldown      = 5 * time.Second
	defaultGlobalMinSpacing  = 1500 * time.Millisecond
	maxTrackedThrottleUnits  = 256
)

// FormatNotification produces a crisp, localized, sanitized title and rune-safe
// truncated body suitable for native OS desktop toast notifications.
func FormatNotification(lang string, ev syncmgr.NotificationEvent) (title, body string) {
	locale := normalizeNotifyLang(lang)
	sender := sanitizeNotifyText(ev.SenderName)
	channel := sanitizeNotifyText(ev.ChannelName)
	evTitle := sanitizeNotifyText(ev.Title)
	prio := strings.ToLower(strings.TrimSpace(ev.Priority))
	isVIP := prio == "high" || prio == "vip"

	var ctxLabel string
	switch {
	case strings.EqualFold(ev.TriggerKind, "dm") || strings.HasPrefix(ev.UnitKey, "dm:"):
		if locale == "zh" {
			ctxLabel = "私信"
		} else {
			ctxLabel = "DM"
		}
	case channel != "":
		if strings.EqualFold(ev.TriggerKind, "gm") || strings.HasPrefix(ev.UnitKey, "gm:") {
			ctxLabel = channel
		} else {
			ctxLabel = "#" + strings.TrimPrefix(channel, "#")
		}
	case evTitle != "":
		ctxLabel = evTitle
	}

	switch {
	case sender != "" && ctxLabel != "" && !strings.EqualFold(sender, ctxLabel):
		title = fmt.Sprintf("%s · %s", sender, ctxLabel)
	case sender != "":
		title = sender
	case ctxLabel != "":
		title = ctxLabel
	default:
		title = "Mattermost Helper"
	}

	if isVIP && !strings.HasPrefix(title, "[VIP]") {
		title = "[VIP] " + title
	}
	title = truncateRunes(title, maxNotifyTitleRunes)

	body = sanitizeNotifyText(ev.Body)
	if body == "" {
		switch locale {
		case "ja":
			body = "新しいメッセージが届きました"
		case "zh":
			body = "收到一条新消息"
		default:
			body = "New message received"
		}
	}
	body = truncateRunes(body, maxNotifyBodyRunes)

	return title, body
}

// NotificationThrottle enforces both a per-unitKey cooldown and a global minimum
// spacing so rapid message bursts never flood desktop notifications.
type NotificationThrottle struct {
	mu               sync.Mutex
	perUnitCooldown  time.Duration
	globalMinSpacing time.Duration
	lastGlobal       time.Time
	perUnit          map[string]time.Time
}

// NewNotificationThrottle constructs a NotificationThrottle with sensible defaults
// when either duration is non-positive (5s per-unit, 1.5s global).
func NewNotificationThrottle(perUnitCooldown, globalMinSpacing time.Duration) *NotificationThrottle {
	if perUnitCooldown <= 0 {
		perUnitCooldown = defaultUnitCooldown
	}
	if globalMinSpacing <= 0 {
		globalMinSpacing = defaultGlobalMinSpacing
	}
	return &NotificationThrottle{
		perUnitCooldown:  perUnitCooldown,
		globalMinSpacing: globalMinSpacing,
		perUnit:          make(map[string]time.Time),
	}
}

// Allow reports whether a notification for unitKey may be emitted right now.
func (t *NotificationThrottle) Allow(unitKey string) bool {
	return t.AllowAt(unitKey, time.Now())
}

// AllowAt reports whether a notification for unitKey may be emitted at timestamp now.
func (t *NotificationThrottle) AllowAt(unitKey string, now time.Time) bool {
	if t == nil {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.lastGlobal.IsZero() && now.Sub(t.lastGlobal) < t.globalMinSpacing {
		return false
	}

	key := strings.TrimSpace(unitKey)
	if key != "" {
		if prev, ok := t.perUnit[key]; ok && now.Sub(prev) < t.perUnitCooldown {
			return false
		}
	}

	t.lastGlobal = now
	if key != "" {
		if len(t.perUnit) >= maxTrackedThrottleUnits {
			for k, ts := range t.perUnit {
				if now.Sub(ts) >= t.perUnitCooldown {
					delete(t.perUnit, k)
				}
			}
		}
		t.perUnit[key] = now
	}
	return true
}

func normalizeNotifyLang(raw string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case lower == "" || lower == "ja" || strings.HasPrefix(lower, "ja-"):
		return "ja"
	case lower == "zh" || strings.HasPrefix(lower, "zh-"):
		return "zh"
	default:
		return "en"
	}
}

func sanitizeNotifyText(raw string) string {
	if raw == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw))
	prevSpace := false
	for _, r := range raw {
		if r == 0 || (unicode.IsControl(r) && !unicode.IsSpace(r)) {
			continue
		}
		if unicode.IsSpace(r) {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	return strings.TrimSpace(b.String())
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		return "…"
	}
	return strings.TrimRightFunc(string(runes[:maxRunes-1]), unicode.IsSpace) + "…"
}
