package sync

import (
	"context"
	"testing"

	"github.com/mattermost/mattermost/server/public/model"

	"mattermost-helper/internal/config"
	"mattermost-helper/internal/store"
)

// TestToggleReactionOnContextPostPreservesOtherReactions reproduces Blocker #5:
// When reacting to a surrounding channel context post (not stored in SQLite messages),
// ToggleReaction fabricated [{cleanEmoji, 1, true}] on add and [] on remove, erasing
// all other users' and emojis' reactions on that post.
func TestToggleReactionOnContextPostPreservesOtherReactions(t *testing.T) {
	db, ss := setupSyncEnv(t)

	chID := mmID("chctxrx1")
	aliceID := mmID("ualice1")
	bobID := mmID("ubob2")
	focalID := mmID("pfocal1")
	ctxPostID := mmID("pctx99")
	unitKey := "thread:" + focalID

	if _, err := db.UpsertItem(store.Item{
		UnitKey:        unitKey,
		State:          "reply",
		TriggerKind:    "mention",
		ChannelID:      chID,
		ChannelName:    "general",
		ChannelType:    "O",
		LatestPostID:   focalID,
		TriggerAt:      2000,
		LastActivityAt: 2000,
	}); err != nil {
		t.Fatalf("UpsertItem: %v", err)
	}
	if err := db.AddMessage(store.Message{
		PostID:     focalID,
		UnitKey:    unitKey,
		SenderID:   aliceID,
		SenderName: "Alice",
		Text:       "@elvin check this",
		CreateAt:   2000,
	}); err != nil {
		t.Fatalf("AddMessage: %v", err)
	}

	// Simulate live Mattermost server reaction state on ctxPostID (NOT in local SQLite).
	serverReactions := []*model.Reaction{
		{UserId: aliceID, PostId: ctxPostID, EmojiName: "eyes"},
		{UserId: bobID, PostId: ctxPostID, EmojiName: "+1"},
	}

	api := newDefaultMockAPI()
	api.getChannelsFn = func(context.Context) ([]*model.Channel, error) {
		return []*model.Channel{{Id: chID, TeamId: "t-eng", Type: model.ChannelTypeOpen, Name: "general", DisplayName: "General"}}, nil
	}
	api.saveReactionFn = func(_ context.Context, r *model.Reaction) (*model.Reaction, error) {
		serverReactions = append(serverReactions, &model.Reaction{UserId: r.UserId, PostId: r.PostId, EmojiName: r.EmojiName})
		return r, nil
	}
	api.deleteReactionFn = func(_ context.Context, r *model.Reaction) error {
		next := serverReactions[:0]
		for _, cur := range serverReactions {
			if cur.UserId == r.UserId && cur.PostId == r.PostId && cur.EmojiName == r.EmojiName {
				continue
			}
			next = append(next, cur)
		}
		serverReactions = next
		return nil
	}
	api.getReactionsFn = func(_ context.Context, postID string) ([]*model.Reaction, error) {
		if postID == ctxPostID {
			out := make([]*model.Reaction, len(serverReactions))
			copy(out, serverReactions)
			return out, nil
		}
		return nil, nil
	}

	conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-live", VerifySSL: true, Source: "env"}
	mgr := NewManager(false, conn, db, ss, nil, WithClient(api))
	ctx := context.Background()
	if res := mgr.SyncNow(ctx); !res.OK {
		t.Fatalf("SyncNow: %+v", res)
	}

	// 1. Add "+1" to unstored context post: must keep alice's "eyes" AND bob's "+1" (total +1 count=2, me=true).
	addRes, err := mgr.ToggleReaction(ctx, unitKey, ctxPostID, "+1", true)
	if err != nil {
		t.Fatalf("ToggleReaction add on context post: %v", err)
	}
	byEmoji := make(map[string]store.MessageReaction, len(addRes.Reactions))
	for _, r := range addRes.Reactions {
		byEmoji[r.EmojiName] = r
	}
	if eyes, ok := byEmoji["eyes"]; !ok || eyes.Count != 1 || eyes.Me {
		t.Fatalf("expected existing 'eyes' reaction (count=1, me=false) preserved, got %+v", addRes.Reactions)
	}
	if plus, ok := byEmoji["+1"]; !ok || plus.Count != 2 || !plus.Me {
		t.Fatalf("expected '+1' reaction (count=2, me=true), got %+v", addRes.Reactions)
	}

	// 2. Remove "+1" from unstored context post: must keep alice's "eyes" and bob's "+1" (count=1, me=false), NOT return [].
	remRes, err := mgr.ToggleReaction(ctx, unitKey, ctxPostID, "+1", false)
	if err != nil {
		t.Fatalf("ToggleReaction remove on context post: %v", err)
	}
	byEmoji = make(map[string]store.MessageReaction, len(remRes.Reactions))
	for _, r := range remRes.Reactions {
		byEmoji[r.EmojiName] = r
	}
	if eyes, ok := byEmoji["eyes"]; !ok || eyes.Count != 1 || eyes.Me {
		t.Fatalf("expected 'eyes' preserved after removing '+1', got %+v", remRes.Reactions)
	}
	if plus, ok := byEmoji["+1"]; !ok || plus.Count != 1 || plus.Me {
		t.Fatalf("expected bob's '+1' (count=1, me=false) preserved after removing my '+1', got %+v", remRes.Reactions)
	}
}

// TestToggleReactionOnContextPostDoesNotFalselyReportMatchedActionForOpenItem reproduces Blocker #5:
// Reacting with a trigger emoji ("pushpin") on a surrounding context post belonging to another thread
// left the open item unchanged in "reply" while still returning MatchedAction="task".
func TestToggleReactionOnContextPostDoesNotFalselyReportMatchedActionForOpenItem(t *testing.T) {
	db, ss := setupSyncEnv(t)

	chID := mmID("chctxrule1")
	aliceID := mmID("ualice1")
	focalID := mmID("pfocal2")
	ctxPostID := mmID("pctx88")
	unitKey := "thread:" + focalID

	if _, err := db.UpsertItem(store.Item{
		UnitKey:        unitKey,
		State:          "reply",
		TriggerKind:    "mention",
		ChannelID:      chID,
		ChannelName:    "general",
		ChannelType:    "O",
		LatestPostID:   focalID,
		TriggerAt:      2000,
		LastActivityAt: 2000,
	}); err != nil {
		t.Fatalf("UpsertItem: %v", err)
	}
	if err := db.AddMessage(store.Message{
		PostID:     focalID,
		UnitKey:    unitKey,
		SenderID:   aliceID,
		SenderName: "Alice",
		Text:       "@elvin check this",
		CreateAt:   2000,
	}); err != nil {
		t.Fatalf("AddMessage: %v", err)
	}

	api := newDefaultMockAPI()
	api.getChannelsFn = func(context.Context) ([]*model.Channel, error) {
		return []*model.Channel{{Id: chID, TeamId: "t-eng", Type: model.ChannelTypeOpen, Name: "general", DisplayName: "General"}}, nil
	}
	api.getPostFn = func(_ context.Context, postID string) (*model.Post, error) {
		return &model.Post{Id: postID, UserId: aliceID, ChannelId: chID, Message: "separate channel post", CreateAt: 1500}, nil
	}
	api.saveReactionFn = func(_ context.Context, r *model.Reaction) (*model.Reaction, error) { return r, nil }
	api.getReactionsFn = func(_ context.Context, postID string) ([]*model.Reaction, error) {
		return []*model.Reaction{{UserId: "u-me", PostId: postID, EmojiName: "pushpin"}}, nil
	}

	conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-live", VerifySSL: true, Source: "env"}
	mgr := NewManager(false, conn, db, ss, nil, WithClient(api))
	ctx := context.Background()
	if res := mgr.SyncNow(ctx); !res.OK {
		t.Fatalf("SyncNow: %+v", res)
	}

	res, err := mgr.ToggleReaction(ctx, unitKey, ctxPostID, "pushpin", true)
	if err != nil {
		t.Fatalf("ToggleReaction pushpin on context post: %v", err)
	}
	if res.Item == nil || res.Item.UnitKey != unitKey || res.Item.State != "reply" {
		t.Fatalf("expected open item %s to remain in 'reply', got %+v", unitKey, res.Item)
	}
	if res.MatchedAction != "" {
		t.Fatalf("expected MatchedAction=\"\" when rule did not transition open item %s (got %q)", unitKey, res.MatchedAction)
	}
}
