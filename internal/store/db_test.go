package store

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"reflect"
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
