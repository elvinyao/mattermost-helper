//go:build e2e

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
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

func (a syncAdapter) Reload(conn config.ResolvedConnection) {
	a.m.Reload(conn)
}

func (a syncAdapter) Status() any {
	return a.m.Status()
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

func startHelperStack(t *testing.T, dataDir string) *helperStack {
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
	mgr := syncmgr.NewManager(false, resolved, db, settingsStore, broadcaster.Publish)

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
		events: make(chan map[string]any, 128),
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

func listItems(t *testing.T, baseURL, state string) itemsListResp {
	t.Helper()
	u := baseURL + "/api/items"
	if state != "" {
		u += "?state=" + url.QueryEscape(state)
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

type mmBootstrap struct {
	mmURL          string
	meUser         *model.User
	aliceUser      *model.User
	bobUser        *model.User
	meClient       *model.Client4
	aliceClient    *model.Client4
	bobClient      *model.Client4
	pat            string
	team           *model.Team
	chInfra        *model.Channel
	chWatercooler  *model.Channel
	dmAlice        *model.Channel
	selfDM         *model.Channel
	gmChannel      *model.Channel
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

	t.Logf("Bootstrapped Mattermost: team=%s chInfra=%s dmAlice=%s selfDM=%s(name=%s) gm=%s",
		team.Name, chInfra.Id, dmAlice.Id, selfDM.Id, selfDM.Name, gmChannel.Id)

	return &mmBootstrap{
		mmURL:         mmURL,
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

	// Step 1: Bootstrap real Mattermost instance, users, real PAT, team, channels, DMs, GM.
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

	// Step 2: Start Mattermost Helper stack UNCONFIGURED and assert sync.state == "unconfigured".
	stack := startHelperStack(t, dataDir)
	defer stack.Close()

	waitUntil(t, 5*time.Second, "initial unconfigured health state", func() (bool, string) {
		h := getHealth(t, stack.server.URL)
		if !h.OK {
			return false, "ok=false"
		}
		return h.Sync.State == "unconfigured", fmt.Sprintf("state=%q", h.Sync.State)
	})
	t.Log("PASS Step 2: Helper started unconfigured (sync.state == unconfigured)")

	// Step 3: Settings hot-reload connection via PUT /api/connection with real PAT.
	verifySSL := true
	code, rawPut := doJSON(t, http.MethodPut, stack.server.URL+"/api/connection", map[string]any{
		"mm_url":     mm.mmURL,
		"mm_token":   mm.pat,
		"verify_ssl": verifySSL,
	})
	if code != http.StatusOK {
		t.Fatalf("PUT /api/connection status=%d body=%s", code, string(rawPut))
	}
	if strings.Contains(string(rawPut), mm.pat) {
		t.Fatalf("PUT /api/connection leaked raw PAT in response!")
	}

	code, rawConn := doJSON(t, http.MethodGet, stack.server.URL+"/api/connection", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/connection status=%d body=%s", code, string(rawConn))
	}
	if strings.Contains(string(rawConn), mm.pat) {
		t.Fatalf("GET /api/connection leaked raw PAT in response!")
	}
	var connView config.ConnectionView
	if err := json.Unmarshal(rawConn, &connView); err != nil {
		t.Fatalf("decode GET /api/connection: %v", err)
	}
	if !connView.HasToken {
		t.Fatalf("expected has_token=true, got false")
	}
	if connView.TokenHint != config.MaskToken(mm.pat) || !strings.HasPrefix(connView.TokenHint, "••••") {
		t.Fatalf("unexpected token_hint=%q (expected %q)", connView.TokenHint, config.MaskToken(mm.pat))
	}
	if connView.Source != "settings" {
		t.Fatalf("expected source=settings, got %q", connView.Source)
	}
	if connView.MMURL != mm.mmURL {
		t.Fatalf("expected mm_url=%q, got %q", mm.mmURL, connView.MMURL)
	}
	if fi, statErr := os.Stat(filepath.Join(dataDir, "connection.json")); statErr != nil {
		t.Fatalf("stat connection.json: %v", statErr)
	} else if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected connection.json mode 0600, got %o", perm)
	}

	// Poll /api/health until sync.state == "connected" and sync.me.username == me.Username.
	health := waitForConnected(t, stack.server.URL, mm.meUser.Username)
	t.Logf("PASS Step 3a: Hot-reload connected to live Mattermost as @%s (id=%s)", health.Sync.Me.Username, health.Sync.Me.ID)

	// Connect real SSE client to GET /api/events and verify initial connected event.
	sse := connectSSE(t, stack.server.URL)
	defer sse.Close()
	sse.WaitFor(t, 5*time.Second, "initial SSE connected event", func(ev map[string]any) bool {
		return ev["type"] == "connected"
	})
	t.Log("PASS Step 3b: SSE client connected to /api/events")

	ctx := context.Background()
	createPost := func(client *model.Client4, post *model.Post) *model.Post {
		t.Helper()
		p, _, err := client.CreatePost(ctx, post)
		if err != nil {
			t.Fatalf("CreatePost(ch=%s, msg=%q): %v", post.ChannelId, post.Message, err)
		}
		return p
	}

	// =========================================================================
	// S1 — Live DM
	// =========================================================================
	dmPost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.dmAlice.Id,
		Message:   "Hey, can you review the Q3 rollout plan today?",
	})
	dmUnitKey := "dm:" + mm.dmAlice.Id
	dmDetail := waitForItem(t, stack.server.URL, dmUnitKey, "S1 live DM item", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.TriggerKind == "dm" && it.LatestPostID == dmPost.Id, "waiting for DM"
	})
	if !strings.Contains(dmDetail.Item.DesktopURL, "/_redirect/pl/") {
		t.Fatalf("S1: expected desktop_url to contain /_redirect/pl/, got %q", dmDetail.Item.DesktopURL)
	}
	if !strings.HasPrefix(dmDetail.Item.DesktopURL, "mattermost://") {
		t.Fatalf("S1: expected mattermost:// desktop_url, got %q", dmDetail.Item.DesktopURL)
	}
	if dmDetail.Item.SenderName != "Alice Wang" {
		t.Fatalf("S1: expected sender_name=%q, got %q", "Alice Wang", dmDetail.Item.SenderName)
	}
	if dmDetail.Item.ChannelName != mm.aliceUser.Username {
		t.Fatalf("S1: expected DM channel_name=%q (not raw user1__user2), got %q", mm.aliceUser.Username, dmDetail.Item.ChannelName)
	}
	if len(dmDetail.Messages) == 0 {
		t.Fatalf("S1: expected stored DM message in detail response")
	}
	replyList := listItems(t, stack.server.URL, "reply")
	foundDMInList := false
	for _, it := range replyList.Items {
		if it.UnitKey == dmUnitKey {
			foundDMInList = true
			break
		}
	}
	if !foundDMInList {
		t.Fatalf("S1: expected %q in GET /api/items?state=reply, got %+v", dmUnitKey, replyList.Items)
	}
	sse.WaitFor(t, 5*time.Second, "S1 SSE refresh for DM", func(ev map[string]any) bool {
		return ev["type"] == "refresh" && ev["unit_key"] == dmUnitKey
	})
	t.Logf("PASS S1: Live DM arrived in reply (unit_key=%s desktop_url=%s) + SSE refresh received", dmUnitKey, dmDetail.Item.DesktopURL)

	// =========================================================================
	// S2 — Self-DM ignored
	// =========================================================================
	_ = createPost(mm.meClient, &model.Post{
		ChannelId: mm.selfDM.Id,
		Message:   "Private scratchpad reminder for myself",
	})
	selfDMKey := "dm:" + mm.selfDM.Id

	// =========================================================================
	// S3 — Live GM
	// =========================================================================
	gmPost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.gmChannel.Id,
		Message:   "Syncing with both of you on the database migration window",
	})
	gmUnitKey := "dm:" + mm.gmChannel.Id
	gmDetail := waitForItem(t, stack.server.URL, gmUnitKey, "S3 live GM item", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.TriggerKind == "gm" && it.LatestPostID == gmPost.Id, "waiting for GM"
	})
	if !strings.Contains(gmDetail.Item.DesktopURL, "/_redirect/pl/") {
		t.Fatalf("S3: expected GM desktop_url to contain /_redirect/pl/, got %q", gmDetail.Item.DesktopURL)
	}
	// Now that S3 arrived over the same WS stream after S2, verify S2 was never captured!
	assertNotCaptured(t, stack.server.URL, selfDMKey, "S2 Self-DM")
	for _, it := range listItems(t, stack.server.URL, "").Items {
		if it.ChannelID == mm.selfDM.Id {
			t.Fatalf("S2: Self-DM channel appeared in items list: %+v", it)
		}
	}
	t.Logf("PASS S2: Self-DM (%s) ignored", selfDMKey)
	t.Logf("PASS S3: Live GM arrived in reply (unit_key=%s trigger_kind=%s)", gmUnitKey, gmDetail.Item.TriggerKind)

	// =========================================================================
	// S4 — Channel @me mention
	// =========================================================================
	mentionPost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   fmt.Sprintf("@%s check pgbouncer pool", mm.meUser.Username),
	})
	mentionKey := "thread:" + mentionPost.Id
	mentionDetail := waitForItem(t, stack.server.URL, mentionKey, "S4 channel @me mention", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.TriggerKind == "mention", "waiting for mention"
	})
	expectedTeamPL := "/" + mm.team.Name + "/pl/"
	if !strings.Contains(mentionDetail.Item.DesktopURL, expectedTeamPL) {
		t.Fatalf("S4: expected desktop_url to contain %q, got %q", expectedTeamPL, mentionDetail.Item.DesktopURL)
	}
	if mentionDetail.Item.TeamName != mm.team.Name {
		t.Fatalf("S4: expected team_name=%q, got %q", mm.team.Name, mentionDetail.Item.TeamName)
	}
	if mentionDetail.Item.ChannelName != "Platform Infra" {
		t.Fatalf("S4: expected channel_name=%q, got %q", "Platform Infra", mentionDetail.Item.ChannelName)
	}
	if len(mentionDetail.Messages) == 0 {
		t.Fatalf("S4: expected stored mention message in detail response")
	}
	t.Logf("PASS S4: Channel @me mention arrived in reply (unit_key=%s desktop_url=%s)", mentionKey, mentionDetail.Item.DesktopURL)

	// =========================================================================
	// S5 — Code-block @me exclusion
	// =========================================================================
	codePost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   fmt.Sprintf("Sample config block:\n```\nreviewer = @%s\n```", mm.meUser.Username),
	})
	codeKey := "thread:" + codePost.Id

	// =========================================================================
	// S6 — post_edited adding @me
	// =========================================================================
	editPost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   "deploy started",
	})
	editKey := "thread:" + editPost.Id

	// Brief wait to let both S5 and initial S6 WS events pass through, then assert neither was captured.
	time.Sleep(1200 * time.Millisecond)
	assertNotCaptured(t, stack.server.URL, codeKey, "S5 code-block @me")
	assertNotCaptured(t, stack.server.URL, editKey, "S6 pre-edit post")

	// Edit S6 post via real Mattermost UpdatePost to add @me.
	editedCopy := editPost.Clone()
	editedCopy.Message = fmt.Sprintf("deploy started @%s", mm.meUser.Username)
	if _, _, err := mm.aliceClient.UpdatePost(ctx, editPost.Id, editedCopy); err != nil {
		t.Fatalf("S6 UpdatePost: %v", err)
	}
	editDetail := waitForItem(t, stack.server.URL, editKey, "S6 post_edited adding @me", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.TriggerKind == "mention" && strings.Contains(it.Preview, "@"+mm.meUser.Username), "waiting for edited mention"
	})
	// Re-check S5 after S6 succeeded over WS.
	assertNotCaptured(t, stack.server.URL, codeKey, "S5 code-block @me (post-S6 check)")
	t.Logf("PASS S5: Code-block @me excluded (%s)", codeKey)
	t.Logf("PASS S6: post_edited adding @me captured in reply (unit_key=%s preview=%q)", editKey, editDetail.Item.Preview)

	// =========================================================================
	// S7 — @all -> fyi & VIP escalation
	// =========================================================================
	allPost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   "@all weekly maintenance notice",
	})
	allKey := "thread:" + allPost.Id
	allDetail := waitForItem(t, stack.server.URL, allKey, "S7 @all -> fyi", func(it *store.Item) (bool, string) {
		return it.State == "fyi" && it.TriggerKind == "broadcast", "waiting for @all fyi"
	})
	if allDetail.Item.Priority != "normal" {
		t.Fatalf("S7: expected @all from non-VIP to have priority=normal, got %q", allDetail.Item.Priority)
	}

	// Update settings: add bob to vip_users and set language to "ja".
	curSettings := getSettings(t, stack.server.URL)
	curSettings.VIPUsers = []string{mm.bobUser.Username}
	curSettings.Language = "ja"
	savedSettings := putSettings(t, stack.server.URL, curSettings)
	if savedSettings.Language != "ja" || len(savedSettings.VIPUsers) != 1 || savedSettings.VIPUsers[0] != mm.bobUser.Username {
		t.Fatalf("S7: PUT /api/settings returned unexpected settings: %+v", savedSettings)
	}

	vipPost := createPost(mm.bobClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   "@channel urgent prod incident",
	})
	vipKey := "thread:" + vipPost.Id
	vipDetail := waitForItem(t, stack.server.URL, vipKey, "S7 VIP @channel -> reply high", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.Priority == "high" && it.TriggerKind == "broadcast", "waiting for VIP escalation"
	})
	t.Logf("PASS S7: @all -> fyi (%s), VIP @channel -> reply high (%s, language=ja)", allKey, vipDetail.Item.UnitKey)

	// =========================================================================
	// S8 — Tracked Thread follow-up + Polite closing filter
	// =========================================================================
	schemaRoot := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   "API schema draft",
	})
	schemaKey := "thread:" + schemaRoot.Id
	time.Sleep(600 * time.Millisecond)
	assertNotCaptured(t, stack.server.URL, schemaKey, "S8 unmentioned root post")

	// `me` replies in thread -> starts tracking thread.
	time.Sleep(100 * time.Millisecond)
	_ = createPost(mm.meClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		RootId:    schemaRoot.Id,
		Message:   "Thanks, I will review the nullable columns shortly.",
	})

	// Wait briefly to ensure strictly increasing CreateAt and WS processing of me's reply.
	time.Sleep(500 * time.Millisecond)

	// `alice` replies polite closing "收到" -> must NOT trigger reply.
	_ = createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		RootId:    schemaRoot.Id,
		Message:   "收到",
	})
	time.Sleep(1000 * time.Millisecond)
	assertNotCaptured(t, stack.server.URL, schemaKey, "S8 polite closing '收到'")

	// `alice` replies with a real question (no @me) -> must wake up in reply (trigger_kind == "thread").
	time.Sleep(100 * time.Millisecond)
	questionReply := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		RootId:    schemaRoot.Id,
		Message:   "能确认一下字段类型吗？",
	})
	schemaDetail := waitForItem(t, stack.server.URL, schemaKey, "S8 tracked thread follow-up", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.TriggerKind == "thread" && it.LatestPostID == questionReply.Id, "waiting for tracked thread reply"
	})
	t.Logf("PASS S8: Tracked thread ignored '收到' and woke up on follow-up (unit_key=%s trigger_kind=%s)", schemaKey, schemaDetail.Item.TriggerKind)

	// =========================================================================
	// S9 — Reply auto-resolve vs Task decoupling
	// =========================================================================
	// Part A: `me` replies in DM with alice -> DM item auto-transitions reply -> done.
	time.Sleep(100 * time.Millisecond)
	_ = createPost(mm.meClient, &model.Post{
		ChannelId: mm.dmAlice.Id,
		Message:   "Reviewed and approved the Q3 rollout plan!",
	})
	waitForItem(t, stack.server.URL, dmUnitKey, "S9 DM auto-resolve to done", func(it *store.Item) (bool, string) {
		return it.State == "done" && !it.NeedsReply && it.UnreadCount == 0, "waiting for DM auto-resolve"
	})

	// Part B: Move tracked thread item to `task` (and clear needs_reply first so we verify false -> true -> false).
	patchedTask := patchItem(t, stack.server.URL, schemaKey, map[string]any{
		"state":       "task",
		"needs_reply": false,
	})
	if patchedTask.Item.State != "task" || patchedTask.Item.NeedsReply {
		t.Fatalf("S9: expected state=task needs_reply=false after PATCH, got %+v", patchedTask.Item)
	}

	// `alice` replies again -> needs_reply becomes true, state stays task.
	time.Sleep(100 * time.Millisecond)
	aliceTaskReply := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		RootId:    schemaRoot.Id,
		Message:   "还有超时配置也请确认一下？",
	})
	waitForItem(t, stack.server.URL, schemaKey, "S9 task needs_reply=true on colleague reply", func(it *store.Item) (bool, string) {
		return it.State == "task" && it.NeedsReply && it.LatestPostID == aliceTaskReply.Id, "waiting for task needs_reply=true"
	})

	// `me` replies in thread -> needs_reply clears to false, state STAYS task.
	time.Sleep(100 * time.Millisecond)
	_ = createPost(mm.meClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		RootId:    schemaRoot.Id,
		Message:   "超时配置保持 30 秒即可。",
	})
	waitForItem(t, stack.server.URL, schemaKey, "S9 task stays task with needs_reply=false on my reply", func(it *store.Item) (bool, string) {
		return it.State == "task" && !it.NeedsReply && it.UnreadCount == 0, "waiting for task needs_reply=false"
	})
	t.Logf("PASS S9: DM auto-resolved reply->done; Task flipped needs_reply false->true->false while staying task")

	// =========================================================================
	// S10 — Live Custom Emoji triggers (reaction_added)
	// =========================================================================
	authPost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   "Refactor auth middleware",
	})
	authKey := "thread:" + authPost.Id
	time.Sleep(600 * time.Millisecond)
	assertNotCaptured(t, stack.server.URL, authKey, "S10 unmentioned auth post")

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

	// pushpin -> task
	saveReaction(authPost.Id, "pushpin")
	waitForItem(t, stack.server.URL, authKey, "S10 pushpin -> task", func(it *store.Item) (bool, string) {
		return it.State == "task" && it.TriggerKind == "emoji", "waiting for pushpin->task"
	})

	// hourglass_flowing_sand -> waiting
	saveReaction(authPost.Id, "hourglass_flowing_sand")
	waitForItem(t, stack.server.URL, authKey, "S10 hourglass_flowing_sand -> waiting", func(it *store.Item) (bool, string) {
		return it.State == "waiting" && it.WaitingSince != nil, "waiting for hourglass->waiting"
	})

	// alarm_clock -> snoozed
	saveReaction(authPost.Id, "alarm_clock")
	waitForItem(t, stack.server.URL, authKey, "S10 alarm_clock -> snoozed", func(it *store.Item) (bool, string) {
		return it.State == "snoozed" && it.SnoozeUntil != nil, "waiting for alarm_clock->snoozed"
	})

	// white_check_mark -> done
	saveReaction(authPost.Id, "white_check_mark")
	waitForItem(t, stack.server.URL, authKey, "S10 white_check_mark -> done", func(it *store.Item) (bool, string) {
		return it.State == "done", "waiting for white_check_mark->done"
	})

	// Add custom emoji rule: rocket -> task (tag: "ship", priority: "high").
	curSettings = getSettings(t, stack.server.URL)
	curSettings.EmojiRules = append(curSettings.EmojiRules, config.EmojiRule{
		Emoji:       "rocket",
		Action:      "task",
		Priority:    "high",
		Tag:         "ship",
		SnoozeHours: 4,
	})
	_ = putSettings(t, stack.server.URL, curSettings)

	shipPost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   "Ship v1.0 release",
	})
	shipKey := "thread:" + shipPost.Id
	saveReaction(shipPost.Id, "rocket")
	shipDetail := waitForItem(t, stack.server.URL, shipKey, "S10 custom rocket -> task(tag=ship,priority=high)", func(it *store.Item) (bool, string) {
		return it.State == "task" && it.Tag == "ship" && it.Priority == "high", "waiting for rocket rule"
	})
	t.Logf("PASS S10: Emoji rules pushpin->task, hourglass->waiting, alarm_clock->snoozed, check->done, custom rocket->task(tag=%s,priority=%s)",
		shipDetail.Item.Tag, shipDetail.Item.Priority)

	// =========================================================================
	// S11 — Offline gap & REST catch-up
	// =========================================================================
	beforeOffline := listItems(t, stack.server.URL, "")
	prevCount := len(beforeOffline.Items)
	t.Logf("Pre-offline item count: %d (counts=%v)", prevCount, beforeOffline.Counts)

	// Stop the first Helper stack cleanly so it is completely offline.
	sse.Close()
	stack.Close()

	// Ensure offline messages have strictly newer timestamps than recorded channel watermarks.
	time.Sleep(250 * time.Millisecond)
	offlineDMPost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.dmAlice.Id,
		Message:   "Offline DM test",
	})
	offlineMentionPost := createPost(mm.aliceClient, &model.Post{
		ChannelId: mm.chInfra.Id,
		Message:   fmt.Sprintf("@%s offline mention test", mm.meUser.Username),
	})
	offlineMentionKey := "thread:" + offlineMentionPost.Id

	// Start a brand-new Helper stack on the SAME SQLite DB & ConnectionStore (no env creds).
	stack2 := startHelperStack(t, dataDir)
	defer stack2.Close()

	waitForConnected(t, stack2.server.URL, mm.meUser.Username)

	// Both offline messages must be recovered via REST watermark catch-up.
	recoveredDM := waitForItem(t, stack2.server.URL, dmUnitKey, "S11 offline DM catch-up", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.LatestPostID == offlineDMPost.Id && strings.Contains(it.Preview, "Offline DM test"), "waiting for offline DM"
	})
	recoveredMention := waitForItem(t, stack2.server.URL, offlineMentionKey, "S11 offline mention catch-up", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.TriggerKind == "mention" && strings.Contains(it.Preview, "offline mention test"), "waiting for offline mention"
	})

	// Verify manual POST /api/sync succeeds cleanly against live Mattermost and creates zero duplicates.
	syncCode, syncRaw := doJSON(t, http.MethodPost, stack2.server.URL+"/api/sync", nil)
	if syncCode != http.StatusOK {
		t.Fatalf("S11: POST /api/sync status=%d body=%s", syncCode, string(syncRaw))
	}
	var syncPayload struct {
		OK     bool               `json:"ok"`
		Result syncmgr.SyncResult `json:"result"`
	}
	if err := json.Unmarshal(syncRaw, &syncPayload); err != nil {
		t.Fatalf("S11: decode POST /api/sync: %v (raw=%s)", err, string(syncRaw))
	}
	if !syncPayload.OK || !syncPayload.Result.OK {
		t.Fatalf("S11: POST /api/sync returned not-ok: %+v", syncPayload)
	}

	// Assert no duplicate items were created during catch-up or manual sync.
	afterOffline := listItems(t, stack2.server.URL, "")
	seenKeys := make(map[string]bool, len(afterOffline.Items))
	for _, it := range afterOffline.Items {
		if seenKeys[it.UnitKey] {
			t.Fatalf("S11: duplicate unit_key %q found after catch-up", it.UnitKey)
		}
		seenKeys[it.UnitKey] = true
		t.Logf("  final item: key=%s state=%s trigger=%s ch=%q sender=%q priority=%s tag=%q preview=%q",
			it.UnitKey, it.State, it.TriggerKind, it.ChannelName, it.SenderName, it.Priority, it.Tag, it.Preview)
	}
	expectedCount := prevCount + 1 // dmAlice reopened in place, offlineMentionPost added 1 new item
	if len(afterOffline.Items) != expectedCount {
		t.Fatalf("S11: expected %d total items after catch-up (prev=%d + 1 new), got %d (counts=%v)",
			expectedCount, prevCount, len(afterOffline.Items), afterOffline.Counts)
	}

	t.Logf("PASS S11: Offline gap REST catch-up recovered DM (%s) & mention (%s) with zero duplicates (total=%d, counts=%v)",
		recoveredDM.Item.UnitKey, recoveredMention.Item.UnitKey, len(afterOffline.Items), afterOffline.Counts)
}
