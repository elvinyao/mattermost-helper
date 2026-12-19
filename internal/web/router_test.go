package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"mattermost-helper/internal/config"
	"mattermost-helper/internal/store"
	syncmgr "mattermost-helper/internal/sync"
)

type fakeSync struct {
	mu          sync.Mutex
	state       string
	syncCalls   int
	reloadCalls []config.ResolvedConnection
}

func newFakeSync() *fakeSync {
	return &fakeSync{state: "connected"}
}

func (f *fakeSync) SyncNow(_ context.Context) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.syncCalls++
	return map[string]any{"synced": true, "calls": f.syncCalls}, nil
}

func (f *fakeSync) Reload(conn config.ResolvedConnection) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reloadCalls = append(f.reloadCalls, conn)
	if conn.IsConfigured() {
		f.state = "connecting"
	} else {
		f.state = "unconfigured"
	}
}

func (f *fakeSync) Status() any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return map[string]any{
		"state":        f.state,
		"last_sync_at": int64(1_700_000_000_000),
		"error":        nil,
		"me":           map[string]any{"id": "u-me", "username": "me"},
	}
}

type testEnv struct {
	handler     http.Handler
	broadcaster *Broadcaster
	db          *store.DB
	settings    *config.SettingsStore
	connections *config.ConnectionStore
	sync        *fakeSync
	openedURLs  []string
	openMu      sync.Mutex
}

func setupTestRouter(t *testing.T, modify func(*RouterConfig)) *testEnv {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	seedSampleItems(t, db)

	te := &testEnv{
		db:          db,
		settings:    config.NewSettingsStore(dir),
		connections: config.NewConnectionStore(dir),
		sync:        newFakeSync(),
	}

	cfg := RouterConfig{
		Env: config.EnvConfig{
			DataDir:   dir,
			Host:      "127.0.0.1",
			Port:      8787,
			VerifySSL: true,
		},
		DB:           db,
		Settings:     te.settings,
		Connections:  te.connections,
		Sync:         te.sync,
		SSEKeepalive: 40 * time.Millisecond,
		OpenURL: func(u string) error {
			te.openMu.Lock()
			te.openedURLs = append(te.openedURLs, u)
			te.openMu.Unlock()
			return nil
		},
	}
	if modify != nil {
		modify(&cfg)
	}

	engine, broadcaster, err := NewRouter(cfg)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	t.Cleanup(broadcaster.Close)
	te.handler = engine
	te.broadcaster = broadcaster
	return te
}

func seedSampleItems(t *testing.T, db *store.DB) {
	t.Helper()
	now := time.Now().UnixMilli()
	_, err := db.UpsertItem(store.Item{
		UnitKey:        "dm:ch-alice",
		State:          "reply",
		PrevState:      "reply",
		NeedsReply:     true,
		Priority:       "high",
		Tag:            "urgent",
		TriggerKind:    "dm",
		ChannelID:      "ch-alice",
		ChannelName:    "alice",
		ChannelType:    "D",
		SenderID:       "u-alice",
		SenderName:     "Alice",
		Preview:        "Can we ship the patch before 5pm?",
		UnreadCount:    1,
		TriggerAt:      now - 10*60_000,
		LastActivityAt: now - 5*60_000,
		DesktopURL:     "mattermost://chat.example.com/_redirect/pl/p1",
		WebURL:         "https://chat.example.com/_redirect/pl/p1",
	})
	if err != nil {
		t.Fatalf("seed dm item: %v", err)
	}
	if err := db.AddMessage(store.Message{
		PostID:     "p0",
		UnitKey:    "dm:ch-alice",
		SenderID:   "u-me",
		SenderName: "Me",
		Text:       "Checking CI now.",
		CreateAt:   now - 12*60_000,
		IsMe:       true,
	}); err != nil {
		t.Fatalf("seed msg p0: %v", err)
	}
	if err := db.AddMessage(store.Message{
		PostID:     "p1",
		UnitKey:    "dm:ch-alice",
		SenderID:   "u-alice",
		SenderName: "Alice",
		Text:       "Can we ship the patch before 5pm?",
		CreateAt:   now - 5*60_000,
		IsMe:       false,
	}); err != nil {
		t.Fatalf("seed msg p1: %v", err)
	}

	_, err = db.UpsertItem(store.Item{
		UnitKey:        "thread:fyi-1",
		State:          "fyi",
		TriggerKind:    "broadcast",
		ChannelID:      "ch-eng",
		ChannelName:    "engineering",
		ChannelType:    "O",
		SenderID:       "u-bob",
		SenderName:     "Bob",
		Preview:        "@all Maintenance window Sunday 02:00 UTC.",
		TriggerAt:      now - 60*60_000,
		LastActivityAt: now - 60*60_000,
	})
	if err != nil {
		t.Fatalf("seed fyi-1: %v", err)
	}
	_, err = db.UpsertItem(store.Item{
		UnitKey:        "thread:fyi-2",
		State:          "fyi",
		TriggerKind:    "broadcast",
		ChannelID:      "ch-eng",
		ChannelName:    "engineering",
		ChannelType:    "O",
		SenderID:       "u-carol",
		SenderName:     "Carol",
		Preview:        "@channel New staging cluster is live.",
		TriggerAt:      now - 30*60_000,
		LastActivityAt: now - 30*60_000,
	})
	if err != nil {
		t.Fatalf("seed fyi-2: %v", err)
	}
}

func doReq(t *testing.T, h http.Handler, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		r = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, target, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode json (%s): %v", rec.Body.String(), err)
	}
	return m
}

func TestHealthAndDesktopFlag(t *testing.T) {
	te := setupTestRouter(t, func(cfg *RouterConfig) {
		cfg.DesktopMode = true
	})

	rec := doReq(t, te.handler, http.MethodGet, "/api/health", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	body := decodeMap(t, rec)
	if body["ok"] != true {
		t.Fatalf("expected ok=true, got %v", body["ok"])
	}
	if body["desktop"] != true {
		t.Fatalf("expected desktop=true, got %v", body["desktop"])
	}
	syncMap, ok := body["sync"].(map[string]any)
	if !ok || syncMap["state"] != "connected" {
		t.Fatalf("expected sync.state=connected, got %v", body["sync"])
	}
}

func TestListItemsFilterAndSearch(t *testing.T) {
	te := setupTestRouter(t, nil)

	rec := doReq(t, te.handler, http.MethodGet, "/api/items?state=reply", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var resp struct {
		Items  []store.Item   `json:"items"`
		Counts map[string]int `json:"counts"`
		Sync   map[string]any `json:"sync"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Items) != 1 || resp.Items[0].UnitKey != "dm:ch-alice" {
		t.Fatalf("unexpected items: %+v", resp.Items)
	}
	for _, st := range store.ValidStates {
		if _, ok := resp.Counts[st]; !ok {
			t.Fatalf("missing state count %q", st)
		}
	}
	if resp.Counts["reply"] != 1 || resp.Counts["fyi"] != 2 {
		t.Fatalf("unexpected counts: %+v", resp.Counts)
	}

	recQ := doReq(t, te.handler, http.MethodGet, "/api/items?state=fyi&q=staging", nil)
	if recQ.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", recQ.Code)
	}
	if err := json.Unmarshal(recQ.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal search: %v", err)
	}
	if len(resp.Items) != 1 || resp.Items[0].UnitKey != "thread:fyi-2" {
		t.Fatalf("unexpected search items: %+v", resp.Items)
	}

	recBad := doReq(t, te.handler, http.MethodGet, "/api/items?state=bogus", nil)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid state, got %d", recBad.Code)
	}
}

func TestGetItemDetailAnd404(t *testing.T) {
	te := setupTestRouter(t, nil)

	for _, path := range []string{"/api/items/dm:ch-alice", "/api/items/dm%3Ach-alice"} {
		rec := doReq(t, te.handler, http.MethodGet, path, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s expected 200, got %d", path, rec.Code)
		}
		var detail struct {
			Item     store.Item      `json:"item"`
			Messages []store.Message `json:"messages"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
			t.Fatalf("unmarshal detail: %v", err)
		}
		if detail.Item.SenderName != "Alice" || len(detail.Messages) != 2 {
			t.Fatalf("unexpected detail: %+v", detail)
		}
		if !detail.Messages[0].IsMe || detail.Messages[1].IsMe {
			t.Fatalf("unexpected message is_me flags: %+v", detail.Messages)
		}
	}

	rec404 := doReq(t, te.handler, http.MethodGet, "/api/items/thread:does-not-exist", nil)
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec404.Code)
	}
}

func TestPatchItemTransitionsAndValidation(t *testing.T) {
	te := setupTestRouter(t, nil)

	// reply -> task preserves needs_reply=true and updates metadata
	r1 := doReq(t, te.handler, http.MethodPatch, "/api/items/dm:ch-alice", map[string]any{
		"state":    "task",
		"title":    "Ship hotfix",
		"note":     "Check canary",
		"tag":      "release",
		"priority": "normal",
	})
	if r1.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", r1.Code, r1.Body.String())
	}
	var pResp struct {
		Item   store.Item     `json:"item"`
		Counts map[string]int `json:"counts"`
	}
	if err := json.Unmarshal(r1.Body.Bytes(), &pResp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if pResp.Item.State != "task" || !pResp.Item.NeedsReply || pResp.Item.Title != "Ship hotfix" ||
		pResp.Item.Note != "Check canary" || pResp.Item.Tag != "release" || pResp.Item.Priority != "normal" {
		t.Fatalf("unexpected item1: %+v", pResp.Item)
	}

	// Snooze sets prev_state="task" and future snooze_until
	beforeMs := time.Now().UnixMilli()
	r2 := doReq(t, te.handler, http.MethodPatch, "/api/items/dm:ch-alice", map[string]any{"snooze_hours": 3})
	if r2.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", r2.Code)
	}
	_ = json.Unmarshal(r2.Body.Bytes(), &pResp)
	if pResp.Item.State != "snoozed" || pResp.Item.PrevState != "task" || pResp.Item.SnoozeUntil == nil ||
		*pResp.Item.SnoozeUntil < beforeMs+3*3_600_000-2000 {
		t.Fatalf("unexpected snoozed item: %+v", pResp.Item)
	}

	// Re-snooze preserves original prev_state="task"
	r2b := doReq(t, te.handler, http.MethodPatch, "/api/items/dm:ch-alice", map[string]any{"snooze_hours": 6})
	if r2b.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", r2b.Code)
	}
	_ = json.Unmarshal(r2b.Body.Bytes(), &pResp)
	if pResp.Item.PrevState != "task" {
		t.Fatalf("expected prev_state=task, got %q", pResp.Item.PrevState)
	}

	// Waiting sets waiting_since and clears needs_reply & snooze_until
	r3 := doReq(t, te.handler, http.MethodPatch, "/api/items/dm:ch-alice", map[string]any{"state": "waiting"})
	if r3.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", r3.Code)
	}
	_ = json.Unmarshal(r3.Body.Bytes(), &pResp)
	if pResp.Item.State != "waiting" || pResp.Item.WaitingSince == nil || pResp.Item.SnoozeUntil != nil || pResp.Item.NeedsReply {
		t.Fatalf("unexpected waiting item: %+v", pResp.Item)
	}

	// Done clears unread_count, needs_reply, and waiting_since
	r4 := doReq(t, te.handler, http.MethodPatch, "/api/items/dm:ch-alice", map[string]any{"state": "done"})
	if r4.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", r4.Code)
	}
	_ = json.Unmarshal(r4.Body.Bytes(), &pResp)
	if pResp.Item.State != "done" || pResp.Item.UnreadCount != 0 || pResp.Item.WaitingSince != nil || pResp.Counts["done"] != 1 {
		t.Fatalf("unexpected done item: %+v counts=%+v", pResp.Item, pResp.Counts)
	}

	// Validation errors
	if doReq(t, te.handler, http.MethodPatch, "/api/items/missing:1", map[string]any{"state": "done"}).Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing item")
	}
	for _, bad := range []map[string]any{
		{"state": "invalid"},
		{"priority": "critical"},
		{"snooze_hours": 0},
		{"snooze_hours": -4},
		{"snooze_hours": true},
	} {
		rec := doReq(t, te.handler, http.MethodPatch, "/api/items/dm:ch-alice", bad)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %v, got %d", bad, rec.Code)
		}
	}
}

func TestBulkClearFYIAndSync(t *testing.T) {
	te := setupTestRouter(t, nil)

	rec := doReq(t, te.handler, http.MethodPost, "/api/items/bulk-clear-fyi", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var resp struct {
		Cleared int            `json:"cleared"`
		Counts  map[string]int `json:"counts"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Cleared != 2 || resp.Counts["fyi"] != 0 || resp.Counts["done"] != 2 || resp.Counts["reply"] != 1 {
		t.Fatalf("unexpected bulk clear response: %+v", resp)
	}

	rec2 := doReq(t, te.handler, http.MethodPost, "/api/items/bulk-clear-fyi", nil)
	_ = json.Unmarshal(rec2.Body.Bytes(), &resp)
	if resp.Cleared != 0 {
		t.Fatalf("expected 0 cleared on second call, got %d", resp.Cleared)
	}

	syncRec := doReq(t, te.handler, http.MethodPost, "/api/sync", nil)
	if syncRec.Code != http.StatusOK {
		t.Fatalf("expected 200 from /api/sync, got %d", syncRec.Code)
	}
	m := decodeMap(t, syncRec)
	if m["ok"] != true {
		t.Fatalf("expected ok=true, got %v", m)
	}
	if te.sync.syncCalls != 1 {
		t.Fatalf("expected 1 sync call, got %d", te.sync.syncCalls)
	}
}

func TestSettingsGetPutLanguageAndValidation(t *testing.T) {
	te := setupTestRouter(t, nil)

	getRec := doReq(t, te.handler, http.MethodGet, "/api/settings", nil)
	if getRec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", getRec.Code)
	}
	var s config.UserSettings
	if err := json.Unmarshal(getRec.Body.Bytes(), &s); err != nil {
		t.Fatalf("unmarshal settings: %v", err)
	}
	if len(s.EmojiRules) < 4 {
		t.Fatalf("expected >=4 default emoji rules, got %d", len(s.EmojiRules))
	}

	s.EmojiRules = append(s.EmojiRules, config.EmojiRule{
		Emoji:       ":fire:",
		Action:      "task",
		Priority:    "high",
		Tag:         "hotfix",
		SnoozeHours: 4,
	})
	s.VIPUsers = []string{"alice", "ceo"}
	s.WaitingTimeoutHours = 12
	s.Language = "ja"

	putRec := doReq(t, te.handler, http.MethodPut, "/api/settings", s)
	if putRec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", putRec.Code, putRec.Body.String())
	}
	var saved config.UserSettings
	if err := json.Unmarshal(putRec.Body.Bytes(), &saved); err != nil {
		t.Fatalf("unmarshal saved: %v", err)
	}
	if saved.Language != "ja" || saved.WaitingTimeoutHours != 12 || len(saved.VIPUsers) != 2 {
		t.Fatalf("unexpected saved settings: %+v", saved)
	}
	foundFire := false
	for _, r := range saved.EmojiRules {
		if r.Emoji == "fire" && r.Priority == "high" && r.Tag == "hotfix" {
			foundFire = true
		}
	}
	if !foundFire {
		t.Fatalf("expected normalized fire rule in %+v", saved.EmojiRules)
	}

	for _, bad := range []map[string]any{
		{"emoji_rules": []map[string]any{{"emoji": "star", "action": "explode"}}},
		{"emoji_rules": []map[string]any{{"emoji": "bad emoji!", "action": "task"}}},
		{"waiting_timeout_hours": 0},
		{"language": "fr"},
	} {
		rec := doReq(t, te.handler, http.MethodPut, "/api/settings", bad)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %v, got %d", bad, rec.Code)
		}
	}
}

func TestConnectionHotReloadTokenPreservationAndNeverLeaksPAT(t *testing.T) {
	const secretPAT = "super-secret-pat-token-xyz9876"
	const envPAT = "env-secret-pat-token-11223344"

	te := setupTestRouter(t, func(cfg *RouterConfig) {
		cfg.Env.MMURL = "https://env.mattermost.local"
		cfg.Env.MMToken = envPAT
	})

	// Initial GET reflects env source and NEVER leaks raw env token.
	getRec := doReq(t, te.handler, http.MethodGet, "/api/connection", nil)
	if getRec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", getRec.Code)
	}
	if strings.Contains(getRec.Body.String(), envPAT) {
		t.Fatalf("raw env PAT leaked in GET /api/connection!")
	}
	var view config.ConnectionView
	_ = json.Unmarshal(getRec.Body.Bytes(), &view)
	if view.Source != "env" || !view.HasToken || view.TokenHint != "••••3344" {
		t.Fatalf("unexpected initial view: %+v", view)
	}

	// Updating URL/verify_ssl without token preserves env token instead of wiping it.
	verifyFalse := false
	putPreserveEnv := doReq(t, te.handler, http.MethodPut, "/api/connection", map[string]any{
		"mm_url":     "https://updated.mattermost.local",
		"mm_token":   "",
		"verify_ssl": verifyFalse,
	})
	if putPreserveEnv.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", putPreserveEnv.Code, putPreserveEnv.Body.String())
	}
	if strings.Contains(putPreserveEnv.Body.String(), envPAT) {
		t.Fatalf("raw env PAT leaked in PUT /api/connection!")
	}
	if len(te.sync.reloadCalls) != 1 || te.sync.reloadCalls[0].MMToken != envPAT || te.sync.reloadCalls[0].VerifySSL != false {
		t.Fatalf("expected reload with preserved env token, got %+v", te.sync.reloadCalls)
	}

	// Save a new secret PAT and verify hot reload & complete redaction across ALL endpoints.
	putNew := doReq(t, te.handler, http.MethodPut, "/api/connection", map[string]any{
		"mm_url":     "https://chat.company.example/",
		"mm_token":   secretPAT,
		"verify_ssl": true,
	})
	if putNew.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", putNew.Code, putNew.Body.String())
	}
	if strings.Contains(putNew.Body.String(), secretPAT) {
		t.Fatalf("raw PAT leaked in PUT /api/connection response!")
	}
	if len(te.sync.reloadCalls) != 2 || te.sync.reloadCalls[1].MMURL != "https://chat.company.example" || te.sync.reloadCalls[1].MMToken != secretPAT {
		t.Fatalf("unexpected reload #2: %+v", te.sync.reloadCalls)
	}

	for _, endpoint := range []string{"/api/health", "/api/connection", "/api/settings", "/api/items", "/"} {
		rec := doReq(t, te.handler, http.MethodGet, endpoint, nil)
		if strings.Contains(rec.Body.String(), secretPAT) || strings.Contains(rec.Body.String(), envPAT) {
			t.Fatalf("raw PAT leaked in GET %s!", endpoint)
		}
	}

	// Clear token explicitly removes saved token and reloads unconfigured.
	putClear := doReq(t, te.handler, http.MethodPut, "/api/connection", map[string]any{
		"mm_url":      "https://chat.company.example",
		"mm_token":    "",
		"clear_token": true,
		"verify_ssl":  true,
	})
	if putClear.Code != http.StatusOK {
		t.Fatalf("expected 200 on clear_token, got %d", putClear.Code)
	}
	var clearResp struct {
		Connection config.ConnectionView `json:"connection"`
		Sync       map[string]any        `json:"sync"`
	}
	_ = json.Unmarshal(putClear.Body.Bytes(), &clearResp)
	if clearResp.Connection.HasToken || clearResp.Connection.TokenHint != "" {
		t.Fatalf("expected token cleared, got %+v", clearResp.Connection)
	}
	if len(te.sync.reloadCalls) != 3 || te.sync.reloadCalls[2].MMToken != "" {
		t.Fatalf("expected reload #3 with empty token, got %+v", te.sync.reloadCalls)
	}

	// Invalid URL rejected with 400.
	badURL := doReq(t, te.handler, http.MethodPut, "/api/connection", map[string]any{
		"mm_url": "ftp://invalid.example.com",
	})
	if badURL.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for ftp URL, got %d", badURL.Code)
	}
}

func TestConnectionPutInDemoModeSkipsReload(t *testing.T) {
	te := setupTestRouter(t, func(cfg *RouterConfig) {
		cfg.Env.DemoMode = true
	})
	te.sync.state = "demo"

	rec := doReq(t, te.handler, http.MethodPut, "/api/connection", map[string]any{
		"mm_url":     "https://chat.example.com",
		"mm_token":   "demo-saved-token-1234",
		"verify_ssl": true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if len(te.sync.reloadCalls) != 0 {
		t.Fatalf("expected no Reload in demo mode, got %d", len(te.sync.reloadCalls))
	}
}

func TestOpenURLValidationAndOpener(t *testing.T) {
	te := setupTestRouter(t, nil)

	allowed := []string{
		"https://chat.example.com/eng/pl/abc123",
		"http://127.0.0.1:8065/_redirect/pl/xyz789",
		"mattermost://chat.example.com/eng/pl/abc123",
	}
	for _, u := range allowed {
		rec := doReq(t, te.handler, http.MethodPost, "/api/open-url", map[string]string{"url": u})
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 for %q, got %d (%s)", u, rec.Code, rec.Body.String())
		}
	}
	if len(te.openedURLs) != len(allowed) {
		t.Fatalf("expected %d opened URLs, got %d", len(allowed), len(te.openedURLs))
	}

	rejected := []string{
		"",
		"javascript:alert(1)",
		"file:///etc/passwd",
		"data:text/html,<script>alert(1)</script>",
		"https://",
		"mattermost:///no-host",
		"https://user:pass@chat.example.com/pl/1",
		"https://chat.example.com/pl/1&calc.exe",
		"https://chat.example.com/pl/1|whoami",
		"https://chat.example.com/pl/1;ls",
		"https://chat.example.com/pl/1%20calc",
		"https://chat.example.com/pl/1`id`",
		"https://chat.example.com/pl/1\ncalc",
		"https://chat.example.com/pl/1 with space",
	}
	for _, u := range rejected {
		rec := doReq(t, te.handler, http.MethodPost, "/api/open-url", map[string]string{"url": u})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for disallowed URL %q, got %d", u, rec.Code)
		}
	}
	if len(te.openedURLs) != len(allowed) {
		t.Fatalf("rejected URLs must never invoke opener")
	}
}

func TestSSEEventsStream(t *testing.T) {
	te := setupTestRouter(t, func(cfg *RouterConfig) {
		cfg.SSEKeepalive = 35 * time.Millisecond
	})

	srv := httptest.NewServer(te.handler)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/events", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("connect sse: %v", err)
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("expected text/event-stream, got %q", ct)
	}

	scanner := bufio.NewScanner(resp.Body)
	gotConnected := false
	gotKeepalive := false
	gotRefresh := false
	published := false

	for scanner.Scan() {
		line := scanner.Text()
		if strings.Contains(line, `"type":"connected"`) {
			gotConnected = true
		}
		if line == ": keepalive" {
			gotKeepalive = true
		}
		if gotConnected && !published {
			published = true
			te.broadcaster.Publish(map[string]any{"type": "refresh", "reason": "test"})
		}
		if strings.Contains(line, `"type":"refresh"`) {
			gotRefresh = true
		}
		if gotConnected && gotKeepalive && gotRefresh {
			cancel()
			break
		}
	}

	if !gotConnected || !gotKeepalive || !gotRefresh {
		t.Fatalf("SSE stream incomplete: connected=%v keepalive=%v refresh=%v err=%v",
			gotConnected, gotKeepalive, gotRefresh, scanner.Err())
	}
}

func TestStaticServingSecurityHeadersAndXSSSafety(t *testing.T) {
	te := setupTestRouter(t, nil)

	root := doReq(t, te.handler, http.MethodGet, "/", nil)
	if root.Code != http.StatusOK {
		t.Fatalf("GET / expected 200, got %d", root.Code)
	}
	if !strings.Contains(root.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("expected text/html, got %q", root.Header().Get("Content-Type"))
	}
	csp := root.Header().Get("Content-Security-Policy")
	for _, directive := range []string{"default-src 'self'", "style-src 'self'", "script-src 'self'", "connect-src 'self'", "img-src 'self' data:"} {
		if !strings.Contains(csp, directive) {
			t.Fatalf("CSP missing %q: %q", directive, csp)
		}
	}
	if root.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing nosniff header")
	}
	if root.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("missing no-referrer header")
	}
	if root.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatalf("missing DENY frame header")
	}

	for path, wantCT := range map[string]string{
		"/static/style.css": "text/css",
		"/static/i18n.js":   "javascript",
		"/static/app.js":    "javascript",
	} {
		rec := doReq(t, te.handler, http.MethodGet, path, nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), wantCT) {
			t.Fatalf("GET %s: code=%d ct=%q", path, rec.Code, rec.Header().Get("Content-Type"))
		}
	}

	if doReq(t, te.handler, http.MethodGet, "/static/../embed.go", nil).Code != http.StatusNotFound {
		t.Fatalf("expected 404 for path traversal attempt")
	}

	// Zero external CDN/font/script URLs across all static assets.
	urlRe := regexp.MustCompile(`https?://[^\s'"<>)]+`)
	allowedExampleURLs := map[string]bool{
		"http://www.w3.org/2000/svg":      true,
		"https://mattermost.example.com":  true,
	}
	for _, name := range []string{"index.html", "style.css", "i18n.js", "app.js"} {
		raw, err := fs.ReadFile(StaticFS, "static/"+name)
		if err != nil {
			t.Fatalf("read static/%s: %v", name, err)
		}
		src := string(raw)
		for _, match := range urlRe.FindAllString(src, -1) {
			if !allowedExampleURLs[match] {
				t.Fatalf("unexpected external URL in %s: %s", name, match)
			}
		}
	}

	// Zero raw HTML sinks and zero element .title= assignments in JS.
	dotTitleRe := regexp.MustCompile(`(\w+)\.title\s*=`)
	for _, name := range []string{"i18n.js", "app.js"} {
		raw, _ := fs.ReadFile(StaticFS, "static/"+name)
		src := string(raw)
		for _, sink := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write"} {
			if strings.Contains(src, sink) {
				t.Fatalf("unsafe DOM sink %q found in %s", sink, name)
			}
		}
		for _, m := range dotTitleRe.FindAllStringSubmatch(src, -1) {
			if m[1] != "document" {
				t.Fatalf("element .title= conflict found in %s: %s", name, m[0])
			}
		}
	}

	// Verify HTML structure: no native title=, no inline style=, language switcher moved out of rail-footer into Settings -> System.
	htmlBytes, _ := fs.ReadFile(StaticFS, "static/index.html")
	htmlSrc := string(htmlBytes)
	if strings.Contains(htmlSrc, " title=") {
		t.Fatalf("found conflicting native title= attribute in index.html")
	}
	if strings.Contains(htmlSrc, " style=") {
		t.Fatalf("found inline style= attribute in index.html (violates strict CSP)")
	}
	if !strings.Contains(htmlSrc, `id="tooltip"`) || !strings.Contains(htmlSrc, `data-tab="system"`) ||
		!strings.Contains(htmlSrc, `id="set-conn-url"`) || !strings.Contains(htmlSrc, `id="set-conn-token"`) ||
		!strings.Contains(htmlSrc, `id="set-conn-verify-ssl"`) {
		t.Fatalf("missing expected tooltip or Settings -> System controls in index.html")
	}
	if strings.Index(htmlSrc, "/static/i18n.js") >= strings.Index(htmlSrc, "/static/app.js") {
		t.Fatalf("i18n.js must load before app.js")
	}
	railStart := strings.Index(htmlSrc, `class="rail-footer"`)
	railEnd := strings.Index(htmlSrc, `</aside>`)
	if railStart < 0 || railEnd <= railStart {
		t.Fatalf("could not locate rail-footer section")
	}
	if strings.Contains(htmlSrc[railStart:railEnd], "lang-switcher") || strings.Contains(htmlSrc[railStart:railEnd], "data-lang") {
		t.Fatalf("language switcher must be inside Settings -> System, not in rail-footer")
	}

	// XSS payload returned safely as JSON without HTML reflection.
	xss := `<script>alert("xss")</script><img src=x onerror=alert(1)>`
	_, err := te.db.UpsertItem(store.Item{
		UnitKey:     "thread:xss-1",
		State:       "reply",
		NeedsReply:  true,
		TriggerKind: "mention",
		SenderName:  xss,
		Preview:     xss,
		DesktopURL:  "javascript:alert(1)",
		WebURL:      "data:text/html,<script>alert(1)</script>",
	})
	if err != nil {
		t.Fatalf("upsert xss item: %v", err)
	}
	detail := doReq(t, te.handler, http.MethodGet, "/api/items/thread:xss-1", nil)
	if detail.Code != http.StatusOK || !strings.HasPrefix(detail.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("expected JSON 200, got %d %q", detail.Code, detail.Header().Get("Content-Type"))
	}
	var dResp struct {
		Item store.Item `json:"item"`
	}
	_ = json.Unmarshal(detail.Body.Bytes(), &dResp)
	if dResp.Item.Preview != xss {
		t.Fatalf("expected verbatim JSON preview, got %q", dResp.Item.Preview)
	}
}

func TestI18nDictionaryParityAndReferences(t *testing.T) {
	i18nBytes, err := fs.ReadFile(StaticFS, "static/i18n.js")
	if err != nil {
		t.Fatalf("read i18n.js: %v", err)
	}
	htmlBytes, _ := fs.ReadFile(StaticFS, "static/index.html")
	appBytes, _ := fs.ReadFile(StaticFS, "static/app.js")
	i18nSrc := string(i18nBytes)
	htmlSrc := string(htmlBytes)
	appSrc := string(appBytes)

	tableRe := regexp.MustCompile(`(?s)const MESSAGES = (\{.*?\n  \});`)
	match := tableRe.FindStringSubmatch(i18nSrc)
	if len(match) < 2 {
		t.Fatalf("could not locate MESSAGES JSON table in i18n.js")
	}

	var messages map[string]map[string]string
	if err := json.Unmarshal([]byte(match[1]), &messages); err != nil {
		t.Fatalf("parse MESSAGES JSON: %v", err)
	}

	locales := []string{"ja", "en", "zh"}
	if len(messages) != len(locales) {
		t.Fatalf("expected 3 locales, got %d", len(messages))
	}
	for _, loc := range locales {
		if _, ok := messages[loc]; !ok {
			t.Fatalf("missing locale %q", loc)
		}
	}

	enTable := messages["en"]
	if len(enTable) < 120 {
		t.Fatalf("expected >=120 i18n keys, got %d", len(enTable))
	}

	placeholderRe := regexp.MustCompile(`\{(\w+)\}`)
	extractPlaceholders := func(s string) map[string]bool {
		out := make(map[string]bool)
		for _, m := range placeholderRe.FindAllStringSubmatch(s, -1) {
			out[m[1]] = true
		}
		return out
	}

	for _, loc := range locales {
		table := messages[loc]
		if len(table) != len(enTable) {
			for k := range enTable {
				if _, ok := table[k]; !ok {
					t.Errorf("locale %q missing key %q", loc, k)
				}
			}
			for k := range table {
				if _, ok := enTable[k]; !ok {
					t.Errorf("locale %q has extra key %q", loc, k)
				}
			}
			t.Fatalf("locale %q key count mismatch: %d vs en %d", loc, len(table), len(enTable))
		}
		for k, v := range table {
			if strings.TrimSpace(v) == "" {
				t.Fatalf("empty translation for %s.%s", loc, k)
			}
			if k == "time.dateClock" {
				continue
			}
			pLoc := extractPlaceholders(v)
			pEn := extractPlaceholders(enTable[k])
			if len(pLoc) != len(pEn) {
				t.Fatalf("placeholder mismatch for %s.%s: %v vs en %v", loc, k, pLoc, pEn)
			}
			for pk := range pEn {
				if !pLoc[pk] {
					t.Fatalf("missing placeholder {%s} in %s.%s", pk, loc, k)
				}
			}
		}
	}

	for _, loc := range locales {
		if !strings.Contains(htmlSrc, `data-lang="`+loc+`"`) {
			t.Fatalf("missing language button data-lang=%q in index.html", loc)
		}
	}

	// Every declarative data-i18n* attribute in index.html must exist in MESSAGES.
	htmlKeyRe := regexp.MustCompile(`data-i18n(?:-(?:placeholder|tip|aria))?="([^"]+)"`)
	htmlMatches := htmlKeyRe.FindAllStringSubmatch(htmlSrc, -1)
	if len(htmlMatches) == 0 {
		t.Fatalf("expected declarative data-i18n attributes in index.html")
	}
	for _, m := range htmlMatches {
		if _, ok := enTable[m[1]]; !ok {
			t.Fatalf("missing i18n key referenced in index.html: %q", m[1])
		}
	}

	// Every literal t("...") call in app.js and i18n.js must exist in MESSAGES.
	jsKeyRe := regexp.MustCompile(`\bt\("([^"]+)"`)
	for _, src := range []string{appSrc, i18nSrc} {
		for _, m := range jsKeyRe.FindAllStringSubmatch(src, -1) {
			if _, ok := enTable[m[1]]; !ok {
				t.Fatalf("missing i18n key referenced in JS: %q", m[1])
			}
		}
	}

	// Every getElementById("...") in app.js must exist in index.html.
	idRe := regexp.MustCompile(`getElementById\("([^"]+)"\)`)
	idMatches := idRe.FindAllStringSubmatch(appSrc, -1)
	if len(idMatches) == 0 {
		t.Fatalf("expected getElementById calls in app.js")
	}
	for _, m := range idMatches {
		if !strings.Contains(htmlSrc, `id="`+m[1]+`"`) {
			t.Fatalf("app.js references missing HTML id=%q", m[1])
		}
	}
}

type realSyncAdapter struct {
	m *syncmgr.Manager
}

func (a realSyncAdapter) SyncNow(ctx context.Context) (any, error) {
	return a.m.SyncNow(ctx), nil
}

func (a realSyncAdapter) Reload(conn config.ResolvedConnection) {
	a.m.Reload(conn)
}

func (a realSyncAdapter) Status() any {
	return a.m.Status()
}

func TestRealSyncManagerDemoModeIntegration(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "demo.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	env := config.EnvConfig{
		DataDir:   dir,
		Host:      "127.0.0.1",
		Port:      8787,
		DemoMode:  true,
		VerifySSL: true,
	}
	settings := config.NewSettingsStore(dir)
	conns := config.NewConnectionStore(dir)
	broadcaster := NewBroadcaster()
	t.Cleanup(broadcaster.Close)

	mgr := syncmgr.NewManager(true, conns.Resolve(env), db, settings, broadcaster.Publish)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		mgr.Stop()
	})
	mgr.Start(ctx)

	router, _, err := NewRouter(RouterConfig{
		Env:         env,
		DB:          db,
		Settings:    settings,
		Connections: conns,
		Sync:        realSyncAdapter{m: mgr},
		Broadcaster: broadcaster,
		DesktopMode: true,
	})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	healthRec := doReq(t, router, http.MethodGet, "/api/health", nil)
	if healthRec.Code != http.StatusOK {
		t.Fatalf("GET /api/health: %d", healthRec.Code)
	}
	health := decodeMap(t, healthRec)
	if health["ok"] != true || health["desktop"] != true {
		t.Fatalf("unexpected health: %+v", health)
	}
	if health["sync"].(map[string]any)["state"] != "demo" {
		t.Fatalf("expected demo state, got %+v", health["sync"])
	}

	itemsRec := doReq(t, router, http.MethodGet, "/api/items?state=reply", nil)
	if itemsRec.Code != http.StatusOK {
		t.Fatalf("GET /api/items: %d", itemsRec.Code)
	}
	var itemsResp struct {
		Items  []store.Item   `json:"items"`
		Counts map[string]int `json:"counts"`
	}
	if err := json.Unmarshal(itemsRec.Body.Bytes(), &itemsResp); err != nil {
		t.Fatalf("unmarshal items: %v", err)
	}
	total := 0
	for _, c := range itemsResp.Counts {
		total += c
	}
	if len(itemsResp.Items) < 1 || total < 6 {
		t.Fatalf("expected demo items across states, got len=%d total=%d", len(itemsResp.Items), total)
	}

	syncRec := doReq(t, router, http.MethodPost, "/api/sync", nil)
	if syncRec.Code != http.StatusOK {
		t.Fatalf("POST /api/sync: %d", syncRec.Code)
	}
	syncBody := decodeMap(t, syncRec)
	if syncBody["ok"] != true {
		t.Fatalf("expected ok=true, got %+v", syncBody)
	}
	if syncBody["result"].(map[string]any)["mode"] != "demo" {
		t.Fatalf("expected result.mode=demo, got %+v", syncBody["result"])
	}
}
