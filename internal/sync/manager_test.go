package sync

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mattermost/mattermost/server/public/model"

	"mattermost-helper/internal/config"
	"mattermost-helper/internal/mm"
	"mattermost-helper/internal/store"
)

type fakeWSConn struct {
	events    chan *model.WebSocketEvent
	responses chan *model.WebSocketResponse
	pings     chan bool
	listenErr error
	closeOnce sync.Once
	closed    atomic.Bool
}

func newFakeWSConn() *fakeWSConn {
	return &fakeWSConn{
		events:    make(chan *model.WebSocketEvent, 32),
		responses: make(chan *model.WebSocketResponse, 16),
		pings:     make(chan bool, 4),
	}
}

func (f *fakeWSConn) Events() <-chan *model.WebSocketEvent       { return f.events }
func (f *fakeWSConn) Responses() <-chan *model.WebSocketResponse { return f.responses }
func (f *fakeWSConn) PingTimeouts() <-chan bool                  { return f.pings }
func (f *fakeWSConn) ListenError() error                         { return f.listenErr }
func (f *fakeWSConn) Close() error {
	f.closeOnce.Do(func() {
		f.closed.Store(true)
		close(f.events)
		close(f.responses)
	})
	return nil
}

type wsDialCall struct {
	connID string
	seq    int64
}

type mockAPI struct {
	mu sync.Mutex

	getMeFn          func(context.Context) (*model.User, error)
	getTeamsFn       func(context.Context) ([]*model.Team, error)
	getChannelsFn    func(context.Context) ([]*model.Channel, error)
	getTeamChFn      func(context.Context, string) ([]*model.Channel, error)
	getChannelFn     func(context.Context, string) (*model.Channel, error)
	getUserFn        func(context.Context, string) (*model.User, error)
	getPostsSinceFn  func(context.Context, string, int64) (*model.PostList, error)
	getPostFn        func(context.Context, string) (*model.Post, error)
	createPostFn     func(context.Context, *model.Post) (*model.Post, error)
	getPostThreadFn  func(context.Context, string) (*model.PostList, error)
	getUserThreadsFn func(context.Context, string, int64) ([]*model.ThreadResponse, error)
	searchPostsFn    func(context.Context, string, string) (*model.PostList, error)
	getReactionsFn   func(context.Context, string) ([]*model.Reaction, error)
	dialWSFn         func(context.Context, string, int64) (mm.WSConn, error)

	getMeCalls       atomic.Int32
	getTeamsCalls    atomic.Int32
	getChannelsCalls atomic.Int32
	getPostsCalls    atomic.Int32
	getPostCalls     atomic.Int32
	createPostCalls  atomic.Int32
	getUserCalls     atomic.Int32
	searchCalls      atomic.Int32
	dialCalls        []wsDialCall
}

func newDefaultMockAPI() *mockAPI {
	m := &mockAPI{}
	m.getMeFn = func(context.Context) (*model.User, error) {
		return &model.User{
			Id:          "u-me",
			Username:    "elvin",
			FirstName:   "Elvin",
			LastName:    "Yao",
			NotifyProps: model.StringMap{"first_name": "false"},
		}, nil
	}
	m.getTeamsFn = func(context.Context) ([]*model.Team, error) {
		return []*model.Team{{Id: "t-eng", Name: "engineering"}}, nil
	}
	m.getChannelsFn = func(context.Context) ([]*model.Channel, error) {
		return []*model.Channel{
			{Id: "ch-1", TeamId: "t-eng", Type: model.ChannelTypeOpen, Name: "backend", DisplayName: "Backend", LastPostAt: 2000},
			{Id: "ch-idle", TeamId: "t-eng", Type: model.ChannelTypeOpen, Name: "idle", DisplayName: "Idle", LastPostAt: 0},
		}, nil
	}
	m.getTeamChFn = func(context.Context, string) ([]*model.Channel, error) { return nil, nil }
	m.getChannelFn = func(_ context.Context, cid string) (*model.Channel, error) {
		return &model.Channel{Id: cid, TeamId: "t-eng", Type: model.ChannelTypeOpen, Name: "backend", DisplayName: "Backend"}, nil
	}
	m.getUserFn = func(_ context.Context, uid string) (*model.User, error) {
		return &model.User{Id: uid, Username: "alice", FirstName: "Alice", LastName: "Chen"}, nil
	}
	m.searchPostsFn = func(context.Context, string, string) (*model.PostList, error) {
		pl := model.NewPostList()
		pl.AddOrder("p-my-root")
		pl.AddPost(&model.Post{
			Id:        "p-my-root",
			UserId:    "u-me",
			ChannelId: "ch-1",
			Message:   "Rolling out cache update",
			CreateAt:  500,
		})
		return pl, nil
	}
	m.getUserThreadsFn = func(context.Context, string, int64) ([]*model.ThreadResponse, error) { return nil, nil }
	m.getPostsSinceFn = func(context.Context, string, int64) (*model.PostList, error) {
		pl := model.NewPostList()
		pl.AddOrder("p-new-1")
		pl.AddPost(&model.Post{
			Id:        "p-new-1",
			UserId:    "u-alice",
			ChannelId: "ch-1",
			RootId:    "p-my-root",
			Message:   "Seeing elevated misses on shard 2 — should we pause?",
			CreateAt:  2000,
			UpdateAt:  2000,
		})
		return pl, nil
	}
	m.getPostFn = func(context.Context, string) (*model.Post, error) { return nil, nil }
	m.createPostFn = func(_ context.Context, p *model.Post) (*model.Post, error) {
		id := p.Id
		if id == "" {
			id = "p-created-mock"
		}
		uid := p.UserId
		if uid == "" {
			uid = "u-me"
		}
		createdAt := p.CreateAt
		if createdAt == 0 {
			createdAt = time.Now().UnixMilli()
		}
		return &model.Post{
			Id:        id,
			UserId:    uid,
			ChannelId: p.ChannelId,
			RootId:    p.RootId,
			Message:   p.Message,
			CreateAt:  createdAt,
			UpdateAt:  createdAt,
		}, nil
	}
	m.getPostThreadFn = func(context.Context, string) (*model.PostList, error) { return model.NewPostList(), nil }
	m.getReactionsFn = func(context.Context, string) ([]*model.Reaction, error) { return nil, nil }
	m.dialWSFn = func(ctx context.Context, _ string, _ int64) (mm.WSConn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return m
}

func (m *mockAPI) GetMe(ctx context.Context) (*model.User, error) {
	m.getMeCalls.Add(1)
	return m.getMeFn(ctx)
}
func (m *mockAPI) GetTeams(ctx context.Context) ([]*model.Team, error) {
	m.getTeamsCalls.Add(1)
	return m.getTeamsFn(ctx)
}
func (m *mockAPI) GetChannels(ctx context.Context) ([]*model.Channel, error) {
	m.getChannelsCalls.Add(1)
	return m.getChannelsFn(ctx)
}
func (m *mockAPI) GetTeamChannels(ctx context.Context, teamID string) ([]*model.Channel, error) {
	return m.getTeamChFn(ctx, teamID)
}
func (m *mockAPI) GetChannel(ctx context.Context, channelID string) (*model.Channel, error) {
	return m.getChannelFn(ctx, channelID)
}
func (m *mockAPI) GetUser(ctx context.Context, userID string) (*model.User, error) {
	m.getUserCalls.Add(1)
	return m.getUserFn(ctx, userID)
}
func (m *mockAPI) GetChannelPostsSince(ctx context.Context, channelID string, sinceMs int64) (*model.PostList, error) {
	m.getPostsCalls.Add(1)
	return m.getPostsSinceFn(ctx, channelID, sinceMs)
}
func (m *mockAPI) GetPost(ctx context.Context, postID string) (*model.Post, error) {
	m.getPostCalls.Add(1)
	return m.getPostFn(ctx, postID)
}
func (m *mockAPI) CreatePost(ctx context.Context, post *model.Post) (*model.Post, error) {
	m.createPostCalls.Add(1)
	return m.createPostFn(ctx, post)
}
func (m *mockAPI) GetPostThread(ctx context.Context, postID string) (*model.PostList, error) {
	return m.getPostThreadFn(ctx, postID)
}
func (m *mockAPI) GetUserThreads(ctx context.Context, teamID string, sinceMs int64) ([]*model.ThreadResponse, error) {
	return m.getUserThreadsFn(ctx, teamID, sinceMs)
}
func (m *mockAPI) SearchPosts(ctx context.Context, teamID, terms string) (*model.PostList, error) {
	m.searchCalls.Add(1)
	return m.searchPostsFn(ctx, teamID, terms)
}
func (m *mockAPI) GetPostReactions(ctx context.Context, postID string) ([]*model.Reaction, error) {
	return m.getReactionsFn(ctx, postID)
}
func (m *mockAPI) DialWebSocket(ctx context.Context, connID string, seq int64) (mm.WSConn, error) {
	m.mu.Lock()
	m.dialCalls = append(m.dialCalls, wsDialCall{connID: connID, seq: seq})
	m.mu.Unlock()
	return m.dialWSFn(ctx, connID, seq)
}
func (m *mockAPI) Close() error { return nil }

func (m *mockAPI) getDialCalls() []wsDialCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]wsDialCall, len(m.dialCalls))
	copy(out, m.dialCalls)
	return out
}

func makeWSEvent(evType model.WebsocketEventType, seq int64, data map[string]any) *model.WebSocketEvent {
	ev := model.NewWebSocketEvent(evType, "", "", "", nil, "")
	ev = ev.SetSequence(seq)
	if data != nil {
		ev = ev.SetData(data)
	}
	return ev
}

func setupSyncEnv(t *testing.T) (*store.DB, *config.SettingsStore) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "sync.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, config.NewSettingsStore(dir)
}

func TestSyncManagerDemoModeZeroNetwork(t *testing.T) {
	db, ss := setupSyncEnv(t)
	api := newDefaultMockAPI()

	var mu sync.Mutex
	var events []map[string]any
	mgr := NewManager(
		true,
		config.ResolvedConnection{},
		db,
		ss,
		func(ev map[string]any) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		},
		WithClient(api),
		WithMaintenanceInterval(time.Hour),
	)

	mgr.Start(context.Background())
	defer mgr.Stop()

	st := mgr.Status()
	if st.State != "demo" || st.Error != nil {
		t.Fatalf("expected demo status, got %+v", st)
	}
	counts, _ := db.CountsByState()
	if counts["reply"] == 0 {
		t.Fatalf("expected demo reply items seeded")
	}
	if api.getMeCalls.Load() != 0 || api.getChannelsCalls.Load() != 0 {
		t.Fatalf("demo mode made unexpected network calls")
	}

	// Reload in demo mode must keep demo state with zero network calls.
	mgr.Reload(config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat", VerifySSL: true, Source: "settings"})
	if mgr.Status().State != "demo" || api.getMeCalls.Load() != 0 {
		t.Fatalf("Reload in demo mode should stay demo with zero network calls")
	}

	res := mgr.SyncNow(context.Background())
	if !res.OK || res.Mode != "demo" {
		t.Fatalf("expected demo SyncNow result, got %+v", res)
	}
}

func TestSyncNowWatermarkBackfillAndThreadSeeding(t *testing.T) {
	db, ss := setupSyncEnv(t)
	api := newDefaultMockAPI()

	var mu sync.Mutex
	var events []map[string]any
	conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-123", VerifySSL: true, Source: "env"}
	mgr := NewManager(false, conn, db, ss, func(ev map[string]any) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}, WithClient(api))

	// First sync: seeds tracked_threads, fetches ch-1 (skips ch-idle), creates reply item.
	res1 := mgr.SyncNow(context.Background())
	if !res1.OK || res1.SyncedChannels != 1 || res1.UpdatedItems != 1 {
		t.Fatalf("unexpected res1: %+v", res1)
	}
	if val, ok, _ := db.GetKV("threads_seeded"); !ok || val != "1" {
		t.Fatalf("expected threads_seeded=1")
	}
	if tr, _ := db.GetTrackedThread("p-my-root"); tr == nil {
		t.Fatalf("expected p-my-root tracked")
	}
	item, _ := db.GetItem("thread:p-my-root")
	if item == nil || item.State != "reply" || item.TriggerKind != "thread" {
		t.Fatalf("expected reply thread item, got %+v", item)
	}
	ch1, _ := db.GetChannel("ch-1")
	if ch1 == nil || ch1.WatermarkTS != 2000 {
		t.Fatalf("expected ch-1 watermark=2000, got %+v", ch1)
	}
	mu.Lock()
	sawRefresh := false
	for _, e := range events {
		if e["type"] == "refresh" {
			sawRefresh = true
		}
	}
	mu.Unlock()
	if !sawRefresh {
		t.Fatalf("expected SSE refresh callback")
	}

	// Second sync with unchanged last_post_at -> skips ch-1 and does not re-seed threads.
	api.getPostsCalls.Store(0)
	api.searchCalls.Store(0)
	res2 := mgr.SyncNow(context.Background())
	if !res2.OK || res2.SyncedChannels != 0 {
		t.Fatalf("unexpected res2: %+v", res2)
	}
	if api.getPostsCalls.Load() != 0 || api.searchCalls.Load() != 0 {
		t.Fatalf("expected no redundant fetches on second sync")
	}
}

func TestWSEventsPostedEditedAndUncachedReactionFetch(t *testing.T) {
	db, ss := setupSyncEnv(t)
	api := newDefaultMockAPI()
	api.getPostFn = func(_ context.Context, pid string) (*model.Post, error) {
		return &model.Post{
			Id:        pid,
			UserId:    "u-bob",
			ChannelId: "ch-2",
			Message:   "Remember to renew TLS cert next week",
			CreateAt:  5000,
			UpdateAt:  5000,
		}, nil
	}
	api.getChannelFn = func(_ context.Context, cid string) (*model.Channel, error) {
		name, display := "backend", "Backend"
		if cid == "ch-2" {
			name, display = "ops", "Ops"
		}
		return &model.Channel{Id: cid, TeamId: "t-eng", Type: model.ChannelTypePrivate, Name: name, DisplayName: display}, nil
	}
	api.getUserFn = func(_ context.Context, uid string) (*model.User, error) {
		if uid == "u-bob" {
			return &model.User{Id: uid, Username: "bob", FirstName: "Bob", LastName: "Li"}, nil
		}
		return &model.User{Id: uid, Username: "alice", FirstName: "Alice", LastName: "Li"}, nil
	}

	conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-123", VerifySSL: true, Source: "env"}
	mgr := NewManager(false, conn, db, ss, nil, WithClient(api))
	ctx := context.Background()

	// 1. hello establishes connection_id + seq=0.
	if _, err := mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventHello, 0, map[string]any{"connection_id": "conn-1"})); err != nil {
		t.Fatalf("hello failed: %v", err)
	}
	if mgr.Status().State != "connected" {
		t.Fatalf("expected connected, got %s", mgr.Status().State)
	}

	// 2. posted with JSON-encoded post & mentions (no mention yet).
	rawPost := map[string]any{
		"id":         "p-live-1",
		"user_id":    "u-alice",
		"channel_id": "ch-1",
		"root_id":    "",
		"message":    "Drafting release notes",
		"create_at":  3000,
		"update_at":  3000,
		"type":       "",
	}
	rawJSON, _ := json.Marshal(rawPost)
	if it, err := mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventPosted, 1, map[string]any{
		"post":     string(rawJSON),
		"mentions": "[]",
	})); err != nil || it != nil {
		t.Fatalf("unmentioned post should return nil: %+v err=%v", it, err)
	}

	// 3. post_edited adds @elvin -> creates reply item.
	rawPost["message"] = "Drafting release notes — @elvin please verify changelog"
	rawPost["update_at"] = 3100
	editedJSON, _ := json.Marshal(rawPost)
	updated, err := mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventPostEdited, 2, map[string]any{
		"post": string(editedJSON),
	}))
	if err != nil || updated == nil || updated.UnitKey != "thread:p-live-1" || updated.State != "reply" {
		t.Fatalf("post_edited mention failed: %+v err=%v", updated, err)
	}

	// 4. reaction_added by someone else -> ignored without calling GetPost!
	rOther, _ := json.Marshal(map[string]any{"user_id": "u-alice", "post_id": "p-uncached", "emoji_name": "pushpin"})
	_, _ = mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventReactionAdded, 3, map[string]any{"reaction": string(rOther)}))
	if api.getPostCalls.Load() != 0 {
		t.Fatalf("other user reaction called GetPost")
	}

	// 4b. reaction_added by me with unconfigured emoji -> ignored BEFORE calling GetPost!
	rUnconf, _ := json.Marshal(map[string]any{"user_id": "u-me", "post_id": "p-uncached", "emoji_name": "thumbsup"})
	_, _ = mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventReactionAdded, 4, map[string]any{"reaction": string(rUnconf)}))
	if api.getPostCalls.Load() != 0 {
		t.Fatalf("unconfigured emoji reaction called GetPost")
	}

	// 5. reaction_added by me with configured pushpin on uncached post -> fetches post/channel/user & creates Task!
	rMine, _ := json.Marshal(map[string]any{"user_id": "u-me", "post_id": "p-uncached", "emoji_name": "pushpin"})
	taskItem, err := mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventReactionAdded, 5, map[string]any{"reaction": string(rMine)}))
	if err != nil || taskItem == nil || taskItem.UnitKey != "thread:p-uncached" ||
		taskItem.State != "task" || taskItem.TriggerKind != "emoji" || taskItem.TeamName != "engineering" {
		t.Fatalf("reaction task capture failed: %+v err=%v", taskItem, err)
	}
	if api.getPostCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 GetPost call, got %d", api.getPostCalls.Load())
	}
}

func TestWSReliableResumeVsGapAndConnIDChangeBackfill(t *testing.T) {
	db, ss := setupSyncEnv(t)
	api := newDefaultMockAPI()
	conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-123", VerifySSL: true, Source: "env"}
	mgr := NewManager(false, conn, db, ss, nil, WithClient(api))
	ctx := context.Background()

	// Initial hello -> connID="c1", expected seq=1 (no sync triggered since initial sync wasn't marked needed).
	_, _ = mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventHello, 0, map[string]any{"connection_id": "c1"}))
	if api.getTeamsCalls.Load() != 0 {
		t.Fatalf("expected 0 syncs on initial hello, got %d", api.getTeamsCalls.Load())
	}

	// Reconnect with SAME connection_id -> no redundant REST backfill.
	_, _ = mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventHello, 0, map[string]any{"connection_id": "c1"}))
	if api.getTeamsCalls.Load() != 0 {
		t.Fatalf("expected 0 syncs on same conn_id hello, got %d", api.getTeamsCalls.Load())
	}

	// Normal in-order event seq=1 -> no backfill.
	_, _ = mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventTyping, 1, map[string]any{}))
	if api.getTeamsCalls.Load() != 0 {
		t.Fatalf("expected 0 syncs on in-order seq=1")
	}

	// Sequence jump (expected 2, received 5) -> triggers REST backfill!
	_, _ = mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventTyping, 5, map[string]any{}))
	if api.getTeamsCalls.Load() != 1 {
		t.Fatalf("expected 1 sync on seq jump, got %d", api.getTeamsCalls.Load())
	}

	// Reconnect with DIFFERENT connection_id -> triggers REST backfill!
	_, _ = mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventHello, 0, map[string]any{"connection_id": "c2"}))
	if api.getTeamsCalls.Load() != 2 {
		t.Fatalf("expected 2 syncs after conn_id change, got %d", api.getTeamsCalls.Load())
	}
}

func TestAuthErrorStopsWSReconnectStorm(t *testing.T) {
	conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "bad-tok", VerifySSL: true, Source: "env"}

	// Case 1: REST bootstrap returns *mm.AuthError -> loop exits immediately, never dials WS.
	t.Run("rest_bootstrap_401", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		api := newDefaultMockAPI()
		api.getMeFn = func(context.Context) (*model.User, error) {
			return nil, &mm.AuthError{StatusCode: http.StatusUnauthorized, Message: "Session expired"}
		}

		mgr := NewManager(false, conn, db, ss, nil, WithClient(api), WithMaintenanceInterval(time.Hour))
		mgr.Start(context.Background())
		defer mgr.Stop()

		waitFor(t, 2*time.Second, func() bool { return mgr.Status().State == "auth_error" })
		if calls := api.getDialCalls(); len(calls) != 0 {
			t.Fatalf("expected 0 WS dials on REST auth_error, got %d", len(calls))
		}
	})

	// Case 2: REST succeeds, WS handshake returns *mm.AuthError -> stops after 1 attempt.
	t.Run("ws_handshake_401", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		api := newDefaultMockAPI()
		api.dialWSFn = func(context.Context, string, int64) (mm.WSConn, error) {
			return nil, &mm.AuthError{StatusCode: http.StatusUnauthorized, Message: "HTTP 401"}
		}

		mgr := NewManager(false, conn, db, ss, nil, WithClient(api), WithMaintenanceInterval(time.Hour))
		mgr.Start(context.Background())
		defer mgr.Stop()

		waitFor(t, 2*time.Second, func() bool { return mgr.Status().State == "auth_error" })
		time.Sleep(50 * time.Millisecond)
		if calls := api.getDialCalls(); len(calls) != 1 {
			t.Fatalf("expected exactly 1 WS dial attempt on 401, got %d", len(calls))
		}
	})

	// Case 3: WS connects, server sends FAIL auth response -> stops immediately.
	t.Run("ws_fail_response_401", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		api := newDefaultMockAPI()
		api.dialWSFn = func(context.Context, string, int64) (mm.WSConn, error) {
			ws := newFakeWSConn()
			ws.responses <- &model.WebSocketResponse{
				Status:   model.StatusFail,
				SeqReply: 1,
				Error:    &model.AppError{Id: "api.web_socket.connect.auth.app_error", Message: "Invalid token", StatusCode: 401},
			}
			return ws, nil
		}

		mgr := NewManager(false, conn, db, ss, nil, WithClient(api), WithMaintenanceInterval(time.Hour))
		mgr.Start(context.Background())
		defer mgr.Stop()

		waitFor(t, 2*time.Second, func() bool { return mgr.Status().State == "auth_error" })
		time.Sleep(50 * time.Millisecond)
		if calls := api.getDialCalls(); len(calls) != 1 {
			t.Fatalf("expected exactly 1 WS dial on FAIL response, got %d", len(calls))
		}
	})
}

func TestLiveLoopReliableWSReconnect(t *testing.T) {
	db, ss := setupSyncEnv(t)
	api := newDefaultMockAPI()

	secondConnected := make(chan struct{})
	var dialNum atomic.Int32
	api.dialWSFn = func(ctx context.Context, connID string, seq int64) (mm.WSConn, error) {
		ws := newFakeWSConn()
		n := dialNum.Add(1)
		if n == 1 {
			ws.events <- makeWSEvent(model.WebsocketEventHello, 0, map[string]any{"connection_id": "conn-a"})
			postJSON, _ := json.Marshal(map[string]any{
				"id":         "p-ws-live",
				"user_id":    "u-alice",
				"channel_id": "ch-1",
				"root_id":    "",
				"message":    "@elvin live ping",
				"create_at":  4000,
				"update_at":  4000,
			})
			ws.events <- makeWSEvent(model.WebsocketEventPosted, 1, map[string]any{
				"post":     string(postJSON),
				"mentions": `["u-me"]`,
			})
			// Simulate abrupt disconnect after delivering seq 0 and seq 1.
			go func() {
				time.Sleep(20 * time.Millisecond)
				_ = ws.Close()
			}()
			return ws, nil
		}
		ws.events <- makeWSEvent(model.WebsocketEventHello, 0, map[string]any{"connection_id": "conn-b"})
		go func() {
			close(secondConnected)
			<-ctx.Done()
			_ = ws.Close()
		}()
		return ws, nil
	}

	conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-live", VerifySSL: true, Source: "env"}
	mgr := NewManager(
		false, conn, db, ss, nil,
		WithClient(api),
		WithMaintenanceInterval(time.Hour),
		WithSleepFunc(func(ctx context.Context, _ time.Duration) error { return ctx.Err() }),
	)
	mgr.Start(context.Background())
	defer mgr.Stop()

	select {
	case <-secondConnected:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for second WS connection")
	}

	// Wait for conn-b hello catch-up to settle.
	waitFor(t, 2*time.Second, func() bool { return api.getTeamsCalls.Load() >= 2 })

	calls := api.getDialCalls()
	if len(calls) < 2 {
		t.Fatalf("expected >= 2 dial calls, got %d", len(calls))
	}
	if calls[0].connID != "" {
		t.Fatalf("expected empty connID on first dial, got %+v", calls[0])
	}
	if calls[1].connID != "conn-a" || calls[1].seq != 2 {
		t.Fatalf("expected reliable reconnect with connID=conn-a seq=2, got %+v", calls[1])
	}
	if it, _ := db.GetItem("thread:p-ws-live"); it == nil {
		t.Fatalf("expected p-ws-live item persisted")
	}
}

func TestSeedTrackedThreadsIgnoresLastViewedAtAndCachesBotFlag(t *testing.T) {
	db, ss := setupSyncEnv(t)
	api := newDefaultMockAPI()
	api.getUserThreadsFn = func(context.Context, string, int64) ([]*model.ThreadResponse, error) {
		return []*model.ThreadResponse{
			{
				PostId:       "p-my-root",
				LastViewedAt: 2500, // after Alice's unanswered reply at 2000!
				Post:         &model.Post{Id: "p-my-root", ChannelId: "ch-1", CreateAt: 500},
			},
			{
				PostId:       "p-crt-only",
				LastViewedAt: 5000,
				Post:         &model.Post{Id: "p-crt-only", ChannelId: "ch-1", CreateAt: 100},
			},
		}, nil
	}

	conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-123", VerifySSL: true, Source: "env"}
	mgr := NewManager(false, conn, db, ss, nil, WithClient(api))
	ctx := context.Background()

	res := mgr.SyncNow(ctx)
	if !res.OK {
		t.Fatalf("SyncNow failed: %+v", res)
	}

	// Exact search_posts timestamp (500) preserved; last_viewed_at (2500) did NOT overwrite it!
	tr1, _ := db.GetTrackedThread("p-my-root")
	tr2, _ := db.GetTrackedThread("p-crt-only")
	if tr1 == nil || tr1.MyLastPostAt != 500 {
		t.Fatalf("expected p-my-root my_last_post_at=500, got %+v", tr1)
	}
	if tr2 == nil || tr2.MyLastPostAt != 100 {
		t.Fatalf("expected p-crt-only my_last_post_at=100, got %+v", tr2)
	}
	if it, _ := db.GetItem("thread:p-my-root"); it == nil || it.State != "reply" {
		t.Fatalf("Alice's unanswered reply at t=2000 must be captured: %+v", it)
	}

	// Bot flag preserved across cached getSender calls.
	api.getUserCalls.Store(0)
	api.getUserFn = func(_ context.Context, uid string) (*model.User, error) {
		return &model.User{Id: uid, Username: "ci-bot", FirstName: "CI", LastName: "Bot", IsBot: true}, nil
	}
	s1, err := mgr.getSender(ctx, api, "u-ci-bot", "")
	if err != nil || !s1.IsBot {
		t.Fatalf("expected first sender IsBot=true, got %+v err=%v", s1, err)
	}
	s2, err := mgr.getSender(ctx, api, "u-ci-bot", "")
	if err != nil || !s2.IsBot {
		t.Fatalf("expected cached sender IsBot=true, got %+v err=%v", s2, err)
	}
	if api.getUserCalls.Load() != 1 {
		t.Fatalf("expected GetUser called once (second from cache), got %d", api.getUserCalls.Load())
	}

	// Engine ignores cached bot broadcast.
	ch1, _ := db.GetChannel("ch-1")
	it, err := mgr.Engine().ProcessPost(
		&model.Post{Id: "p-bot-cached", UserId: "u-ci-bot", ChannelId: "ch-1", Message: "@all nightly build green", CreateAt: 6000},
		ch1, s2, nil, false,
	)
	if err != nil || it != nil {
		t.Fatalf("expected cached bot broadcast ignored, got %+v err=%v", it, err)
	}
}

func TestHotReloadUnconfiguredToLiveAndBack(t *testing.T) {
	db, ss := setupSyncEnv(t)

	var mu sync.Mutex
	var createdConns []config.ResolvedConnection
	factory := func(c config.ResolvedConnection) (mm.API, error) {
		mu.Lock()
		createdConns = append(createdConns, c)
		mu.Unlock()

		api := newDefaultMockAPI()
		api.dialWSFn = func(ctx context.Context, _ string, _ int64) (mm.WSConn, error) {
			ws := newFakeWSConn()
			ws.events <- makeWSEvent(model.WebsocketEventHello, 0, map[string]any{"connection_id": "conn-" + c.MMToken})
			go func() {
				<-ctx.Done()
				_ = ws.Close()
			}()
			return ws, nil
		}
		return api, nil
	}

	// Start unconfigured -> state="unconfigured", zero network calls.
	mgr := NewManager(
		false,
		config.ResolvedConnection{Source: "none"},
		db,
		ss,
		nil,
		WithClientFactory(factory),
		WithMaintenanceInterval(time.Hour),
	)
	mgr.Start(context.Background())
	defer mgr.Stop()

	if st := mgr.Status(); st.State != "unconfigured" {
		t.Fatalf("expected initial unconfigured state, got %+v", st)
	}
	if res := mgr.SyncNow(context.Background()); res.OK {
		t.Fatalf("SyncNow while unconfigured should return ok=false")
	}

	// Hot reload with valid credentials -> connects cleanly!
	mgr.Reload(config.ResolvedConnection{
		MMURL:     "https://mm1.example.com",
		MMToken:   "pat-1",
		VerifySSL: true,
		Source:    "settings",
	})
	waitFor(t, 3*time.Second, func() bool { return mgr.Status().State == "connected" })

	// Hot reload with updated credentials -> cleanly stops old worker and reconnects with new credentials!
	mgr.Reload(config.ResolvedConnection{
		MMURL:     "https://mm2.example.com",
		MMToken:   "pat-2",
		VerifySSL: false,
		Source:    "settings",
	})
	waitFor(t, 3*time.Second, func() bool {
		mu.Lock()
		n := len(createdConns)
		mu.Unlock()
		return n == 2 && mgr.Status().State == "connected"
	})

	// Hot reload clearing token -> cleanly stops worker and returns to unconfigured!
	mgr.Reload(config.ResolvedConnection{
		MMURL:     "https://mm2.example.com",
		MMToken:   "",
		VerifySSL: false,
		Source:    "settings",
	})
	if st := mgr.Status(); st.State != "unconfigured" {
		t.Fatalf("expected unconfigured after clearing token, got %+v", st)
	}
}

func TestFetchAllChannels404FallbackAndFirstNameMention(t *testing.T) {
	db, ss := setupSyncEnv(t)
	api := newDefaultMockAPI()
	api.getMeFn = func(context.Context) (*model.User, error) {
		return &model.User{
			Id:          "u-me",
			Username:    "elvin",
			FirstName:   "Elvin",
			LastName:    "Yao",
			NotifyProps: model.StringMap{"first_name": "true"},
		}, nil
	}
	api.getChannelsFn = func(context.Context) ([]*model.Channel, error) {
		return nil, &mm.MattermostError{StatusCode: http.StatusNotFound, Message: "endpoint unavailable"}
	}
	api.getTeamChFn = func(_ context.Context, tid string) ([]*model.Channel, error) {
		return []*model.Channel{
			{Id: "ch-legacy", TeamId: tid, Type: model.ChannelTypeOpen, Name: "legacy", DisplayName: "Legacy", LastPostAt: 9000},
		}, nil
	}
	api.getPostsSinceFn = func(_ context.Context, cid string, _ int64) (*model.PostList, error) {
		pl := model.NewPostList()
		pl.AddOrder("p-fname")
		pl.AddPost(&model.Post{
			Id:        "p-fname",
			UserId:    "u-alice",
			ChannelId: cid,
			Message:   "Hey Elvin can you check this?",
			CreateAt:  9000,
			UpdateAt:  9000,
		})
		return pl, nil
	}

	conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-old", VerifySSL: true, Source: "env"}
	mgr := NewManager(false, conn, db, ss, nil, WithClient(api))
	res := mgr.SyncNow(context.Background())
	if !res.OK || res.SyncedChannels != 1 || res.UpdatedItems != 1 {
		t.Fatalf("expected 404 fallback + first_name mention capture, got %+v", res)
	}
	it, _ := db.GetItem("thread:p-fname")
	if it == nil || it.State != "reply" || it.TriggerKind != "mention" {
		t.Fatalf("expected reply item via first_name mention, got %+v", it)
	}
}

func TestDefaultTeamPersistenceRedirectRepairAndDMDeepLinks(t *testing.T) {
	db, ss := setupSyncEnv(t)
	// Pre-seed a legacy item with /_redirect/pl/ deep links.
	_, err := db.UpsertItem(store.Item{
		UnitKey:        "dm:ch-old-dm",
		State:          "reply",
		TriggerKind:    "dm",
		ChannelID:      "ch-old-dm",
		ChannelName:    "alice",
		ChannelType:    "D",
		LatestPostID:   "p-old-dm",
		TriggerAt:      1000,
		LastActivityAt: 1000,
		WebURL:         "https://chat.example.com/_redirect/pl/p-old-dm",
		DesktopURL:     "mattermost://chat.example.com/_redirect/pl/p-old-dm",
	})
	if err != nil {
		t.Fatal(err)
	}

	api := newDefaultMockAPI()
	api.getChannelFn = func(_ context.Context, cid string) (*model.Channel, error) {
		if cid == "ch-dm-live" {
			return &model.Channel{Id: cid, TeamId: "", Type: model.ChannelTypeDirect, Name: "u-alice__u-me"}, nil
		}
		return &model.Channel{Id: cid, TeamId: "t-eng", Type: model.ChannelTypeOpen, Name: "backend", DisplayName: "Backend"}, nil
	}

	conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-123", VerifySSL: true, Source: "env"}
	mgr := NewManager(false, conn, db, ss, nil, WithClient(api))
	ctx := context.Background()

	res := mgr.SyncNow(ctx)
	if !res.OK {
		t.Fatalf("SyncNow failed: %+v", res)
	}
	if val, ok, _ := db.GetKV("default_team_name"); !ok || val != "engineering" {
		t.Fatalf("expected default_team_name=engineering in kv, got (%q, %v)", val, ok)
	}
	if mgr.Engine().DefaultTeam() != "engineering" {
		t.Fatalf("expected engine default team engineering, got %q", mgr.Engine().DefaultTeam())
	}
	repaired, _ := db.GetItem("dm:ch-old-dm")
	if repaired.WebURL != "https://chat.example.com/engineering/pl/p-old-dm" ||
		repaired.DesktopURL != "mattermost://chat.example.com/engineering/pl/p-old-dm" {
		t.Fatalf("legacy redirect link not repaired: %+v", repaired)
	}

	// New DM arriving via WS uses /engineering/pl/<post_id>.
	dmPostJSON, _ := json.Marshal(map[string]any{
		"id":         "p-dm-new",
		"user_id":    "u-alice",
		"channel_id": "ch-dm-live",
		"message":    "Quick sync?",
		"create_at":  5000,
		"update_at":  5000,
	})
	dmItem, err := mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventPosted, 1, map[string]any{
		"post": string(dmPostJSON),
	}))
	if err != nil || dmItem == nil {
		t.Fatalf("WS DM failed: %+v err=%v", dmItem, err)
	}
	if dmItem.WebURL != "https://chat.example.com/engineering/pl/p-dm-new" ||
		dmItem.DesktopURL != "mattermost://chat.example.com/engineering/pl/p-dm-new" {
		t.Fatalf("expected /engineering/pl/ DM links, got web=%s desktop=%s", dmItem.WebURL, dmItem.DesktopURL)
	}
}

func TestReplyToItemDemoAndLiveModes(t *testing.T) {
	t.Run("demo_mode", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		api := newDefaultMockAPI()
		var mu sync.Mutex
		var events []map[string]any
		mgr := NewManager(true, config.ResolvedConnection{}, db, ss, func(ev map[string]any) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}, WithClient(api), WithMaintenanceInterval(time.Hour))
		mgr.Start(context.Background())
		defer mgr.Stop()

		// Missing item -> ErrNotFound.
		if _, err := mgr.ReplyToItem(context.Background(), "thread:does-not-exist", "hi"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound, got %v", err)
		}
		// Empty message -> error.
		if _, err := mgr.ReplyToItem(context.Background(), "dm:demo-ch-elena", "   "); err == nil {
			t.Fatalf("expected error on empty reply text")
		}

		// Reply with keyword "我看下" transitions demo DM reply -> task!
		res1, err := mgr.ReplyToItem(context.Background(), "dm:demo-ch-elena", "我看下，17:30 前给你签字")
		if err != nil {
			t.Fatalf("demo ReplyToItem keyword failed: %v", err)
		}
		if res1.Item == nil || res1.Item.State != "task" || res1.MatchedAction != "task" || res1.MatchedToken != "我看下" ||
			!strings.HasPrefix(res1.PostID, "demo-reply-") {
			t.Fatalf("unexpected demo keyword ReplyResult: %+v", res1)
		}
		if api.createPostCalls.Load() != 0 {
			t.Fatalf("demo mode must make zero network calls")
		}
		msgs, _ := db.ListMessages("dm:demo-ch-elena", 30)
		lastMsg := msgs[len(msgs)-1]
		if lastMsg.PostID != res1.PostID || !lastMsg.IsMe || lastMsg.Text != "我看下，17:30 前给你签字" {
			t.Fatalf("unexpected last demo message: %+v", lastMsg)
		}

		// Plain reply on demo channel thread resolves reply -> done.
		res2, err := mgr.ReplyToItem(context.Background(), "thread:demo-p-201", "已经切到 transaction pooling 了")
		if err != nil {
			t.Fatalf("demo ReplyToItem plain failed: %v", err)
		}
		if res2.Item == nil || res2.Item.State != "done" || res2.MatchedAction != "" || res2.MatchedToken != "" {
			t.Fatalf("unexpected demo plain ReplyResult: %+v", res2)
		}

		mu.Lock()
		replyRefreshes := 0
		for _, e := range events {
			if e["type"] == "refresh" && e["reason"] == "reply" {
				replyRefreshes++
			}
		}
		mu.Unlock()
		if replyRefreshes < 2 {
			t.Fatalf("expected >= 2 SSE reply refresh events, got %d", replyRefreshes)
		}
	})

	t.Run("live_mode_and_not_connected", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		_, _ = db.UpsertItem(store.Item{
			UnitKey:        "thread:p-live-root",
			State:          "reply",
			NeedsReply:     true,
			TriggerKind:    "mention",
			ChannelID:      "ch-1",
			ChannelName:    "backend",
			ChannelType:    "O",
			TeamName:       "engineering",
			RootID:         "",
			LatestPostID:   "p-live-root",
			SenderID:       "u-alice",
			SenderName:     "Alice",
			Preview:        "@elvin please review",
			TriggerAt:      1000,
			LastActivityAt: 1000,
		})

		// Unconfigured manager -> ErrNotConnected.
		unconf := NewManager(false, config.ResolvedConnection{Source: "none"}, db, ss, nil)
		if _, err := unconf.ReplyToItem(context.Background(), "thread:p-live-root", "checking"); !errors.Is(err, ErrNotConnected) {
			t.Fatalf("expected ErrNotConnected on unconfigured manager, got %v", err)
		}

		api := newDefaultMockAPI()
		type sentPost struct {
			ChannelID string
			RootID    string
			Message   string
		}
		var sentPosts []sentPost
		api.createPostFn = func(_ context.Context, p *model.Post) (*model.Post, error) {
			sentPosts = append(sentPosts, sentPost{
				ChannelID: p.ChannelId,
				RootID:    p.RootId,
				Message:   p.Message,
			})
			return &model.Post{
				Id:        "p-live-reply-1",
				UserId:    "u-me",
				ChannelId: p.ChannelId,
				RootId:    p.RootId,
				Message:   p.Message,
				CreateAt:  9000,
				UpdateAt:  9000,
			}, nil
		}

		var mu sync.Mutex
		var events []map[string]any
		conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-live", VerifySSL: true, Source: "env"}
		mgr := NewManager(false, conn, db, ss, func(ev map[string]any) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}, WithClient(api))
		ctx := context.Background()

		// Bootstrap client & engine via SyncNow.
		if syncRes := mgr.SyncNow(ctx); !syncRes.OK {
			t.Fatalf("SyncNow failed: %+v", syncRes)
		}

		// Live reply with "麻烦确认" -> calls CreatePost with RootId="p-live-root" and transitions item to waiting!
		res, err := mgr.ReplyToItem(ctx, "thread:p-live-root", "已更新 PR，麻烦确认")
		if err != nil {
			t.Fatalf("live ReplyToItem failed: %v", err)
		}
		if len(sentPosts) != 1 || sentPosts[0].ChannelID != "ch-1" || sentPosts[0].RootID != "p-live-root" || sentPosts[0].Message != "已更新 PR，麻烦确认" {
			t.Fatalf("unexpected CreatePost payload: %+v", sentPosts)
		}
		if res.PostID != "p-live-reply-1" || res.MatchedAction != "waiting" || res.MatchedToken != "麻烦确认" ||
			res.Item == nil || res.Item.State != "waiting" || res.Item.WaitingSince == nil || *res.Item.WaitingSince != 9000 {
			t.Fatalf("unexpected live ReplyResult: %+v", res)
		}

		// WS echo of the exact same created post is idempotent and returns nil (no duplicate update).
		echoJSON, _ := json.Marshal(map[string]any{
			"id":         "p-live-reply-1",
			"user_id":    "u-me",
			"channel_id": "ch-1",
			"root_id":    "p-live-root",
			"message":    "已更新 PR，麻烦确认",
			"create_at":  9000,
			"update_at":  9000,
		})
		echoItem, err := mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventPosted, 1, map[string]any{
			"post": string(echoJSON),
		}))
		if err != nil || echoItem != nil {
			t.Fatalf("WS echo of direct reply should be idempotent nil, got %+v err=%v", echoItem, err)
		}

		mu.Lock()
		sawReplyRefresh := false
		for _, e := range events {
			if e["type"] == "refresh" && e["reason"] == "reply" && e["unit_key"] == "thread:p-live-root" {
				sawReplyRefresh = true
			}
		}
		mu.Unlock()
		if !sawReplyRefresh {
			t.Fatalf("expected SSE refresh for live ReplyToItem")
		}
	})
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("condition not satisfied within %v", timeout)
}
