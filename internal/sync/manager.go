package sync

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mattermost/mattermost/server/public/model"

	"mattermost-helper/internal/config"
	"mattermost-helper/internal/engine"
	"mattermost-helper/internal/mm"
	"mattermost-helper/internal/store"
)

const (
	recentPostCacheLimit       = 256
	defaultMaintenanceInterval = 30 * time.Second
	maxWSBackoff               = 30 * time.Second
	initialWSBackoff           = 1 * time.Second
	backfillConcurrency        = 3
	msPerHour                  = 3_600_000
)

var (
	// ErrNotConnected is returned when a live Mattermost operation is attempted without an active session.
	ErrNotConnected = errors.New("Mattermost is not connected")
	// ErrNotFound is returned when the requested inbox item does not exist.
	ErrNotFound = errors.New("item not found")
	// ErrInvalidBackfillHours is returned when Backfill is called with hours outside [0, 720].
	ErrInvalidBackfillHours = errors.New("backfill hours must be between 0 and 720")

	errWSPingTimeout = errors.New("WebSocket ping timeout")
)

// NotificationEvent describes a live incoming inbox message suitable for desktop notifications.
type NotificationEvent struct {
	UnitKey     string
	Title       string
	Body        string
	ChannelName string
	SenderName  string
	Priority    string
	TriggerKind string
}

func effectiveLookbackHours(lookbackHours, doneRetentionDays int) int {
	if lookbackHours <= 0 {
		lookbackHours = config.DefaultInitialLookbackHours
	}
	if doneRetentionDays > 0 {
		maxHours := doneRetentionDays * 24
		if lookbackHours > maxHours {
			return maxHours
		}
	}
	return lookbackHours
}

const (
	maxThreadMessages          = 200
	maxFallbackReactionFetches = 20
)

func isSkippableResourceError(err error) bool {
	if err == nil {
		return false
	}
	var permErr *mm.PermissionError
	if errors.As(err, &permErr) {
		return true
	}
	var mmErr *mm.MattermostError
	if errors.As(err, &mmErr) && mmErr.StatusCode == http.StatusNotFound {
		return true
	}
	return false
}

// MeInfo summarizes the currently authenticated Mattermost user for UI status.
type MeInfo struct {
	ID          string `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
}

// Status represents the sync manager's public runtime state serialized to /api/health, /api/items, and SSE.
type Status struct {
	State      string  `json:"state"`
	LastSyncAt *int64  `json:"last_sync_at"`
	Error      *string `json:"error"`
	Me         *MeInfo `json:"me"`
}

// SyncResult is returned by SyncNow and POST /api/sync.
type SyncResult struct {
	OK             bool   `json:"ok"`
	Mode           string `json:"mode,omitempty"`
	SyncedChannels int    `json:"synced_channels"`
	UpdatedItems   int    `json:"updated_items"`
	Error          string `json:"error,omitempty"`
}

// ReplyResult is returned by ReplyToItem after posting a direct reply and applying inbox rules.
type ReplyResult struct {
	Item          *store.Item `json:"item"`
	PostID        string      `json:"post_id"`
	MatchedAction string      `json:"matched_action"`
	MatchedToken  string      `json:"matched_token"`
}

// ContextResult is returned by LoadContext with thread or surrounding channel messages.
type ContextResult struct {
	Messages    []store.Message `json:"messages"`
	Mode        string          `json:"mode"` // "thread" | "channel"
	FocalPostID string          `json:"focal_post_id"`
	Count       int             `json:"count"`
}

// ReactionResult is returned by ToggleReaction after updating a reaction and evaluating rules.
type ReactionResult struct {
	Item          *store.Item             `json:"item"`
	PostID        string                  `json:"post_id"`
	EmojiName     string                  `json:"emoji_name"`
	Added         bool                    `json:"added"`
	Reactions     []store.MessageReaction `json:"reactions"`
	MatchedAction string                  `json:"matched_action,omitempty"`
	MatchedToken  string                  `json:"matched_token,omitempty"`
}

// FileStream wraps a proxied Mattermost file or thumbnail HTTP stream.
type FileStream struct {
	Body        io.ReadCloser
	ContentType string
	Filename    string
	Size        int64
}

// ClientFactory builds a Mattermost API client for a resolved connection.
type ClientFactory func(conn config.ResolvedConnection) (mm.API, error)

// SleepFunc sleeps for d or returns early if ctx is cancelled.
type SleepFunc func(ctx context.Context, d time.Duration) error

func defaultSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func defaultClientFactory(conn config.ResolvedConnection) (mm.API, error) {
	return mm.NewClient(conn.MMURL, conn.MMToken, conn.VerifySSL)
}

func nowMs() int64 {
	return time.Now().UnixMilli()
}

func formatUserDisplay(u *model.User) string {
	if u == nil {
		return ""
	}
	full := strings.TrimSpace(strings.TrimSpace(u.FirstName) + " " + strings.TrimSpace(u.LastName))
	if full != "" {
		return full
	}
	if nick := strings.TrimSpace(u.Nickname); nick != "" {
		return nick
	}
	if uname := strings.TrimSpace(u.Username); uname != "" {
		return uname
	}
	return u.Id
}

// postLRU keeps up to recentPostCacheLimit recently observed posts for reaction capture without extra REST calls.
type postLRU struct {
	limit int
	order *list.List
	items map[string]*list.Element
}

type postLRUEntry struct {
	id   string
	post *model.Post
}

func newPostLRU(limit int) *postLRU {
	return &postLRU{
		limit: limit,
		order: list.New(),
		items: make(map[string]*list.Element, limit),
	}
}

func (l *postLRU) Put(p *model.Post) {
	if p == nil || p.Id == "" {
		return
	}
	if elem, ok := l.items[p.Id]; ok {
		elem.Value.(*postLRUEntry).post = p
		l.order.MoveToBack(elem)
		return
	}
	elem := l.order.PushBack(&postLRUEntry{id: p.Id, post: p})
	l.items[p.Id] = elem
	for l.order.Len() > l.limit {
		front := l.order.Front()
		if front == nil {
			break
		}
		l.order.Remove(front)
		delete(l.items, front.Value.(*postLRUEntry).id)
	}
}

func (l *postLRU) Get(postID string) *model.Post {
	if elem, ok := l.items[postID]; ok {
		return elem.Value.(*postLRUEntry).post
	}
	return nil
}

func (l *postLRU) Clear() {
	l.order.Init()
	clear(l.items)
}

// Option customizes a Manager.
type Option func(*Manager)

// WithClientFactory sets a custom Mattermost API client constructor (used on Start and Reload).
func WithClientFactory(fn ClientFactory) Option {
	return func(m *Manager) {
		if fn != nil {
			m.clientFactory = fn
		}
	}
}

// WithClient injects a fixed mm.API implementation (convenient for unit tests).
func WithClient(api mm.API) Option {
	return func(m *Manager) {
		if api != nil {
			m.injectedClient = api
			m.clientFactory = func(_ config.ResolvedConnection) (mm.API, error) {
				return api, nil
			}
		}
	}
}

// WithMaintenanceInterval sets the periodic maintenance ticker interval.
func WithMaintenanceInterval(d time.Duration) Option {
	return func(m *Manager) {
		if d > 0 {
			m.maintenanceInterval = d
		}
	}
}

// WithInitialLookbackHours configures how far back initial channel backfill fetches posts.
func WithInitialLookbackHours(hours int) Option {
	return func(m *Manager) {
		if hours > 0 {
			m.initialLookbackHours = hours
		}
	}
}

// WithNotificationHandler registers a callback invoked on live WebSocket incoming messages
// that create or reopen an actionable item while notifications_enabled is true.
func WithNotificationHandler(fn func(NotificationEvent)) Option {
	return func(m *Manager) {
		m.onNotify = fn
	}
}

// WithSleepFunc overrides sleeping for backoff and maintenance loops (for deterministic tests).
func WithSleepFunc(fn SleepFunc) Option {
	return func(m *Manager) {
		if fn != nil {
			m.sleep = fn
		}
	}
}

// Manager coordinates Mattermost Reliable WebSocket streaming, REST watermark catch-up,
// hot connection reloads, demo mode, and periodic maintenance ticks.
type Manager struct {
	demoMode             bool
	db                   *store.DB
	settingsStore        *config.SettingsStore
	onChange             func(map[string]any)
	onNotify             func(NotificationEvent)
	clientFactory        ClientFactory
	injectedClient       mm.API
	maintenanceInterval  time.Duration
	initialLookbackHours int
	sleep                SleepFunc

	lifeMu       sync.Mutex
	running      bool
	rootCtx      context.Context
	rootCancel   context.CancelFunc
	workerCancel context.CancelFunc
	workerWG     sync.WaitGroup
	maintCancel  context.CancelFunc
	maintWG      sync.WaitGroup

	syncMu sync.Mutex

	stateMu          sync.RWMutex
	generation       uint64
	conn             config.ResolvedConnection
	client           mm.API
	ownsClient       bool
	engine           *engine.ActionEngine
	state            string
	lastSyncAt       *int64
	errMsg           *string
	me               *MeInfo
	teamNames        map[string]string
	defaultTeamName  string
	lastDemoReplyTS  int64
	wsConnID         string
	wsExpectedSeq    int64
	hasExpectedSeq   bool
	needsInitialSync bool
	botUserIDs       map[string]bool
	fileFetchSig     map[string]string
	recentPosts      *postLRU
}

// NewManager creates a new sync Manager.
func NewManager(
	demoMode bool,
	conn config.ResolvedConnection,
	db *store.DB,
	settingsStore *config.SettingsStore,
	onChange func(map[string]any),
	opts ...Option,
) *Manager {
	m := &Manager{
		demoMode:             demoMode,
		db:                   db,
		settingsStore:        settingsStore,
		onChange:             onChange,
		clientFactory:        defaultClientFactory,
		maintenanceInterval:  defaultMaintenanceInterval,
		initialLookbackHours: 0,
		sleep:                defaultSleep,
		conn:                 conn,
		state:                "idle",
		teamNames:            make(map[string]string),
		botUserIDs:           make(map[string]bool),
		fileFetchSig:         make(map[string]string),
		recentPosts:          newPostLRU(recentPostCacheLimit),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	if m.injectedClient != nil {
		m.client = m.injectedClient
		m.ownsClient = false
	}
	return m
}

// Status returns a thread-safe snapshot of the current sync status.
func (m *Manager) Status() Status {
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()

	var lastSyncCopy *int64
	if m.lastSyncAt != nil {
		v := *m.lastSyncAt
		lastSyncCopy = &v
	}
	var errCopy *string
	if m.errMsg != nil {
		v := *m.errMsg
		errCopy = &v
	}
	var meCopy *MeInfo
	if m.me != nil {
		cp := *m.me
		meCopy = &cp
	}
	return Status{
		State:      m.state,
		LastSyncAt: lastSyncCopy,
		Error:      errCopy,
		Me:         meCopy,
	}
}

// Engine returns the active ActionEngine (may be nil before bootstrap).
func (m *Manager) Engine() *engine.ActionEngine {
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	return m.engine
}

func (m *Manager) emitChange(event map[string]any) {
	if m.onChange == nil {
		return
	}
	m.onChange(event)
}

func (m *Manager) setStatus(state string, errMsg *string) {
	m.stateMu.Lock()
	m.state = state
	if errMsg == nil {
		m.errMsg = nil
	} else {
		v := *errMsg
		m.errMsg = &v
	}
	m.stateMu.Unlock()
}

func (m *Manager) setStatusForGen(gen uint64, state string, errMsg *string) bool {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	if m.generation != gen {
		return false
	}
	m.state = state
	if errMsg == nil {
		m.errMsg = nil
	} else {
		v := *errMsg
		m.errMsg = &v
	}
	return true
}

func strPtr(s string) *string {
	return &s
}

// Start begins sync and maintenance background goroutines.
func (m *Manager) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}

	m.lifeMu.Lock()
	if m.running {
		m.lifeMu.Unlock()
		return
	}
	m.running = true
	m.rootCtx, m.rootCancel = context.WithCancel(ctx)

	maintCtx, maintCancel := context.WithCancel(m.rootCtx)
	m.maintCancel = maintCancel
	m.maintWG.Add(1)
	go func() {
		defer m.maintWG.Done()
		m.maintenanceLoop(maintCtx)
	}()

	if m.demoMode {
		if err := m.db.SeedDemoData(); err != nil {
			log.Printf("[ERROR] sync: seed demo data failed: %s", mm.SanitizeSecret(err.Error()))
		}
		m.stateMu.Lock()
		mmURL := m.conn.MMURL
		if mmURL == "" {
			mmURL = "https://demo.mattermost.local"
		}
		eng := engine.New(m.db, m.settingsStore, mmURL, "u-me", "me", "")
		eng.SetDefaultTeam("acme")
		m.engine = eng
		m.defaultTeamName = "acme"
		m.me = &MeInfo{ID: "u-me", Username: "me", DisplayName: "Demo User"}
		m.state = "demo"
		m.errMsg = nil
		ts := nowMs()
		m.lastSyncAt = &ts
		m.stateMu.Unlock()
		_, _ = m.db.RepairRedirectLinks(mmURL, "acme")

		m.lifeMu.Unlock()
		m.emitChange(map[string]any{"type": "status", "sync": m.Status()})
		return
	}

	m.stateMu.RLock()
	conn := m.conn
	m.stateMu.RUnlock()

	shouldEmit := m.startWorkerLocked(conn)
	m.lifeMu.Unlock()
	if shouldEmit {
		m.emitChange(map[string]any{"type": "status", "sync": m.Status()})
	}
}

// Stop cleanly terminates all background sync and maintenance goroutines and closes the client.
func (m *Manager) Stop() {
	m.lifeMu.Lock()
	if !m.running {
		m.lifeMu.Unlock()
		return
	}
	m.running = false
	workerCancel := m.workerCancel
	m.workerCancel = nil
	maintCancel := m.maintCancel
	m.maintCancel = nil
	rootCancel := m.rootCancel
	m.rootCancel = nil
	m.lifeMu.Unlock()

	if workerCancel != nil {
		workerCancel()
	}
	if maintCancel != nil {
		maintCancel()
	}
	if rootCancel != nil {
		rootCancel()
	}

	m.workerWG.Wait()
	m.maintWG.Wait()

	// Drain any in-flight SyncNow / Backfill / HandleWSEvent / ReplyToItem mutation before returning
	// so callers can safely close the SQLite database right after Stop().
	m.syncMu.Lock()
	m.syncMu.Unlock()

	m.closeOwnedClient()
}

// Reload hot-reloads the Mattermost connection without restarting the process.
// In demo mode, Reload keeps the manager in "demo" state with zero network calls.
func (m *Manager) Reload(conn config.ResolvedConnection) {
	m.lifeMu.Lock()

	if m.demoMode {
		m.lifeMu.Unlock()
		return
	}

	// Cancel and wait for any previous live sync worker before swapping connection state.
	prevCancel := m.workerCancel
	m.workerCancel = nil
	if prevCancel != nil {
		prevCancel()
	}
	m.lifeMu.Unlock()

	m.workerWG.Wait()
	m.closeOwnedClient()

	m.lifeMu.Lock()
	m.stateMu.Lock()
	m.conn = conn
	m.stateMu.Unlock()

	if !m.running {
		if !conn.IsConfigured() {
			m.setStatus("unconfigured", nil)
		}
		m.lifeMu.Unlock()
		return
	}

	shouldEmit := m.startWorkerLocked(conn)
	m.lifeMu.Unlock()
	if shouldEmit {
		m.emitChange(map[string]any{"type": "status", "sync": m.Status()})
	}
}

func (m *Manager) closeOwnedClient() {
	m.stateMu.Lock()
	client := m.client
	owns := m.ownsClient
	if owns {
		m.client = nil
		m.ownsClient = false
	}
	m.stateMu.Unlock()

	if owns && client != nil {
		_ = client.Close()
	}
}

// startWorkerLocked starts a new live worker (or enters unconfigured/error state).
// Caller must hold lifeMu. Returns true if caller should emit a status change event after releasing lifeMu.
func (m *Manager) startWorkerLocked(conn config.ResolvedConnection) bool {
	m.stateMu.Lock()
	m.generation++
	gen := m.generation
	m.conn = conn
	m.engine = nil
	m.me = nil
	m.teamNames = make(map[string]string)
	m.defaultTeamName = ""
	m.wsConnID = ""
	m.wsExpectedSeq = 0
	m.hasExpectedSeq = false
	m.needsInitialSync = false
	m.botUserIDs = make(map[string]bool)
	m.recentPosts.Clear()
	if m.ownsClient && m.client != nil {
		old := m.client
		m.client = nil
		m.ownsClient = false
		_ = old.Close()
	}

	if !conn.IsConfigured() {
		m.state = "unconfigured"
		m.errMsg = nil
		m.stateMu.Unlock()
		return true
	}

	var (
		client mm.API
		owns   bool
		err    error
	)
	if m.injectedClient != nil {
		client = m.injectedClient
		owns = false
	} else {
		client, err = m.clientFactory(conn)
		owns = true
	}
	if err != nil {
		m.state = "error"
		msg := mm.SanitizeSecret(err.Error())
		m.errMsg = &msg
		m.stateMu.Unlock()
		return true
	}

	m.client = client
	m.ownsClient = owns
	m.state = "connecting"
	m.errMsg = nil
	m.stateMu.Unlock()

	workerCtx, workerCancel := context.WithCancel(m.rootCtx)
	m.workerCancel = workerCancel
	m.workerWG.Add(1)
	go func() {
		defer m.workerWG.Done()
		m.runLiveLoop(workerCtx, client, gen)
	}()
	return true
}

func (m *Manager) ensureClientLocked() (mm.API, error) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	if m.client != nil {
		return m.client, nil
	}
	if !m.conn.IsConfigured() {
		return nil, errors.New("Mattermost connection is not configured")
	}
	client, err := m.clientFactory(m.conn)
	if err != nil {
		return nil, err
	}
	m.client = client
	m.ownsClient = m.injectedClient == nil
	return client, nil
}

func (m *Manager) runMaintenanceOnce() int {
	m.stateMu.RLock()
	eng := m.engine
	mmURL := m.conn.MMURL
	var meID, meUser string
	if m.me != nil {
		meID = m.me.ID
		meUser = m.me.Username
	}
	m.stateMu.RUnlock()

	if eng == nil {
		if mmURL == "" {
			mmURL = "https://mattermost.local"
		}
		eng = engine.New(m.db, m.settingsStore, mmURL, meID, meUser, "")
	}

	changed, err := eng.RunMaintenanceTick(nowMs())
	if err != nil {
		log.Printf("[ERROR] sync: maintenance tick failed: %s", mm.SanitizeSecret(err.Error()))
		return 0
	}
	if changed > 0 {
		m.emitChange(map[string]any{
			"type":    "refresh",
			"reason":  "maintenance",
			"changed": changed,
			"sync":    m.Status(),
		})
	}
	return changed
}

func (m *Manager) maintenanceLoop(ctx context.Context) {
	for {
		if err := m.sleep(ctx, m.maintenanceInterval); err != nil {
			return
		}
		if ctx.Err() != nil {
			return
		}
		m.runMaintenanceOnce()
	}
}

func (m *Manager) ensureBootstrapped(ctx context.Context, client mm.API) (*engine.ActionEngine, error) {
	m.stateMu.RLock()
	if m.engine != nil && m.me != nil {
		eng := m.engine
		m.stateMu.RUnlock()
		return eng, nil
	}
	mmURL := m.conn.MMURL
	m.stateMu.RUnlock()

	me, err := client.GetMe(ctx)
	if err != nil {
		return nil, err
	}
	if me == nil {
		return nil, &mm.MattermostError{Message: "empty user response from /users/me"}
	}

	meID := me.Id
	meUsername := me.Username
	meDisplay := formatUserDisplay(me)
	firstName := ""
	if me.NotifyProps != nil && strings.EqualFold(me.NotifyProps["first_name"], "true") {
		firstName = me.FirstName
	}

	if meID != "" {
		if err := m.db.UpsertUser(meID, meUsername, meDisplay); err != nil {
			log.Printf("[WARN] sync: upsert me user failed: %s", mm.SanitizeSecret(err.Error()))
		}
	}

	eng := engine.New(m.db, m.settingsStore, mmURL, meID, meUsername, firstName)

	m.stateMu.RLock()
	defaultTeam := m.defaultTeamName
	m.stateMu.RUnlock()
	if defaultTeam == "" {
		if savedTeam, ok, kvErr := m.db.GetKV("default_team_name"); kvErr == nil && ok {
			defaultTeam = strings.Trim(strings.TrimSpace(savedTeam), "/")
		}
	}
	if defaultTeam != "" {
		eng.SetDefaultTeam(defaultTeam)
	}

	m.stateMu.Lock()
	m.me = &MeInfo{ID: meID, Username: meUsername, DisplayName: meDisplay}
	m.engine = eng
	if m.defaultTeamName == "" && defaultTeam != "" {
		m.defaultTeamName = defaultTeam
	}
	m.stateMu.Unlock()

	return eng, nil
}

func firstTeamName(teams []*model.Team) string {
	for _, t := range teams {
		if t != nil {
			if name := strings.Trim(strings.TrimSpace(t.Name), "/"); name != "" {
				return name
			}
		}
	}
	return ""
}

func (m *Manager) applyDefaultTeam(teamName string, eng *engine.ActionEngine) int {
	clean := strings.Trim(strings.TrimSpace(teamName), "/")
	if clean == "" {
		return 0
	}
	m.stateMu.Lock()
	m.defaultTeamName = clean
	mmURL := m.conn.MMURL
	activeEng := eng
	if activeEng == nil {
		activeEng = m.engine
	}
	m.stateMu.Unlock()

	if activeEng != nil {
		activeEng.SetDefaultTeam(clean)
	}
	if err := m.db.SetKV("default_team_name", clean); err != nil {
		log.Printf("[WARN] sync: persist default_team_name failed: %s", mm.SanitizeSecret(err.Error()))
	}
	repaired, err := m.db.RepairRedirectLinks(mmURL, clean)
	if err != nil {
		log.Printf("[WARN] sync: repair redirect links failed: %s", mm.SanitizeSecret(err.Error()))
		return 0
	}
	return repaired
}

func (m *Manager) getSender(ctx context.Context, client mm.API, userID, fallbackUsername string) (engine.Sender, error) {
	if userID == "" {
		fb := strings.TrimLeft(strings.TrimSpace(fallbackUsername), "@")
		return engine.Sender{Username: fb, DisplayName: fb}, nil
	}

	cached, err := m.db.GetUser(userID)
	if err == nil && cached != nil {
		m.stateMu.RLock()
		isBot := cached.IsBot || m.botUserIDs[userID]
		m.stateMu.RUnlock()
		return engine.SenderFromStoreUser(cached, isBot), nil
	}

	user, err := client.GetUser(ctx, userID)
	if err != nil {
		var authErr *mm.AuthError
		if errors.As(err, &authErr) {
			return engine.Sender{}, err
		}
		if ctx.Err() != nil {
			return engine.Sender{}, ctx.Err()
		}
		log.Printf("[WARN] sync: GetUser(%s) skipped: %s", userID, mm.SanitizeSecret(err.Error()))
		uname := strings.TrimLeft(strings.TrimSpace(fallbackUsername), "@")
		display := uname
		if display == "" {
			display = userID
		}
		return engine.Sender{ID: userID, Username: uname, DisplayName: display}, nil
	}
	if user == nil {
		return engine.Sender{ID: userID, DisplayName: userID}, nil
	}

	username := user.Username
	if username == "" {
		username = strings.TrimLeft(strings.TrimSpace(fallbackUsername), "@")
	}
	display := formatUserDisplay(user)
	if user.IsBot {
		m.stateMu.Lock()
		m.botUserIDs[userID] = true
		m.stateMu.Unlock()
	}
	_ = m.db.UpsertUserWithBot(userID, username, display, user.IsBot)

	return engine.Sender{
		ID:          userID,
		Username:    username,
		DisplayName: display,
		FirstName:   user.FirstName,
		LastName:    user.LastName,
		Nickname:    user.Nickname,
		IsBot:       user.IsBot,
	}, nil
}

func (m *Manager) getChannel(ctx context.Context, client mm.API, channelID string, fallbackData map[string]any) (*store.Channel, error) {
	if channelID == "" {
		return &store.Channel{
			Type:        stringField(fallbackData, "channel_type"),
			Name:        stringField(fallbackData, "channel_name"),
			DisplayName: stringField(fallbackData, "channel_display_name"),
			TeamName:    stringField(fallbackData, "team_name"),
		}, nil
	}
	cached, err := m.db.GetChannel(channelID)
	if err == nil && cached != nil && cached.Type != "" {
		return cached, nil
	}

	ch, err := client.GetChannel(ctx, channelID)
	if err != nil {
		var authErr *mm.AuthError
		if errors.As(err, &authErr) {
			return nil, err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		log.Printf("[WARN] sync: GetChannel(%s) skipped: %s", channelID, mm.SanitizeSecret(err.Error()))
		return &store.Channel{
			ID:          channelID,
			Type:        stringField(fallbackData, "channel_type"),
			Name:        stringField(fallbackData, "channel_name"),
			DisplayName: stringField(fallbackData, "channel_display_name"),
			TeamName:    stringField(fallbackData, "team_name"),
		}, nil
	}
	if ch == nil {
		return &store.Channel{ID: channelID}, nil
	}

	teamName, err := m.lookupTeamName(ctx, client, ch.TeamId)
	if err != nil {
		return nil, err
	}
	stCh := store.Channel{
		ID:          ch.Id,
		TeamID:      ch.TeamId,
		TeamName:    teamName,
		Type:        string(ch.Type),
		Name:        ch.Name,
		DisplayName: ch.DisplayName,
		LastPostAt:  ch.LastPostAt,
	}
	_ = m.db.UpsertChannel(stCh)
	if refreshed, err := m.db.GetChannel(channelID); err == nil && refreshed != nil {
		return refreshed, nil
	}
	return &stCh, nil
}

func (m *Manager) lookupTeamName(ctx context.Context, client mm.API, teamID string) (string, error) {
	if teamID == "" {
		return "", nil
	}
	m.stateMu.RLock()
	name := m.teamNames[teamID]
	m.stateMu.RUnlock()
	if name != "" {
		return name, nil
	}

	teams, err := client.GetTeams(ctx)
	if err != nil {
		var authErr *mm.AuthError
		if errors.As(err, &authErr) {
			return "", err
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		log.Printf("[WARN] sync: GetTeams(lookup=%s) skipped: %s", teamID, mm.SanitizeSecret(err.Error()))
		return "", nil
	}
	m.stateMu.Lock()
	for _, t := range teams {
		if t != nil && t.Id != "" {
			m.teamNames[t.Id] = t.Name
		}
	}
	name = m.teamNames[teamID]
	needDefault := m.defaultTeamName == ""
	m.stateMu.Unlock()

	if needDefault {
		if dt := firstTeamName(teams); dt != "" {
			m.applyDefaultTeam(dt, nil)
		}
	}
	return name, nil
}

func (m *Manager) seedTrackedThreads(ctx context.Context, client mm.API, teams []*model.Team) error {
	val, ok, err := m.db.GetKV("threads_seeded")
	if err == nil && ok && val == "1" {
		return nil
	}

	m.stateMu.RLock()
	var meID, meUsername string
	if m.me != nil {
		meID = m.me.ID
		meUsername = m.me.Username
	}
	m.stateMu.RUnlock()

	for _, team := range teams {
		if team == nil || team.Id == "" {
			continue
		}

		// 1. Seed exact timestamps from recent posts authored by me.
		if meUsername != "" {
			searchRes, err := client.SearchPosts(ctx, team.Id, "from:"+meUsername)
			if err != nil {
				var authErr *mm.AuthError
				if errors.As(err, &authErr) {
					return err
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				log.Printf("[WARN] sync: SearchPosts(team=%s) skipped: %s", team.Id, mm.SanitizeSecret(err.Error()))
			} else {
				for _, post := range mm.ExtractSortedPosts(searchRes) {
					if post.UserId == meID {
						rootID := post.RootId
						if rootID == "" {
							rootID = post.Id
						}
						if rootID != "" {
							_ = m.db.TouchTrackedThread(rootID, post.ChannelId, post.CreateAt, 0)
						}
					}
				}
			}
		}

		// 2. Supplement with CRT user threads (returns nil, nil if CRT is disabled).
		// Never use thread.LastViewedAt as my_last_post_at!
		threads, err := client.GetUserThreads(ctx, team.Id, 0)
		if err != nil {
			var authErr *mm.AuthError
			if errors.As(err, &authErr) {
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Printf("[WARN] sync: GetUserThreads(team=%s) skipped: %s", team.Id, mm.SanitizeSecret(err.Error()))
			continue
		}
		for _, thread := range threads {
			if thread == nil {
				continue
			}
			rootID := thread.PostId
			channelID := ""
			var rootCreateAt int64
			if thread.Post != nil {
				if rootID == "" {
					rootID = thread.Post.Id
				}
				channelID = thread.Post.ChannelId
				rootCreateAt = thread.Post.CreateAt
			}
			if rootID == "" {
				continue
			}

			existing, _ := m.db.GetTrackedThread(rootID)
			if existing != nil && existing.MyLastPostAt > 0 {
				// Preserve exact post timestamp seeded by SearchPosts.
				_ = m.db.TouchTrackedThread(rootID, channelID, 0, 0)
			} else {
				_ = m.db.TouchTrackedThread(rootID, channelID, rootCreateAt, 0)
			}
		}
	}

	return m.db.SetKV("threads_seeded", "1")
}

func (m *Manager) fetchAllChannels(ctx context.Context, client mm.API, teams []*model.Team) ([]*model.Channel, error) {
	channels, err := client.GetChannels(ctx)
	if err == nil {
		return channels, nil
	}
	var authErr *mm.AuthError
	if errors.As(err, &authErr) {
		return nil, err
	}
	var mmErr *mm.MattermostError
	if !errors.As(err, &mmErr) || mmErr.StatusCode != http.StatusNotFound {
		return nil, err
	}

	// Fallback for older Mattermost servers (<6.1) lacking /users/me/channels.
	seen := make(map[string]*model.Channel)
	order := make([]string, 0)
	for _, team := range teams {
		if team == nil || team.Id == "" {
			continue
		}
		teamChs, tErr := client.GetTeamChannels(ctx, team.Id)
		if tErr != nil {
			if isSkippableResourceError(tErr) {
				log.Printf("[WARN] sync: GetTeamChannels(team=%s) skipped: %s", team.Id, mm.SanitizeSecret(tErr.Error()))
				continue
			}
			return nil, tErr
		}
		for _, ch := range teamChs {
			if ch == nil || ch.Id == "" {
				continue
			}
			if _, exists := seen[ch.Id]; !exists {
				order = append(order, ch.Id)
			}
			seen[ch.Id] = ch
		}
	}
	out := make([]*model.Channel, 0, len(order))
	for _, cid := range order {
		out = append(out, seen[cid])
	}
	return out, nil
}

// SyncNow performs a REST watermark catch-up sync (or runs maintenance in demo mode).
func (m *Manager) SyncNow(ctx context.Context) SyncResult {
	if ctx == nil {
		ctx = context.Background()
	}

	if m.demoMode {
		changed := m.runMaintenanceOnce()
		ts := nowMs()
		m.stateMu.Lock()
		m.lastSyncAt = &ts
		m.stateMu.Unlock()
		return SyncResult{
			OK:             true,
			Mode:           "demo",
			SyncedChannels: 0,
			UpdatedItems:   changed,
		}
	}

	m.syncMu.Lock()
	defer m.syncMu.Unlock()

	m.stateMu.RLock()
	configured := m.conn.IsConfigured()
	gen := m.generation
	m.stateMu.RUnlock()

	if !configured {
		return SyncResult{
			OK:    false,
			Error: "Mattermost connection is not configured",
		}
	}

	client, err := m.ensureClientLocked()
	if err != nil {
		return m.handleSyncError(ctx, gen, err)
	}

	eng, err := m.ensureBootstrapped(ctx, client)
	if err != nil {
		return m.handleSyncError(ctx, gen, err)
	}

	teams, err := client.GetTeams(ctx)
	if err != nil {
		return m.handleSyncError(ctx, gen, err)
	}

	teamMap := make(map[string]string, len(teams))
	for _, t := range teams {
		if t != nil && t.Id != "" {
			teamMap[t.Id] = t.Name
		}
	}
	m.stateMu.Lock()
	m.teamNames = teamMap
	m.stateMu.Unlock()

	repairedLinks := 0
	if dt := firstTeamName(teams); dt != "" {
		repairedLinks = m.applyDefaultTeam(dt, eng)
	}

	if err := m.seedTrackedThreads(ctx, client, teams); err != nil {
		return m.handleSyncError(ctx, gen, err)
	}

	remoteChannels, err := m.fetchAllChannels(ctx, client, teams)
	if err != nil {
		return m.handleSyncError(ctx, gen, err)
	}

	localList, err := m.db.ListChannels()
	if err != nil {
		return m.handleSyncError(ctx, gen, err)
	}
	localMap := make(map[string]store.Channel, len(localList))
	for _, ch := range localList {
		localMap[ch.ID] = ch
	}

	settings := m.settingsStore.Load()
	lookbackHours := m.initialLookbackHours
	if lookbackHours <= 0 {
		lookbackHours = settings.InitialLookbackHours
	}
	effLookbackHours := effectiveLookbackHours(lookbackHours, settings.DoneRetentionDays)

	now := nowMs()
	defaultSince := now - int64(effLookbackHours)*msPerHour
	if defaultSince < 0 {
		defaultSince = 0
	}

	type syncJob struct {
		channel    store.Channel
		sinceMs    int64
		remoteLast int64
	}
	jobs := make([]syncJob, 0)
	for _, rch := range remoteChannels {
		if rch == nil || rch.Id == "" {
			continue
		}
		stCh := store.Channel{
			ID:          rch.Id,
			TeamID:      rch.TeamId,
			TeamName:    teamMap[rch.TeamId],
			Type:        string(rch.Type),
			Name:        rch.Name,
			DisplayName: rch.DisplayName,
			LastPostAt:  rch.LastPostAt,
		}
		_ = m.db.UpsertChannel(stCh)

		localWM := localMap[rch.Id].WatermarkTS
		if rch.LastPostAt == 0 || rch.LastPostAt <= localWM {
			continue
		}
		since := defaultSince
		if localWM > 0 {
			since = localWM
		}
		jobs = append(jobs, syncJob{
			channel:    stCh,
			sinceMs:    since,
			remoteLast: rch.LastPostAt,
		})
	}

	type fetchBatch struct {
		channel    store.Channel
		posts      []*model.Post
		remoteLast int64
		skipped    bool
	}
	batches := make([]fetchBatch, len(jobs))

	fetchCtx, cancelFetch := context.WithCancel(ctx)
	defer cancelFetch()

	sem := make(chan struct{}, backfillConcurrency)
	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)

	for i, job := range jobs {
		wg.Add(1)
		go func(idx int, j syncJob) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-fetchCtx.Done():
				batches[idx].skipped = true
				return
			}
			defer func() { <-sem }()

			postList, fetchErr := client.GetChannelPostsSince(fetchCtx, j.channel.ID, j.sinceMs)
			if fetchErr != nil {
				if isSkippableResourceError(fetchErr) {
					log.Printf("[WARN] sync: skipping channel %s: %s", j.channel.ID, mm.SanitizeSecret(fetchErr.Error()))
					batches[idx].skipped = true
					return
				}
				errMu.Lock()
				var newAuth *mm.AuthError
				var prevAuth *mm.AuthError
				if firstErr == nil || (errors.As(fetchErr, &newAuth) && !errors.As(firstErr, &prevAuth)) {
					firstErr = fetchErr
				}
				cancelFetch()
				errMu.Unlock()
				batches[idx].skipped = true
				return
			}
			batches[idx] = fetchBatch{
				channel:    j.channel,
				posts:      mm.ExtractSortedPosts(postList),
				remoteLast: j.remoteLast,
			}
		}(i, job)
	}
	wg.Wait()

	if firstErr != nil {
		return m.handleSyncError(ctx, gen, firstErr)
	}

	syncedChannels := 0
	updatedItems := repairedLinks
	for _, batch := range batches {
		if batch.skipped {
			continue
		}
		syncedChannels++
		ch := batch.channel
		maxTS := batch.remoteLast
		for _, post := range batch.posts {
			m.cachePost(post)
			sender, sErr := m.getSender(ctx, client, post.UserId, "")
			if sErr != nil {
				return m.handleSyncError(ctx, gen, sErr)
			}
			res, pErr := eng.ProcessPost(post, &ch, sender, nil, false)
			if pErr != nil {
				log.Printf("[ERROR] sync: process_post %s failed: %s", post.Id, mm.SanitizeSecret(pErr.Error()))
				continue
			}
			if _, fErr := m.enrichStoredPostFiles(ctx, client, post, res); fErr != nil {
				return m.handleSyncError(ctx, gen, fErr)
			}
			if res != nil {
				updatedItems++
			}
			postTS := post.CreateAt
			if post.UpdateAt > postTS {
				postTS = post.UpdateAt
			}
			if postTS > maxTS {
				maxTS = postTS
			}
		}
		_ = m.db.UpdateChannelWatermark(ch.ID, maxTS)
	}

	maintChanged, mErr := eng.RunMaintenanceTick(nowMs())
	if mErr == nil {
		updatedItems += maintChanged
	}

	syncTS := nowMs()
	m.stateMu.Lock()
	if m.generation == gen {
		m.lastSyncAt = &syncTS
		m.needsInitialSync = false
		if m.state == "error" {
			m.errMsg = nil
		}
	}
	m.stateMu.Unlock()

	result := SyncResult{
		OK:             true,
		SyncedChannels: syncedChannels,
		UpdatedItems:   updatedItems,
	}
	if updatedItems > 0 {
		m.emitChange(map[string]any{
			"type":          "refresh",
			"reason":        "sync",
			"updated_items": updatedItems,
			"sync":          m.Status(),
		})
	}
	return result
}

func (m *Manager) handleSyncError(ctx context.Context, gen uint64, err error) SyncResult {
	if ctx.Err() != nil {
		return SyncResult{OK: false, Error: ctx.Err().Error()}
	}
	var authErr *mm.AuthError
	if errors.As(err, &authErr) {
		msg := mm.SanitizeSecret(authErr.Error())
		log.Printf("[ERROR] sync: auth error: %s", msg)
		if m.setStatusForGen(gen, "auth_error", &msg) {
			m.emitChange(map[string]any{"type": "status", "sync": m.Status()})
		}
		return SyncResult{OK: false, Error: msg}
	}
	msg := mm.SanitizeSecret(err.Error())
	log.Printf("[ERROR] sync: sync failed: %s", msg)
	m.stateMu.Lock()
	changed := m.generation == gen
	if changed {
		m.errMsg = &msg
	}
	m.stateMu.Unlock()
	if changed {
		m.emitChange(map[string]any{"type": "status", "sync": m.Status()})
	}
	return SyncResult{OK: false, Error: msg}
}

// Backfill re-scans channels over the requested lookback window (capped by done_retention_days
// when > 0) using engine.BackfillPost so historical replays never reopen done items or inflate
// unread counts and stored channel watermarks are never lowered.
func (m *Manager) Backfill(ctx context.Context, hours int) (*SyncResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if hours < 0 || hours > 720 {
		return nil, ErrInvalidBackfillHours
	}

	settings := m.settingsStore.Load()
	reqHours := hours
	if reqHours == 0 {
		reqHours = settings.InitialLookbackHours
	}
	effHours := effectiveLookbackHours(reqHours, settings.DoneRetentionDays)

	if m.demoMode {
		return &SyncResult{
			OK:   true,
			Mode: "backfill",
		}, nil
	}

	m.stateMu.RLock()
	configured := m.conn.IsConfigured()
	client := m.client
	gen := m.generation
	m.stateMu.RUnlock()

	if !configured || client == nil {
		return nil, ErrNotConnected
	}

	m.syncMu.Lock()
	defer m.syncMu.Unlock()

	handleErr := func(err error) (*SyncResult, error) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var authErr *mm.AuthError
		if errors.As(err, &authErr) {
			msg := mm.SanitizeSecret(authErr.Error())
			log.Printf("[ERROR] sync: backfill auth error: %s", msg)
			if m.setStatusForGen(gen, "auth_error", &msg) {
				m.emitChange(map[string]any{"type": "status", "sync": m.Status()})
			}
			return nil, err
		}
		log.Printf("[ERROR] sync: backfill failed: %s", mm.SanitizeSecret(err.Error()))
		return nil, err
	}

	eng, err := m.ensureBootstrapped(ctx, client)
	if err != nil {
		return handleErr(err)
	}

	teams, err := client.GetTeams(ctx)
	if err != nil {
		return handleErr(err)
	}

	teamMap := make(map[string]string, len(teams))
	for _, t := range teams {
		if t != nil && t.Id != "" {
			teamMap[t.Id] = t.Name
		}
	}
	m.stateMu.Lock()
	m.teamNames = teamMap
	m.stateMu.Unlock()

	if dt := firstTeamName(teams); dt != "" {
		m.applyDefaultTeam(dt, eng)
	}

	if err := m.seedTrackedThreads(ctx, client, teams); err != nil {
		return handleErr(err)
	}

	remoteChannels, err := m.fetchAllChannels(ctx, client, teams)
	if err != nil {
		return handleErr(err)
	}

	localList, err := m.db.ListChannels()
	if err != nil {
		return handleErr(err)
	}
	localMap := make(map[string]store.Channel, len(localList))
	for _, ch := range localList {
		localMap[ch.ID] = ch
	}

	now := nowMs()
	windowStart := now - int64(effHours)*msPerHour
	if windowStart < 0 {
		windowStart = 0
	}

	type backfillJob struct {
		channel    store.Channel
		sinceMs    int64
		remoteLast int64
	}
	jobs := make([]backfillJob, 0, len(remoteChannels))
	for _, rch := range remoteChannels {
		if rch == nil || rch.Id == "" {
			continue
		}
		stCh := store.Channel{
			ID:          rch.Id,
			TeamID:      rch.TeamId,
			TeamName:    teamMap[rch.TeamId],
			Type:        string(rch.Type),
			Name:        rch.Name,
			DisplayName: rch.DisplayName,
			LastPostAt:  rch.LastPostAt,
		}
		_ = m.db.UpsertChannel(stCh)

		if rch.LastPostAt == 0 {
			continue
		}
		localWM := localMap[rch.Id].WatermarkTS
		since := windowStart
		if localWM > 0 && localWM < windowStart {
			since = localWM
		}
		jobs = append(jobs, backfillJob{
			channel:    stCh,
			sinceMs:    since,
			remoteLast: rch.LastPostAt,
		})
	}

	type fetchBatch struct {
		channel    store.Channel
		posts      []*model.Post
		remoteLast int64
		skipped    bool
	}
	batches := make([]fetchBatch, len(jobs))

	fetchCtx, cancelFetch := context.WithCancel(ctx)
	defer cancelFetch()

	sem := make(chan struct{}, backfillConcurrency)
	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)

	for i, job := range jobs {
		wg.Add(1)
		go func(idx int, j backfillJob) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-fetchCtx.Done():
				batches[idx].skipped = true
				return
			}
			defer func() { <-sem }()

			postList, fetchErr := client.GetChannelPostsSince(fetchCtx, j.channel.ID, j.sinceMs)
			if fetchErr != nil {
				if isSkippableResourceError(fetchErr) {
					log.Printf("[WARN] sync: backfill skipping channel %s: %s", j.channel.ID, mm.SanitizeSecret(fetchErr.Error()))
					batches[idx].skipped = true
					return
				}
				errMu.Lock()
				var newAuth *mm.AuthError
				var prevAuth *mm.AuthError
				if firstErr == nil || (errors.As(fetchErr, &newAuth) && !errors.As(firstErr, &prevAuth)) {
					firstErr = fetchErr
				}
				cancelFetch()
				errMu.Unlock()
				batches[idx].skipped = true
				return
			}
			batches[idx] = fetchBatch{
				channel:    j.channel,
				posts:      mm.ExtractSortedPosts(postList),
				remoteLast: j.remoteLast,
			}
		}(i, job)
	}
	wg.Wait()

	if firstErr != nil {
		return handleErr(firstErr)
	}

	syncedChannels := 0
	updatedItems := 0
	for _, batch := range batches {
		if batch.skipped {
			continue
		}
		syncedChannels++
		ch := batch.channel
		maxTS := batch.remoteLast
		for _, post := range batch.posts {
			m.cachePost(post)
			sender, sErr := m.getSender(ctx, client, post.UserId, "")
			if sErr != nil {
				return handleErr(sErr)
			}
			res, pErr := eng.BackfillPost(post, &ch, sender, nil)
			if pErr != nil {
				log.Printf("[ERROR] sync: backfill_post %s failed: %s", post.Id, mm.SanitizeSecret(pErr.Error()))
				continue
			}
			if _, fErr := m.enrichStoredPostFiles(ctx, client, post, res); fErr != nil {
				return handleErr(fErr)
			}
			if res != nil {
				updatedItems++
			}
			postTS := post.CreateAt
			if post.UpdateAt > postTS {
				postTS = post.UpdateAt
			}
			if postTS > maxTS {
				maxTS = postTS
			}
		}
		// UpdateChannelWatermark uses monotonic MAX, so stored watermarks are never lowered.
		if maxTS > 0 {
			_ = m.db.UpdateChannelWatermark(ch.ID, maxTS)
		}
	}

	syncTS := nowMs()
	m.stateMu.Lock()
	if m.generation == gen {
		m.lastSyncAt = &syncTS
	}
	m.stateMu.Unlock()

	result := &SyncResult{
		OK:             true,
		Mode:           "backfill",
		SyncedChannels: syncedChannels,
		UpdatedItems:   updatedItems,
	}
	m.emitChange(map[string]any{
		"type":          "refresh",
		"reason":        "backfill",
		"updated_items": updatedItems,
		"sync":          m.Status(),
	})
	return result, nil
}

func (m *Manager) cachePost(p *model.Post) {
	if p == nil || p.Id == "" {
		return
	}
	m.stateMu.Lock()
	m.recentPosts.Put(p)
	m.stateMu.Unlock()
}

func (m *Manager) getCachedPost(postID string) *model.Post {
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	return m.recentPosts.Get(postID)
}

// HandleWSResponse inspects a Mattermost WebSocket response frame for auth failures.
func (m *Manager) HandleWSResponse(resp *model.WebSocketResponse) error {
	if resp == nil || !strings.EqualFold(resp.Status, model.StatusFail) {
		return nil
	}
	if resp.Error == nil {
		return nil
	}
	errID := strings.ToLower(resp.Error.Id)
	errMsgLower := strings.ToLower(resp.Error.Message)
	status := resp.Error.StatusCode
	if status == http.StatusUnauthorized ||
		status == http.StatusForbidden ||
		strings.Contains(errID, "session") ||
		strings.Contains(errID, "auth") ||
		strings.Contains(errMsgLower, "invalid_or_expired_session") {
		if status == 0 {
			status = http.StatusUnauthorized
		}
		msg := mm.SanitizeSecret(strings.TrimSpace(resp.Error.Message))
		if msg == "" {
			msg = "WebSocket authentication failed"
		}
		return &mm.AuthError{
			StatusCode: status,
			Message:    fmt.Sprintf("WebSocket auth failed: %s", msg),
			Err:        resp.Error,
		}
	}
	return nil
}

// HandleWSEvent processes a single decoded Mattermost WebSocket event.
func (m *Manager) HandleWSEvent(ctx context.Context, event *model.WebSocketEvent) (*store.Item, error) {
	return m.handleWSEvent(ctx, event, 0, false)
}

func (m *Manager) handleWSEvent(ctx context.Context, event *model.WebSocketEvent, gen uint64, checkGen bool) (*store.Item, error) {
	if event == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	eventType := event.EventType()
	data := event.GetData()
	seq := event.GetSequence()

	if eventType == model.WebsocketEventHello {
		newConnID := stringField(data, "connection_id")

		m.stateMu.Lock()
		if checkGen && m.generation != gen {
			m.stateMu.Unlock()
			return nil, nil
		}
		connChanged := m.wsConnID != "" && newConnID != "" && newConnID != m.wsConnID
		if connChanged || m.wsConnID == "" {
			m.wsConnID = newConnID
			m.wsExpectedSeq = seq + 1
			m.hasExpectedSeq = true
		} else if !m.hasExpectedSeq {
			m.wsExpectedSeq = seq + 1
			m.hasExpectedSeq = true
		}
		needsSync := connChanged || m.needsInitialSync
		m.state = "connected"
		m.errMsg = nil
		m.stateMu.Unlock()

		m.emitChange(map[string]any{"type": "status", "sync": m.Status()})

		if needsSync {
			res := m.SyncNow(ctx)
			if st := m.Status(); st.State == "auth_error" {
				errText := res.Error
				if errText == "" && st.Error != nil {
					errText = *st.Error
				}
				return nil, &mm.AuthError{StatusCode: http.StatusUnauthorized, Message: errText}
			}
		}
		return nil, nil
	}

	// Detect dropped events (sequence number jump) and catch up via REST.
	m.stateMu.Lock()
	seqJumped := m.hasExpectedSeq && seq > m.wsExpectedSeq
	if !m.hasExpectedSeq || seq >= m.wsExpectedSeq {
		m.wsExpectedSeq = seq + 1
		m.hasExpectedSeq = true
	}
	m.stateMu.Unlock()

	if seqJumped {
		res := m.SyncNow(ctx)
		if st := m.Status(); st.State == "auth_error" {
			errText := res.Error
			if errText == "" && st.Error != nil {
				errText = *st.Error
			}
			return nil, &mm.AuthError{StatusCode: http.StatusUnauthorized, Message: errText}
		}
	}

	switch eventType {
	case model.WebsocketEventPosted, model.WebsocketEventPostEdited:
		m.syncMu.Lock()
		defer m.syncMu.Unlock()
		client, err := m.ensureClientLocked()
		if err != nil {
			return nil, err
		}
		eng, err := m.ensureBootstrapped(ctx, client)
		if err != nil {
			return nil, err
		}

		post := parsePostField(data["post"])
		if post == nil || post.Id == "" {
			return nil, nil
		}
		m.cachePost(post)

		mentions := parseMentionsField(data["mentions"])
		channelID := post.ChannelId
		ch, err := m.getChannel(ctx, client, channelID, data)
		if err != nil {
			return nil, err
		}
		sender, err := m.getSender(ctx, client, post.UserId, stringField(data, "sender_name"))
		if err != nil {
			return nil, err
		}

		m.stateMu.RLock()
		meID := ""
		if m.me != nil {
			meID = m.me.ID
		}
		notifyFn := m.onNotify
		m.stateMu.RUnlock()

		isMyHumanPost := post.UserId == meID && !engine.IsFromWebhook(post.Props)
		var prevItem *store.Item
		if notifyFn != nil && !isMyHumanPost {
			chType := ""
			if ch != nil {
				chType = ch.Type
			}
			if unitKey := engine.UnitKeyForPost(post, chType, channelID); unitKey != "" {
				prevItem, _ = m.db.GetItem(unitKey)
			}
		}

		updated, err := eng.ProcessPost(post, ch, sender, mentions, eventType == model.WebsocketEventPostEdited)
		if err != nil {
			return nil, err
		}
		if enrichedItem, fErr := m.enrichStoredPostFiles(ctx, client, post, updated); fErr != nil {
			return nil, fErr
		} else if enrichedItem != nil {
			updated = enrichedItem
		}

		postTS := post.CreateAt
		if post.UpdateAt > postTS {
			postTS = post.UpdateAt
		}
		if channelID != "" && postTS > 0 {
			_ = m.db.UpdateChannelWatermark(channelID, postTS)
		}

		if updated != nil {
			m.emitChange(map[string]any{
				"type":     "refresh",
				"reason":   string(eventType),
				"unit_key": updated.UnitKey,
				"sync":     m.Status(),
			})
			if notifyFn != nil && !isMyHumanPost && m.settingsStore.Load().NotificationsEnabled {
				nowActionable := updated.State == "reply" || (updated.State == "task" && updated.NeedsReply)
				wasActionable := prevItem != nil && (prevItem.State == "reply" || (prevItem.State == "task" && prevItem.NeedsReply))
				createdOrReopened := prevItem == nil || !wasActionable
				newMsgOnOpen := eventType == model.WebsocketEventPosted && prevItem != nil && post.Id != prevItem.LatestPostID
				if nowActionable && (createdOrReopened || newMsgOnOpen) {
					notifyFn(NotificationEvent{
						UnitKey:     updated.UnitKey,
						Title:       updated.Title,
						Body:        updated.Preview,
						ChannelName: updated.ChannelName,
						SenderName:  updated.SenderName,
						Priority:    updated.Priority,
						TriggerKind: updated.TriggerKind,
					})
				}
			}
		}
		return updated, nil

	case model.WebsocketEventPostDeleted:
		m.syncMu.Lock()
		defer m.syncMu.Unlock()
		post := parsePostField(data["post"])
		if post == nil || post.Id == "" {
			return nil, nil
		}
		storedMsg, gErr := m.db.GetMessage(post.Id)
		if gErr != nil || storedMsg == nil {
			return nil, nil
		}
		if dErr := m.db.DeleteMessage(post.Id); dErr != nil {
			return nil, dErr
		}
		var updated *store.Item
		if item, iErr := m.db.GetItem(storedMsg.UnitKey); iErr == nil && item != nil && item.LatestPostID == post.Id {
			remaining, rErr := m.db.ListMessages(storedMsg.UnitKey, maxThreadMessages)
			if rErr == nil {
				if len(remaining) > 0 {
					last := remaining[len(remaining)-1]
					updated, _ = m.db.UpdateItem(storedMsg.UnitKey, map[string]any{
						"latest_post_id": last.PostID,
						"preview":        engine.MakePostPreview(last.Text, last.Files, nil),
					})
				} else if (item.State == "reply" || item.State == "fyi") &&
					strings.TrimSpace(item.Note) == "" &&
					strings.TrimSpace(item.Tag) == "" &&
					item.DueAt == nil {
					updated, _ = m.db.UpdateItem(storedMsg.UnitKey, map[string]any{
						"state":        "done",
						"needs_reply":  false,
						"unread_count": 0,
					})
				}
			}
		}
		m.emitChange(map[string]any{
			"type":     "refresh",
			"reason":   string(eventType),
			"unit_key": storedMsg.UnitKey,
			"sync":     m.Status(),
		})
		return updated, nil

	case model.WebsocketEventReactionAdded, model.WebsocketEventReactionRemoved:
		m.syncMu.Lock()
		defer m.syncMu.Unlock()
		client, err := m.ensureClientLocked()
		if err != nil {
			return nil, err
		}
		eng, err := m.ensureBootstrapped(ctx, client)
		if err != nil {
			return nil, err
		}

		reaction := parseReactionField(data["reaction"])
		if reaction == nil || reaction.PostId == "" {
			return nil, nil
		}

		removed := eventType == model.WebsocketEventReactionRemoved
		emojiName := strings.ToLower(strings.Trim(strings.TrimSpace(reaction.EmojiName), ":"))
		if emojiName == "" {
			return nil, nil
		}

		m.stateMu.RLock()
		meID := ""
		if m.me != nil {
			meID = m.me.ID
		}
		m.stateMu.RUnlock()

		isMeReaction := meID != "" && reaction.UserId == meID

		// Update local stored message reactions for ANY user with zero REST calls.
		_, localFound, deltaErr := m.db.ApplyMessageReactionDelta(reaction.PostId, emojiName, isMeReaction, !removed)
		if deltaErr != nil {
			log.Printf("[WARN] sync: apply reaction delta on %s failed: %s", reaction.PostId, mm.SanitizeSecret(deltaErr.Error()))
		}
		localUnitKey := ""
		if localFound {
			if storedMsg, gErr := m.db.GetMessage(reaction.PostId); gErr == nil && storedMsg != nil {
				localUnitKey = storedMsg.UnitKey
			}
		}

		if !isMeReaction {
			if localFound {
				m.emitChange(map[string]any{
					"type":     "refresh",
					"reason":   string(eventType),
					"unit_key": localUnitKey,
					"sync":     m.Status(),
				})
			}
			return nil, nil
		}

		// Filter unconfigured emojis BEFORE making any REST calls (GetPost/GetChannel/GetUser).
		if !removed {
			rules := m.settingsStore.Load().EmojiRules
			matched := false
			for _, r := range rules {
				candEmoji := strings.ToLower(strings.Trim(strings.TrimSpace(r.Emoji), ":"))
				if candEmoji == "" {
					continue
				}
				if candEmoji == emojiName {
					matched = true
					break
				}
			}
			if !matched {
				if localFound {
					m.emitChange(map[string]any{
						"type":     "refresh",
						"reason":   string(eventType),
						"unit_key": localUnitKey,
						"sync":     m.Status(),
					})
				}
				return nil, nil
			}
		}

		var (
			post   = m.getCachedPost(reaction.PostId)
			ch     *store.Channel
			sender *engine.Sender
		)

		if !removed {
			if post == nil {
				fetched, err := client.GetPost(ctx, reaction.PostId)
				if err != nil {
					var authErr *mm.AuthError
					if errors.As(err, &authErr) {
						return nil, err
					}
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					log.Printf("[WARN] sync: skipping reaction post %s: %s", reaction.PostId, mm.SanitizeSecret(err.Error()))
					if localFound {
						m.emitChange(map[string]any{
							"type":     "refresh",
							"reason":   string(eventType),
							"unit_key": localUnitKey,
							"sync":     m.Status(),
						})
					}
					return nil, nil
				}
				post = fetched
				if post != nil {
					m.cachePost(post)
				}
			}
			if post != nil {
				if fErr := m.enrichPostFiles(ctx, client, post); fErr != nil {
					return nil, fErr
				}
				ch, err = m.getChannel(ctx, client, post.ChannelId, nil)
				if err != nil {
					return nil, err
				}
				s, err := m.getSender(ctx, client, post.UserId, "")
				if err != nil {
					return nil, err
				}
				sender = &s
			}
		}

		updated, err := eng.ProcessReaction(reaction, post, ch, sender, removed, 0)
		if err != nil {
			return nil, err
		}
		if !localFound && !removed && updated != nil {
			// Record the triggering reaction on a newly captured message (idempotent if already in Metadata).
			_, _, _ = m.db.ApplyMessageReactionDelta(reaction.PostId, emojiName, true, true)
		}
		if updated != nil {
			m.emitChange(map[string]any{
				"type":     "refresh",
				"reason":   string(eventType),
				"unit_key": updated.UnitKey,
				"sync":     m.Status(),
			})
		} else if localFound {
			m.emitChange(map[string]any{
				"type":     "refresh",
				"reason":   string(eventType),
				"unit_key": localUnitKey,
				"sync":     m.Status(),
			})
		}
		return updated, nil
	}

	return nil, nil
}

func (m *Manager) nextDemoTimestamp(minTS int64) int64 {
	now := nowMs()
	if now < minTS {
		now = minTS
	}
	m.stateMu.Lock()
	if now <= m.lastDemoReplyTS {
		now = m.lastDemoReplyTS + 1
	}
	m.lastDemoReplyTS = now
	m.stateMu.Unlock()
	return now
}

func (m *Manager) channelForItem(item *store.Item) *store.Channel {
	ch := &store.Channel{
		ID:          item.ChannelID,
		Type:        item.ChannelType,
		Name:        item.ChannelName,
		DisplayName: item.ChannelName,
		TeamName:    item.TeamName,
	}
	if item.ChannelID != "" {
		if cached, err := m.db.GetChannel(item.ChannelID); err == nil && cached != nil {
			merged := *cached
			if merged.Type == "" {
				merged.Type = item.ChannelType
			}
			if merged.DisplayName == "" {
				merged.DisplayName = item.ChannelName
			}
			if merged.Name == "" {
				merged.Name = item.ChannelName
			}
			if merged.TeamName == "" {
				merged.TeamName = item.TeamName
			}
			return &merged
		}
	}
	return ch
}

// ReplyToItem posts a direct reply to Mattermost (or simulates one in demo mode),
// runs it through the unified reply-rule engine immediately, and publishes an SSE refresh.
func (m *Manager) ReplyToItem(ctx context.Context, unitKey, text string) (*ReplyResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	unitKey = strings.TrimSpace(unitKey)
	msgText := strings.TrimSpace(text)
	if msgText == "" {
		return nil, errors.New("reply message cannot be empty")
	}

	item, err := m.db.GetItem(unitKey)
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, ErrNotFound
	}

	rootID := engine.ReplyTargetRootID(item)
	settings := m.settingsStore.Load()
	matchedRule, matchedToken, ruleMatched := engine.MatchReplyRule(msgText, settings.EmojiRules)
	matchedAction := ""
	if ruleMatched {
		matchedAction = matchedRule.Action
	} else {
		matchedToken = ""
	}

	if m.demoMode {
		ts := m.nextDemoTimestamp(item.LastActivityAt)
		post := &model.Post{
			Id:        fmt.Sprintf("demo-reply-%d", ts),
			UserId:    "demo-me",
			ChannelId: item.ChannelID,
			RootId:    rootID,
			Message:   msgText,
			CreateAt:  ts,
			UpdateAt:  ts,
		}

		m.stateMu.RLock()
		mmURL := m.conn.MMURL
		m.stateMu.RUnlock()
		if mmURL == "" {
			mmURL = "https://demo.mattermost.local"
		}
		demoEng := engine.New(m.db, m.settingsStore, mmURL, "demo-me", "me", "")
		demoEng.SetDefaultTeam("acme")

		ch := m.channelForItem(item)
		updated, err := demoEng.ProcessPost(
			post,
			ch,
			engine.Sender{ID: "demo-me", Username: "me", DisplayName: "Me"},
			nil,
			false,
		)
		if err != nil {
			return nil, err
		}
		if updated == nil {
			updated, err = m.db.GetItem(unitKey)
			if err != nil {
				return nil, err
			}
		}

		m.emitChange(map[string]any{
			"type":     "refresh",
			"reason":   "reply",
			"unit_key": unitKey,
			"sync":     m.Status(),
		})
		return &ReplyResult{
			Item:          updated,
			PostID:        post.Id,
			MatchedAction: matchedAction,
			MatchedToken:  matchedToken,
		}, nil
	}

	m.stateMu.RLock()
	configured := m.conn.IsConfigured()
	client := m.client
	eng := m.engine
	me := m.me
	m.stateMu.RUnlock()

	if !configured || client == nil || eng == nil {
		return nil, ErrNotConnected
	}

	created, err := client.CreatePost(ctx, &model.Post{
		ChannelId: item.ChannelID,
		RootId:    rootID,
		Message:   msgText,
	})
	if err != nil {
		return nil, err
	}
	if created == nil {
		return nil, &mm.MattermostError{Message: "empty post response from CreatePost"}
	}
	if created.UserId == "" && me != nil {
		created.UserId = me.ID
	}
	if created.ChannelId == "" {
		created.ChannelId = item.ChannelID
	}
	if created.RootId == "" && rootID != "" {
		created.RootId = rootID
	}
	if created.Message == "" {
		created.Message = msgText
	}
	if created.CreateAt == 0 {
		created.CreateAt = nowMs()
	}

	m.cachePost(created)

	fallbackData := map[string]any{
		"channel_type":         item.ChannelType,
		"channel_name":         item.ChannelName,
		"channel_display_name": item.ChannelName,
		"team_name":            item.TeamName,
	}
	resolvedCh, chErr := m.getChannel(ctx, client, created.ChannelId, fallbackData)
	if chErr != nil {
		return nil, chErr
	}
	if resolvedCh == nil {
		resolvedCh = m.channelForItem(item)
	} else {
		chCopy := *resolvedCh
		if chCopy.Type == "" {
			chCopy.Type = item.ChannelType
		}
		if chCopy.DisplayName == "" {
			chCopy.DisplayName = item.ChannelName
		}
		if chCopy.TeamName == "" {
			chCopy.TeamName = item.TeamName
		}
		resolvedCh = &chCopy
	}

	meSender := engine.Sender{ID: created.UserId}
	if me != nil {
		meSender.ID = me.ID
		meSender.Username = me.Username
		meSender.DisplayName = me.DisplayName
	}

	m.syncMu.Lock()
	updated, err := eng.ProcessPost(created, resolvedCh, meSender, nil, false)
	if err != nil {
		m.syncMu.Unlock()
		return nil, err
	}
	if created.ChannelId != "" && created.CreateAt > 0 {
		_ = m.db.UpdateChannelWatermark(created.ChannelId, created.CreateAt)
	}
	if updated == nil {
		updated, err = m.db.GetItem(unitKey)
		if err != nil {
			m.syncMu.Unlock()
			return nil, err
		}
	}
	m.syncMu.Unlock()

	m.emitChange(map[string]any{
		"type":     "refresh",
		"reason":   "reply",
		"unit_key": unitKey,
		"sync":     m.Status(),
	})
	return &ReplyResult{
		Item:          updated,
		PostID:        created.Id,
		MatchedAction: matchedAction,
		MatchedToken:  matchedToken,
	}, nil
}

func (m *Manager) enrichPostFiles(ctx context.Context, client mm.API, post *model.Post) error {
	if post == nil || post.Id == "" || len(post.FileIds) == 0 {
		return nil
	}
	if post.Metadata != nil && len(post.Metadata.Files) > 0 {
		return nil
	}
	infos, err := client.GetFileInfosForPost(ctx, post.Id)
	if err != nil {
		var authErr *mm.AuthError
		if errors.As(err, &authErr) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		log.Printf("[WARN] sync: GetFileInfosForPost(%s) skipped: %s", post.Id, mm.SanitizeSecret(err.Error()))
		return nil
	}
	if len(infos) > 0 {
		if post.Metadata == nil {
			post.Metadata = &model.PostMetadata{}
		}
		post.Metadata.Files = infos
	}
	return nil
}

func sortedIDsSig(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	clean := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		clean = append(clean, id)
	}
	if len(clean) == 0 {
		return ""
	}
	sort.Strings(clean)
	return strings.Join(clean, ",")
}

func storedFilesSig(files []store.FileAttachment) string {
	if len(files) == 0 {
		return ""
	}
	ids := make([]string, 0, len(files))
	for _, f := range files {
		if id := strings.TrimSpace(f.ID); id != "" {
			ids = append(ids, id)
		}
	}
	return sortedIDsSig(ids)
}

func modelFilesSig(files []*model.FileInfo) string {
	if len(files) == 0 {
		return ""
	}
	ids := make([]string, 0, len(files))
	for _, f := range files {
		if f != nil && f.DeleteAt == 0 {
			if id := strings.TrimSpace(f.Id); id != "" {
				ids = append(ids, id)
			}
		}
	}
	return sortedIDsSig(ids)
}

func (m *Manager) enrichStoredPostFiles(ctx context.Context, client mm.API, post *model.Post, updated *store.Item) (*store.Item, error) {
	if post == nil || post.Id == "" {
		return updated, nil
	}
	stored, err := m.db.GetMessage(post.Id)
	if err != nil || stored == nil {
		return updated, nil
	}

	wantSig := sortedIDsSig(post.FileIds)
	storedSig := storedFilesSig(stored.Files)

	// If an edit removed all attachments from a stored message, clear stale file records locally.
	if wantSig == "" {
		if storedSig != "" {
			if err := m.db.UpdateMessageFiles(post.Id, nil); err != nil {
				log.Printf("[WARN] sync: UpdateMessageFiles(%s) clear failed: %s", post.Id, mm.SanitizeSecret(err.Error()))
				return updated, nil
			}
		}
		m.stateMu.Lock()
		delete(m.fileFetchSig, post.Id)
		m.stateMu.Unlock()
		return updated, nil
	}

	if storedSig == wantSig {
		return updated, nil
	}

	// Avoid infinite re-fetch when Mattermost reports deleted files (DeleteAt > 0) for the same FileIds set.
	m.stateMu.RLock()
	prevSig := m.fileFetchSig[post.Id]
	m.stateMu.RUnlock()
	if prevSig == wantSig {
		return updated, nil
	}

	var rawFiles []*model.FileInfo
	if post.Metadata != nil && modelFilesSig(post.Metadata.Files) == wantSig {
		rawFiles = post.Metadata.Files
	} else {
		// Clear stale Metadata.Files (if any) so enrichPostFiles fetches authoritative info for the new FileIds.
		if post.Metadata != nil && len(post.Metadata.Files) > 0 {
			post.Metadata.Files = nil
		}
		if err := m.enrichPostFiles(ctx, client, post); err != nil {
			return updated, err
		}
		if post.Metadata != nil {
			rawFiles = post.Metadata.Files
		}
	}

	files := engine.FilesFromModel(rawFiles)
	if err := m.db.UpdateMessageFiles(post.Id, files); err != nil {
		log.Printf("[WARN] sync: UpdateMessageFiles(%s) failed: %s", post.Id, mm.SanitizeSecret(err.Error()))
		return updated, nil
	}
	m.stateMu.Lock()
	if len(m.fileFetchSig) >= 2048 {
		m.fileFetchSig = make(map[string]string)
	}
	m.fileFetchSig[post.Id] = wantSig
	m.stateMu.Unlock()
	// Only replace preview with file placeholder when the post has neither message text nor attachment text.
	if updated != nil && len(files) > 0 && strings.TrimSpace(engine.EffectivePostText(post)) == "" && updated.LatestPostID == post.Id {
		preview := engine.MakePostPreview("", files, post.FileIds)
		if refreshed, uErr := m.db.UpdateItem(updated.UnitKey, map[string]any{"preview": preview}); uErr == nil && refreshed != nil {
			updated = refreshed
		}
	}
	return updated, nil
}

func (m *Manager) enrichPostMetadata(ctx context.Context, client mm.API, post *model.Post, meID string, allowReactionFallback bool, rxBudget *int) ([]store.FileAttachment, []store.MessageReaction, bool, error) {
	if post == nil {
		return nil, nil, false, nil
	}
	hadMetadata := post.Metadata != nil
	if err := m.enrichPostFiles(ctx, client, post); err != nil {
		return nil, nil, false, err
	}
	var files []store.FileAttachment
	if post.Metadata != nil {
		files = engine.FilesFromModel(post.Metadata.Files)
	}

	if hadMetadata {
		return files, engine.ReactionsFromModel(post.Metadata.Reactions, meID), true, nil
	}
	if !allowReactionFallback || (rxBudget != nil && *rxBudget <= 0) {
		return files, nil, false, nil
	}
	if rxBudget != nil {
		*rxBudget--
	}

	rx, err := client.GetReactions(ctx, post.Id)
	if err != nil {
		var authErr *mm.AuthError
		if errors.As(err, &authErr) {
			return nil, nil, false, err
		}
		if ctx.Err() != nil {
			return nil, nil, false, ctx.Err()
		}
		log.Printf("[WARN] sync: GetReactions(%s) skipped: %s", post.Id, mm.SanitizeSecret(err.Error()))
		return files, nil, false, nil
	}
	return files, engine.ReactionsFromModel(rx, meID), true, nil
}

func (m *Manager) postToMessage(ctx context.Context, client mm.API, p *model.Post, unitKey, meID, meDisplay string, isContext bool, allowReactionFallback bool, rxBudget *int) (store.Message, bool, error) {
	isMe := meID != "" && p.UserId == meID && !engine.IsFromWebhook(p.Props)
	senderName := engine.WebhookOverrideUsername(p.Props)
	if senderName == "" {
		if isMe && meDisplay != "" {
			senderName = meDisplay
		} else {
			sender, sErr := m.getSender(ctx, client, p.UserId, "")
			if sErr != nil {
				return store.Message{}, false, sErr
			}
			senderName = strings.TrimSpace(sender.DisplayName)
			if senderName == "" {
				senderName = strings.TrimSpace(sender.Username)
			}
			if senderName == "" {
				senderName = p.UserId
			}
		}
	}
	createAt := p.CreateAt
	if createAt == 0 {
		createAt = nowMs()
	}
	files, reactions, gotReactions, err := m.enrichPostMetadata(ctx, client, p, meID, allowReactionFallback, rxBudget)
	if err != nil {
		return store.Message{}, false, err
	}
	return store.Message{
		PostID:     p.Id,
		UnitKey:    unitKey,
		SenderID:   p.UserId,
		SenderName: senderName,
		Text:       engine.EffectivePostText(p),
		CreateAt:   createAt,
		IsMe:       isMe,
		Files:      files,
		Reactions:  reactions,
		IsContext:  isContext,
	}, gotReactions, nil
}

// selectFallbackReactionIDs picks up to budget posts lacking Metadata to enrich via
// fallback GetReactions, prioritizing focalPostID first, then newest posts with HasReactions,
// then newest remaining posts so old thread posts never starve the focal message.
func selectFallbackReactionIDs(posts []*model.Post, focalPostID string, budget int) map[string]struct{} {
	selected := make(map[string]struct{})
	if budget <= 0 || len(posts) == 0 {
		return selected
	}
	if focalPostID != "" {
		for _, p := range posts {
			if p != nil && p.Id == focalPostID && p.Metadata == nil {
				selected[p.Id] = struct{}{}
				break
			}
		}
	}
	for i := len(posts) - 1; i >= 0 && len(selected) < budget; i-- {
		p := posts[i]
		if p == nil || p.Id == "" || p.Metadata != nil || !p.HasReactions {
			continue
		}
		selected[p.Id] = struct{}{}
	}
	for i := len(posts) - 1; i >= 0 && len(selected) < budget; i-- {
		p := posts[i]
		if p == nil || p.Id == "" || p.Metadata != nil {
			continue
		}
		selected[p.Id] = struct{}{}
	}
	return selected
}

// LoadContext loads either the full thread or surrounding channel context for an inbox item.
// mode may be ""/"auto", "thread", or "channel".
func (m *Manager) LoadContext(ctx context.Context, unitKey, mode string) (*ContextResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	unitKey = strings.TrimSpace(unitKey)
	mode = strings.ToLower(strings.TrimSpace(mode))
	switch mode {
	case "", "auto", "thread", "channel":
	default:
		return nil, fmt.Errorf("invalid context mode: %q", mode)
	}

	item, err := m.db.GetItem(unitKey)
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, ErrNotFound
	}

	if m.demoMode {
		stored, err := m.db.ListMessages(unitKey, maxThreadMessages)
		if err != nil {
			return nil, err
		}
		focalPostID := strings.TrimSpace(item.LatestPostID)
		if focalPostID == "" {
			focalPostID = strings.TrimSpace(item.RootID)
		}
		if focalPostID == "" && len(stored) > 0 {
			focalPostID = stored[len(stored)-1].PostID
		}

		wantChannel := mode == "channel" ||
			((mode == "" || mode == "auto") && strings.TrimSpace(item.RootID) == "" && len(stored) <= 1)
		if !wantChannel {
			return &ContextResult{
				Messages:    stored,
				Mode:        "thread",
				FocalPostID: focalPostID,
				Count:       len(stored),
			}, nil
		}

		baseTS := item.TriggerAt
		lastTS := item.LastActivityAt
		if len(stored) > 0 {
			baseTS = stored[0].CreateAt
			lastTS = stored[len(stored)-1].CreateAt
		}
		if baseTS == 0 {
			baseTS = nowMs()
		}
		if lastTS < baseTS {
			lastTS = baseTS
		}
		const minute int64 = 60_000
		chLabel := item.ChannelName
		if chLabel == "" {
			chLabel = "channel"
		}
		merged := make([]store.Message, 0, len(stored)+3)
		merged = append(merged,
			store.Message{
				PostID:     "demo-ctx-before-1-" + focalPostID,
				UnitKey:    unitKey,
				SenderID:   "u-alex",
				SenderName: "Alex Rivera",
				Text:       fmt.Sprintf("Heads up in #%s: staging metrics finished soaking after the config refresh.", chLabel),
				CreateAt:   baseTS - 8*minute,
				IsContext:  true,
			},
			store.Message{
				PostID:     "demo-ctx-before-2-" + focalPostID,
				UnitKey:    unitKey,
				SenderID:   "u-alice",
				SenderName: "Alice Wang",
				Text:       "Confirmed on dashboards — ready for the next announcement here.",
				CreateAt:   baseTS - 3*minute,
				IsContext:  true,
			},
		)
		merged = append(merged, stored...)
		merged = append(merged, store.Message{
			PostID:     "demo-ctx-after-1-" + focalPostID,
			UnitKey:    unitKey,
			SenderID:   "u-bob",
			SenderName: "Bob Smith",
			Text:       "Noted, I'll track the follow-up window on my side as well.",
			CreateAt:   lastTS + 4*minute,
			IsContext:  true,
		})
		return &ContextResult{
			Messages:    merged,
			Mode:        "channel",
			FocalPostID: focalPostID,
			Count:       len(merged),
		}, nil
	}

	m.stateMu.RLock()
	configured := m.conn.IsConfigured()
	client := m.client
	eng := m.engine
	me := m.me
	m.stateMu.RUnlock()

	if !configured || client == nil || eng == nil {
		return nil, ErrNotConnected
	}

	targetPostID := strings.TrimSpace(item.RootID)
	if targetPostID == "" {
		targetPostID = strings.TrimSpace(item.LatestPostID)
	}
	focalPostID := strings.TrimSpace(item.LatestPostID)
	if focalPostID == "" {
		focalPostID = targetPostID
	}
	if targetPostID == "" {
		stored, err := m.db.ListMessages(unitKey, maxThreadMessages)
		if err != nil {
			return nil, err
		}
		return &ContextResult{
			Messages:    stored,
			Mode:        "thread",
			FocalPostID: "",
			Count:       len(stored),
		}, nil
	}

	postList, err := client.GetPostThread(ctx, targetPostID)
	if err != nil {
		if isSkippableResourceError(err) {
			log.Printf("[WARN] sync: LoadContext(%s, post=%s) skipped: %s", unitKey, targetPostID, mm.SanitizeSecret(err.Error()))
		}
		return nil, err
	}

	allPosts := mm.ExtractSortedPosts(postList)
	filtered := make([]*model.Post, 0, len(allPosts))
	for _, p := range allPosts {
		if p == nil || p.Id == "" || engine.IsIgnoredPostType(p.Type) || p.DeleteAt > 0 {
			continue
		}
		filtered = append(filtered, p)
	}
	if len(filtered) > maxThreadMessages {
		filtered = filtered[len(filtered)-maxThreadMessages:]
	}

	meID := ""
	meDisplay := ""
	if me != nil {
		meID = me.ID
		meDisplay = strings.TrimSpace(me.DisplayName)
		if meDisplay == "" {
			meDisplay = strings.TrimSpace(me.Username)
		}
	}

	// Compute wantChannel in one place and fetch surrounding channel posts up front when needed
	// so we reserve fallback reaction budget only for actual surrounding posts lacking Metadata.
	channelID := strings.TrimSpace(item.ChannelID)
	wantChannel := false
	if channelID != "" && focalPostID != "" {
		if mode == "channel" {
			wantChannel = true
		} else if (mode == "" || mode == "auto") && strings.TrimSpace(item.RootID) == "" && len(filtered) <= 1 {
			storedBefore, _ := m.db.ListMessages(unitKey, 2)
			distinct := make(map[string]struct{}, len(filtered)+len(storedBefore))
			for _, p := range filtered {
				distinct[p.Id] = struct{}{}
			}
			for _, sm := range storedBefore {
				distinct[sm.PostID] = struct{}{}
			}
			wantChannel = len(distinct) <= 1
		}
	}

	var surroundingPosts []*model.Post
	if wantChannel {
		inThread := make(map[string]struct{}, len(filtered))
		for _, p := range filtered {
			inThread[p.Id] = struct{}{}
		}
		if storedBefore, lErr := m.db.ListMessages(unitKey, maxThreadMessages); lErr == nil {
			for _, sm := range storedBefore {
				inThread[sm.PostID] = struct{}{}
			}
		}
		seenCtx := make(map[string]struct{})
		surroundingPosts = make([]*model.Post, 0, 10)

		appendContextList := func(pl *model.PostList) {
			for _, p := range mm.ExtractSortedPosts(pl) {
				if p == nil || p.Id == "" || engine.IsIgnoredPostType(p.Type) || p.DeleteAt > 0 {
					continue
				}
				if _, ok := inThread[p.Id]; ok {
					continue
				}
				if _, dup := seenCtx[p.Id]; dup {
					continue
				}
				seenCtx[p.Id] = struct{}{}
				surroundingPosts = append(surroundingPosts, p)
			}
		}

		beforeList, bErr := client.GetPostsBefore(ctx, channelID, focalPostID, 0, 5)
		if bErr != nil {
			var authErr *mm.AuthError
			if errors.As(bErr, &authErr) || ctx.Err() != nil {
				return nil, bErr
			}
			log.Printf("[WARN] sync: LoadContext GetPostsBefore(%s, %s) skipped: %s", channelID, focalPostID, mm.SanitizeSecret(bErr.Error()))
		} else {
			appendContextList(beforeList)
		}

		afterList, aErr := client.GetPostsAfter(ctx, channelID, focalPostID, 0, 5)
		if aErr != nil {
			var authErr *mm.AuthError
			if errors.As(aErr, &authErr) || ctx.Err() != nil {
				return nil, aErr
			}
			log.Printf("[WARN] sync: LoadContext GetPostsAfter(%s, %s) skipped: %s", channelID, focalPostID, mm.SanitizeSecret(aErr.Error()))
		} else {
			appendContextList(afterList)
		}
	}

	rxBudget := maxFallbackReactionFetches
	ctxNeedRx := 0
	for _, p := range surroundingPosts {
		if p != nil && p.Metadata == nil {
			ctxNeedRx++
		}
	}
	if ctxNeedRx > 10 {
		ctxNeedRx = 10
	}
	threadRxBudget := rxBudget - ctxNeedRx
	if threadRxBudget < 1 {
		threadRxBudget = 1
	}
	fallbackRxIDs := selectFallbackReactionIDs(filtered, focalPostID, threadRxBudget)

	for _, p := range filtered {
		m.cachePost(p)
		_, allowRxFallback := fallbackRxIDs[p.Id]
		msg, gotReactions, mErr := m.postToMessage(ctx, client, p, unitKey, meID, meDisplay, false, allowRxFallback, &rxBudget)
		if mErr != nil {
			return nil, mErr
		}
		if err := m.db.AddMessage(msg); err != nil {
			return nil, err
		}
		if gotReactions && len(msg.Reactions) == 0 {
			if err := m.db.UpdateMessageReactions(msg.PostID, nil); err != nil {
				return nil, err
			}
		}
	}

	threadMsgs, err := m.db.ListMessages(unitKey, maxThreadMessages)
	if err != nil {
		return nil, err
	}

	if wantChannel {
		merged := make([]store.Message, 0, len(threadMsgs)+len(surroundingPosts))
		merged = append(merged, threadMsgs...)
		for _, p := range surroundingPosts {
			m.cachePost(p)
			ctxMsg, _, mErr := m.postToMessage(ctx, client, p, unitKey, meID, meDisplay, true, true, &rxBudget)
			if mErr != nil {
				return nil, mErr
			}
			merged = append(merged, ctxMsg)
		}

		sort.Slice(merged, func(i, j int) bool {
			if merged[i].CreateAt != merged[j].CreateAt {
				return merged[i].CreateAt < merged[j].CreateAt
			}
			return merged[i].PostID < merged[j].PostID
		})

		m.emitChange(map[string]any{
			"type":     "refresh",
			"reason":   "load_thread",
			"unit_key": unitKey,
			"sync":     m.Status(),
		})
		return &ContextResult{
			Messages:    merged,
			Mode:        "channel",
			FocalPostID: focalPostID,
			Count:       len(merged),
		}, nil
	}

	m.emitChange(map[string]any{
		"type":     "refresh",
		"reason":   "load_thread",
		"unit_key": unitKey,
		"sync":     m.Status(),
	})
	return &ContextResult{
		Messages:    threadMsgs,
		Mode:        "thread",
		FocalPostID: focalPostID,
		Count:       len(threadMsgs),
	}, nil
}

// LoadFullThread fetches the full Mattermost thread for an item (up to the latest 200 non-system,
// non-deleted posts), persists them idempotently to SQLite, publishes an SSE refresh, and returns
// the stored messages sorted oldest-first.
func (m *Manager) LoadFullThread(ctx context.Context, unitKey string) ([]store.Message, error) {
	res, err := m.LoadContext(ctx, unitKey, "thread")
	if err != nil {
		return nil, err
	}
	return res.Messages, nil
}

// ToggleReaction adds or removes an emoji reaction on a message in an item (live or demo),
// persists the local delta idempotently, evaluates Trigger Rules synchronously, and emits SSE refresh.
func (m *Manager) ToggleReaction(ctx context.Context, unitKey, postID, emojiName string, add bool) (*ReactionResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	unitKey = strings.TrimSpace(unitKey)
	cleanEmoji, err := mm.NormalizeEmojiName(emojiName)
	if err != nil {
		return nil, err
	}

	item, err := m.db.GetItem(unitKey)
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, ErrNotFound
	}

	targetPostID := strings.TrimSpace(postID)
	if targetPostID == "" {
		targetPostID = strings.TrimSpace(item.LatestPostID)
	}
	if targetPostID == "" {
		targetPostID = strings.TrimSpace(item.RootID)
	}
	if targetPostID == "" {
		return nil, errors.New("item has no target post_id for reaction")
	}

	matchedAction := ""
	matchedToken := ""
	if add {
		settings := m.settingsStore.Load()
		for _, r := range settings.EmojiRules {
			cand := strings.ToLower(strings.Trim(strings.TrimSpace(r.Emoji), ":"))
			if cand != "" && cand == cleanEmoji {
				matchedAction = strings.ToLower(strings.TrimSpace(r.Action))
				matchedToken = ":" + cleanEmoji + ":"
				break
			}
		}
	}

	buildPostFromItem := func(storedMsg *store.Message) (*model.Post, *engine.Sender) {
		rootID := item.RootID
		if item.ChannelType == "D" || item.ChannelType == "G" {
			rootID = ""
		} else if rootID == "" && strings.HasPrefix(unitKey, "thread:") && targetPostID != strings.TrimPrefix(unitKey, "thread:") {
			rootID = strings.TrimPrefix(unitKey, "thread:")
		}
		if storedMsg != nil {
			return &model.Post{
				Id:        targetPostID,
				ChannelId: item.ChannelID,
				RootId:    rootID,
				UserId:    storedMsg.SenderID,
				Message:   storedMsg.Text,
				CreateAt:  storedMsg.CreateAt,
			}, &engine.Sender{ID: storedMsg.SenderID, DisplayName: storedMsg.SenderName}
		}
		return &model.Post{
			Id:        targetPostID,
			ChannelId: item.ChannelID,
			RootId:    rootID,
			UserId:    item.SenderID,
			Message:   item.Preview,
			CreateAt:  item.LastActivityAt,
		}, &engine.Sender{ID: item.SenderID, DisplayName: item.SenderName}
	}

	if m.demoMode {
		isDemoContext := strings.HasPrefix(targetPostID, "demo-ctx-")
		var (
			reactions []store.MessageReaction
			found     bool
		)
		if !isDemoContext {
			reactions, found, err = m.db.ApplyMessageReactionDelta(targetPostID, cleanEmoji, true, add)
			if err != nil {
				return nil, err
			}
			if !found {
				if add {
					reactions = []store.MessageReaction{{EmojiName: cleanEmoji, Count: 1, Me: true}}
				} else {
					reactions = []store.MessageReaction{}
				}
			}
		}

		var updated *store.Item
		if !isDemoContext && add && matchedAction != "" {
			m.stateMu.RLock()
			mmURL := m.conn.MMURL
			demoMeID := "u-me"
			if m.me != nil && m.me.ID != "" {
				demoMeID = m.me.ID
			}
			m.stateMu.RUnlock()
			if mmURL == "" {
				mmURL = "https://demo.mattermost.local"
			}
			demoEng := engine.New(m.db, m.settingsStore, mmURL, demoMeID, "me", "")
			demoEng.SetDefaultTeam("acme")

			storedMsg, _ := m.db.GetMessage(targetPostID)
			post, sender := buildPostFromItem(storedMsg)
			ch := m.channelForItem(item)
			rx := &model.Reaction{
				UserId:    demoMeID,
				PostId:    targetPostID,
				EmojiName: cleanEmoji,
				ChannelId: item.ChannelID,
				CreateAt:  nowMs(),
			}
			updated, err = demoEng.ProcessReaction(rx, post, ch, sender, !add, 0)
			if err != nil {
				return nil, err
			}
		}
		if updated == nil || updated.UnitKey != unitKey {
			matchedAction = ""
			matchedToken = ""
			updated, err = m.db.GetItem(unitKey)
			if err != nil {
				return nil, err
			}
		}

		m.emitChange(map[string]any{
			"type":     "refresh",
			"reason":   "reaction",
			"unit_key": unitKey,
			"sync":     m.Status(),
		})
		return &ReactionResult{
			Item:          updated,
			PostID:        targetPostID,
			EmojiName:     cleanEmoji,
			Added:         add,
			Reactions:     reactions,
			MatchedAction: matchedAction,
			MatchedToken:  matchedToken,
		}, nil
	}

	m.stateMu.RLock()
	configured := m.conn.IsConfigured()
	client := m.client
	eng := m.engine
	me := m.me
	m.stateMu.RUnlock()

	if !configured || client == nil || eng == nil || me == nil || me.ID == "" {
		return nil, ErrNotConnected
	}

	rx := &model.Reaction{
		UserId:    me.ID,
		PostId:    targetPostID,
		EmojiName: cleanEmoji,
		ChannelId: item.ChannelID,
	}
	if add {
		savedRx, saveErr := client.SaveReaction(ctx, rx)
		if saveErr != nil {
			return nil, saveErr
		}
		if savedRx != nil {
			rx = savedRx
		}
	} else {
		if delErr := client.DeleteReaction(ctx, rx); delErr != nil {
			return nil, delErr
		}
	}

	reactions, found, err := m.db.ApplyMessageReactionDelta(targetPostID, cleanEmoji, true, add)
	if err != nil {
		return nil, err
	}
	if !found {
		// Post is not stored locally (e.g. surrounding channel context): fetch authoritative
		// reactions from Mattermost so existing reactions from other users/emojis are preserved.
		if serverRx, rErr := client.GetReactions(ctx, targetPostID); rErr == nil {
			reactions = engine.ReactionsFromModel(serverRx, me.ID)
			if reactions == nil {
				reactions = []store.MessageReaction{}
			}
		} else {
			log.Printf("[WARN] sync: ToggleReaction GetReactions(%s) skipped: %s", targetPostID, mm.SanitizeSecret(rErr.Error()))
		}
	}

	var updated *store.Item
	if add && matchedAction != "" {
		storedMsg, _ := m.db.GetMessage(targetPostID)
		post := m.getCachedPost(targetPostID)
		var sender *engine.Sender
		ch := m.channelForItem(item)

		if storedMsg != nil && storedMsg.UnitKey == unitKey {
			builtPost, builtSender := buildPostFromItem(storedMsg)
			if post == nil {
				post = builtPost
			}
			sender = builtSender
		} else if post == nil {
			if targetPostID == item.LatestPostID || targetPostID == item.RootID {
				post, sender = buildPostFromItem(nil)
			} else if fetched, fErr := client.GetPost(ctx, targetPostID); fErr == nil && fetched != nil {
				post = fetched
				m.cachePost(fetched)
			}
		}

		if post != nil {
			if post.ChannelId != "" && post.ChannelId != item.ChannelID {
				if resolvedCh, chErr := m.getChannel(ctx, client, post.ChannelId, nil); chErr == nil && resolvedCh != nil {
					ch = resolvedCh
				}
			}
			if sender == nil {
				if s, sErr := m.getSender(ctx, client, post.UserId, ""); sErr == nil {
					sender = &s
				}
			}
		}

		updated, err = eng.ProcessReaction(rx, post, ch, sender, false, 0)
		if err != nil {
			return nil, err
		}
	}

	if updated == nil || updated.UnitKey != unitKey {
		matchedAction = ""
		matchedToken = ""
		updated, err = m.db.GetItem(unitKey)
		if err != nil {
			return nil, err
		}
	}

	m.emitChange(map[string]any{
		"type":     "refresh",
		"reason":   "reaction",
		"unit_key": unitKey,
		"sync":     m.Status(),
	})
	return &ReactionResult{
		Item:          updated,
		PostID:        targetPostID,
		EmojiName:     cleanEmoji,
		Added:         add,
		Reactions:     reactions,
		MatchedAction: matchedAction,
		MatchedToken:  matchedToken,
	}, nil
}

var (
	demoPNGOnce  sync.Once
	demoPNGBytes []byte
)

func buildDemoLatencyPNG() []byte {
	demoPNGOnce.Do(func() {
		const w, h = 640, 360
		img := image.NewRGBA(image.Rect(0, 0, w, h))
		bg := color.RGBA{R: 15, G: 23, B: 42, A: 255}
		panel := color.RGBA{R: 30, G: 41, B: 59, A: 255}
		grid := color.RGBA{R: 51, G: 65, B: 85, A: 255}
		indigo := color.RGBA{R: 99, G: 102, B: 241, A: 255}
		emerald := color.RGBA{R: 16, G: 185, B: 129, A: 255}
		amber := color.RGBA{R: 245, G: 158, B: 11, A: 255}
		slate := color.RGBA{R: 148, G: 163, B: 184, A: 255}

		fillRect := func(x0, y0, x1, y1 int, c color.RGBA) {
			for y := y0; y < y1; y++ {
				for x := x0; x < x1; x++ {
					img.SetRGBA(x, y, c)
				}
			}
		}

		// Background & card header bar.
		fillRect(0, 0, w, h, bg)
		fillRect(24, 20, w-24, 68, panel)
		fillRect(42, 36, 56, 50, emerald)
		fillRect(68, 38, 220, 48, slate)
		fillRect(w-140, 36, w-44, 52, indigo)

		// Chart frame & horizontal gridlines.
		fillRect(24, 84, w-24, h-24, panel)
		for _, gy := range []int{130, 180, 230, 280} {
			fillRect(44, gy, w-44, gy+1, grid)
		}

		// Metric bars (stable canary latency with one small amber spike).
		heights := []int{62, 58, 65, 60, 72, 68, 128, 76, 64, 59, 61, 56}
		barW := 32
		gap := 12
		startX := 58
		baseY := 312
		for i, bh := range heights {
			c := indigo
			if i == 6 {
				c = amber
			} else if i >= 9 {
				c = emerald
			}
			x0 := startX + i*(barW+gap)
			fillRect(x0, baseY-bh, x0+barW, baseY, c)
		}

		var buf bytes.Buffer
		_ = png.Encode(&buf, img)
		demoPNGBytes = buf.Bytes()
	})
	return demoPNGBytes
}

const demoChecklistText = "Release v2.14.3 Deploy Checklist\n" +
	"================================\n" +
	"[x] Canary p99 latency < 80ms for 40 minutes\n" +
	"[x] Error rate < 0.05% on edge-us-west\n" +
	"[x] Database migration dry-run verified on staging\n" +
	"[ ] Engineering sign-off before 18:00 rollback window\n"

// ProxyFile streams a Mattermost file (or thumbnail) or returns built-in assets in demo mode.
// When thumbnail is requested in live mode and Mattermost returns 404/400, it falls back once to the full file.
func (m *Manager) ProxyFile(ctx context.Context, fileID string, thumbnail bool) (*FileStream, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	fileID = strings.TrimSpace(fileID)

	if m.demoMode {
		switch fileID {
		case "demo-file-img-01":
			pngData := buildDemoLatencyPNG()
			return &FileStream{
				Body:        io.NopCloser(bytes.NewReader(pngData)),
				ContentType: "image/png",
				Filename:    "latency-spike.png",
				Size:        int64(len(pngData)),
			}, nil
		case "demo-file-doc-01":
			docBytes := []byte(demoChecklistText)
			return &FileStream{
				Body:        io.NopCloser(bytes.NewReader(docBytes)),
				ContentType: "text/plain; charset=utf-8",
				Filename:    "deploy-checklist.txt",
				Size:        int64(len(docBytes)),
			}, nil
		default:
			return nil, ErrNotFound
		}
	}

	if err := mm.ValidateID(fileID); err != nil {
		return nil, err
	}

	m.stateMu.RLock()
	configured := m.conn.IsConfigured()
	client := m.client
	m.stateMu.RUnlock()

	if !configured || client == nil {
		return nil, ErrNotConnected
	}

	body, contentType, filename, size, err := client.DownloadFile(ctx, fileID, thumbnail)
	if err != nil && thumbnail {
		var mmErr *mm.MattermostError
		if errors.As(err, &mmErr) && (mmErr.StatusCode == http.StatusNotFound || mmErr.StatusCode == http.StatusBadRequest) {
			body, contentType, filename, size, err = client.DownloadFile(ctx, fileID, false)
		}
	}
	if err != nil {
		return nil, err
	}
	return &FileStream{
		Body:        body,
		ContentType: contentType,
		Filename:    filename,
		Size:        size,
	}, nil
}

func (m *Manager) runLiveLoop(ctx context.Context, client mm.API, gen uint64) {
	backoff := initialWSBackoff

	// Initial bootstrap + REST catch-up before opening WebSocket stream.
	initial := m.SyncNow(ctx)
	if ctx.Err() != nil {
		return
	}
	if m.Status().State == "auth_error" {
		return
	}
	if !initial.OK {
		m.stateMu.Lock()
		if m.generation == gen {
			m.needsInitialSync = true
			m.state = "reconnecting"
		}
		m.stateMu.Unlock()
		m.emitChange(map[string]any{"type": "status", "sync": m.Status()})
	} else {
		// Always run one watermark catch-up once the first WS `hello` arrives so messages
		// posted in the gap between initial SyncNow() and WS subscription (including across
		// any dial retry backoffs) are never silently missed.
		m.stateMu.Lock()
		if m.generation == gen {
			m.needsInitialSync = true
		}
		m.stateMu.Unlock()
	}

	for ctx.Err() == nil {
		m.stateMu.RLock()
		connID := m.wsConnID
		seq := m.wsExpectedSeq
		m.stateMu.RUnlock()

		ws, err := client.DialWebSocket(ctx, connID, seq)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			var authErr *mm.AuthError
			if errors.As(err, &authErr) {
				msg := mm.SanitizeSecret(authErr.Error())
				log.Printf("[ERROR] sync: websocket auth error: %s", msg)
				if m.setStatusForGen(gen, "auth_error", &msg) {
					m.emitChange(map[string]any{"type": "status", "sync": m.Status()})
				}
				return
			}

			msg := mm.SanitizeSecret(err.Error())
			log.Printf("[WARN] sync: websocket dial failed: %s", msg)
			if m.setStatusForGen(gen, "reconnecting", &msg) {
				m.emitChange(map[string]any{"type": "status", "sync": m.Status()})
			}
			if sleepErr := m.sleep(ctx, backoff); sleepErr != nil {
				return
			}
			backoff = nextBackoff(backoff)
			continue
		}

		backoff = initialWSBackoff
		authStop, disconnectErr := m.consumeWS(ctx, ws, gen)
		_ = ws.Close()
		if authStop || ctx.Err() != nil {
			return
		}

		if errors.Is(disconnectErr, errWSPingTimeout) {
			// Force REST catch-up on reconnect after a zombie-socket ping timeout.
			m.stateMu.Lock()
			if m.generation == gen {
				m.needsInitialSync = true
			}
			m.stateMu.Unlock()
		}

		var errPtr *string
		if disconnectErr != nil {
			s := mm.SanitizeSecret(disconnectErr.Error())
			errPtr = &s
		}
		if m.setStatusForGen(gen, "reconnecting", errPtr) {
			m.emitChange(map[string]any{"type": "status", "sync": m.Status()})
		}
		if sleepErr := m.sleep(ctx, backoff); sleepErr != nil {
			return
		}
		backoff = nextBackoff(backoff)
	}
}

func (m *Manager) consumeWS(ctx context.Context, ws mm.WSConn, gen uint64) (authStop bool, disconnectErr error) {
	eventsCh := ws.Events()
	responsesCh := ws.Responses()
	pingCh := ws.PingTimeouts()

	for {
		select {
		case <-ctx.Done():
			return false, ctx.Err()

		case resp, ok := <-responsesCh:
			if !ok {
				responsesCh = nil
				if eventsCh == nil {
					return false, ws.ListenError()
				}
				continue
			}
			if authErr := m.HandleWSResponse(resp); authErr != nil {
				msg := mm.SanitizeSecret(authErr.Error())
				log.Printf("[ERROR] sync: websocket auth error: %s", msg)
				if m.setStatusForGen(gen, "auth_error", &msg) {
					m.emitChange(map[string]any{"type": "status", "sync": m.Status()})
				}
				return true, authErr
			}

		case ev, ok := <-eventsCh:
			if !ok {
				// Drain any buffered response frames so an auth FAIL sent right before close is never missed.
				if responsesCh != nil {
					for {
						select {
						case resp, rok := <-responsesCh:
							if !rok {
								goto doneDrain
							}
							if authErr := m.HandleWSResponse(resp); authErr != nil {
								msg := mm.SanitizeSecret(authErr.Error())
								if m.setStatusForGen(gen, "auth_error", &msg) {
									m.emitChange(map[string]any{"type": "status", "sync": m.Status()})
								}
								return true, authErr
							}
						default:
							goto doneDrain
						}
					}
				}
			doneDrain:
				lErr := ws.ListenError()
				var authErr *mm.AuthError
				if errors.As(lErr, &authErr) {
					msg := mm.SanitizeSecret(authErr.Error())
					if m.setStatusForGen(gen, "auth_error", &msg) {
						m.emitChange(map[string]any{"type": "status", "sync": m.Status()})
					}
					return true, authErr
				}
				return false, lErr
			}

			if _, err := m.handleWSEvent(ctx, ev, gen, true); err != nil {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				var authErr *mm.AuthError
				if errors.As(err, &authErr) {
					msg := mm.SanitizeSecret(authErr.Error())
					if m.setStatusForGen(gen, "auth_error", &msg) {
						m.emitChange(map[string]any{"type": "status", "sync": m.Status()})
					}
					return true, authErr
				}
				evType := ""
				if ev != nil {
					evType = string(ev.EventType())
				}
				log.Printf("[ERROR] sync: handle ws event %q failed: %s", evType, mm.SanitizeSecret(err.Error()))
			}

		case _, ok := <-pingCh:
			if !ok {
				pingCh = nil
				continue
			}
			return false, errWSPingTimeout
		}
	}
}

func nextBackoff(current time.Duration) time.Duration {
	next := current * 2
	if next > maxWSBackoff {
		return maxWSBackoff
	}
	return next
}

func stringField(data map[string]any, key string) string {
	if data == nil {
		return ""
	}
	v, ok := data[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func parsePostField(raw any) *model.Post {
	if raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case *model.Post:
		return v
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return nil
		}
		var p model.Post
		if err := json.Unmarshal([]byte(trimmed), &p); err != nil {
			return nil
		}
		return &p
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil
		}
		var p model.Post
		if err := json.Unmarshal(b, &p); err != nil {
			return nil
		}
		return &p
	}
}

func parseMentionsField(raw any) []string {
	if raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return nil
		}
		var out []string
		if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
			return nil
		}
		return out
	default:
		return nil
	}
}

func parseReactionField(raw any) *model.Reaction {
	if raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case *model.Reaction:
		return v
	case model.Reaction:
		cp := v
		return &cp
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return nil
		}
		var r model.Reaction
		if err := json.Unmarshal([]byte(trimmed), &r); err != nil {
			return nil
		}
		return &r
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil
		}
		var r model.Reaction
		if err := json.Unmarshal(b, &r); err != nil {
			return nil
		}
		return &r
	}
}
