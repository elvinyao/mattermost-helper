package sync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/png"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/mattermost/mattermost/server/public/model"

	"mattermost-helper/internal/config"
	"mattermost-helper/internal/mm"
	"mattermost-helper/internal/store"
)

// mmID returns a deterministic valid 26-char lowercase alphanumeric Mattermost ID.
func mmID(seed string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(seed) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	s := b.String()
	if len(s) >= 26 {
		return s[:26]
	}
	return s + strings.Repeat("0", 26-len(s))
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type fakeWSConn struct {
	mu        sync.Mutex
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
func (f *fakeWSConn) sendEvent(ev *model.WebSocketEvent) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed.Load() {
		return false
	}
	select {
	case f.events <- ev:
		return true
	default:
		return false
	}
}
func (f *fakeWSConn) Close() error {
	f.closeOnce.Do(func() {
		f.mu.Lock()
		f.closed.Store(true)
		close(f.events)
		close(f.responses)
		f.mu.Unlock()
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
	getPostsSinceFn     func(context.Context, string, int64) (*model.PostList, error)
	getPostsBeforeFn    func(context.Context, string, string, int, int) (*model.PostList, error)
	getPostsAfterFn     func(context.Context, string, string, int, int) (*model.PostList, error)
	getPostFn           func(context.Context, string) (*model.Post, error)
	createPostFn        func(context.Context, *model.Post) (*model.Post, error)
	getPostThreadFn     func(context.Context, string) (*model.PostList, error)
	getUserThreadsFn    func(context.Context, string, int64) ([]*model.ThreadResponse, error)
	searchPostsFn       func(context.Context, string, string) (*model.PostList, error)
	getFileInfosFn      func(context.Context, string) ([]*model.FileInfo, error)
	getReactionsFn      func(context.Context, string) ([]*model.Reaction, error)
	saveReactionFn      func(context.Context, *model.Reaction) (*model.Reaction, error)
	deleteReactionFn    func(context.Context, *model.Reaction) error
	downloadFileFn      func(context.Context, string, bool) (io.ReadCloser, string, string, int64, error)
	dialWSFn            func(context.Context, string, int64) (mm.WSConn, error)

	getMeCalls          atomic.Int32
	getTeamsCalls       atomic.Int32
	getChannelsCalls    atomic.Int32
	getPostsCalls       atomic.Int32
	getPostsBeforeCalls atomic.Int32
	getPostsAfterCalls  atomic.Int32
	getPostCalls        atomic.Int32
	createPostCalls     atomic.Int32
	getUserCalls        atomic.Int32
	searchCalls         atomic.Int32
	getFileInfosCalls   atomic.Int32
	getReactionsCalls   atomic.Int32
	saveReactionCalls   atomic.Int32
	deleteReactionCalls atomic.Int32
	downloadFileCalls   atomic.Int32
	dialCalls           []wsDialCall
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
	m.getPostsBeforeFn = func(context.Context, string, string, int, int) (*model.PostList, error) { return model.NewPostList(), nil }
	m.getPostsAfterFn = func(context.Context, string, string, int, int) (*model.PostList, error) { return model.NewPostList(), nil }
	m.getFileInfosFn = func(context.Context, string) ([]*model.FileInfo, error) { return nil, nil }
	m.getReactionsFn = func(context.Context, string) ([]*model.Reaction, error) { return nil, nil }
	m.saveReactionFn = func(_ context.Context, rx *model.Reaction) (*model.Reaction, error) {
		if rx == nil {
			return nil, nil
		}
		cp := *rx
		return &cp, nil
	}
	m.deleteReactionFn = func(context.Context, *model.Reaction) error { return nil }
	m.downloadFileFn = func(context.Context, string, bool) (io.ReadCloser, string, string, int64, error) {
		return nil, "", "", 0, &mm.MattermostError{StatusCode: http.StatusNotFound, Message: "not found"}
	}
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
func (m *mockAPI) GetPostsBefore(ctx context.Context, channelID, postID string, page, perPage int) (*model.PostList, error) {
	m.getPostsBeforeCalls.Add(1)
	return m.getPostsBeforeFn(ctx, channelID, postID, page, perPage)
}
func (m *mockAPI) GetPostsAfter(ctx context.Context, channelID, postID string, page, perPage int) (*model.PostList, error) {
	m.getPostsAfterCalls.Add(1)
	return m.getPostsAfterFn(ctx, channelID, postID, page, perPage)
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
func (m *mockAPI) GetFileInfosForPost(ctx context.Context, postID string) ([]*model.FileInfo, error) {
	m.getFileInfosCalls.Add(1)
	return m.getFileInfosFn(ctx, postID)
}
func (m *mockAPI) GetPostReactions(ctx context.Context, postID string) ([]*model.Reaction, error) {
	return m.GetReactions(ctx, postID)
}
func (m *mockAPI) GetReactions(ctx context.Context, postID string) ([]*model.Reaction, error) {
	m.getReactionsCalls.Add(1)
	return m.getReactionsFn(ctx, postID)
}
func (m *mockAPI) SaveReaction(ctx context.Context, reaction *model.Reaction) (*model.Reaction, error) {
	m.saveReactionCalls.Add(1)
	return m.saveReactionFn(ctx, reaction)
}
func (m *mockAPI) DeleteReaction(ctx context.Context, reaction *model.Reaction) error {
	m.deleteReactionCalls.Add(1)
	return m.deleteReactionFn(ctx, reaction)
}
func (m *mockAPI) DownloadFile(ctx context.Context, fileID string, thumbnail bool) (io.ReadCloser, string, string, int64, error) {
	m.downloadFileCalls.Add(1)
	return m.downloadFileFn(ctx, fileID, thumbnail)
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

func TestSyncNow403And404ChannelIsolationVs401AuthError(t *testing.T) {
	conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-live", VerifySSL: true, Source: "env"}

	t.Run("channel_403_and_404_skipped_others_succeed", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		api := newDefaultMockAPI()
		ch403, ch404, chOK := mmID("ch403"), mmID("ch404"), mmID("chok")
		team1, team2 := mmID("team1"), mmID("team2")
		postOK := mmID("postok")
		aliceID := mmID("ualice")

		api.getTeamsFn = func(context.Context) ([]*model.Team, error) {
			return []*model.Team{
				{Id: team1, Name: "engineering"},
				{Id: team2, Name: "restricted"},
			}, nil
		}
		api.searchPostsFn = func(_ context.Context, tid, _ string) (*model.PostList, error) {
			if tid == team2 {
				return nil, &mm.PermissionError{StatusCode: http.StatusForbidden, Message: "search forbidden"}
			}
			return model.NewPostList(), nil
		}
		api.getUserThreadsFn = func(_ context.Context, tid string, _ int64) ([]*model.ThreadResponse, error) {
			if tid == team2 {
				return nil, &mm.PermissionError{StatusCode: http.StatusForbidden, Message: "threads forbidden"}
			}
			return nil, nil
		}
		api.getChannelsFn = func(context.Context) ([]*model.Channel, error) {
			return []*model.Channel{
				{Id: ch403, TeamId: team1, Type: model.ChannelTypePrivate, Name: "secret", DisplayName: "Secret", LastPostAt: 3000},
				{Id: ch404, TeamId: team1, Type: model.ChannelTypeOpen, Name: "deleted", DisplayName: "Deleted", LastPostAt: 3000},
				{Id: chOK, TeamId: team1, Type: model.ChannelTypeOpen, Name: "general", DisplayName: "General", LastPostAt: 3000},
			}, nil
		}
		api.getPostsSinceFn = func(_ context.Context, cid string, _ int64) (*model.PostList, error) {
			switch cid {
			case ch403:
				return nil, &mm.PermissionError{StatusCode: http.StatusForbidden, Message: "channel access denied"}
			case ch404:
				return nil, &mm.MattermostError{StatusCode: http.StatusNotFound, Message: "channel not found"}
			case chOK:
				pl := model.NewPostList()
				pl.AddOrder(postOK)
				pl.AddPost(&model.Post{
					Id:        postOK,
					UserId:    aliceID,
					ChannelId: chOK,
					Message:   "@elvin please review",
					CreateAt:  3000,
					UpdateAt:  3000,
				})
				return pl, nil
			default:
				return model.NewPostList(), nil
			}
		}
		api.getUserFn = func(_ context.Context, uid string) (*model.User, error) {
			return nil, &mm.PermissionError{StatusCode: http.StatusForbidden, Message: "user profile hidden"}
		}

		mgr := NewManager(false, conn, db, ss, nil, WithClient(api))
		res := mgr.SyncNow(context.Background())
		if !res.OK {
			t.Fatalf("expected SyncNow OK despite 403/404 channels, got %+v", res)
		}
		if res.SyncedChannels != 1 {
			t.Fatalf("expected SyncedChannels=1 (excluding 403/404 skipped channels), got %d", res.SyncedChannels)
		}
		if mgr.Status().State == "auth_error" {
			t.Fatalf("403/404 must NEVER trigger global auth_error, got %+v", mgr.Status())
		}
		if it, _ := db.GetItem("thread:" + postOK); it == nil || it.State != "reply" {
			t.Fatalf("expected item from healthy channel %s, got %+v", chOK, it)
		}
		if cOK, _ := db.GetChannel(chOK); cOK == nil || cOK.WatermarkTS != 3000 {
			t.Fatalf("expected healthy channel watermark updated to 3000, got %+v", cOK)
		}
		if c403, _ := db.GetChannel(ch403); c403 != nil && c403.WatermarkTS != 0 {
			t.Fatalf("skipped 403 channel watermark must not advance, got %+v", c403)
		}
		if c404, _ := db.GetChannel(ch404); c404 != nil && c404.WatermarkTS != 0 {
			t.Fatalf("skipped 404 channel watermark must not advance, got %+v", c404)
		}
	})

	t.Run("get_team_channels_fallback_skips_403_team", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		api := newDefaultMockAPI()
		t403, tOK, chOK, postOK := mmID("team403"), mmID("teamok"), mmID("chteamok"), mmID("postteamok")

		api.getTeamsFn = func(context.Context) ([]*model.Team, error) {
			return []*model.Team{{Id: t403, Name: "blocked"}, {Id: tOK, Name: "okteam"}}, nil
		}
		api.getChannelsFn = func(context.Context) ([]*model.Channel, error) {
			return nil, &mm.MattermostError{StatusCode: http.StatusNotFound, Message: "legacy server"}
		}
		api.getTeamChFn = func(_ context.Context, tid string) ([]*model.Channel, error) {
			if tid == t403 {
				return nil, &mm.PermissionError{StatusCode: http.StatusForbidden, Message: "team forbidden"}
			}
			return []*model.Channel{{Id: chOK, TeamId: tid, Type: model.ChannelTypeOpen, Name: "eng", LastPostAt: 4000}}, nil
		}
		api.getPostsSinceFn = func(_ context.Context, cid string, _ int64) (*model.PostList, error) {
			pl := model.NewPostList()
			pl.AddOrder(postOK)
			pl.AddPost(&model.Post{Id: postOK, UserId: mmID("ualice"), ChannelId: cid, Message: "@elvin ping", CreateAt: 4000, UpdateAt: 4000})
			return pl, nil
		}

		mgr := NewManager(false, conn, db, ss, nil, WithClient(api))
		res := mgr.SyncNow(context.Background())
		if !res.OK || res.SyncedChannels != 1 {
			t.Fatalf("expected fallback sync to skip 403 team and sync healthy team, got %+v", res)
		}
		if mgr.Status().State == "auth_error" {
			t.Fatalf("team 403 must not set auth_error")
		}
	})

	t.Run("channel_401_triggers_auth_error_and_stops_sync_loop", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		api := newDefaultMockAPI()
		api.getPostsSinceFn = func(context.Context, string, int64) (*model.PostList, error) {
			return nil, &mm.AuthError{StatusCode: http.StatusUnauthorized, Message: "token expired"}
		}

		mgr := NewManager(false, conn, db, ss, nil, WithClient(api), WithMaintenanceInterval(time.Hour))
		mgr.Start(context.Background())
		defer mgr.Stop()

		waitFor(t, 2*time.Second, func() bool { return mgr.Status().State == "auth_error" })
		if calls := api.getDialCalls(); len(calls) != 0 {
			t.Fatalf("expected 0 WS dials after REST 401 auth_error, got %d", len(calls))
		}
	})
}

func TestWSHandshake403AndTransientBackoffRecovery(t *testing.T) {
	conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-ws", VerifySSL: true, Source: "env"}

	t.Run("ws_handshake_403_stops_without_storm", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		api := newDefaultMockAPI()
		api.dialWSFn = func(context.Context, string, int64) (mm.WSConn, error) {
			return nil, &mm.AuthError{StatusCode: http.StatusForbidden, Message: "WebSocket handshake rejected (403)"}
		}

		mgr := NewManager(false, conn, db, ss, nil, WithClient(api), WithMaintenanceInterval(time.Hour))
		mgr.Start(context.Background())
		defer mgr.Stop()

		waitFor(t, 2*time.Second, func() bool { return mgr.Status().State == "auth_error" })
		time.Sleep(50 * time.Millisecond)
		if calls := api.getDialCalls(); len(calls) != 1 {
			t.Fatalf("expected exact 1 WS dial attempt on 403 handshake, got %d", len(calls))
		}
	})

	t.Run("ws_handshake_502_503_tcp_refused_backs_off_and_recovers", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		api := newDefaultMockAPI()

		var sleepMu sync.Mutex
		var backoffSleeps []time.Duration
		var attempt atomic.Int32
		api.dialWSFn = func(ctx context.Context, _ string, _ int64) (mm.WSConn, error) {
			switch attempt.Add(1) {
			case 1:
				return nil, &mm.MattermostError{StatusCode: http.StatusBadGateway, Message: "502 Bad Gateway"}
			case 2:
				return nil, &mm.MattermostError{StatusCode: http.StatusServiceUnavailable, Message: "503 Service Unavailable"}
			case 3:
				return nil, &mm.MattermostError{Message: "dial tcp: connection refused"}
			default:
				ws := newFakeWSConn()
				ws.events <- makeWSEvent(model.WebsocketEventHello, 0, map[string]any{"connection_id": "conn-recovered"})
				go func() {
					<-ctx.Done()
					_ = ws.Close()
				}()
				return ws, nil
			}
		}

		mgr := NewManager(
			false, conn, db, ss, nil,
			WithClient(api),
			WithMaintenanceInterval(time.Hour),
			WithSleepFunc(func(ctx context.Context, d time.Duration) error {
				if d >= time.Hour {
					<-ctx.Done()
					return ctx.Err()
				}
				sleepMu.Lock()
				backoffSleeps = append(backoffSleeps, d)
				sleepMu.Unlock()
				return ctx.Err()
			}),
		)
		mgr.Start(context.Background())
		defer mgr.Stop()

		waitFor(t, 3*time.Second, func() bool { return mgr.Status().State == "connected" })

		sleepMu.Lock()
		gotSleeps := append([]time.Duration(nil), backoffSleeps...)
		sleepMu.Unlock()
		want := []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second}
		if len(gotSleeps) != len(want) {
			t.Fatalf("expected exponential backoff sleeps %v, got %v", want, gotSleeps)
		}
		for i := range want {
			if gotSleeps[i] != want[i] {
				t.Fatalf("backoff[%d]: want %v, got %v", i, want[i], gotSleeps[i])
			}
		}
	})

	t.Run("ws_fail_response_invalid_or_expired_session", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  *model.AppError
		}{
			{
				name: "by_error_id",
				err:  &model.AppError{Id: "api.context.invalid_or_expired_session", Message: "Session expired", StatusCode: 0},
			},
			{
				name: "by_error_message",
				err:  &model.AppError{Id: "generic.error", Message: "invalid_or_expired_session", StatusCode: 0},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				db, ss := setupSyncEnv(t)
				api := newDefaultMockAPI()
				api.dialWSFn = func(context.Context, string, int64) (mm.WSConn, error) {
					ws := newFakeWSConn()
					ws.responses <- &model.WebSocketResponse{
						Status:   model.StatusFail,
						SeqReply: 1,
						Error:    tc.err,
					}
					return ws, nil
				}

				mgr := NewManager(false, conn, db, ss, nil, WithClient(api), WithMaintenanceInterval(time.Hour))
				mgr.Start(context.Background())
				defer mgr.Stop()

				waitFor(t, 2*time.Second, func() bool { return mgr.Status().State == "auth_error" })
				time.Sleep(50 * time.Millisecond)
				if calls := api.getDialCalls(); len(calls) != 1 {
					t.Fatalf("expected 1 dial on invalid_or_expired_session, got %d", len(calls))
				}
			})
		}
	})
}

func TestWSPingTimeoutClosesSocketReconnectsAndRunsCatchUp(t *testing.T) {
	db, ss := setupSyncEnv(t)
	api := newDefaultMockAPI()

	var ws1 *fakeWSConn
	var dialNum atomic.Int32
	reconnected := make(chan struct{})

	api.dialWSFn = func(ctx context.Context, connID string, seq int64) (mm.WSConn, error) {
		ws := newFakeWSConn()
		if dialNum.Add(1) == 1 {
			ws1 = ws
			ws.events <- makeWSEvent(model.WebsocketEventHello, 0, map[string]any{"connection_id": "conn-ping-same"})
			go func() {
				time.Sleep(30 * time.Millisecond)
				ws.pings <- true
			}()
			return ws, nil
		}
		// Even when server resumes with the SAME connection_id, ping timeout must trigger catch-up!
		ws.events <- makeWSEvent(model.WebsocketEventHello, 0, map[string]any{"connection_id": "conn-ping-same"})
		close(reconnected)
		go func() {
			<-ctx.Done()
			_ = ws.Close()
		}()
		return ws, nil
	}

	conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-ping", VerifySSL: true, Source: "env"}
	mgr := NewManager(
		false, conn, db, ss, nil,
		WithClient(api),
		WithMaintenanceInterval(time.Hour),
		WithSleepFunc(func(ctx context.Context, d time.Duration) error {
			if d >= time.Hour {
				<-ctx.Done()
				return ctx.Err()
			}
			return ctx.Err()
		}),
	)
	mgr.Start(context.Background())
	defer mgr.Stop()

	select {
	case <-reconnected:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for reconnect after ping timeout")
	}

	// Initial SyncNow (1) + post-ping-timeout catch-up SyncNow (2).
	waitFor(t, 2*time.Second, func() bool { return api.getTeamsCalls.Load() >= 2 && mgr.Status().State == "connected" })

	if ws1 == nil || !ws1.closed.Load() {
		t.Fatalf("expected original WS socket to be closed on PingTimeoutChannel")
	}
	calls := api.getDialCalls()
	if len(calls) < 2 || calls[1].connID != "conn-ping-same" || calls[1].seq != 1 {
		t.Fatalf("expected reliable reconnect params after ping timeout, got %+v", calls)
	}
}

func TestWSAbruptDisconnectListenErrorAndAuthListenError(t *testing.T) {
	conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-ws", VerifySSL: true, Source: "env"}

	t.Run("listen_error_transient_reconnects_and_catches_up_on_conn_change_and_seq_jump", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		api := newDefaultMockAPI()
		var dialNum atomic.Int32
		var ws2 *fakeWSConn
		ws2Ready := make(chan struct{})

		api.dialWSFn = func(ctx context.Context, connID string, seq int64) (mm.WSConn, error) {
			ws := newFakeWSConn()
			if dialNum.Add(1) == 1 {
				ws.events <- makeWSEvent(model.WebsocketEventHello, 0, map[string]any{"connection_id": "conn-drop-1"})
				ws.events <- makeWSEvent(model.WebsocketEventTyping, 1, map[string]any{})
				ws.listenErr = errors.New("unexpected EOF")
				go func() {
					time.Sleep(30 * time.Millisecond)
					_ = ws.Close()
				}()
				return ws, nil
			}
			ws2 = ws
			ws.events <- makeWSEvent(model.WebsocketEventHello, 0, map[string]any{"connection_id": "conn-drop-2"})
			close(ws2Ready)
			go func() {
				<-ctx.Done()
				_ = ws.Close()
			}()
			return ws, nil
		}

		mgr := NewManager(
			false, conn, db, ss, nil,
			WithClient(api),
			WithMaintenanceInterval(time.Hour),
			WithSleepFunc(func(ctx context.Context, d time.Duration) error {
				if d >= time.Hour {
					<-ctx.Done()
					return ctx.Err()
				}
				return ctx.Err()
			}),
		)
		mgr.Start(context.Background())
		defer mgr.Stop()

		select {
		case <-ws2Ready:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for reconnect after ListenError")
		}
		// Sync 1 (initial) + Sync 2 (conn-drop-1 -> conn-drop-2 change).
		waitFor(t, 2*time.Second, func() bool { return api.getTeamsCalls.Load() >= 2 })

		// Send a sequence jump (expected 1, send 5) on ws2 -> triggers Sync 3!
		ws2.events <- makeWSEvent(model.WebsocketEventTyping, 5, map[string]any{})
		waitFor(t, 2*time.Second, func() bool { return api.getTeamsCalls.Load() >= 3 })

		calls := api.getDialCalls()
		if len(calls) < 2 || calls[1].connID != "conn-drop-1" || calls[1].seq != 2 {
			t.Fatalf("expected reliable reconnect with conn-drop-1 seq=2, got %+v", calls)
		}
	})

	t.Run("listen_error_auth_stops_loop", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		api := newDefaultMockAPI()
		api.dialWSFn = func(context.Context, string, int64) (mm.WSConn, error) {
			ws := newFakeWSConn()
			ws.listenErr = &mm.AuthError{StatusCode: http.StatusUnauthorized, Message: "session revoked"}
			_ = ws.Close()
			return ws, nil
		}

		mgr := NewManager(false, conn, db, ss, nil, WithClient(api), WithMaintenanceInterval(time.Hour))
		mgr.Start(context.Background())
		defer mgr.Stop()

		waitFor(t, 2*time.Second, func() bool { return mgr.Status().State == "auth_error" })
		time.Sleep(50 * time.Millisecond)
		if calls := api.getDialCalls(); len(calls) != 1 {
			t.Fatalf("expected 1 dial on AuthError ListenError, got %d", len(calls))
		}
	})
}

func TestWSMalformedPayloadsAndPerEventErrorsKeepLoopAlive(t *testing.T) {
	db, ss := setupSyncEnv(t)
	api := newDefaultMockAPI()

	ch403 := mmID("chws403")
	chGood := mmID("chwsgood")
	p403 := mmID("pws403")
	p404 := mmID("pws404")
	pFallback := mmID("pwsfallback")
	pFinal := mmID("pwsfinal")
	u500 := mmID("uws500")
	uAlice := mmID("ualice")

	api.getPostFn = func(_ context.Context, pid string) (*model.Post, error) {
		if pid == p403 {
			return nil, &mm.PermissionError{StatusCode: http.StatusForbidden, Message: "post forbidden"}
		}
		if pid == p404 {
			return nil, &mm.MattermostError{StatusCode: http.StatusNotFound, Message: "post deleted"}
		}
		return nil, nil
	}
	api.getChannelFn = func(_ context.Context, cid string) (*model.Channel, error) {
		if cid == ch403 {
			return nil, &mm.PermissionError{StatusCode: http.StatusForbidden, Message: "channel forbidden"}
		}
		return &model.Channel{Id: cid, TeamId: "t-eng", Type: model.ChannelTypeOpen, Name: "backend", DisplayName: "Backend"}, nil
	}
	api.getUserFn = func(_ context.Context, uid string) (*model.User, error) {
		if uid == u500 {
			return nil, &mm.MattermostError{StatusCode: http.StatusInternalServerError, Message: "user lookup failed"}
		}
		return &model.User{Id: uid, Username: "alice", FirstName: "Alice", LastName: "Chen"}, nil
	}

	ws := newFakeWSConn()
	api.dialWSFn = func(ctx context.Context, _ string, _ int64) (mm.WSConn, error) {
		go func() {
			<-ctx.Done()
			_ = ws.Close()
		}()
		return ws, nil
	}

	conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-ws", VerifySSL: true, Source: "env"}
	mgr := NewManager(false, conn, db, ss, nil, WithClient(api), WithMaintenanceInterval(time.Hour))
	mgr.Start(context.Background())
	defer mgr.Stop()

	ws.events <- makeWSEvent(model.WebsocketEventHello, 0, map[string]any{"connection_id": "conn-malformed"})
	waitFor(t, 2*time.Second, func() bool { return mgr.Status().State == "connected" })

	// 1. nil event
	ws.events <- nil
	// 2. posted with nil data
	ws.events <- makeWSEvent(model.WebsocketEventPosted, 1, nil)
	// 3. posted with malformed post JSON + malformed mentions JSON
	ws.events <- makeWSEvent(model.WebsocketEventPosted, 2, map[string]any{"post": "{bad json", "mentions": "[bad"})
	// 4. posted with empty post ID
	ws.events <- makeWSEvent(model.WebsocketEventPosted, 3, map[string]any{"post": "{}"})
	// 5. posted with missing channel_id and invalid mentions type
	missingChJSON, _ := json.Marshal(map[string]any{"id": mmID("pmissingch"), "user_id": uAlice, "message": "hello", "create_at": 1000})
	ws.events <- makeWSEvent(model.WebsocketEventPosted, 4, map[string]any{"post": string(missingChJSON), "mentions": 12345})
	// 6. reaction_added with malformed JSON and missing keys
	ws.events <- makeWSEvent(model.WebsocketEventReactionAdded, 5, map[string]any{"reaction": "{bad"})
	ws.events <- makeWSEvent(model.WebsocketEventReactionAdded, 6, map[string]any{"reaction": `{"user_id":"u-me"}`})
	// 7. reaction_added where GetPost returns 403 and 404 -> skipped cleanly!
	r403, _ := json.Marshal(map[string]any{"user_id": "u-me", "post_id": p403, "emoji_name": "pushpin"})
	ws.events <- makeWSEvent(model.WebsocketEventReactionAdded, 7, map[string]any{"reaction": string(r403)})
	r404, _ := json.Marshal(map[string]any{"user_id": "u-me", "post_id": p404, "emoji_name": "pushpin"})
	ws.events <- makeWSEvent(model.WebsocketEventReactionAdded, 8, map[string]any{"reaction": string(r404)})
	// 8. posted where GetChannel returns 403 and GetUser returns 500 -> fallback succeeds, loop stays alive!
	fbPostJSON, _ := json.Marshal(map[string]any{
		"id": pFallback, "user_id": u500, "channel_id": ch403,
		"message": "@elvin fallback mention", "create_at": 6000, "update_at": 6000,
	})
	ws.events <- makeWSEvent(model.WebsocketEventPosted, 9, map[string]any{
		"post":                 string(fbPostJSON),
		"channel_type":         "O",
		"channel_display_name": "Private Ops",
		"sender_name":          "@opsbot",
	})
	// 9. Healthy posted event AFTER all faults -> proves WS loop is still alive on same connection!
	finalPostJSON, _ := json.Marshal(map[string]any{
		"id": pFinal, "user_id": uAlice, "channel_id": chGood,
		"message": "@elvin loop still alive", "create_at": 7000, "update_at": 7000,
	})
	ws.events <- makeWSEvent(model.WebsocketEventPosted, 10, map[string]any{"post": string(finalPostJSON)})

	waitFor(t, 3*time.Second, func() bool {
		it, _ := db.GetItem("thread:" + pFinal)
		return it != nil && it.State == "reply"
	})

	if itFb, _ := db.GetItem("thread:" + pFallback); itFb == nil || itFb.State != "reply" {
		t.Fatalf("expected fallback item created despite GetChannel 403 / GetUser 500, got %+v", itFb)
	}
	if st := mgr.Status(); st.State != "connected" {
		t.Fatalf("expected WS status to remain connected, got %+v", st)
	}
	if calls := api.getDialCalls(); len(calls) != 1 {
		t.Fatalf("expected WS loop to stay on single connection without reconnecting, got %d dials", len(calls))
	}
}

func TestReloadAndStopDuringDialBackoffAndListen(t *testing.T) {
	conn1 := config.ResolvedConnection{MMURL: "https://mm1.example.com", MMToken: "pat-1", VerifySSL: true, Source: "settings"}
	conn2 := config.ResolvedConnection{MMURL: "https://mm2.example.com", MMToken: "pat-2", VerifySSL: true, Source: "settings"}

	t.Run("during_blocked_dial", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		dialEntered := make(chan struct{})
		var which atomic.Int32

		factory := func(c config.ResolvedConnection) (mm.API, error) {
			api := newDefaultMockAPI()
			n := which.Add(1)
			api.dialWSFn = func(ctx context.Context, _ string, _ int64) (mm.WSConn, error) {
				if n == 1 {
					select {
					case <-dialEntered:
					default:
						close(dialEntered)
					}
					<-ctx.Done()
					return nil, ctx.Err()
				}
				ws := newFakeWSConn()
				ws.events <- makeWSEvent(model.WebsocketEventHello, 0, map[string]any{"connection_id": "conn-after-reload"})
				go func() {
					<-ctx.Done()
					_ = ws.Close()
				}()
				return ws, nil
			}
			return api, nil
		}

		mgr := NewManager(false, conn1, db, ss, nil, WithClientFactory(factory), WithMaintenanceInterval(time.Hour))
		mgr.Start(context.Background())

		<-dialEntered
		mgr.Reload(conn2)
		waitFor(t, 2*time.Second, func() bool { return mgr.Status().State == "connected" })
		mgr.Stop()
	})

	t.Run("during_backoff_sleep", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		sleeping := make(chan struct{})
		var which atomic.Int32

		factory := func(c config.ResolvedConnection) (mm.API, error) {
			api := newDefaultMockAPI()
			n := which.Add(1)
			api.dialWSFn = func(ctx context.Context, _ string, _ int64) (mm.WSConn, error) {
				if n == 1 {
					return nil, &mm.MattermostError{StatusCode: http.StatusServiceUnavailable, Message: "503"}
				}
				ws := newFakeWSConn()
				ws.events <- makeWSEvent(model.WebsocketEventHello, 0, map[string]any{"connection_id": "conn-ok"})
				go func() {
					<-ctx.Done()
					_ = ws.Close()
				}()
				return ws, nil
			}
			return api, nil
		}

		mgr := NewManager(
			false, conn1, db, ss, nil,
			WithClientFactory(factory),
			WithMaintenanceInterval(time.Hour),
			WithSleepFunc(func(ctx context.Context, d time.Duration) error {
				if d < time.Hour {
					select {
					case <-sleeping:
					default:
						close(sleeping)
					}
				}
				return defaultSleep(ctx, d)
			}),
		)
		mgr.Start(context.Background())

		<-sleeping
		start := time.Now()
		mgr.Reload(conn2)
		if time.Since(start) > 500*time.Millisecond {
			t.Fatalf("Reload blocked waiting for backoff sleep: %v", time.Since(start))
		}
		waitFor(t, 2*time.Second, func() bool { return mgr.Status().State == "connected" })
		mgr.Stop()
	})

	t.Run("during_active_listen_and_real_stalled_handshake_zero_goroutine_leak", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		baseGoroutines := runtime.NumGoroutine()

		// Real TCP listener that accepts and stalls the HTTP WS upgrade.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		accepted := make(chan struct{}, 4)
		doneAccept := make(chan struct{})
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				select {
				case accepted <- struct{}{}:
				default:
				}
				go func(nc net.Conn) {
					defer nc.Close()
					<-doneAccept
				}(c)
			}
		}()
		defer close(doneAccept)

		// Serve REST bootstrap OK on a real httptest.Server, while WS dials stalled TCP port.
		meID := mmID("ume")
		restSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v4/users/me":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": meID, "username": "elvin"})
			case "/api/v4/users/me/teams":
				_ = json.NewEncoder(w).Encode([]map[string]any{{"id": mmID("t1"), "name": "eng"}})
			case "/api/v4/users/me/channels":
				_ = json.NewEncoder(w).Encode([]map[string]any{})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"order": []string{}, "posts": map[string]any{}})
			}
		}))
		defer restSrv.Close()

		realClient, err := mm.NewClient("http://"+ln.Addr().String(), "pat-stall", true, mm.WithTimeout(10*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		defer realClient.Close()

		restClient, err := mm.NewClient(restSrv.URL, "pat-rest", true, mm.WithHTTPClient(restSrv.Client()))
		if err != nil {
			t.Fatal(err)
		}
		defer restClient.Close()

		// Hybrid API: REST hits restSrv, DialWebSocket hits real stalled TCP listener!
		hybrid := newDefaultMockAPI()
		hybrid.getMeFn = restClient.GetMe
		hybrid.getTeamsFn = restClient.GetTeams
		hybrid.getChannelsFn = restClient.GetChannels
		hybrid.searchPostsFn = restClient.SearchPosts
		hybrid.getUserThreadsFn = restClient.GetUserThreads
		hybrid.dialWSFn = realClient.DialWebSocket

		mgr := NewManager(false, conn1, db, ss, nil, WithClient(hybrid), WithMaintenanceInterval(time.Hour))
		mgr.Start(context.Background())

		select {
		case <-accepted:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for stalled WS TCP connect")
		}

		stopStart := time.Now()
		mgr.Stop()
		if elapsed := time.Since(stopStart); elapsed > 2*time.Second {
			t.Fatalf("Stop() hung while WS handshake stalled: elapsed=%v", elapsed)
		}

		// Verify goroutines settle back near baseline (allow tiny runtime/httptest slack).
		waitFor(t, 2*time.Second, func() bool {
			return runtime.NumGoroutine() <= baseGoroutines+6
		})
	})

	t.Run("during_active_event_stream", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		baseGoroutines := runtime.NumGoroutine()

		streamReady := make(chan struct{})
		var which atomic.Int32
		factory := func(c config.ResolvedConnection) (mm.API, error) {
			api := newDefaultMockAPI()
			n := which.Add(1)
			api.dialWSFn = func(ctx context.Context, _ string, _ int64) (mm.WSConn, error) {
				ws := newFakeWSConn()
				ws.events <- makeWSEvent(model.WebsocketEventHello, 0, map[string]any{"connection_id": fmt.Sprintf("conn-stream-%d", n)})
				go func() {
					defer ws.Close()
					if n == 1 {
						select {
						case <-streamReady:
						default:
							close(streamReady)
						}
					}
					for seq := int64(1); ; seq++ {
						if ctx.Err() != nil || ws.closed.Load() {
							return
						}
						ws.sendEvent(makeWSEvent(model.WebsocketEventTyping, seq, map[string]any{}))
						select {
						case <-ctx.Done():
							return
						case <-time.After(2 * time.Millisecond):
						}
					}
				}()
				return ws, nil
			}
			return api, nil
		}

		mgr := NewManager(false, conn1, db, ss, nil, WithClientFactory(factory), WithMaintenanceInterval(time.Hour))
		mgr.Start(context.Background())

		<-streamReady
		waitFor(t, 2*time.Second, func() bool { return mgr.Status().State == "connected" })
		mgr.Reload(conn2)
		waitFor(t, 2*time.Second, func() bool { return mgr.Status().State == "connected" && which.Load() >= 2 })
		mgr.Stop()

		waitFor(t, 2*time.Second, func() bool {
			return runtime.NumGoroutine() <= baseGoroutines+6
		})
	})
}

func TestLoadFullThread(t *testing.T) {
	t.Run("not_found", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		mgr := NewManager(false, config.ResolvedConnection{}, db, ss, nil)
		if _, err := mgr.LoadFullThread(context.Background(), "thread:missing"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound, got %v", err)
		}
	})

	t.Run("demo_mode", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		api := newDefaultMockAPI()
		mgr := NewManager(true, config.ResolvedConnection{}, db, ss, nil, WithClient(api), WithMaintenanceInterval(time.Hour))
		mgr.Start(context.Background())
		defer mgr.Stop()

		msgs, err := mgr.LoadFullThread(context.Background(), "thread:demo-p-201")
		if err != nil {
			t.Fatalf("demo LoadFullThread: %v", err)
		}
		if len(msgs) == 0 {
			t.Fatalf("expected seeded demo messages")
		}
		if api.getMeCalls.Load() != 0 {
			t.Fatalf("demo LoadFullThread must not hit network")
		}
	})

	t.Run("not_connected", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		rootID := mmID("prootnc")
		_, _ = db.UpsertItem(store.Item{
			UnitKey:        "thread:" + rootID,
			State:          "reply",
			TriggerKind:    "mention",
			ChannelID:      mmID("ch1"),
			RootID:         rootID,
			LatestPostID:   rootID,
			TriggerAt:      1000,
			LastActivityAt: 1000,
		})
		mgr := NewManager(false, config.ResolvedConnection{Source: "none"}, db, ss, nil)
		if _, err := mgr.LoadFullThread(context.Background(), "thread:"+rootID); !errors.Is(err, ErrNotConnected) {
			t.Fatalf("expected ErrNotConnected, got %v", err)
		}
	})

	t.Run("live_success_filter_cap_200_idempotent_and_sse", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		api := newDefaultMockAPI()
		rootID := mmID("proot200")
		chID := mmID("chthread")
		aliceID := mmID("ualice")
		unitKey := "thread:" + rootID

		_, _ = db.UpsertItem(store.Item{
			UnitKey:        unitKey,
			State:          "reply",
			TriggerKind:    "mention",
			ChannelID:      chID,
			RootID:         rootID,
			LatestPostID:   mmID("platest"),
			TriggerAt:      1000,
			LastActivityAt: 1000,
		})

		var seenThreadTarget string
		api.getPostThreadFn = func(_ context.Context, postID string) (*model.PostList, error) {
			seenThreadTarget = postID
			pl := model.NewPostList()
			// Add 210 valid posts (out of order) + 2 system posts + 2 deleted posts.
			for i := 210; i >= 1; i-- {
				pid := mmID(fmt.Sprintf("p%04d", i))
				uid := aliceID
				if i%2 == 0 {
					uid = "u-me"
				}
				pl.AddPost(&model.Post{
					Id:        pid,
					UserId:    uid,
					ChannelId: chID,
					RootId:    rootID,
					Message:   fmt.Sprintf("msg-%03d", i),
					CreateAt:  int64(i * 100),
				})
			}
			pl.AddPost(&model.Post{
				Id: mmID("psys1"), UserId: aliceID, ChannelId: chID, Type: "system_join_channel",
				Message: "joined", CreateAt: 99999,
			})
			pl.AddPost(&model.Post{
				Id: mmID("pdel1"), UserId: aliceID, ChannelId: chID, DeleteAt: 50000,
				Message: "deleted", CreateAt: 99998,
			})
			return pl, nil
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

		if res := mgr.SyncNow(ctx); !res.OK {
			t.Fatalf("SyncNow bootstrap failed: %+v", res)
		}

		msgs, err := mgr.LoadFullThread(ctx, unitKey)
		if err != nil {
			t.Fatalf("LoadFullThread: %v", err)
		}
		if seenThreadTarget != rootID {
			t.Fatalf("expected GetPostThread(%s), got %s", rootID, seenThreadTarget)
		}
		if len(msgs) != 200 {
			t.Fatalf("expected capped 200 messages, got %d", len(msgs))
		}
		// Must keep the LATEST 200 (msg-011 .. msg-210), oldest-first, skipping system & deleted!
		if msgs[0].Text != "msg-011" || msgs[199].Text != "msg-210" {
			t.Fatalf("expected latest 200 oldest-first [msg-011..msg-210], got [%s..%s]", msgs[0].Text, msgs[199].Text)
		}
		if msgs[0].IsMe || msgs[0].SenderName != "Alice Chen" {
			t.Fatalf("unexpected non-me message: %+v", msgs[0])
		}
		if !msgs[1].IsMe || msgs[1].SenderName != "Elvin Yao" {
			t.Fatalf("unexpected me message: %+v", msgs[1])
		}

		// Calling LoadFullThread again is idempotent.
		msgs2, err := mgr.LoadFullThread(ctx, unitKey)
		if err != nil || len(msgs2) != 200 {
			t.Fatalf("second LoadFullThread failed: len=%d err=%v", len(msgs2), err)
		}

		// Fallback to LatestPostID when RootID is empty.
		latestOnlyID := mmID("platestonly")
		latestKey := "thread:" + latestOnlyID
		_, _ = db.UpsertItem(store.Item{
			UnitKey: latestKey, State: "reply", TriggerKind: "mention", ChannelID: chID,
			RootID: "", LatestPostID: latestOnlyID, TriggerAt: 1000, LastActivityAt: 1000,
		})
		seenThreadTarget = ""
		if _, err := mgr.LoadFullThread(ctx, latestKey); err != nil {
			t.Fatalf("LoadFullThread(fallback LatestPostID): %v", err)
		}
		if seenThreadTarget != latestOnlyID {
			t.Fatalf("expected fallback target %s, got %s", latestOnlyID, seenThreadTarget)
		}

		// Empty RootID and empty LatestPostID -> returns stored messages without hitting GetPostThread.
		emptyKey := "dm:" + mmID("chemp")
		_, _ = db.UpsertItem(store.Item{
			UnitKey: emptyKey, State: "reply", TriggerKind: "dm", ChannelID: mmID("chemp"),
			RootID: "", LatestPostID: "", TriggerAt: 1000, LastActivityAt: 1000,
		})
		_ = db.AddMessage(store.Message{PostID: mmID("pstored1"), UnitKey: emptyKey, SenderName: "Alice", Text: "stored", CreateAt: 1000})
		seenThreadTarget = ""
		storedMsgs, err := mgr.LoadFullThread(ctx, emptyKey)
		if err != nil || len(storedMsgs) != 1 || seenThreadTarget != "" {
			t.Fatalf("empty targetPostID should return stored messages with 0 API calls: msgs=%+v target=%q err=%v", storedMsgs, seenThreadTarget, err)
		}

		mu.Lock()
		sawLoadThread := false
		for _, e := range events {
			if e["type"] == "refresh" && e["reason"] == "load_thread" && e["unit_key"] == unitKey {
				sawLoadThread = true
			}
		}
		mu.Unlock()
		if !sawLoadThread {
			t.Fatalf("expected SSE refresh with reason=load_thread")
		}
	})

	t.Run("live_403_and_404_non_fatal_isolation", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		api := newDefaultMockAPI()
		rootID := mmID("proot403")
		unitKey := "thread:" + rootID
		_, _ = db.UpsertItem(store.Item{
			UnitKey: unitKey, State: "reply", TriggerKind: "mention", ChannelID: mmID("ch1"),
			RootID: rootID, LatestPostID: rootID, TriggerAt: 1000, LastActivityAt: 1000,
		})

		api.dialWSFn = func(ctx context.Context, _ string, _ int64) (mm.WSConn, error) {
			ws := newFakeWSConn()
			ws.events <- makeWSEvent(model.WebsocketEventHello, 0, map[string]any{"connection_id": "conn-lt"})
			go func() {
				<-ctx.Done()
				_ = ws.Close()
			}()
			return ws, nil
		}

		conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-live", VerifySSL: true, Source: "env"}
		mgr := NewManager(false, conn, db, ss, nil, WithClient(api), WithMaintenanceInterval(time.Hour))
		mgr.Start(context.Background())
		defer mgr.Stop()

		waitFor(t, 2*time.Second, func() bool { return mgr.Status().State == "connected" })

		// 403 -> returns *mm.PermissionError, global state remains connected!
		api.getPostThreadFn = func(context.Context, string) (*model.PostList, error) {
			return nil, &mm.PermissionError{StatusCode: http.StatusForbidden, Message: "forbidden thread"}
		}
		_, err := mgr.LoadFullThread(context.Background(), unitKey)
		var permErr *mm.PermissionError
		if !errors.As(err, &permErr) {
			t.Fatalf("expected *mm.PermissionError, got %T: %v", err, err)
		}
		if st := mgr.Status(); st.State != "connected" {
			t.Fatalf("LoadFullThread 403 must NOT alter global status, got %+v", st)
		}

		// 404 -> returns *mm.MattermostError(404), global state remains connected!
		api.getPostThreadFn = func(context.Context, string) (*model.PostList, error) {
			return nil, &mm.MattermostError{StatusCode: http.StatusNotFound, Message: "deleted thread"}
		}
		_, err = mgr.LoadFullThread(context.Background(), unitKey)
		var mmErr *mm.MattermostError
		if !errors.As(err, &mmErr) || mmErr.StatusCode != http.StatusNotFound {
			t.Fatalf("expected *mm.MattermostError(404), got %T: %v", err, err)
		}
		if st := mgr.Status(); st.State != "connected" {
			t.Fatalf("LoadFullThread 404 must NOT alter global status, got %+v", st)
		}
	})
}

func TestSyncManagerSecretRedactionInLogsAndStatus(t *testing.T) {
	var logBuf syncBuffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(origOut) })

	db, ss := setupSyncEnv(t)
	api := newDefaultMockAPI()
	ch403 := mmID("chleak")
	api.getChannelsFn = func(context.Context) ([]*model.Channel, error) {
		return []*model.Channel{{Id: ch403, TeamId: "t-eng", Type: model.ChannelTypeOpen, Name: "ops", LastPostAt: 2000}}, nil
	}
	api.getPostsSinceFn = func(context.Context, string, int64) (*model.PostList, error) {
		return nil, &mm.PermissionError{
			StatusCode: http.StatusForbidden,
			Message:    "Bearer pat-leak-123 https://u:pass-leak@mm.local/api?token=tok-leak-456",
		}
	}

	conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-leak-123", VerifySSL: true, Source: "env"}
	mgr := NewManager(false, conn, db, ss, nil, WithClient(api))
	_ = mgr.SyncNow(context.Background())

	// Also force a status error containing raw secrets.
	api.getMeFn = func(context.Context) (*model.User, error) {
		return nil, &mm.AuthError{
			StatusCode: http.StatusUnauthorized,
			Message:    `failed Authorization: Bearer pat-leak-123 {"token":"json-leak-789"}`,
		}
	}
	mgr2 := NewManager(false, conn, db, ss, nil, WithClient(api))
	res := mgr2.SyncNow(context.Background())
	st := mgr2.Status()

	combined := logBuf.String() + "\n" + res.Error
	if st.Error != nil {
		combined += "\n" + *st.Error
	}
	for _, secret := range []string{"pat-leak-123", "pass-leak", "tok-leak-456", "json-leak-789"} {
		if strings.Contains(combined, secret) {
			t.Fatalf("secret %q leaked into logs/status:\n%s", secret, combined)
		}
	}
}

func TestRealClientAndSyncManagerEndToEndHardening(t *testing.T) {
	meID := mmID("ume")
	aliceID := mmID("ualice")
	teamID := mmID("teng")
	ch403 := mmID("chpriv403")
	chOK := mmID("chpublicok")
	postMention := mmID("pmention1")
	postReply := mmID("preply2")
	post403 := mmID("pthread403")

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	wsReady := make(chan *websocket.Conn, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v4/websocket" {
			c, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			var req map[string]any
			_ = c.ReadJSON(&req)
			_ = c.WriteJSON(map[string]any{"status": "OK", "seq_reply": 1})
			_ = c.WriteJSON(map[string]any{
				"event": "hello",
				"seq":   0,
				"data":  map[string]any{"connection_id": "conn-real-1"},
			})
			select {
			case wsReady <- c:
			default:
			}
			for {
				if _, _, err := c.ReadMessage(); err != nil {
					return
				}
			}
		}

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v4/users/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": meID, "username": "elvin", "first_name": "Elvin", "last_name": "Yao"})
		case "/api/v4/users/me/teams":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": teamID, "name": "engineering"}})
		case "/api/v4/users/me/channels":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": ch403, "team_id": teamID, "type": "P", "name": "secret", "display_name": "Secret", "last_post_at": 2000},
				{"id": chOK, "team_id": teamID, "type": "O", "name": "backend", "display_name": "Backend", "last_post_at": 2000},
			})
		case "/api/v4/channels/" + ch403 + "/posts":
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "not a member", "status_code": 403})
		case "/api/v4/channels/" + chOK + "/posts":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"order": []string{postMention},
				"posts": map[string]any{
					postMention: map[string]any{
						"id": postMention, "user_id": aliceID, "channel_id": chOK,
						"message": "@elvin please check real integration", "create_at": 2000, "update_at": 2000,
					},
				},
			})
		case "/api/v4/users/" + aliceID:
			_ = json.NewEncoder(w).Encode(map[string]any{"id": aliceID, "username": "alice", "first_name": "Alice", "last_name": "Lin"})
		case "/api/v4/posts/" + postMention + "/thread":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"order": []string{postReply, postMention},
				"posts": map[string]any{
					postMention: map[string]any{"id": postMention, "user_id": aliceID, "channel_id": chOK, "message": "@elvin root msg", "create_at": 2000},
					postReply:   map[string]any{"id": postReply, "user_id": meID, "channel_id": chOK, "root_id": postMention, "message": "looking now", "create_at": 2500},
				},
			})
		case "/api/v4/posts/" + post403 + "/thread":
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "thread restricted", "status_code": 403})
		case "/api/v4/users/me/teams/" + teamID + "/threads":
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "crt disabled", "status_code": 404})
		case "/api/v4/teams/" + teamID + "/posts/search":
			_ = json.NewEncoder(w).Encode(map[string]any{"order": []string{}, "posts": map[string]any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "not found", "status_code": 404})
		}
	}))
	defer srv.Close()

	db, ss := setupSyncEnv(t)
	conn := config.ResolvedConnection{MMURL: srv.URL, MMToken: "pat-e2e", VerifySSL: true, Source: "env"}
	mgr := NewManager(false, conn, db, ss, nil, WithClientFactory(func(c config.ResolvedConnection) (mm.API, error) {
		return mm.NewClient(c.MMURL, c.MMToken, c.VerifySSL, mm.WithHTTPClient(srv.Client()))
	}), WithMaintenanceInterval(time.Hour))

	mgr.Start(context.Background())
	defer mgr.Stop()

	waitFor(t, 3*time.Second, func() bool { return mgr.Status().State == "connected" })

	// Healthy channel post was synced despite sibling 403 channel!
	it, _ := db.GetItem("thread:" + postMention)
	if it == nil || it.State != "reply" {
		t.Fatalf("expected item from healthy channel, got %+v", it)
	}

	// LoadFullThread succeeds over real mm.Client.
	msgs, err := mgr.LoadFullThread(context.Background(), "thread:"+postMention)
	if err != nil {
		t.Fatalf("real LoadFullThread: %v", err)
	}
	if len(msgs) != 2 || msgs[0].PostID != postMention || msgs[1].PostID != postReply || !msgs[1].IsMe {
		t.Fatalf("unexpected thread messages: %+v", msgs)
	}

	// LoadFullThread on a 403 thread returns *mm.PermissionError without breaking connected status.
	_, _ = db.UpsertItem(store.Item{
		UnitKey: "thread:" + post403, State: "reply", TriggerKind: "mention", ChannelID: ch403,
		RootID: post403, LatestPostID: post403, TriggerAt: 2000, LastActivityAt: 2000,
	})
	_, err = mgr.LoadFullThread(context.Background(), "thread:"+post403)
	var permErr *mm.PermissionError
	if !errors.As(err, &permErr) {
		t.Fatalf("expected *mm.PermissionError on real 403 thread, got %T: %v", err, err)
	}
	if st := mgr.Status(); st.State != "connected" {
		t.Fatalf("real 403 LoadFullThread must keep status connected, got %+v", st)
	}

	// Close server WS conn cleanly before srv.Close.
	select {
	case c := <-wsReady:
		_ = c.Close()
	default:
	}
}

func TestSyncNowLookbackRespectsSettingsAndRetentionCap(t *testing.T) {
	db, ss := setupSyncEnv(t)
	settings := ss.Load()
	settings.InitialLookbackHours = 200
	settings.DoneRetentionDays = 3 // cap at 72h!
	if _, err := ss.Save(settings); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	var gotSince atomic.Int64
	api := newDefaultMockAPI()
	api.getPostsSinceFn = func(_ context.Context, _ string, sinceMs int64) (*model.PostList, error) {
		gotSince.Store(sinceMs)
		return model.NewPostList(), nil
	}

	conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-123", VerifySSL: true, Source: "env"}
	mgr := NewManager(false, conn, db, ss, nil, WithClient(api))

	before := time.Now().UnixMilli()
	res := mgr.SyncNow(context.Background())
	after := time.Now().UnixMilli()
	if !res.OK {
		t.Fatalf("SyncNow failed: %+v", res)
	}
	wantMin := before - 72*msPerHour - 2000
	wantMax := after - 72*msPerHour + 2000
	if s := gotSince.Load(); s < wantMin || s > wantMax {
		t.Fatalf("capped first-sync sinceMs=%d outside expected 72h window [%d, %d]", s, wantMin, wantMax)
	}

	// DoneRetentionDays = 0 -> uncapped (uses full 200h).
	db2, ss2 := setupSyncEnv(t)
	settings2 := ss2.Load()
	settings2.InitialLookbackHours = 200
	settings2.DoneRetentionDays = 0
	_, _ = ss2.Save(settings2)
	gotSince.Store(0)

	mgr2 := NewManager(false, conn, db2, ss2, nil, WithClient(api))
	before = time.Now().UnixMilli()
	res2 := mgr2.SyncNow(context.Background())
	after = time.Now().UnixMilli()
	if !res2.OK {
		t.Fatalf("SyncNow(retention=0) failed: %+v", res2)
	}
	wantMin = before - 200*msPerHour - 2000
	wantMax = after - 200*msPerHour + 2000
	if s := gotSince.Load(); s < wantMin || s > wantMax {
		t.Fatalf("uncapped first-sync sinceMs=%d outside expected 200h window [%d, %d]", s, wantMin, wantMax)
	}
}

func TestBackfillValidationDemoWindowCapWatermarkAndSkipRules(t *testing.T) {
	t.Run("validation_and_demo_mode", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		api := newDefaultMockAPI()
		var notified atomic.Int32
		mgr := NewManager(
			true, config.ResolvedConnection{}, db, ss, nil,
			WithClient(api),
			WithNotificationHandler(func(NotificationEvent) { notified.Add(1) }),
			WithMaintenanceInterval(time.Hour),
		)
		mgr.Start(context.Background())
		defer mgr.Stop()

		if _, err := mgr.Backfill(context.Background(), -1); !errors.Is(err, ErrInvalidBackfillHours) {
			t.Fatalf("hours=-1: expected ErrInvalidBackfillHours, got %v", err)
		}
		if _, err := mgr.Backfill(context.Background(), 721); !errors.Is(err, ErrInvalidBackfillHours) {
			t.Fatalf("hours=721: expected ErrInvalidBackfillHours, got %v", err)
		}

		res, err := mgr.Backfill(context.Background(), 0)
		if err != nil || res == nil || !res.OK || res.Mode != "backfill" {
			t.Fatalf("demo Backfill failed: res=%+v err=%v", res, err)
		}
		if api.getChannelsCalls.Load() != 0 || notified.Load() != 0 {
			t.Fatalf("demo Backfill made network calls or notified")
		}
	})

	t.Run("not_connected", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		mgr := NewManager(false, config.ResolvedConnection{Source: "none"}, db, ss, nil)
		if _, err := mgr.Backfill(context.Background(), 24); !errors.Is(err, ErrNotConnected) {
			t.Fatalf("expected ErrNotConnected, got %v", err)
		}
	})

	t.Run("live_window_cap_watermark_preservation_skip_403_and_no_reopen_done", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		settings := ss.Load()
		settings.InitialLookbackHours = 120
		settings.DoneRetentionDays = 2 // cap at 48h!
		_, _ = ss.Save(settings)

		now := time.Now().UnixMilli()
		chRecentWM := mmID("chrecentwm")
		chOldWM := mmID("choldwm")
		ch403 := mmID("chbf403")
		chEmpty := mmID("chbfempty")

		highWM := now - 2*msPerHour
		oldWM := now - 100*msPerHour

		_ = db.UpsertChannel(store.Channel{ID: chRecentWM, Type: "O", Name: "recent", DisplayName: "Recent", WatermarkTS: highWM})
		_ = db.UpsertChannel(store.Channel{ID: chOldWM, Type: "O", Name: "older", DisplayName: "Older", WatermarkTS: oldWM})

		// Pre-seed a done item with an existing message so backfill MUST skip it and NOT reopen it.
		donePostID := mmID("pdoneold")
		doneTS := now - 10*msPerHour
		_, _ = db.UpsertItem(store.Item{
			UnitKey:        "thread:" + donePostID,
			State:          "done",
			TriggerKind:    "mention",
			ChannelID:      chRecentWM,
			RootID:         donePostID,
			LatestPostID:   donePostID,
			TriggerAt:      doneTS,
			LastActivityAt: doneTS,
			UnreadCount:    0,
		})
		_ = db.AddMessage(store.Message{
			PostID: donePostID, UnitKey: "thread:" + donePostID, SenderID: "u-alice", SenderName: "Alice",
			Text: "@elvin already done", CreateAt: doneTS,
		})

		unseenPostID := mmID("punseenbf")
		unseenTS := now - 30*msPerHour

		var (
			mu         sync.Mutex
			sinceByCh  = make(map[string]int64)
			sseEvents  []map[string]any
			notifCount atomic.Int32
		)

		api := newDefaultMockAPI()
		api.getChannelsFn = func(context.Context) ([]*model.Channel, error) {
			return []*model.Channel{
				{Id: chRecentWM, TeamId: "t-eng", Type: model.ChannelTypeOpen, Name: "recent", DisplayName: "Recent", LastPostAt: highWM - msPerHour},
				{Id: chOldWM, TeamId: "t-eng", Type: model.ChannelTypeOpen, Name: "older", DisplayName: "Older", LastPostAt: now - 1*msPerHour},
				{Id: ch403, TeamId: "t-eng", Type: model.ChannelTypePrivate, Name: "restricted", DisplayName: "Restricted", LastPostAt: now - 1*msPerHour},
				{Id: chEmpty, TeamId: "t-eng", Type: model.ChannelTypeOpen, Name: "empty", DisplayName: "Empty", LastPostAt: 0},
			}, nil
		}
		api.getPostsSinceFn = func(_ context.Context, cid string, sinceMs int64) (*model.PostList, error) {
			mu.Lock()
			sinceByCh[cid] = sinceMs
			mu.Unlock()

			switch cid {
			case ch403:
				return nil, &mm.PermissionError{StatusCode: http.StatusForbidden, Message: "forbidden"}
			case chRecentWM:
				pl := model.NewPostList()
				// Replayed done post + unseen historical post!
				pl.AddPost(&model.Post{
					Id: donePostID, UserId: "u-alice", ChannelId: chRecentWM,
					Message: "@elvin already done", CreateAt: doneTS, UpdateAt: doneTS,
				})
				pl.AddPost(&model.Post{
					Id: unseenPostID, UserId: "u-alice", ChannelId: chRecentWM,
					Message: "@elvin missed historical mention", CreateAt: unseenTS, UpdateAt: unseenTS,
				})
				return pl, nil
			default:
				return model.NewPostList(), nil
			}
		}

		conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-bf", VerifySSL: true, Source: "env"}
		mgr := NewManager(
			false, conn, db, ss,
			func(ev map[string]any) {
				mu.Lock()
				sseEvents = append(sseEvents, ev)
				mu.Unlock()
			},
			WithClient(api),
			WithNotificationHandler(func(NotificationEvent) { notifCount.Add(1) }),
		)

		before := time.Now().UnixMilli()
		// hours=0 -> settings.InitialLookbackHours (120h) capped by DoneRetentionDays*24 (48h)!
		res, err := mgr.Backfill(context.Background(), 0)
		after := time.Now().UnixMilli()
		if err != nil {
			t.Fatalf("Backfill failed: %v", err)
		}
		if !res.OK || res.Mode != "backfill" || res.SyncedChannels != 2 || res.UpdatedItems != 1 {
			t.Fatalf("unexpected Backfill result: %+v", res)
		}

		// Verify chRecentWM used capped 48h windowStart and NEVER lowered its highWM.
		mu.Lock()
		gotRecentSince := sinceByCh[chRecentWM]
		gotOldSince := sinceByCh[chOldWM]
		_, fetchedEmpty := sinceByCh[chEmpty]
		mu.Unlock()

		wantMin := before - 48*msPerHour - 2000
		wantMax := after - 48*msPerHour + 2000
		if gotRecentSince < wantMin || gotRecentSince > wantMax {
			t.Fatalf("chRecentWM since=%d outside expected 48h cap [%d, %d]", gotRecentSince, wantMin, wantMax)
		}
		// chOldWM had storedWatermark < windowStart -> started from oldWM so nothing is skipped!
		if gotOldSince != oldWM {
			t.Fatalf("chOldWM since=%d, want storedWatermark %d", gotOldSince, oldWM)
		}
		if fetchedEmpty {
			t.Fatalf("empty channel (LastPostAt=0) should not be fetched")
		}

		// Watermark of chRecentWM must NOT have been lowered!
		chRecDB, _ := db.GetChannel(chRecentWM)
		if chRecDB == nil || chRecDB.WatermarkTS != highWM {
			t.Fatalf("chRecentWM watermark lowered: got %+v, want %d", chRecDB, highWM)
		}

		// Done item remained done with unread_count=0!
		doneItem, _ := db.GetItem("thread:" + donePostID)
		if doneItem == nil || doneItem.State != "done" || doneItem.UnreadCount != 0 {
			t.Fatalf("Backfill reopened or mutated done item: %+v", doneItem)
		}
		// Unseen historical post was captured!
		unseenItem, _ := db.GetItem("thread:" + unseenPostID)
		if unseenItem == nil || unseenItem.State != "reply" || unseenItem.UnreadCount != 1 {
			t.Fatalf("Backfill missed unseen historical post: %+v", unseenItem)
		}

		// Backfill NEVER fires desktop notifications!
		if notifCount.Load() != 0 {
			t.Fatalf("Backfill must never emit NotificationEvent, got %d", notifCount.Load())
		}

		// SSE refresh with reason=backfill was broadcast.
		mu.Lock()
		sawBackfillSSE := false
		for _, ev := range sseEvents {
			if ev["type"] == "refresh" && ev["reason"] == "backfill" {
				sawBackfillSSE = true
			}
		}
		mu.Unlock()
		if !sawBackfillSSE {
			t.Fatalf("expected SSE refresh with reason=backfill")
		}
	})
}

func TestLiveWSNotificationEventHook(t *testing.T) {
	db, ss := setupSyncEnv(t)
	api := newDefaultMockAPI()
	api.getChannelFn = func(_ context.Context, cid string) (*model.Channel, error) {
		if cid == "ch-dm" {
			return &model.Channel{Id: cid, Type: model.ChannelTypeDirect, Name: "u-alice__u-me", DisplayName: "Alice Chen"}, nil
		}
		return &model.Channel{Id: cid, TeamId: "t-eng", Type: model.ChannelTypeOpen, Name: "backend", DisplayName: "Backend"}, nil
	}

	var (
		mu     sync.Mutex
		notifs []NotificationEvent
	)
	conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-notif", VerifySSL: true, Source: "env"}
	mgr := NewManager(
		false, conn, db, ss, nil,
		WithClient(api),
		WithNotificationHandler(func(ev NotificationEvent) {
			mu.Lock()
			notifs = append(notifs, ev)
			mu.Unlock()
		}),
	)
	ctx := context.Background()

	// SyncNow must NEVER trigger notifications even when creating reply items.
	if res := mgr.SyncNow(ctx); !res.OK || res.UpdatedItems == 0 {
		t.Fatalf("SyncNow failed: %+v", res)
	}
	mu.Lock()
	if len(notifs) != 0 {
		t.Fatalf("SyncNow must never emit notifications, got %+v", notifs)
	}
	mu.Unlock()

	_, _ = mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventHello, 0, map[string]any{"connection_id": "conn-n1"}))

	// 1. Live WS posted creating DM reply -> emits notification!
	dmPost1, _ := json.Marshal(map[string]any{
		"id": "p-n-dm1", "user_id": "u-alice", "channel_id": "ch-dm",
		"message": "Can you check staging?", "create_at": 5000, "update_at": 5000,
	})
	if _, err := mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventPosted, 1, map[string]any{"post": string(dmPost1)})); err != nil {
		t.Fatalf("dm1 failed: %v", err)
	}

	// 2. Live WS posted non-VIP @all broadcast (fyi) -> NO notification!
	fyiPost, _ := json.Marshal(map[string]any{
		"id": "p-n-fyi", "user_id": "u-alice", "channel_id": "ch-1",
		"message": "@all lunch menu updated", "create_at": 5100, "update_at": 5100,
	})
	if _, err := mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventPosted, 2, map[string]any{"post": string(fyiPost)})); err != nil {
		t.Fatalf("fyi failed: %v", err)
	}

	// 3. Live WS post_edited on already-open DM -> NO duplicate notification!
	dmPost1Edited, _ := json.Marshal(map[string]any{
		"id": "p-n-dm1", "user_id": "u-alice", "channel_id": "ch-dm",
		"message": "Can you check staging ASAP?", "create_at": 5000, "update_at": 5200,
	})
	if _, err := mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventPostEdited, 3, map[string]any{"post": string(dmPost1Edited)})); err != nil {
		t.Fatalf("dm1 edit failed: %v", err)
	}

	// 4. Live WS posted by me resolving DM -> NO notification!
	myReply, _ := json.Marshal(map[string]any{
		"id": "p-n-me", "user_id": "u-me", "channel_id": "ch-dm",
		"message": "Checked, looks good!", "create_at": 5300, "update_at": 5300,
	})
	if _, err := mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventPosted, 4, map[string]any{"post": string(myReply)})); err != nil {
		t.Fatalf("my reply failed: %v", err)
	}

	// 5. Live WS posted reopening done DM -> emits notification!
	dmPost2, _ := json.Marshal(map[string]any{
		"id": "p-n-dm2", "user_id": "u-alice", "channel_id": "ch-dm",
		"message": "Actually one more thing!", "create_at": 5400, "update_at": 5400,
	})
	if _, err := mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventPosted, 5, map[string]any{"post": string(dmPost2)})); err != nil {
		t.Fatalf("dm2 failed: %v", err)
	}

	// 6. Live WS post_edited adding @elvin to previously unmentioned post -> emits notification!
	editMention, _ := json.Marshal(map[string]any{
		"id": "p-n-edit-new", "user_id": "u-alice", "channel_id": "ch-1",
		"message": "@elvin please review", "create_at": 5500, "update_at": 5600,
	})
	if _, err := mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventPostEdited, 6, map[string]any{"post": string(editMention)})); err != nil {
		t.Fatalf("editMention failed: %v", err)
	}

	// 7. Upgrade DM to task with needs_reply=false, then incoming post flips needs_reply=true -> emits notification!
	_, _ = db.UpdateItem("dm:ch-dm", map[string]any{"state": "task", "needs_reply": false})
	dmTaskFollow, _ := json.Marshal(map[string]any{
		"id": "p-n-dm3", "user_id": "u-alice", "channel_id": "ch-dm",
		"message": "Any ETA on this task?", "create_at": 5700, "update_at": 5700,
	})
	if _, err := mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventPosted, 7, map[string]any{"post": string(dmTaskFollow)})); err != nil {
		t.Fatalf("dmTaskFollow failed: %v", err)
	}

	// 8. Disable notifications_enabled -> NO notification!
	settings := ss.Load()
	settings.NotificationsEnabled = false
	_, _ = ss.Save(settings)
	mutedNotifPost, _ := json.Marshal(map[string]any{
		"id": "p-n-disabled", "user_id": "u-alice", "channel_id": "ch-1",
		"message": "@elvin while disabled", "create_at": 5800, "update_at": 5800,
	})
	if _, err := mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventPosted, 8, map[string]any{"post": string(mutedNotifPost)})); err != nil {
		t.Fatalf("disabled notif post failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(notifs) != 4 {
		t.Fatalf("expected 4 notifications (dm1, dm2 reopen, editMention, task needs_reply), got %d: %+v", len(notifs), notifs)
	}
	if notifs[0].UnitKey != "dm:ch-dm" || notifs[0].SenderName != "Alice Chen" || notifs[0].TriggerKind != "dm" || notifs[0].Body != "Can you check staging?" {
		t.Fatalf("unexpected notif[0]: %+v", notifs[0])
	}
	if notifs[1].UnitKey != "dm:ch-dm" || notifs[1].Body != "Actually one more thing!" {
		t.Fatalf("unexpected notif[1]: %+v", notifs[1])
	}
	if notifs[2].UnitKey != "thread:p-n-edit-new" || notifs[2].ChannelName != "Backend" || notifs[2].TriggerKind != "mention" {
		t.Fatalf("unexpected notif[2]: %+v", notifs[2])
	}
	if notifs[3].UnitKey != "dm:ch-dm" || notifs[3].Body != "Any ETA on this task?" {
		t.Fatalf("unexpected notif[3]: %+v", notifs[3])
	}
}

func TestLoadContextThreadChannelAndDemo(t *testing.T) {
	t.Run("live_standalone_auto_channel_context_without_db_pollution", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		api := newDefaultMockAPI()
		chID := mmID("chctx")
		focalID := mmID("pfocal")
		beforeID := mmID("pbefore1")
		afterID := mmID("pafter1")
		sysID := mmID("psysctx")
		delID := mmID("pdelctx")
		fileID := mmID("ffile1")
		aliceID := mmID("ualice")

		unitKey := "thread:" + focalID
		_, _ = db.UpsertItem(store.Item{
			UnitKey:        unitKey,
			State:          "reply",
			TriggerKind:    "mention",
			ChannelID:      chID,
			RootID:         "",
			LatestPostID:   focalID,
			TriggerAt:      2000,
			LastActivityAt: 2000,
		})

		api.getPostThreadFn = func(_ context.Context, postID string) (*model.PostList, error) {
			pl := model.NewPostList()
			pl.AddPost(&model.Post{
				Id:        focalID,
				UserId:    aliceID,
				ChannelId: chID,
				Message:   "@elvin check this screenshot",
				CreateAt:  2000,
				FileIds:   model.StringArray{fileID},
				// Nil metadata -> triggers GetFileInfosForPost + GetReactions enrichment!
			})
			return pl, nil
		}
		api.getFileInfosFn = func(_ context.Context, postID string) ([]*model.FileInfo, error) {
			if postID == focalID {
				return []*model.FileInfo{{Id: fileID, Name: "snap.png", Extension: "png", MimeType: "image/png", Size: 2048, HasPreviewImage: true}}, nil
			}
			return nil, nil
		}
		api.getReactionsFn = func(_ context.Context, postID string) ([]*model.Reaction, error) {
			if postID == focalID {
				return []*model.Reaction{{UserId: "u-me", PostId: focalID, EmojiName: "eyes"}}, nil
			}
			return nil, nil
		}
		api.getPostsBeforeFn = func(_ context.Context, c, p string, page, perPage int) (*model.PostList, error) {
			if c != chID || p != focalID || perPage != 5 {
				t.Fatalf("unexpected GetPostsBefore args: ch=%s post=%s page=%d perPage=%d", c, p, page, perPage)
			}
			pl := model.NewPostList()
			pl.AddPost(&model.Post{
				Id: beforeID, UserId: aliceID, ChannelId: chID, Message: "preceding context", CreateAt: 1000,
				Metadata: &model.PostMetadata{Reactions: []*model.Reaction{{UserId: aliceID, EmojiName: "+1"}}},
			})
			pl.AddPost(&model.Post{Id: sysID, UserId: aliceID, ChannelId: chID, Type: "system_join_channel", Message: "sys", CreateAt: 900})
			return pl, nil
		}
		api.getPostsAfterFn = func(_ context.Context, c, p string, page, perPage int) (*model.PostList, error) {
			pl := model.NewPostList()
			pl.AddPost(&model.Post{Id: afterID, UserId: "u-me", ChannelId: chID, Message: "following context", CreateAt: 3000, Metadata: &model.PostMetadata{}})
			pl.AddPost(&model.Post{Id: delID, UserId: aliceID, ChannelId: chID, DeleteAt: 3100, Message: "deleted", CreateAt: 3050})
			return pl, nil
		}

		conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-live", VerifySSL: true, Source: "env"}
		mgr := NewManager(false, conn, db, ss, nil, WithClient(api))
		ctx := context.Background()
		if res := mgr.SyncNow(ctx); !res.OK {
			t.Fatalf("SyncNow failed: %+v", res)
		}

		// Auto mode on standalone post -> channel context!
		res, err := mgr.LoadContext(ctx, unitKey, "")
		if err != nil {
			t.Fatalf("LoadContext auto: %v", err)
		}
		if res.Mode != "channel" || res.FocalPostID != focalID || res.Count != 3 || len(res.Messages) != 3 {
			t.Fatalf("unexpected ContextResult: %+v", res)
		}
		if res.Messages[0].PostID != beforeID || !res.Messages[0].IsContext || len(res.Messages[0].Reactions) != 1 {
			t.Fatalf("unexpected before message: %+v", res.Messages[0])
		}
		if res.Messages[1].PostID != focalID || res.Messages[1].IsContext || len(res.Messages[1].Files) != 1 || len(res.Messages[1].Reactions) != 1 || !res.Messages[1].Reactions[0].Me {
			t.Fatalf("unexpected focal message: %+v", res.Messages[1])
		}
		if res.Messages[2].PostID != afterID || !res.Messages[2].IsContext || !res.Messages[2].IsMe {
			t.Fatalf("unexpected after message: %+v", res.Messages[2])
		}

		// Surrounding context posts must NOT pollute SQLite messages table!
		stored, _ := db.ListMessages(unitKey, 50)
		if len(stored) != 1 || stored[0].PostID != focalID {
			t.Fatalf("SQLite messages polluted by channel context: %+v", stored)
		}

		// Explicit "thread" mode does NOT call GetPostsBefore/After.
		beforeCalls := api.getPostsBeforeCalls.Load()
		threadRes, err := mgr.LoadContext(ctx, unitKey, "thread")
		if err != nil || threadRes.Mode != "thread" || len(threadRes.Messages) != 1 || api.getPostsBeforeCalls.Load() != beforeCalls {
			t.Fatalf("explicit thread mode failed: res=%+v err=%v", threadRes, err)
		}

		// Invalid mode rejected.
		if _, err := mgr.LoadContext(ctx, unitKey, "bogus"); err == nil {
			t.Fatalf("expected error on invalid mode")
		}
	})

	t.Run("demo_mode_auto_and_explicit_channel", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		mgr := NewManager(true, config.ResolvedConnection{}, db, ss, nil, WithMaintenanceInterval(time.Hour))
		mgr.Start(context.Background())
		defer mgr.Stop()

		// Standalone demo item (demo-p-801 has RootID="" and 1 msg) -> auto switches to channel mode!
		resStandalone, err := mgr.LoadContext(context.Background(), "thread:demo-p-801", "auto")
		if err != nil || resStandalone.Mode != "channel" || len(resStandalone.Messages) != 4 ||
			!resStandalone.Messages[0].IsContext || !resStandalone.Messages[1].IsContext ||
			resStandalone.Messages[2].IsContext || !resStandalone.Messages[3].IsContext {
			t.Fatalf("demo standalone auto LoadContext = (%+v, %v)", resStandalone, err)
		}
		// Ensure demo SQLite was not polluted with synthetic context rows.
		stored, _ := db.ListMessages("thread:demo-p-801", 20)
		if len(stored) != 1 {
			t.Fatalf("demo context polluted SQLite: %d rows", len(stored))
		}

		// Multi-message thread (demo-p-201) -> auto stays thread, explicit channel adds context.
		resThread, err := mgr.LoadContext(context.Background(), "thread:demo-p-201", "auto")
		if err != nil || resThread.Mode != "thread" || len(resThread.Messages) != 3 {
			t.Fatalf("demo thread auto LoadContext = (%+v, %v)", resThread, err)
		}
		resCh, err := mgr.LoadContext(context.Background(), "thread:demo-p-201", "channel")
		if err != nil || resCh.Mode != "channel" || len(resCh.Messages) != 6 {
			t.Fatalf("demo thread channel LoadContext = (%+v, %v)", resCh, err)
		}
	})
}

func TestToggleReactionLiveDemoRulesAndWSEcho(t *testing.T) {
	t.Run("demo_mode_add_trigger_rule_and_remove", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		var mu sync.Mutex
		var events []map[string]any
		mgr := NewManager(true, config.ResolvedConnection{}, db, ss, func(ev map[string]any) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}, WithMaintenanceInterval(time.Hour))
		mgr.Start(context.Background())
		defer mgr.Stop()

		// Invalid emoji rejected.
		if _, err := mgr.ToggleReaction(context.Background(), "dm:demo-ch-elena", "demo-p-102", "bad emoji!", true); err == nil {
			t.Fatalf("expected error for invalid emoji")
		}
		// Missing item -> ErrNotFound.
		if _, err := mgr.ToggleReaction(context.Background(), "thread:missing", "", "+1", true); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound, got %v", err)
		}

		// Add pushpin on demo reply item -> transitions to task via Trigger Rule!
		res, err := mgr.ToggleReaction(context.Background(), "dm:demo-ch-elena", "demo-p-102", ":pushpin:", true)
		if err != nil {
			t.Fatalf("demo ToggleReaction add pushpin: %v", err)
		}
		if res.PostID != "demo-p-102" || res.EmojiName != "pushpin" || !res.Added || res.MatchedAction != "task" || res.Item == nil || res.Item.State != "task" {
			t.Fatalf("unexpected demo ToggleReaction result: %+v", res)
		}
		hasPin := false
		for _, r := range res.Reactions {
			if r.EmojiName == "pushpin" && r.Count == 1 && r.Me {
				hasPin = true
			}
		}
		if !hasPin {
			t.Fatalf("expected pushpin in reactions, got %+v", res.Reactions)
		}

		// Remove pushpin -> removed cleanly.
		rem, err := mgr.ToggleReaction(context.Background(), "dm:demo-ch-elena", "demo-p-102", "pushpin", false)
		if err != nil || rem.Added || rem.MatchedAction != "" {
			t.Fatalf("demo ToggleReaction remove: %+v err=%v", rem, err)
		}
		for _, r := range rem.Reactions {
			if r.EmojiName == "pushpin" {
				t.Fatalf("pushpin should have been removed: %+v", rem.Reactions)
			}
		}
	})

	t.Run("live_mode_save_delete_rules_and_ws_echo_idempotency", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		api := newDefaultMockAPI()
		chID := mmID("chrx")
		postID := mmID("prx1")
		aliceID := mmID("ualice")
		unitKey := "thread:" + postID

		_, _ = db.UpsertItem(store.Item{
			UnitKey:        unitKey,
			State:          "reply",
			TriggerKind:    "mention",
			ChannelID:      chID,
			ChannelType:    "O",
			ChannelName:    "backend",
			TeamName:       "engineering",
			LatestPostID:   postID,
			SenderID:       aliceID,
			SenderName:     "Alice Chen",
			Preview:        "@elvin review this",
			TriggerAt:      2000,
			LastActivityAt: 2000,
		})
		_ = db.AddMessage(store.Message{
			PostID:     postID,
			UnitKey:    unitKey,
			SenderID:   aliceID,
			SenderName: "Alice Chen",
			Text:       "@elvin review this",
			CreateAt:   2000,
		})

		var mu sync.Mutex
		var events []map[string]any
		conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-live", VerifySSL: true, Source: "env"}
		mgr := NewManager(false, conn, db, ss, func(ev map[string]any) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}, WithClient(api))
		ctx := context.Background()
		if res := mgr.SyncNow(ctx); !res.OK {
			t.Fatalf("SyncNow: %+v", res)
		}

		// 1. ToggleReaction add pushpin -> SaveReaction + local delta + task rule!
		res, err := mgr.ToggleReaction(ctx, unitKey, "", "pushpin", true)
		if err != nil {
			t.Fatalf("live ToggleReaction add: %v", err)
		}
		if api.saveReactionCalls.Load() != 1 || res.MatchedAction != "task" || res.Item.State != "task" || len(res.Reactions) != 1 || res.Reactions[0].Count != 1 {
			t.Fatalf("unexpected live ToggleReaction: calls=%d res=%+v", api.saveReactionCalls.Load(), res)
		}

		// 2. WS self-echo of the same pushpin reaction MUST NOT double-count!
		selfEcho, _ := json.Marshal(map[string]any{"user_id": "u-me", "post_id": postID, "emoji_name": "pushpin"})
		if _, err := mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventReactionAdded, 1, map[string]any{"reaction": string(selfEcho)})); err != nil {
			t.Fatalf("WS self-echo: %v", err)
		}
		msg, _ := db.GetMessage(postID)
		if len(msg.Reactions) != 1 || msg.Reactions[0].Count != 1 || !msg.Reactions[0].Me {
			t.Fatalf("WS self-echo double-counted reaction: %+v", msg.Reactions)
		}

		// 3. WS reaction from ANOTHER user on stored message -> updates DB with ZERO REST calls & emits SSE!
		getPostBefore := api.getPostCalls.Load()
		otherRx, _ := json.Marshal(map[string]any{"user_id": aliceID, "post_id": postID, "emoji_name": "tada"})
		if _, err := mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventReactionAdded, 2, map[string]any{"reaction": string(otherRx)})); err != nil {
			t.Fatalf("WS other user reaction: %v", err)
		}
		if api.getPostCalls.Load() != getPostBefore {
			t.Fatalf("other user WS reaction must make zero REST GetPost calls")
		}
		msg, _ = db.GetMessage(postID)
		if len(msg.Reactions) != 2 || msg.Reactions[1].EmojiName != "tada" || msg.Reactions[1].Count != 1 || msg.Reactions[1].Me {
			t.Fatalf("expected other user tada reaction stored, got %+v", msg.Reactions)
		}

		// 4. WS unconfigured emoji from ME on stored message -> updates DB with ZERO REST calls!
		unconfRx, _ := json.Marshal(map[string]any{"user_id": "u-me", "post_id": postID, "emoji_name": "tada"})
		if _, err := mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventReactionAdded, 3, map[string]any{"reaction": string(unconfRx)})); err != nil {
			t.Fatalf("WS unconfigured self reaction: %v", err)
		}
		if api.getPostCalls.Load() != getPostBefore {
			t.Fatalf("unconfigured emoji WS reaction must make zero REST GetPost calls")
		}
		msg, _ = db.GetMessage(postID)
		if msg.Reactions[1].Count != 2 || !msg.Reactions[1].Me {
			t.Fatalf("expected tada count=2 Me=true, got %+v", msg.Reactions)
		}

		// 5. ToggleReaction remove pushpin -> calls DeleteReaction, removes pushpin; WS remove echo is idempotent.
		rem, err := mgr.ToggleReaction(ctx, unitKey, postID, "pushpin", false)
		if err != nil || api.deleteReactionCalls.Load() != 1 || len(rem.Reactions) != 1 || rem.Reactions[0].EmojiName != "tada" {
			t.Fatalf("live ToggleReaction remove failed: calls=%d rem=%+v err=%v", api.deleteReactionCalls.Load(), rem, err)
		}
		if _, err := mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventReactionRemoved, 4, map[string]any{"reaction": string(selfEcho)})); err != nil {
			t.Fatalf("WS self-remove echo: %v", err)
		}
		msg, _ = db.GetMessage(postID)
		if len(msg.Reactions) != 1 || msg.Reactions[0].EmojiName != "tada" {
			t.Fatalf("WS remove echo corrupted reactions: %+v", msg.Reactions)
		}
	})
}

func TestProxyFileLiveFallbackAndDemo(t *testing.T) {
	t.Run("demo_mode_png_txt_and_404", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		mgr := NewManager(true, config.ResolvedConnection{}, db, ss, nil)

		imgStream, err := mgr.ProxyFile(context.Background(), "demo-file-img-01", true)
		if err != nil {
			t.Fatalf("demo ProxyFile img: %v", err)
		}
		defer imgStream.Body.Close()
		imgBytes, _ := io.ReadAll(imgStream.Body)
		cfg, format, err := image.DecodeConfig(bytes.NewReader(imgBytes))
		if err != nil || format != "png" || cfg.Width != 640 || cfg.Height != 360 || imgStream.ContentType != "image/png" || imgStream.Filename != "latency-spike.png" {
			t.Fatalf("unexpected demo PNG: format=%q %dx%d ct=%q fn=%q err=%v", format, cfg.Width, cfg.Height, imgStream.ContentType, imgStream.Filename, err)
		}

		docStream, err := mgr.ProxyFile(context.Background(), "demo-file-doc-01", false)
		if err != nil {
			t.Fatalf("demo ProxyFile doc: %v", err)
		}
		defer docStream.Body.Close()
		docBytes, _ := io.ReadAll(docStream.Body)
		if !strings.Contains(string(docBytes), "Checklist") || docStream.Filename != "deploy-checklist.txt" {
			t.Fatalf("unexpected demo doc: ct=%q fn=%q body=%q", docStream.ContentType, docStream.Filename, string(docBytes))
		}

		if _, err := mgr.ProxyFile(context.Background(), "demo-file-missing", false); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound, got %v", err)
		}
	})

	t.Run("live_mode_validation_and_thumbnail_fallback", func(t *testing.T) {
		db, ss := setupSyncEnv(t)
		api := newDefaultMockAPI()
		fileID := mmID("fproxy1")

		var calls []bool
		api.downloadFileFn = func(_ context.Context, id string, thumb bool) (io.ReadCloser, string, string, int64, error) {
			calls = append(calls, thumb)
			if thumb {
				return nil, "", "", 0, &mm.MattermostError{StatusCode: http.StatusNotFound, Message: "no thumbnail"}
			}
			return io.NopCloser(strings.NewReader("FULLIMAGE")), "image/png", "orig.png", 9, nil
		}

		conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-live", VerifySSL: true, Source: "env"}
		mgr := NewManager(false, conn, db, ss, nil, WithClient(api))

		// Invalid fileID rejected before hitting client.
		if _, err := mgr.ProxyFile(context.Background(), "demo-file-img-01", false); err == nil || len(calls) != 0 {
			t.Fatalf("expected ValidateID error in live mode with 0 calls, got calls=%v err=%v", calls, err)
		}

		stream, err := mgr.ProxyFile(context.Background(), fileID, true)
		if err != nil {
			t.Fatalf("ProxyFile thumbnail fallback: %v", err)
		}
		defer stream.Body.Close()
		data, _ := io.ReadAll(stream.Body)
		if string(data) != "FULLIMAGE" || len(calls) != 2 || !calls[0] || calls[1] {
			t.Fatalf("expected thumbnail->full fallback, calls=%v data=%q", calls, string(data))
		}
	})
}

func TestFileInfoEnrichmentOnWSAndSyncNow(t *testing.T) {
	db, ss := setupSyncEnv(t)
	api := newDefaultMockAPI()
	chID := mmID("chfiles")
	syncPostID := mmID("psyncfile")
	wsPostID := mmID("pwsfile")
	f1 := mmID("fileone")
	f2 := mmID("filetwo")
	aliceID := mmID("ualice")

	api.getChannelsFn = func(context.Context) ([]*model.Channel, error) {
		return []*model.Channel{{Id: chID, TeamId: "t-eng", Type: model.ChannelTypeDirect, Name: aliceID + "__u-me", DisplayName: "alice", LastPostAt: 2000}}, nil
	}
	api.getPostsSinceFn = func(context.Context, string, int64) (*model.PostList, error) {
		pl := model.NewPostList()
		pl.AddOrder(syncPostID)
		pl.AddPost(&model.Post{Id: syncPostID, UserId: aliceID, ChannelId: chID, Message: "", CreateAt: 2000, FileIds: model.StringArray{f1}})
		return pl, nil
	}
	api.getFileInfosFn = func(_ context.Context, pid string) ([]*model.FileInfo, error) {
		switch pid {
		case syncPostID:
			return []*model.FileInfo{{Id: f1, Name: "sync-chart.png", Extension: "png", MimeType: "image/png", Size: 1024, HasPreviewImage: true}}, nil
		case wsPostID:
			return []*model.FileInfo{{Id: f2, Name: "ws-log.txt", Extension: "txt", MimeType: "text/plain", Size: 256}}, nil
		default:
			return nil, nil
		}
	}

	conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-live", VerifySSL: true, Source: "env"}
	mgr := NewManager(false, conn, db, ss, nil, WithClient(api))
	ctx := context.Background()

	if res := mgr.SyncNow(ctx); !res.OK {
		t.Fatalf("SyncNow: %+v", res)
	}
	m1, _ := db.GetMessage(syncPostID)
	it1, _ := db.GetItem("dm:" + chID)
	if m1 == nil || len(m1.Files) != 1 || m1.Files[0].Name != "sync-chart.png" || it1 == nil || it1.Preview != "[📎 sync-chart.png]" {
		t.Fatalf("SyncNow file enrichment failed: msg=%+v item=%+v", m1, it1)
	}

	// WS posted with file_ids and no metadata enriches via GetFileInfosForPost.
	wsPostJSON, _ := json.Marshal(map[string]any{
		"id": wsPostID, "user_id": aliceID, "channel_id": chID,
		"message": "", "create_at": 3000, "file_ids": []string{f2},
	})
	if _, err := mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventPosted, 1, map[string]any{"post": string(wsPostJSON)})); err != nil {
		t.Fatalf("WS posted file enrichment: %v", err)
	}
	m2, _ := db.GetMessage(wsPostID)
	it2, _ := db.GetItem("dm:" + chID)
	if m2 == nil || len(m2.Files) != 1 || m2.Files[0].Name != "ws-log.txt" || it2 == nil || it2.Preview != "[📎 ws-log.txt]" {
		t.Fatalf("WS file enrichment failed: msg=%+v item=%+v", m2, it2)
	}
}
