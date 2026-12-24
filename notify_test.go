package main

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	syncmgr "mattermost-helper/internal/sync"
)

func TestFormatNotification_LocalizedTitlesAndSanitization(t *testing.T) {
	tests := []struct {
		name      string
		lang      string
		ev        syncmgr.NotificationEvent
		wantTitle string
		wantBody  string
	}{
		{
			name: "VIP (high priority) channel mention in English",
			lang: "en",
			ev: syncmgr.NotificationEvent{
				UnitKey:     "thread:abc123",
				ChannelName: "Platform Infra",
				SenderName:  "Bob Smith",
				Priority:    "high",
				TriggerKind: "mention",
				Body:        "Please review\n\tthe rollout\x00 plan asap",
			},
			wantTitle: "[VIP] Bob Smith · #Platform Infra",
			wantBody:  "Please review the rollout plan asap",
		},
		{
			name: "DM in Japanese",
			lang: "ja",
			ev: syncmgr.NotificationEvent{
				UnitKey:     "dm:chan1",
				SenderName:  "Alice Wang",
				TriggerKind: "dm",
				Body:        "確認をお願いします！",
			},
			wantTitle: "Alice Wang · DM",
			wantBody:  "確認をお願いします！",
		},
		{
			name: "DM in Chinese with empty body fallback",
			lang: "zh",
			ev: syncmgr.NotificationEvent{
				UnitKey:     "dm:chan2",
				SenderName:  "王小明",
				TriggerKind: "dm",
				Body:        "   \n\t  ",
			},
			wantTitle: "王小明 · 私信",
			wantBody:  "收到一条新消息",
		},
		{
			name: "Empty lang defaults to Japanese fallback body",
			lang: "",
			ev: syncmgr.NotificationEvent{
				UnitKey:     "thread:xyz",
				ChannelName: "#alerts",
				SenderName:  "Kenji",
				Body:        "",
			},
			wantTitle: "Kenji · #alerts",
			wantBody:  "新しいメッセージが届きました",
		},
		{
			name: "Group message omits leading hash",
			lang: "en",
			ev: syncmgr.NotificationEvent{
				UnitKey:     "gm:group1",
				ChannelName: "Alice, Bob",
				SenderName:  "Alice",
				TriggerKind: "gm",
				Body:        "Sync at 3pm?",
			},
			wantTitle: "Alice · Alice, Bob",
			wantBody:  "Sync at 3pm?",
		},
		{
			name: "Fallback title when sender and channel missing",
			lang: "en",
			ev: syncmgr.NotificationEvent{
				UnitKey: "thread:empty",
				Body:    "",
			},
			wantTitle: "Mattermost Helper",
			wantBody:  "New message received",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotTitle, gotBody := FormatNotification(tc.lang, tc.ev)
			if gotTitle != tc.wantTitle {
				t.Fatalf("title = %q, want %q", gotTitle, tc.wantTitle)
			}
			if gotBody != tc.wantBody {
				t.Fatalf("body = %q, want %q", gotBody, tc.wantBody)
			}
		})
	}
}

func TestFormatNotification_RuneSafeTruncation(t *testing.T) {
	// Long multibyte Japanese + emoji text must truncate on rune boundary with ellipsis.
	longBody := strings.Repeat("重要なお知らせ🚀", 40) // 320 runes
	longSender := strings.Repeat("田中太郎", 25)      // 100 runes

	title, body := FormatNotification("ja", syncmgr.NotificationEvent{
		UnitKey:     "thread:long1",
		SenderName:  longSender,
		ChannelName: "platform-infra",
		Priority:    "vip",
		Body:        longBody,
	})

	if !utf8.ValidString(title) || !utf8.ValidString(body) {
		t.Fatalf("truncated output is not valid UTF-8: title=%q body=%q", title, body)
	}
	if n := utf8.RuneCountInString(title); n > maxNotifyTitleRunes {
		t.Fatalf("title rune count = %d, want <= %d", n, maxNotifyTitleRunes)
	}
	if !strings.HasSuffix(title, "…") {
		t.Fatalf("expected truncated title to end with ellipsis, got %q", title)
	}
	if n := utf8.RuneCountInString(body); n > maxNotifyBodyRunes {
		t.Fatalf("body rune count = %d, want <= %d", n, maxNotifyBodyRunes)
	}
	if !strings.HasSuffix(body, "…") {
		t.Fatalf("expected truncated body to end with ellipsis, got %q", body)
	}
}

func TestNotificationThrottle_GlobalAndPerUnitCooldown(t *testing.T) {
	th := NewNotificationThrottle(5*time.Second, 1500*time.Millisecond)
	t0 := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	// 1. First notification for unit A passes.
	if !th.AllowAt("dm:alice", t0) {
		t.Fatal("first notification for dm:alice should be allowed")
	}

	// 2. Different unit within global spacing (1.0s < 1.5s) is suppressed.
	if th.AllowAt("thread:b", t0.Add(1*time.Second)) {
		t.Fatal("notification within global spacing should be throttled")
	}

	// 3. Different unit after global spacing (1.5s) is allowed.
	if !th.AllowAt("thread:b", t0.Add(1500*time.Millisecond)) {
		t.Fatal("different unit after global spacing should be allowed")
	}

	// 4. Same unit dm:alice after global spacing (3.5s) but before per-unit cooldown (5.0s) is suppressed.
	if th.AllowAt("dm:alice", t0.Add(3500*time.Millisecond)) {
		t.Fatal("dm:alice within 5s per-unit cooldown should be throttled")
	}

	// 5. Same unit dm:alice at t0+5s (3.5s after thread:b >= 1.5s global, and 5s after dm:alice) is allowed.
	if !th.AllowAt("dm:alice", t0.Add(5*time.Second)) {
		t.Fatal("dm:alice after both per-unit and global cooldowns should be allowed")
	}

	// 6. Suppressed call must not extend the cooldown window.
	if th.AllowAt("thread:b", t0.Add(5500*time.Millisecond)) {
		t.Fatal("thread:b within global spacing of dm:alice should be throttled")
	}
	if !th.AllowAt("thread:b", t0.Add(6500*time.Millisecond)) {
		t.Fatal("thread:b should pass once 1.5s global and 5s per-unit windows elapse")
	}
}

func TestResolveBuildInfoFormatsDateTimeAndCommit(t *testing.T) {
	ver, commit, builtAt := resolveBuildInfo("2991169", "2026-12-24T01:05:30Z")
	if commit != "2991169" || builtAt != "2026-12-24T01:05:30Z" {
		t.Fatalf("unexpected commit=%q builtAt=%q", commit, builtAt)
	}
	if !strings.HasPrefix(ver, "v2026.12.24-") || !strings.HasSuffix(ver, " (2991169)") {
		t.Fatalf("unexpected formatted version %q", ver)
	}

	verOnlyTime, commitDev, _ := resolveBuildInfo("dev", "2026-12-24T01:05:00Z")
	if commitDev != "dev" || strings.Contains(verOnlyTime, "(dev)") || !strings.HasPrefix(verOnlyTime, "v2026.12.24-") {
		t.Fatalf("unexpected dev-timed version=%q commit=%q", verOnlyTime, commitDev)
	}

	verCommitOnly, _, _ := resolveBuildInfo("v0.3.0", "not-a-timestamp")
	if verCommitOnly != "v0.3.0" {
		t.Fatalf("expected commit fallback v0.3.0, got %q", verCommitOnly)
	}
}
