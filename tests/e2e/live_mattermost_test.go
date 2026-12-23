//go:build e2e

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mattermost/mattermost/server/public/model"

	"mattermost-helper/internal/applog"
	"mattermost-helper/internal/config"
	"mattermost-helper/internal/store"
	syncmgr "mattermost-helper/internal/sync"
	"mattermost-helper/internal/web"
)

const (
	defaultE2EURL  = "http://mattermost:8065"
	e2ePassword    = "MattermostE2E!2026"
	pollInterval   = 150 * time.Millisecond
	wsPollTimeout  = 15 * time.Second
	connectTimeout = 30 * time.Second
)

type syncAdapter struct {
	m *syncmgr.Manager
}

func (a syncAdapter) SyncNow(ctx context.Context) (any, error) {
	return a.m.SyncNow(ctx), nil
}

func (a syncAdapter) Backfill(ctx context.Context, hours int) (any, error) {
	res, err := a.m.Backfill(ctx, hours)
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (a syncAdapter) Reload(conn config.ResolvedConnection) {
	a.m.Reload(conn)
}

func (a syncAdapter) Status() any {
	return a.m.Status()
}

func (a syncAdapter) ReplyToItem(ctx context.Context, unitKey, text string) (*web.ReplyResult, error) {
	res, err := a.m.ReplyToItem(ctx, unitKey, text)
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, nil
	}
	return &web.ReplyResult{
		Item:          res.Item,
		PostID:        res.PostID,
		MatchedAction: res.MatchedAction,
		MatchedToken:  res.MatchedToken,
	}, nil
}

func (a syncAdapter) LoadFullThread(ctx context.Context, unitKey string) ([]store.Message, error) {
	return a.m.LoadFullThread(ctx, unitKey)
}

func (a syncAdapter) LoadContext(ctx context.Context, unitKey, mode string) (*web.ContextResult, error) {
	res, err := a.m.LoadContext(ctx, unitKey, mode)
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, nil
	}
	return &web.ContextResult{
		Messages:    res.Messages,
		Mode:        res.Mode,
		FocalPostID: res.FocalPostID,
		Count:       res.Count,
	}, nil
}

func (a syncAdapter) ToggleReaction(ctx context.Context, unitKey, postID, emojiName string, add bool) (*web.ReactionResult, error) {
	res, err := a.m.ToggleReaction(ctx, unitKey, postID, emojiName, add)
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, nil
	}
	return &web.ReactionResult{
		Item:          res.Item,
		PostID:        res.PostID,
		EmojiName:     res.EmojiName,
		Added:         res.Added,
		Reactions:     res.Reactions,
		MatchedAction: res.MatchedAction,
		MatchedToken:  res.MatchedToken,
	}, nil
}

func (a syncAdapter) ProxyFile(ctx context.Context, fileID string, thumbnail bool) (*web.FileStream, error) {
	res, err := a.m.ProxyFile(ctx, fileID, thumbnail)
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, nil
	}
	return &web.FileStream{
		Body:        res.Body,
		ContentType: res.ContentType,
		Filename:    res.Filename,
		Size:        res.Size,
	}, nil
}

type helperStack struct {
	db          *store.DB
	settings    *config.SettingsStore
	connections *config.ConnectionStore
	broadcaster *web.Broadcaster
	syncMgr     *syncmgr.Manager
	server      *httptest.Server
	cancel      context.CancelFunc
	closed      bool
}

func startHelperStack(t *testing.T, dataDir string, opts ...syncmgr.Option) *helperStack {
	t.Helper()

	db, err := store.Open(filepath.Join(dataDir, "mm_helper.db"))
	if err != nil {
		t.Fatalf("store.Open(%s): %v", dataDir, err)
	}

	settingsStore := config.NewSettingsStore(dataDir)
	_ = settingsStore.Load()
	connStore := config.NewConnectionStore(dataDir)

	env := config.EnvConfig{
		DataDir:   dataDir,
		Host:      "127.0.0.1",
		Port:      0,
		DemoMode:  false,
		VerifySSL: true,
	}
	resolved := connStore.Resolve(env)

	broadcaster := web.NewBroadcaster()
	mgr := syncmgr.NewManager(false, resolved, db, settingsStore, broadcaster.Publish, opts...)

	router, _, err := web.NewRouter(web.RouterConfig{
		Env:         env,
		DB:          db,
		Settings:    settingsStore,
		Connections: connStore,
		Sync:        syncAdapter{m: mgr},
		Broadcaster: broadcaster,
		DesktopMode: false,
	})
	if err != nil {
		_ = db.Close()
		t.Fatalf("web.NewRouter: %v", err)
	}

	srv := httptest.NewServer(router)
	ctx, cancel := context.WithCancel(context.Background())
	mgr.Start(ctx)

	return &helperStack{
		db:          db,
		settings:    settingsStore,
		connections: connStore,
		broadcaster: broadcaster,
		syncMgr:     mgr,
		server:      srv,
		cancel:      cancel,
	}
}

func (h *helperStack) Close() {
	if h == nil || h.closed {
		return
	}
	h.closed = true
	h.cancel()
	h.broadcaster.Close()
	h.server.Close()
	h.syncMgr.Stop()
	_ = h.db.Close()
}

type sseClient struct {
	cancel context.CancelFunc
	events chan map[string]any
	mu     sync.Mutex
	seen   []map[string]any
	done   chan struct{}
}

func connectSSE(t *testing.T, baseURL string) *sseClient {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/events", nil)
	if err != nil {
		cancel()
		t.Fatalf("build SSE request: %v", err)
	}
	req.Header.Set("Accept", "text/event-stream")

	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		cancel()
		t.Fatalf("connect SSE: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		cancel()
		t.Fatalf("SSE status=%d body=%s", resp.StatusCode, string(body))
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		_ = resp.Body.Close()
		cancel()
		t.Fatalf("unexpected SSE Content-Type: %q", ct)
	}

	sc := &sseClient{
		cancel: cancel,
		events: make(chan map[string]any, 256),
		done:   make(chan struct{}),
	}

	go func() {
		defer close(sc.done)
		defer resp.Body.Close()
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			line := scanner.Text()
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			raw := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if raw == "" {
				continue
			}
			var payload map[string]any
			if err := json.Unmarshal([]byte(raw), &payload); err != nil {
				continue
			}
			sc.mu.Lock()
			sc.seen = append(sc.seen, payload)
			sc.mu.Unlock()
			select {
			case sc.events <- payload:
			default:
			}
		}
	}()

	return sc
}

func (s *sseClient) WaitFor(t *testing.T, timeout time.Duration, desc string, match func(map[string]any) bool) map[string]any {
	t.Helper()

	s.mu.Lock()
	for _, ev := range s.seen {
		if match(ev) {
			s.mu.Unlock()
			return ev
		}
	}
	s.mu.Unlock()

	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		select {
		case ev := <-s.events:
			if match(ev) {
				return ev
			}
		case <-deadline.C:
			s.mu.Lock()
			snapshot := append([]map[string]any(nil), s.seen...)
			s.mu.Unlock()
			t.Fatalf("timed out after %s waiting for SSE event (%s); seen=%d events=%v", timeout, desc, len(snapshot), snapshot)
			return nil
		}
	}
}

func (s *sseClient) Close() {
	if s == nil {
		return
	}
	s.cancel()
	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
	}
}

type healthResp struct {
	OK      bool           `json:"ok"`
	Desktop bool           `json:"desktop"`
	Sync    syncmgr.Status `json:"sync"`
}

type itemsListResp struct {
	Items  []store.Item   `json:"items"`
	Counts map[string]int `json:"counts"`
	Sync   syncmgr.Status `json:"sync"`
}

type itemDetailResp struct {
	Item     store.Item      `json:"item"`
	Messages []store.Message `json:"messages"`
}

type itemPatchResp struct {
	Item   store.Item     `json:"item"`
	Counts map[string]int `json:"counts"`
}

type itemReplyResp struct {
	Item          *store.Item    `json:"item"`
	PostID        string         `json:"post_id"`
	MatchedAction string         `json:"matched_action"`
	MatchedToken  string         `json:"matched_token"`
	Counts        map[string]int `json:"counts"`
}

type bulkClearFYIResp struct {
	Cleared      int            `json:"cleared"`
	ClearedItems []store.Item   `json:"cleared_items"`
	Counts       map[string]int `json:"counts"`
}

type bulkClearDoneResp struct {
	Deleted int            `json:"deleted"`
	Counts  map[string]int `json:"counts"`
}

type directoryUser struct {
	ID          string `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
}

type directoryChannel struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Type        string `json:"type"`
	TeamName    string `json:"team_name"`
}

type directoryResp struct {
	Users    []directoryUser    `json:"users"`
	Channels []directoryChannel `json:"channels"`
}

type backfillResp struct {
	OK     bool               `json:"ok"`
	Result syncmgr.SyncResult `json:"result"`
	Sync   syncmgr.Status     `json:"sync"`
}

type bulkRestoreResp struct {
	Restored int            `json:"restored"`
	Counts   map[string]int `json:"counts"`
}

type loadThreadResp struct {
	Messages    []store.Message `json:"messages"`
	Mode        string          `json:"mode"`
	FocalPostID string          `json:"focal_post_id"`
	Count       int             `json:"count"`
}

type itemReactionResp struct {
	Item          *store.Item             `json:"item"`
	PostID        string                  `json:"post_id"`
	EmojiName     string                  `json:"emoji_name"`
	Added         bool                    `json:"added"`
	Reactions     []store.MessageReaction `json:"reactions"`
	MatchedAction string                  `json:"matched_action"`
	MatchedToken  string                  `json:"matched_token"`
	Counts        map[string]int          `json:"counts"`
}

type apiErrorResp struct {
	Error  string `json:"error"`
	Detail string `json:"detail"`
	Code   string `json:"code"`
}

func doRawHTTPResp(t *testing.T, method, rawURL string, headers map[string]string, body []byte) (int, http.Header, []byte) {
	t.Helper()

	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, rawURL, reader)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, rawURL, err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("http %s %s: %v", method, rawURL, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response %s %s: %v", method, rawURL, err)
	}
	return resp.StatusCode, resp.Header.Clone(), raw
}

func doRawHTTP(t *testing.T, method, rawURL string, headers map[string]string, body []byte) (int, []byte) {
	t.Helper()
	code, _, raw := doRawHTTPResp(t, method, rawURL, headers, body)
	return code, raw
}

func doJSON(t *testing.T, method, rawURL string, body any) (int, []byte) {
	t.Helper()

	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request %s %s: %v", method, rawURL, err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, rawURL, reader)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, rawURL, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("http %s %s: %v", method, rawURL, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response %s %s: %v", method, rawURL, err)
	}
	return resp.StatusCode, raw
}

func getHealth(t *testing.T, baseURL string) healthResp {
	t.Helper()
	code, raw := doJSON(t, http.MethodGet, baseURL+"/api/health", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/health status=%d body=%s", code, string(raw))
	}
	var out healthResp
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode /api/health: %v (raw=%s)", err, string(raw))
	}
	return out
}

func listItemsFiltered(t *testing.T, baseURL, state, query, channel, tag string) itemsListResp {
	t.Helper()
	q := url.Values{}
	if state != "" {
		q.Set("state", state)
	}
	if query != "" {
		q.Set("q", query)
	}
	if channel != "" {
		q.Set("channel", channel)
	}
	if tag != "" {
		q.Set("tag", tag)
	}
	u := baseURL + "/api/items"
	if encoded := q.Encode(); encoded != "" {
		u += "?" + encoded
	}
	code, raw := doJSON(t, http.MethodGet, u, nil)
	if code != http.StatusOK {
		t.Fatalf("GET %s status=%d body=%s", u, code, string(raw))
	}
	var out itemsListResp
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode %s: %v (raw=%s)", u, err, string(raw))
	}
	return out
}

func listItems(t *testing.T, baseURL, state string) itemsListResp {
	t.Helper()
	return listItemsFiltered(t, baseURL, state, "", "", "")
}

func getItemDetail(t *testing.T, baseURL, unitKey string) (int, *itemDetailResp) {
	t.Helper()
	u := baseURL + "/api/items/" + url.PathEscape(unitKey)
	code, raw := doJSON(t, http.MethodGet, u, nil)
	if code == http.StatusNotFound {
		return code, nil
	}
	if code != http.StatusOK {
		t.Fatalf("GET %s status=%d body=%s", u, code, string(raw))
	}
	var out itemDetailResp
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode %s: %v (raw=%s)", u, err, string(raw))
	}
	return code, &out
}

func patchItem(t *testing.T, baseURL, unitKey string, patch map[string]any) itemPatchResp {
	t.Helper()
	u := baseURL + "/api/items/" + url.PathEscape(unitKey)
	code, raw := doJSON(t, http.MethodPatch, u, patch)
	if code != http.StatusOK {
		t.Fatalf("PATCH %s status=%d body=%s", u, code, string(raw))
	}
	var out itemPatchResp
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode PATCH %s: %v (raw=%s)", u, err, string(raw))
	}
	return out
}

func replyToItem(t *testing.T, baseURL, unitKey, message string) itemReplyResp {
	t.Helper()
	u := baseURL + "/api/items/" + url.PathEscape(unitKey) + "/reply"
	code, raw := doJSON(t, http.MethodPost, u, map[string]any{
		"message": message,
	})
	if code != http.StatusOK {
		t.Fatalf("POST %s status=%d body=%s", u, code, string(raw))
	}
	var out itemReplyResp
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode POST %s: %v (raw=%s)", u, err, string(raw))
	}
	return out
}

func loadContext(t *testing.T, baseURL, unitKey string, body any) loadThreadResp {
	t.Helper()
	u := baseURL + "/api/items/" + url.PathEscape(unitKey) + "/load-thread"
	code, raw := doJSON(t, http.MethodPost, u, body)
	if code != http.StatusOK {
		t.Fatalf("POST %s status=%d body=%s", u, code, string(raw))
	}
	var out loadThreadResp
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode POST %s: %v (raw=%s)", u, err, string(raw))
	}
	return out
}

func loadFullThread(t *testing.T, baseURL, unitKey string) loadThreadResp {
	t.Helper()
	return loadContext(t, baseURL, unitKey, nil)
}

func toggleReaction(t *testing.T, baseURL, unitKey, postID, emoji, action string) itemReactionResp {
	t.Helper()
	u := baseURL + "/api/items/" + url.PathEscape(unitKey) + "/reactions"
	code, raw := doJSON(t, http.MethodPost, u, map[string]any{
		"post_id": postID,
		"emoji":   emoji,
		"action":  action,
	})
	if code != http.StatusOK {
		t.Fatalf("POST %s status=%d body=%s", u, code, string(raw))
	}
	var out itemReactionResp
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode POST %s: %v (raw=%s)", u, err, string(raw))
	}
	return out
}

func buildTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 64, 48))
	for y := 0; y < 48; y++ {
		for x := 0; x < 64; x++ {
			c := color.RGBA{R: 30, G: 41, B: 59, A: 255}
			if x >= 12 && x < 52 && y >= 10 && y < 38 {
				c = color.RGBA{R: 16, G: 185, B: 129, A: 255}
			}
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode test PNG: %v", err)
	}
	return buf.Bytes()
}

func assertNoAuthOrPATLeak(t *testing.T, label string, hdr http.Header, pat string) {
	t.Helper()
	for k, vals := range hdr {
		if strings.EqualFold(k, "Authorization") {
			t.Fatalf("%s: response must not contain Authorization header", label)
		}
		for _, v := range vals {
			if pat != "" && strings.Contains(v, pat) {
				t.Fatalf("%s: response header %q leaked PAT", label, k)
			}
		}
	}
}

func bulkClearFYI(t *testing.T, baseURL string) bulkClearFYIResp {
	t.Helper()
	code, raw := doJSON(t, http.MethodPost, baseURL+"/api/items/bulk-clear-fyi", nil)
	if code != http.StatusOK {
		t.Fatalf("POST /api/items/bulk-clear-fyi status=%d body=%s", code, string(raw))
	}
	var out bulkClearFYIResp
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode bulk-clear-fyi: %v (raw=%s)", err, string(raw))
	}
	return out
}

func bulkRestore(t *testing.T, baseURL string, items []map[string]any) bulkRestoreResp {
	t.Helper()
	code, raw := doJSON(t, http.MethodPost, baseURL+"/api/items/bulk-restore", map[string]any{
		"items": items,
	})
	if code != http.StatusOK {
		t.Fatalf("POST /api/items/bulk-restore status=%d body=%s", code, string(raw))
	}
	var out bulkRestoreResp
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode bulk-restore: %v (raw=%s)", err, string(raw))
	}
	return out
}

func getSettings(t *testing.T, baseURL string) config.UserSettings {
	t.Helper()
	code, raw := doJSON(t, http.MethodGet, baseURL+"/api/settings", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/settings status=%d body=%s", code, string(raw))
	}
	var out config.UserSettings
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode /api/settings: %v (raw=%s)", err, string(raw))
	}
	return out
}

func putSettings(t *testing.T, baseURL string, settings config.UserSettings) config.UserSettings {
	t.Helper()
	code, raw := doJSON(t, http.MethodPut, baseURL+"/api/settings", settings)
	if code != http.StatusOK {
		t.Fatalf("PUT /api/settings status=%d body=%s", code, string(raw))
	}
	var out config.UserSettings
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode PUT /api/settings: %v (raw=%s)", err, string(raw))
	}
	return out
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() (bool, string)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastMsg string
	for {
		ok, msg := cond()
		if ok {
			return
		}
		lastMsg = msg
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s (last=%s)", timeout, desc, lastMsg)
		}
		time.Sleep(pollInterval)
	}
}

func waitForConnected(t *testing.T, baseURL, expectedUsername string) healthResp {
	t.Helper()
	var latest healthResp
	waitUntil(t, connectTimeout, fmt.Sprintf("sync.state==connected for %q", expectedUsername), func() (bool, string) {
		latest = getHealth(t, baseURL)
		meName := ""
		if latest.Sync.Me != nil {
			meName = latest.Sync.Me.Username
		}
		errStr := ""
		if latest.Sync.Error != nil {
			errStr = *latest.Sync.Error
		}
		if latest.Sync.State == "connected" && meName == expectedUsername {
			return true, ""
		}
		return false, fmt.Sprintf("state=%q me=%q err=%q", latest.Sync.State, meName, errStr)
	})
	return latest
}

func waitForItem(t *testing.T, baseURL, unitKey, desc string, check func(*store.Item) (bool, string)) *itemDetailResp {
	t.Helper()
	var detail *itemDetailResp
	waitUntil(t, wsPollTimeout, desc, func() (bool, string) {
		code, d := getItemDetail(t, baseURL, unitKey)
		if code == http.StatusNotFound || d == nil {
			return false, "not found (404)"
		}
		ok, reason := check(&d.Item)
		if ok {
			detail = d
			return true, ""
		}
		return false, fmt.Sprintf("state=%q trigger=%q needs_reply=%t priority=%q tag=%q latest=%q (%s)",
			d.Item.State, d.Item.TriggerKind, d.Item.NeedsReply, d.Item.Priority, d.Item.Tag, d.Item.LatestPostID, reason)
	})
	return detail
}

func assertNotCaptured(t *testing.T, baseURL, unitKey, label string) {
	t.Helper()
	code, d := getItemDetail(t, baseURL, unitKey)
	if code != http.StatusNotFound || d != nil {
		t.Fatalf("%s: expected unit_key %q to NOT be captured, but got status=%d item=%+v", label, unitKey, code, d)
	}
}

func assertDeepLinks(t *testing.T, label string, item store.Item, teamName, postID string) {
	t.Helper()
	wantPL := "/" + teamName + "/pl/" + postID
	if strings.Contains(item.WebURL, "/_redirect/pl/") {
		t.Fatalf("%s: web_url must NOT contain /_redirect/pl/, got %q", label, item.WebURL)
	}
	if strings.Contains(item.DesktopURL, "/_redirect/pl/") {
		t.Fatalf("%s: desktop_url must NOT contain /_redirect/pl/, got %q", label, item.DesktopURL)
	}
	if !strings.Contains(item.WebURL, wantPL) {
		t.Fatalf("%s: expected web_url to contain %q, got %q", label, wantPL, item.WebURL)
	}
	if !strings.HasPrefix(item.DesktopURL, "mattermost://") {
		t.Fatalf("%s: expected desktop_url to start with mattermost://, got %q", label, item.DesktopURL)
	}
	if !strings.Contains(item.DesktopURL, wantPL) {
		t.Fatalf("%s: expected desktop_url to contain %q, got %q", label, wantPL, item.DesktopURL)
	}
}

func equalInt64Ptr(a, b *int64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func snapshotPatch(it store.Item) map[string]any {
	return map[string]any{
		"state":           it.State,
		"prev_state":      it.PrevState,
		"needs_reply":     it.NeedsReply,
		"waiting_since":   it.WaitingSince,
		"snooze_until":    it.SnoozeUntil,
		"waiting_overdue": it.WaitingOverdue,
		"unread_count":    it.UnreadCount,
		"due_at":          it.DueAt,
	}
}

type mmBootstrap struct {
	mmURL         string
	suffix        string
	meUser        *model.User
	aliceUser     *model.User
	bobUser       *model.User
	meClient      *model.Client4
	aliceClient   *model.Client4
	bobClient     *model.Client4
	pat           string
	team          *model.Team
	chInfra       *model.Channel
	chWatercooler *model.Channel
	dmAlice       *model.Channel
	selfDM        *model.Channel
	gmChannel     *model.Channel
}

func bootstrapMattermost(t *testing.T, mmURL string) *mmBootstrap {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	anon := model.NewAPIv4Client(mmURL)

	// Confirm real Mattermost server is reachable.
	waitUntil(t, 20*time.Second, "Mattermost /system/ping", func() (bool, string) {
		status, _, err := anon.GetPing(ctx)
		if err != nil {
			return false, err.Error()
		}
		return strings.EqualFold(status, "OK"), status
	})

	suffix := ""
	meClient := model.NewAPIv4Client(mmURL)

	// Create first user `me` (automatically receives system_admin on a fresh server).
	// If the server was not fresh, log in as existing `me` and use a unique suffix for colleagues/team.
	meUser, _, err := anon.CreateUser(ctx, &model.User{
		Username:  "me",
		Email:     "me@acme.test",
		Password:  e2ePassword,
		FirstName: "Kenji",
		LastName:  "Tanaka",
	})
	if err != nil {
		loggedIn, _, loginErr := meClient.Login(ctx, "me", e2ePassword)
		if loginErr != nil {
			t.Fatalf("create user 'me' failed (%v) and fallback login failed (%v)", err, loginErr)
		}
		meUser = loggedIn
		suffix = fmt.Sprintf("_%d", time.Now().Unix()%100000)
		t.Logf("Mattermost server not fresh; reusing system_admin %q with suffix %q", meUser.Username, suffix)
	} else {
		if _, _, err := meClient.Login(ctx, meUser.Username, e2ePassword); err != nil {
			t.Fatalf("login as %q: %v", meUser.Username, err)
		}
	}

	// Ensure Personal Access Tokens are enabled on the live server.
	if cfg, _, cfgErr := meClient.GetConfig(ctx); cfgErr == nil && cfg != nil {
		if cfg.ServiceSettings.EnableUserAccessTokens == nil || !*cfg.ServiceSettings.EnableUserAccessTokens {
			enabled := true
			cfg.ServiceSettings.EnableUserAccessTokens = &enabled
			if _, _, updErr := meClient.UpdateConfig(ctx, cfg); updErr != nil {
				t.Fatalf("enable UserAccessTokens: %v", updErr)
			}
		}
	}

	// Create a REAL Personal Access Token (PAT) for `me`.
	patObj, _, err := meClient.CreateUserAccessToken(ctx, meUser.Id, "mm-helper-e2e"+suffix, 0)
	if err != nil {
		t.Fatalf("CreateUserAccessToken for %q: %v", meUser.Username, err)
	}
	if strings.TrimSpace(patObj.Token) == "" {
		t.Fatalf("CreateUserAccessToken returned empty token")
	}
	t.Logf("Bootstrapped real PAT for user=%q hint=%s", meUser.Username, config.MaskToken(patObj.Token))

	// Create colleagues `alice` and `bob` via admin client and log them in.
	aliceUsername := "alice" + suffix
	bobUsername := "bob" + suffix

	aliceUser, _, err := meClient.CreateUser(ctx, &model.User{
		Username:  aliceUsername,
		Email:     aliceUsername + "@acme.test",
		Password:  e2ePassword,
		FirstName: "Alice",
		LastName:  "Wang",
	})
	if err != nil {
		t.Fatalf("CreateUser(%q): %v", aliceUsername, err)
	}
	bobUser, _, err := meClient.CreateUser(ctx, &model.User{
		Username:  bobUsername,
		Email:     bobUsername + "@acme.test",
		Password:  e2ePassword,
		FirstName: "Bob",
		LastName:  "Smith",
	})
	if err != nil {
		t.Fatalf("CreateUser(%q): %v", bobUsername, err)
	}

	aliceClient := model.NewAPIv4Client(mmURL)
	if _, _, err := aliceClient.Login(ctx, aliceUser.Username, e2ePassword); err != nil {
		t.Fatalf("login alice: %v", err)
	}
	bobClient := model.NewAPIv4Client(mmURL)
	if _, _, err := bobClient.Login(ctx, bobUser.Username, e2ePassword); err != nil {
		t.Fatalf("login bob: %v", err)
	}

	// Create team `acme` (or `acme-<suffix>` if non-fresh).
	teamName := "acme"
	if suffix != "" {
		teamName = "acme-" + strings.TrimPrefix(suffix, "_")
	}
	team, _, err := meClient.CreateTeam(ctx, &model.Team{
		Name:        teamName,
		DisplayName: "Acme Corp",
		Type:        model.TeamOpen,
	})
	if err != nil {
		t.Fatalf("CreateTeam(%q): %v", teamName, err)
	}
	for _, u := range []*model.User{aliceUser, bobUser} {
		if _, _, err := meClient.AddTeamMember(ctx, team.Id, u.Id); err != nil {
			t.Fatalf("AddTeamMember(%s, %s): %v", team.Name, u.Username, err)
		}
	}

	// Create channels `platform-infra` and `watercooler` and add all users.
	chInfra, _, err := meClient.CreateChannel(ctx, &model.Channel{
		TeamId:      team.Id,
		Name:        "platform-infra",
		DisplayName: "Platform Infra",
		Type:        model.ChannelTypeOpen,
	})
	if err != nil {
		t.Fatalf("CreateChannel(platform-infra): %v", err)
	}
	chWatercooler, _, err := meClient.CreateChannel(ctx, &model.Channel{
		TeamId:      team.Id,
		Name:        "watercooler",
		DisplayName: "Watercooler",
		Type:        model.ChannelTypeOpen,
	})
	if err != nil {
		t.Fatalf("CreateChannel(watercooler): %v", err)
	}
	for _, ch := range []*model.Channel{chInfra, chWatercooler} {
		for _, u := range []*model.User{aliceUser, bobUser} {
			if _, _, err := meClient.AddChannelMember(ctx, ch.Id, u.Id); err != nil {
				t.Fatalf("AddChannelMember(%s, %s): %v", ch.Name, u.Username, err)
			}
		}
	}

	// Create DM(me, alice), Self-DM(me, me), and GM(me, alice, bob).
	dmAlice, _, err := meClient.CreateDirectChannel(ctx, meUser.Id, aliceUser.Id)
	if err != nil {
		t.Fatalf("CreateDirectChannel(me, alice): %v", err)
	}
	selfDM, _, err := meClient.CreateDirectChannel(ctx, meUser.Id, meUser.Id)
	if err != nil {
		t.Fatalf("CreateDirectChannel(me, me): %v", err)
	}
	gmChannel, _, err := meClient.CreateGroupChannel(ctx, []string{meUser.Id, aliceUser.Id, bobUser.Id})
	if err != nil {
		t.Fatalf("CreateGroupChannel(me, alice, bob): %v", err)
	}

	t.Logf("Bootstrapped Mattermost: team=%s chInfra=%s chWatercooler=%s dmAlice=%s selfDM=%s(name=%s) gm=%s",
		team.Name, chInfra.Id, chWatercooler.Id, dmAlice.Id, selfDM.Id, selfDM.Name, gmChannel.Id)

	return &mmBootstrap{
		mmURL:         mmURL,
		suffix:        suffix,
		meUser:        meUser,
		aliceUser:     aliceUser,
		bobUser:       bobUser,
		meClient:      meClient,
		aliceClient:   aliceClient,
		bobClient:     bobClient,
		pat:           patObj.Token,
		team:          team,
		chInfra:       chInfra,
		chWatercooler: chWatercooler,
		dmAlice:       dmAlice,
		selfDM:        selfDM,
		gmChannel:     gmChannel,
	}
}

func TestLiveMattermostEndToEnd(t *testing.T) {
	mmURL := strings.TrimRight(strings.TrimSpace(os.Getenv("MM_E2E_URL")), "/")
	if mmURL == "" {
		mmURL = defaultE2EURL
	}

	// Bootstrap real Mattermost instance, users, real PAT, team, channels, DMs, GM.
	mm := bootstrapMattermost(t, mmURL)

	// Prepare data dir: reuse MM_E2E_KEEP_DATA_DIR if provided so coordinator can inspect live UI afterwards.
	keepDir := strings.TrimSpace(os.Getenv("MM_E2E_KEEP_DATA_DIR"))
	var dataDir string
	if keepDir != "" {
		if err := os.RemoveAll(keepDir); err != nil {
			t.Fatalf("clean MM_E2E_KEEP_DATA_DIR %q: %v", keepDir, err)
		}
		if err := os.MkdirAll(keepDir, 0o755); err != nil {
			t.Fatalf("mkdir MM_E2E_KEEP_DATA_DIR %q: %v", keepDir, err)
		}
		dataDir = keepDir
		t.Logf("Persisting live E2E data directory to %s", dataDir)
	} else {
		dataDir = t.TempDir()
	}

	ctx := context.Background()
	createPost := func(client *model.Client4, post *model.Post) *model.Post {
		t.Helper()
		p, _, err := client.CreatePost(ctx, post)
		if err != nil {
			t.Fatalf("CreatePost(ch=%s, msg=%q): %v", post.ChannelId, post.Message, err)
		}
		return p
	}
	saveReaction := func(postID, emoji string) {
		t.Helper()
		_, _, err := mm.meClient.SaveReaction(ctx, &model.Reaction{
			UserId:    mm.meUser.Id,
			PostId:    postID,
			EmojiName: emoji,
		})
		if err != nil {
			t.Fatalf("SaveReaction(post=%s, emoji=%s): %v", postID, emoji, err)
		}
	}

	// =========================================================================
	// TC-01 — Zero-config start & Settings Hot-Reconnect
	// =========================================================================
	stack := startHelperStack(t, dataDir)
	defer stack.Close()

	waitUntil(t, 5*time.Second, "TC-01 initial unconfigured health state", func() (bool, string) {
		h := getHealth(t, stack.server.URL)
		if !h.OK {
			return false, "ok=false"
		}
		return h.Sync.State == "unconfigured", fmt.Sprintf("state=%q", h.Sync.State)
	})

	// Connect SSE before hot-reconnect so we observe live SSE connected + refresh events.
	sse := connectSSE(t, stack.server.URL)
	defer sse.Close()
	sse.WaitFor(t, 5*time.Second, "TC-01 initial SSE connected event", func(ev map[string]any) bool {
		return ev["type"] == "connected"
	})

	code, rawPut := doJSON(t, http.MethodPut, stack.server.URL+"/api/connection", map[string]any{
		"mm_url":     mm.mmURL,
		"mm_token":   mm.pat,
		"verify_ssl": true,
	})
	if code != http.StatusOK {
		t.Fatalf("TC-01: PUT /api/connection status=%d body=%s", code, string(rawPut))
	}
	if strings.Contains(string(rawPut), mm.pat) {
		t.Fatalf("TC-01: PUT /api/connection leaked raw PAT in response!")
	}

	code, rawConn := doJSON(t, http.MethodGet, stack.server.URL+"/api/connection", nil)
	if code != http.StatusOK {
		t.Fatalf("TC-01: GET /api/connection status=%d body=%s", code, string(rawConn))
	}
	if strings.Contains(string(rawConn), mm.pat) {
		t.Fatalf("TC-01: GET /api/connection leaked raw PAT in response!")
	}
	var connView config.ConnectionView
	if err := json.Unmarshal(rawConn, &connView); err != nil {
		t.Fatalf("TC-01: decode GET /api/connection: %v", err)
	}
	if !connView.HasToken {
		t.Fatalf("TC-01: expected has_token=true, got false")
	}
	if connView.TokenHint != config.MaskToken(mm.pat) || !strings.HasPrefix(connView.TokenHint, "••••") {
		t.Fatalf("TC-01: unexpected token_hint=%q (expected %q)", connView.TokenHint, config.MaskToken(mm.pat))
	}
	if connView.Source != "settings" {
		t.Fatalf("TC-01: expected source=settings, got %q", connView.Source)
	}
	if connView.MMURL != mm.mmURL {
		t.Fatalf("TC-01: expected mm_url=%q, got %q", mm.mmURL, connView.MMURL)
	}
	if fi, statErr := os.Stat(filepath.Join(dataDir, "connection.json")); statErr != nil {
		t.Fatalf("TC-01: stat connection.json: %v", statErr)
	} else if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("TC-01: expected connection.json mode 0600, got %o", perm)
	}

	health := waitForConnected(t, stack.server.URL, mm.meUser.Username)
	sse.WaitFor(t, 5*time.Second, "TC-01 SSE refresh on connection_updated", func(ev map[string]any) bool {
		return ev["type"] == "refresh" && ev["reason"] == "connection_updated"
	})
	t.Logf("PASS TC-01: Zero-config -> hot-reconnect connected as @%s (token_hint=%s, mode=0600, SSE connected+refresh verified)",
		health.Sync.Me.Username, connView.TokenHint)

	// =========================================================================
	// TC-02 — Deep Links Fix (/<default_team>/pl/<post_id>) + Live DM / GM / Self-DM
	// =========================================================================
	dmPost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.dmAlice.Id,
		Message:   "Hey, can you review the Q3 rollout plan today?",
	})
	dmUnitKey := "dm:" + mm.dmAlice.Id
	dmDetail := waitForItem(t, stack.server.URL, dmUnitKey, "TC-02 live DM item", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.TriggerKind == "dm" && it.LatestPostID == dmPost.Id, "waiting for DM"
	})
	assertDeepLinks(t, "TC-02 DM", dmDetail.Item, mm.team.Name, dmPost.Id)
	if dmDetail.Item.SenderName != "Alice Wang" {
		t.Fatalf("TC-02: expected DM sender_name=%q, got %q", "Alice Wang", dmDetail.Item.SenderName)
	}
	if dmDetail.Item.ChannelName != mm.aliceUser.Username {
		t.Fatalf("TC-02: expected DM channel_name=%q (not raw user1__user2), got %q", mm.aliceUser.Username, dmDetail.Item.ChannelName)
	}
	if len(dmDetail.Messages) == 0 {
		t.Fatalf("TC-02: expected stored DM message in detail response")
	}
	sse.WaitFor(t, 5*time.Second, "TC-02 SSE refresh for DM", func(ev map[string]any) bool {
		return ev["type"] == "refresh" && ev["unit_key"] == dmUnitKey
	})

	// HTTP GET the DM web_url against real Mattermost and confirm HTTP 200 (not 404!).
	noRedirectClient := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	plReq, err := http.NewRequestWithContext(ctx, http.MethodGet, dmDetail.Item.WebURL, nil)
	if err != nil {
		t.Fatalf("TC-02: build GET %s: %v", dmDetail.Item.WebURL, err)
	}
	plResp, err := noRedirectClient.Do(plReq)
	if err != nil {
		t.Fatalf("TC-02: HTTP GET DM web_url %s failed: %v", dmDetail.Item.WebURL, err)
	}
	_, _ = io.ReadAll(plResp.Body)
	_ = plResp.Body.Close()
	if plResp.StatusCode != http.StatusOK {
		t.Fatalf("TC-02: expected HTTP 200 from live Mattermost for DM web_url %s, got status=%d location=%q",
			dmDetail.Item.WebURL, plResp.StatusCode, plResp.Header.Get("Location"))
	}

	// Self-DM must never be captured.
	_ = createPost(mm.meClient, &model.Post{
		ChannelId: mm.selfDM.Id,
		Message:   "Private scratchpad reminder for myself",
	})
	selfDMKey := "dm:" + mm.selfDM.Id

	// Live GM must arrive in reply with /<default_team>/pl/<post_id> deep links.
	gmPost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.gmChannel.Id,
		Message:   "Syncing with both of you on the database migration window",
	})
	gmUnitKey := "dm:" + mm.gmChannel.Id
	gmDetail := waitForItem(t, stack.server.URL, gmUnitKey, "TC-02 live GM item", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.TriggerKind == "gm" && it.LatestPostID == gmPost.Id, "waiting for GM"
	})
	assertDeepLinks(t, "TC-02 GM", gmDetail.Item, mm.team.Name, gmPost.Id)

	// Confirm Self-DM was ignored after GM arrived over the same WS stream.
	assertNotCaptured(t, stack.server.URL, selfDMKey, "TC-02 Self-DM")
	for _, it := range listItems(t, stack.server.URL, "").Items {
		if it.ChannelID == mm.selfDM.Id {
			t.Fatalf("TC-02: Self-DM channel appeared in items list: %+v", it)
		}
	}
	t.Logf("PASS TC-02: DM (%s -> HTTP 200) & GM (%s) deep links use /%s/pl/ (zero /_redirect/pl/); Self-DM ignored",
		dmDetail.Item.WebURL, gmDetail.Item.WebURL, mm.team.Name)

	// =========================================================================
	// TC-03 — Channel @me, Code-Block Exclusion, post_edited Adding @me
	// =========================================================================
	mentionPost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   fmt.Sprintf("@%s check pgbouncer pool", mm.meUser.Username),
	})
	mentionKey := "thread:" + mentionPost.Id
	mentionDetail := waitForItem(t, stack.server.URL, mentionKey, "TC-03 channel @me mention", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.TriggerKind == "mention", "waiting for mention"
	})
	assertDeepLinks(t, "TC-03 mention", mentionDetail.Item, mm.team.Name, mentionPost.Id)
	if mentionDetail.Item.TeamName != mm.team.Name {
		t.Fatalf("TC-03: expected team_name=%q, got %q", mm.team.Name, mentionDetail.Item.TeamName)
	}
	if mentionDetail.Item.ChannelName != "Platform Infra" {
		t.Fatalf("TC-03: expected channel_name=%q, got %q", "Platform Infra", mentionDetail.Item.ChannelName)
	}
	if len(mentionDetail.Messages) == 0 {
		t.Fatalf("TC-03: expected stored mention message in detail response")
	}

	// Code-block @me exclusion.
	codePost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   fmt.Sprintf("Sample config block:\n```\nreviewer = @%s\n```", mm.meUser.Username),
	})
	codeKey := "thread:" + codePost.Id

	// Uncaptured post edited via UpdatePost to add @me.
	editPost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   "deploy started",
	})
	editKey := "thread:" + editPost.Id

	time.Sleep(1200 * time.Millisecond)
	assertNotCaptured(t, stack.server.URL, codeKey, "TC-03 code-block @me")
	assertNotCaptured(t, stack.server.URL, editKey, "TC-03 pre-edit post")

	editedCopy := editPost.Clone()
	editedCopy.Message = fmt.Sprintf("deploy started @%s", mm.meUser.Username)
	if _, _, err := mm.aliceClient.UpdatePost(ctx, editPost.Id, editedCopy); err != nil {
		t.Fatalf("TC-03 UpdatePost: %v", err)
	}
	editDetail := waitForItem(t, stack.server.URL, editKey, "TC-03 post_edited adding @me", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.TriggerKind == "mention" && strings.Contains(it.Preview, "@"+mm.meUser.Username), "waiting for edited mention"
	})
	assertDeepLinks(t, "TC-03 edited mention", editDetail.Item, mm.team.Name, editPost.Id)
	assertNotCaptured(t, stack.server.URL, codeKey, "TC-03 code-block @me (post-edit check)")
	t.Logf("PASS TC-03: Channel @me (%s), code-block @me excluded, post_edited adding @me captured (%s)", mentionKey, editKey)

	// =========================================================================
	// TC-04 — @all/@channel FYI Noise Reduction vs VIP Escalation
	// =========================================================================
	allPost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   "@all weekly maintenance notice",
	})
	allKey := "thread:" + allPost.Id
	allDetail := waitForItem(t, stack.server.URL, allKey, "TC-04 @all -> fyi", func(it *store.Item) (bool, string) {
		return it.State == "fyi" && it.TriggerKind == "broadcast", "waiting for @all fyi"
	})
	if allDetail.Item.Priority != "normal" {
		t.Fatalf("TC-04: expected @all from non-VIP to have priority=normal, got %q", allDetail.Item.Priority)
	}

	curSettings := getSettings(t, stack.server.URL)
	curSettings.VIPUsers = []string{mm.bobUser.Username}
	savedSettings := putSettings(t, stack.server.URL, curSettings)
	if len(savedSettings.VIPUsers) != 1 || savedSettings.VIPUsers[0] != mm.bobUser.Username {
		t.Fatalf("TC-04: PUT /api/settings returned unexpected vip_users: %+v", savedSettings.VIPUsers)
	}

	vipPost := createPost(mm.bobClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   "@channel urgent prod incident",
	})
	vipKey := "thread:" + vipPost.Id
	vipDetail := waitForItem(t, stack.server.URL, vipKey, "TC-04 VIP @channel -> reply high", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.Priority == "high" && it.TriggerKind == "broadcast", "waiting for VIP escalation"
	})
	t.Logf("PASS TC-04: @all -> fyi (%s), VIP @channel -> reply high (%s)", allKey, vipDetail.Item.UnitKey)

	// =========================================================================
	// TC-05 — Tracked Thread Follow-up + Polite Closing Filter
	// =========================================================================
	schemaRoot := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   "API schema draft",
	})
	schemaKey := "thread:" + schemaRoot.Id
	time.Sleep(600 * time.Millisecond)
	assertNotCaptured(t, stack.server.URL, schemaKey, "TC-05 unmentioned root post")

	time.Sleep(100 * time.Millisecond)
	_ = createPost(mm.meClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		RootId:    schemaRoot.Id,
		Message:   "Thanks, I will review the nullable columns shortly.",
	})
	time.Sleep(500 * time.Millisecond)

	// Polite closing "收到" must NOT trigger/reopen.
	_ = createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		RootId:    schemaRoot.Id,
		Message:   "收到",
	})
	time.Sleep(1000 * time.Millisecond)
	assertNotCaptured(t, stack.server.URL, schemaKey, "TC-05 polite closing '收到'")

	// Real question wakes up in reply (trigger_kind == "thread").
	time.Sleep(100 * time.Millisecond)
	questionReply := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		RootId:    schemaRoot.Id,
		Message:   "能确认一下字段类型吗？",
	})
	schemaDetail := waitForItem(t, stack.server.URL, schemaKey, "TC-05 tracked thread follow-up", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.TriggerKind == "thread" && it.LatestPostID == questionReply.Id, "waiting for tracked thread reply"
	})
	t.Logf("PASS TC-05: Tracked thread ignored '收到' and woke up on follow-up (%s, trigger=%s)", schemaKey, schemaDetail.Item.TriggerKind)

	// =========================================================================
	// TC-06 — Unified Trigger Rules (Reply Keywords OR Inline Emoji)
	// =========================================================================
	// 1) Reply keyword "我看下" -> task (NOT done!) with needs_reply=false.
	slowPost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   fmt.Sprintf("@%s 需要排查慢查询", mm.meUser.Username),
	})
	slowKey := "thread:" + slowPost.Id
	waitForItem(t, stack.server.URL, slowKey, "TC-06.1 initial @me slow query", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.NeedsReply, "waiting for initial reply item"
	})
	time.Sleep(120 * time.Millisecond)
	slowReply := createPost(mm.meClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		RootId:    slowPost.Id,
		Message:   "收到，下午我看下",
	})
	slowDetail := waitForItem(t, stack.server.URL, slowKey, "TC-06.1 reply keyword '我看下' -> task", func(it *store.Item) (bool, string) {
		return it.State == "task" && !it.NeedsReply && it.UnreadCount == 0 && it.LatestPostID == slowReply.Id, "waiting for task transition"
	})

	// 2) Reply keyword "麻烦确认" -> waiting with waiting_since != nil.
	relPost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   fmt.Sprintf("@%s 请确认发布时间", mm.meUser.Username),
	})
	relKey := "thread:" + relPost.Id
	waitForItem(t, stack.server.URL, relKey, "TC-06.2 initial @me release time", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.NeedsReply, "waiting for initial reply item"
	})
	time.Sleep(120 * time.Millisecond)
	relReply := createPost(mm.meClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		RootId:    relPost.Id,
		Message:   "麻烦确认一下回滚窗口",
	})
	relDetail := waitForItem(t, stack.server.URL, relKey, "TC-06.2 reply keyword '麻烦确认' -> waiting", func(it *store.Item) (bool, string) {
		return it.State == "waiting" && it.WaitingSince != nil && !it.NeedsReply && it.LatestPostID == relReply.Id, "waiting for waiting transition"
	})

	// 3) Inline Unicode emoji 📌 matching pushpin -> task.
	designPost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   fmt.Sprintf("@%s 设计稿评审", mm.meUser.Username),
	})
	designKey := "thread:" + designPost.Id
	waitForItem(t, stack.server.URL, designKey, "TC-06.3 initial @me design review", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.NeedsReply, "waiting for initial reply item"
	})
	time.Sleep(120 * time.Millisecond)
	designReply := createPost(mm.meClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		RootId:    designPost.Id,
		Message:   "承知しました 📌",
	})
	designDetail := waitForItem(t, stack.server.URL, designKey, "TC-06.3 inline emoji 📌 -> task", func(it *store.Item) (bool, string) {
		return it.State == "task" && !it.NeedsReply && it.LatestPostID == designReply.Id, "waiting for inline emoji task transition"
	})
	t.Logf("PASS TC-06: Unified reply rules verified ('我看下'->%s, '麻烦确认'->%s waiting_since=%d, '📌'->%s)",
		slowDetail.Item.State, relDetail.Item.State, *relDetail.Item.WaitingSince, designDetail.Item.State)

	// =========================================================================
	// TC-07 — Proactive Outgoing Waiting Tracking (track_outgoing_waiting)
	// =========================================================================
	if !getSettings(t, stack.server.URL).TrackOutgoingWaiting {
		t.Fatalf("TC-07: expected track_outgoing_waiting default to be true")
	}
	outgoingPost := createPost(mm.meClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   fmt.Sprintf("@%s 麻烦确认一下发版 checklist", mm.aliceUser.Username),
	})
	outgoingKey := "thread:" + outgoingPost.Id
	outgoingDetail := waitForItem(t, stack.server.URL, outgoingKey, "TC-07 proactive outgoing waiting item", func(it *store.Item) (bool, string) {
		return it.State == "waiting" && it.TriggerKind == "reply_rule" && it.WaitingSince != nil && !it.NeedsReply, "waiting for proactive waiting item"
	})
	assertDeepLinks(t, "TC-07 outgoing waiting", outgoingDetail.Item, mm.team.Name, outgoingPost.Id)

	// Alice replies in that thread -> wakes back up into reply!
	time.Sleep(150 * time.Millisecond)
	aliceConfirmReply := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		RootId:    outgoingPost.Id,
		Message:   "已确认，明天 10:00 可以发",
	})
	wokenDetail := waitForItem(t, stack.server.URL, outgoingKey, "TC-07 outgoing waiting wakes up on reply", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.NeedsReply && it.WaitingSince == nil && it.LatestPostID == aliceConfirmReply.Id, "waiting for wake-up to reply"
	})
	t.Logf("PASS TC-07: Proactive outgoing waiting created (%s, trigger=reply_rule) and woke up to reply on colleague response (latest=%s)",
		outgoingKey, wokenDetail.Item.LatestPostID)

	// =========================================================================
	// TC-08 — Reaction Emoji Triggers & Custom Rule (rocket)
	// =========================================================================
	authPost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   "Refactor auth middleware",
	})
	authKey := "thread:" + authPost.Id
	time.Sleep(600 * time.Millisecond)
	assertNotCaptured(t, stack.server.URL, authKey, "TC-08 unmentioned auth post")

	saveReaction(authPost.Id, "pushpin")
	waitForItem(t, stack.server.URL, authKey, "TC-08 pushpin -> task", func(it *store.Item) (bool, string) {
		return it.State == "task" && it.TriggerKind == "emoji", "waiting for pushpin->task"
	})

	saveReaction(authPost.Id, "hourglass_flowing_sand")
	waitForItem(t, stack.server.URL, authKey, "TC-08 hourglass_flowing_sand -> waiting", func(it *store.Item) (bool, string) {
		return it.State == "waiting" && it.WaitingSince != nil, "waiting for hourglass->waiting"
	})

	saveReaction(authPost.Id, "alarm_clock")
	waitForItem(t, stack.server.URL, authKey, "TC-08 alarm_clock -> snoozed", func(it *store.Item) (bool, string) {
		return it.State == "snoozed" && it.SnoozeUntil != nil, "waiting for alarm_clock->snoozed"
	})

	saveReaction(authPost.Id, "white_check_mark")
	waitForItem(t, stack.server.URL, authKey, "TC-08 white_check_mark -> done", func(it *store.Item) (bool, string) {
		return it.State == "done", "waiting for white_check_mark->done"
	})

	// Add custom rule: rocket + reply_keywords ["发版", "release"] -> task (tag: "ship", priority: "high").
	curSettings = getSettings(t, stack.server.URL)
	curSettings.EmojiRules = append(curSettings.EmojiRules, config.EmojiRule{
		Emoji:         "rocket",
		ReplyKeywords: []string{"发版", "release"},
		Action:        "task",
		Priority:      "high",
		Tag:           "ship",
		SnoozeHours:   4,
	})
	savedWithRocket := putSettings(t, stack.server.URL, curSettings)
	foundRocket := false
	for _, r := range savedWithRocket.EmojiRules {
		if r.Emoji == "rocket" && r.Tag == "ship" && r.Priority == "high" && len(r.ReplyKeywords) == 2 {
			foundRocket = true
			break
		}
	}
	if !foundRocket {
		t.Fatalf("TC-08: custom rocket rule not persisted cleanly: %+v", savedWithRocket.EmojiRules)
	}

	shipPost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   "Ship v1.0 release",
	})
	shipKey := "thread:" + shipPost.Id
	saveReaction(shipPost.Id, "rocket")
	shipDetail := waitForItem(t, stack.server.URL, shipKey, "TC-08 custom rocket -> task(tag=ship,priority=high)", func(it *store.Item) (bool, string) {
		return it.State == "task" && it.Tag == "ship" && it.Priority == "high", "waiting for rocket rule"
	})
	t.Logf("PASS TC-08: Reaction triggers pushpin->task, hourglass->waiting, alarm_clock->snoozed, check->done; custom rocket->task(tag=%s,priority=%s)",
		shipDetail.Item.Tag, shipDetail.Item.Priority)

	// =========================================================================
	// TC-09 — Direct Reply from Helper Drawer (POST /api/items/:key/reply)
	// =========================================================================
	// Part A: Channel @me reply containing keyword "我看下" -> task + real Mattermost thread post.
	time.Sleep(120 * time.Millisecond)
	chReplyRes := replyToItem(t, stack.server.URL, mentionKey, "收到，我看下主库指标后反馈")
	if chReplyRes.MatchedAction != "task" {
		t.Fatalf("TC-09a: expected matched_action=%q, got %q (resp=%+v)", "task", chReplyRes.MatchedAction, chReplyRes)
	}
	if chReplyRes.MatchedToken != "我看下" {
		t.Fatalf("TC-09a: expected matched_token=%q, got %q (resp=%+v)", "我看下", chReplyRes.MatchedToken, chReplyRes)
	}
	if chReplyRes.PostID == "" {
		t.Fatalf("TC-09a: expected non-empty post_id")
	}
	if chReplyRes.Item == nil || chReplyRes.Item.State != "task" || chReplyRes.Item.NeedsReply {
		t.Fatalf("TC-09a: expected item state=task needs_reply=false, got %+v", chReplyRes.Item)
	}

	// Verify via REAL Mattermost API that the reply post exists inside that exact thread!
	threadList, _, err := mm.meClient.GetPostThread(ctx, mentionPost.Id, "", false)
	if err != nil {
		t.Fatalf("TC-09a: GetPostThread(%s): %v", mentionPost.Id, err)
	}
	realThreadReply, ok := threadList.Posts[chReplyRes.PostID]
	if !ok || realThreadReply == nil {
		t.Fatalf("TC-09a: reply post %s not found in real Mattermost thread %s (posts=%v)", chReplyRes.PostID, mentionPost.Id, threadList.Order)
	}
	if realThreadReply.RootId != mentionPost.Id {
		t.Fatalf("TC-09a: expected real Mattermost reply RootId=%q, got %q", mentionPost.Id, realThreadReply.RootId)
	}
	if realThreadReply.ChannelId != mm.chInfra.Id {
		t.Fatalf("TC-09a: expected real Mattermost reply ChannelId=%q, got %q", mm.chInfra.Id, realThreadReply.ChannelId)
	}
	if realThreadReply.UserId != mm.meUser.Id {
		t.Fatalf("TC-09a: expected real Mattermost reply UserId=%q, got %q", mm.meUser.Id, realThreadReply.UserId)
	}
	if realThreadReply.Message != "收到，我看下主库指标后反馈" {
		t.Fatalf("TC-09a: unexpected real Mattermost reply Message=%q", realThreadReply.Message)
	}

	// Part B: Normal Direct Reply without keywords on live DM item -> posted in real DM + auto-resolves to done!
	time.Sleep(120 * time.Millisecond)
	dmReplyRes := replyToItem(t, stack.server.URL, dmUnitKey, "好的，已签核")
	if dmReplyRes.MatchedAction != "" || dmReplyRes.MatchedToken != "" {
		t.Fatalf("TC-09b: expected empty matched_action/matched_token for normal reply, got action=%q token=%q",
			dmReplyRes.MatchedAction, dmReplyRes.MatchedToken)
	}
	if dmReplyRes.PostID == "" {
		t.Fatalf("TC-09b: expected non-empty post_id")
	}
	if dmReplyRes.Item == nil || dmReplyRes.Item.State != "done" || dmReplyRes.Item.NeedsReply || dmReplyRes.Item.UnreadCount != 0 {
		t.Fatalf("TC-09b: expected DM item auto-resolved to done (needs_reply=false unread=0), got %+v", dmReplyRes.Item)
	}

	realDMReply, _, err := mm.meClient.GetPost(ctx, dmReplyRes.PostID, "")
	if err != nil || realDMReply == nil {
		t.Fatalf("TC-09b: GetPost(%s) on real Mattermost failed: %v", dmReplyRes.PostID, err)
	}
	if realDMReply.ChannelId != mm.dmAlice.Id || realDMReply.RootId != "" || realDMReply.UserId != mm.meUser.Id || realDMReply.Message != "好的，已签核" {
		t.Fatalf("TC-09b: unexpected real Mattermost DM reply post: ch=%s root=%q user=%s msg=%q",
			realDMReply.ChannelId, realDMReply.RootId, realDMReply.UserId, realDMReply.Message)
	}

	// Allow WS echo of both direct replies to settle and confirm states remain clean & idempotent.
	time.Sleep(400 * time.Millisecond)
	if _, d := getItemDetail(t, stack.server.URL, mentionKey); d == nil || d.Item.State != "task" {
		t.Fatalf("TC-09a: item did not remain in task after WS echo: %+v", d)
	}
	if _, d := getItemDetail(t, stack.server.URL, dmUnitKey); d == nil || d.Item.State != "done" {
		t.Fatalf("TC-09b: DM item did not remain in done after WS echo: %+v", d)
	}
	t.Logf("PASS TC-09: Direct Reply posted real Mattermost thread reply (%s -> matched_action=task, token='我看下') & DM reply (%s -> auto-resolved done)",
		chReplyRes.PostID, dmReplyRes.PostID)

	// =========================================================================
	// TC-10 — Task Due Date, Inline Channel/Tag Filtering, and Undo Snapshot / Bulk Restore
	// =========================================================================
	now := time.Now()
	yesterdayDue := now.Add(-24 * time.Hour).UnixMilli()
	todayDue := now.Add(30 * time.Minute).UnixMilli()
	if endToday := time.Date(now.Year(), now.Month(), now.Day(), 23, 59, 59, 0, now.Location()).UnixMilli(); todayDue > endToday {
		todayDue = endToday
	}
	tomorrowDue := now.Add(24 * time.Hour).UnixMilli()

	// Set overdue yesterday due_at on slowKey (priority=normal) and tomorrow due_at on shipKey (priority=high, tag=ship).
	slowPatched := patchItem(t, stack.server.URL, slowKey, map[string]any{"due_at": yesterdayDue})
	if slowPatched.Item.DueAt == nil || *slowPatched.Item.DueAt != yesterdayDue {
		t.Fatalf("TC-10: expected slowKey due_at=%d, got %v", yesterdayDue, slowPatched.Item.DueAt)
	}
	shipPatched := patchItem(t, stack.server.URL, shipKey, map[string]any{"due_at": tomorrowDue})
	if shipPatched.Item.DueAt == nil || *shipPatched.Item.DueAt != tomorrowDue {
		t.Fatalf("TC-10: expected shipKey due_at=%d, got %v", tomorrowDue, shipPatched.Item.DueAt)
	}

	// Verify GET /api/items?state=task returns overdue task FIRST (even ahead of high-priority non-overdue shipKey!).
	taskList := listItems(t, stack.server.URL, "task")
	if len(taskList.Items) < 2 {
		t.Fatalf("TC-10: expected at least 2 tasks, got %d", len(taskList.Items))
	}
	if taskList.Items[0].UnitKey != slowKey {
		t.Fatalf("TC-10: expected overdue task %s first in GET /api/items?state=task, got %s (items=%+v)",
			slowKey, taskList.Items[0].UnitKey, taskList.Items)
	}
	slowIdx, shipIdx := -1, -1
	for i, it := range taskList.Items {
		if it.UnitKey == slowKey {
			slowIdx = i
		}
		if it.UnitKey == shipKey {
			shipIdx = i
		}
	}
	if slowIdx != 0 || shipIdx <= slowIdx {
		t.Fatalf("TC-10: expected overdue task (%s at %d) before tomorrow task (%s at %d)", slowKey, slowIdx, shipKey, shipIdx)
	}

	// Verify inline channel + tag filtering: GET /api/items?state=task&channel=Platform+Infra&tag=ship.
	filteredShip := listItemsFiltered(t, stack.server.URL, "task", "", "Platform Infra", "ship")
	if len(filteredShip.Items) != 1 || filteredShip.Items[0].UnitKey != shipKey {
		t.Fatalf("TC-10: expected only %s for channel='Platform Infra'&tag='ship', got %+v", shipKey, filteredShip.Items)
	}
	filteredEmpty := listItemsFiltered(t, stack.server.URL, "task", "", "Watercooler", "ship")
	if len(filteredEmpty.Items) != 0 {
		t.Fatalf("TC-10: expected 0 items for channel='Watercooler'&tag='ship', got %d", len(filteredEmpty.Items))
	}

	// Undo snapshot restoration via PATCH on both a task (preserving due_at) and a waiting item (preserving exact waiting_since).
	slowSnap := slowPatched.Item
	doneSlow := patchItem(t, stack.server.URL, slowKey, map[string]any{"state": "done"})
	if doneSlow.Item.State != "done" {
		t.Fatalf("TC-10: expected slowKey state=done, got %q", doneSlow.Item.State)
	}
	undoneSlow := patchItem(t, stack.server.URL, slowKey, snapshotPatch(slowSnap))
	if undoneSlow.Item.State != slowSnap.State ||
		undoneSlow.Item.PrevState != slowSnap.PrevState ||
		undoneSlow.Item.NeedsReply != slowSnap.NeedsReply ||
		!equalInt64Ptr(undoneSlow.Item.DueAt, slowSnap.DueAt) ||
		!equalInt64Ptr(undoneSlow.Item.WaitingSince, slowSnap.WaitingSince) ||
		!equalInt64Ptr(undoneSlow.Item.SnoozeUntil, slowSnap.SnoozeUntil) ||
		undoneSlow.Item.WaitingOverdue != slowSnap.WaitingOverdue ||
		undoneSlow.Item.UnreadCount != slowSnap.UnreadCount {
		t.Fatalf("TC-10: task undo snapshot mismatch: got %+v want %+v", undoneSlow.Item, slowSnap)
	}

	relSnap := relDetail.Item
	doneRel := patchItem(t, stack.server.URL, relKey, map[string]any{"state": "done"})
	if doneRel.Item.State != "done" || doneRel.Item.WaitingSince != nil {
		t.Fatalf("TC-10: expected relKey moved to done with waiting_since=nil, got %+v", doneRel.Item)
	}
	undoneRel := patchItem(t, stack.server.URL, relKey, snapshotPatch(relSnap))
	if undoneRel.Item.State != "waiting" || !equalInt64Ptr(undoneRel.Item.WaitingSince, relSnap.WaitingSince) {
		t.Fatalf("TC-10: waiting undo snapshot mismatch: got state=%q waiting_since=%v want state=waiting waiting_since=%v",
			undoneRel.Item.State, undoneRel.Item.WaitingSince, relSnap.WaitingSince)
	}

	// Bulk Clear FYI + Bulk Restore.
	fyiBefore := listItems(t, stack.server.URL, "fyi")
	if len(fyiBefore.Items) < 1 {
		t.Fatalf("TC-10: expected at least 1 fyi item before bulk-clear-fyi, got 0")
	}
	clearedRes := bulkClearFYI(t, stack.server.URL)
	if clearedRes.Cleared != len(fyiBefore.Items) || len(clearedRes.ClearedItems) != clearedRes.Cleared {
		t.Fatalf("TC-10: bulk-clear-fyi cleared=%d len(cleared_items)=%d expected=%d",
			clearedRes.Cleared, len(clearedRes.ClearedItems), len(fyiBefore.Items))
	}
	if clearedRes.Counts["fyi"] != 0 || len(listItems(t, stack.server.URL, "fyi").Items) != 0 {
		t.Fatalf("TC-10: expected 0 fyi items after bulk-clear-fyi, counts=%v", clearedRes.Counts)
	}

	restoreEntries := make([]map[string]any, 0, len(clearedRes.ClearedItems))
	for _, it := range clearedRes.ClearedItems {
		entry := snapshotPatch(it)
		entry["unit_key"] = it.UnitKey
		restoreEntries = append(restoreEntries, entry)
	}
	restoredRes := bulkRestore(t, stack.server.URL, restoreEntries)
	if restoredRes.Restored != clearedRes.Cleared {
		t.Fatalf("TC-10: bulk-restore restored=%d expected=%d", restoredRes.Restored, clearedRes.Cleared)
	}
	fyiAfter := listItems(t, stack.server.URL, "fyi")
	if restoredRes.Counts["fyi"] != clearedRes.Cleared || len(fyiAfter.Items) != clearedRes.Cleared {
		t.Fatalf("TC-10: expected %d fyi items after bulk-restore, got len=%d counts=%v",
			clearedRes.Cleared, len(fyiAfter.Items), restoredRes.Counts)
	}
	t.Logf("PASS TC-10: Due-date sorting (overdue first), channel+tag filter (1 match), Undo snapshots (task+waiting), and bulk-clear-fyi/bulk-restore (%d items) verified",
		restoredRes.Restored)

	// =========================================================================
	// TC-11 — Task/Reply Decoupling + Offline Gap REST Catch-up
	// =========================================================================
	// Part A: Move tracked thread item to task (needs_reply=false) -> colleague reply sets needs_reply=true while staying task -> my reply clears needs_reply=false while staying task.
	patchedTask := patchItem(t, stack.server.URL, schemaKey, map[string]any{
		"state":       "task",
		"needs_reply": false,
	})
	if patchedTask.Item.State != "task" || patchedTask.Item.NeedsReply {
		t.Fatalf("TC-11a: expected state=task needs_reply=false after PATCH, got %+v", patchedTask.Item)
	}

	time.Sleep(120 * time.Millisecond)
	aliceTaskReply := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		RootId:    schemaRoot.Id,
		Message:   "还有超时配置也请确认一下？",
	})
	waitForItem(t, stack.server.URL, schemaKey, "TC-11a task needs_reply=true on colleague reply", func(it *store.Item) (bool, string) {
		return it.State == "task" && it.NeedsReply && it.LatestPostID == aliceTaskReply.Id, "waiting for task needs_reply=true"
	})

	time.Sleep(120 * time.Millisecond)
	_ = createPost(mm.meClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		RootId:    schemaRoot.Id,
		Message:   "超时配置保持 30 秒即可。",
	})
	waitForItem(t, stack.server.URL, schemaKey, "TC-11a task stays task with needs_reply=false on my reply", func(it *store.Item) (bool, string) {
		return it.State == "task" && !it.NeedsReply && it.UnreadCount == 0, "waiting for task needs_reply=false"
	})

	// Part B: Stop Helper, post offline DM + offline @me mention, restart fresh stack on same DB -> both recovered, zero duplicates.
	beforeOffline := listItems(t, stack.server.URL, "")
	prevCount := len(beforeOffline.Items)
	t.Logf("TC-11b pre-offline item count: %d (counts=%v)", prevCount, beforeOffline.Counts)

	sse.Close()
	stack.Close()

	time.Sleep(250 * time.Millisecond)
	offlineDMPost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.dmAlice.Id,
		Message:   "Offline DM test: 请查收生产发布窗口最终确认单",
	})
	offlineMentionPost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   fmt.Sprintf("@%s offline mention test: 主库连接数告警阈值调整", mm.meUser.Username),
	})
	offlineMentionKey := "thread:" + offlineMentionPost.Id

	stack2 := startHelperStack(t, dataDir)
	defer stack2.Close()

	waitForConnected(t, stack2.server.URL, mm.meUser.Username)

	recoveredDM := waitForItem(t, stack2.server.URL, dmUnitKey, "TC-11b offline DM catch-up", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.LatestPostID == offlineDMPost.Id && strings.Contains(it.Preview, "Offline DM test"), "waiting for offline DM"
	})
	assertDeepLinks(t, "TC-11b recovered DM", recoveredDM.Item, mm.team.Name, offlineDMPost.Id)

	recoveredMention := waitForItem(t, stack2.server.URL, offlineMentionKey, "TC-11b offline mention catch-up", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.TriggerKind == "mention" && strings.Contains(it.Preview, "offline mention test"), "waiting for offline mention"
	})
	assertDeepLinks(t, "TC-11b recovered mention", recoveredMention.Item, mm.team.Name, offlineMentionPost.Id)

	syncCode, syncRaw := doJSON(t, http.MethodPost, stack2.server.URL+"/api/sync", nil)
	if syncCode != http.StatusOK {
		t.Fatalf("TC-11b: POST /api/sync status=%d body=%s", syncCode, string(syncRaw))
	}
	var syncPayload struct {
		OK     bool               `json:"ok"`
		Result syncmgr.SyncResult `json:"result"`
	}
	if err := json.Unmarshal(syncRaw, &syncPayload); err != nil {
		t.Fatalf("TC-11b: decode POST /api/sync: %v (raw=%s)", err, string(syncRaw))
	}
	if !syncPayload.OK || !syncPayload.Result.OK {
		t.Fatalf("TC-11b: POST /api/sync returned not-ok: %+v", syncPayload)
	}

	afterOffline := listItems(t, stack2.server.URL, "")
	seenKeys := make(map[string]bool, len(afterOffline.Items))
	for _, it := range afterOffline.Items {
		if seenKeys[it.UnitKey] {
			t.Fatalf("TC-11b: duplicate unit_key %q found after catch-up", it.UnitKey)
		}
		seenKeys[it.UnitKey] = true
	}
	expectedCount := prevCount + 1 // dmAlice reopened in place, offlineMentionPost added 1 new item
	if len(afterOffline.Items) != expectedCount {
		t.Fatalf("TC-11b: expected %d total items after catch-up (prev=%d + 1 new), got %d (counts=%v)",
			expectedCount, prevCount, len(afterOffline.Items), afterOffline.Counts)
	}
	t.Logf("PASS TC-11: Task/reply decoupling verified; offline gap REST catch-up recovered DM (%s) & mention (%s) with zero duplicates (total=%d)",
		recoveredDM.Item.UnitKey, recoveredMention.Item.UnitKey, len(afterOffline.Items))

	// =========================================================================
	// TC-12 — Real Mattermost Full Thread Loading (POST /api/items/:key/load-thread)
	// =========================================================================
	ftRoot := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   "Earlier context 1",
	})
	time.Sleep(120 * time.Millisecond)
	_ = createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		RootId:    ftRoot.Id,
		Message:   "Earlier context 2",
	})
	ftKey := "thread:" + ftRoot.Id
	time.Sleep(500 * time.Millisecond)
	assertNotCaptured(t, stack2.server.URL, ftKey, "TC-12 pre-mention thread")

	ftMentionText := fmt.Sprintf("@%s please check the thread above", mm.meUser.Username)
	ftMentionPost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		RootId:    ftRoot.Id,
		Message:   ftMentionText,
	})
	ftBefore := waitForItem(t, stack2.server.URL, ftKey, "TC-12 mention reply captured", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.TriggerKind == "mention" && it.LatestPostID == ftMentionPost.Id, "waiting for TC-12 mention"
	})
	if len(ftBefore.Messages) != 1 {
		t.Fatalf("TC-12: expected initially 1 stored message before load-thread, got %d (%+v)", len(ftBefore.Messages), ftBefore.Messages)
	}

	ftLoaded := loadFullThread(t, stack2.server.URL, ftKey)
	if ftLoaded.Count < 3 || len(ftLoaded.Messages) != ftLoaded.Count {
		t.Fatalf("TC-12: expected load-thread count>=3 and len(messages)==count, got count=%d len=%d msgs=%+v",
			ftLoaded.Count, len(ftLoaded.Messages), ftLoaded.Messages)
	}
	wantTexts := []string{"Earlier context 1", "Earlier context 2", ftMentionText}
	if len(ftLoaded.Messages) != len(wantTexts) {
		t.Fatalf("TC-12: expected exactly %d thread messages, got %d (%+v)", len(wantTexts), len(ftLoaded.Messages), ftLoaded.Messages)
	}
	for i, want := range wantTexts {
		if ftLoaded.Messages[i].Text != want {
			t.Fatalf("TC-12: load-thread message[%d] = %q, want %q (all=%+v)", i, ftLoaded.Messages[i].Text, want, ftLoaded.Messages)
		}
		if i > 0 && ftLoaded.Messages[i].CreateAt < ftLoaded.Messages[i-1].CreateAt {
			t.Fatalf("TC-12: load-thread messages not oldest-first at idx %d (%d < %d)",
				i, ftLoaded.Messages[i].CreateAt, ftLoaded.Messages[i-1].CreateAt)
		}
	}

	// Verify messages are persisted in GET /api/items/:key in oldest-first order and idempotent on repeat load.
	_, ftAfter := getItemDetail(t, stack2.server.URL, ftKey)
	if ftAfter == nil || len(ftAfter.Messages) != 3 {
		t.Fatalf("TC-12: expected 3 persisted messages in GET /api/items/%s, got %+v", ftKey, ftAfter)
	}
	for i, want := range wantTexts {
		if ftAfter.Messages[i].Text != want {
			t.Fatalf("TC-12: persisted message[%d] = %q, want %q", i, ftAfter.Messages[i].Text, want)
		}
	}
	ftReloaded := loadFullThread(t, stack2.server.URL, ftKey)
	if ftReloaded.Count != 3 || len(ftReloaded.Messages) != 3 {
		t.Fatalf("TC-12: expected idempotent repeat load-thread count=3, got count=%d len=%d", ftReloaded.Count, len(ftReloaded.Messages))
	}
	t.Logf("PASS TC-12: Real Mattermost full thread loaded (%s: 1 -> %d messages oldest-first, persisted & idempotent)", ftKey, ftLoaded.Count)

	// =========================================================================
	// TC-13 — Real Mattermost 403 Permission Isolation (NEVER kills WS!)
	// =========================================================================
	// Create a genuine non-admin user `carol` with `system_user_access_token` role so real
	// Mattermost enforces private-channel 403 after removal (unlike system_admin `me`).
	carolUsername := "carol" + mm.suffix
	carolUser, _, err := mm.meClient.CreateUser(ctx, &model.User{
		Username:  carolUsername,
		Email:     carolUsername + "@acme.test",
		Password:  e2ePassword,
		FirstName: "Carol",
		LastName:  "Lin",
	})
	if err != nil {
		t.Fatalf("TC-13: CreateUser(%q): %v", carolUsername, err)
	}
	if _, err := mm.meClient.UpdateUserRoles(ctx, carolUser.Id, model.SystemUserRoleId+" "+model.SystemUserAccessTokenRoleId); err != nil {
		t.Fatalf("TC-13: UpdateUserRoles(carol): %v", err)
	}
	carolPATObj, _, err := mm.meClient.CreateUserAccessToken(ctx, carolUser.Id, "mm-helper-e2e-carol"+mm.suffix, 0)
	if err != nil || carolPATObj == nil || strings.TrimSpace(carolPATObj.Token) == "" {
		t.Fatalf("TC-13: CreateUserAccessToken(carol): %v", err)
	}
	if _, _, err := mm.meClient.AddTeamMember(ctx, mm.team.Id, carolUser.Id); err != nil {
		t.Fatalf("TC-13: AddTeamMember(carol): %v", err)
	}

	// Alice creates private channel `secret-ops` (so `me` is not even a member) and admin adds `carol`.
	secretChanName := "secret-ops"
	if mm.suffix != "" {
		secretChanName = "secret-ops-" + strings.TrimPrefix(mm.suffix, "_")
	}
	chSecret, _, err := mm.aliceClient.CreateChannel(ctx, &model.Channel{
		TeamId:      mm.team.Id,
		Name:        secretChanName,
		DisplayName: "Secret Ops",
		Type:        model.ChannelTypePrivate,
	})
	if err != nil {
		t.Fatalf("TC-13: CreateChannel(secret-ops): %v", err)
	}
	if _, _, err := mm.meClient.AddChannelMember(ctx, chSecret.Id, carolUser.Id); err != nil {
		t.Fatalf("TC-13: AddChannelMember(secret-ops, carol): %v", err)
	}
	dmAliceCarol, _, err := mm.aliceClient.CreateDirectChannel(ctx, mm.aliceUser.Id, carolUser.Id)
	if err != nil {
		t.Fatalf("TC-13: CreateDirectChannel(alice, carol): %v", err)
	}

	carolStack := startHelperStack(t, t.TempDir())
	defer carolStack.Close()

	code, rawCarolConn := doJSON(t, http.MethodPut, carolStack.server.URL+"/api/connection", map[string]any{
		"mm_url":     mm.mmURL,
		"mm_token":   carolPATObj.Token,
		"verify_ssl": true,
	})
	if code != http.StatusOK {
		t.Fatalf("TC-13: PUT /api/connection for carol status=%d body=%s", code, string(rawCarolConn))
	}
	waitForConnected(t, carolStack.server.URL, carolUser.Username)

	secretPost := createPost(mm.aliceClient, &model.Post{
		ChannelId: chSecret.Id,
		Message:   fmt.Sprintf("@%s please inspect secret-ops alert", carolUser.Username),
	})
	secretKey := "thread:" + secretPost.Id
	waitForItem(t, carolStack.server.URL, secretKey, "TC-13 carol captures private channel mention", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.TriggerKind == "mention" && it.LatestPostID == secretPost.Id, "waiting for secret-ops capture"
	})

	// Remove carol from the private channel so real Mattermost returns genuine HTTP 403.
	if _, err := mm.meClient.RemoveUserFromChannel(ctx, chSecret.Id, carolUser.Id); err != nil {
		t.Fatalf("TC-13: RemoveUserFromChannel(secret-ops, carol): %v", err)
	}

	// 1) POST /api/items/:key/load-thread -> HTTP 403 code == "permission_denied".
	ltCode, ltRaw := doJSON(t, http.MethodPost, carolStack.server.URL+"/api/items/"+url.PathEscape(secretKey)+"/load-thread", nil)
	if ltCode != http.StatusForbidden {
		t.Fatalf("TC-13: expected HTTP 403 from load-thread after removal, got status=%d body=%s", ltCode, string(ltRaw))
	}
	var ltErr apiErrorResp
	if err := json.Unmarshal(ltRaw, &ltErr); err != nil {
		t.Fatalf("TC-13: decode load-thread 403 body: %v (raw=%s)", err, string(ltRaw))
	}
	if ltErr.Code != "permission_denied" {
		t.Fatalf("TC-13: expected load-thread error code=%q, got %q (raw=%s)", "permission_denied", ltErr.Code, string(ltRaw))
	}

	// 2) POST /api/items/:key/reply -> HTTP 403 code == "permission_denied".
	rpCode, rpRaw := doJSON(t, http.MethodPost, carolStack.server.URL+"/api/items/"+url.PathEscape(secretKey)+"/reply", map[string]any{
		"message": "Attempting reply after channel removal",
	})
	if rpCode != http.StatusForbidden {
		t.Fatalf("TC-13: expected HTTP 403 from reply after removal, got status=%d body=%s", rpCode, string(rpRaw))
	}
	var rpErr apiErrorResp
	if err := json.Unmarshal(rpRaw, &rpErr); err != nil {
		t.Fatalf("TC-13: decode reply 403 body: %v (raw=%s)", err, string(rpRaw))
	}
	if rpErr.Code != "permission_denied" {
		t.Fatalf("TC-13: expected reply error code=%q, got %q (raw=%s)", "permission_denied", rpErr.Code, string(rpRaw))
	}

	// 3) /api/health MUST still report sync.state == "connected" (NEVER auth_error!).
	time.Sleep(300 * time.Millisecond)
	carolHealth := getHealth(t, carolStack.server.URL)
	if carolHealth.Sync.State != "connected" {
		t.Fatalf("TC-13: expected carol sync.state=connected after 403s, got %q (err=%v)", carolHealth.Sync.State, carolHealth.Sync.Error)
	}

	// 4) Subsequent live DM from alice to carol MUST still arrive over the same live WebSocket!
	carolDMPost := createPost(mm.aliceClient, &model.Post{
		ChannelId: dmAliceCarol.Id,
		Message:   "Live DM after 403 — confirming WebSocket is still healthy",
	})
	carolDMKey := "dm:" + dmAliceCarol.Id
	waitForItem(t, carolStack.server.URL, carolDMKey, "TC-13 live DM arrives over WS after 403", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.TriggerKind == "dm" && it.LatestPostID == carolDMPost.Id, "waiting for carol DM over WS"
	})
	carolHealthAfter := getHealth(t, carolStack.server.URL)
	if carolHealthAfter.Sync.State != "connected" {
		t.Fatalf("TC-13: expected carol sync.state=connected after live DM, got %q", carolHealthAfter.Sync.State)
	}
	carolStack.Close()
	t.Logf("PASS TC-13: Real Mattermost 403 on private channel (%s) returned 403 permission_denied on load-thread & reply; WS stayed connected and received live DM (%s)",
		secretKey, carolDMKey)

	// =========================================================================
	// TC-14 — Local CSRF / 415 Guard + Real Mattermost 401 Invalid PAT
	// =========================================================================
	fyiCountBeforeGuard := len(listItems(t, stack2.server.URL, "fyi").Items)

	// 1) Cross-site POST /api/items/bulk-clear-fyi with Sec-Fetch-Site: cross-site -> 403 csrf_blocked.
	csrfCode, csrfRaw := doRawHTTP(t, http.MethodPost, stack2.server.URL+"/api/items/bulk-clear-fyi", map[string]string{
		"Sec-Fetch-Site": "cross-site",
		"Content-Type":   "application/json",
	}, []byte(`{}`))
	if csrfCode != http.StatusForbidden {
		t.Fatalf("TC-14: expected HTTP 403 for Sec-Fetch-Site: cross-site, got status=%d body=%s", csrfCode, string(csrfRaw))
	}
	var csrfErr apiErrorResp
	if err := json.Unmarshal(csrfRaw, &csrfErr); err != nil {
		t.Fatalf("TC-14: decode CSRF error response: %v (raw=%s)", err, string(csrfRaw))
	}
	if csrfErr.Code != "csrf_blocked" {
		t.Fatalf("TC-14: expected CSRF error code=%q, got %q (raw=%s)", "csrf_blocked", csrfErr.Code, string(csrfRaw))
	}

	// 2) POST /api/items/bulk-clear-fyi with Content-Type: text/plain -> 415 Unsupported Media Type.
	ctCode, ctRaw := doRawHTTP(t, http.MethodPost, stack2.server.URL+"/api/items/bulk-clear-fyi", map[string]string{
		"Content-Type": "text/plain",
	}, []byte("plain text body"))
	if ctCode != http.StatusUnsupportedMediaType {
		t.Fatalf("TC-14: expected HTTP 415 for Content-Type: text/plain, got status=%d body=%s", ctCode, string(ctRaw))
	}
	if fyiAfterGuard := len(listItems(t, stack2.server.URL, "fyi").Items); fyiAfterGuard != fyiCountBeforeGuard {
		t.Fatalf("TC-14: blocked requests mutated FYI items: before=%d after=%d", fyiCountBeforeGuard, fyiAfterGuard)
	}

	// 3) Invalid PAT on a separate temporary stack -> /api/health transitions cleanly to sync.state == "auth_error".
	const badPAT = "invalid-pat-token-1234567890"
	badAuthStack := startHelperStack(t, t.TempDir())
	defer badAuthStack.Close()

	badCode, badRaw := doJSON(t, http.MethodPut, badAuthStack.server.URL+"/api/connection", map[string]any{
		"mm_url":     mm.mmURL,
		"mm_token":   badPAT,
		"verify_ssl": true,
	})
	if badCode != http.StatusOK {
		t.Fatalf("TC-14: PUT /api/connection with invalid PAT status=%d body=%s", badCode, string(badRaw))
	}
	if strings.Contains(string(badRaw), badPAT) {
		t.Fatalf("TC-14: PUT /api/connection leaked raw invalid PAT in response")
	}

	var badHealth healthResp
	waitUntil(t, connectTimeout, "TC-14 invalid PAT transitions to auth_error", func() (bool, string) {
		badHealth = getHealth(t, badAuthStack.server.URL)
		errStr := ""
		if badHealth.Sync.Error != nil {
			errStr = *badHealth.Sync.Error
		}
		if badHealth.Sync.State == "auth_error" {
			return true, ""
		}
		return false, fmt.Sprintf("state=%q err=%q", badHealth.Sync.State, errStr)
	})
	if badHealth.Sync.Error == nil || strings.TrimSpace(*badHealth.Sync.Error) == "" {
		t.Fatalf("TC-14: expected non-empty sync.error when state==auth_error, got %+v", badHealth.Sync)
	}
	if strings.Contains(*badHealth.Sync.Error, badPAT) {
		t.Fatalf("TC-14: sync.error leaked raw PAT: %q", *badHealth.Sync.Error)
	}

	// Confirm auth_error remains stable (no reconnect loop / panic).
	time.Sleep(600 * time.Millisecond)
	badHealthStable := getHealth(t, badAuthStack.server.URL)
	if badHealthStable.Sync.State != "auth_error" {
		t.Fatalf("TC-14: expected sync.state to remain auth_error stably, got %q (err=%v)", badHealthStable.Sync.State, badHealthStable.Sync.Error)
	}
	badAuthStack.Close()
	t.Logf("PASS TC-14: CSRF 403 (code=%s), 415 text/plain guard, and real Mattermost 401 invalid PAT -> stable auth_error verified", csrfErr.Code)

	// =========================================================================
	// TC-15 — muted_users (1v1 DM ignored, channel @me preserved) + GET /api/directory
	// =========================================================================
	daveUsername := "dave" + mm.suffix
	daveUser, _, err := mm.meClient.CreateUser(ctx, &model.User{
		Username:  daveUsername,
		Email:     daveUsername + "@acme.test",
		Password:  e2ePassword,
		FirstName: "Dave",
		LastName:  "Chen",
	})
	if err != nil {
		t.Fatalf("TC-15: CreateUser(%q): %v", daveUsername, err)
	}
	if _, _, err := mm.meClient.AddTeamMember(ctx, mm.team.Id, daveUser.Id); err != nil {
		t.Fatalf("TC-15: AddTeamMember(dave): %v", err)
	}
	if _, _, err := mm.meClient.AddChannelMember(ctx, mm.chInfra.Id, daveUser.Id); err != nil {
		t.Fatalf("TC-15: AddChannelMember(dave): %v", err)
	}
	daveClient := model.NewAPIv4Client(mm.mmURL)
	if _, _, err := daveClient.Login(ctx, daveUser.Username, e2ePassword); err != nil {
		t.Fatalf("TC-15: login dave: %v", err)
	}
	dmDave, _, err := mm.meClient.CreateDirectChannel(ctx, mm.meUser.Id, daveUser.Id)
	if err != nil {
		t.Fatalf("TC-15: CreateDirectChannel(me, dave): %v", err)
	}

	muteSettings := getSettings(t, stack2.server.URL)
	muteSettings.MutedUsers = []string{daveUser.Username}
	savedMuteSettings := putSettings(t, stack2.server.URL, muteSettings)
	if len(savedMuteSettings.MutedUsers) != 1 || savedMuteSettings.MutedUsers[0] != daveUser.Username {
		t.Fatalf("TC-15: expected muted_users=[%s], got %+v", daveUser.Username, savedMuteSettings.MutedUsers)
	}

	// Dave sends a 1v1 DM (must be ignored by muted_users) followed by a channel @me mention (must still be captured!).
	_ = createPost(daveClient, &model.Post{
		ChannelId: dmDave.Id,
		Message:   "Muted 1v1 DM chatter from Dave that should be ignored",
	})
	daveDMKey := "dm:" + dmDave.Id

	time.Sleep(150 * time.Millisecond)
	daveMentionPost := createPost(daveClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   fmt.Sprintf("@%s urgent incident handoff in channel from muted DM user", mm.meUser.Username),
	})
	daveMentionKey := "thread:" + daveMentionPost.Id
	waitForItem(t, stack2.server.URL, daveMentionKey, "TC-15 channel @me from muted_users still captured", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.TriggerKind == "mention" && it.LatestPostID == daveMentionPost.Id, "waiting for dave channel @me"
	})
	assertNotCaptured(t, stack2.server.URL, daveDMKey, "TC-15 muted_users 1v1 DM")

	// Verify GET /api/directory returns cached users & public/private channels (excluding D/G).
	dirCode, dirRaw := doJSON(t, http.MethodGet, stack2.server.URL+"/api/directory", nil)
	if dirCode != http.StatusOK {
		t.Fatalf("TC-15: GET /api/directory status=%d body=%s", dirCode, string(dirRaw))
	}
	var dir directoryResp
	if err := json.Unmarshal(dirRaw, &dir); err != nil {
		t.Fatalf("TC-15: decode GET /api/directory: %v (raw=%s)", err, string(dirRaw))
	}
	foundUsers := make(map[string]bool, len(dir.Users))
	for _, u := range dir.Users {
		if strings.TrimSpace(u.Username) == "" {
			t.Fatalf("TC-15: directory returned user with empty username: %+v", u)
		}
		foundUsers[u.Username] = true
	}
	for _, wantUser := range []string{mm.aliceUser.Username, mm.bobUser.Username, daveUser.Username} {
		if !foundUsers[wantUser] {
			t.Fatalf("TC-15: directory missing expected user %q (got=%+v)", wantUser, dir.Users)
		}
	}
	foundChannels := make(map[string]bool, len(dir.Channels))
	for _, ch := range dir.Channels {
		if ch.Type == "D" || ch.Type == "G" {
			t.Fatalf("TC-15: directory must exclude DM/GM channels, got %+v", ch)
		}
		foundChannels[ch.Name] = true
	}
	for _, wantCh := range []string{mm.chInfra.Name, mm.chWatercooler.Name} {
		if !foundChannels[wantCh] {
			t.Fatalf("TC-15: directory missing expected channel %q (got=%+v)", wantCh, dir.Channels)
		}
	}
	t.Logf("PASS TC-15: muted_users ignored 1v1 DM (%s) while preserving channel @me (%s); GET /api/directory returned %d users & %d channels (0 DM/GM)",
		daveDMKey, daveMentionKey, len(dir.Users), len(dir.Channels))

	// =========================================================================
	// TC-16 — POST /api/sync/backfill Skip Rules + POST /api/items/bulk-clear-done
	// =========================================================================
	// Create a real @me item, wait for capture, then mark it done WITH note + tag + due_at (protected done item).
	bfProtectedPost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   fmt.Sprintf("@%s backfill skip & protected bulk-clear-done test", mm.meUser.Username),
	})
	bfProtectedKey := "thread:" + bfProtectedPost.Id
	waitForItem(t, stack2.server.URL, bfProtectedKey, "TC-16 backfill candidate captured", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.LatestPostID == bfProtectedPost.Id, "waiting for backfill test post"
	})
	bfDue := time.Now().Add(48 * time.Hour).UnixMilli()
	bfPatched := patchItem(t, stack2.server.URL, bfProtectedKey, map[string]any{
		"state":  "done",
		"note":   "Protected done item with note, tag, and due date",
		"tag":    "audit",
		"due_at": bfDue,
	})
	if bfPatched.Item.State != "done" || bfPatched.Item.Note == "" || bfPatched.Item.Tag != "audit" || bfPatched.Item.DueAt == nil {
		t.Fatalf("TC-16: expected protected done item with note/tag/due_at, got %+v", bfPatched.Item)
	}

	// Capture an open reply item's unread_count before backfill so we can assert zero inflation.
	_, dmBeforeBF := getItemDetail(t, stack2.server.URL, dmUnitKey)
	if dmBeforeBF == nil {
		t.Fatalf("TC-16: expected %s to exist before backfill", dmUnitKey)
	}
	unreadBeforeBF := dmBeforeBF.Item.UnreadCount

	// Reject out-of-range backfill hours with HTTP 400.
	if badBFCode, badBFRaw := doJSON(t, http.MethodPost, stack2.server.URL+"/api/sync/backfill", map[string]any{"hours": 721}); badBFCode != http.StatusBadRequest {
		t.Fatalf("TC-16: expected HTTP 400 for hours=721, got status=%d body=%s", badBFCode, string(badBFRaw))
	}
	if badBFCode, badBFRaw := doJSON(t, http.MethodPost, stack2.server.URL+"/api/sync/backfill", map[string]any{"hours": -1}); badBFCode != http.StatusBadRequest {
		t.Fatalf("TC-16: expected HTTP 400 for hours=-1, got status=%d body=%s", badBFCode, string(badBFRaw))
	}

	// Run POST /api/sync/backfill over the last 24h -> must skip stored/non-newer posts!
	bfCode, bfRaw := doJSON(t, http.MethodPost, stack2.server.URL+"/api/sync/backfill", map[string]any{"hours": 24})
	if bfCode != http.StatusOK {
		t.Fatalf("TC-16: POST /api/sync/backfill status=%d body=%s", bfCode, string(bfRaw))
	}
	var bfResp backfillResp
	if err := json.Unmarshal(bfRaw, &bfResp); err != nil {
		t.Fatalf("TC-16: decode POST /api/sync/backfill: %v (raw=%s)", err, string(bfRaw))
	}
	if !bfResp.OK || !bfResp.Result.OK || bfResp.Result.Mode != "backfill" || bfResp.Result.SyncedChannels < 1 {
		t.Fatalf("TC-16: unexpected backfill response: %+v", bfResp)
	}

	// Confirm protected done item was NOT reopened and open DM unread_count did NOT inflate.
	_, bfProtectedAfter := getItemDetail(t, stack2.server.URL, bfProtectedKey)
	if bfProtectedAfter == nil || bfProtectedAfter.Item.State != "done" {
		t.Fatalf("TC-16: backfill reopened done item %s: %+v", bfProtectedKey, bfProtectedAfter)
	}
	_, dmAfterBF := getItemDetail(t, stack2.server.URL, dmUnitKey)
	if dmAfterBF == nil || dmAfterBF.Item.UnreadCount != unreadBeforeBF {
		t.Fatalf("TC-16: backfill inflated unread_count on %s: before=%d after=%+v", dmUnitKey, unreadBeforeBF, dmAfterBF)
	}

	// Verify POST /api/items/bulk-clear-done deletes ALL done items including protected ones (note/tag/due_at).
	doneBeforeClear := listItems(t, stack2.server.URL, "done")
	if len(doneBeforeClear.Items) < 2 {
		t.Fatalf("TC-16: expected >=2 done items before bulk-clear-done, got %d", len(doneBeforeClear.Items))
	}
	replyCountBeforeClear := doneBeforeClear.Counts["reply"]
	taskCountBeforeClear := doneBeforeClear.Counts["task"]

	cdCode, cdRaw := doJSON(t, http.MethodPost, stack2.server.URL+"/api/items/bulk-clear-done", nil)
	if cdCode != http.StatusOK {
		t.Fatalf("TC-16: POST /api/items/bulk-clear-done status=%d body=%s", cdCode, string(cdRaw))
	}
	var cdResp bulkClearDoneResp
	if err := json.Unmarshal(cdRaw, &cdResp); err != nil {
		t.Fatalf("TC-16: decode bulk-clear-done: %v (raw=%s)", err, string(cdRaw))
	}
	if cdResp.Deleted != len(doneBeforeClear.Items) || cdResp.Counts["done"] != 0 {
		t.Fatalf("TC-16: expected deleted=%d counts[done]=0, got %+v", len(doneBeforeClear.Items), cdResp)
	}
	if remaining := len(listItems(t, stack2.server.URL, "done").Items); remaining != 0 {
		t.Fatalf("TC-16: expected 0 done items after bulk-clear-done, got %d", remaining)
	}
	assertNotCaptured(t, stack2.server.URL, bfProtectedKey, "TC-16 protected done item after bulk-clear-done")
	if cdResp.Counts["reply"] != replyCountBeforeClear || cdResp.Counts["task"] != taskCountBeforeClear {
		t.Fatalf("TC-16: bulk-clear-done altered non-done counts: reply %d->%d task %d->%d",
			replyCountBeforeClear, cdResp.Counts["reply"], taskCountBeforeClear, cdResp.Counts["task"])
	}
	t.Logf("PASS TC-16: Backfill skipped stored/non-newer posts (done preserved, unread_count=%d unchanged); bulk-clear-done deleted %d done items including protected note/tag/due_at item",
		unreadBeforeBF, cdResp.Deleted)

	// =========================================================================
	// TC-17 — applog Sanitized Error Log (<data_dir>/error.log, ZERO raw PAT leak)
	// =========================================================================
	logDir := t.TempDir()
	logger, err := applog.Init(logDir)
	if err != nil {
		t.Fatalf("TC-17: applog.Init(%s): %v", logDir, err)
	}
	errLogPath := logger.Path()
	if filepath.Clean(errLogPath) != filepath.Join(logDir, "error.log") {
		t.Fatalf("TC-17: unexpected error log path %q, want %q", errLogPath, filepath.Join(logDir, "error.log"))
	}

	// Lazy creation: pure info output must not create error.log.
	stdLogger := log.New(logger.StdLogWriter(), "", log.LstdFlags)
	stdLogger.Printf("Mattermost Helper listening on http://127.0.0.1:8787/")
	if _, statErr := os.Stat(errLogPath); !os.IsNotExist(statErr) {
		t.Fatalf("TC-17: expected lazy error.log to not exist after info line, statErr=%v", statErr)
	}

	// Write error/warn/panic lines embedding the real PAT in Bearer, query, JSON, and URL userinfo forms.
	stdLogger.Printf("[ERROR] Mattermost sync failed: Authorization: Bearer %s token=%s url=https://me:%s@mattermost:8065/api/v4/users/me", mm.pat, mm.pat, mm.pat)
	logger.Warn(`ws auth failed {"token":"%s"}`, mm.pat)
	logger.LogPanic("fatal panic with Bearer "+mm.pat, []byte("goroutine 1 [running]:\nmain.main()"))
	if err := logger.Close(); err != nil {
		t.Fatalf("TC-17: logger.Close: %v", err)
	}

	fi, err := os.Stat(errLogPath)
	if err != nil {
		t.Fatalf("TC-17: expected error.log to exist after errors: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("TC-17: expected error.log mode 0600, got %o", perm)
	}
	logBytes, err := os.ReadFile(errLogPath)
	if err != nil {
		t.Fatalf("TC-17: read error.log: %v", err)
	}
	logText := string(logBytes)
	if strings.Contains(logText, mm.pat) {
		t.Fatalf("TC-17: error.log leaked raw PAT!\n%s", logText)
	}
	if !strings.Contains(logText, "[ERROR]") || !strings.Contains(logText, "[PANIC]") || !strings.Contains(logText, "[REDACTED]") {
		t.Fatalf("TC-17: error.log missing expected redacted error/panic entries:\n%s", logText)
	}
	t.Logf("PASS TC-17: applog lazily wrote 0600 %s with [ERROR]/[WARN]/[PANIC] entries and ZERO raw PAT leak", errLogPath)

	// =========================================================================
	// TC-18 — Surrounding Channel Context (mode=auto -> channel, zero SQLite pollution)
	// =========================================================================
	ctxBefore1 := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chWatercooler.Id,
		Message:   "Before context 1: staging rollout metrics look green",
	})
	time.Sleep(50 * time.Millisecond)
	ctxBefore2 := createPost(mm.bobClient, &model.Post{
		ChannelId: mm.chWatercooler.Id,
		Message:   "Before context 2: checking canary error budget before sign-off",
	})
	time.Sleep(50 * time.Millisecond)

	ctxFocalText := fmt.Sprintf(
		"@%s **Release check**: please verify `pg_stat_activity` and see [runbook](https://example.com/runbook)\n```sql\nSELECT count(*) FROM pg_stat_activity;\n```",
		mm.meUser.Username,
	)
	ctxFocal := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chWatercooler.Id,
		Message:   ctxFocalText,
	})
	time.Sleep(50 * time.Millisecond)
	ctxAfter1 := createPost(mm.bobClient, &model.Post{
		ChannelId: mm.chWatercooler.Id,
		Message:   "After context 1: watching dashboards during the rollout window",
	})
	time.Sleep(50 * time.Millisecond)
	ctxAfter2 := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chWatercooler.Id,
		Message:   "After context 2: ping here if p99 latency spikes above 100ms",
	})

	ctxKey := "thread:" + ctxFocal.Id
	waitForItem(t, stack2.server.URL, ctxKey, "TC-18 standalone channel @me mention", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.TriggerKind == "mention" && it.LatestPostID == ctxFocal.Id, "waiting for TC-18 mention"
	})

	ctxLoaded := loadContext(t, stack2.server.URL, ctxKey, map[string]any{})
	if ctxLoaded.Mode != "channel" {
		t.Fatalf("TC-18: expected mode=%q, got %q (resp=%+v)", "channel", ctxLoaded.Mode, ctxLoaded)
	}
	if ctxLoaded.FocalPostID != ctxFocal.Id {
		t.Fatalf("TC-18: expected focal_post_id=%q, got %q", ctxFocal.Id, ctxLoaded.FocalPostID)
	}
	if ctxLoaded.Count != len(ctxLoaded.Messages) {
		t.Fatalf("TC-18: count=%d does not match len(messages)=%d", ctxLoaded.Count, len(ctxLoaded.Messages))
	}

	wantCtxSeq := []struct {
		id        string
		isContext bool
	}{
		{ctxBefore1.Id, true},
		{ctxBefore2.Id, true},
		{ctxFocal.Id, false},
		{ctxAfter1.Id, true},
		{ctxAfter2.Id, true},
	}
	if len(ctxLoaded.Messages) != len(wantCtxSeq) {
		t.Fatalf("TC-18: expected %d messages (2 before + focal + 2 after), got %d (%+v)",
			len(wantCtxSeq), len(ctxLoaded.Messages), ctxLoaded.Messages)
	}
	for i, want := range wantCtxSeq {
		got := ctxLoaded.Messages[i]
		if got.PostID != want.id || got.IsContext != want.isContext {
			t.Fatalf("TC-18: message[%d] = (post_id=%s, is_context=%t), want (post_id=%s, is_context=%t)",
				i, got.PostID, got.IsContext, want.id, want.isContext)
		}
		if i > 0 && got.CreateAt < ctxLoaded.Messages[i-1].CreateAt {
			t.Fatalf("TC-18: messages not chronological at idx %d (%d < %d)", i, got.CreateAt, ctxLoaded.Messages[i-1].CreateAt)
		}
	}
	if ctxLoaded.Messages[2].Text != ctxFocalText {
		t.Fatalf("TC-18: focal message text mismatch: got %q want %q", ctxLoaded.Messages[2].Text, ctxFocalText)
	}

	// Local SQLite must NOT be polluted with ephemeral is_context messages.
	_, ctxStored := getItemDetail(t, stack2.server.URL, ctxKey)
	if ctxStored == nil || len(ctxStored.Messages) != 1 || ctxStored.Messages[0].PostID != ctxFocal.Id || ctxStored.Messages[0].IsContext {
		t.Fatalf("TC-18: expected local SQLite to keep only focal message (zero is_context pollution), got %+v", ctxStored)
	}
	t.Logf("PASS TC-18: Surrounding channel context loaded (mode=%s, focal=%s, %d msgs chronological, SQLite kept 1 focal msg)",
		ctxLoaded.Mode, ctxLoaded.FocalPostID, ctxLoaded.Count)

	// =========================================================================
	// TC-19 — Inline Emoji Reactions + Trigger Rule Sync
	// =========================================================================
	findLocalReaction := func(list []store.MessageReaction, emoji string) (store.MessageReaction, bool) {
		for _, r := range list {
			if r.EmojiName == emoji {
				return r, true
			}
		}
		return store.MessageReaction{}, false
	}
	hasMMReaction := func(postID, userID, emoji string) bool {
		t.Helper()
		rxs, _, err := mm.meClient.GetReactions(ctx, postID)
		if err != nil {
			t.Fatalf("TC-19: GetReactions(%s): %v", postID, err)
		}
		for _, r := range rxs {
			if r != nil && r.UserId == userID && r.EmojiName == emoji {
				return true
			}
		}
		return false
	}

	// 1) Add non-trigger reaction `eyes` -> local reactions + real Mattermost updated, item remains reply.
	eyesAdd := toggleReaction(t, stack2.server.URL, ctxKey, ctxFocal.Id, "eyes", "add")
	if !eyesAdd.Added || eyesAdd.EmojiName != "eyes" || eyesAdd.MatchedAction != "" {
		t.Fatalf("TC-19.1: unexpected eyes add response: %+v", eyesAdd)
	}
	if rx, ok := findLocalReaction(eyesAdd.Reactions, "eyes"); !ok || rx.Count < 1 || !rx.Me {
		t.Fatalf("TC-19.1: expected eyes reaction with count>=1 and me=true, got %+v", eyesAdd.Reactions)
	}
	if !hasMMReaction(ctxFocal.Id, mm.meUser.Id, "eyes") {
		t.Fatalf("TC-19.1: real Mattermost GetReactions(%s) missing 'eyes' from user %s", ctxFocal.Id, mm.meUser.Username)
	}

	// 2) Add trigger-rule reaction `pushpin` -> matched_action=="task", item.state=="task", real Mattermost synced.
	pinAdd := toggleReaction(t, stack2.server.URL, ctxKey, ctxFocal.Id, "pushpin", "add")
	if !pinAdd.Added || pinAdd.EmojiName != "pushpin" || pinAdd.MatchedAction != "task" {
		t.Fatalf("TC-19.2: expected pushpin matched_action=task, got %+v", pinAdd)
	}
	if pinAdd.Item == nil || pinAdd.Item.State != "task" {
		t.Fatalf("TC-19.2: expected item.state=task after pushpin reaction, got %+v", pinAdd.Item)
	}
	if rx, ok := findLocalReaction(pinAdd.Reactions, "pushpin"); !ok || rx.Count < 1 || !rx.Me {
		t.Fatalf("TC-19.2: expected pushpin reaction with count>=1 and me=true, got %+v", pinAdd.Reactions)
	}
	if !hasMMReaction(ctxFocal.Id, mm.meUser.Id, "pushpin") {
		t.Fatalf("TC-19.2: real Mattermost GetReactions(%s) missing 'pushpin' from user %s", ctxFocal.Id, mm.meUser.Username)
	}

	// 3) Remove `eyes` -> removed from local reactions & real Mattermost, while `pushpin` and task state remain.
	eyesRem := toggleReaction(t, stack2.server.URL, ctxKey, ctxFocal.Id, "eyes", "remove")
	if eyesRem.Added || eyesRem.EmojiName != "eyes" {
		t.Fatalf("TC-19.3: unexpected eyes remove response: %+v", eyesRem)
	}
	if _, ok := findLocalReaction(eyesRem.Reactions, "eyes"); ok {
		t.Fatalf("TC-19.3: expected 'eyes' removed from local reactions, got %+v", eyesRem.Reactions)
	}
	if _, ok := findLocalReaction(eyesRem.Reactions, "pushpin"); !ok {
		t.Fatalf("TC-19.3: expected 'pushpin' to remain in local reactions, got %+v", eyesRem.Reactions)
	}
	if hasMMReaction(ctxFocal.Id, mm.meUser.Id, "eyes") {
		t.Fatalf("TC-19.3: real Mattermost GetReactions(%s) still contains removed 'eyes'", ctxFocal.Id)
	}
	if !hasMMReaction(ctxFocal.Id, mm.meUser.Id, "pushpin") {
		t.Fatalf("TC-19.3: real Mattermost GetReactions(%s) lost 'pushpin'", ctxFocal.Id)
	}

	// Allow WS reaction echoes to settle and verify persisted message reactions stay clean (no double-count).
	time.Sleep(300 * time.Millisecond)
	_, rxDetail := getItemDetail(t, stack2.server.URL, ctxKey)
	if rxDetail == nil || rxDetail.Item.State != "task" || len(rxDetail.Messages) != 1 {
		t.Fatalf("TC-19: unexpected persisted item detail after reaction echoes: %+v", rxDetail)
	}
	if _, ok := findLocalReaction(rxDetail.Messages[0].Reactions, "eyes"); ok {
		t.Fatalf("TC-19: 'eyes' reappeared in persisted reactions: %+v", rxDetail.Messages[0].Reactions)
	}
	if rx, ok := findLocalReaction(rxDetail.Messages[0].Reactions, "pushpin"); !ok || rx.Count != 1 || !rx.Me {
		t.Fatalf("TC-19: expected persisted pushpin (count=1, me=true), got %+v", rxDetail.Messages[0].Reactions)
	}
	t.Logf("PASS TC-19: Inline emoji reactions verified (add eyes, add pushpin -> matched_action=task & state=task, remove eyes; real Mattermost + local SQLite synced)")

	// =========================================================================
	// TC-20 — Real File & Image Proxy + Security Headers
	// =========================================================================
	pngBytes := buildTestPNG(t)
	svgBytes := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)

	pngUpload, _, err := mm.aliceClient.UploadFile(ctx, pngBytes, mm.chInfra.Id, "canary-chart.png")
	if err != nil || pngUpload == nil || len(pngUpload.FileInfos) != 1 {
		t.Fatalf("TC-20: UploadFile(PNG): err=%v resp=%+v", err, pngUpload)
	}
	pngFileID := pngUpload.FileInfos[0].Id

	svgUpload, _, err := mm.aliceClient.UploadFile(ctx, svgBytes, mm.chInfra.Id, "xss-probe.svg")
	if err != nil || svgUpload == nil || len(svgUpload.FileInfos) != 1 {
		t.Fatalf("TC-20: UploadFile(SVG): err=%v resp=%+v", err, svgUpload)
	}
	svgFileID := svgUpload.FileInfos[0].Id

	filePost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   fmt.Sprintf("@%s please review the attached PNG screenshot and SVG export", mm.meUser.Username),
		FileIds:   []string{pngFileID, svgFileID},
	})
	fileKey := "thread:" + filePost.Id
	fileDetail := waitForItem(t, stack2.server.URL, fileKey, "TC-20 mention with PNG + SVG attachments", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.TriggerKind == "mention" && it.LatestPostID == filePost.Id, "waiting for TC-20 attachment post"
	})

	var fileMsg *store.Message
	for i := range fileDetail.Messages {
		if fileDetail.Messages[i].PostID == filePost.Id {
			fileMsg = &fileDetail.Messages[i]
			break
		}
	}
	if fileMsg == nil || len(fileMsg.Files) != 2 {
		t.Fatalf("TC-20: expected message %s with 2 files in GET /api/items/%s, got %+v", filePost.Id, fileKey, fileDetail.Messages)
	}
	seenFiles := make(map[string]store.FileAttachment, len(fileMsg.Files))
	for _, f := range fileMsg.Files {
		seenFiles[f.ID] = f
	}
	if f, ok := seenFiles[pngFileID]; !ok || f.Name == "" || f.Size <= 0 {
		t.Fatalf("TC-20: PNG attachment %s missing or incomplete in message files: %+v", pngFileID, fileMsg.Files)
	}
	if f, ok := seenFiles[svgFileID]; !ok || f.Name == "" || f.Size <= 0 {
		t.Fatalf("TC-20: SVG attachment %s missing or incomplete in message files: %+v", svgFileID, fileMsg.Files)
	}

	// 1) GET /api/files/<png_id> -> inline image/png with security headers & PNG magic bytes, zero PAT leak.
	pngCode, pngHdr, pngBody := doRawHTTPResp(t, http.MethodGet, stack2.server.URL+"/api/files/"+pngFileID, nil, nil)
	if pngCode != http.StatusOK {
		t.Fatalf("TC-20: GET /api/files/%s status=%d body=%q", pngFileID, pngCode, string(pngBody))
	}
	if !strings.HasPrefix(strings.ToLower(pngHdr.Get("Content-Type")), "image/png") {
		t.Fatalf("TC-20: expected PNG Content-Type starting with image/png, got %q", pngHdr.Get("Content-Type"))
	}
	if !strings.HasPrefix(strings.ToLower(pngHdr.Get("Content-Disposition")), "inline") {
		t.Fatalf("TC-20: expected PNG Content-Disposition starting with inline, got %q", pngHdr.Get("Content-Disposition"))
	}
	if pngHdr.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("TC-20: expected PNG X-Content-Type-Options=nosniff, got %q", pngHdr.Get("X-Content-Type-Options"))
	}
	if !strings.Contains(strings.ToLower(pngHdr.Get("Content-Security-Policy")), "sandbox") {
		t.Fatalf("TC-20: expected PNG CSP containing sandbox, got %q", pngHdr.Get("Content-Security-Policy"))
	}
	if !bytes.HasPrefix(pngBody, []byte{0x89, 'P', 'N', 'G'}) {
		t.Fatalf("TC-20: expected PNG magic bytes \\x89PNG, got len=%d prefix=%x", len(pngBody), pngBody[:min(8, len(pngBody))])
	}
	assertNoAuthOrPATLeak(t, "TC-20 PNG", pngHdr, mm.pat)

	// 2) GET /api/files/<png_id>/thumbnail -> 200 with PNG or JPEG bytes (thumbnail or graceful fallback).
	thumbCode, thumbHdr, thumbBody := doRawHTTPResp(t, http.MethodGet, stack2.server.URL+"/api/files/"+pngFileID+"/thumbnail", nil, nil)
	if thumbCode != http.StatusOK {
		t.Fatalf("TC-20: GET /api/files/%s/thumbnail status=%d body=%q", pngFileID, thumbCode, string(thumbBody))
	}
	isThumbPNG := bytes.HasPrefix(thumbBody, []byte{0x89, 'P', 'N', 'G'})
	isThumbJPEG := bytes.HasPrefix(thumbBody, []byte{0xff, 0xd8, 0xff})
	if !isThumbPNG && !isThumbJPEG {
		t.Fatalf("TC-20: expected thumbnail to be PNG or JPEG bytes, got len=%d ct=%q prefix=%x",
			len(thumbBody), thumbHdr.Get("Content-Type"), thumbBody[:min(8, len(thumbBody))])
	}
	if thumbHdr.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(strings.ToLower(thumbHdr.Get("Content-Security-Policy")), "sandbox") {
		t.Fatalf("TC-20: thumbnail missing nosniff/sandbox headers: xcto=%q csp=%q",
			thumbHdr.Get("X-Content-Type-Options"), thumbHdr.Get("Content-Security-Policy"))
	}
	assertNoAuthOrPATLeak(t, "TC-20 PNG thumbnail", thumbHdr, mm.pat)

	// 3) GET /api/files/<png_id>?download=1 -> 200 with attachment Content-Disposition.
	dlCode, dlHdr, dlBody := doRawHTTPResp(t, http.MethodGet, stack2.server.URL+"/api/files/"+pngFileID+"?download=1", nil, nil)
	if dlCode != http.StatusOK {
		t.Fatalf("TC-20: GET /api/files/%s?download=1 status=%d body=%q", pngFileID, dlCode, string(dlBody))
	}
	if !strings.HasPrefix(strings.ToLower(dlHdr.Get("Content-Disposition")), "attachment") {
		t.Fatalf("TC-20: expected ?download=1 Content-Disposition starting with attachment, got %q", dlHdr.Get("Content-Disposition"))
	}
	if !bytes.HasPrefix(dlBody, []byte{0x89, 'P', 'N', 'G'}) {
		t.Fatalf("TC-20: expected ?download=1 body to start with PNG magic bytes, got len=%d", len(dlBody))
	}
	assertNoAuthOrPATLeak(t, "TC-20 PNG download", dlHdr, mm.pat)

	// 4) GET /api/files/<svg_id> -> 200 with Content-Disposition ALWAYS attachment (NEVER inline!), nosniff, sandbox.
	svgCode, svgHdr, svgBody := doRawHTTPResp(t, http.MethodGet, stack2.server.URL+"/api/files/"+svgFileID, nil, nil)
	if svgCode != http.StatusOK {
		t.Fatalf("TC-20: GET /api/files/%s status=%d body=%q", svgFileID, svgCode, string(svgBody))
	}
	if !strings.HasPrefix(strings.ToLower(svgHdr.Get("Content-Disposition")), "attachment") {
		t.Fatalf("TC-20: SECURITY FAILURE: SVG Content-Disposition must start with attachment (NEVER inline), got %q",
			svgHdr.Get("Content-Disposition"))
	}
	if svgHdr.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("TC-20: expected SVG X-Content-Type-Options=nosniff, got %q", svgHdr.Get("X-Content-Type-Options"))
	}
	if !strings.Contains(strings.ToLower(svgHdr.Get("Content-Security-Policy")), "sandbox") {
		t.Fatalf("TC-20: expected SVG CSP containing sandbox, got %q", svgHdr.Get("Content-Security-Policy"))
	}
	if !bytes.Contains(svgBody, []byte("<svg")) {
		t.Fatalf("TC-20: expected proxied SVG body to contain <svg, got len=%d", len(svgBody))
	}
	assertNoAuthOrPATLeak(t, "TC-20 SVG", svgHdr, mm.pat)
	t.Logf("PASS TC-20: Real file proxy verified (2 attachments ingested; PNG inline/thumbnail/download=1 + SVG forced attachment + nosniff + sandbox + zero PAT leak)")

	// =========================================================================
	// Browser-Showcase Prep (live connected state saved to MM_E2E_KEEP_DATA_DIR)
	// =========================================================================
	// 1) Set language to "ja" so live browser walkthrough opens in our v0.3 Japanese default UI.
	showcaseSettings := getSettings(t, stack2.server.URL)
	showcaseSettings.Language = "ja"
	savedShowcaseSettings := putSettings(t, stack2.server.URL, showcaseSettings)
	if savedShowcaseSettings.Language != "ja" {
		t.Fatalf("Showcase prep: expected language=ja, got %q", savedShowcaseSettings.Language)
	}

	// 2) Ensure tasks include overdue yesterday (slowKey), today (designKey), and tomorrow (shipKey).
	todayPatched := patchItem(t, stack2.server.URL, designKey, map[string]any{"due_at": todayDue})
	if todayPatched.Item.DueAt == nil || *todayPatched.Item.DueAt != todayDue {
		t.Fatalf("Showcase prep: failed to set today due_at on %s", designKey)
	}

	// 3) Create 1 live snoozed item backed by a real Mattermost post (via reply keyword "明日確認" -> snooze).
	snoozePost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chWatercooler.Id,
		Message:   fmt.Sprintf("@%s 来週の監視アラート閾値とオンコール当番を確認しましょう", mm.meUser.Username),
	})
	snoozeKey := "thread:" + snoozePost.Id
	waitForItem(t, stack2.server.URL, snoozeKey, "Showcase prep @me post for snooze", func(it *store.Item) (bool, string) {
		return it.State == "reply", "waiting for snooze candidate"
	})
	time.Sleep(120 * time.Millisecond)
	_ = createPost(mm.meClient, &model.Post{
		ChannelId: mm.chWatercooler.Id,
		RootId:    snoozePost.Id,
		Message:   "了解です、明日確認！",
	})
	waitForItem(t, stack2.server.URL, snoozeKey, "Showcase prep snoozed item", func(it *store.Item) (bool, string) {
		return it.State == "snoozed" && it.SnoozeUntil != nil, "waiting for snoozed state"
	})

	// 4) Seed 2 clean live Done items (1 unprotected, 1 noted) so the Done view & Clear Done modal are immediately inspectable.
	doneShowcasePost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   fmt.Sprintf("@%s 本番デプロイ手順書の最終レビューありがとうございます", mm.meUser.Username),
	})
	doneShowcaseKey := "thread:" + doneShowcasePost.Id
	waitForItem(t, stack2.server.URL, doneShowcaseKey, "Showcase prep done item", func(it *store.Item) (bool, string) {
		return it.State == "reply", "waiting for done showcase candidate"
	})
	patchItem(t, stack2.server.URL, doneShowcaseKey, map[string]any{
		"state": "done",
		"note":  "レビュー完了・リリース承認済み",
	})
	patchItem(t, stack2.server.URL, daveMentionKey, map[string]any{
		"state": "done",
	})

	// 5) Final audit of every item in the live showcase DB.
	finalAll := listItems(t, stack2.server.URL, "")
	var (
		hasReplyDM      bool
		hasReplyInfra   bool
		hasOverdueTask  bool
		hasTodayTask    bool
		hasTomorrowTask bool
		nowCheckMs      = time.Now().UnixMilli()
	)
	for _, it := range finalAll.Items {
		if strings.Contains(it.WebURL, "/_redirect/pl/") || strings.Contains(it.DesktopURL, "/_redirect/pl/") {
			t.Fatalf("Showcase audit: item %s still contains /_redirect/pl/: web=%q desktop=%q", it.UnitKey, it.WebURL, it.DesktopURL)
		}
		if it.State == "reply" {
			if it.ChannelType == "D" {
				hasReplyDM = true
			}
			if it.ChannelName == "Platform Infra" {
				hasReplyInfra = true
			}
		}
		if it.State == "task" && it.DueAt != nil {
			if *it.DueAt < nowCheckMs {
				hasOverdueTask = true
			}
			if *it.DueAt == todayDue {
				hasTodayTask = true
			}
			if *it.DueAt == tomorrowDue {
				hasTomorrowTask = true
			}
		}
		t.Logf("  showcase item: key=%s state=%s trigger=%s ch=%q sender=%q priority=%s tag=%q due=%v web=%s",
			it.UnitKey, it.State, it.TriggerKind, it.ChannelName, it.SenderName, it.Priority, it.Tag, it.DueAt, it.WebURL)
	}

	if finalAll.Counts["reply"] < 3 || !hasReplyDM || !hasReplyInfra {
		t.Fatalf("Showcase audit: expected >=3 reply items including DM & #Platform Infra, got reply=%d dm=%t infra=%t",
			finalAll.Counts["reply"], hasReplyDM, hasReplyInfra)
	}
	if !hasOverdueTask || !hasTodayTask || !hasTomorrowTask {
		t.Fatalf("Showcase audit: expected overdue/today/tomorrow tasks, got overdue=%t today=%t tomorrow=%t",
			hasOverdueTask, hasTodayTask, hasTomorrowTask)
	}
	if finalAll.Counts["waiting"] < 1 || finalAll.Counts["fyi"] < 1 || finalAll.Counts["snoozed"] < 1 || finalAll.Counts["done"] < 2 {
		t.Fatalf("Showcase audit: expected waiting>=1 fyi>=1 snoozed>=1 done>=2, got counts=%v", finalAll.Counts)
	}
	t.Logf("PASS Showcase Prep: language=ja, zero /_redirect/pl/ links, counts=%v (dataDir=%s)", finalAll.Counts, dataDir)
}
