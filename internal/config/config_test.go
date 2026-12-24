package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func clearEnvKeys(t *testing.T, keys ...string) {
	t.Helper()
	for _, k := range keys {
		orig, had := os.LookupEnv(k)
		_ = os.Unsetenv(k)
		t.Cleanup(func() {
			if had {
				_ = os.Setenv(k, orig)
			} else {
				_ = os.Unsetenv(k)
			}
		})
	}
}

func TestLoadDotEnv(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	content := "\uFEFF# Comment line\n" +
		"\n" +
		"MM_TEST_A=plain_value\n" +
		"export MM_TEST_B=\"quoted\\nvalue\"\n" +
		"MM_TEST_C='single # not comment'\n" +
		"MM_TEST_D=unquoted # inline comment\n" +
		"MM_TEST_E=https://mm.example.com/#frag\n" +
		"MM_TEST_EXISTING=from_file\n"
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	clearEnvKeys(t, "MM_TEST_A", "MM_TEST_B", "MM_TEST_C", "MM_TEST_D", "MM_TEST_E", "MM_TEST_EXISTING")
	t.Setenv("MM_TEST_EXISTING", "from_os")

	// Missing files should be ignored without error.
	if err := LoadDotEnv(filepath.Join(dir, "does-not-exist.env"), envPath); err != nil {
		t.Fatalf("LoadDotEnv failed: %v", err)
	}

	cases := map[string]string{
		"MM_TEST_A":        "plain_value",
		"MM_TEST_B":        "quoted\nvalue",
		"MM_TEST_C":        "single # not comment",
		"MM_TEST_D":        "unquoted",
		"MM_TEST_E":        "https://mm.example.com/#frag",
		"MM_TEST_EXISTING": "from_os",
	}
	for k, want := range cases {
		if got := os.Getenv(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
}

func TestLoadEnvDefaultsAndRedaction(t *testing.T) {
	clearEnvKeys(t, "MM_URL", "MM_TOKEN", "MM_DATA_DIR", "MM_HOST", "MM_PORT", "MM_DEMO", "MM_VERIFY_SSL")

	cfg := LoadEnv()
	if cfg.MMURL != "" || cfg.MMToken != "" || cfg.DataDir != "./data" ||
		cfg.Host != "127.0.0.1" || cfg.Port != 8787 || cfg.PortExplicit ||
		cfg.DemoMode || !cfg.VerifySSL {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}

	t.Setenv("MM_URL", " https://mm.example.com/// ")
	t.Setenv("MM_TOKEN", " pat-super-secret-xyz ")
	t.Setenv("MM_DATA_DIR", "/tmp/mm-data")
	t.Setenv("MM_HOST", "0.0.0.0")
	t.Setenv("MM_PORT", "9090")
	t.Setenv("MM_DEMO", "YES")
	t.Setenv("MM_VERIFY_SSL", "false")

	cfg = LoadEnv()
	if cfg.MMURL != "https://mm.example.com" {
		t.Errorf("MMURL = %q", cfg.MMURL)
	}
	if cfg.MMToken != "pat-super-secret-xyz" {
		t.Errorf("MMToken = %q", cfg.MMToken)
	}
	if cfg.DataDir != "/tmp/mm-data" || cfg.Host != "0.0.0.0" || cfg.Port != 9090 || !cfg.PortExplicit || !cfg.DemoMode || cfg.VerifySSL {
		t.Errorf("unexpected custom env config: %+v", cfg)
	}

	for _, formatted := range []string{
		cfg.String(),
		cfg.GoString(),
		fmt.Sprintf("%v", cfg),
		fmt.Sprintf("%+v", cfg),
		fmt.Sprintf("%#v", cfg),
		fmt.Sprintf("%v", &cfg),
	} {
		if strings.Contains(formatted, "pat-super-secret-xyz") {
			t.Fatalf("token leaked in formatted output: %s", formatted)
		}
		if !strings.Contains(formatted, "[REDACTED]") {
			t.Fatalf("expected [REDACTED] in formatted output: %s", formatted)
		}
	}
}

func TestLoadEnvDemoBooleans(t *testing.T) {
	for _, raw := range []string{"1", "true", "True", "yes", "YES"} {
		t.Setenv("MM_DEMO", raw)
		if !LoadEnv().DemoMode {
			t.Errorf("MM_DEMO=%q should be true", raw)
		}
	}
	for _, raw := range []string{"0", "false", "no", ""} {
		t.Setenv("MM_DEMO", raw)
		if LoadEnv().DemoMode {
			t.Errorf("MM_DEMO=%q should be false", raw)
		}
	}
}

func TestConnectionStore(t *testing.T) {
	dir := t.TempDir()
	cs := NewConnectionStore(dir)

	// Missing file -> falls back to env or none.
	_, exists, err := cs.Load()
	if err != nil || exists {
		t.Fatalf("Load missing: exists=%v err=%v", exists, err)
	}

	emptyEnv := EnvConfig{VerifySSL: true}
	if r := cs.Resolve(emptyEnv); r.Source != "none" || r.IsConfigured() || !r.VerifySSL {
		t.Fatalf("unexpected empty resolve: %+v", r)
	}
	if v := cs.PublicView(emptyEnv); v.Source != "none" || v.HasToken || v.TokenHint != "" {
		t.Fatalf("unexpected empty view: %+v", v)
	}

	envWithPAT := EnvConfig{
		MMURL:     "https://env.example.com/",
		MMToken:   "env-token-9876",
		VerifySSL: true,
	}
	rEnv := cs.Resolve(envWithPAT)
	if rEnv.Source != "env" || rEnv.MMURL != "https://env.example.com" || rEnv.MMToken != "env-token-9876" || !rEnv.IsConfigured() {
		t.Fatalf("unexpected env resolve: %+v", rEnv)
	}
	vEnv := cs.PublicView(envWithPAT)
	if vEnv.Source != "env" || !vEnv.HasToken || vEnv.TokenHint != "••••9876" {
		t.Fatalf("unexpected env view: %+v", vEnv)
	}

	// Invalid URLs (including embedded userinfo and control characters) must be rejected.
	for _, bad := range []string{
		"ftp://example.com",
		"javascript:alert(1)",
		"not-a-url",
		"https://",
		"https://ex ample.com",
		"https://user:pass@example.com",
		"https://example.com/\x00bad",
	} {
		if _, err := cs.Save(bad, "tok-12345", false, true); err == nil {
			t.Errorf("expected error for invalid URL %q", bad)
		}
	}

	// Save valid connection -> overrides env and writes 0600 atomically.
	saved, err := cs.Save("https://ui.example.com///", "ui-pat-abcd", false, false)
	if err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	if saved.MMURL != "https://ui.example.com" || saved.MMToken != "ui-pat-abcd" || saved.VerifySSL == nil || *saved.VerifySSL {
		t.Fatalf("unexpected saved connection: %+v", saved)
	}
	if strings.Contains(saved.String(), "ui-pat-abcd") {
		t.Fatalf("ConnectionFile.String leaked token: %s", saved.String())
	}

	// Verify 0600 file permissions on Unix and no stray temp files.
	if runtime.GOOS != "windows" {
		info, err := os.Stat(cs.Path())
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("connection.json perm = %o, want 0600", perm)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "connection.json" {
		t.Errorf("unexpected files in dir: %v", entries)
	}

	// UI settings take precedence over env.
	rUI := cs.Resolve(envWithPAT)
	if rUI.Source != "settings" || rUI.MMURL != "https://ui.example.com" || rUI.MMToken != "ui-pat-abcd" || rUI.VerifySSL {
		t.Fatalf("unexpected ui resolve: %+v", rUI)
	}
	if strings.Contains(rUI.String(), "ui-pat-abcd") {
		t.Fatalf("ResolvedConnection.String leaked token: %s", rUI.String())
	}

	// Saving with empty token and clearToken=false on the SAME origin preserves existing token.
	saved2, err := cs.Save("HTTPS://UI.EXAMPLE.COM:443/subpath", "", false, true)
	if err != nil {
		t.Fatalf("Save preserve token on same origin failed: %v", err)
	}
	if saved2.MMURL != "https://UI.EXAMPLE.COM:443/subpath" || saved2.MMToken != "ui-pat-abcd" || !*saved2.VerifySSL {
		t.Fatalf("expected token preserved on same origin, got %+v", saved2)
	}

	// Changing to a DIFFERENT origin without supplying a new token MUST NOT carry the old PAT!
	savedCross, err := cs.Save("https://attacker.example.com", "", false, true)
	if err != nil {
		t.Fatalf("Save cross-origin URL failed: %v", err)
	}
	if savedCross.MMToken != "" {
		t.Fatalf("cross-origin URL change leaked old token: %q", savedCross.MMToken)
	}

	// Restore token on ui2.example.com for remaining PublicView/clearToken assertions.
	if _, err := cs.Save("https://ui2.example.com", "ui-pat-abcd", false, true); err != nil {
		t.Fatalf("Save ui2 token failed: %v", err)
	}

	// PublicView never exposes raw token.
	view := cs.PublicView(envWithPAT)
	rawJSON, _ := json.Marshal(view)
	if strings.Contains(string(rawJSON), "ui-pat-abcd") || strings.Contains(string(rawJSON), "env-token") {
		t.Fatalf("PublicView JSON leaked token: %s", rawJSON)
	}
	if !view.HasToken || view.TokenHint != "••••abcd" || view.Source != "settings" || !view.VerifySSL {
		t.Fatalf("unexpected PublicView: %+v", view)
	}

	// Short token hint must not reveal full token.
	if got := MaskToken("1234"); got != "••••" {
		t.Errorf("MaskToken(1234) = %q, want ••••", got)
	}
	if got := MaskToken(""); got != "" {
		t.Errorf("MaskToken('') = %q, want empty", got)
	}

	// Saving with clearToken=true clears the token without falling back to env.
	saved3, err := cs.Save("https://ui2.example.com", "", true, true)
	if err != nil {
		t.Fatalf("Save clearToken failed: %v", err)
	}
	if saved3.MMToken != "" {
		t.Fatalf("expected cleared token, got %q", saved3.MMToken)
	}
	rCleared := cs.Resolve(envWithPAT)
	if rCleared.Source != "settings" || rCleared.MMToken != "" || rCleared.IsConfigured() {
		t.Fatalf("expected cleared UI settings without env fallback, got %+v", rCleared)
	}

	// Clearing both URL and token reports source "none".
	if _, err := cs.Save("", "", true, true); err != nil {
		t.Fatalf("Save empty failed: %v", err)
	}
	if rNone := cs.Resolve(envWithPAT); rNone.Source != "none" || rNone.IsConfigured() {
		t.Fatalf("expected source none when both cleared, got %+v", rNone)
	}
}

func TestEmojiRuleValidation(t *testing.T) {
	rule, err := EmojiRule{
		Emoji:       " :PushPin: ",
		Action:      "TASK",
		Priority:    "HIGH",
		Tag:         " ops ",
		SnoozeHours: 8,
	}.Validate()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rule.Emoji != "pushpin" || rule.Action != "task" || rule.Priority != "high" || rule.Tag != "ops" || rule.SnoozeHours != 8 {
		t.Fatalf("unexpected normalized rule: %+v", rule)
	}

	plus, err := NewEmojiRule(":+1:", "done").Validate()
	if err != nil || plus.Emoji != "+1" {
		t.Fatalf("expected +1 valid, got %+v err=%v", plus, err)
	}

	for _, action := range ValidEmojiActions {
		if _, err := NewEmojiRule("star", action).Validate(); err != nil {
			t.Errorf("action %q should be valid: %v", action, err)
		}
	}

	badRules := []EmojiRule{
		NewEmojiRule(":::", "task"),
		NewEmojiRule("bad emoji!", "task"),
		NewEmojiRule("pushpin", "archive_forever"),
		{Emoji: "", ReplyKeywords: []string{"  ", ""}, Action: "task", Priority: "normal", SnoozeHours: 4},
		{Emoji: "bad emoji!", ReplyKeywords: []string{"我看下"}, Action: "task", Priority: "normal", SnoozeHours: 4},
		{Emoji: "pushpin", Action: "task", Priority: "urgent", SnoozeHours: 4},
		{Emoji: "alarm_clock", Action: "snooze", Priority: "normal", SnoozeHours: 0},
		{Emoji: "alarm_clock", Action: "snooze", Priority: "normal", SnoozeHours: 999},
	}
	for _, br := range badRules {
		if _, err := br.Validate(); err == nil {
			t.Errorf("expected validation error for %+v", br)
		}
	}

	// Keyword-only rule (empty Emoji) is valid.
	kwOnly, err := EmojiRule{
		Emoji:         "   ",
		ReplyKeywords: []string{" 我看下 ", "", "on it"},
		Action:        "task",
		Priority:      "normal",
		Tag:           "follow-up",
		SnoozeHours:   4,
	}.Validate()
	if err != nil {
		t.Fatalf("keyword-only rule should be valid: %v", err)
	}
	if kwOnly.Emoji != "" || !reflect.DeepEqual(kwOnly.ReplyKeywords, []string{"我看下", "on it"}) {
		t.Fatalf("unexpected keyword-only rule: %+v", kwOnly)
	}

	// Emoji-only rule has non-nil empty ReplyKeywords slice.
	emojiOnly, err := EmojiRule{
		Emoji:       "rocket",
		Action:      "task",
		Priority:    "high",
		SnoozeHours: 4,
	}.Validate()
	if err != nil {
		t.Fatalf("emoji-only rule should be valid: %v", err)
	}
	if emojiOnly.ReplyKeywords == nil || len(emojiOnly.ReplyKeywords) != 0 {
		t.Fatalf("expected non-nil empty ReplyKeywords, got %#v", emojiOnly.ReplyKeywords)
	}

	// Unified Emoji + ReplyKeywords OR rule.
	both, err := EmojiRule{
		Emoji:         ":hourglass_flowing_sand:",
		ReplyKeywords: []string{"麻烦确认", " お願いします "},
		Action:        "waiting",
		Priority:      "normal",
		SnoozeHours:   4,
	}.Validate()
	if err != nil {
		t.Fatalf("emoji+keyword rule should be valid: %v", err)
	}
	if both.Emoji != "hourglass_flowing_sand" || !reflect.DeepEqual(both.ReplyKeywords, []string{"麻烦确认", "お願いします"}) {
		t.Fatalf("unexpected unified rule: %+v", both)
	}
}

func TestUserSettingsJSONAndStore(t *testing.T) {
	defaults := DefaultUserSettings()
	if len(defaults.EmojiRules) != 4 || !defaults.TrackOutgoingWaiting || !defaults.IgnoreBots ||
		defaults.WaitingTimeoutHours != 24 || defaults.FYIAutoArchiveDays != 3 ||
		defaults.DefaultSnoozeHours != 4 || defaults.InitialLookbackHours != 72 ||
		defaults.DoneRetentionDays != 30 || !defaults.NotificationsEnabled ||
		defaults.MutedUsers == nil || len(defaults.MutedUsers) != 0 ||
		defaults.Language != "ja" {
		t.Fatalf("unexpected defaults: %+v", defaults)
	}
	wantDefaultRules := []EmojiRule{
		{Emoji: "pushpin", ReplyKeywords: []string{"我看下", "確認します"}, Action: "task", Priority: "normal", Tag: "", SnoozeHours: 4},
		{Emoji: "hourglass_flowing_sand", ReplyKeywords: []string{"麻烦确认", "お願いします"}, Action: "waiting", Priority: "normal", Tag: "", SnoozeHours: 4},
		{Emoji: "alarm_clock", ReplyKeywords: []string{"明天再看", "明日確認"}, Action: "snooze", Priority: "normal", Tag: "", SnoozeHours: 4},
		{Emoji: "white_check_mark", ReplyKeywords: []string{}, Action: "done", Priority: "normal", Tag: "", SnoozeHours: 4},
	}
	if !reflect.DeepEqual(defaults.EmojiRules, wantDefaultRules) {
		t.Fatalf("default emoji rules mismatch:\ngot:  %+v\nwant: %+v", defaults.EmojiRules, wantDefaultRules)
	}

	// Legacy v0.1/v0.2 settings JSON without v0.3 fields loads cleanly with defaults.
	var legacy UserSettings
	if err := json.Unmarshal([]byte(`{
		"emoji_rules": [{"emoji": "pushpin", "action": "task"}],
		"vip_users": ["boss"]
	}`), &legacy); err != nil {
		t.Fatalf("legacy unmarshal failed: %v", err)
	}
	if !legacy.TrackOutgoingWaiting || len(legacy.EmojiRules) != 1 || legacy.EmojiRules[0].ReplyKeywords == nil || len(legacy.EmojiRules[0].ReplyKeywords) != 0 ||
		legacy.InitialLookbackHours != DefaultInitialLookbackHours ||
		legacy.DoneRetentionDays != DefaultDoneRetentionDays ||
		!legacy.NotificationsEnabled ||
		legacy.MutedUsers == nil || len(legacy.MutedUsers) != 0 ||
		legacy.Language != "ja" {
		t.Fatalf("unexpected legacy unmarshal: %+v", legacy)
	}

	// Legacy explicit empty language "" remains accepted for backward compatibility.
	var legacyEmptyLang UserSettings
	if err := json.Unmarshal([]byte(`{"language": ""}`), &legacyEmptyLang); err != nil {
		t.Fatalf("legacy empty language unmarshal failed: %v", err)
	}
	if legacyEmptyLang.Language != "" {
		t.Fatalf("expected empty language preserved, got %q", legacyEmptyLang.Language)
	}

	// Explicit false booleans, 0 done_retention_days (keep forever), and boundary values are honored.
	var disabledOutgoing UserSettings
	if err := json.Unmarshal([]byte(`{
		"track_outgoing_waiting": false,
		"notifications_enabled": false,
		"muted_users": [" @spam ", "", "noisy"],
		"initial_lookback_hours": 720,
		"done_retention_days": 0
	}`), &disabledOutgoing); err != nil {
		t.Fatalf("explicit v0.3 settings unmarshal failed: %v", err)
	}
	if disabledOutgoing.TrackOutgoingWaiting || disabledOutgoing.NotificationsEnabled ||
		disabledOutgoing.InitialLookbackHours != 720 || disabledOutgoing.DoneRetentionDays != 0 ||
		!reflect.DeepEqual(disabledOutgoing.MutedUsers, []string{"@spam", "noisy"}) {
		t.Fatalf("unexpected v0.3 unmarshal: %+v", disabledOutgoing)
	}
	var minMax UserSettings
	if err := json.Unmarshal([]byte(`{"initial_lookback_hours": 1, "done_retention_days": 3650}`), &minMax); err != nil {
		t.Fatalf("boundary values failed: %v", err)
	}
	if minMax.InitialLookbackHours != 1 || minMax.DoneRetentionDays != 3650 {
		t.Fatalf("unexpected boundary settings: %+v", minMax)
	}

	// JSON roundtrip
	data, err := json.Marshal(defaults)
	if err != nil {
		t.Fatal(err)
	}
	var roundtrip UserSettings
	if err := json.Unmarshal(data, &roundtrip); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(roundtrip, defaults) {
		t.Fatalf("roundtrip mismatch:\ngot:  %+v\nwant: %+v", roundtrip, defaults)
	}

	// Partial JSON keeps defaults for omitted keys, respects empty array overrides, and trims strings.
	var partial UserSettings
	if err := json.Unmarshal([]byte(`{
		"emoji_rules": [],
		"vip_users": [" alice ", "", "bob"],
		"waiting_timeout_hours": 12,
		"language": "JA"
	}`), &partial); err != nil {
		t.Fatalf("partial unmarshal failed: %v", err)
	}
	if len(partial.EmojiRules) != 0 {
		t.Errorf("expected empty emoji_rules, got %+v", partial.EmojiRules)
	}
	if !reflect.DeepEqual(partial.VIPUsers, []string{"alice", "bob"}) {
		t.Errorf("vip_users = %+v", partial.VIPUsers)
	}
	if partial.WaitingTimeoutHours != 12 || partial.FYIAutoArchiveDays != 3 || partial.Language != "ja" {
		t.Errorf("unexpected partial settings: %+v", partial)
	}
	if !reflect.DeepEqual(partial.PoliteClosings, DefaultPoliteClosings) {
		t.Errorf("expected default polite closings preserved")
	}

	// Invalid JSON payloads must fail.
	badPayloads := []string{
		`[]`,
		`{"waiting_timeout_hours": 0}`,
		`{"waiting_timeout_hours": 5000}`,
		`{"fyi_auto_archive_days": 0}`,
		`{"default_snooze_hours": 0}`,
		`{"initial_lookback_hours": 0}`,
		`{"initial_lookback_hours": -5}`,
		`{"initial_lookback_hours": 721}`,
		`{"done_retention_days": -1}`,
		`{"done_retention_days": 3651}`,
		`{"notifications_enabled": "yes"}`,
		`{"muted_users": "alice"}`,
		`{"ignore_bots": "yes"}`,
		`{"vip_users": "alice"}`,
		`{"language": "fr"}`,
		`{"emoji_rules": [{"emoji": "alarm_clock", "action": "snooze", "snooze_hours": 0}]}`,
	}
	for _, payload := range badPayloads {
		var u UserSettings
		if err := json.Unmarshal([]byte(payload), &u); err == nil {
			t.Errorf("expected error for payload %s", payload)
		}
	}

	// SettingsStore atomic create & persist.
	dir := filepath.Join(t.TempDir(), "cfg")
	ss := NewSettingsStore(dir)
	if _, err := os.Stat(ss.Path()); !os.IsNotExist(err) {
		t.Fatalf("expected settings.json not to exist yet")
	}

	loaded := ss.Load()
	if _, err := os.Stat(ss.Path()); err != nil {
		t.Fatalf("expected settings.json created on Load: %v", err)
	}
	if len(loaded.EmojiRules) != 4 {
		t.Fatalf("expected 4 default rules, got %d", len(loaded.EmojiRules))
	}

	updated := DefaultUserSettings()
	updated.EmojiRules = []EmojiRule{{Emoji: ":fire:", Action: "task", Priority: "high", Tag: "urgent", SnoozeHours: 4}}
	updated.VIPUsers = []string{"ceo"}
	updated.VIPChannels = []string{"incidents"}
	updated.MutedChannels = []string{"random"}
	updated.MutedUsers = []string{"spam-bot"}
	updated.IgnoreBots = false
	updated.Keywords = []string{"outage", "P0"}
	updated.WaitingTimeoutHours = 48
	updated.FYIAutoArchiveDays = 7
	updated.DefaultSnoozeHours = 2
	updated.InitialLookbackHours = 168
	updated.DoneRetentionDays = 14
	updated.NotificationsEnabled = false
	updated.Language = "zh"

	saved, err := ss.Save(updated)
	if err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	if saved.EmojiRules[0].Emoji != "fire" || saved.Language != "zh" {
		t.Fatalf("unexpected saved settings: %+v", saved)
	}

	reloaded := ss.Load()
	if !reflect.DeepEqual(reloaded, saved) {
		t.Fatalf("reloaded mismatch:\ngot:  %+v\nwant: %+v", reloaded, saved)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "settings.json" {
		t.Errorf("atomic write left unexpected files: %v", entries)
	}
}

func TestConfigEdgeCasesAndConcurrency(t *testing.T) {
	// Invalid MM_PORT falls back to default 8787 with PortExplicit=false.
	for _, badPort := range []string{"abc", "-1", "70000"} {
		t.Setenv("MM_PORT", badPort)
		cfg := LoadEnv()
		if cfg.Port != DefaultPort || cfg.PortExplicit {
			t.Errorf("MM_PORT=%q -> Port=%d PortExplicit=%v, want default/false", badPort, cfg.Port, cfg.PortExplicit)
		}
	}
	// Explicit MM_PORT=0 is accepted.
	t.Setenv("MM_PORT", "0")
	if cfg := LoadEnv(); cfg.Port != 0 || !cfg.PortExplicit {
		t.Errorf("MM_PORT=0 -> Port=%d PortExplicit=%v, want 0/true", cfg.Port, cfg.PortExplicit)
	}

	// Empty slices marshal as JSON [] (never null).
	raw, err := json.Marshal(DefaultUserSettings())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), ":null") {
		t.Fatalf("DefaultUserSettings JSON contains null: %s", raw)
	}

	// Corrupt settings.json gracefully falls back to defaults on Load.
	dir := t.TempDir()
	ss := NewSettingsStore(dir)
	if err := os.WriteFile(ss.Path(), []byte("{not-json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if loaded := ss.Load(); len(loaded.EmojiRules) != 4 {
		t.Fatalf("expected default settings on corrupt JSON, got %+v", loaded)
	}

	// Concurrent access to ConnectionStore and SettingsStore.
	cs := NewConnectionStore(dir)
	env := EnvConfig{VerifySSL: true}
	done := make(chan struct{})
	for i := 0; i < 6; i++ {
		go func(n int) {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 10; j++ {
				_, _ = cs.Save("https://mm.example.com", fmt.Sprintf("tok-%d-%d-9999", n, j), false, true)
				_ = cs.Resolve(env)
				_ = cs.PublicView(env)
				_ = ss.Load()
			}
		}(i)
	}
	for i := 0; i < 6; i++ {
		<-done
	}
}

func TestLoadUserAliases(t *testing.T) {
	// Blank dir or missing file returns empty map without error.
	if m, err := LoadUserAliases(""); err != nil || len(m) != 0 {
		t.Fatalf("empty dir: m=%v err=%v", m, err)
	}
	dir := t.TempDir()
	if m, err := LoadUserAliases(dir); err != nil || len(m) != 0 {
		t.Fatalf("missing file: m=%v err=%v", m, err)
	}

	content := "\uFEFF# User ID to display name mappings\r\n" +
		"\r\n" +
		"nts03174,张三\r\n" +
		"@NTS03984，李四\n" +
		"zxd00248\t王五\n" +
		"\"zxd00475\",\"田中 太郎\"\n" +
		"nts03174,张三(覆盖)\n" +
		"malformed_no_delimiter\n" +
		",missing_user\n" +
		"missing_name,\n"
	if err := os.WriteFile(filepath.Join(dir, UserAliasesFilename), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := LoadUserAliases(dir)
	if err != nil {
		t.Fatalf("LoadUserAliases failed: %v", err)
	}
	want := map[string]string{
		"nts03174": "张三(覆盖)",
		"nts03984": "李四",
		"zxd00248": "王五",
		"zxd00475": "田中 太郎",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("LoadUserAliases mismatch:\ngot:  %#v\nwant: %#v", got, want)
	}
}
