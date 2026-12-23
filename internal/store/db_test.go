package store

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func openTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "mm_helper.db"))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestOpenWALAndIdempotent(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "nested", "app.db")
	db1, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open 1 failed: %v", err)
	}
	if err := db1.Close(); err != nil {
		t.Fatalf("Close 1 failed: %v", err)
	}

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open 2 failed: %v", err)
	}
	defer db2.Close()

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var mode string
	if err := raw.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if strings.ToLower(mode) != "wal" {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}
}

func TestKVOperations(t *testing.T) {
	db := openTestDB(t)

	if val, ok, err := db.GetKV("missing"); err != nil || ok || val != "" {
		t.Fatalf("GetKV(missing) = (%q, %v, %v)", val, ok, err)
	}
	if err := db.SetKV("ws_conn_id", "abc-123"); err != nil {
		t.Fatal(err)
	}
	if val, ok, err := db.GetKV("ws_conn_id"); err != nil || !ok || val != "abc-123" {
		t.Fatalf("GetKV = (%q, %v, %v)", val, ok, err)
	}
	if err := db.SetKV("ws_conn_id", "def-456"); err != nil {
		t.Fatal(err)
	}
	if val, ok, err := db.GetKV("ws_conn_id"); err != nil || !ok || val != "def-456" {
		t.Fatalf("GetKV updated = (%q, %v, %v)", val, ok, err)
	}
}

func TestUsersChannelsAndWatermark(t *testing.T) {
	db := openTestDB(t)

	if u, err := db.GetUser("u1"); err != nil || u != nil {
		t.Fatalf("GetUser missing = (%+v, %v)", u, err)
	}
	if err := db.UpsertUser("u1", "alice", "Alice A."); err != nil {
		t.Fatal(err)
	}
	u, err := db.GetUser("u1")
	if err != nil || u == nil || u.Username != "alice" || u.DisplayName != "Alice A." {
		t.Fatalf("GetUser = (%+v, %v)", u, err)
	}
	if err := db.UpsertUser("u1", "alice", "Alice Anderson"); err != nil {
		t.Fatal(err)
	}
	u, _ = db.GetUser("u1")
	if u.DisplayName != "Alice Anderson" {
		t.Fatalf("expected updated display name, got %+v", u)
	}

	// Watermark before channel upsert still creates & persists.
	if err := db.UpdateChannelWatermark("ch1", 1000); err != nil {
		t.Fatal(err)
	}
	ch1, err := db.GetChannel("ch1")
	if err != nil || ch1 == nil || ch1.WatermarkTS != 1000 {
		t.Fatalf("GetChannel after watermark = (%+v, %v)", ch1, err)
	}

	// Channel upsert without watermark_ts must preserve existing watermark_ts.
	if err := db.UpsertChannel(Channel{
		ID:          "ch1",
		TeamID:      "t1",
		TeamName:    "eng",
		Type:        "O",
		Name:        "backend",
		DisplayName: "Backend",
		LastPostAt:  1500,
	}); err != nil {
		t.Fatal(err)
	}
	ch1, _ = db.GetChannel("ch1")
	if ch1.WatermarkTS != 1000 || ch1.TeamName != "eng" || ch1.LastPostAt != 1500 {
		t.Fatalf("unexpected ch1 after upsert: %+v", ch1)
	}

	// Re-upserting without team_name keeps existing team_name.
	if err := db.UpsertChannel(Channel{ID: "ch1", DisplayName: "Backend Core"}); err != nil {
		t.Fatal(err)
	}
	ch1, _ = db.GetChannel("ch1")
	if ch1.TeamName != "eng" || ch1.DisplayName != "Backend Core" {
		t.Fatalf("expected team_name preserved, got %+v", ch1)
	}

	// Watermark is monotonic.
	if err := db.UpdateChannelWatermark("ch1", 800); err != nil {
		t.Fatal(err)
	}
	ch1, _ = db.GetChannel("ch1")
	if ch1.WatermarkTS != 1000 {
		t.Fatalf("watermark regressed to %d", ch1.WatermarkTS)
	}
	if err := db.UpdateChannelWatermark("ch1", 2000); err != nil {
		t.Fatal(err)
	}
	ch1, _ = db.GetChannel("ch1")
	if ch1.WatermarkTS != 2000 {
		t.Fatalf("watermark did not advance: %d", ch1.WatermarkTS)
	}

	if err := db.UpsertChannel(Channel{ID: "ch2", Type: "D", Name: "u1__u2", DisplayName: "Alpha"}); err != nil {
		t.Fatal(err)
	}
	channels, err := db.ListChannels()
	if err != nil {
		t.Fatal(err)
	}
	if len(channels) != 2 || channels[0].ID != "ch2" || channels[1].ID != "ch1" {
		t.Fatalf("unexpected channels ordering: %+v", channels)
	}
}

func TestTrackedThreads(t *testing.T) {
	db := openTestDB(t)

	if tr, err := db.GetTrackedThread("root-1"); err != nil || tr != nil {
		t.Fatalf("missing tracked thread = (%+v, %v)", tr, err)
	}

	if err := db.TouchTrackedThread("root-1", "ch1", 1000, 0); err != nil {
		t.Fatal(err)
	}
	tr, _ := db.GetTrackedThread("root-1")
	if tr.ChannelID != "ch1" || tr.MyLastPostAt != 1000 || tr.LastOtherReplyAt != 0 {
		t.Fatalf("unexpected tracked thread: %+v", tr)
	}

	if err := db.TouchTrackedThread("root-1", "ch1", 0, 1500); err != nil {
		t.Fatal(err)
	}
	tr, _ = db.GetTrackedThread("root-1")
	if tr.MyLastPostAt != 1000 || tr.LastOtherReplyAt != 1500 {
		t.Fatalf("unexpected tracked thread after other reply: %+v", tr)
	}

	// Older timestamps and empty channel must not regress.
	if err := db.TouchTrackedThread("root-1", "", 500, 1200); err != nil {
		t.Fatal(err)
	}
	tr, _ = db.GetTrackedThread("root-1")
	if tr.ChannelID != "ch1" || tr.MyLastPostAt != 1000 || tr.LastOtherReplyAt != 1500 {
		t.Fatalf("tracked thread regressed: %+v", tr)
	}
}

func TestItemsCRUDOrderingQueryAndCounts(t *testing.T) {
	db := openTestDB(t)

	counts, err := db.CountsByState()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range ValidStates {
		if counts[s] != 0 {
			t.Fatalf("expected 0 for %s, got %d", s, counts[s])
		}
	}

	if _, err := db.UpsertItem(Item{
		UnitKey:        "dm:1",
		State:          "reply",
		Priority:       "normal",
		TriggerKind:    "dm",
		SenderName:     "Alice",
		ChannelName:    "alice",
		Preview:        "Regular newest message",
		Note:           "Check billing logs",
		TriggerAt:      1000,
		LastActivityAt: 5000,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpsertItem(Item{
		UnitKey:        "thread:2",
		State:          "reply",
		Priority:       "high",
		Tag:            "release",
		Title:          "Prod Deploy Signoff",
		TriggerKind:    "mention",
		SenderName:     "Bob",
		ChannelName:    "platform-infra",
		Preview:        "Need signoff",
		TriggerAt:      1000,
		LastActivityAt: 2000,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpsertItem(Item{
		UnitKey:        "thread:3",
		State:          "waiting",
		WaitingOverdue: true,
		Priority:       "normal",
		TriggerKind:    "thread",
		SenderName:     "林致远",
		ChannelName:    "db-ops",
		Preview:        "连接池调优待确认",
		TriggerAt:      1000,
		LastActivityAt: 1500,
		WaitingSince:   int64Ptr(1500),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpsertItem(Item{
		UnitKey:        "thread:4",
		State:          "waiting",
		WaitingOverdue: false,
		Priority:       "normal",
		TriggerKind:    "thread",
		SenderName:     "Charlie",
		ChannelName:    "general",
		Preview:        "Fresh waiting item",
		TriggerAt:      1000,
		LastActivityAt: 9000,
		WaitingSince:   int64Ptr(9000),
	}); err != nil {
		t.Fatal(err)
	}

	// High priority sorts ahead of newer normal items.
	replyItems, err := db.ListItems("reply", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(replyItems) != 2 || replyItems[0].UnitKey != "thread:2" || replyItems[1].UnitKey != "dm:1" {
		t.Fatalf("unexpected reply ordering: %+v", replyItems)
	}

	// Overdue waiting sorts ahead of newer non-overdue waiting items.
	waitingItems, err := db.ListItems("waiting", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(waitingItems) != 2 || waitingItems[0].UnitKey != "thread:3" || waitingItems[1].UnitKey != "thread:4" {
		t.Fatalf("unexpected waiting ordering: %+v", waitingItems)
	}

	// Case-insensitive and CJK queries.
	for _, tc := range []struct {
		q    string
		want string
	}{
		{"BILLING", "dm:1"},
		{"PLATFORM", "thread:2"},
		{"RELEASE", "thread:2"},
		{"SIGNOFF", "thread:2"},
		{"连接池", "thread:3"},
	} {
		got, err := db.ListItems("", tc.q)
		if err != nil || len(got) != 1 || got[0].UnitKey != tc.want {
			t.Errorf("query %q = %+v (err=%v), want [%s]", tc.q, got, err, tc.want)
		}
	}

	// UpdateItem non-existent returns nil, nil.
	if item, err := db.UpdateItem("nonexistent", map[string]any{"state": "done"}); err != nil || item != nil {
		t.Fatalf("UpdateItem missing = (%+v, %v)", item, err)
	}

	// UpdateItem with typed nil pointer clears nullable int64 column.
	var nilPtr *int64
	updated, err := db.UpdateItem("thread:3", map[string]any{
		"state":           "task",
		"needs_reply":     true,
		"waiting_overdue": false,
		"waiting_since":   nilPtr,
		"snooze_until":    nil,
		"tag":             "follow-up",
	})
	if err != nil || updated == nil {
		t.Fatalf("UpdateItem failed: %v", err)
	}
	if updated.State != "task" || !updated.NeedsReply || updated.WaitingOverdue || updated.WaitingSince != nil || updated.Tag != "follow-up" {
		t.Fatalf("unexpected updated item: %+v", updated)
	}

	// Verify JSON serialization of Item uses expected snake_case fields and bools/nulls.
	raw, err := json.Marshal(updated)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m["needs_reply"] != true || m["waiting_overdue"] != false || m["snooze_until"] != nil || m["waiting_since"] != nil {
		t.Fatalf("unexpected JSON representation: %s", raw)
	}

	// Validation errors.
	if _, err := db.UpdateItem("dm:1", map[string]any{"state": "invalid_state"}); err == nil {
		t.Error("expected error for invalid state")
	}
	if _, err := db.UpdateItem("dm:1", map[string]any{"priority": "p0"}); err == nil {
		t.Error("expected error for invalid priority")
	}
	if _, err := db.UpdateItem("dm:1", map[string]any{"unknown_col": "x"}); err == nil {
		t.Error("expected error for unknown column")
	}
	if _, err := db.ListItems("bogus", ""); err == nil {
		t.Error("expected error for bogus state filter")
	}

	counts, err = db.CountsByState()
	if err != nil {
		t.Fatal(err)
	}
	wantCounts := map[string]int{
		"reply":   2,
		"task":    1,
		"waiting": 1,
		"fyi":     0,
		"snoozed": 0,
		"done":    0,
	}
	if !reflect.DeepEqual(counts, wantCounts) {
		t.Fatalf("counts = %+v, want %+v", counts, wantCounts)
	}
}

func TestMessagesIdempotencyAndOrdering(t *testing.T) {
	db := openTestDB(t)

	_ = db.AddMessage(Message{UnitKey: "dm:1", PostID: "p2", SenderID: "u2", SenderName: "Bob", Text: "second", CreateAt: 2000, IsMe: false})
	_ = db.AddMessage(Message{UnitKey: "dm:1", PostID: "p1", SenderID: "u1", SenderName: "Me", Text: "first", CreateAt: 1000, IsMe: true})
	_ = db.AddMessage(Message{UnitKey: "dm:1", PostID: "p3", SenderID: "u2", SenderName: "Bob", Text: "third", CreateAt: 3000, IsMe: false})
	// Idempotent update on edited text.
	_ = db.AddMessage(Message{UnitKey: "dm:1", PostID: "p2", SenderID: "u2", SenderName: "Bob", Text: "second (edited)", CreateAt: 2000, IsMe: false})

	msgs, err := db.ListMessages("dm:1", 30)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 3 || msgs[0].PostID != "p1" || msgs[1].PostID != "p2" || msgs[2].PostID != "p3" {
		t.Fatalf("unexpected message order: %+v", msgs)
	}
	if !msgs[0].IsMe || msgs[1].IsMe || msgs[1].Text != "second (edited)" {
		t.Fatalf("unexpected message fields: %+v", msgs)
	}

	latestTwo, err := db.ListMessages("dm:1", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(latestTwo) != 2 || latestTwo[0].PostID != "p2" || latestTwo[1].PostID != "p3" {
		t.Fatalf("unexpected limited messages: %+v", latestTwo)
	}
}

func TestMaintenanceQueriesAndBulkClearFYI(t *testing.T) {
	db := openTestDB(t)

	_, _ = db.UpsertItem(Item{UnitKey: "s1", State: "snoozed", PrevState: "reply", TriggerKind: "dm", TriggerAt: 100, LastActivityAt: 100, SnoozeUntil: int64Ptr(500)})
	_, _ = db.UpsertItem(Item{UnitKey: "s2", State: "snoozed", PrevState: "task", TriggerKind: "dm", TriggerAt: 100, LastActivityAt: 100, SnoozeUntil: int64Ptr(1500)})

	due, err := db.ListDueSnoozes(1000)
	if err != nil || len(due) != 1 || due[0].UnitKey != "s1" {
		t.Fatalf("ListDueSnoozes = %+v err=%v", due, err)
	}

	_, _ = db.UpsertItem(Item{UnitKey: "w_old", State: "waiting", TriggerKind: "dm", TriggerAt: 100, LastActivityAt: 100, WaitingSince: int64Ptr(400)})
	_, _ = db.UpsertItem(Item{UnitKey: "w_new", State: "waiting", TriggerKind: "dm", TriggerAt: 100, LastActivityAt: 900, WaitingSince: int64Ptr(900)})

	if n, err := db.MarkOverdueWaiting(500); err != nil || n != 1 {
		t.Fatalf("MarkOverdueWaiting 1 = (%d, %v)", n, err)
	}
	if n, err := db.MarkOverdueWaiting(500); err != nil || n != 0 {
		t.Fatalf("MarkOverdueWaiting 2 = (%d, %v)", n, err)
	}
	wOld, _ := db.GetItem("w_old")
	wNew, _ := db.GetItem("w_new")
	if !wOld.WaitingOverdue || wNew.WaitingOverdue {
		t.Fatalf("unexpected overdue flags: old=%v new=%v", wOld.WaitingOverdue, wNew.WaitingOverdue)
	}

	_, _ = db.UpsertItem(Item{UnitKey: "f_old", State: "fyi", TriggerKind: "broadcast", TriggerAt: 100, LastActivityAt: 300})
	_, _ = db.UpsertItem(Item{UnitKey: "f_new", State: "fyi", TriggerKind: "broadcast", TriggerAt: 800, LastActivityAt: 800})

	if n, err := db.AutoArchiveOldFYI(500); err != nil || n != 1 {
		t.Fatalf("AutoArchiveOldFYI = (%d, %v)", n, err)
	}
	fOld, _ := db.GetItem("f_old")
	fNew, _ := db.GetItem("f_new")
	if fOld.State != "done" || fNew.State != "fyi" {
		t.Fatalf("unexpected FYI states: old=%s new=%s", fOld.State, fNew.State)
	}

	if n, err := db.BulkClearFYI(); err != nil || n != 1 {
		t.Fatalf("BulkClearFYI = (%d, %v)", n, err)
	}
	fNew, _ = db.GetItem("f_new")
	if fNew.State != "done" {
		t.Fatalf("expected f_new archived to done, got %s", fNew.State)
	}
}

func TestSeedDemoDataCompleteAndIdempotent(t *testing.T) {
	db := openTestDB(t)

	if err := db.SeedDemoData(); err != nil {
		t.Fatalf("SeedDemoData failed: %v", err)
	}
	counts, err := db.CountsByState()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range ValidStates {
		if counts[s] < 1 {
			t.Errorf("expected >= 1 demo item in state %q, got %d", s, counts[s])
		}
	}

	items, err := db.ListItems("", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) < 10 {
		t.Fatalf("expected >= 10 demo items, got %d", len(items))
	}
	hasHigh := false
	hasOverdue := false
	for _, it := range items {
		if it.Priority == "high" {
			hasHigh = true
		}
		if it.WaitingOverdue {
			hasOverdue = true
		}
		msgs, err := db.ListMessages(it.UnitKey, 30)
		if err != nil || len(msgs) < 1 {
			t.Errorf("expected messages for demo item %s, got %d (err=%v)", it.UnitKey, len(msgs), err)
		}
	}
	if !hasHigh || !hasOverdue {
		t.Fatalf("demo data missing high=%v or overdue=%v", hasHigh, hasOverdue)
	}

	// Idempotent second call.
	if err := db.SeedDemoData(); err != nil {
		t.Fatalf("second SeedDemoData failed: %v", err)
	}
	items2, _ := db.ListItems("", "")
	if len(items2) != len(items) {
		t.Fatalf("SeedDemoData duplicated items: %d -> %d", len(items), len(items2))
	}

	// Verify demo tasks have overdue, today, and future DueAt values, and zero /_redirect/pl/ links.
	now := nowMs()
	tasks, err := db.ListItems("task", "")
	if err != nil {
		t.Fatal(err)
	}
	hasOverdueDue := false
	hasUpcomingDue := false
	for _, tk := range tasks {
		if tk.DueAt == nil {
			continue
		}
		if *tk.DueAt < now {
			hasOverdueDue = true
		} else {
			hasUpcomingDue = true
		}
	}
	if !hasOverdueDue || !hasUpcomingDue {
		t.Fatalf("expected demo tasks with overdue and upcoming DueAt, got %+v", tasks)
	}
	for _, it := range items {
		if strings.Contains(it.WebURL, "/_redirect/pl/") || strings.Contains(it.DesktopURL, "/_redirect/pl/") {
			t.Fatalf("demo item %s still has /_redirect/pl/ link: web=%s desktop=%s", it.UnitKey, it.WebURL, it.DesktopURL)
		}
	}
}

func TestDueAtMigrationSortingFilteredCountAndRepairLinks(t *testing.T) {
	// 1. Legacy v0.1 DB without due_at column migrates idempotently on Open.
	legacyPath := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite", legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	legacyDDL := `
	CREATE TABLE items (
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
		desktop_url TEXT DEFAULT '',
		web_url TEXT DEFAULT '',
		updated_at INTEGER NOT NULL
	);
	INSERT INTO items (
		unit_key, state, trigger_kind, channel_name, channel_type,
		trigger_at, last_activity_at, desktop_url, web_url, updated_at
	) VALUES (
		'dm:legacy-1', 'reply', 'dm', 'alice', 'D',
		1000, 1000,
		'mattermost://chat.example.com/_redirect/pl/p-old',
		'https://chat.example.com/_redirect/pl/p-old',
		1000
	);`
	if _, err := raw.Exec(legacyDDL); err != nil {
		t.Fatalf("seed legacy db: %v", err)
	}
	_ = raw.Close()

	db, err := Open(legacyPath)
	if err != nil {
		t.Fatalf("Open legacy db failed: %v", err)
	}
	legacyItem, err := db.GetItem("dm:legacy-1")
	if err != nil || legacyItem == nil || legacyItem.DueAt != nil {
		t.Fatalf("legacy item after migration = (%+v, %v)", legacyItem, err)
	}
	_ = db.Close()

	// Re-opening is idempotent.
	db, err = Open(legacyPath)
	if err != nil {
		t.Fatalf("re-open migrated db failed: %v", err)
	}
	defer db.Close()

	// 2. RepairRedirectLinks fixes /_redirect/pl/ rows and leaves team links untouched.
	_, _ = db.UpsertItem(Item{
		UnitKey:        "thread:good-1",
		State:          "reply",
		Priority:       "high",
		Tag:            "Release",
		TriggerKind:    "mention",
		ChannelID:      "ch-plat",
		ChannelName:    "platform-infra",
		ChannelType:    "O",
		TeamName:       "eng",
		TriggerAt:      2000,
		LastActivityAt: 2000,
		WebURL:         "https://chat.example.com/eng/pl/p-good",
		DesktopURL:     "mattermost://chat.example.com/eng/pl/p-good",
	})
	if n, err := db.RepairRedirectLinks("https://chat.example.com", ""); err != nil || n != 0 {
		t.Fatalf("RepairRedirectLinks with empty team = (%d, %v), want (0, nil)", n, err)
	}
	repaired, err := db.RepairRedirectLinks("https://chat.example.com", "acme")
	if err != nil || repaired != 1 {
		t.Fatalf("RepairRedirectLinks = (%d, %v), want (1, nil)", repaired, err)
	}
	fixed, _ := db.GetItem("dm:legacy-1")
	if fixed.WebURL != "https://chat.example.com/acme/pl/p-old" || fixed.DesktopURL != "mattermost://chat.example.com/acme/pl/p-old" {
		t.Fatalf("unexpected repaired links: web=%s desktop=%s", fixed.WebURL, fixed.DesktopURL)
	}
	good, _ := db.GetItem("thread:good-1")
	if good.WebURL != "https://chat.example.com/eng/pl/p-good" {
		t.Fatalf("existing team link was unexpectedly modified: %s", good.WebURL)
	}
	if n2, err := db.RepairRedirectLinks("https://chat.example.com", "acme"); err != nil || n2 != 0 {
		t.Fatalf("second RepairRedirectLinks should be idempotent, got (%d, %v)", n2, err)
	}

	// 3. CountReplyAndVIP counts state='reply' and high priority subset.
	replyCnt, vipCnt, err := db.CountReplyAndVIP()
	if err != nil || replyCnt != 2 || vipCnt != 1 {
		t.Fatalf("CountReplyAndVIP = (%d, %d, %v), want (2, 1, nil)", replyCnt, vipCnt, err)
	}

	// 4. ListItemsFiltered by channelFilter (#channel, DM) and tagFilter.
	dmOnly, err := db.ListItemsFiltered("reply", "", "DM", "")
	if err != nil || len(dmOnly) != 1 || dmOnly[0].UnitKey != "dm:legacy-1" {
		t.Fatalf("channelFilter=DM got %+v err=%v", dmOnly, err)
	}
	chOnly, err := db.ListItemsFiltered("reply", "", "#Platform-Infra", "")
	if err != nil || len(chOnly) != 1 || chOnly[0].UnitKey != "thread:good-1" {
		t.Fatalf("channelFilter=#Platform-Infra got %+v err=%v", chOnly, err)
	}
	tagOnly, err := db.ListItemsFiltered("", "", "", "release")
	if err != nil || len(tagOnly) != 1 || tagOnly[0].UnitKey != "thread:good-1" {
		t.Fatalf("tagFilter=release got %+v err=%v", tagOnly, err)
	}

	// 5. Task ordering by overdue -> priority -> due_at ASC -> no due_at (last_activity DESC).
	now := nowMs()
	const hr int64 = 3_600_000
	tasks := []Item{
		{UnitKey: "t:no-due-old", State: "task", Priority: "normal", TriggerKind: "emoji", TriggerAt: now - 10*hr, LastActivityAt: now - 10*hr},
		{UnitKey: "t:no-due-new", State: "task", Priority: "normal", TriggerKind: "emoji", TriggerAt: now - 1*hr, LastActivityAt: now - 1*hr},
		{UnitKey: "t:future-later", State: "task", Priority: "normal", TriggerKind: "emoji", TriggerAt: now, LastActivityAt: now, DueAt: int64Ptr(now + 48*hr)},
		{UnitKey: "t:future-sooner", State: "task", Priority: "normal", TriggerKind: "emoji", TriggerAt: now, LastActivityAt: now, DueAt: int64Ptr(now + 6*hr)},
		{UnitKey: "t:high-no-due", State: "task", Priority: "high", TriggerKind: "emoji", TriggerAt: now, LastActivityAt: now},
		{UnitKey: "t:high-future", State: "task", Priority: "high", TriggerKind: "emoji", TriggerAt: now, LastActivityAt: now, DueAt: int64Ptr(now + 12*hr)},
		{UnitKey: "t:overdue-normal", State: "task", Priority: "normal", TriggerKind: "emoji", TriggerAt: now, LastActivityAt: now, DueAt: int64Ptr(now - 2*hr)},
		{UnitKey: "t:overdue-high", State: "task", Priority: "high", TriggerKind: "emoji", TriggerAt: now, LastActivityAt: now, DueAt: int64Ptr(now - 1*hr)},
	}
	for _, tk := range tasks {
		if _, err := db.UpsertItem(tk); err != nil {
			t.Fatalf("upsert %s: %v", tk.UnitKey, err)
		}
	}
	ordered, err := db.ListItems("task", "")
	if err != nil {
		t.Fatal(err)
	}
	gotKeys := make([]string, len(ordered))
	for i, it := range ordered {
		gotKeys[i] = it.UnitKey
	}
	wantKeys := []string{
		"t:overdue-high",
		"t:overdue-normal",
		"t:high-future",
		"t:high-no-due",
		"t:future-sooner",
		"t:future-later",
		"t:no-due-new",
		"t:no-due-old",
	}
	if !reflect.DeepEqual(gotKeys, wantKeys) {
		t.Fatalf("task order mismatch:\ngot:  %v\nwant: %v", gotKeys, wantKeys)
	}

	// 6. UpdateItem sets & clears due_at and restores Undo snapshot fields cleanly.
	dueVal := now + 24*hr
	waitVal := now - 3*hr
	snoozeVal := now + 4*hr
	patched, err := db.UpdateItem("t:no-due-new", map[string]any{
		"due_at":          dueVal,
		"waiting_since":   waitVal,
		"snooze_until":    snoozeVal,
		"prev_state":      "waiting",
		"needs_reply":     true,
		"waiting_overdue": true,
		"unread_count":    3,
	})
	if err != nil || patched == nil || patched.DueAt == nil || *patched.DueAt != dueVal ||
		patched.WaitingSince == nil || *patched.WaitingSince != waitVal ||
		patched.SnoozeUntil == nil || *patched.SnoozeUntil != snoozeVal ||
		patched.PrevState != "waiting" || !patched.NeedsReply || !patched.WaitingOverdue || patched.UnreadCount != 3 {
		t.Fatalf("unexpected patched snapshot item: %+v err=%v", patched, err)
	}
	cleared, err := db.UpdateItem("t:no-due-new", map[string]any{"due_at": nil})
	if err != nil || cleared == nil || cleared.DueAt != nil {
		t.Fatalf("expected cleared due_at, got %+v err=%v", cleared, err)
	}
}

func TestMemoryDBValidationEmptyJSONAndConcurrency(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) failed: %v", err)
	}
	defer db.Close()

	// Empty list results must marshal as [] rather than null.
	items, err := db.ListItems("", "")
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := db.ListMessages("missing", 10)
	if err != nil {
		t.Fatal(err)
	}
	chs, err := db.ListChannels()
	if err != nil {
		t.Fatal(err)
	}
	due, err := db.ListDueSnoozes(1000)
	if err != nil {
		t.Fatal(err)
	}
	for name, slice := range map[string]any{
		"items":    items,
		"messages": msgs,
		"channels": chs,
		"due":      due,
	} {
		b, _ := json.Marshal(slice)
		if string(b) != "[]" {
			t.Errorf("%s marshaled to %s, want []", name, b)
		}
	}

	// UpsertItem validation & defaults.
	if _, err := db.UpsertItem(Item{TriggerKind: "dm"}); err == nil {
		t.Error("expected error for empty unit_key")
	}
	if _, err := db.UpsertItem(Item{UnitKey: "dm:x"}); err == nil {
		t.Error("expected error for empty trigger_kind")
	}
	if _, err := db.UpsertItem(Item{UnitKey: "dm:x", State: "bad", TriggerKind: "dm"}); err == nil {
		t.Error("expected error for invalid state")
	}
	if _, err := db.UpsertItem(Item{UnitKey: "dm:x", PrevState: "bad", TriggerKind: "dm"}); err == nil {
		t.Error("expected error for invalid prev_state")
	}
	if _, err := db.UpsertItem(Item{UnitKey: "dm:x", Priority: "bad", TriggerKind: "dm"}); err == nil {
		t.Error("expected error for invalid priority")
	}
	if err := db.UpsertChannel(Channel{}); err == nil {
		t.Error("expected error for channel with empty ID")
	}

	created, err := db.UpsertItem(Item{UnitKey: "dm:default", TriggerKind: "dm"})
	if err != nil {
		t.Fatalf("UpsertItem defaults failed: %v", err)
	}
	if created.State != "reply" || created.PrevState != "reply" || created.Priority != "normal" ||
		created.TriggerAt == 0 || created.LastActivityAt == 0 || created.UpdatedAt == 0 {
		t.Fatalf("unexpected defaulted item: %+v", created)
	}

	// Empty patch returns existing item cleanly; invalid patch types rejected.
	same, err := db.UpdateItem("dm:default", map[string]any{})
	if err != nil || same == nil || same.UnitKey != "dm:default" {
		t.Fatalf("empty UpdateItem = (%+v, %v)", same, err)
	}
	if _, err := db.UpdateItem("dm:default", map[string]any{"needs_reply": "yes"}); err == nil {
		t.Error("expected error for string needs_reply")
	}
	if _, err := db.UpdateItem("dm:default", map[string]any{"snooze_until": "later"}); err == nil {
		t.Error("expected error for string snooze_until")
	}
	if _, err := db.UpdateItem("dm:default", map[string]any{"title": 123}); err == nil {
		t.Error("expected error for int title")
	}

	// Concurrent reads and writes must be race-free.
	done := make(chan struct{})
	for i := 0; i < 6; i++ {
		go func(id int) {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 15; j++ {
				_ = db.SetKV("k", "v")
				_, _, _ = db.GetKV("k")
				_, _ = db.UpdateItem("dm:default", map[string]any{"unread_count": j, "needs_reply": j%2 == 0})
				_, _ = db.ListItems("", "")
				_, _ = db.CountsByState()
			}
		}(i)
	}
	for i := 0; i < 6; i++ {
		<-done
	}
}

func TestMessageFilesReactionsMigrationAndDelta(t *testing.T) {
	// 1. Legacy DB missing files_json and reactions_json migrates idempotently on Open.
	legacyPath := filepath.Join(t.TempDir(), "legacy_msgs.db")
	raw, err := sql.Open("sqlite", legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	legacyDDL := `
	CREATE TABLE messages (
		post_id TEXT PRIMARY KEY,
		unit_key TEXT NOT NULL,
		sender_id TEXT DEFAULT '',
		sender_name TEXT DEFAULT '',
		text TEXT DEFAULT '',
		create_at INTEGER NOT NULL,
		is_me INTEGER DEFAULT 0
	);
	INSERT INTO messages (post_id, unit_key, sender_id, sender_name, text, create_at, is_me)
	VALUES ('p-old', 'thread:p-old', 'u1', 'Alice', 'legacy text', 1000, 0);`
	if _, err := raw.Exec(legacyDDL); err != nil {
		t.Fatalf("seed legacy messages: %v", err)
	}
	_ = raw.Close()

	db, err := Open(legacyPath)
	if err != nil {
		t.Fatalf("Open legacy messages db: %v", err)
	}
	msg, err := db.GetMessage("p-old")
	if err != nil || msg == nil || msg.Text != "legacy text" || len(msg.Files) != 0 || len(msg.Reactions) != 0 {
		t.Fatalf("legacy message after migration = (%+v, %v)", msg, err)
	}
	_ = db.Close()

	// Re-open is idempotent.
	db, err = Open(legacyPath)
	if err != nil {
		t.Fatalf("re-open migrated messages db: %v", err)
	}
	defer db.Close()

	if missing, err := db.GetMessage("does-not-exist"); err != nil || missing != nil {
		t.Fatalf("GetMessage(missing) = (%+v, %v)", missing, err)
	}

	// 2. AddMessage serializes/deserializes files & reactions and preserves them on empty conflict updates.
	files := []FileAttachment{
		{ID: "f1", Name: "chart.png", Extension: "png", MimeType: "image/png", Size: 2048, Width: 640, Height: 360, HasPreview: true},
	}
	rx := []MessageReaction{
		{EmojiName: "eyes", Count: 1, Me: false},
	}
	if err := db.AddMessage(Message{
		PostID:     "p-rich",
		UnitKey:    "thread:p-rich",
		SenderID:   "u1",
		SenderName: "Alice",
		Text:       "initial",
		CreateAt:   2000,
		Files:      files,
		Reactions:  rx,
	}); err != nil {
		t.Fatalf("AddMessage rich: %v", err)
	}

	// Empty Files/Reactions on conflict must preserve existing files_json & reactions_json.
	if err := db.AddMessage(Message{
		PostID:     "p-rich",
		UnitKey:    "thread:p-rich",
		SenderID:   "u1",
		SenderName: "Alice",
		Text:       "edited text",
		CreateAt:   2000,
	}); err != nil {
		t.Fatalf("AddMessage conflict update: %v", err)
	}

	got, err := db.GetMessage("p-rich")
	if err != nil || got == nil || got.Text != "edited text" || !reflect.DeepEqual(got.Files, files) || !reflect.DeepEqual(got.Reactions, rx) {
		t.Fatalf("expected preserved files & reactions after edit, got %+v err=%v", got, err)
	}

	// 3. ApplyMessageReactionDelta: missing post -> (nil, false, nil).
	if r, found, err := db.ApplyMessageReactionDelta("missing-post", "+1", true, true); err != nil || found || r != nil {
		t.Fatalf("ApplyMessageReactionDelta(missing) = (%+v, %v, %v)", r, found, err)
	}

	// Self add with colons/spaces/uppercase -> normalized, count=1, Me=true.
	r, found, err := db.ApplyMessageReactionDelta("p-rich", " :+1: ", true, true)
	if err != nil || !found || len(r) != 2 || r[1].EmojiName != "+1" || r[1].Count != 1 || !r[1].Me {
		t.Fatalf("self add +1 = (%+v, %v, %v)", r, found, err)
	}

	// Idempotency guard: second self-add (e.g. WS self-echo) must NOT double-count!
	r, found, err = db.ApplyMessageReactionDelta("p-rich", "+1", true, true)
	if err != nil || !found || len(r) != 2 || r[1].Count != 1 || !r[1].Me {
		t.Fatalf("duplicate self-add must be idempotent, got (%+v, %v, %v)", r, found, err)
	}

	// Another user adds +1 -> count=2, Me stays true.
	r, found, err = db.ApplyMessageReactionDelta("p-rich", "+1", false, true)
	if err != nil || !found || r[1].Count != 2 || !r[1].Me {
		t.Fatalf("other user add +1 = (%+v, %v, %v)", r, found, err)
	}

	// Self removes +1 -> count=1, Me=false.
	r, found, err = db.ApplyMessageReactionDelta("p-rich", "+1", true, false)
	if err != nil || !found || r[1].Count != 1 || r[1].Me {
		t.Fatalf("self remove +1 = (%+v, %v, %v)", r, found, err)
	}

	// Idempotency guard: duplicate self-remove must NOT decrement other user's count!
	r, found, err = db.ApplyMessageReactionDelta("p-rich", "+1", true, false)
	if err != nil || !found || len(r) != 2 || r[1].Count != 1 || r[1].Me {
		t.Fatalf("duplicate self-remove must be idempotent, got (%+v, %v, %v)", r, found, err)
	}

	// Other user removes +1 -> count=0 -> entry removed completely!
	r, found, err = db.ApplyMessageReactionDelta("p-rich", "+1", false, false)
	if err != nil || !found || len(r) != 1 || r[0].EmojiName != "eyes" {
		t.Fatalf("other user remove +1 should delete entry, got (%+v, %v, %v)", r, found, err)
	}

	// UpdateMessageFiles & UpdateMessageReactions replace/clear cleanly.
	if err := db.UpdateMessageFiles("p-rich", nil); err != nil {
		t.Fatalf("UpdateMessageFiles(nil): %v", err)
	}
	if err := db.UpdateMessageReactions("p-rich", nil); err != nil {
		t.Fatalf("UpdateMessageReactions(nil): %v", err)
	}
	cleared, _ := db.GetMessage("p-rich")
	if len(cleared.Files) != 0 || len(cleared.Reactions) != 0 {
		t.Fatalf("expected cleared files & reactions, got %+v", cleared)
	}

	// 4. Verify SeedDemoData enriches demo-p-101 with Markdown, reactions, and sample attachments.
	demoDB := openTestDB(t)
	if err := demoDB.SeedDemoData(); err != nil {
		t.Fatalf("SeedDemoData: %v", err)
	}
	demoMsg, err := demoDB.GetMessage("demo-p-101")
	if err != nil || demoMsg == nil {
		t.Fatalf("demo-p-101 missing: %v", err)
	}
	for _, snippet := range []string{"**v2.14.3**", "`42ms`", "```bash", "- ", "> ", "https://"} {
		if !strings.Contains(demoMsg.Text, snippet) {
			t.Errorf("demo-p-101 missing markdown sample %q", snippet)
		}
	}
	if len(demoMsg.Files) != 2 || demoMsg.Files[0].ID != "demo-file-img-01" || demoMsg.Files[1].ID != "demo-file-doc-01" {
		t.Fatalf("unexpected demo-p-101 files: %+v", demoMsg.Files)
	}
	if len(demoMsg.Reactions) < 2 || demoMsg.Reactions[0].EmojiName != "eyes" || demoMsg.Reactions[1].EmojiName != "+1" || !demoMsg.Reactions[1].Me {
		t.Fatalf("unexpected demo-p-101 reactions: %+v", demoMsg.Reactions)
	}
}

func TestUserIsBotPersistencePermissionsAndAtomicBulkOps(t *testing.T) {
	// 1. Legacy DB missing users.is_bot migrates idempotently and persists is_bot across reopen.
	dbPath := filepath.Join(t.TempDir(), "sub", "mm_helper.db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`CREATE TABLE users (id TEXT PRIMARY KEY, username TEXT NOT NULL DEFAULT '', display_name TEXT NOT NULL DEFAULT '', updated_at INTEGER NOT NULL);`); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open migrated db: %v", err)
	}
	if runtime.GOOS != "windows" {
		if info, statErr := os.Stat(dbPath); statErr == nil && info.Mode().Perm() != 0o600 {
			t.Fatalf("db perm = %o, want 0600", info.Mode().Perm())
		}
	}
	if err := db.UpsertUserWithBot("u-bot-1", "alertbot", "Alert Bot", true); err != nil {
		t.Fatalf("UpsertUserWithBot: %v", err)
	}
	// Plain UpsertUser preserves existing is_bot flag on conflict.
	if err := db.UpsertUser("u-bot-1", "alertbot", "Alert Bot v2"); err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}
	_ = db.Close()

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	defer db2.Close()

	u, err := db2.GetUser("u-bot-1")
	if err != nil || u == nil || !u.IsBot || u.DisplayName != "Alert Bot v2" {
		t.Fatalf("expected persisted is_bot=true after reopen, got %+v err=%v", u, err)
	}

	// 2. BulkClearFYIWithItems atomically snapshots and clears FYI items.
	_, _ = db2.UpsertItem(Item{UnitKey: "thread:f1", State: "fyi", TriggerKind: "broadcast"})
	_, _ = db2.UpsertItem(Item{UnitKey: "thread:r1", State: "reply", TriggerKind: "mention"})
	cleared, err := db2.BulkClearFYIWithItems()
	if err != nil || len(cleared) != 1 || cleared[0].UnitKey != "thread:f1" {
		t.Fatalf("BulkClearFYIWithItems = (%+v, %v)", cleared, err)
	}
	f1After, _ := db2.GetItem("thread:f1")
	if f1After == nil || f1After.State != "done" {
		t.Fatalf("expected thread:f1 archived to done, got %+v", f1After)
	}

	// 3. BulkUpdateItems rolls back all updates if any entry fails validation.
	if _, err := db2.BulkUpdateItems([]BulkItemUpdate{
		{UnitKey: "thread:f1", Patch: map[string]any{"state": "fyi"}},
		{UnitKey: "thread:r1", Patch: map[string]any{"state": "not-a-valid-state"}},
	}); err == nil {
		t.Fatalf("expected BulkUpdateItems error on invalid state")
	}
	f1StillDone, _ := db2.GetItem("thread:f1")
	if f1StillDone == nil || f1StillDone.State != "done" {
		t.Fatalf("BulkUpdateItems must remain atomic on validation failure, got %+v", f1StillDone)
	}
	n, err := db2.BulkUpdateItems([]BulkItemUpdate{
		{UnitKey: "thread:f1", Patch: map[string]any{"state": "fyi"}},
	})
	if err != nil || n != 1 {
		t.Fatalf("BulkUpdateItems valid = (%d, %v)", n, err)
	}
}
