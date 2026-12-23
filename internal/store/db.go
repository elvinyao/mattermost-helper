package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

var (
	ValidStates     = []string{"reply", "task", "waiting", "fyi", "snoozed", "done"}
	ValidPriorities = []string{"normal", "high"}
)

func IsValidState(s string) bool {
	return slices.Contains(ValidStates, s)
}

func IsValidPriority(s string) bool {
	return slices.Contains(ValidPriorities, s)
}

type User struct {
	ID          string `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	IsBot       bool   `json:"is_bot"`
	UpdatedAt   int64  `json:"updated_at"`
}

type Channel struct {
	ID          string `json:"id"`
	TeamID      string `json:"team_id"`
	TeamName    string `json:"team_name"`
	Type        string `json:"type"`
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	LastPostAt  int64  `json:"last_post_at"`
	WatermarkTS int64  `json:"watermark_ts"`
	UpdatedAt   int64  `json:"updated_at"`
}

type TrackedThread struct {
	RootID           string `json:"root_id"`
	ChannelID        string `json:"channel_id"`
	MyLastPostAt     int64  `json:"my_last_post_at"`
	LastOtherReplyAt int64  `json:"last_other_reply_at"`
	UpdatedAt        int64  `json:"updated_at"`
}

type Item struct {
	UnitKey        string `json:"unit_key"`
	State          string `json:"state"`
	PrevState      string `json:"prev_state"`
	NeedsReply     bool   `json:"needs_reply"`
	WaitingOverdue bool   `json:"waiting_overdue"`
	Priority       string `json:"priority"`
	Tag            string `json:"tag"`
	Title          string `json:"title"`
	Note           string `json:"note"`
	TriggerKind    string `json:"trigger_kind"`
	ChannelID      string `json:"channel_id"`
	ChannelName    string `json:"channel_name"`
	ChannelType    string `json:"channel_type"`
	TeamName       string `json:"team_name"`
	RootID         string `json:"root_id"`
	LatestPostID   string `json:"latest_post_id"`
	SenderID       string `json:"sender_id"`
	SenderName     string `json:"sender_name"`
	Preview        string `json:"preview"`
	UnreadCount    int    `json:"unread_count"`
	TriggerAt      int64  `json:"trigger_at"`
	LastActivityAt int64  `json:"last_activity_at"`
	SnoozeUntil    *int64 `json:"snooze_until"`
	WaitingSince   *int64 `json:"waiting_since"`
	DueAt          *int64 `json:"due_at"`
	DesktopURL     string `json:"desktop_url"`
	WebURL         string `json:"web_url"`
	UpdatedAt      int64  `json:"updated_at"`
}

type FileAttachment struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Extension  string `json:"extension,omitempty"`
	MimeType   string `json:"mime_type,omitempty"`
	Size       int64  `json:"size,omitempty"`
	Width      int    `json:"width,omitempty"`
	Height     int    `json:"height,omitempty"`
	HasPreview bool   `json:"has_preview,omitempty"`
}

type MessageReaction struct {
	EmojiName string `json:"emoji_name"`
	Count     int    `json:"count"`
	Me        bool   `json:"me"`
}

type Message struct {
	PostID     string            `json:"post_id"`
	UnitKey    string            `json:"unit_key"`
	SenderID   string            `json:"sender_id"`
	SenderName string            `json:"sender_name"`
	Text       string            `json:"text"`
	CreateAt   int64             `json:"create_at"`
	IsMe       bool              `json:"is_me"`
	Files      []FileAttachment  `json:"files,omitempty"`
	Reactions  []MessageReaction `json:"reactions,omitempty"`
	IsContext  bool              `json:"is_context,omitempty"`
}

const schemaSQL = `
CREATE TABLE IF NOT EXISTS items (
    unit_key TEXT PRIMARY KEY,
    state TEXT NOT NULL,
    prev_state TEXT DEFAULT 'reply',
    needs_reply INTEGER DEFAULT 0,
    waiting_overdue INTEGER DEFAULT 0,
    priority TEXT DEFAULT 'normal',
    tag TEXT DEFAULT '',
    title TEXT DEFAULT '',
    note TEXT DEFAULT '',
    trigger_kind TEXT NOT NULL,
    channel_id TEXT DEFAULT '',
    channel_name TEXT DEFAULT '',
    channel_type TEXT DEFAULT '',
    team_name TEXT DEFAULT '',
    root_id TEXT DEFAULT '',
    latest_post_id TEXT DEFAULT '',
    sender_id TEXT DEFAULT '',
    sender_name TEXT DEFAULT '',
    preview TEXT DEFAULT '',
    unread_count INTEGER DEFAULT 1,
    trigger_at INTEGER NOT NULL,
    last_activity_at INTEGER NOT NULL,
    snooze_until INTEGER,
    waiting_since INTEGER,
    due_at INTEGER,
    desktop_url TEXT DEFAULT '',
    web_url TEXT DEFAULT '',
    updated_at INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_items_state_activity
    ON items(state, last_activity_at DESC);
CREATE INDEX IF NOT EXISTS idx_items_snooze
    ON items(state, snooze_until);
CREATE INDEX IF NOT EXISTS idx_items_waiting
    ON items(state, waiting_since);

CREATE TABLE IF NOT EXISTS messages (
    post_id TEXT PRIMARY KEY,
    unit_key TEXT NOT NULL,
    sender_id TEXT DEFAULT '',
    sender_name TEXT DEFAULT '',
    text TEXT DEFAULT '',
    create_at INTEGER NOT NULL,
    is_me INTEGER DEFAULT 0,
    files_json TEXT DEFAULT '',
    reactions_json TEXT DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_messages_unit_create
    ON messages(unit_key, create_at ASC);

CREATE TABLE IF NOT EXISTS tracked_threads (
    root_id TEXT PRIMARY KEY,
    channel_id TEXT NOT NULL DEFAULT '',
    my_last_post_at INTEGER DEFAULT 0,
    last_other_reply_at INTEGER DEFAULT 0,
    updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS channels (
    id TEXT PRIMARY KEY,
    team_id TEXT DEFAULT '',
    team_name TEXT DEFAULT '',
    type TEXT DEFAULT '',
    name TEXT DEFAULT '',
    display_name TEXT DEFAULT '',
    last_post_at INTEGER DEFAULT 0,
    watermark_ts INTEGER DEFAULT 0,
    updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS users (
    id TEXT PRIMARY KEY,
    username TEXT NOT NULL DEFAULT '',
    display_name TEXT NOT NULL DEFAULT '',
    is_bot INTEGER NOT NULL DEFAULT 0,
    updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS kv (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL
);
`

const itemSelectCols = `unit_key, state, prev_state, needs_reply, waiting_overdue,
priority, tag, title, note, trigger_kind, channel_id, channel_name, channel_type,
team_name, root_id, latest_post_id, sender_id, sender_name, preview, unread_count,
trigger_at, last_activity_at, snooze_until, waiting_since, due_at, desktop_url, web_url, updated_at`

func nowMs() int64 {
	return time.Now().UnixMilli()
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func int64Ptr(v int64) *int64 {
	return &v
}

// DB wraps a pure-Go SQLite database with thread-safe operations.
type DB struct {
	path string
	sql  *sql.DB
	mu   sync.RWMutex
}

// Open opens (or creates) the SQLite database at dbPath, enables WAL mode & busy_timeout,
// and ensures all 6 schema tables and indexes exist.
func Open(dbPath string) (*DB, error) {
	if dbPath != ":memory:" {
		parent := filepath.Dir(dbPath)
		if parent != "" && parent != "." {
			if err := os.MkdirAll(parent, 0o700); err != nil {
				return nil, fmt.Errorf("create db directory: %w", err)
			}
		}
	}

	sqlDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Single connection keeps :memory: consistent and ensures PRAGMAs apply to all queries.
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)

	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA foreign_keys=ON;",
		"PRAGMA busy_timeout=5000;",
	}
	for _, p := range pragmas {
		if _, err := sqlDB.Exec(p); err != nil {
			_ = sqlDB.Close()
			return nil, fmt.Errorf("exec %s: %w", p, err)
		}
	}

	if _, err := sqlDB.Exec(schemaSQL); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}

	if err := migrateSchema(sqlDB); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}

	if dbPath != ":memory:" {
		// Restrict plaintext SQLite DB (plus WAL/SHM sidecars if present) to owner-only permissions.
		for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
			_ = os.Chmod(p, 0o600)
		}
	}

	return &DB{
		path: dbPath,
		sql:  sqlDB,
	}, nil
}

func migrateSchema(sqlDB *sql.DB) error {
	rows, err := sqlDB.Query("PRAGMA table_info(items)")
	if err != nil {
		return err
	}
	hasDueAt := false
	for rows.Next() {
		var (
			cid     int
			name    string
			colType string
			notNull int
			dfltVal sql.NullString
			pk      int
		)
		if scanErr := rows.Scan(&cid, &name, &colType, &notNull, &dfltVal, &pk); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		if strings.EqualFold(name, "due_at") {
			hasDueAt = true
		}
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil {
		return rowsErr
	}

	if !hasDueAt {
		if _, err := sqlDB.Exec("ALTER TABLE items ADD COLUMN due_at INTEGER"); err != nil {
			return err
		}
	}
	if _, err := sqlDB.Exec("CREATE INDEX IF NOT EXISTS idx_items_due_at ON items(state, due_at)"); err != nil {
		return err
	}

	msgRows, err := sqlDB.Query("PRAGMA table_info(messages)")
	if err != nil {
		return err
	}
	hasFilesJSON := false
	hasReactionsJSON := false
	for msgRows.Next() {
		var (
			cid     int
			name    string
			colType string
			notNull int
			dfltVal sql.NullString
			pk      int
		)
		if scanErr := msgRows.Scan(&cid, &name, &colType, &notNull, &dfltVal, &pk); scanErr != nil {
			_ = msgRows.Close()
			return scanErr
		}
		if strings.EqualFold(name, "files_json") {
			hasFilesJSON = true
		} else if strings.EqualFold(name, "reactions_json") {
			hasReactionsJSON = true
		}
	}
	msgRowsErr := msgRows.Err()
	_ = msgRows.Close()
	if msgRowsErr != nil {
		return msgRowsErr
	}
	if !hasFilesJSON {
		if _, err := sqlDB.Exec("ALTER TABLE messages ADD COLUMN files_json TEXT DEFAULT ''"); err != nil {
			return err
		}
	}
	if !hasReactionsJSON {
		if _, err := sqlDB.Exec("ALTER TABLE messages ADD COLUMN reactions_json TEXT DEFAULT ''"); err != nil {
			return err
		}
	}

	userRows, err := sqlDB.Query("PRAGMA table_info(users)")
	if err != nil {
		return err
	}
	hasIsBot := false
	for userRows.Next() {
		var (
			cid     int
			name    string
			colType string
			notNull int
			dfltVal sql.NullString
			pk      int
		)
		if scanErr := userRows.Scan(&cid, &name, &colType, &notNull, &dfltVal, &pk); scanErr != nil {
			_ = userRows.Close()
			return scanErr
		}
		if strings.EqualFold(name, "is_bot") {
			hasIsBot = true
		}
	}
	userRowsErr := userRows.Err()
	_ = userRows.Close()
	if userRowsErr != nil {
		return userRowsErr
	}
	if !hasIsBot {
		if _, err := sqlDB.Exec("ALTER TABLE users ADD COLUMN is_bot INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}
	return nil
}

// Close closes the underlying SQLite connection.
func (db *DB) Close() error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.sql == nil {
		return nil
	}
	return db.sql.Close()
}

// --- kv ---

func (db *DB) GetKV(key string) (string, bool, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()

	var value string
	err := db.sql.QueryRow("SELECT value FROM kv WHERE key = ?", key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return value, true, nil
}

func (db *DB) SetKV(key, value string) error {
	db.mu.Lock()
	defer db.mu.Unlock()

	_, err := db.sql.Exec(
		`INSERT INTO kv (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value,
	)
	return err
}

// --- users ---

func (db *DB) UpsertUser(userID, username, displayName string) error {
	db.mu.Lock()
	defer db.mu.Unlock()

	_, err := db.sql.Exec(
		`INSERT INTO users (id, username, display_name, is_bot, updated_at)
		 VALUES (?, ?, ?, 0, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   username = excluded.username,
		   display_name = excluded.display_name,
		   updated_at = excluded.updated_at`,
		userID, username, displayName, nowMs(),
	)
	return err
}

// UpsertUserWithBot inserts or updates a cached Mattermost user including its persistent is_bot flag.
func (db *DB) UpsertUserWithBot(userID, username, displayName string, isBot bool) error {
	db.mu.Lock()
	defer db.mu.Unlock()

	_, err := db.sql.Exec(
		`INSERT INTO users (id, username, display_name, is_bot, updated_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   username = excluded.username,
		   display_name = excluded.display_name,
		   is_bot = excluded.is_bot,
		   updated_at = excluded.updated_at`,
		userID, username, displayName, boolToInt(isBot), nowMs(),
	)
	return err
}

func (db *DB) GetUser(userID string) (*User, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()

	var (
		u     User
		isBot int
	)
	err := db.sql.QueryRow(
		"SELECT id, username, display_name, COALESCE(is_bot, 0), updated_at FROM users WHERE id = ?",
		userID,
	).Scan(&u.ID, &u.Username, &u.DisplayName, &isBot, &u.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	u.IsBot = isBot != 0
	return &u, nil
}

// ListUsers returns all cached Mattermost users ordered by LOWER(username) ASC, id ASC.
func (db *DB) ListUsers() ([]User, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()

	rows, err := db.sql.Query(
		`SELECT id, username, display_name, COALESCE(is_bot, 0), updated_at
		 FROM users ORDER BY LOWER(username) ASC, id ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	users := make([]User, 0)
	for rows.Next() {
		var (
			u     User
			isBot int
		)
		if err := rows.Scan(&u.ID, &u.Username, &u.DisplayName, &isBot, &u.UpdatedAt); err != nil {
			return nil, err
		}
		u.IsBot = isBot != 0
		users = append(users, u)
	}
	return users, rows.Err()
}

// --- channels ---

func (db *DB) UpsertChannel(ch Channel) error {
	if ch.ID == "" {
		return errors.New("channel must include non-empty ID")
	}
	db.mu.Lock()
	defer db.mu.Unlock()

	_, err := db.sql.Exec(
		`INSERT INTO channels
		 (id, team_id, team_name, type, name, display_name, last_post_at, watermark_ts, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   team_id = CASE WHEN excluded.team_id != '' THEN excluded.team_id ELSE channels.team_id END,
		   team_name = CASE WHEN excluded.team_name != '' THEN excluded.team_name ELSE channels.team_name END,
		   type = CASE WHEN excluded.type != '' THEN excluded.type ELSE channels.type END,
		   name = CASE WHEN excluded.name != '' THEN excluded.name ELSE channels.name END,
		   display_name = CASE WHEN excluded.display_name != '' THEN excluded.display_name ELSE channels.display_name END,
		   last_post_at = MAX(channels.last_post_at, excluded.last_post_at),
		   watermark_ts = MAX(channels.watermark_ts, excluded.watermark_ts),
		   updated_at = excluded.updated_at`,
		ch.ID, ch.TeamID, ch.TeamName, ch.Type, ch.Name, ch.DisplayName, ch.LastPostAt, ch.WatermarkTS, nowMs(),
	)
	return err
}

func (db *DB) GetChannel(channelID string) (*Channel, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()

	var ch Channel
	err := db.sql.QueryRow(
		`SELECT id, team_id, team_name, type, name, display_name, last_post_at, watermark_ts, updated_at
		 FROM channels WHERE id = ?`,
		channelID,
	).Scan(&ch.ID, &ch.TeamID, &ch.TeamName, &ch.Type, &ch.Name, &ch.DisplayName, &ch.LastPostAt, &ch.WatermarkTS, &ch.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &ch, nil
}

func (db *DB) ListChannels() ([]Channel, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()

	rows, err := db.sql.Query(
		`SELECT id, team_id, team_name, type, name, display_name, last_post_at, watermark_ts, updated_at
		 FROM channels ORDER BY display_name ASC, name ASC, id ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	channels := make([]Channel, 0)
	for rows.Next() {
		var ch Channel
		if err := rows.Scan(&ch.ID, &ch.TeamID, &ch.TeamName, &ch.Type, &ch.Name, &ch.DisplayName, &ch.LastPostAt, &ch.WatermarkTS, &ch.UpdatedAt); err != nil {
			return nil, err
		}
		channels = append(channels, ch)
	}
	return channels, rows.Err()
}

func (db *DB) UpdateChannelWatermark(channelID string, tsMs int64) error {
	db.mu.Lock()
	defer db.mu.Unlock()

	_, err := db.sql.Exec(
		`INSERT INTO channels (id, watermark_ts, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   watermark_ts = MAX(channels.watermark_ts, excluded.watermark_ts),
		   updated_at = excluded.updated_at`,
		channelID, tsMs, nowMs(),
	)
	return err
}

// --- tracked_threads ---

func (db *DB) TouchTrackedThread(rootID, channelID string, myLastPostAt, lastOtherReplyAt int64) error {
	db.mu.Lock()
	defer db.mu.Unlock()

	_, err := db.sql.Exec(
		`INSERT INTO tracked_threads
		 (root_id, channel_id, my_last_post_at, last_other_reply_at, updated_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(root_id) DO UPDATE SET
		   channel_id = CASE WHEN excluded.channel_id != '' THEN excluded.channel_id ELSE tracked_threads.channel_id END,
		   my_last_post_at = MAX(tracked_threads.my_last_post_at, excluded.my_last_post_at),
		   last_other_reply_at = MAX(tracked_threads.last_other_reply_at, excluded.last_other_reply_at),
		   updated_at = excluded.updated_at`,
		rootID, channelID, myLastPostAt, lastOtherReplyAt, nowMs(),
	)
	return err
}

func (db *DB) GetTrackedThread(rootID string) (*TrackedThread, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()

	var tr TrackedThread
	err := db.sql.QueryRow(
		`SELECT root_id, channel_id, my_last_post_at, last_other_reply_at, updated_at
		 FROM tracked_threads WHERE root_id = ?`,
		rootID,
	).Scan(&tr.RootID, &tr.ChannelID, &tr.MyLastPostAt, &tr.LastOtherReplyAt, &tr.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &tr, nil
}

// --- items ---

type rowScanner interface {
	Scan(dest ...any) error
}

func scanItem(s rowScanner) (Item, error) {
	var (
		it          Item
		needsReply  int
		overdue     int
		snoozeUntil sql.NullInt64
		waiting     sql.NullInt64
		dueAt       sql.NullInt64
	)
	err := s.Scan(
		&it.UnitKey,
		&it.State,
		&it.PrevState,
		&needsReply,
		&overdue,
		&it.Priority,
		&it.Tag,
		&it.Title,
		&it.Note,
		&it.TriggerKind,
		&it.ChannelID,
		&it.ChannelName,
		&it.ChannelType,
		&it.TeamName,
		&it.RootID,
		&it.LatestPostID,
		&it.SenderID,
		&it.SenderName,
		&it.Preview,
		&it.UnreadCount,
		&it.TriggerAt,
		&it.LastActivityAt,
		&snoozeUntil,
		&waiting,
		&dueAt,
		&it.DesktopURL,
		&it.WebURL,
		&it.UpdatedAt,
	)
	if err != nil {
		return Item{}, err
	}
	it.NeedsReply = needsReply != 0
	it.WaitingOverdue = overdue != 0
	if snoozeUntil.Valid {
		v := snoozeUntil.Int64
		it.SnoozeUntil = &v
	}
	if waiting.Valid {
		v := waiting.Int64
		it.WaitingSince = &v
	}
	if dueAt.Valid {
		v := dueAt.Int64
		it.DueAt = &v
	}
	return it, nil
}

func nullableInt64(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func (db *DB) getItemUnlocked(unitKey string) (*Item, error) {
	row := db.sql.QueryRow("SELECT "+itemSelectCols+" FROM items WHERE unit_key = ?", unitKey)
	it, err := scanItem(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &it, nil
}

// UpsertItem inserts or updates an item row. Empty PrevState/Priority default to "reply"/"normal",
// and zero timestamps default to current time in milliseconds.
func (db *DB) UpsertItem(item Item) (*Item, error) {
	if item.UnitKey == "" {
		return nil, errors.New("item must include a non-empty unit_key")
	}
	if item.State == "" {
		item.State = "reply"
	}
	if !IsValidState(item.State) {
		return nil, fmt.Errorf("invalid state: %q", item.State)
	}
	if item.PrevState == "" {
		item.PrevState = "reply"
	}
	if !IsValidState(item.PrevState) {
		return nil, fmt.Errorf("invalid prev_state: %q", item.PrevState)
	}
	if item.Priority == "" {
		item.Priority = "normal"
	}
	if !IsValidPriority(item.Priority) {
		return nil, fmt.Errorf("invalid priority: %q", item.Priority)
	}
	if item.TriggerKind == "" {
		return nil, errors.New("item must include a non-empty trigger_kind")
	}

	now := nowMs()
	if item.TriggerAt == 0 {
		item.TriggerAt = now
	}
	if item.LastActivityAt == 0 {
		item.LastActivityAt = now
	}
	if item.UpdatedAt == 0 {
		item.UpdatedAt = now
	}

	db.mu.Lock()
	defer db.mu.Unlock()

	_, err := db.sql.Exec(
		`INSERT INTO items (`+itemSelectCols+`)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(unit_key) DO UPDATE SET
		   state = excluded.state,
		   prev_state = excluded.prev_state,
		   needs_reply = excluded.needs_reply,
		   waiting_overdue = excluded.waiting_overdue,
		   priority = excluded.priority,
		   tag = excluded.tag,
		   title = excluded.title,
		   note = excluded.note,
		   trigger_kind = excluded.trigger_kind,
		   channel_id = excluded.channel_id,
		   channel_name = excluded.channel_name,
		   channel_type = excluded.channel_type,
		   team_name = excluded.team_name,
		   root_id = excluded.root_id,
		   latest_post_id = excluded.latest_post_id,
		   sender_id = excluded.sender_id,
		   sender_name = excluded.sender_name,
		   preview = excluded.preview,
		   unread_count = excluded.unread_count,
		   trigger_at = excluded.trigger_at,
		   last_activity_at = excluded.last_activity_at,
		   snooze_until = excluded.snooze_until,
		   waiting_since = excluded.waiting_since,
		   due_at = excluded.due_at,
		   desktop_url = excluded.desktop_url,
		   web_url = excluded.web_url,
		   updated_at = excluded.updated_at`,
		item.UnitKey,
		item.State,
		item.PrevState,
		boolToInt(item.NeedsReply),
		boolToInt(item.WaitingOverdue),
		item.Priority,
		item.Tag,
		item.Title,
		item.Note,
		item.TriggerKind,
		item.ChannelID,
		item.ChannelName,
		item.ChannelType,
		item.TeamName,
		item.RootID,
		item.LatestPostID,
		item.SenderID,
		item.SenderName,
		item.Preview,
		item.UnreadCount,
		item.TriggerAt,
		item.LastActivityAt,
		nullableInt64(item.SnoozeUntil),
		nullableInt64(item.WaitingSince),
		nullableInt64(item.DueAt),
		item.DesktopURL,
		item.WebURL,
		item.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	return db.getItemUnlocked(item.UnitKey)
}

func (db *DB) GetItem(unitKey string) (*Item, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.getItemUnlocked(unitKey)
}

func coerceBoolInt(key string, v any) (int, error) {
	switch val := v.(type) {
	case bool:
		return boolToInt(val), nil
	case int:
		return boolToInt(val != 0), nil
	case int64:
		return boolToInt(val != 0), nil
	default:
		return 0, fmt.Errorf("field %q must be bool or int", key)
	}
}

func coerceInt64(key string, v any) (int64, error) {
	switch val := v.(type) {
	case int:
		return int64(val), nil
	case int64:
		return val, nil
	case int32:
		return int64(val), nil
	default:
		return 0, fmt.Errorf("field %q must be an integer", key)
	}
}

func coerceNullableInt64(key string, v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch val := v.(type) {
	case *int64:
		if val == nil {
			return nil, nil
		}
		return *val, nil
	case int64:
		return val, nil
	case int:
		return int64(val), nil
	case int32:
		return int64(val), nil
	default:
		return nil, fmt.Errorf("field %q must be int64, *int64, or nil", key)
	}
}

func coerceString(key string, v any) (string, error) {
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("field %q must be a string", key)
	}
	return s, nil
}

// BulkItemUpdate describes a validated partial update to apply within BulkUpdateItems.
type BulkItemUpdate struct {
	UnitKey string
	Patch   map[string]any
}

func prepareItemUpdate(unitKey string, patch map[string]any) (string, []any, error) {
	cleaned := make(map[string]any, len(patch)+1)
	for key, raw := range patch {
		switch key {
		case "state":
			s, err := coerceString(key, raw)
			if err != nil || !IsValidState(s) {
				return "", nil, fmt.Errorf("invalid state: %v", raw)
			}
			cleaned[key] = s
		case "prev_state":
			s, err := coerceString(key, raw)
			if err != nil || !IsValidState(s) {
				return "", nil, fmt.Errorf("invalid prev_state: %v", raw)
			}
			cleaned[key] = s
		case "priority":
			s, err := coerceString(key, raw)
			if err != nil || !IsValidPriority(s) {
				return "", nil, fmt.Errorf("invalid priority: %v", raw)
			}
			cleaned[key] = s
		case "needs_reply", "waiting_overdue":
			b, err := coerceBoolInt(key, raw)
			if err != nil {
				return "", nil, err
			}
			cleaned[key] = b
		case "tag", "title", "note", "trigger_kind", "channel_id", "channel_name",
			"channel_type", "team_name", "root_id", "latest_post_id", "sender_id",
			"sender_name", "preview", "desktop_url", "web_url":
			s, err := coerceString(key, raw)
			if err != nil {
				return "", nil, err
			}
			cleaned[key] = s
		case "unread_count":
			n, err := coerceInt64(key, raw)
			if err != nil {
				return "", nil, err
			}
			cleaned[key] = int(n)
		case "trigger_at", "last_activity_at":
			n, err := coerceInt64(key, raw)
			if err != nil {
				return "", nil, err
			}
			cleaned[key] = n
		case "updated_at":
			if raw == nil {
				cleaned[key] = nowMs()
			} else {
				n, err := coerceInt64(key, raw)
				if err != nil {
					return "", nil, err
				}
				cleaned[key] = n
			}
		case "snooze_until", "waiting_since", "due_at":
			v, err := coerceNullableInt64(key, raw)
			if err != nil {
				return "", nil, err
			}
			cleaned[key] = v
		default:
			return "", nil, fmt.Errorf("unknown item field: %q", key)
		}
	}

	if _, hasUpdated := cleaned["updated_at"]; !hasUpdated {
		cleaned["updated_at"] = nowMs()
	}

	keys := make([]string, 0, len(cleaned))
	for k := range cleaned {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	assignments := make([]string, len(keys))
	params := make([]any, 0, len(keys)+1)
	for i, k := range keys {
		assignments[i] = k + " = ?"
		params = append(params, cleaned[k])
	}
	params = append(params, unitKey)
	return "UPDATE items SET " + strings.Join(assignments, ", ") + " WHERE unit_key = ?", params, nil
}

// UpdateItem applies a validated partial patch map to an existing item.
// Returns (nil, nil) if the item does not exist.
func (db *DB) UpdateItem(unitKey string, patch map[string]any) (*Item, error) {
	db.mu.Lock()
	defer db.mu.Unlock()

	existing, err := db.getItemUnlocked(unitKey)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, nil
	}
	if len(patch) == 0 {
		return existing, nil
	}

	query, params, err := prepareItemUpdate(unitKey, patch)
	if err != nil {
		return nil, err
	}
	if _, err := db.sql.Exec(query, params...); err != nil {
		return nil, err
	}
	return db.getItemUnlocked(unitKey)
}

// BulkUpdateItems atomically applies multiple item patches inside a single SQLite transaction.
func (db *DB) BulkUpdateItems(entries []BulkItemUpdate) (int, error) {
	type preparedSQL struct {
		query  string
		params []any
	}
	stmts := make([]preparedSQL, 0, len(entries))
	for _, entry := range entries {
		if len(entry.Patch) == 0 {
			continue
		}
		q, params, err := prepareItemUpdate(entry.UnitKey, entry.Patch)
		if err != nil {
			return 0, err
		}
		stmts = append(stmts, preparedSQL{query: q, params: params})
	}
	if len(stmts) == 0 {
		return 0, nil
	}

	db.mu.Lock()
	defer db.mu.Unlock()

	tx, err := db.sql.Begin()
	if err != nil {
		return 0, err
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	updated := 0
	for _, st := range stmts {
		res, execErr := tx.Exec(st.query, st.params...)
		if execErr != nil {
			return 0, execErr
		}
		if n, _ := res.RowsAffected(); n > 0 {
			updated++
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	tx = nil
	return updated, nil
}

func (db *DB) ListItems(state, query string) ([]Item, error) {
	return db.ListItemsFiltered(state, query, "", "")
}

func (db *DB) ListItemsFiltered(state, query, channelFilter, tagFilter string) ([]Item, error) {
	clauses := make([]string, 0, 4)
	params := make([]any, 0, 10)

	if state != "" {
		if !IsValidState(state) {
			return nil, fmt.Errorf("invalid state: %q", state)
		}
		clauses = append(clauses, "state = ?")
		params = append(params, state)
	}

	if q := strings.ToLower(strings.TrimSpace(query)); q != "" {
		clauses = append(clauses,
			`(instr(lower(title), ?) > 0
			 OR instr(lower(preview), ?) > 0
			 OR instr(lower(sender_name), ?) > 0
			 OR instr(lower(channel_name), ?) > 0
			 OR instr(lower(tag), ?) > 0
			 OR instr(lower(note), ?) > 0)`,
		)
		params = append(params, q, q, q, q, q, q)
	}

	if cf := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(channelFilter), "#")); cf != "" {
		cfLower := strings.ToLower(cf)
		if cfLower == "dm" {
			clauses = append(clauses, "(channel_type = 'D' OR lower(ltrim(channel_name, '#')) = ?)")
			params = append(params, cfLower)
		} else {
			clauses = append(clauses, "lower(ltrim(channel_name, '#')) = ?")
			params = append(params, cfLower)
		}
	}

	if tf := strings.ToLower(strings.TrimSpace(tagFilter)); tf != "" {
		clauses = append(clauses, "lower(tag) = ?")
		params = append(params, tf)
	}

	whereSQL := ""
	if len(clauses) > 0 {
		whereSQL = "WHERE " + strings.Join(clauses, " AND ")
	}

	var orderSQL string
	if state == "task" {
		orderSQL = `
		ORDER BY
		  CASE WHEN due_at IS NOT NULL AND due_at < ? THEN 0 ELSE 1 END ASC,
		  CASE WHEN priority = 'high' THEN 0 ELSE 1 END ASC,
		  CASE WHEN due_at IS NULL THEN 1 ELSE 0 END ASC,
		  due_at ASC,
		  last_activity_at DESC`
		params = append(params, nowMs())
	} else {
		orderSQL = `
		ORDER BY
		  CASE WHEN priority = 'high' OR waiting_overdue = 1 THEN 0 ELSE 1 END ASC,
		  waiting_overdue DESC,
		  CASE WHEN priority = 'high' THEN 0 ELSE 1 END ASC,
		  last_activity_at DESC`
	}

	sqlStr := "SELECT " + itemSelectCols + " FROM items " + whereSQL + orderSQL

	db.mu.RLock()
	defer db.mu.RUnlock()

	rows, err := db.sql.Query(sqlStr, params...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]Item, 0)
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, it)
	}
	return items, rows.Err()
}

func (db *DB) CountReplyAndVIP() (replyCount int, vipReplyCount int, err error) {
	db.mu.RLock()
	defer db.mu.RUnlock()

	err = db.sql.QueryRow(
		`SELECT COUNT(*), COALESCE(SUM(CASE WHEN priority = 'high' THEN 1 ELSE 0 END), 0)
		 FROM items WHERE state = 'reply'`,
	).Scan(&replyCount, &vipReplyCount)
	return replyCount, vipReplyCount, err
}

// RepairRedirectLinks replaces legacy /_redirect/pl/ deep links with /<defaultTeam>/pl/.
func (db *DB) RepairRedirectLinks(mmURL, defaultTeam string) (int, error) {
	team := strings.Trim(strings.TrimSpace(defaultTeam), "/")
	if team == "" {
		return 0, nil
	}
	replacement := "/" + team + "/pl/"

	db.mu.Lock()
	defer db.mu.Unlock()

	res, err := db.sql.Exec(
		`UPDATE items
		 SET web_url = replace(web_url, '/_redirect/pl/', ?),
		     desktop_url = replace(desktop_url, '/_redirect/pl/', ?),
		     updated_at = ?
		 WHERE instr(web_url, '/_redirect/pl/') > 0
		    OR instr(desktop_url, '/_redirect/pl/') > 0`,
		replacement, replacement, nowMs(),
	)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

func (db *DB) CountsByState() (map[string]int, error) {
	counts := make(map[string]int, len(ValidStates))
	for _, s := range ValidStates {
		counts[s] = 0
	}

	db.mu.RLock()
	defer db.mu.RUnlock()

	rows, err := db.sql.Query("SELECT state, COUNT(*) FROM items GROUP BY state")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var state string
		var cnt int
		if err := rows.Scan(&state, &cnt); err != nil {
			return nil, err
		}
		if _, ok := counts[state]; ok {
			counts[state] = cnt
		}
	}
	return counts, rows.Err()
}

// --- messages ---

const messageSelectCols = `post_id, unit_key, sender_id, sender_name, text, create_at, is_me, COALESCE(files_json, ''), COALESCE(reactions_json, '')`

func marshalFilesJSON(files []FileAttachment) (string, error) {
	if len(files) == 0 {
		return "", nil
	}
	b, err := json.Marshal(files)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func unmarshalFilesJSON(raw string) []FileAttachment {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []FileAttachment
	if err := json.Unmarshal([]byte(raw), &out); err != nil || len(out) == 0 {
		return nil
	}
	return out
}

func marshalReactionsJSON(reactions []MessageReaction) (string, error) {
	if len(reactions) == 0 {
		return "", nil
	}
	b, err := json.Marshal(reactions)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func unmarshalReactionsJSON(raw string) []MessageReaction {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []MessageReaction
	if err := json.Unmarshal([]byte(raw), &out); err != nil || len(out) == 0 {
		return nil
	}
	return out
}

func scanMessage(s rowScanner) (Message, error) {
	var (
		m             Message
		isMe          int
		filesJSON     string
		reactionsJSON string
	)
	if err := s.Scan(
		&m.PostID,
		&m.UnitKey,
		&m.SenderID,
		&m.SenderName,
		&m.Text,
		&m.CreateAt,
		&isMe,
		&filesJSON,
		&reactionsJSON,
	); err != nil {
		return Message{}, err
	}
	m.IsMe = isMe != 0
	m.Files = unmarshalFilesJSON(filesJSON)
	m.Reactions = unmarshalReactionsJSON(reactionsJSON)
	return m, nil
}

func (db *DB) AddMessage(msg Message) error {
	filesJSON, err := marshalFilesJSON(msg.Files)
	if err != nil {
		return fmt.Errorf("marshal message files: %w", err)
	}
	reactionsJSON, err := marshalReactionsJSON(msg.Reactions)
	if err != nil {
		return fmt.Errorf("marshal message reactions: %w", err)
	}

	db.mu.Lock()
	defer db.mu.Unlock()

	_, err = db.sql.Exec(
		`INSERT INTO messages (post_id, unit_key, sender_id, sender_name, text, create_at, is_me, files_json, reactions_json)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(post_id) DO UPDATE SET
		   text = excluded.text,
		   sender_name = CASE WHEN excluded.sender_name != '' THEN excluded.sender_name ELSE messages.sender_name END,
		   files_json = CASE WHEN excluded.files_json != '' THEN excluded.files_json ELSE messages.files_json END,
		   reactions_json = CASE WHEN excluded.reactions_json != '' THEN excluded.reactions_json ELSE messages.reactions_json END`,
		msg.PostID, msg.UnitKey, msg.SenderID, msg.SenderName, msg.Text, msg.CreateAt, boolToInt(msg.IsMe), filesJSON, reactionsJSON,
	)
	return err
}

// GetMessage returns the stored message for postID, or (nil, nil) if absent.
func (db *DB) GetMessage(postID string) (*Message, error) {
	if postID == "" {
		return nil, nil
	}
	db.mu.RLock()
	defer db.mu.RUnlock()

	row := db.sql.QueryRow("SELECT "+messageSelectCols+" FROM messages WHERE post_id = ?", postID)
	m, err := scanMessage(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// UpdateMessageFiles replaces the serialized file attachments for an existing message.
func (db *DB) UpdateMessageFiles(postID string, files []FileAttachment) error {
	if postID == "" {
		return nil
	}
	filesJSON, err := marshalFilesJSON(files)
	if err != nil {
		return fmt.Errorf("marshal message files: %w", err)
	}
	db.mu.Lock()
	defer db.mu.Unlock()

	_, err = db.sql.Exec("UPDATE messages SET files_json = ? WHERE post_id = ?", filesJSON, postID)
	return err
}

// UpdateMessageReactions replaces the serialized reactions for an existing message.
func (db *DB) UpdateMessageReactions(postID string, reactions []MessageReaction) error {
	if postID == "" {
		return nil
	}
	reactionsJSON, err := marshalReactionsJSON(reactions)
	if err != nil {
		return fmt.Errorf("marshal message reactions: %w", err)
	}
	db.mu.Lock()
	defer db.mu.Unlock()

	_, err = db.sql.Exec("UPDATE messages SET reactions_json = ? WHERE post_id = ?", reactionsJSON, postID)
	return err
}

// ApplyMessageReactionDelta atomically applies an add/remove reaction delta to a stored message.
// Returns (nil, false, nil) if postID is not in messages, and guards against duplicate self-adds/removes.
func (db *DB) ApplyMessageReactionDelta(postID, emojiName string, isMe, added bool) ([]MessageReaction, bool, error) {
	emoji := strings.ToLower(strings.Trim(strings.TrimSpace(emojiName), ":"))
	if postID == "" || emoji == "" {
		return nil, false, nil
	}

	db.mu.Lock()
	defer db.mu.Unlock()

	var raw string
	err := db.sql.QueryRow("SELECT COALESCE(reactions_json, '') FROM messages WHERE post_id = ?", postID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}

	reactions := unmarshalReactionsJSON(raw)
	if reactions == nil {
		reactions = []MessageReaction{}
	}

	idx := -1
	for i := range reactions {
		if strings.ToLower(strings.Trim(strings.TrimSpace(reactions[i].EmojiName), ":")) == emoji {
			idx = i
			break
		}
	}

	// Idempotency guard for local toggle + WS self-echo.
	if isMe && added && idx >= 0 && reactions[idx].Me {
		return reactions, true, nil
	}
	if isMe && !added && (idx < 0 || !reactions[idx].Me) {
		return reactions, true, nil
	}
	if !isMe && !added && idx < 0 {
		return reactions, true, nil
	}

	if added {
		if idx >= 0 {
			reactions[idx].Count++
			if isMe {
				reactions[idx].Me = true
			}
		} else {
			reactions = append(reactions, MessageReaction{
				EmojiName: emoji,
				Count:     1,
				Me:        isMe,
			})
		}
	} else if idx >= 0 {
		reactions[idx].Count--
		if isMe {
			reactions[idx].Me = false
		}
		if reactions[idx].Count <= 0 {
			reactions = append(reactions[:idx], reactions[idx+1:]...)
		}
	}

	encoded, err := marshalReactionsJSON(reactions)
	if err != nil {
		return nil, false, fmt.Errorf("marshal message reactions: %w", err)
	}
	if _, err := db.sql.Exec("UPDATE messages SET reactions_json = ? WHERE post_id = ?", encoded, postID); err != nil {
		return nil, false, err
	}
	return reactions, true, nil
}

// HasMessage reports whether a message with the given Mattermost post_id is already stored.
func (db *DB) HasMessage(postID string) (bool, error) {
	if postID == "" {
		return false, nil
	}
	db.mu.RLock()
	defer db.mu.RUnlock()

	var exists int
	err := db.sql.QueryRow("SELECT 1 FROM messages WHERE post_id = ? LIMIT 1", postID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (db *DB) ListMessages(unitKey string, limit int) ([]Message, error) {
	if limit <= 0 {
		limit = 30
	}

	db.mu.RLock()
	defer db.mu.RUnlock()

	rows, err := db.sql.Query(
		`SELECT `+messageSelectCols+` FROM (
		   SELECT post_id, unit_key, sender_id, sender_name, text, create_at, is_me, files_json, reactions_json
		   FROM messages WHERE unit_key = ?
		   ORDER BY create_at DESC, post_id DESC LIMIT ?
		 ) ORDER BY create_at ASC, post_id ASC`,
		unitKey, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	msgs := make([]Message, 0)
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}

// --- maintenance queries ---

func (db *DB) ListDueSnoozes(nowMs int64) ([]Item, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()

	rows, err := db.sql.Query(
		"SELECT "+itemSelectCols+` FROM items
		 WHERE state = 'snoozed' AND snooze_until IS NOT NULL AND snooze_until <= ?
		 ORDER BY snooze_until ASC`,
		nowMs,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]Item, 0)
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, it)
	}
	return items, rows.Err()
}

func (db *DB) MarkOverdueWaiting(cutoffMs int64) (int, error) {
	db.mu.Lock()
	defer db.mu.Unlock()

	res, err := db.sql.Exec(
		`UPDATE items SET waiting_overdue = 1, updated_at = ?
		 WHERE state = 'waiting' AND waiting_overdue = 0
		 AND waiting_since IS NOT NULL AND waiting_since <= ?`,
		nowMs(), cutoffMs,
	)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

func (db *DB) AutoArchiveOldFYI(cutoffMs int64) (int, error) {
	db.mu.Lock()
	defer db.mu.Unlock()

	res, err := db.sql.Exec(
		`UPDATE items SET state = 'done', needs_reply = 0, updated_at = ?
		 WHERE state = 'fyi' AND last_activity_at <= ?`,
		nowMs(), cutoffMs,
	)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// BulkClearFYI archives all current FYI items to done in a single statement.
func (db *DB) BulkClearFYI() (int, error) {
	items, err := db.BulkClearFYIWithItems()
	return len(items), err
}

// BulkClearFYIWithItems atomically snapshots and archives all current FYI items to done in
// a single transaction so Undo snapshots always match the exact rows cleared.
func (db *DB) BulkClearFYIWithItems() ([]Item, error) {
	db.mu.Lock()
	defer db.mu.Unlock()

	tx, err := db.sql.Begin()
	if err != nil {
		return nil, err
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	rows, err := tx.Query(
		"SELECT " + itemSelectCols + ` FROM items WHERE state = 'fyi' ORDER BY last_activity_at DESC`,
	)
	if err != nil {
		return nil, err
	}
	items := make([]Item, 0)
	for rows.Next() {
		it, scanErr := scanItem(rows)
		if scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		items = append(items, it)
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil {
		return nil, rowsErr
	}

	if len(items) > 0 {
		if _, err := tx.Exec(
			`UPDATE items
			 SET state = 'done', needs_reply = 0, unread_count = 0, waiting_overdue = 0, snooze_until = NULL, updated_at = ?
			 WHERE state = 'fyi'`,
			nowMs(),
		); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	tx = nil
	return items, nil
}

// DeleteMessage deletes a single stored message row by post_id.
func (db *DB) DeleteMessage(postID string) error {
	if postID == "" {
		return nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	_, err := db.sql.Exec("DELETE FROM messages WHERE post_id = ?", postID)
	return err
}

// PurgeOldDone deletes unprotected done items updated at or before cutoffMs along with their
// associated messages in a single transaction. Items with a non-empty note, non-empty tag, or
// non-null due_at are protected and left untouched. tracked_threads and channels are untouched.
func (db *DB) PurgeOldDone(cutoffMs int64) (int, error) {
	db.mu.Lock()
	defer db.mu.Unlock()

	tx, err := db.sql.Begin()
	if err != nil {
		return 0, err
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	const cond = `state = 'done'
		AND updated_at <= ?
		AND TRIM(COALESCE(note, ''), ' ' || char(9) || char(10) || char(13)) = ''
		AND TRIM(COALESCE(tag, ''), ' ' || char(9) || char(10) || char(13)) = ''
		AND due_at IS NULL`

	if _, err := tx.Exec(
		`DELETE FROM messages WHERE unit_key IN (SELECT unit_key FROM items WHERE `+cond+`)`,
		cutoffMs,
	); err != nil {
		return 0, err
	}

	res, err := tx.Exec(`DELETE FROM items WHERE `+cond, cutoffMs)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	tx = nil
	return int(n), nil
}

// BulkClearDone deletes ALL done items (including protected ones with note/tag/due_at) and
// their associated messages in a single transaction. tracked_threads and channels are untouched.
func (db *DB) BulkClearDone() (int, error) {
	db.mu.Lock()
	defer db.mu.Unlock()

	tx, err := db.sql.Begin()
	if err != nil {
		return 0, err
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	if _, err := tx.Exec(
		`DELETE FROM messages WHERE unit_key IN (SELECT unit_key FROM items WHERE state = 'done')`,
	); err != nil {
		return 0, err
	}

	res, err := tx.Exec(`DELETE FROM items WHERE state = 'done'`)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	tx = nil
	return int(n), nil
}

// --- demo data ---

// SeedDemoData populates realistic multilingual sample items across all 6 states.
// It is idempotent and does nothing if any items already exist.
func (db *DB) SeedDemoData() error {
	db.mu.RLock()
	var count int
	err := db.sql.QueryRow("SELECT COUNT(*) FROM items").Scan(&count)
	db.mu.RUnlock()
	if err != nil {
		return err
	}
	if count > 0 {
		return nil
	}

	nowTime := time.Now()
	now := nowTime.UnixMilli()
	const minute int64 = 60_000
	const hour int64 = 3_600_000
	endOfDay := func(offsetDays int) int64 {
		d := nowTime.AddDate(0, 0, offsetDays)
		return time.Date(d.Year(), d.Month(), d.Day(), 23, 59, 59, 0, nowTime.Location()).UnixMilli()
	}

	type demoEntry struct {
		item Item
		msgs []Message
	}

	entries := []demoEntry{
		{
			item: Item{
				UnitKey:        "dm:demo-ch-elena",
				State:          "reply",
				PrevState:      "reply",
				NeedsReply:     true,
				Priority:       "high",
				Tag:            "release",
				TriggerKind:    "dm",
				ChannelID:      "demo-ch-elena",
				ChannelName:    "elena.chen",
				ChannelType:    "D",
				LatestPostID:   "demo-p-102",
				SenderID:       "u-elena",
				SenderName:     "Elena Chen",
				Preview:        "Production rollback window closes at 18:00 — can we sign off on v2.14.3?",
				UnreadCount:    2,
				TriggerAt:      now - 22*minute,
				LastActivityAt: now - 18*minute,
				DesktopURL:     "mattermost://demo.mattermost.local/acme/pl/demo-p-102",
				WebURL:         "https://demo.mattermost.local/acme/pl/demo-p-102",
			},
			msgs: []Message{
				{
					PostID:     "demo-p-101",
					SenderID:   "u-elena",
					SenderName: "Elena Chen",
					Text: "Canary metrics for **v2.14.3** look flat for the last 40 minutes:\n\n" +
						"- p99 API latency: `42ms` (SLO `< 80ms`)\n" +
						"- Error rate: `0.02%` across `edge-us-west`\n" +
						"- Runbook: [Release Checklist](https://status.example.com/releases/v2-14-3)\n\n" +
						"> Staging replay and smoke tests passed with zero regressions.\n\n" +
						"```bash\nkubectl rollout status deploy/api-gateway -n prod\n```",
					CreateAt: now - 22*minute,
					IsMe:     false,
					Files: []FileAttachment{
						{
							ID:         "demo-file-img-01",
							Name:       "latency-spike.png",
							Extension:  "png",
							MimeType:   "image/png",
							Size:       18420,
							Width:      640,
							Height:     360,
							HasPreview: true,
						},
						{
							ID:        "demo-file-doc-01",
							Name:      "deploy-checklist.txt",
							Extension: "txt",
							MimeType:  "text/plain",
							Size:      512,
						},
					},
					Reactions: []MessageReaction{
						{EmojiName: "eyes", Count: 2, Me: false},
						{EmojiName: "+1", Count: 1, Me: true},
					},
				},
				{
					PostID:     "demo-p-102",
					SenderID:   "u-elena",
					SenderName: "Elena Chen",
					Text:       "Production rollback window closes at **18:00** — can we sign off on `v2.14.3`?",
					CreateAt:   now - 18*minute,
					IsMe:       false,
					Reactions: []MessageReaction{
						{EmojiName: "eyes", Count: 1, Me: false},
					},
				},
			},
		},
		{
			item: Item{
				UnitKey:        "thread:demo-p-201",
				State:          "reply",
				PrevState:      "reply",
				NeedsReply:     true,
				Priority:       "normal",
				Tag:            "infra",
				TriggerKind:    "mention",
				ChannelID:      "demo-ch-platform",
				ChannelName:    "platform-infra",
				ChannelType:    "O",
				TeamName:       "engineering",
				RootID:         "demo-p-201",
				LatestPostID:   "demo-p-203",
				SenderID:       "u-lin",
				SenderName:     "林致远",
				Preview:        "@me PgBouncer 连接池上限调到 400 后，主库 CPU 还是偏高，要不要切 transaction pooling？",
				UnreadCount:    1,
				TriggerAt:      now - 6*hour,
				LastActivityAt: now - 6*hour,
				DesktopURL:     "mattermost://demo.mattermost.local/engineering/pl/demo-p-203",
				WebURL:         "https://demo.mattermost.local/engineering/pl/demo-p-203",
			},
			msgs: []Message{
				{PostID: "demo-p-201", SenderID: "u-lin", SenderName: "林致远", Text: "早高峰观测到 `auth-service` 连接数打满。", CreateAt: now - 8*hour, IsMe: false},
				{PostID: "demo-p-202", SenderID: "u-me", SenderName: "Me", Text: "先临时调到 `400`，我看下 prepared statements 是否兼容。", CreateAt: now - 7*hour, IsMe: true},
				{
					PostID:     "demo-p-203",
					SenderID:   "u-lin",
					SenderName: "林致远",
					Text:       "@me PgBouncer 连接池上限调到 `400` 后，主库 CPU 还是偏高，要不要切 **transaction pooling**？",
					CreateAt:   now - 6*hour,
					IsMe:       false,
					Reactions: []MessageReaction{
						{EmojiName: "eyes", Count: 1, Me: false},
						{EmojiName: "+1", Count: 1, Me: true},
					},
				},
			},
		},
		{
			item: Item{
				UnitKey:        "thread:demo-p-301",
				State:          "reply",
				PrevState:      "reply",
				NeedsReply:     true,
				Priority:       "normal",
				TriggerKind:    "thread",
				ChannelID:      "demo-ch-design",
				ChannelName:    "design-review",
				ChannelType:    "P",
				TeamName:       "product",
				RootID:         "demo-p-301",
				LatestPostID:   "demo-p-303",
				SenderID:       "u-kenji",
				SenderName:     "Kenji Sato",
				Preview:        "Updated the keyboard navigation spec — do we still need Escape to clear search before closing?",
				UnreadCount:    1,
				TriggerAt:      now - 52*hour,
				LastActivityAt: now - 52*hour,
				DesktopURL:     "mattermost://demo.mattermost.local/product/pl/demo-p-303",
				WebURL:         "https://demo.mattermost.local/product/pl/demo-p-303",
			},
			msgs: []Message{
				{PostID: "demo-p-301", SenderID: "u-kenji", SenderName: "Kenji Sato", Text: "Drafted shortcut interactions for the inbox drawer.", CreateAt: now - 56*hour, IsMe: false},
				{PostID: "demo-p-302", SenderID: "u-me", SenderName: "Me", Text: "Looks great, let's keep Esc consistent with Linear.", CreateAt: now - 54*hour, IsMe: true},
				{PostID: "demo-p-303", SenderID: "u-kenji", SenderName: "Kenji Sato", Text: "Updated the keyboard navigation spec — do we still need Escape to clear search before closing?", CreateAt: now - 52*hour, IsMe: false},
			},
		},
		{
			item: Item{
				UnitKey:        "thread:demo-p-401",
				State:          "task",
				PrevState:      "reply",
				NeedsReply:     true,
				Priority:       "high",
				Tag:            "security",
				Title:          "Rotate staging webhook signing key",
				Note:           "Check billing-worker + notification-worker env before rotating.",
				TriggerKind:    "emoji",
				ChannelID:      "demo-ch-sec",
				ChannelName:    "security-ops",
				ChannelType:    "P",
				TeamName:       "engineering",
				RootID:         "demo-p-401",
				LatestPostID:   "demo-p-402",
				SenderID:       "u-maya",
				SenderName:     "Maya Patel",
				Preview:        "Staging key expires Friday — can you rotate and confirm webhook replay passes?",
				UnreadCount:    1,
				TriggerAt:      now - 5*hour,
				LastActivityAt: now - 2*hour,
				DueAt:          int64Ptr(endOfDay(-1)),
				DesktopURL:     "mattermost://demo.mattermost.local/engineering/pl/demo-p-402",
				WebURL:         "https://demo.mattermost.local/engineering/pl/demo-p-402",
			},
			msgs: []Message{
				{PostID: "demo-p-401", SenderID: "u-maya", SenderName: "Maya Patel", Text: "Audit flagged staging webhook key > 180 days old.", CreateAt: now - 5*hour, IsMe: false},
				{PostID: "demo-p-402", SenderID: "u-maya", SenderName: "Maya Patel", Text: "Staging key expires Friday — can you rotate and confirm webhook replay passes?", CreateAt: now - 2*hour, IsMe: false},
			},
		},
		{
			item: Item{
				UnitKey:        "thread:demo-p-501",
				State:          "task",
				PrevState:      "reply",
				NeedsReply:     false,
				Priority:       "normal",
				Tag:            "review",
				Title:          "Review PR #842 SQLite WAL backup script",
				Note:           "Verify `.backup` API vs file copy under load.",
				TriggerKind:    "emoji",
				ChannelID:      "demo-ch-backend",
				ChannelName:    "backend",
				ChannelType:    "O",
				TeamName:       "engineering",
				RootID:         "demo-p-501",
				LatestPostID:   "demo-p-502",
				SenderID:       "u-zhou",
				SenderName:     "周明",
				Preview:        "PR #842 已补充单元测试，有空帮忙 review 一下备份锁逻辑。",
				UnreadCount:    0,
				TriggerAt:      now - 14*hour,
				LastActivityAt: now - 10*hour,
				DueAt:          int64Ptr(endOfDay(0)),
				DesktopURL:     "mattermost://demo.mattermost.local/engineering/pl/demo-p-502",
				WebURL:         "https://demo.mattermost.local/engineering/pl/demo-p-502",
			},
			msgs: []Message{
				{PostID: "demo-p-501", SenderID: "u-zhou", SenderName: "周明", Text: "PR #842 已补充单元测试，有空帮忙 review 一下备份锁逻辑。", CreateAt: now - 14*hour, IsMe: false},
				{PostID: "demo-p-502", SenderID: "u-me", SenderName: "Me", Text: "收到，今天下午看完给意见。", CreateAt: now - 10*hour, IsMe: true},
			},
		},
		{
			item: Item{
				UnitKey:        "thread:demo-p-551",
				State:          "task",
				PrevState:      "reply",
				NeedsReply:     false,
				Priority:       "normal",
				Tag:            "infra",
				Title:          "Update Q2 incident runbook alert thresholds",
				Note:           "Align p99 latency paging threshold with new canary SLO.",
				TriggerKind:    "reply_rule",
				ChannelID:      "demo-ch-platform",
				ChannelName:    "platform-infra",
				ChannelType:    "O",
				TeamName:       "engineering",
				RootID:         "demo-p-551",
				LatestPostID:   "demo-p-552",
				SenderID:       "u-kenji",
				SenderName:     "Kenji Sato",
				Preview:        "我看下，周五前把告警阈值文档一起更新。",
				UnreadCount:    0,
				TriggerAt:      now - 20*hour,
				LastActivityAt: now - 19*hour,
				DueAt:          int64Ptr(endOfDay(3)),
				DesktopURL:     "mattermost://demo.mattermost.local/engineering/pl/demo-p-552",
				WebURL:         "https://demo.mattermost.local/engineering/pl/demo-p-552",
			},
			msgs: []Message{
				{PostID: "demo-p-551", SenderID: "u-kenji", SenderName: "Kenji Sato", Text: "Could we refresh the p99 alert thresholds in the runbook this week?", CreateAt: now - 20*hour, IsMe: false},
				{PostID: "demo-p-552", SenderID: "u-me", SenderName: "Me", Text: "我看下，周五前把告警阈值文档一起更新。", CreateAt: now - 19*hour, IsMe: true},
			},
		},
		{
			item: Item{
				UnitKey:        "dm:demo-ch-david",
				State:          "waiting",
				PrevState:      "reply",
				NeedsReply:     false,
				WaitingOverdue: true,
				Priority:       "normal",
				Tag:            "vendor",
				Title:          "Waiting on SOC2 report link from David",
				TriggerKind:    "dm",
				ChannelID:      "demo-ch-david",
				ChannelName:    "david.kim",
				ChannelType:    "D",
				LatestPostID:   "demo-p-602",
				SenderID:       "u-david",
				SenderName:     "David Kim",
				Preview:        "Sent you the vendor questionnaire — waiting for legal to share the updated SOC2 PDF.",
				UnreadCount:    0,
				TriggerAt:      now - 32*hour,
				LastActivityAt: now - 30*hour,
				WaitingSince:   int64Ptr(now - 30*hour),
				DesktopURL:     "mattermost://demo.mattermost.local/acme/pl/demo-p-602",
				WebURL:         "https://demo.mattermost.local/acme/pl/demo-p-602",
			},
			msgs: []Message{
				{PostID: "demo-p-601", SenderID: "u-david", SenderName: "David Kim", Text: "Sent you the vendor questionnaire — waiting for legal to share the updated SOC2 PDF.", CreateAt: now - 32*hour, IsMe: false},
				{PostID: "demo-p-602", SenderID: "u-me", SenderName: "Me", Text: "Ping me once legal drops the PDF and I'll finish the sign-off.", CreateAt: now - 30*hour, IsMe: true},
			},
		},
		{
			item: Item{
				UnitKey:        "thread:demo-p-701",
				State:          "waiting",
				PrevState:      "reply",
				NeedsReply:     false,
				WaitingOverdue: false,
				Priority:       "normal",
				Tag:            "hiring",
				TriggerKind:    "thread",
				ChannelID:      "demo-ch-hiring",
				ChannelName:    "eng-hiring",
				ChannelType:    "P",
				TeamName:       "people",
				RootID:         "demo-p-701",
				LatestPostID:   "demo-p-702",
				SenderID:       "u-sara",
				SenderName:     "Sara Lin",
				Preview:        "Waiting on candidate availability for Thursday's systems design panel.",
				UnreadCount:    0,
				TriggerAt:      now - 4*hour,
				LastActivityAt: now - 3*hour,
				WaitingSince:   int64Ptr(now - 3*hour),
				DesktopURL:     "mattermost://demo.mattermost.local/people/pl/demo-p-702",
				WebURL:         "https://demo.mattermost.local/people/pl/demo-p-702",
			},
			msgs: []Message{
				{PostID: "demo-p-701", SenderID: "u-sara", SenderName: "Sara Lin", Text: "Waiting on candidate availability for Thursday's systems design panel.", CreateAt: now - 4*hour, IsMe: false},
				{PostID: "demo-p-702", SenderID: "u-me", SenderName: "Me", Text: "Thursday 14:00-17:00 works on my side.", CreateAt: now - 3*hour, IsMe: true},
			},
		},
		{
			item: Item{
				UnitKey:        "thread:demo-p-801",
				State:          "fyi",
				PrevState:      "reply",
				NeedsReply:     false,
				Priority:       "normal",
				TriggerKind:    "broadcast",
				ChannelID:      "demo-ch-ann",
				ChannelName:    "announcements",
				ChannelType:    "O",
				TeamName:       "engineering",
				RootID:         "",
				LatestPostID:   "demo-p-801",
				SenderID:       "u-ops",
				SenderName:     "Release Bot",
				Preview:        "@channel Staging cluster maintenance scheduled Saturday 02:00-03:00 UTC (15 min downtime).",
				UnreadCount:    1,
				TriggerAt:      now - 5*hour,
				LastActivityAt: now - 5*hour,
				DesktopURL:     "mattermost://demo.mattermost.local/engineering/pl/demo-p-801",
				WebURL:         "https://demo.mattermost.local/engineering/pl/demo-p-801",
			},
			msgs: []Message{
				{PostID: "demo-p-801", SenderID: "u-ops", SenderName: "Release Bot", Text: "@channel Staging cluster maintenance scheduled Saturday 02:00-03:00 UTC (15 min downtime).", CreateAt: now - 5*hour, IsMe: false},
			},
		},
		{
			item: Item{
				UnitKey:        "thread:demo-p-901",
				State:          "fyi",
				PrevState:      "reply",
				NeedsReply:     false,
				Priority:       "normal",
				TriggerKind:    "broadcast",
				ChannelID:      "demo-ch-town",
				ChannelName:    "town-square",
				ChannelType:    "O",
				TeamName:       "engineering",
				RootID:         "demo-p-901",
				LatestPostID:   "demo-p-901",
				SenderID:       "u-hr",
				SenderName:     "王敏",
				Preview:        "@all 本周五下午 3 点 Q4 复盘会改为线上腾讯会议，日程已更新。",
				UnreadCount:    1,
				TriggerAt:      now - 26*hour,
				LastActivityAt: now - 26*hour,
				DesktopURL:     "mattermost://demo.mattermost.local/engineering/pl/demo-p-901",
				WebURL:         "https://demo.mattermost.local/engineering/pl/demo-p-901",
			},
			msgs: []Message{
				{PostID: "demo-p-901", SenderID: "u-hr", SenderName: "王敏", Text: "@all 本周五下午 3 点 Q4 复盘会改为线上腾讯会议，日程已更新。", CreateAt: now - 26*hour, IsMe: false},
			},
		},
		{
			item: Item{
				UnitKey:        "thread:demo-p-1001",
				State:          "snoozed",
				PrevState:      "reply",
				NeedsReply:     true,
				Priority:       "normal",
				Tag:            "q1",
				TriggerKind:    "mention",
				ChannelID:      "demo-ch-product",
				ChannelName:    "product-roadmap",
				ChannelType:    "O",
				TeamName:       "product",
				RootID:         "",
				LatestPostID:   "demo-p-1001",
				SenderID:       "u-claire",
				SenderName:     "Claire Wu",
				Preview:        "@me Mind adding effort estimates for the offline export milestone before Monday?",
				UnreadCount:    1,
				TriggerAt:      now - 9*hour,
				LastActivityAt: now - 9*hour,
				SnoozeUntil:    int64Ptr(now + 3*hour),
				DesktopURL:     "mattermost://demo.mattermost.local/product/pl/demo-p-1001",
				WebURL:         "https://demo.mattermost.local/product/pl/demo-p-1001",
			},
			msgs: []Message{
				{PostID: "demo-p-1001", SenderID: "u-claire", SenderName: "Claire Wu", Text: "@me Mind adding effort estimates for the offline export milestone before Monday?", CreateAt: now - 9*hour, IsMe: false},
			},
		},
		{
			item: Item{
				UnitKey:        "dm:demo-ch-alex",
				State:          "done",
				PrevState:      "reply",
				NeedsReply:     false,
				Priority:       "normal",
				TriggerKind:    "dm",
				ChannelID:      "demo-ch-alex",
				ChannelName:    "alex.rivera",
				ChannelType:    "D",
				LatestPostID:   "demo-p-1102",
				SenderID:       "u-alex",
				SenderName:     "Alex Rivera",
				Preview:        "Thanks, the Grafana dashboard link works now!",
				UnreadCount:    0,
				TriggerAt:      now - 28*hour,
				LastActivityAt: now - 27*hour,
				DesktopURL:     "mattermost://demo.mattermost.local/acme/pl/demo-p-1102",
				WebURL:         "https://demo.mattermost.local/acme/pl/demo-p-1102",
			},
			msgs: []Message{
				{PostID: "demo-p-1101", SenderID: "u-alex", SenderName: "Alex Rivera", Text: "Do you have the updated Grafana link for worker latency?", CreateAt: now - 28*hour, IsMe: false},
				{PostID: "demo-p-1102", SenderID: "u-me", SenderName: "Me", Text: "Just shared it in #platform-infra.", CreateAt: now - 27*hour, IsMe: true},
			},
		},
	}

	for _, entry := range entries {
		if _, err := db.UpsertItem(entry.item); err != nil {
			return err
		}
		for _, m := range entry.msgs {
			m.UnitKey = entry.item.UnitKey
			if err := db.AddMessage(m); err != nil {
				return err
			}
		}
	}

	demoUsers := []struct {
		id          string
		username    string
		displayName string
	}{
		{"u-alice", "alice", "Alice Wang"},
		{"u-bob", "bob", "Bob Smith"},
		{"u-kenji", "kenji", "Kenji Sato"},
		{"u-elena", "elena", "Elena Chen"},
		{"u-lin", "lin", "林致远"},
		{"u-maya", "maya", "Maya Patel"},
		{"u-david", "david", "David Kim"},
		{"u-sara", "sara", "Sara Lin"},
		{"u-claire", "claire", "Claire Wu"},
		{"u-alex", "alex", "Alex Rivera"},
	}
	for _, u := range demoUsers {
		if err := db.UpsertUser(u.id, u.username, u.displayName); err != nil {
			return err
		}
	}

	demoChannels := []Channel{
		{ID: "demo-ch-platform", TeamID: "demo-team-eng", TeamName: "engineering", Type: "O", Name: "platform-infra", DisplayName: "Platform Infra", LastPostAt: now - 6*hour},
		{ID: "demo-ch-design", TeamID: "demo-team-prod", TeamName: "product", Type: "P", Name: "design-review", DisplayName: "Design Review", LastPostAt: now - 52*hour},
		{ID: "demo-ch-random", TeamID: "demo-team-eng", TeamName: "engineering", Type: "O", Name: "random", DisplayName: "Random", LastPostAt: now - 12*hour},
		{ID: "demo-ch-ci-alerts", TeamID: "demo-team-eng", TeamName: "engineering", Type: "O", Name: "ci-alerts", DisplayName: "CI Alerts", LastPostAt: now - 1*hour},
		{ID: "demo-ch-sec", TeamID: "demo-team-eng", TeamName: "engineering", Type: "P", Name: "security-ops", DisplayName: "Security Ops", LastPostAt: now - 2*hour},
		{ID: "demo-ch-backend", TeamID: "demo-team-eng", TeamName: "engineering", Type: "O", Name: "backend", DisplayName: "Backend", LastPostAt: now - 10*hour},
		{ID: "demo-ch-ann", TeamID: "demo-team-eng", TeamName: "engineering", Type: "O", Name: "announcements", DisplayName: "Announcements", LastPostAt: now - 5*hour},
		{ID: "demo-ch-town", TeamID: "demo-team-eng", TeamName: "engineering", Type: "O", Name: "town-square", DisplayName: "Town Square", LastPostAt: now - 26*hour},
		{ID: "demo-ch-product", TeamID: "demo-team-prod", TeamName: "product", Type: "O", Name: "product-roadmap", DisplayName: "Product Roadmap", LastPostAt: now - 9*hour},
		{ID: "demo-ch-hiring", TeamID: "demo-team-people", TeamName: "people", Type: "P", Name: "eng-hiring", DisplayName: "Eng Hiring", LastPostAt: now - 3*hour},
	}
	for _, ch := range demoChannels {
		if err := db.UpsertChannel(ch); err != nil {
			return err
		}
	}
	return nil
}
