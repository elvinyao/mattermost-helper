package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"mattermost-helper/internal/mm"
	"mattermost-helper/internal/store"
	syncmgr "mattermost-helper/internal/sync"
)

type fakeSync struct {
	mu            sync.Mutex
	state         string
	syncCalls     int
	backfillCalls []int
	backfillFn    func(ctx context.Context, hours int) (any, error)
	reloadCalls   []config.ResolvedConnection
	replyCalls    []struct {
		unitKey string
		text    string
	}
	replyFn         func(ctx context.Context, unitKey, text string) (*ReplyResult, error)
	loadThreadCalls []string
	loadThreadFn    func(ctx context.Context, unitKey string) ([]store.Message, error)
	loadContextCalls []struct {
		unitKey string
		mode    string
	}
	loadContextFn func(ctx context.Context, unitKey, mode string) (*ContextResult, error)
	reactionCalls []struct {
		unitKey   string
		postID    string
		emojiName string
		add       bool
	}
	reactionFn     func(ctx context.Context, unitKey, postID, emojiName string, add bool) (*ReactionResult, error)
	proxyFileCalls []struct {
		fileID    string
		thumbnail bool
	}
	proxyFileFn func(ctx context.Context, fileID string, thumbnail bool) (*FileStream, error)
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

func (f *fakeSync) Backfill(ctx context.Context, hours int) (any, error) {
	f.mu.Lock()
	f.backfillCalls = append(f.backfillCalls, hours)
	fn := f.backfillFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, hours)
	}
	return map[string]any{"ok": true, "mode": "backfill", "hours": hours, "synced_channels": 2, "updated_items": 1}, nil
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

func (f *fakeSync) ReplyToItem(ctx context.Context, unitKey, text string) (*ReplyResult, error) {
	f.mu.Lock()
	f.replyCalls = append(f.replyCalls, struct {
		unitKey string
		text    string
	}{unitKey: unitKey, text: text})
	fn := f.replyFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, unitKey, text)
	}
	return &ReplyResult{
		PostID: "post-reply-1",
	}, nil
}

func (f *fakeSync) LoadFullThread(ctx context.Context, unitKey string) ([]store.Message, error) {
	f.mu.Lock()
	f.loadThreadCalls = append(f.loadThreadCalls, unitKey)
	fn := f.loadThreadFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, unitKey)
	}
	return []store.Message{
		{PostID: "p0", UnitKey: unitKey, SenderName: "Me", Text: "Checking CI now.", IsMe: true},
		{PostID: "p1", UnitKey: unitKey, SenderName: "Alice", Text: "Can we ship the patch before 5pm?", IsMe: false},
	}, nil
}

func (f *fakeSync) LoadContext(ctx context.Context, unitKey, mode string) (*ContextResult, error) {
	f.mu.Lock()
	f.loadContextCalls = append(f.loadContextCalls, struct {
		unitKey string
		mode    string
	}{unitKey: unitKey, mode: mode})
	ctxFn := f.loadContextFn
	threadFn := f.loadThreadFn
	f.mu.Unlock()
	if ctxFn != nil {
		return ctxFn(ctx, unitKey, mode)
	}
	if threadFn != nil {
		msgs, err := f.LoadFullThread(ctx, unitKey)
		if err != nil {
			return nil, err
		}
		return &ContextResult{
			Messages: msgs,
			Mode:     "thread",
			Count:    len(msgs),
		}, nil
	}
	resMode := mode
	if resMode == "" || resMode == "auto" {
		resMode = "thread"
	}
	msgs := []store.Message{
		{PostID: "p0", UnitKey: unitKey, SenderName: "Me", Text: "Checking CI now.", IsMe: true},
		{PostID: "p1", UnitKey: unitKey, SenderName: "Alice", Text: "Can we ship the patch before 5pm?", IsMe: false},
	}
	return &ContextResult{
		Messages:    msgs,
		Mode:        resMode,
		FocalPostID: "p1",
		Count:       len(msgs),
	}, nil
}

func (f *fakeSync) ToggleReaction(ctx context.Context, unitKey, postID, emojiName string, add bool) (*ReactionResult, error) {
	f.mu.Lock()
	f.reactionCalls = append(f.reactionCalls, struct {
		unitKey   string
		postID    string
		emojiName string
		add       bool
	}{unitKey: unitKey, postID: postID, emojiName: emojiName, add: add})
	fn := f.reactionFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, unitKey, postID, emojiName, add)
	}
	rx := []store.MessageReaction{}
	if add {
		rx = append(rx, store.MessageReaction{EmojiName: emojiName, Count: 1, Me: true})
	}
	return &ReactionResult{
		PostID:    postID,
		EmojiName: emojiName,
		Added:     add,
		Reactions: rx,
	}, nil
}

func (f *fakeSync) ProxyFile(ctx context.Context, fileID string, thumbnail bool) (*FileStream, error) {
	f.mu.Lock()
	f.proxyFileCalls = append(f.proxyFileCalls, struct {
		fileID    string
		thumbnail bool
	}{fileID: fileID, thumbnail: thumbnail})
	fn := f.proxyFileFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, fileID, thumbnail)
	}
	payload := []byte("fake-file-bytes")
	return &FileStream{
		Body:        io.NopCloser(bytes.NewReader(payload)),
		ContentType: "application/octet-stream",
		Filename:    fileID + ".bin",
		Size:        int64(len(payload)),
	}, nil
}

type testEnv struct {
	handler     http.Handler
	broadcaster *Broadcaster
	db          *store.DB
	settings    *config.SettingsStore
	connections *config.ConnectionStore
	sync          *fakeSync
	openedURLs    []string
	openedWindows []string
	openMu        sync.Mutex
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
		OpenWindow: func(u string) error {
			te.openMu.Lock()
			te.openedWindows = append(te.openedWindows, u)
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
	req.Host = "127.0.0.1:8787"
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
		cfg.Env.MMURL = "https://chat.example.com"
		cfg.DesktopMode = true
		cfg.Version = "v2026.12.24-10:05 (2991169)"
		cfg.BuildTime = "2026-12-24T01:05:00Z"
		cfg.BuildCommit = "2991169"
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
	if body["version"] != "v2026.12.24-10:05 (2991169)" || body["build_time"] != "2026-12-24T01:05:00Z" || body["build_commit"] != "2991169" {
		t.Fatalf("unexpected build version fields: %+v", body)
	}
	if body["window_open"] != false {
		t.Fatalf("expected window_open=false by default, got %v", body["window_open"])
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

	// Channel and tag query filters
	recDM := doReq(t, te.handler, http.MethodGet, "/api/items?state=reply&channel=DM", nil)
	if recDM.Code != http.StatusOK {
		t.Fatalf("expected 200 for channel=DM, got %d", recDM.Code)
	}
	_ = json.Unmarshal(recDM.Body.Bytes(), &resp)
	if len(resp.Items) != 1 || resp.Items[0].UnitKey != "dm:ch-alice" {
		t.Fatalf("expected dm:ch-alice for channel=DM, got %+v", resp.Items)
	}

	recCh := doReq(t, te.handler, http.MethodGet, "/api/items?state=fyi&channel=%23engineering", nil)
	if recCh.Code != http.StatusOK {
		t.Fatalf("expected 200 for channel=#engineering, got %d", recCh.Code)
	}
	_ = json.Unmarshal(recCh.Body.Bytes(), &resp)
	if len(resp.Items) != 2 {
		t.Fatalf("expected 2 engineering fyi items, got %d", len(resp.Items))
	}

	recTag := doReq(t, te.handler, http.MethodGet, "/api/items?state=reply&tag=URGENT", nil)
	if recTag.Code != http.StatusOK {
		t.Fatalf("expected 200 for tag=URGENT, got %d", recTag.Code)
	}
	_ = json.Unmarshal(recTag.Body.Bytes(), &resp)
	if len(resp.Items) != 1 || resp.Items[0].UnitKey != "dm:ch-alice" {
		t.Fatalf("expected dm:ch-alice for tag=URGENT, got %+v", resp.Items)
	}

	recNoTag := doReq(t, te.handler, http.MethodGet, "/api/items?state=reply&tag=nonexistent", nil)
	if recNoTag.Code != http.StatusOK {
		t.Fatalf("expected 200 for tag=nonexistent, got %d", recNoTag.Code)
	}
	_ = json.Unmarshal(recNoTag.Body.Bytes(), &resp)
	if len(resp.Items) != 0 {
		t.Fatalf("expected 0 items for tag=nonexistent, got %+v", resp.Items)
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
		{"due_at": 0},
		{"due_at": -100},
		{"prev_state": "invalid"},
		{"unread_count": -1},
	} {
		rec := doReq(t, te.handler, http.MethodPatch, "/api/items/dm:ch-alice", bad)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %v, got %d", bad, rec.Code)
		}
	}
}

func TestPatchDueAtAndUndoSnapshotRestore(t *testing.T) {
	te := setupTestRouter(t, nil)

	dueMs := time.Now().Add(24 * time.Hour).UnixMilli()
	var pResp struct {
		Item   store.Item     `json:"item"`
		Counts map[string]int `json:"counts"`
	}

	// Set due_at
	rSet := doReq(t, te.handler, http.MethodPatch, "/api/items/dm:ch-alice", map[string]any{
		"state":  "task",
		"due_at": dueMs,
	})
	if rSet.Code != http.StatusOK {
		t.Fatalf("set due_at expected 200, got %d (%s)", rSet.Code, rSet.Body.String())
	}
	_ = json.Unmarshal(rSet.Body.Bytes(), &pResp)
	if pResp.Item.DueAt == nil || *pResp.Item.DueAt != dueMs {
		t.Fatalf("expected due_at=%d, got %v", dueMs, pResp.Item.DueAt)
	}

	// Omitting due_at leaves it unchanged
	rOmit := doReq(t, te.handler, http.MethodPatch, "/api/items/dm:ch-alice", map[string]any{
		"tag": "ship",
	})
	if rOmit.Code != http.StatusOK {
		t.Fatalf("omit due_at expected 200, got %d", rOmit.Code)
	}
	_ = json.Unmarshal(rOmit.Body.Bytes(), &pResp)
	if pResp.Item.DueAt == nil || *pResp.Item.DueAt != dueMs || pResp.Item.Tag != "ship" {
		t.Fatalf("expected due_at preserved on omit, got %+v", pResp.Item)
	}

	// Explicit null clears due_at
	rClear := doReq(t, te.handler, http.MethodPatch, "/api/items/dm:ch-alice", map[string]any{
		"due_at": nil,
	})
	if rClear.Code != http.StatusOK {
		t.Fatalf("clear due_at expected 200, got %d (%s)", rClear.Code, rClear.Body.String())
	}
	_ = json.Unmarshal(rClear.Body.Bytes(), &pResp)
	if pResp.Item.DueAt != nil {
		t.Fatalf("expected due_at cleared to nil, got %v", *pResp.Item.DueAt)
	}

	// Undo snapshot restore preserves exact waiting_since, waiting_overdue, prev_state, unread_count
	origWaitingSince := int64(1_700_000_123_000)
	rDone := doReq(t, te.handler, http.MethodPatch, "/api/items/dm:ch-alice", map[string]any{"state": "done"})
	if rDone.Code != http.StatusOK {
		t.Fatalf("transition to done: %d", rDone.Code)
	}
	rUndo := doReq(t, te.handler, http.MethodPatch, "/api/items/dm:ch-alice", map[string]any{
		"state":           "waiting",
		"prev_state":      "reply",
		"needs_reply":     false,
		"waiting_since":   origWaitingSince,
		"snooze_until":    nil,
		"waiting_overdue": true,
		"unread_count":    3,
	})
	if rUndo.Code != http.StatusOK {
		t.Fatalf("undo restore expected 200, got %d (%s)", rUndo.Code, rUndo.Body.String())
	}
	_ = json.Unmarshal(rUndo.Body.Bytes(), &pResp)
	if pResp.Item.State != "waiting" || pResp.Item.PrevState != "reply" ||
		pResp.Item.WaitingSince == nil || *pResp.Item.WaitingSince != origWaitingSince ||
		pResp.Item.SnoozeUntil != nil || !pResp.Item.WaitingOverdue || pResp.Item.UnreadCount != 3 {
		t.Fatalf("undo snapshot mismatch: %+v", pResp.Item)
	}
}

func TestReplyToItemEndpoint(t *testing.T) {
	te := setupTestRouter(t, nil)

	// Validation: empty & too long
	if rec := doReq(t, te.handler, http.MethodPost, "/api/items/dm:ch-alice/reply", map[string]any{"message": "   "}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty message, got %d", rec.Code)
	}
	tooLong := strings.Repeat("a", 16001)
	if rec := doReq(t, te.handler, http.MethodPost, "/api/items/dm:ch-alice/reply", map[string]any{"message": tooLong}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for >16000 rune message, got %d", rec.Code)
	}

	// Error mapping: ErrNotFound -> 404, ErrNotConnected -> 409, generic -> 502
	te.sync.replyFn = func(_ context.Context, _, _ string) (*ReplyResult, error) {
		return nil, syncmgr.ErrNotFound
	}
	if rec := doReq(t, te.handler, http.MethodPost, "/api/items/missing:1/reply", map[string]any{"message": "hello"}); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for ErrNotFound, got %d", rec.Code)
	}

	te.sync.replyFn = func(_ context.Context, _, _ string) (*ReplyResult, error) {
		return nil, syncmgr.ErrNotConnected
	}
	if rec := doReq(t, te.handler, http.MethodPost, "/api/items/dm:ch-alice/reply", map[string]any{"message": "hello"}); rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for ErrNotConnected, got %d", rec.Code)
	}

	te.sync.replyFn = func(_ context.Context, _, _ string) (*ReplyResult, error) {
		return nil, errors.New("upstream 500")
	}
	if rec := doReq(t, te.handler, http.MethodPost, "/api/items/dm:ch-alice/reply", map[string]any{"message": "hello"}); rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 for generic upstream error, got %d", rec.Code)
	}

	// Hardened error code mapping: OutcomeUnknownError -> 504, PermissionError -> 403, RateLimitError -> 429
	te.sync.replyFn = func(_ context.Context, _, _ string) (*ReplyResult, error) {
		return nil, fmt.Errorf("post write interrupted: %w", &mm.OutcomeUnknownError{Message: "connection reset after sending reply"})
	}
	rec504 := doReq(t, te.handler, http.MethodPost, "/api/items/dm:ch-alice/reply", map[string]any{"message": "hello"})
	if rec504.Code != http.StatusGatewayTimeout {
		t.Fatalf("expected 504 for OutcomeUnknownError, got %d (%s)", rec504.Code, rec504.Body.String())
	}
	m504 := decodeMap(t, rec504)
	if m504["code"] != "outcome_unknown" || m504["error"] == "" {
		t.Fatalf("unexpected 504 body: %+v", m504)
	}

	te.sync.replyFn = func(_ context.Context, _, _ string) (*ReplyResult, error) {
		return nil, &mm.PermissionError{StatusCode: 403, Message: "cannot post to archived channel"}
	}
	rec403 := doReq(t, te.handler, http.MethodPost, "/api/items/dm:ch-alice/reply", map[string]any{"message": "hello"})
	if rec403.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for PermissionError, got %d (%s)", rec403.Code, rec403.Body.String())
	}
	m403 := decodeMap(t, rec403)
	if m403["code"] != "permission_denied" || m403["error"] == "" {
		t.Fatalf("unexpected 403 body: %+v", m403)
	}

	te.sync.replyFn = func(_ context.Context, _, _ string) (*ReplyResult, error) {
		return nil, &mm.RateLimitError{StatusCode: 429, RetryAfter: 2500 * time.Millisecond, Message: "too many requests"}
	}
	rec429 := doReq(t, te.handler, http.MethodPost, "/api/items/dm:ch-alice/reply", map[string]any{"message": "hello"})
	if rec429.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 for RateLimitError, got %d (%s)", rec429.Code, rec429.Body.String())
	}
	m429 := decodeMap(t, rec429)
	if m429["code"] != "rate_limited" || m429["retry_after_sec"] != float64(3) || rec429.Header().Get("Retry-After") != "3" {
		t.Fatalf("unexpected 429 body/headers: body=%+v Retry-After=%q", m429, rec429.Header().Get("Retry-After"))
	}

	// Success with matched trigger rule
	item, _ := te.db.GetItem("dm:ch-alice")
	item.State = "task"
	te.sync.replyFn = func(_ context.Context, unitKey, text string) (*ReplyResult, error) {
		if unitKey != "dm:ch-alice" || text != "我看下，稍后回复" {
			t.Fatalf("unexpected reply args: unitKey=%q text=%q", unitKey, text)
		}
		return &ReplyResult{
			Item:          item,
			PostID:        "post-999",
			MatchedAction: "task",
			MatchedToken:  "我看下",
		}, nil
	}
	rec := doReq(t, te.handler, http.MethodPost, "/api/items/dm%3Ach-alice/reply", map[string]any{
		"message": "  我看下，稍后回复  ",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on reply success, got %d (%s)", rec.Code, rec.Body.String())
	}
	var rResp struct {
		Item          *store.Item    `json:"item"`
		PostID        string         `json:"post_id"`
		MatchedAction string         `json:"matched_action"`
		MatchedToken  string         `json:"matched_token"`
		Counts        map[string]int `json:"counts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rResp); err != nil {
		t.Fatalf("unmarshal reply resp: %v", err)
	}
	if rResp.PostID != "post-999" || rResp.MatchedAction != "task" || rResp.MatchedToken != "我看下" ||
		rResp.Item == nil || rResp.Item.UnitKey != "dm:ch-alice" || rResp.Counts == nil {
		t.Fatalf("unexpected reply response: %+v", rResp)
	}

	// Nil sync controller returns 409
	teNil := setupTestRouter(t, func(cfg *RouterConfig) { cfg.Sync = nil })
	if recNil := doReq(t, teNil.handler, http.MethodPost, "/api/items/dm:ch-alice/reply", map[string]any{"message": "hi"}); recNil.Code != http.StatusConflict {
		t.Fatalf("expected 409 when Sync is nil, got %d", recNil.Code)
	}
}

func TestLoadFullThreadEndpoint(t *testing.T) {
	te := setupTestRouter(t, nil)

	// Success with escaped unit_key
	te.sync.loadThreadFn = func(_ context.Context, unitKey string) ([]store.Message, error) {
		if unitKey != "dm:ch-alice" {
			t.Fatalf("unexpected unitKey: %q", unitKey)
		}
		return []store.Message{
			{PostID: "p-old", UnitKey: unitKey, SenderName: "Alice", Text: "Earlier context", CreateAt: 1000},
			{PostID: "p0", UnitKey: unitKey, SenderName: "Me", Text: "Checking CI now.", CreateAt: 2000, IsMe: true},
			{PostID: "p1", UnitKey: unitKey, SenderName: "Alice", Text: "Can we ship before 5pm?", CreateAt: 3000},
		}, nil
	}
	rec := doReq(t, te.handler, http.MethodPost, "/api/items/dm%3Ach-alice/load-thread", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for load-thread, got %d (%s)", rec.Code, rec.Body.String())
	}
	var resp struct {
		Messages []store.Message `json:"messages"`
		Count    int             `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal load-thread: %v", err)
	}
	if resp.Count != 3 || len(resp.Messages) != 3 || resp.Messages[0].PostID != "p-old" {
		t.Fatalf("unexpected load-thread response: %+v", resp)
	}

	// Nil messages slice normalizes to empty JSON array
	te.sync.loadThreadFn = func(_ context.Context, _ string) ([]store.Message, error) {
		return nil, nil
	}
	recEmpty := doReq(t, te.handler, http.MethodPost, "/api/items/dm:ch-alice/load-thread", nil)
	if recEmpty.Code != http.StatusOK || !strings.Contains(recEmpty.Body.String(), `"messages":[]`) {
		t.Fatalf("expected empty JSON array, got %d %s", recEmpty.Code, recEmpty.Body.String())
	}

	// Error mappings: 404, 409, 403, 429, 502
	te.sync.loadThreadFn = func(_ context.Context, _ string) ([]store.Message, error) {
		return nil, syncmgr.ErrNotFound
	}
	if r := doReq(t, te.handler, http.MethodPost, "/api/items/missing:1/load-thread", nil); r.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", r.Code)
	}

	te.sync.loadThreadFn = func(_ context.Context, _ string) ([]store.Message, error) {
		return nil, syncmgr.ErrNotConnected
	}
	if r := doReq(t, te.handler, http.MethodPost, "/api/items/dm:ch-alice/load-thread", nil); r.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d", r.Code)
	}

	te.sync.loadThreadFn = func(_ context.Context, _ string) ([]store.Message, error) {
		return nil, &mm.PermissionError{StatusCode: 403, Message: "forbidden channel"}
	}
	r403 := doReq(t, te.handler, http.MethodPost, "/api/items/dm:ch-alice/load-thread", nil)
	if r403.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", r403.Code)
	}
	if m := decodeMap(t, r403); m["code"] != "permission_denied" {
		t.Fatalf("expected code=permission_denied, got %+v", m)
	}

	te.sync.loadThreadFn = func(_ context.Context, _ string) ([]store.Message, error) {
		return nil, &mm.RateLimitError{StatusCode: 429, RetryAfter: 5 * time.Second, Message: "slow down"}
	}
	r429 := doReq(t, te.handler, http.MethodPost, "/api/items/dm:ch-alice/load-thread", nil)
	if r429.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d", r429.Code)
	}
	if m := decodeMap(t, r429); m["code"] != "rate_limited" || m["retry_after_sec"] != float64(5) {
		t.Fatalf("unexpected 429 payload: %+v", m)
	}

	te.sync.loadThreadFn = func(_ context.Context, _ string) ([]store.Message, error) {
		return nil, errors.New("boom")
	}
	if r := doReq(t, te.handler, http.MethodPost, "/api/items/dm:ch-alice/load-thread", nil); r.Code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d", r.Code)
	}

	// Nil sync controller returns 409
	teNil := setupTestRouter(t, func(cfg *RouterConfig) { cfg.Sync = nil })
	if r := doReq(t, teNil.handler, http.MethodPost, "/api/items/dm:ch-alice/load-thread", nil); r.Code != http.StatusConflict {
		t.Fatalf("expected 409 when Sync is nil, got %d", r.Code)
	}
}

func TestLoadContextModesAndValidation(t *testing.T) {
	te := setupTestRouter(t, nil)

	// Empty body defaults mode to "auto".
	te.sync.loadContextFn = func(_ context.Context, unitKey, mode string) (*ContextResult, error) {
		if unitKey != "dm:ch-alice" {
			t.Fatalf("unexpected unitKey=%q", unitKey)
		}
		return &ContextResult{
			Messages: []store.Message{
				{PostID: "ctx-1", UnitKey: unitKey, SenderName: "Bob", Text: "Before context", CreateAt: 1000, IsContext: true},
				{PostID: "p1", UnitKey: unitKey, SenderName: "Alice", Text: "Focal message", CreateAt: 2000},
			},
			Mode:        mode,
			FocalPostID: "p1",
			Count:       2,
		}, nil
	}

	recAuto := doReq(t, te.handler, http.MethodPost, "/api/items/dm:ch-alice/load-thread", nil)
	if recAuto.Code != http.StatusOK {
		t.Fatalf("empty body expected 200, got %d (%s)", recAuto.Code, recAuto.Body.String())
	}
	if len(te.sync.loadContextCalls) != 1 || te.sync.loadContextCalls[0].mode != "auto" {
		t.Fatalf("expected mode=auto call, got %+v", te.sync.loadContextCalls)
	}

	// Explicit mode="channel" returns mode, focal_post_id, and is_context flags.
	recCh := doReq(t, te.handler, http.MethodPost, "/api/items/dm:ch-alice/load-thread", map[string]any{"mode": "channel"})
	if recCh.Code != http.StatusOK {
		t.Fatalf("channel mode expected 200, got %d (%s)", recCh.Code, recCh.Body.String())
	}
	var resp struct {
		Messages    []store.Message `json:"messages"`
		Mode        string          `json:"mode"`
		FocalPostID string          `json:"focal_post_id"`
		Count       int             `json:"count"`
	}
	if err := json.Unmarshal(recCh.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal channel context: %v", err)
	}
	if resp.Mode != "channel" || resp.FocalPostID != "p1" || resp.Count != 2 || !resp.Messages[0].IsContext || resp.Messages[1].IsContext {
		t.Fatalf("unexpected channel context response: %+v", resp)
	}

	// Invalid mode rejected with 400 without invoking Sync.
	callsBefore := len(te.sync.loadContextCalls)
	recBad := doReq(t, te.handler, http.MethodPost, "/api/items/dm:ch-alice/load-thread", map[string]any{"mode": "everything"})
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid mode, got %d (%s)", recBad.Code, recBad.Body.String())
	}
	if len(te.sync.loadContextCalls) != callsBefore {
		t.Fatalf("invalid mode must not call Sync.LoadContext")
	}

	// CSRF check on load-thread.
	csrfReq := httptest.NewRequest(http.MethodPost, "/api/items/dm:ch-alice/load-thread", strings.NewReader(`{"mode":"channel"}`))
	csrfReq.Host = "127.0.0.1:8787"
	csrfReq.Header.Set("Content-Type", "application/json")
	csrfReq.Header.Set("Sec-Fetch-Site", "cross-site")
	csrfRec := httptest.NewRecorder()
	te.handler.ServeHTTP(csrfRec, csrfReq)
	if csrfRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 CSRF block on load-thread, got %d", csrfRec.Code)
	}
}

func TestToggleReactionEndpoint(t *testing.T) {
	te := setupTestRouter(t, nil)

	// Invalid payloads -> 400 without calling Sync.
	for _, bad := range []map[string]any{
		{"post_id": "p1", "emoji": "pushpin", "action": "toggle"},
		{"post_id": "p1", "emoji": "pushpin", "action": ""},
		{"post_id": "p1", "emoji": "", "action": "add"},
		{"post_id": "p1", "emoji": ":::", "action": "add"},
		{"post_id": "p1", "emoji": "bad emoji!", "action": "add"},
		{"post_id": "p1", "emoji": "../etc", "action": "add"},
		{"post_id": "p1", "emoji": strings.Repeat("a", 65), "action": "add"},
	} {
		rec := doReq(t, te.handler, http.MethodPost, "/api/items/dm:ch-alice/reactions", bad)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %v, got %d (%s)", bad, rec.Code, rec.Body.String())
		}
	}
	if len(te.sync.reactionCalls) != 0 {
		t.Fatalf("invalid reaction payloads must not call Sync.ToggleReaction")
	}

	// CSRF (403) and non-JSON Content-Type (415) guards.
	reqCSRF := httptest.NewRequest(http.MethodPost, "/api/items/dm:ch-alice/reactions", strings.NewReader(`{"post_id":"p1","emoji":"+1","action":"add"}`))
	reqCSRF.Host = "127.0.0.1:8787"
	reqCSRF.Header.Set("Content-Type", "application/json")
	reqCSRF.Header.Set("Origin", "https://evil.example.com")
	recCSRF := httptest.NewRecorder()
	te.handler.ServeHTTP(recCSRF, reqCSRF)
	if recCSRF.Code != http.StatusForbidden {
		t.Fatalf("expected 403 CSRF on reactions, got %d", recCSRF.Code)
	}

	req415 := httptest.NewRequest(http.MethodPost, "/api/items/dm:ch-alice/reactions", strings.NewReader(`{"post_id":"p1","emoji":"+1","action":"add"}`))
	req415.Host = "127.0.0.1:8787"
	req415.Header.Set("Content-Type", "text/plain")
	rec415 := httptest.NewRecorder()
	te.handler.ServeHTTP(rec415, req415)
	if rec415.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 on reactions, got %d", rec415.Code)
	}

	// Error mappings: 403, 429, 504, 404, 409, 502.
	errCases := []struct {
		name     string
		err      error
		wantCode int
		wantTag  string
	}{
		{"permission denied", &mm.PermissionError{StatusCode: 403, Message: "forbidden"}, http.StatusForbidden, "permission_denied"},
		{"rate limited", &mm.RateLimitError{StatusCode: 429, RetryAfter: 3 * time.Second, Message: "slow down"}, http.StatusTooManyRequests, "rate_limited"},
		{"outcome unknown", &mm.OutcomeUnknownError{Message: "reset after write"}, http.StatusGatewayTimeout, "outcome_unknown"},
		{"not found", syncmgr.ErrNotFound, http.StatusNotFound, "not_found"},
		{"not connected", syncmgr.ErrNotConnected, http.StatusConflict, "not_connected"},
		{"generic", errors.New("upstream error"), http.StatusBadGateway, ""},
	}
	for _, tc := range errCases {
		te.sync.reactionFn = func(_ context.Context, _, _, _ string, _ bool) (*ReactionResult, error) {
			return nil, tc.err
		}
		rec := doReq(t, te.handler, http.MethodPost, "/api/items/dm:ch-alice/reactions", map[string]any{
			"post_id": "p1",
			"emoji":   "+1",
			"action":  "add",
		})
		if rec.Code != tc.wantCode {
			t.Fatalf("%s: expected %d, got %d (%s)", tc.name, tc.wantCode, rec.Code, rec.Body.String())
		}
		if tc.wantTag != "" {
			if m := decodeMap(t, rec); m["code"] != tc.wantTag {
				t.Fatalf("%s: expected code=%q, got %+v", tc.name, tc.wantTag, m)
			}
		}
	}

	// Success add (normalizing :PushPin: -> pushpin) and remove.
	item, _ := te.db.GetItem("dm:ch-alice")
	item.State = "task"
	te.sync.reactionFn = func(_ context.Context, unitKey, postID, emoji string, add bool) (*ReactionResult, error) {
		if unitKey != "dm:ch-alice" || postID != "p1" || emoji != "pushpin" {
			t.Fatalf("unexpected reaction args: unitKey=%q postID=%q emoji=%q", unitKey, postID, emoji)
		}
		if add {
			return &ReactionResult{
				Item:          item,
				PostID:        postID,
				EmojiName:     emoji,
				Added:         true,
				Reactions:     []store.MessageReaction{{EmojiName: "pushpin", Count: 1, Me: true}},
				MatchedAction: "task",
				MatchedToken:  ":pushpin:",
			}, nil
		}
		return &ReactionResult{
			Item:      item,
			PostID:    postID,
			EmojiName: emoji,
			Added:     false,
			Reactions: nil,
		}, nil
	}

	recAdd := doReq(t, te.handler, http.MethodPost, "/api/items/dm%3Ach-alice/reactions", map[string]any{
		"post_id": "p1",
		"emoji":   " :PushPin: ",
		"action":  "add",
	})
	if recAdd.Code != http.StatusOK {
		t.Fatalf("add reaction expected 200, got %d (%s)", recAdd.Code, recAdd.Body.String())
	}
	var rxResp struct {
		Item          *store.Item             `json:"item"`
		PostID        string                  `json:"post_id"`
		EmojiName     string                  `json:"emoji_name"`
		Added         bool                    `json:"added"`
		Reactions     []store.MessageReaction `json:"reactions"`
		MatchedAction string                  `json:"matched_action"`
		MatchedToken  string                  `json:"matched_token"`
		Counts        map[string]int          `json:"counts"`
	}
	if err := json.Unmarshal(recAdd.Body.Bytes(), &rxResp); err != nil {
		t.Fatalf("unmarshal add reaction: %v", err)
	}
	if !rxResp.Added || rxResp.EmojiName != "pushpin" || rxResp.MatchedAction != "task" ||
		len(rxResp.Reactions) != 1 || !rxResp.Reactions[0].Me || rxResp.Counts == nil {
		t.Fatalf("unexpected add reaction response: %+v", rxResp)
	}

	recRem := doReq(t, te.handler, http.MethodPost, "/api/items/dm:ch-alice/reactions", map[string]any{
		"post_id": "p1",
		"emoji":   "pushpin",
		"action":  "remove",
	})
	if recRem.Code != http.StatusOK || !strings.Contains(recRem.Body.String(), `"reactions":[]`) {
		t.Fatalf("remove reaction expected 200 with empty reactions array, got %d %s", recRem.Code, recRem.Body.String())
	}

	// Nil Sync -> 409.
	teNil := setupTestRouter(t, func(cfg *RouterConfig) { cfg.Sync = nil })
	if r := doReq(t, teNil.handler, http.MethodPost, "/api/items/dm:ch-alice/reactions", map[string]any{
		"post_id": "p1",
		"emoji":   "+1",
		"action":  "add",
	}); r.Code != http.StatusConflict {
		t.Fatalf("expected 409 when Sync is nil, got %d", r.Code)
	}
}

func TestProxyFileEndpointSecurityHeadersAndValidation(t *testing.T) {
	te := setupTestRouter(t, nil)
	const validMMID = "abcdefghijklmnopqrstuvwxyz"

	// Invalid file IDs -> 400 without calling ProxyFile.
	for _, badID := range []string{
		"short",
		"ABCDEFGHIJKLMNOPQRSTUVWXYZ",
		"abc123!@#",
		"demo-file-",
		"demo-file-UPPER",
		"demo-file-" + strings.Repeat("a", 60),
	} {
		rec := doReq(t, te.handler, http.MethodGet, "/api/files/"+badID, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("fileID=%q: expected 400, got %d (%s)", badID, rec.Code, rec.Body.String())
		}
	}
	if len(te.sync.proxyFileCalls) != 0 {
		t.Fatalf("invalid file IDs must never call ProxyFile")
	}

	// Valid 26-char raster image -> inline with strict proxy headers, and thumbnail=true route works.
	pngBytes := []byte("\x89PNG\r\n\x1a\nfake-png-data")
	te.sync.proxyFileFn = func(_ context.Context, fileID string, thumb bool) (*FileStream, error) {
		return &FileStream{
			Body:        io.NopCloser(bytes.NewReader(pngBytes)),
			ContentType: "image/png",
			Filename:    "chart.png",
			Size:        int64(len(pngBytes)),
		}, nil
	}

	recImg := doReq(t, te.handler, http.MethodGet, "/api/files/"+validMMID, nil)
	if recImg.Code != http.StatusOK {
		t.Fatalf("expected 200 for raster PNG, got %d (%s)", recImg.Code, recImg.Body.String())
	}
	if !strings.HasPrefix(recImg.Header().Get("Content-Disposition"), "inline") {
		t.Fatalf("expected inline Content-Disposition for image/png, got %q", recImg.Header().Get("Content-Disposition"))
	}
	if recImg.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing nosniff header")
	}
	if recImg.Header().Get("Content-Security-Policy") != "default-src 'none'; sandbox" {
		t.Fatalf("expected strict sandbox CSP, got %q", recImg.Header().Get("Content-Security-Policy"))
	}
	if recImg.Header().Get("Cache-Control") != "private, max-age=300" {
		t.Fatalf("unexpected Cache-Control: %q", recImg.Header().Get("Cache-Control"))
	}
	if !bytes.Equal(recImg.Body.Bytes(), pngBytes) {
		t.Fatalf("streamed bytes mismatch")
	}

	// Thumbnail endpoint sets thumbnail=true.
	recThumb := doReq(t, te.handler, http.MethodGet, "/api/files/"+validMMID+"/thumbnail", nil)
	if recThumb.Code != http.StatusOK {
		t.Fatalf("expected 200 for thumbnail, got %d", recThumb.Code)
	}
	lastCall := te.sync.proxyFileCalls[len(te.sync.proxyFileCalls)-1]
	if lastCall.fileID != validMMID || !lastCall.thumbnail {
		t.Fatalf("expected ProxyFile(%q, true), got %+v", validMMID, lastCall)
	}

	// ?download=1 forces attachment even for safe raster PNG.
	recDL := doReq(t, te.handler, http.MethodGet, "/api/files/"+validMMID+"?download=1", nil)
	if recDL.Code != http.StatusOK || !strings.HasPrefix(recDL.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("expected attachment for ?download=1, got code=%d disp=%q", recDL.Code, recDL.Header().Get("Content-Disposition"))
	}

	// Active/non-raster types (SVG, HTML, XHTML, JS, PDF, plain text) MUST ALWAYS force attachment + sandbox CSP + nosniff.
	forcedAttachmentCases := []struct {
		name     string
		ct       string
		filename string
	}{
		{"svg", "image/svg+xml", "vector.svg"},
		{"svg with params", "image/svg+xml; charset=utf-8", "../../evil\r\n.svg"},
		{"html", "text/html; charset=utf-8", "report.html"},
		{"xhtml", "application/xhtml+xml", "doc.xhtml"},
		{"javascript", "application/javascript", "payload.js"},
		{"pdf", "application/pdf", "spec.pdf"},
		{"txt", "text/plain; charset=utf-8", "notes.txt"},
	}
	for _, tc := range forcedAttachmentCases {
		te.sync.proxyFileFn = func(_ context.Context, _ string, _ bool) (*FileStream, error) {
			body := []byte("<svg onload=alert(1)></svg>")
			return &FileStream{
				Body:        io.NopCloser(bytes.NewReader(body)),
				ContentType: tc.ct,
				Filename:    tc.filename,
				Size:        int64(len(body)),
			}, nil
		}
		rec := doReq(t, te.handler, http.MethodGet, "/api/files/"+validMMID, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: expected 200, got %d", tc.name, rec.Code)
		}
		disp := rec.Header().Get("Content-Disposition")
		if !strings.HasPrefix(disp, "attachment") {
			t.Fatalf("%s (%s): MUST force attachment Content-Disposition, got %q", tc.name, tc.ct, disp)
		}
		if strings.ContainsAny(disp, "\r\n") || strings.Contains(disp, "..") {
			t.Fatalf("%s: unsafe filename leaked into Content-Disposition: %q", tc.name, disp)
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s: missing nosniff", tc.name)
		}
		if rec.Header().Get("Content-Security-Policy") != "default-src 'none'; sandbox" {
			t.Fatalf("%s: expected strict sandbox CSP, got %q", tc.name, rec.Header().Get("Content-Security-Policy"))
		}
	}

	// Demo file ID allowed & error mappings work.
	te.sync.proxyFileFn = func(_ context.Context, _ string, _ bool) (*FileStream, error) {
		return nil, &mm.PermissionError{StatusCode: 403, Message: "forbidden file"}
	}
	if rec403 := doReq(t, te.handler, http.MethodGet, "/api/files/demo-file-img-01", nil); rec403.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for PermissionError on proxy file, got %d", rec403.Code)
	}
}

func TestLocalhostCSRFGuardAndContentType(t *testing.T) {
	te := setupTestRouter(t, nil)

	sendCustom := func(method, target, host string, headers map[string]string, body string) *httptest.ResponseRecorder {
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, target, r)
		if host != "" {
			req.Host = host
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		te.handler.ServeHTTP(rec, req)
		return rec
	}

	// Cross-origin / bad browser headers must be blocked with 403 csrf_blocked on state-changing routes.
	blockedCases := []struct {
		name    string
		method  string
		target  string
		headers map[string]string
		body    string
	}{
		{
			name:    "cross-site Sec-Fetch-Site",
			method:  http.MethodPost,
			target:  "/api/open-url",
			headers: map[string]string{"Sec-Fetch-Site": "cross-site", "Content-Type": "application/json"},
			body:    `{"url":"https://chat.example.com/pl/1"}`,
		},
		{
			name:    "cross-site Sec-Fetch-Site open-window",
			method:  http.MethodPost,
			target:  "/api/open-window",
			headers: map[string]string{"Sec-Fetch-Site": "cross-site", "Content-Type": "application/json"},
			body:    `{"url":"https://chat.example.com/pl/1"}`,
		},
		{
			name:    "same-site Sec-Fetch-Site",
			method:  http.MethodPost,
			target:  "/api/sync",
			headers: map[string]string{"Sec-Fetch-Site": "same-site"},
		},
		{
			name:    "mismatched Origin",
			method:  http.MethodPatch,
			target:  "/api/items/dm:ch-alice",
			headers: map[string]string{"Origin": "https://evil.example.com", "Content-Type": "application/json"},
			body:    `{"state":"done"}`,
		},
		{
			name:    "Origin null",
			method:  http.MethodPost,
			target:  "/api/items/dm:ch-alice/reply",
			headers: map[string]string{"Origin": "null", "Content-Type": "application/json"},
			body:    `{"message":"pwned"}`,
		},
		{
			name:    "Origin empty host",
			method:  http.MethodPut,
			target:  "/api/connection",
			headers: map[string]string{"Origin": "file:///etc/passwd", "Content-Type": "application/json"},
			body:    `{"mm_url":"https://evil.example.com"}`,
		},
		{
			name:    "mismatched Referer without Origin",
			method:  http.MethodPost,
			target:  "/api/open-url",
			headers: map[string]string{"Referer": "https://evil.example.com/phish", "Content-Type": "application/json"},
			body:    `{"url":"https://chat.example.com/pl/1"}`,
		},
		{
			name:    "same-origin Sec-Fetch-Site but mismatched Origin",
			method:  http.MethodPost,
			target:  "/api/sync",
			headers: map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "http://127.0.0.1:9999"},
		},
	}

	for _, tc := range blockedCases {
		rec := sendCustom(tc.method, tc.target, "127.0.0.1:8787", tc.headers, tc.body)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s: expected 403, got %d (%s)", tc.name, rec.Code, rec.Body.String())
		}
		m := decodeMap(t, rec)
		if m["code"] != "csrf_blocked" || m["error"] != "cross-origin request blocked" {
			t.Fatalf("%s: unexpected CSRF response body: %+v", tc.name, m)
		}
	}
	if len(te.openedURLs) != 0 || len(te.openedWindows) != 0 || te.sync.syncCalls != 0 {
		t.Fatalf("blocked CSRF requests must never invoke handlers: opened=%d windows=%d sync=%d", len(te.openedURLs), len(te.openedWindows), te.sync.syncCalls)
	}

	// Allowed requests: same-origin, matching Origin (case-insensitive), Sec-Fetch-Site: none, matching Referer, no browser headers, and GET.
	allowedCases := []struct {
		name    string
		method  string
		target  string
		host    string
		headers map[string]string
		body    string
	}{
		{
			name:    "same-origin + matching Origin",
			method:  http.MethodPost,
			target:  "/api/open-url",
			host:    "127.0.0.1:8787",
			headers: map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "http://127.0.0.1:8787", "Content-Type": "application/json"},
			body:    `{"url":"https://chat.example.com/pl/1"}`,
		},
		{
			name:    "case-insensitive Sec-Fetch-Site + Origin host",
			method:  http.MethodPost,
			target:  "/api/sync",
			host:    "localhost:8787",
			headers: map[string]string{"Sec-Fetch-Site": "SAME-ORIGIN", "Origin": "http://LOCALHOST:8787", "Content-Type": "application/json"},
		},
		{
			name:    "Sec-Fetch-Site none",
			method:  http.MethodPost,
			target:  "/api/sync",
			host:    "127.0.0.1:8787",
			headers: map[string]string{"Sec-Fetch-Site": "none", "Content-Type": "application/json"},
		},
		{
			name:    "matching Referer without Origin",
			method:  http.MethodPatch,
			target:  "/api/items/dm:ch-alice",
			host:    "127.0.0.1:8787",
			headers: map[string]string{"Referer": "http://127.0.0.1:8787/?lang=zh", "Content-Type": "application/json; charset=utf-8"},
			body:    `{"tag":"safe"}`,
		},
		{
			name:    "no browser headers (curl / local test)",
			method:  http.MethodPost,
			target:  "/api/open-url",
			host:    "127.0.0.1:8787",
			headers: map[string]string{},
			body:    `{"url":"https://chat.example.com/pl/2"}`,
		},
		{
			name:    "GET ignores cross-site headers",
			method:  http.MethodGet,
			target:  "/api/health",
			host:    "127.0.0.1:8787",
			headers: map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example.com"},
		},
	}

	for _, tc := range allowedCases {
		rec := sendCustom(tc.method, tc.target, tc.host, tc.headers, tc.body)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: expected 200, got %d (%s)", tc.name, rec.Code, rec.Body.String())
		}
	}

	// Non-JSON Content-Type on POST/PUT/PATCH must return 415 Unsupported Media Type (blocks no-cors simple requests).
	ctCases := []struct {
		method string
		target string
		ct     string
		body   string
	}{
		{http.MethodPost, "/api/open-url", "text/plain", `{"url":"https://chat.example.com/pl/1"}`},
		{http.MethodPost, "/api/open-window", "text/plain", `{"url":"https://chat.example.com/pl/1"}`},
		{http.MethodPost, "/api/items/dm:ch-alice/reply", "text/plain; charset=utf-8", `{"message":"hi"}`},
		{http.MethodPost, "/api/items/bulk-restore", "application/x-www-form-urlencoded", `{"items":[]}`},
		{http.MethodPost, "/api/sync", "text/plain", ""},
		{http.MethodPost, "/api/items/dm:ch-alice/load-thread", "text/plain", ""},
		{http.MethodPost, "/api/items/bulk-clear-fyi", "application/x-www-form-urlencoded", ""},
		{http.MethodPut, "/api/settings", "text/plain", `{}`},
		{http.MethodPut, "/api/connection", "text/plain", `{"mm_url":"https://chat.example.com"}`},
		{http.MethodPatch, "/api/items/dm:ch-alice", "text/plain", `{"state":"done"}`},
	}
	for _, tc := range ctCases {
		rec := sendCustom(tc.method, tc.target, "127.0.0.1:8787", map[string]string{"Content-Type": tc.ct}, tc.body)
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("%s %s (%s): expected 415, got %d (%s)", tc.method, tc.target, tc.ct, rec.Code, rec.Body.String())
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
		Cleared      int            `json:"cleared"`
		ClearedItems []store.Item   `json:"cleared_items"`
		Counts       map[string]int `json:"counts"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Cleared != 2 || len(resp.ClearedItems) != 2 || resp.Counts["fyi"] != 0 || resp.Counts["done"] != 2 || resp.Counts["reply"] != 1 {
		t.Fatalf("unexpected bulk clear response: %+v", resp)
	}

	// Bulk restore undo brings both FYI items back cleanly
	restoreEntries := make([]map[string]any, 0, len(resp.ClearedItems))
	for _, it := range resp.ClearedItems {
		restoreEntries = append(restoreEntries, map[string]any{
			"unit_key":        it.UnitKey,
			"state":           it.State,
			"prev_state":      it.PrevState,
			"needs_reply":     it.NeedsReply,
			"waiting_since":   it.WaitingSince,
			"snooze_until":    it.SnoozeUntil,
			"waiting_overdue": it.WaitingOverdue,
			"unread_count":    it.UnreadCount,
		})
	}
	restoreRec := doReq(t, te.handler, http.MethodPost, "/api/items/bulk-restore", map[string]any{
		"items": restoreEntries,
	})
	if restoreRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on bulk-restore, got %d (%s)", restoreRec.Code, restoreRec.Body.String())
	}
	var restoreResp struct {
		Restored int            `json:"restored"`
		Counts   map[string]int `json:"counts"`
	}
	_ = json.Unmarshal(restoreRec.Body.Bytes(), &restoreResp)
	if restoreResp.Restored != 2 || restoreResp.Counts["fyi"] != 2 || restoreResp.Counts["done"] != 0 {
		t.Fatalf("unexpected bulk-restore response: %+v", restoreResp)
	}

	// Validation on bulk-restore
	if doReq(t, te.handler, http.MethodPost, "/api/items/bulk-restore", map[string]any{"items": []any{}}).Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty bulk-restore")
	}
	if doReq(t, te.handler, http.MethodPost, "/api/items/bulk-restore", map[string]any{
		"items": []map[string]any{{"unit_key": "thread:fyi-1", "state": "bogus"}},
	}).Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid state in bulk-restore")
	}

	// Clear again and verify idempotency
	_ = doReq(t, te.handler, http.MethodPost, "/api/items/bulk-clear-fyi", nil)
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

	s.EmojiRules = append(s.EmojiRules,
		config.EmojiRule{
			Emoji:         ":fire:",
			ReplyKeywords: []string{"紧急处理", "hotfix"},
			Action:        "task",
			Priority:      "high",
			Tag:           "hotfix",
			SnoozeHours:   4,
		},
		config.EmojiRule{
			Emoji:         "",
			ReplyKeywords: []string{"稍后看"},
			Action:        "snooze",
			Priority:      "normal",
			SnoozeHours:   2,
		},
	)
	s.TrackOutgoingWaiting = false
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
	if saved.Language != "ja" || saved.WaitingTimeoutHours != 12 || len(saved.VIPUsers) != 2 || saved.TrackOutgoingWaiting {
		t.Fatalf("unexpected saved settings: %+v", saved)
	}
	foundFire := false
	foundKwOnly := false
	for _, r := range saved.EmojiRules {
		if r.Emoji == "fire" && r.Priority == "high" && r.Tag == "hotfix" && len(r.ReplyKeywords) == 2 {
			foundFire = true
		}
		if r.Emoji == "" && len(r.ReplyKeywords) == 1 && r.ReplyKeywords[0] == "稍后看" && r.Action == "snooze" {
			foundKwOnly = true
		}
	}
	if !foundFire || !foundKwOnly {
		t.Fatalf("expected normalized fire + keyword-only rules in %+v", saved.EmojiRules)
	}

	for _, bad := range []map[string]any{
		{"emoji_rules": []map[string]any{{"emoji": "star", "action": "explode"}}},
		{"emoji_rules": []map[string]any{{"emoji": "bad emoji!", "action": "task"}}},
		{"emoji_rules": []map[string]any{{"emoji": "", "reply_keywords": []string{}, "action": "task"}}},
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

	// Updating verify_ssl on the SAME origin without token preserves env token.
	verifyFalse := false
	putPreserveEnv := doReq(t, te.handler, http.MethodPut, "/api/connection", map[string]any{
		"mm_url":     "https://env.mattermost.local",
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
		t.Fatalf("expected reload with preserved env token on same origin, got %+v", te.sync.reloadCalls)
	}

	// Changing to a DIFFERENT origin without supplying a new token MUST clear the token (never leak PAT to new host).
	putCrossOrigin := doReq(t, te.handler, http.MethodPut, "/api/connection", map[string]any{
		"mm_url":     "https://attacker.mattermost.local",
		"mm_token":   "",
		"verify_ssl": true,
	})
	if putCrossOrigin.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", putCrossOrigin.Code, putCrossOrigin.Body.String())
	}
	if len(te.sync.reloadCalls) != 2 || te.sync.reloadCalls[1].MMToken != "" {
		t.Fatalf("cross-origin PUT /api/connection must NOT carry previous PAT, got %+v", te.sync.reloadCalls)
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
	if len(te.sync.reloadCalls) != 3 || te.sync.reloadCalls[2].MMURL != "https://chat.company.example" || te.sync.reloadCalls[2].MMToken != secretPAT {
		t.Fatalf("unexpected reload #3: %+v", te.sync.reloadCalls)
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
	if len(te.sync.reloadCalls) != 4 || te.sync.reloadCalls[3].MMToken != "" {
		t.Fatalf("expected reload #4 with empty token, got %+v", te.sync.reloadCalls)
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
		"https://jira.example.com/issues?project=OPS&status=open",
		"https://docs.example.com/wiki/%E8%A8%AD%E8%A8%88",
		"https://en.wikipedia.org/wiki/Go_(programming_language)",
		"https://docs.example.com/wiki/設計",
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
		"https://chat.example.com/pl/1|whoami",
		"https://chat.example.com/pl/1`id`",
		"https://chat.example.com/pl/1\"quote",
		"https://chat.example.com/pl/1<tag>",
		"https://chat.example.com/pl/1\\back",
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

func TestOpenWindowValidationAndOpener(t *testing.T) {
	te := setupTestRouter(t, func(cfg *RouterConfig) {
		cfg.Env.MMURL = "https://chat.example.com"
	})

	allowed := []struct {
		in   string
		want string
	}{
		{"https://chat.example.com/eng/pl/abc123", "https://chat.example.com/eng/pl/abc123"},
		{"HTTPS://chat.example.com/team/pl/upper", "https://chat.example.com/team/pl/upper"},
	}
	for _, tc := range allowed {
		rec := doReq(t, te.handler, http.MethodPost, "/api/open-window", map[string]string{"url": tc.in})
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 for %q, got %d (%s)", tc.in, rec.Code, rec.Body.String())
		}
		body := decodeMap(t, rec)
		if body["ok"] != true {
			t.Fatalf("expected ok=true for %q, got %+v", tc.in, body)
		}
	}
	if len(te.openedWindows) != len(allowed) {
		t.Fatalf("expected %d opened windows, got %d", len(allowed), len(te.openedWindows))
	}
	for i, tc := range allowed {
		if te.openedWindows[i] != tc.want {
			t.Fatalf("openedWindows[%d] = %q, want %q", i, te.openedWindows[i], tc.want)
		}
	}

	// Local HTTP Mattermost server origin works when configured for http://127.0.0.1:8065.
	teLocal := setupTestRouter(t, func(cfg *RouterConfig) {
		cfg.Env.MMURL = "http://127.0.0.1:8065"
	})
	recLocal := doReq(t, teLocal.handler, http.MethodPost, "/api/open-window", map[string]string{"url": "http://127.0.0.1:8065/_redirect/pl/xyz789"})
	if recLocal.Code != http.StatusOK {
		t.Fatalf("expected 200 for configured local HTTP origin, got %d (%s)", recLocal.Code, recLocal.Body.String())
	}

	rejected := []string{
		"",
		"mattermost://chat.example.com/eng/pl/abc123",
		"javascript:alert(1)",
		"file:///etc/passwd",
		"data:text/html,<script>alert(1)</script>",
		"https://",
		"http:///no-host",
		"https://user:pass@chat.example.com/pl/1",
		"https://chat.example.com/pl/1|whoami",
		"https://chat.example.com/pl/1`id`",
		"https://chat.example.com/pl/1<tag>",
		"https://chat.example.com/pl/1\ncalc",
		"https://chat.example.com/pl/1 with space",
	}
	for _, u := range rejected {
		rec := doReq(t, te.handler, http.MethodPost, "/api/open-window", map[string]string{"url": u})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for disallowed window URL %q, got %d (%s)", u, rec.Code, rec.Body.String())
		}
	}
	if len(te.openedWindows) != len(allowed) {
		t.Fatalf("rejected URLs must never invoke OpenWindow")
	}

	// CSRF cross-site rejected with 403.
	csrfReq := httptest.NewRequest(http.MethodPost, "/api/open-window", strings.NewReader(`{"url":"https://chat.example.com/pl/1"}`))
	csrfReq.Host = "127.0.0.1:8787"
	csrfReq.Header.Set("Content-Type", "application/json")
	csrfReq.Header.Set("Sec-Fetch-Site", "cross-site")
	csrfRec := httptest.NewRecorder()
	te.handler.ServeHTTP(csrfRec, csrfReq)
	if csrfRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-site /api/open-window, got %d (%s)", csrfRec.Code, csrfRec.Body.String())
	}

	// Non-JSON Content-Type rejected with 415.
	ctReq := httptest.NewRequest(http.MethodPost, "/api/open-window", strings.NewReader(`{"url":"https://chat.example.com/pl/1"}`))
	ctReq.Host = "127.0.0.1:8787"
	ctReq.Header.Set("Content-Type", "text/plain")
	ctRec := httptest.NewRecorder()
	te.handler.ServeHTTP(ctRec, ctReq)
	if ctRec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for text/plain /api/open-window, got %d (%s)", ctRec.Code, ctRec.Body.String())
	}
	if len(te.openedWindows) != len(allowed) {
		t.Fatalf("blocked CSRF/415 requests must never invoke OpenWindow")
	}

	// Handler error returns 500.
	teErr := setupTestRouter(t, func(cfg *RouterConfig) {
		cfg.Env.MMURL = "https://chat.example.com"
		cfg.OpenWindow = func(_ string) error {
			return errors.New("window launcher unavailable")
		}
	})
	rec500 := doReq(t, teErr.handler, http.MethodPost, "/api/open-window", map[string]string{"url": "https://chat.example.com/pl/err"})
	if rec500.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on OpenWindow error, got %d (%s)", rec500.Code, rec500.Body.String())
	}

	// When OpenWindow is nil, /api/open-window falls back to OpenURL.
	var fallbackOpened []string
	teFallback := setupTestRouter(t, func(cfg *RouterConfig) {
		cfg.Env.MMURL = "https://chat.example.com"
		cfg.OpenWindow = nil
		cfg.OpenURL = func(u string) error {
			fallbackOpened = append(fallbackOpened, u)
			return nil
		}
	})
	recFB := doReq(t, teFallback.handler, http.MethodPost, "/api/open-window", map[string]string{"url": "https://chat.example.com/pl/fb"})
	if recFB.Code != http.StatusOK {
		t.Fatalf("expected 200 on OpenWindow fallback, got %d (%s)", recFB.Code, recFB.Body.String())
	}
	if len(fallbackOpened) != 1 || fallbackOpened[0] != "https://chat.example.com/pl/fb" {
		t.Fatalf("expected fallback to OpenURL, got %+v", fallbackOpened)
	}
}

func TestCloseWindowAndLiveWindowState(t *testing.T) {
	var (
		mu         sync.Mutex
		winOpen    bool
		closeCalls int
	)

	te := setupTestRouter(t, func(cfg *RouterConfig) {
		cfg.Env.MMURL = "https://chat.example.com"
		cfg.DesktopMode = true
		cfg.OpenWindow = func(_ string) error {
			mu.Lock()
			winOpen = true
			mu.Unlock()
			return nil
		}
		cfg.CloseWindow = func() error {
			mu.Lock()
			closeCalls++
			winOpen = false
			mu.Unlock()
			return nil
		}
		cfg.WindowOpen = func() bool {
			mu.Lock()
			defer mu.Unlock()
			return winOpen
		}
	})

	sseCh, unsub := te.broadcaster.Subscribe()
	defer unsub()

	readSSEEvent := func() map[string]any {
		t.Helper()
		select {
		case raw := <-sseCh:
			var evt map[string]any
			if err := json.Unmarshal(raw, &evt); err != nil {
				t.Fatalf("unmarshal SSE event %q: %v", string(raw), err)
			}
			return evt
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for SSE window event")
			return nil
		}
	}

	// Initially closed in /api/health.
	health0 := decodeMap(t, doReq(t, te.handler, http.MethodGet, "/api/health", nil))
	if health0["window_open"] != false {
		t.Fatalf("expected initial window_open=false, got %+v", health0)
	}

	// POST /api/open-window sets window_open=true, updates /api/health, and publishes SSE event.
	recOpen := doReq(t, te.handler, http.MethodPost, "/api/open-window", map[string]string{
		"url": "https://chat.example.com/eng/pl/win1",
	})
	if recOpen.Code != http.StatusOK {
		t.Fatalf("expected 200 for /api/open-window, got %d (%s)", recOpen.Code, recOpen.Body.String())
	}
	openBody := decodeMap(t, recOpen)
	if openBody["ok"] != true || openBody["window_open"] != true {
		t.Fatalf("expected ok=true window_open=true, got %+v", openBody)
	}
	openEvt := readSSEEvent()
	if openEvt["type"] != "window" || openEvt["window_open"] != true {
		t.Fatalf("unexpected SSE event after open-window: %+v", openEvt)
	}
	health1 := decodeMap(t, doReq(t, te.handler, http.MethodGet, "/api/health", nil))
	if health1["window_open"] != true {
		t.Fatalf("expected health window_open=true after open, got %+v", health1)
	}

	// POST /api/close-window invokes CloseWindow, updates /api/health, and publishes SSE event.
	recClose := doReq(t, te.handler, http.MethodPost, "/api/close-window", map[string]any{})
	if recClose.Code != http.StatusOK {
		t.Fatalf("expected 200 for /api/close-window, got %d (%s)", recClose.Code, recClose.Body.String())
	}
	closeBody := decodeMap(t, recClose)
	if closeBody["ok"] != true || closeBody["window_open"] != false {
		t.Fatalf("expected ok=true window_open=false, got %+v", closeBody)
	}
	mu.Lock()
	gotCloseCalls := closeCalls
	mu.Unlock()
	if gotCloseCalls != 1 {
		t.Fatalf("expected CloseWindow called once, got %d", gotCloseCalls)
	}
	closeEvt := readSSEEvent()
	if closeEvt["type"] != "window" || closeEvt["window_open"] != false {
		t.Fatalf("unexpected SSE event after close-window: %+v", closeEvt)
	}
	health2 := decodeMap(t, doReq(t, te.handler, http.MethodGet, "/api/health", nil))
	if health2["window_open"] != false {
		t.Fatalf("expected health window_open=false after close, got %+v", health2)
	}

	// CSRF cross-site rejected with 403.
	csrfReq := httptest.NewRequest(http.MethodPost, "/api/close-window", nil)
	csrfReq.Host = "127.0.0.1:8787"
	csrfReq.Header.Set("Content-Type", "application/json")
	csrfReq.Header.Set("Sec-Fetch-Site", "cross-site")
	csrfRec := httptest.NewRecorder()
	te.handler.ServeHTTP(csrfRec, csrfReq)
	if csrfRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-site /api/close-window, got %d (%s)", csrfRec.Code, csrfRec.Body.String())
	}

	// Cross-origin Origin header rejected with 403.
	originReq := httptest.NewRequest(http.MethodPost, "/api/close-window", nil)
	originReq.Host = "127.0.0.1:8787"
	originReq.Header.Set("Content-Type", "application/json")
	originReq.Header.Set("Origin", "https://evil.example")
	originRec := httptest.NewRecorder()
	te.handler.ServeHTTP(originRec, originReq)
	if originRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin /api/close-window, got %d (%s)", originRec.Code, originRec.Body.String())
	}

	// Non-JSON Content-Type rejected with 415.
	ctReq := httptest.NewRequest(http.MethodPost, "/api/close-window", strings.NewReader("close=1"))
	ctReq.Host = "127.0.0.1:8787"
	ctReq.Header.Set("Content-Type", "text/plain")
	ctRec := httptest.NewRecorder()
	te.handler.ServeHTTP(ctRec, ctReq)
	if ctRec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for text/plain /api/close-window, got %d (%s)", ctRec.Code, ctRec.Body.String())
	}

	mu.Lock()
	gotCloseCallsAfterBlocked := closeCalls
	mu.Unlock()
	if gotCloseCallsAfterBlocked != 1 {
		t.Fatalf("blocked CSRF/415 requests must never invoke CloseWindow (got %d)", gotCloseCallsAfterBlocked)
	}

	// Handler error returns 500 with detail.
	teErr := setupTestRouter(t, func(cfg *RouterConfig) {
		cfg.CloseWindow = func() error {
			return errors.New("failed to close webview2")
		}
	})
	rec500 := doReq(t, teErr.handler, http.MethodPost, "/api/close-window", map[string]any{})
	if rec500.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on CloseWindow error, got %d (%s)", rec500.Code, rec500.Body.String())
	}
	errBody := decodeMap(t, rec500)
	if errBody["detail"] != "failed to close webview2" {
		t.Fatalf("unexpected 500 detail: %+v", errBody)
	}

	// Nil CloseWindow is a safe 200 no-op.
	teNil := setupTestRouter(t, func(cfg *RouterConfig) {
		cfg.CloseWindow = nil
		cfg.WindowOpen = nil
	})
	recNil := doReq(t, teNil.handler, http.MethodPost, "/api/close-window", nil)
	if recNil.Code != http.StatusOK {
		t.Fatalf("expected 200 for nil CloseWindow no-op, got %d (%s)", recNil.Code, recNil.Body.String())
	}
	nilBody := decodeMap(t, recNil)
	if nilBody["ok"] != true || nilBody["window_open"] != false {
		t.Fatalf("unexpected nil CloseWindow response: %+v", nilBody)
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
		"/static/style.css":   "text/css",
		"/static/i18n.js":     "javascript",
		"/static/markdown.js": "javascript",
		"/static/app.js":      "javascript",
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
		"http://www.w3.org/2000/svg":     true,
		"https://mattermost.example.com": true,
	}
	for _, name := range []string{"index.html", "style.css", "i18n.js", "markdown.js", "app.js"} {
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
	for _, name := range []string{"i18n.js", "markdown.js", "app.js"} {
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

	// Verify HTML structure: Japanese default, no native title=, no inline style=, no #link-app, 4-tab Settings, Confirm modal, <select id="set-language">.
	htmlBytes, _ := fs.ReadFile(StaticFS, "static/index.html")
	htmlSrc := string(htmlBytes)
	if !strings.Contains(htmlSrc, `<html lang="ja">`) {
		t.Fatalf("expected <html lang=\"ja\"> default in index.html")
	}
	if !strings.Contains(htmlSrc, `<title>受信箱 — Mattermost Helper</title>`) {
		t.Fatalf("expected Japanese default title in index.html")
	}
	if strings.Contains(htmlSrc, " title=") {
		t.Fatalf("found conflicting native title= attribute in index.html")
	}
	if strings.Contains(htmlSrc, " style=") {
		t.Fatalf("found inline style= attribute in index.html (violates strict CSP)")
	}
	if strings.Contains(htmlSrc, `id="link-app"`) {
		t.Fatalf("#link-app must be removed (external browser link #link-web only)")
	}
	if strings.Contains(htmlSrc, `<input id="drawer-title"`) {
		t.Fatalf("#drawer-title must be a read-only heading, not an editable <input>")
	}
	if strings.Contains(htmlSrc, "lang-switcher") || strings.Contains(htmlSrc, "data-lang=") {
		t.Fatalf("legacy 3-button .lang-switcher must be replaced by <select id=\"set-language\">")
	}
	for _, want := range []string{
		`id="tooltip"`,
		`class="nav-divider"`,
		`id="clear-done-btn"`,
		`id="confirm-modal"`,
		`id="confirm-cancel"`,
		`id="confirm-ok"`,
		`<h2 id="drawer-title" class="drawer-title"></h2>`,
		`id="link-window"`,
		`id="link-window-label"`,
		`id="link-window-close"`,
		`id="link-window-close-label"`,
		`id="link-web"`,
		`id="rail-close-window"`,
		`id="rail-close-window-label"`,
		`id="drawer-jump-latest"`,
		`data-tab="triggers"`,
		`data-tab="focus"`,
		`data-tab="mute"`,
		`data-tab="system"`,
		`id="chip-muted-users"`,
		`id="set-language"`,
		`id="set-notifications-enabled"`,
		`id="set-lookback-hours"`,
		`id="btn-backfill"`,
		`id="set-done-retention-days"`,
		`id="set-conn-url"`,
		`id="set-conn-token"`,
		`id="set-conn-verify-ssl"`,
		`id="filter-chips"`,
		`id="due-bar"`,
		`id="drawer-reply"`,
		`id="reply-rule-preview"`,
		`id="drawer-reply-send"`,
		`id="drawer-note-toggle"`,
		`id="set-track-outgoing-waiting"`,
		`id="drawer-load-thread"`,
		`id="drawer-load-around"`,
		`id="lightbox-modal"`,
		`id="lightbox-img"`,
		`id="lightbox-download"`,
		`id="lightbox-close"`,
		`id="rx-popover"`,
		`id="rx-quick-row"`,
		`id="rx-custom-input"`,
	} {
		if !strings.Contains(htmlSrc, want) {
			t.Fatalf("missing expected UI control %s in index.html", want)
		}
	}

	// Verify global keydown handler guards IME composition (isComposing / keyCode === 229) BEFORE handling Escape,
	// and app.js does not reference removed #link-app or window.confirm.
	appBytes, err := fs.ReadFile(StaticFS, "static/app.js")
	if err != nil {
		t.Fatalf("read static/app.js: %v", err)
	}
	appSrc := string(appBytes)
	if strings.Contains(appSrc, "link-app") || strings.Contains(appSrc, "linkApp") {
		t.Fatalf("app.js must not reference removed #link-app")
	}
	if strings.Contains(appSrc, "window.confirm") {
		t.Fatalf("app.js must use built-in #confirm-modal instead of window.confirm")
	}
	keydownRe := regexp.MustCompile(`(?s)document\.addEventListener\("keydown",\s*\(ev\)\s*=>\s*\{(.*?)\n  \}\);`)
	kdMatches := keydownRe.FindAllStringSubmatch(appSrc, -1)
	foundEscapeHandler := false
	for _, m := range kdMatches {
		body := m[1]
		escIdx := strings.Index(body, `ev.key === "Escape"`)
		if escIdx < 0 {
			continue
		}
		foundEscapeHandler = true
		compIdx := strings.Index(body, "ev.isComposing")
		key229Idx := strings.Index(body, "ev.keyCode === 229")
		if compIdx < 0 || key229Idx < 0 || compIdx >= escIdx || key229Idx >= escIdx {
			t.Fatalf("global keydown handler must check ev.isComposing and ev.keyCode === 229 before Escape (comp=%d key229=%d esc=%d)", compIdx, key229Idx, escIdx)
		}
	}
	if !foundEscapeHandler {
		t.Fatalf("could not locate global document keydown Escape handler in app.js")
	}
	if strings.Index(htmlSrc, "/static/i18n.js") >= strings.Index(htmlSrc, "/static/app.js") {
		t.Fatalf("i18n.js must load before app.js")
	}
	if strings.Index(htmlSrc, "/static/markdown.js") < 0 ||
		strings.Index(htmlSrc, "/static/markdown.js") >= strings.Index(htmlSrc, "/static/app.js") {
		t.Fatalf("markdown.js must load before app.js")
	}

	// XSS payload returned safely as JSON without HTML reflection.
	xss := `<script>alert("xss")</script><img src=x onerror=alert(1)>`
	_, upsertErr := te.db.UpsertItem(store.Item{
		UnitKey:     "thread:xss-1",
		State:       "reply",
		NeedsReply:  true,
		TriggerKind: "mention",
		SenderName:  xss,
		Preview:     xss,
		DesktopURL:  "javascript:alert(1)",
		WebURL:      "data:text/html,<script>alert(1)</script>",
	})
	if upsertErr != nil {
		t.Fatalf("upsert xss item: %v", upsertErr)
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
		if !strings.Contains(htmlSrc, `<option value="`+loc+`">`) {
			t.Fatalf("missing language option value=%q in <select id=\"set-language\">", loc)
		}
	}

	// Verify i18n.js defaults explicitly to "ja" (never guesses navigator.language) and omits removed drawer.openApp keys.
	if strings.Contains(i18nSrc, "navigator.language") {
		t.Fatalf("i18n.js must default to \"ja\" instead of guessing navigator.language")
	}
	if _, hasOpenApp := enTable["drawer.openApp"]; hasOpenApp {
		t.Fatalf("removed key drawer.openApp must not exist in i18n.js")
	}
	if _, hasOpenAppTip := enTable["drawer.openAppTip"]; hasOpenAppTip {
		t.Fatalf("removed key drawer.openAppTip must not exist in i18n.js")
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

	// Every literal t("...") call in app.js, markdown.js, and i18n.js must exist in MESSAGES.
	mdBytes, _ := fs.ReadFile(StaticFS, "static/markdown.js")
	mdSrc := string(mdBytes)
	jsKeyRe := regexp.MustCompile(`\bt\("([^"]+)"`)
	for _, src := range []string{appSrc, mdSrc, i18nSrc} {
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

func (a realSyncAdapter) Backfill(ctx context.Context, hours int) (any, error) {
	return a.m.Backfill(ctx, hours)
}

func (a realSyncAdapter) Reload(conn config.ResolvedConnection) {
	a.m.Reload(conn)
}

func (a realSyncAdapter) Status() any {
	return a.m.Status()
}

func (a realSyncAdapter) ReplyToItem(ctx context.Context, unitKey, text string) (*ReplyResult, error) {
	res, err := a.m.ReplyToItem(ctx, unitKey, text)
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, nil
	}
	return &ReplyResult{
		Item:          res.Item,
		PostID:        res.PostID,
		MatchedAction: res.MatchedAction,
		MatchedToken:  res.MatchedToken,
	}, nil
}

func (a realSyncAdapter) LoadFullThread(ctx context.Context, unitKey string) ([]store.Message, error) {
	return a.m.LoadFullThread(ctx, unitKey)
}

func (a realSyncAdapter) LoadContext(ctx context.Context, unitKey, mode string) (*ContextResult, error) {
	res, err := a.m.LoadContext(ctx, unitKey, mode)
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, nil
	}
	return &ContextResult{
		Messages:    res.Messages,
		Mode:        res.Mode,
		FocalPostID: res.FocalPostID,
		Count:       res.Count,
	}, nil
}

func (a realSyncAdapter) ToggleReaction(ctx context.Context, unitKey, postID, emojiName string, add bool) (*ReactionResult, error) {
	res, err := a.m.ToggleReaction(ctx, unitKey, postID, emojiName, add)
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, nil
	}
	return &ReactionResult{
		Item:          res.Item,
		PostID:        res.PostID,
		EmojiName:     res.EmojiName,
		Added:         res.Added,
		Reactions:     res.Reactions,
		MatchedAction: res.MatchedAction,
		MatchedToken:  res.MatchedToken,
	}, nil
}

func (a realSyncAdapter) ProxyFile(ctx context.Context, fileID string, thumbnail bool) (*FileStream, error) {
	res, err := a.m.ProxyFile(ctx, fileID, thumbnail)
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, nil
	}
	return &FileStream{
		Body:        res.Body,
		ContentType: res.ContentType,
		Filename:    res.Filename,
		Size:        res.Size,
	}, nil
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

	// Direct reply in demo mode triggers unified reply-keyword rule ("我看下" -> task)
	targetKey := itemsResp.Items[0].UnitKey
	replyRec := doReq(t, router, http.MethodPost, "/api/items/"+targetKey+"/reply", map[string]any{
		"message": "收到，我看下之后同步给你",
	})
	if replyRec.Code != http.StatusOK {
		t.Fatalf("POST /api/items/%s/reply in demo mode: %d (%s)", targetKey, replyRec.Code, replyRec.Body.String())
	}
	var replyResp struct {
		Item          *store.Item    `json:"item"`
		PostID        string         `json:"post_id"`
		MatchedAction string         `json:"matched_action"`
		MatchedToken  string         `json:"matched_token"`
		Counts        map[string]int `json:"counts"`
	}
	if err := json.Unmarshal(replyRec.Body.Bytes(), &replyResp); err != nil {
		t.Fatalf("unmarshal demo reply: %v", err)
	}
	if replyResp.PostID == "" || replyResp.MatchedAction != "task" || replyResp.MatchedToken != "我看下" ||
		replyResp.Item == nil || replyResp.Item.State != "task" {
		t.Fatalf("unexpected demo reply response: %+v", replyResp)
	}

	// Load full thread and surrounding channel context in demo mode
	threadRec := doReq(t, router, http.MethodPost, "/api/items/"+targetKey+"/load-thread", nil)
	if threadRec.Code != http.StatusOK {
		t.Fatalf("POST /api/items/%s/load-thread in demo mode: %d (%s)", targetKey, threadRec.Code, threadRec.Body.String())
	}
	var threadResp struct {
		Messages    []store.Message `json:"messages"`
		Mode        string          `json:"mode"`
		FocalPostID string          `json:"focal_post_id"`
		Count       int             `json:"count"`
	}
	if err := json.Unmarshal(threadRec.Body.Bytes(), &threadResp); err != nil {
		t.Fatalf("unmarshal demo load-thread: %v", err)
	}
	if threadResp.Count < 1 || len(threadResp.Messages) != threadResp.Count {
		t.Fatalf("unexpected demo load-thread response: %+v", threadResp)
	}

	ctxRec := doReq(t, router, http.MethodPost, "/api/items/"+targetKey+"/load-thread", map[string]any{"mode": "channel"})
	if ctxRec.Code != http.StatusOK {
		t.Fatalf("POST /api/items/%s/load-thread mode=channel in demo mode: %d (%s)", targetKey, ctxRec.Code, ctxRec.Body.String())
	}
	var ctxResp struct {
		Messages []store.Message `json:"messages"`
		Mode     string          `json:"mode"`
		Count    int             `json:"count"`
	}
	if err := json.Unmarshal(ctxRec.Body.Bytes(), &ctxResp); err != nil {
		t.Fatalf("unmarshal demo channel context: %v", err)
	}
	if ctxResp.Mode != "channel" || ctxResp.Count < 2 {
		t.Fatalf("expected channel context messages in demo mode, got %+v", ctxResp)
	}

	// Inline emoji reaction toggle in demo mode
	rxRec := doReq(t, router, http.MethodPost, "/api/items/"+targetKey+"/reactions", map[string]any{
		"emoji":  "eyes",
		"action": "add",
	})
	if rxRec.Code != http.StatusOK {
		t.Fatalf("POST /api/items/%s/reactions in demo mode: %d (%s)", targetKey, rxRec.Code, rxRec.Body.String())
	}

	// Demo proxied PNG image (inline) & TXT file (attachment)
	imgRec := doReq(t, router, http.MethodGet, "/api/files/demo-file-img-01/thumbnail", nil)
	if imgRec.Code != http.StatusOK || imgRec.Header().Get("Content-Type") != "image/png" ||
		!strings.HasPrefix(imgRec.Header().Get("Content-Disposition"), "inline") {
		t.Fatalf("unexpected demo PNG proxy response: code=%d ct=%q disp=%q",
			imgRec.Code, imgRec.Header().Get("Content-Type"), imgRec.Header().Get("Content-Disposition"))
	}
	docRec := doReq(t, router, http.MethodGet, "/api/files/demo-file-doc-01", nil)
	if docRec.Code != http.StatusOK || !strings.HasPrefix(docRec.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("unexpected demo TXT proxy response: code=%d disp=%q",
			docRec.Code, docRec.Header().Get("Content-Disposition"))
	}

	// Demo mode backfill succeeds cleanly
	bfRec := doReq(t, router, http.MethodPost, "/api/sync/backfill", map[string]any{"hours": 48})
	if bfRec.Code != http.StatusOK {
		t.Fatalf("POST /api/sync/backfill in demo mode: %d (%s)", bfRec.Code, bfRec.Body.String())
	}
	bfBody := decodeMap(t, bfRec)
	if bfBody["ok"] != true {
		t.Fatalf("expected ok=true from demo backfill, got %+v", bfBody)
	}

	// Demo mode directory exposes seeded users and public/private channels
	dirRec := doReq(t, router, http.MethodGet, "/api/directory", nil)
	if dirRec.Code != http.StatusOK {
		t.Fatalf("GET /api/directory in demo mode: %d (%s)", dirRec.Code, dirRec.Body.String())
	}
	var dirResp struct {
		Users    []directoryUser    `json:"users"`
		Channels []directoryChannel `json:"channels"`
	}
	if err := json.Unmarshal(dirRec.Body.Bytes(), &dirResp); err != nil {
		t.Fatalf("unmarshal demo directory: %v", err)
	}
	if len(dirResp.Users) < 4 || len(dirResp.Channels) < 3 {
		t.Fatalf("expected seeded demo users & channels in /api/directory, got users=%d channels=%d", len(dirResp.Users), len(dirResp.Channels))
	}
	for _, ch := range dirResp.Channels {
		if ch.Type == "D" || ch.Type == "G" {
			t.Fatalf("directory channels must exclude DM/GM types, got %+v", ch)
		}
	}
}
