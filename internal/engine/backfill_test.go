package engine

import (
	"testing"

	"github.com/mattermost/mattermost/server/public/model"

	"mattermost-helper/internal/store"
)

func TestBackfillPostSkipRulesAndUnseenProcessing(t *testing.T) {
	db, _, eng := setupEngineEnv(t)
	dm := makeChannel("ch-dm-bf", "D", testAliceID+"__"+testMeID, "Alice Lin", "")
	chEng := defaultEngChannel()

	// Seed an existing conversation and mark it done at LastActivityAt = 5000.
	first, err := eng.ProcessPost(
		makePost("p-bf-1", "Initial DM question", func(p *model.Post) { p.ChannelId = "ch-dm-bf"; p.CreateAt = 4000 }),
		dm, aliceSender(), nil, false,
	)
	if err != nil || first == nil || first.State != "reply" {
		t.Fatalf("seed DM failed: %+v err=%v", first, err)
	}
	resolved, err := eng.ProcessPost(
		makePost("p-bf-2", "Answered!", func(p *model.Post) { p.UserId = testMeID; p.ChannelId = "ch-dm-bf"; p.CreateAt = 5000 }),
		dm, meSender(), nil, false,
	)
	if err != nil || resolved == nil || resolved.State != "done" || resolved.LastActivityAt != 5000 || resolved.UnreadCount != 0 {
		t.Fatalf("resolve DM failed: %+v err=%v", resolved, err)
	}

	// Skip rule #1: post_id already exists in messages -> skipped without reopening done or inflating unread_count.
	if it, err := eng.BackfillPost(
		makePost("p-bf-1", "Initial DM question", func(p *model.Post) { p.ChannelId = "ch-dm-bf"; p.CreateAt = 4000 }),
		dm, aliceSender(), nil,
	); err != nil || it != nil {
		t.Fatalf("skip rule #1 failed: got item=%+v err=%v", it, err)
	}
	cur, _ := db.GetItem("dm:ch-dm-bf")
	if cur.State != "done" || cur.UnreadCount != 0 {
		t.Fatalf("skip rule #1 mutated item: %+v", cur)
	}

	// Skip rule #2: brand-new post_id NOT in messages, but create_at <= existing.LastActivityAt (both < and ==) -> skipped!
	for _, ts := range []int64{3000, 5000} {
		pid := "p-bf-old-eq"
		if ts == 3000 {
			pid = "p-bf-old-lt"
		}
		if it, err := eng.BackfillPost(
			makePost(pid, "Historical message not newer than last_activity_at", func(p *model.Post) { p.ChannelId = "ch-dm-bf"; p.CreateAt = ts }),
			dm, aliceSender(), nil,
		); err != nil || it != nil {
			t.Fatalf("skip rule #2 (ts=%d) failed: got item=%+v err=%v", ts, it, err)
		}
		if has, _ := db.HasMessage(pid); has {
			t.Fatalf("skipped backfill post %s should not have been inserted into messages", pid)
		}
	}
	cur, _ = db.GetItem("dm:ch-dm-bf")
	if cur.State != "done" || cur.UnreadCount != 0 || cur.LastActivityAt != 5000 {
		t.Fatalf("skip rule #2 mutated done item: %+v", cur)
	}

	// Skip rule #1 also applies when an existing reply item receives a duplicate post_id -> does NOT inflate unread_count.
	openItem, err := eng.ProcessPost(
		makePost("p-open-1", "@elvin review PR #9", func(p *model.Post) { p.CreateAt = 6000 }),
		chEng, aliceSender(), nil, false,
	)
	if err != nil || openItem == nil || openItem.UnreadCount != 1 {
		t.Fatalf("seed open mention failed: %+v err=%v", openItem, err)
	}
	if it, err := eng.BackfillPost(
		makePost("p-open-1", "@elvin review PR #9", func(p *model.Post) { p.CreateAt = 6000 }),
		chEng, aliceSender(), nil,
	); err != nil || it != nil {
		t.Fatalf("duplicate backfill post should be skipped: %+v err=%v", it, err)
	}
	if curOpen, _ := db.GetItem("thread:p-open-1"); curOpen.UnreadCount != 1 {
		t.Fatalf("backfill duplicate inflated unread_count: %d", curOpen.UnreadCount)
	}

	// Unseen historical post with no existing item IS processed cleanly.
	unseen, err := eng.BackfillPost(
		makePost("p-hist-unseen", "@elvin missed this mention 4 days ago", func(p *model.Post) { p.CreateAt = 1000 }),
		chEng, aliceSender(), nil,
	)
	if err != nil || unseen == nil || unseen.UnitKey != "thread:p-hist-unseen" || unseen.State != "reply" || unseen.UnreadCount != 1 {
		t.Fatalf("unseen historical post not captured: %+v err=%v", unseen, err)
	}
	if has, _ := db.HasMessage("p-hist-unseen"); !has {
		t.Fatalf("expected unseen historical post stored in messages")
	}

	// Unseen newer post (> existing.LastActivityAt) on an existing done item IS processed.
	newer, err := eng.BackfillPost(
		makePost("p-bf-newer", "Follow-up question after done", func(p *model.Post) { p.ChannelId = "ch-dm-bf"; p.CreateAt = 6000 }),
		dm, aliceSender(), nil,
	)
	if err != nil || newer == nil || newer.State != "reply" || newer.LastActivityAt != 6000 || newer.UnreadCount != 1 {
		t.Fatalf("unseen newer post failed: %+v err=%v", newer, err)
	}
}

func TestMutedUsersSuppressesDMOnlyNotChannelMention(t *testing.T) {
	_, ss, eng := setupEngineEnv(t)
	settings := ss.Load()
	settings.MutedUsers = []string{"@Alice", "u-bob"}
	if _, err := ss.Save(settings); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	dmAlice := makeChannel("ch-dm-alice", "D", testAliceID+"__"+testMeID, "Alice Lin", "")
	dmBob := makeChannel("ch-dm-bob", "D", testBobID+"__"+testMeID, "Bob", "")
	chEng := defaultEngChannel()
	gm := makeChannel("ch-gm-all", "G", "gm-hash", "Alice, Bob", "")

	// 1:1 DM from muted username (case-insensitive, leading @ stripped) -> ignored.
	if it, err := eng.ProcessPost(
		makePost("p-dm-a", "Ping in 1v1 DM", func(p *model.Post) { p.ChannelId = "ch-dm-alice"; p.CreateAt = 1000 }),
		dmAlice, aliceSender(), nil, false,
	); err != nil || it != nil {
		t.Fatalf("muted username 1v1 DM should be ignored: %+v err=%v", it, err)
	}

	// 1:1 DM from muted userID -> ignored (including during BackfillPost).
	if it, err := eng.BackfillPost(
		makePost("p-dm-b", "Ping from muted ID", func(p *model.Post) { p.UserId = testBobID; p.ChannelId = "ch-dm-bob"; p.CreateAt = 1100 }),
		dmBob, Sender{ID: testBobID, Username: "bob", DisplayName: "Bob"}, nil,
	); err != nil || it != nil {
		t.Fatalf("muted userID 1v1 DM should be ignored: %+v err=%v", it, err)
	}

	// Channel direct @me from muted user -> STILL CAPTURED!
	chMention, err := eng.ProcessPost(
		makePost("p-ch-a", "@elvin please approve deploy", func(p *model.Post) { p.CreateAt = 1200 }),
		chEng, aliceSender(), nil, false,
	)
	if err != nil || chMention == nil || chMention.State != "reply" || chMention.TriggerKind != "mention" {
		t.Fatalf("channel direct @me from muted user must still be captured: %+v err=%v", chMention, err)
	}

	// Group message (type G) is NOT a 1v1 DM -> still captured.
	gmItem, err := eng.ProcessPost(
		makePost("p-gm-a", "Group sync?", func(p *model.Post) { p.ChannelId = "ch-gm-all"; p.CreateAt = 1300 }),
		gm, aliceSender(), nil, false,
	)
	if err != nil || gmItem == nil || gmItem.State != "reply" || gmItem.TriggerKind != "gm" {
		t.Fatalf("group message from muted user must still be captured: %+v err=%v", gmItem, err)
	}
}

func TestMaintenanceTickAutoPurgesDoneRespectingRetentionDays(t *testing.T) {
	db, ss, eng := setupEngineEnv(t)

	now := int64(1_800_000_000_000)
	oldUpdated := now - 40*msPerDay
	freshUpdated := now - 5*msPerDay
	due := now + 5*msPerDay

	_, _ = db.UpsertItem(store.Item{
		UnitKey: "done:old-unprotected", State: "done", TriggerKind: "dm",
		TriggerAt: oldUpdated, LastActivityAt: oldUpdated, UpdatedAt: oldUpdated,
	})
	_ = db.AddMessage(store.Message{PostID: "p-purge-1", UnitKey: "done:old-unprotected", Text: "old", CreateAt: oldUpdated})

	_, _ = db.UpsertItem(store.Item{
		UnitKey: "done:old-protected-note", State: "done", Note: "keep me", TriggerKind: "dm",
		TriggerAt: oldUpdated, LastActivityAt: oldUpdated, UpdatedAt: oldUpdated,
	})
	_, _ = db.UpsertItem(store.Item{
		UnitKey: "done:old-protected-due", State: "done", DueAt: &due, TriggerKind: "emoji",
		TriggerAt: oldUpdated, LastActivityAt: oldUpdated, UpdatedAt: oldUpdated,
	})
	_, _ = db.UpsertItem(store.Item{
		UnitKey: "done:fresh", State: "done", TriggerKind: "dm",
		TriggerAt: freshUpdated, LastActivityAt: freshUpdated, UpdatedAt: freshUpdated,
	})

	// DoneRetentionDays = 0 -> keep forever (0 deletions).
	settings := ss.Load()
	settings.DoneRetentionDays = 0
	_, _ = ss.Save(settings)

	changed, err := eng.RunMaintenanceTick(now)
	if err != nil {
		t.Fatalf("RunMaintenanceTick(retention=0): %v", err)
	}
	if changed != 0 {
		t.Fatalf("expected 0 changes with DoneRetentionDays=0, got %d", changed)
	}
	if it, _ := db.GetItem("done:old-unprotected"); it == nil {
		t.Fatalf("item should not be purged when DoneRetentionDays=0")
	}

	// DoneRetentionDays = 30 -> purges only done:old-unprotected (and its messages).
	settings.DoneRetentionDays = 30
	_, _ = ss.Save(settings)

	changed, err = eng.RunMaintenanceTick(now)
	if err != nil {
		t.Fatalf("RunMaintenanceTick(retention=30): %v", err)
	}
	if changed != 1 {
		t.Fatalf("expected 1 purged item, got %d", changed)
	}
	if it, _ := db.GetItem("done:old-unprotected"); it != nil {
		t.Fatalf("expected old unprotected done item purged, got %+v", it)
	}
	if has, _ := db.HasMessage("p-purge-1"); has {
		t.Fatalf("expected purged item's message deleted")
	}
	for _, keepKey := range []string{"done:old-protected-note", "done:old-protected-due", "done:fresh"} {
		if it, _ := db.GetItem(keepKey); it == nil {
			t.Fatalf("expected %s to remain after maintenance tick", keepKey)
		}
	}
}
