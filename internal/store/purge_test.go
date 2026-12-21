package store

import (
	"encoding/json"
	"testing"
)

func TestPurgeOldDoneProtectionAndPreservation(t *testing.T) {
	db := openTestDB(t)

	cutoff := int64(10_000)

	// Seed tracked_threads and channels that MUST remain untouched across purges.
	if err := db.TouchTrackedThread("root-keep", "ch-keep", 5000, 6000); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertChannel(Channel{
		ID:          "ch-keep",
		TeamName:    "eng",
		Type:        "O",
		Name:        "platform-infra",
		DisplayName: "Platform Infra",
		WatermarkTS: 9000,
	}); err != nil {
		t.Fatal(err)
	}

	seedItem := func(it Item, postIDs ...string) {
		t.Helper()
		if _, err := db.UpsertItem(it); err != nil {
			t.Fatalf("upsert %s: %v", it.UnitKey, err)
		}
		for i, pid := range postIDs {
			if err := db.AddMessage(Message{
				PostID:     pid,
				UnitKey:    it.UnitKey,
				SenderID:   "u-alice",
				SenderName: "Alice",
				Text:       "msg " + pid,
				CreateAt:   int64(1000 + i),
			}); err != nil {
				t.Fatalf("add message %s: %v", pid, err)
			}
		}
	}

	// 1. Old unprotected done items (<= cutoff, including whitespace-only note/tag) -> PURGED.
	seedItem(Item{
		UnitKey: "done:old-plain", State: "done", TriggerKind: "dm",
		TriggerAt: 1000, LastActivityAt: 1000, UpdatedAt: cutoff - 1,
	}, "p-old-plain-1", "p-old-plain-2")
	seedItem(Item{
		UnitKey: "done:exact-cutoff", State: "done", TriggerKind: "mention",
		Note: "   \t\n ", Tag: "   ",
		TriggerAt: 1000, LastActivityAt: 1000, UpdatedAt: cutoff,
	}, "p-exact-1")

	// 2. Recent done item (> cutoff) -> KEPT.
	seedItem(Item{
		UnitKey: "done:recent", State: "done", TriggerKind: "dm",
		TriggerAt: 1000, LastActivityAt: 1000, UpdatedAt: cutoff + 1,
	}, "p-recent-1")

	// 3. Old done items protected by note, tag, or due_at -> KEPT.
	seedItem(Item{
		UnitKey: "done:with-note", State: "done", TriggerKind: "mention",
		Note: "Important audit reference",
		TriggerAt: 1000, LastActivityAt: 1000, UpdatedAt: cutoff - 500,
	}, "p-note-1")
	seedItem(Item{
		UnitKey: "done:with-tag", State: "done", TriggerKind: "mention",
		Tag: "release",
		TriggerAt: 1000, LastActivityAt: 1000, UpdatedAt: cutoff - 500,
	}, "p-tag-1")
	seedItem(Item{
		UnitKey: "done:with-due", State: "done", TriggerKind: "emoji",
		DueAt: int64Ptr(50_000),
		TriggerAt: 1000, LastActivityAt: 1000, UpdatedAt: cutoff - 500,
	}, "p-due-1")

	// 4. Old non-done items across all other states -> KEPT.
	for _, st := range []string{"reply", "task", "waiting", "fyi", "snoozed"} {
		seedItem(Item{
			UnitKey: "active:" + st, State: st, TriggerKind: "dm",
			TriggerAt: 1000, LastActivityAt: 1000, UpdatedAt: cutoff - 500,
		}, "p-active-"+st)
	}

	deleted, err := db.PurgeOldDone(cutoff)
	if err != nil {
		t.Fatalf("PurgeOldDone failed: %v", err)
	}
	if deleted != 2 {
		t.Fatalf("PurgeOldDone deleted = %d, want 2", deleted)
	}

	// Deleted items and their messages are gone.
	for _, key := range []string{"done:old-plain", "done:exact-cutoff"} {
		if it, err := db.GetItem(key); err != nil || it != nil {
			t.Fatalf("expected %s purged, got %+v err=%v", key, it, err)
		}
	}
	for _, pid := range []string{"p-old-plain-1", "p-old-plain-2", "p-exact-1"} {
		if has, err := db.HasMessage(pid); err != nil || has {
			t.Fatalf("expected message %s deleted, got has=%v err=%v", pid, has, err)
		}
	}

	// Recent, protected, and non-done items (and their messages) remain intact.
	kept := map[string]string{
		"done:recent":    "p-recent-1",
		"done:with-note": "p-note-1",
		"done:with-tag":  "p-tag-1",
		"done:with-due":  "p-due-1",
		"active:reply":   "p-active-reply",
		"active:task":    "p-active-task",
		"active:waiting": "p-active-waiting",
		"active:fyi":     "p-active-fyi",
		"active:snoozed": "p-active-snoozed",
	}
	for key, pid := range kept {
		if it, err := db.GetItem(key); err != nil || it == nil {
			t.Fatalf("expected %s kept, got %+v err=%v", key, it, err)
		}
		if has, err := db.HasMessage(pid); err != nil || !has {
			t.Fatalf("expected message %s kept, got has=%v err=%v", pid, has, err)
		}
	}

	// tracked_threads and channels remain untouched.
	if tr, err := db.GetTrackedThread("root-keep"); err != nil || tr == nil || tr.MyLastPostAt != 5000 {
		t.Fatalf("tracked_threads altered: %+v err=%v", tr, err)
	}
	if ch, err := db.GetChannel("ch-keep"); err != nil || ch == nil || ch.WatermarkTS != 9000 {
		t.Fatalf("channels altered: %+v err=%v", ch, err)
	}

	// Idempotent second call deletes 0.
	if n2, err := db.PurgeOldDone(cutoff); err != nil || n2 != 0 {
		t.Fatalf("second PurgeOldDone = (%d, %v), want (0, nil)", n2, err)
	}
}

func TestBulkClearDoneDeletesProtectedAndPreservesNonDone(t *testing.T) {
	db := openTestDB(t)

	if err := db.TouchTrackedThread("root-1", "ch-1", 1000, 2000); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertChannel(Channel{ID: "ch-1", Type: "O", Name: "dev", DisplayName: "Dev", WatermarkTS: 4000}); err != nil {
		t.Fatal(err)
	}

	// Empty DB returns 0 cleanly.
	if n, err := db.BulkClearDone(); err != nil || n != 0 {
		t.Fatalf("BulkClearDone on empty db = (%d, %v), want (0, nil)", n, err)
	}

	items := []struct {
		item   Item
		postID string
	}{
		{Item{UnitKey: "done:plain", State: "done", TriggerKind: "dm", TriggerAt: 100, LastActivityAt: 100}, "p-d1"},
		{Item{UnitKey: "done:note", State: "done", Note: "keep note", TriggerKind: "dm", TriggerAt: 100, LastActivityAt: 100}, "p-d2"},
		{Item{UnitKey: "done:tag", State: "done", Tag: "audit", TriggerKind: "mention", TriggerAt: 100, LastActivityAt: 100}, "p-d3"},
		{Item{UnitKey: "done:due", State: "done", DueAt: int64Ptr(99999), TriggerKind: "emoji", TriggerAt: 100, LastActivityAt: 100}, "p-d4"},
		{Item{UnitKey: "open:reply", State: "reply", TriggerKind: "dm", TriggerAt: 100, LastActivityAt: 100}, "p-r1"},
		{Item{UnitKey: "open:task", State: "task", Note: "todo", TriggerKind: "emoji", TriggerAt: 100, LastActivityAt: 100}, "p-t1"},
	}
	for _, tc := range items {
		if _, err := db.UpsertItem(tc.item); err != nil {
			t.Fatal(err)
		}
		if err := db.AddMessage(Message{
			PostID: tc.postID, UnitKey: tc.item.UnitKey, SenderName: "Alice", Text: "hi", CreateAt: 100,
		}); err != nil {
			t.Fatal(err)
		}
	}

	deleted, err := db.BulkClearDone()
	if err != nil {
		t.Fatalf("BulkClearDone failed: %v", err)
	}
	if deleted != 4 {
		t.Fatalf("BulkClearDone deleted = %d, want 4", deleted)
	}

	counts, err := db.CountsByState()
	if err != nil {
		t.Fatal(err)
	}
	if counts["done"] != 0 || counts["reply"] != 1 || counts["task"] != 1 {
		t.Fatalf("unexpected counts after BulkClearDone: %+v", counts)
	}

	for _, pid := range []string{"p-d1", "p-d2", "p-d3", "p-d4"} {
		if has, err := db.HasMessage(pid); err != nil || has {
			t.Fatalf("expected done message %s removed, got has=%v err=%v", pid, has, err)
		}
	}
	for _, pid := range []string{"p-r1", "p-t1"} {
		if has, err := db.HasMessage(pid); err != nil || !has {
			t.Fatalf("expected non-done message %s preserved, got has=%v err=%v", pid, has, err)
		}
	}

	if tr, _ := db.GetTrackedThread("root-1"); tr == nil {
		t.Fatalf("expected tracked_threads preserved")
	}
	if ch, _ := db.GetChannel("ch-1"); ch == nil || ch.WatermarkTS != 4000 {
		t.Fatalf("expected channels preserved, got %+v", ch)
	}
}

func TestHasMessageListUsersAndDemoDirectorySeed(t *testing.T) {
	db := openTestDB(t)

	// HasMessage empty/missing -> false.
	if has, err := db.HasMessage(""); err != nil || has {
		t.Fatalf("HasMessage('') = (%v, %v), want (false, nil)", has, err)
	}
	if has, err := db.HasMessage("p-missing"); err != nil || has {
		t.Fatalf("HasMessage(missing) = (%v, %v), want (false, nil)", has, err)
	}
	if err := db.AddMessage(Message{PostID: "p-1", UnitKey: "dm:1", Text: "hello", CreateAt: 100}); err != nil {
		t.Fatal(err)
	}
	if has, err := db.HasMessage("p-1"); err != nil || !has {
		t.Fatalf("HasMessage(p-1) = (%v, %v), want (true, nil)", has, err)
	}

	// Empty ListUsers marshals as JSON [] (never null).
	usersEmpty, err := db.ListUsers()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(usersEmpty)
	if string(raw) != "[]" {
		t.Fatalf("empty ListUsers marshaled as %s, want []", raw)
	}

	// Case-insensitive ordering by LOWER(username) ASC, id ASC.
	_ = db.UpsertUser("u3", "Charlie", "Charlie C")
	_ = db.UpsertUser("u2", "alice", "Alice B")
	_ = db.UpsertUser("u1", "Alice", "Alice A")
	_ = db.UpsertUser("u4", "bob", "Bob D")

	users, err := db.ListUsers()
	if err != nil {
		t.Fatal(err)
	}
	wantIDs := []string{"u1", "u2", "u4", "u3"}
	if len(users) != len(wantIDs) {
		t.Fatalf("ListUsers len = %d, want %d", len(users), len(wantIDs))
	}
	for i, wid := range wantIDs {
		if users[i].ID != wid {
			t.Fatalf("ListUsers[%d] = %+v, want ID %s", i, users[i], wid)
		}
	}

	// SeedDemoData populates demo users and channels for GET /api/directory.
	demoDB := openTestDB(t)
	if err := demoDB.SeedDemoData(); err != nil {
		t.Fatalf("SeedDemoData: %v", err)
	}
	demoUsers, err := demoDB.ListUsers()
	if err != nil {
		t.Fatal(err)
	}
	userSet := make(map[string]bool, len(demoUsers))
	for _, u := range demoUsers {
		userSet[u.Username] = true
	}
	for _, wantUser := range []string{"alice", "bob", "kenji", "elena", "lin"} {
		if !userSet[wantUser] {
			t.Errorf("SeedDemoData missing demo user %q in %+v", wantUser, demoUsers)
		}
	}

	demoChannels, err := demoDB.ListChannels()
	if err != nil {
		t.Fatal(err)
	}
	chSet := make(map[string]bool, len(demoChannels))
	for _, c := range demoChannels {
		chSet[c.Name] = true
	}
	for _, wantCh := range []string{"platform-infra", "design-review", "random", "ci-alerts"} {
		if !chSet[wantCh] {
			t.Errorf("SeedDemoData missing demo channel %q in %+v", wantCh, demoChannels)
		}
	}
}
