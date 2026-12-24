package web

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mattermost-helper/internal/config"
	"mattermost-helper/internal/mm"
	"mattermost-helper/internal/store"
	syncmgr "mattermost-helper/internal/sync"
)

func TestBackfillEndpointValidationErrorsAndBroadcast(t *testing.T) {
	te := setupTestRouter(t, nil)

	ch, unsub := te.broadcaster.Subscribe()
	defer unsub()

	// Empty body defaults hours = 0.
	rec0 := doReq(t, te.handler, http.MethodPost, "/api/sync/backfill", nil)
	if rec0.Code != http.StatusOK {
		t.Fatalf("empty body backfill expected 200, got %d (%s)", rec0.Code, rec0.Body.String())
	}
	m0 := decodeMap(t, rec0)
	if m0["ok"] != true || m0["sync"] == nil || m0["result"] == nil {
		t.Fatalf("unexpected backfill 0 response: %+v", m0)
	}
	if len(te.sync.backfillCalls) != 1 || te.sync.backfillCalls[0] != 0 {
		t.Fatalf("expected Backfill(0) call, got %+v", te.sync.backfillCalls)
	}
	select {
	case msg := <-ch:
		if !strings.Contains(string(msg), `"reason":"backfill"`) {
			t.Fatalf("expected backfill SSE broadcast, got %s", string(msg))
		}
	case <-time.After(time.Second):
		t.Fatalf("expected SSE refresh broadcast after backfill")
	}

	// Explicit valid hours (48 and boundary 720).
	for _, hrs := range []int{48, 720} {
		rec := doReq(t, te.handler, http.MethodPost, "/api/sync/backfill", map[string]any{"hours": hrs})
		if rec.Code != http.StatusOK {
			t.Fatalf("backfill hours=%d expected 200, got %d (%s)", hrs, rec.Code, rec.Body.String())
		}
		if te.sync.backfillCalls[len(te.sync.backfillCalls)-1] != hrs {
			t.Fatalf("expected Backfill(%d), got %+v", hrs, te.sync.backfillCalls)
		}
	}

	// Invalid hours (<0, >720, malformed JSON) rejected with 400 without invoking sync.
	callsBefore := len(te.sync.backfillCalls)
	for _, bad := range []any{
		map[string]any{"hours": -1},
		map[string]any{"hours": 721},
		map[string]any{"hours": "not-a-number"},
	} {
		rec := doReq(t, te.handler, http.MethodPost, "/api/sync/backfill", bad)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %v, got %d (%s)", bad, rec.Code, rec.Body.String())
		}
	}
	badJSONReq := httptest.NewRequest(http.MethodPost, "/api/sync/backfill", strings.NewReader("{bad"))
	badJSONReq.Host = "127.0.0.1:8787"
	badJSONReq.Header.Set("Content-Type", "application/json")
	badJSONRec := httptest.NewRecorder()
	te.handler.ServeHTTP(badJSONRec, badJSONReq)
	if badJSONRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for malformed JSON, got %d", badJSONRec.Code)
	}
	if len(te.sync.backfillCalls) != callsBefore {
		t.Fatalf("invalid backfill requests must not invoke Sync.Backfill")
	}

	// Sync error mappings: ErrInvalidBackfillHours -> 400, ErrNotConnected -> 409, *mm.AuthError -> 401, other -> 502.
	errCases := []struct {
		name     string
		err      error
		wantCode int
	}{
		{"invalid hours", syncmgr.ErrInvalidBackfillHours, http.StatusBadRequest},
		{"not connected", syncmgr.ErrNotConnected, http.StatusConflict},
		{"auth error", &mm.AuthError{StatusCode: 401, Message: "expired token"}, http.StatusUnauthorized},
		{"upstream failure", errors.New("mattermost unavailable"), http.StatusBadGateway},
	}
	for _, tc := range errCases {
		te.sync.backfillFn = func(_ context.Context, _ int) (any, error) {
			return nil, tc.err
		}
		rec := doReq(t, te.handler, http.MethodPost, "/api/sync/backfill", map[string]any{"hours": 24})
		if rec.Code != tc.wantCode {
			t.Fatalf("%s: expected %d, got %d (%s)", tc.name, tc.wantCode, rec.Code, rec.Body.String())
		}
	}

	// Nil Sync controller -> 409.
	teNil := setupTestRouter(t, func(cfg *RouterConfig) { cfg.Sync = nil })
	recNil := doReq(t, teNil.handler, http.MethodPost, "/api/sync/backfill", map[string]any{"hours": 24})
	if recNil.Code != http.StatusConflict {
		t.Fatalf("expected 409 when Sync is nil, got %d", recNil.Code)
	}

	// CSRF (403) and non-JSON Content-Type (415) enforcement.
	sendCustom := func(target string, headers map[string]string, body string) *httptest.ResponseRecorder {
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req := httptest.NewRequest(http.MethodPost, target, r)
		req.Host = "127.0.0.1:8787"
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		te.handler.ServeHTTP(rec, req)
		return rec
	}

	csrfRec := sendCustom("/api/sync/backfill", map[string]string{
		"Sec-Fetch-Site": "cross-site",
		"Origin":         "https://evil.example.com",
		"Content-Type":   "application/json",
	}, `{"hours":12}`)
	if csrfRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 CSRF block on /api/sync/backfill, got %d", csrfRec.Code)
	}

	ctRec := sendCustom("/api/sync/backfill", map[string]string{
		"Content-Type": "text/plain",
	}, `{"hours":12}`)
	if ctRec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for text/plain on /api/sync/backfill, got %d", ctRec.Code)
	}
}

func TestBulkClearDoneEndpoint(t *testing.T) {
	te := setupTestRouter(t, nil)
	now := time.Now().UnixMilli()
	due := now + 24*3_600_000

	// Seed unprotected done item, protected done items (note, tag, due_at), and verify non-done items remain.
	doneItems := []store.Item{
		{
			UnitKey:        "thread:done-plain",
			State:          "done",
			TriggerKind:    "mention",
			ChannelID:      "ch-eng",
			ChannelName:    "engineering",
			ChannelType:    "O",
			SenderID:       "u-bob",
			SenderName:     "Bob",
			Preview:        "Plain done item",
			TriggerAt:      now - 7200_000,
			LastActivityAt: now - 7200_000,
		},
		{
			UnitKey:        "thread:done-protected",
			State:          "done",
			TriggerKind:    "mention",
			ChannelID:      "ch-eng",
			ChannelName:    "engineering",
			ChannelType:    "O",
			SenderID:       "u-alice",
			SenderName:     "Alice",
			Preview:        "Protected done item",
			Note:           "Important note",
			Tag:            "keep-tag",
			DueAt:          &due,
			TriggerAt:      now - 3600_000,
			LastActivityAt: now - 3600_000,
		},
	}
	for _, it := range doneItems {
		if _, err := te.db.UpsertItem(it); err != nil {
			t.Fatalf("seed %s: %v", it.UnitKey, err)
		}
		if err := te.db.AddMessage(store.Message{
			PostID:     "msg-" + it.UnitKey,
			UnitKey:    it.UnitKey,
			SenderID:   it.SenderID,
			SenderName: it.SenderName,
			Text:       it.Preview,
			CreateAt:   it.LastActivityAt,
		}); err != nil {
			t.Fatalf("seed msg %s: %v", it.UnitKey, err)
		}
	}

	// CSRF and 415 checks before clearing.
	reqCSRF := httptest.NewRequest(http.MethodPost, "/api/items/bulk-clear-done", nil)
	reqCSRF.Host = "127.0.0.1:8787"
	reqCSRF.Header.Set("Origin", "https://evil.example.com")
	recCSRF := httptest.NewRecorder()
	te.handler.ServeHTTP(recCSRF, reqCSRF)
	if recCSRF.Code != http.StatusForbidden {
		t.Fatalf("expected 403 CSRF on bulk-clear-done, got %d", recCSRF.Code)
	}

	req415 := httptest.NewRequest(http.MethodPost, "/api/items/bulk-clear-done", nil)
	req415.Host = "127.0.0.1:8787"
	req415.Header.Set("Content-Type", "text/plain")
	rec415 := httptest.NewRecorder()
	te.handler.ServeHTTP(rec415, req415)
	if rec415.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 on bulk-clear-done, got %d", rec415.Code)
	}

	ch, unsub := te.broadcaster.Subscribe()
	defer unsub()

	rec := doReq(t, te.handler, http.MethodPost, "/api/items/bulk-clear-done", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/items/bulk-clear-done expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var resp struct {
		Deleted int            `json:"deleted"`
		Counts  map[string]int `json:"counts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal bulk-clear-done: %v", err)
	}
	if resp.Deleted != 2 || resp.Counts["done"] != 0 || resp.Counts["reply"] != 1 || resp.Counts["fyi"] != 2 {
		t.Fatalf("unexpected bulk-clear-done response: %+v", resp)
	}

	select {
	case msg := <-ch:
		if !strings.Contains(string(msg), `"reason":"bulk_clear_done"`) {
			t.Fatalf("expected bulk_clear_done SSE event, got %s", string(msg))
		}
	case <-time.After(time.Second):
		t.Fatalf("expected SSE refresh broadcast after bulk-clear-done")
	}

	// Both unprotected & protected done items + messages must be deleted.
	for _, key := range []string{"thread:done-plain", "thread:done-protected"} {
		if item, _ := te.db.GetItem(key); item != nil {
			t.Fatalf("expected done item %s to be deleted", key)
		}
		if msgs, _ := te.db.ListMessages(key, 0); len(msgs) != 0 {
			t.Fatalf("expected messages for %s to be deleted, got %d", key, len(msgs))
		}
	}
	// Reply item must remain untouched.
	if item, _ := te.db.GetItem("dm:ch-alice"); item == nil {
		t.Fatalf("expected reply item dm:ch-alice to remain")
	}

	// Second call is cleanly idempotent.
	rec2 := doReq(t, te.handler, http.MethodPost, "/api/items/bulk-clear-done", nil)
	if rec2.Code != http.StatusOK {
		t.Fatalf("second bulk-clear-done expected 200, got %d", rec2.Code)
	}
	_ = json.Unmarshal(rec2.Body.Bytes(), &resp)
	if resp.Deleted != 0 {
		t.Fatalf("expected 0 deleted on second call, got %d", resp.Deleted)
	}
}

func TestDirectoryEndpointFiltering(t *testing.T) {
	te := setupTestRouter(t, nil)

	// Empty directory returns empty JSON arrays, never null.
	recEmpty := doReq(t, te.handler, http.MethodGet, "/api/directory", nil)
	if recEmpty.Code != http.StatusOK {
		t.Fatalf("GET /api/directory expected 200, got %d", recEmpty.Code)
	}
	if !strings.Contains(recEmpty.Body.String(), `"users":[]`) || !strings.Contains(recEmpty.Body.String(), `"channels":[]`) {
		t.Fatalf("expected non-null empty arrays in /api/directory, got %s", recEmpty.Body.String())
	}

	// Seed users (including one with blank username) and channels (O, P, D, G).
	_ = te.db.UpsertUser("u-bob", "bob", "Bob Smith")
	_ = te.db.UpsertUser("u-alice", "alice", "Alice Wang")
	_ = te.db.UpsertUser("u-blank", "   ", "No Username")

	_ = te.db.UpsertChannel(store.Channel{ID: "ch-pub", TeamName: "eng", Type: "O", Name: "platform-infra", DisplayName: "Platform Infra"})
	_ = te.db.UpsertChannel(store.Channel{ID: "ch-priv", TeamName: "eng", Type: "P", Name: "exec-alerts", DisplayName: "Exec Alerts"})
	_ = te.db.UpsertChannel(store.Channel{ID: "ch-dm", TeamName: "", Type: "D", Name: "u-me__u-alice", DisplayName: "alice"})
	_ = te.db.UpsertChannel(store.Channel{ID: "ch-gm", TeamName: "", Type: "G", Name: "gm-123", DisplayName: "alice, bob"})

	rec := doReq(t, te.handler, http.MethodGet, "/api/directory", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/directory expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var resp struct {
		Users    []directoryUser    `json:"users"`
		Channels []directoryChannel `json:"channels"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal directory: %v", err)
	}
	if len(resp.Users) != 2 || resp.Users[0].Username != "alice" || resp.Users[1].Username != "bob" {
		t.Fatalf("unexpected directory users: %+v", resp.Users)
	}
	if len(resp.Channels) != 2 {
		t.Fatalf("expected only O/P channels (excluding D/G), got %+v", resp.Channels)
	}
	for _, ch := range resp.Channels {
		if ch.Type == "D" || ch.Type == "G" {
			t.Fatalf("unexpected DM/GM channel in /api/directory: %+v", ch)
		}
		if ch.TeamName != "eng" || ch.Name == "" || ch.DisplayName == "" {
			t.Fatalf("incomplete channel metadata in /api/directory: %+v", ch)
		}
	}
}

func TestDirectoryUserAliasesMergeAndMentionContracts(t *testing.T) {
	te := setupTestRouter(t, func(cfg *RouterConfig) {
		// Also verify fallback to filepath.Dir(cfg.Settings.Path()) when Env.DataDir is empty.
		cfg.Env.DataDir = ""
	})
	_ = te.db.UpsertUser("u-nts1", "nts03174", "nts03174")
	_ = te.db.UpsertUser("u-alice", "alice", "Alice Cached")

	dataDir := filepath.Dir(te.settings.Path())
	aliasContent := "# local employee directory\n" +
		"nts03174,张三\n" +
		"@zxd00248,王五\n"
	if err := os.WriteFile(filepath.Join(dataDir, config.UserAliasesFilename), []byte(aliasContent), 0o600); err != nil {
		t.Fatalf("write aliases: %v", err)
	}

	rec := doReq(t, te.handler, http.MethodGet, "/api/directory", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/directory expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var resp struct {
		Users []directoryUser `json:"users"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal directory: %v", err)
	}
	if len(resp.Users) != 3 {
		t.Fatalf("expected 3 merged users, got %+v", resp.Users)
	}
	// Sorted by lowercase username: alice, nts03174 (overridden), zxd00248 (file-only).
	if resp.Users[0].Username != "alice" || resp.Users[0].DisplayName != "Alice Cached" ||
		resp.Users[1].Username != "nts03174" || resp.Users[1].ID != "u-nts1" || resp.Users[1].DisplayName != "张三" ||
		resp.Users[2].Username != "zxd00248" || resp.Users[2].ID != "" || resp.Users[2].DisplayName != "王五" {
		t.Fatalf("unexpected merged users: %+v", resp.Users)
	}

	// Frontend mention-resolution contract checks.
	mdBytes, err := fs.ReadFile(StaticFS, "static/markdown.js")
	if err != nil {
		t.Fatalf("read markdown.js: %v", err)
	}
	mdSrc := string(mdBytes)
	for _, want := range []string{`opts.resolveMention`, `span.setAttribute("data-tip", m[0])`} {
		if !strings.Contains(mdSrc, want) {
			t.Fatalf("markdown.js missing %q", want)
		}
	}

	appBytes, err := fs.ReadFile(StaticFS, "static/app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	appSrc := string(appBytes)
	for _, want := range []string{
		`resolveMention: resolveMentionName`,
		`formatPreviewMentions(item.preview || "")`,
		`userNameMap`,
		`loadDirectory();`,
	} {
		if !strings.Contains(appSrc, want) {
			t.Fatalf("app.js missing %q", want)
		}
	}
}

func TestV03SettingsFieldsAndValidation(t *testing.T) {
	te := setupTestRouter(t, nil)

	// Defaults: ja language, 72h lookback, 30d done retention, notifications enabled, empty muted_users.
	getRec := doReq(t, te.handler, http.MethodGet, "/api/settings", nil)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /api/settings expected 200, got %d", getRec.Code)
	}
	var defaults config.UserSettings
	if err := json.Unmarshal(getRec.Body.Bytes(), &defaults); err != nil {
		t.Fatalf("unmarshal default settings: %v", err)
	}
	if defaults.Language != "ja" ||
		defaults.InitialLookbackHours != config.DefaultInitialLookbackHours ||
		defaults.DoneRetentionDays != config.DefaultDoneRetentionDays ||
		!defaults.NotificationsEnabled ||
		len(defaults.MutedUsers) != 0 {
		t.Fatalf("unexpected v0.3 default settings: %+v", defaults)
	}

	// Valid update round-trips all v0.3 fields (including done_retention_days = 0).
	updated := defaults
	updated.MutedUsers = []string{"noisy-bot", "spammer"}
	updated.InitialLookbackHours = 168
	updated.DoneRetentionDays = 0
	updated.NotificationsEnabled = false
	updated.Language = "en"

	putRec := doReq(t, te.handler, http.MethodPut, "/api/settings", updated)
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT /api/settings expected 200, got %d (%s)", putRec.Code, putRec.Body.String())
	}
	var saved config.UserSettings
	if err := json.Unmarshal(putRec.Body.Bytes(), &saved); err != nil {
		t.Fatalf("unmarshal saved settings: %v", err)
	}
	if len(saved.MutedUsers) != 2 || saved.MutedUsers[0] != "noisy-bot" ||
		saved.InitialLookbackHours != 168 || saved.DoneRetentionDays != 0 ||
		saved.NotificationsEnabled != false || saved.Language != "en" {
		t.Fatalf("unexpected saved v0.3 settings: %+v", saved)
	}

	// Out-of-range v0.3 settings values must return 400.
	badPayloads := []map[string]any{
		{"initial_lookback_hours": 0},
		{"initial_lookback_hours": -10},
		{"initial_lookback_hours": 721},
		{"done_retention_days": -1},
		{"done_retention_days": 3651},
	}
	for _, bad := range badPayloads {
		rec := doReq(t, te.handler, http.MethodPut, "/api/settings", bad)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %v, got %d (%s)", bad, rec.Code, rec.Body.String())
		}
	}
}
