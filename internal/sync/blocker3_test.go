package sync

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mattermost/mattermost/server/public/model"

	"mattermost-helper/internal/config"
	"mattermost-helper/internal/store"
)

// TestSyncNowBackfillAndWSSkipFileEnrichmentForDroppedPosts reproduces Blocker #3:
// SyncNow, Backfill, and HandleWSEvent called GetFileInfosForPost BEFORE ProcessPost filtered out
// irrelevant chatter, ignored bots, and muted channels, causing a REST rate-limit storm.
func TestSyncNowBackfillAndWSSkipFileEnrichmentForDroppedPosts(t *testing.T) {
	db, ss := setupSyncEnv(t)
	s := ss.Load()
	s.MutedChannels = []string{"noisy-muted"}
	s.IgnoreBots = true
	if _, err := ss.Save(s); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	noisyChID := mmID("chnoisy1")
	mutedChID := mmID("chmuted2")
	aliceID := mmID("ualice1")
	botID := mmID("ubot2")
	chatterID := mmID("pchat1")
	botPostID := mmID("pbot2")
	mutedPostID := mmID("pmute3")
	mentionID := mmID("pment4")
	wsDropID := mmID("pwsdrop5")
	bfDropID := mmID("pbfdrop6")
	f1 := mmID("file1")
	f2 := mmID("file2")
	f3 := mmID("file3")
	f4 := mmID("file4")
	f5 := mmID("file5")
	f6 := mmID("file6")

	api := newDefaultMockAPI()
	api.getChannelsFn = func(context.Context) ([]*model.Channel, error) {
		return []*model.Channel{
			{Id: noisyChID, TeamId: "t-eng", Type: model.ChannelTypeOpen, Name: "general", DisplayName: "General", LastPostAt: 5000},
			{Id: mutedChID, TeamId: "t-eng", Type: model.ChannelTypeOpen, Name: "noisy-muted", DisplayName: "Noisy Muted", LastPostAt: 5000},
		}, nil
	}
	api.getUserFn = func(_ context.Context, userID string) (*model.User, error) {
		if userID == botID {
			return &model.User{Id: botID, Username: "ci-bot", IsBot: true}, nil
		}
		return &model.User{Id: aliceID, Username: "alice", FirstName: "Alice"}, nil
	}

	var (
		mu                sync.Mutex
		fileInfoCalls     []string
		fileInfoCallCount atomic.Int32
	)
	api.getFileInfosFn = func(_ context.Context, postID string) ([]*model.FileInfo, error) {
		fileInfoCallCount.Add(1)
		mu.Lock()
		fileInfoCalls = append(fileInfoCalls, postID)
		mu.Unlock()
		return []*model.FileInfo{{Id: f4, Name: "mention.png", Extension: "png", MimeType: "image/png", Size: 1024}}, nil
	}

	var syncMode atomic.Value
	syncMode.Store("initial")
	api.getPostsSinceFn = func(_ context.Context, channelID string, _ int64) (*model.PostList, error) {
		pl := model.NewPostList()
		if syncMode.Load().(string) == "backfill" {
			if channelID == noisyChID {
				pl.AddOrder(bfDropID)
				pl.AddPost(&model.Post{Id: bfDropID, UserId: aliceID, ChannelId: noisyChID, Message: "historical chatter with screenshot", CreateAt: 5500, FileIds: model.StringArray{f6}})
			}
			return pl, nil
		}
		if channelID == noisyChID {
			pl.AddOrder(chatterID)
			pl.AddPost(&model.Post{Id: chatterID, UserId: aliceID, ChannelId: noisyChID, Message: "just sharing a lunch photo", CreateAt: 2000, FileIds: model.StringArray{f1}})
			pl.AddOrder(botPostID)
			pl.AddPost(&model.Post{Id: botPostID, UserId: botID, ChannelId: noisyChID, Message: "@all build report", CreateAt: 2500, FileIds: model.StringArray{f2}})
			pl.AddOrder(mentionID)
			pl.AddPost(&model.Post{Id: mentionID, UserId: aliceID, ChannelId: noisyChID, Message: "@elvin please check", CreateAt: 3000, FileIds: model.StringArray{f4}})
		}
		if channelID == mutedChID {
			pl.AddOrder(mutedPostID)
			pl.AddPost(&model.Post{Id: mutedPostID, UserId: aliceID, ChannelId: mutedChID, Message: "@all noisy muted alert", CreateAt: 2800, FileIds: model.StringArray{f3}})
		}
		return pl, nil
	}

	conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-live", VerifySSL: true, Source: "env"}
	mgr := NewManager(false, conn, db, ss, nil, WithClient(api))
	ctx := context.Background()

	// 1. SyncNow: only mentionID should trigger GetFileInfosForPost (chatterID, botPostID, mutedPostID must NOT).
	if res := mgr.SyncNow(ctx); !res.OK {
		t.Fatalf("SyncNow failed: %+v", res)
	}
	if got := fileInfoCallCount.Load(); got != 1 {
		t.Fatalf("SyncNow called GetFileInfosForPost %d times (posts=%v), want 1 (only %s)", got, fileInfoCalls, mentionID)
	}
	msg, _ := db.GetMessage(mentionID)
	if msg == nil || len(msg.Files) != 1 || msg.Files[0].Name != "mention.png" {
		t.Fatalf("expected actionable mention post to retain enriched files, got %+v", msg)
	}

	// 2. Backfill: dropped historical post with FileIds must NOT trigger GetFileInfosForPost.
	syncMode.Store("backfill")
	if _, err := mgr.Backfill(ctx, 24); err != nil {
		t.Fatalf("Backfill failed: %v", err)
	}
	if got := fileInfoCallCount.Load(); got != 1 {
		t.Fatalf("Backfill called GetFileInfosForPost for dropped post (total=%d, posts=%v), want 1", got, fileInfoCalls)
	}

	// 3. WebSocket event: dropped chatter post with FileIds must NOT trigger GetFileInfosForPost.
	wsPostJSON, _ := json.Marshal(map[string]any{
		"id": wsDropID, "user_id": aliceID, "channel_id": noisyChID,
		"message": "random meme with image", "create_at": 6000, "file_ids": []string{f5},
	})
	if _, err := mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventPosted, 1, map[string]any{"post": string(wsPostJSON)})); err != nil {
		t.Fatalf("HandleWSEvent failed: %v", err)
	}
	if got := fileInfoCallCount.Load(); got != 1 {
		t.Fatalf("HandleWSEvent called GetFileInfosForPost for dropped post (total=%d, posts=%v), want 1", got, fileInfoCalls)
	}
}

// TestLoadContextBoundsFallbackGetReactionsOnLargeThread reproduces Blocker #3's second half:
// LoadContext called client.GetReactions serially for every post lacking Metadata (up to 200 calls).
func TestLoadContextBoundsFallbackGetReactionsOnLargeThread(t *testing.T) {
	db, ss := setupSyncEnv(t)

	chID := mmID("chthread1")
	aliceID := mmID("ualice1")
	rootID := mmID("proot00")
	latestID := mmID("pmsg049")
	unitKey := "thread:" + rootID
	if _, err := db.UpsertItem(store.Item{
		UnitKey:        unitKey,
		State:          "reply",
		TriggerKind:    "mention",
		ChannelID:      chID,
		ChannelName:    "general",
		ChannelType:    "O",
		RootID:         rootID,
		LatestPostID:   latestID,
		TriggerAt:      50000,
		LastActivityAt: 50000,
	}); err != nil {
		t.Fatalf("UpsertItem: %v", err)
	}

	api := newDefaultMockAPI()
	api.getChannelsFn = func(context.Context) ([]*model.Channel, error) {
		return []*model.Channel{{Id: chID, TeamId: "t-eng", Type: model.ChannelTypeOpen, Name: "general", DisplayName: "General"}}, nil
	}
	api.getUserFn = func(_ context.Context, _ string) (*model.User, error) {
		return &model.User{Id: aliceID, Username: "alice", FirstName: "Alice"}, nil
	}

	var rxCalls atomic.Int32
	api.getPostThreadFn = func(_ context.Context, _ string) (*model.PostList, error) {
		pl := model.NewPostList()
		for i := 0; i < 50; i++ {
			id := rootID
			rID := ""
			if i > 0 {
				id = mmID(fmt.Sprintf("pmsg%03d", i))
				rID = rootID
			}
			pl.AddOrder(id)
			// Mark ALL 50 posts HasReactions=true with Metadata==nil so oldest posts would
			// starve focal/latest under oldest-first budgeting.
			pl.AddPost(&model.Post{
				Id:           id,
				RootId:       rID,
				UserId:       aliceID,
				ChannelId:    chID,
				Message:      fmt.Sprintf("reply %d", i),
				CreateAt:     int64(1000 + i*1000),
				HasReactions: true,
			})
		}
		return pl, nil
	}
	api.getReactionsFn = func(_ context.Context, postID string) ([]*model.Reaction, error) {
		rxCalls.Add(1)
		if postID == latestID {
			return []*model.Reaction{{UserId: "u-me", PostId: postID, EmojiName: "eyes"}}, nil
		}
		return nil, nil
	}

	conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-live", VerifySSL: true, Source: "env"}
	mgr := NewManager(false, conn, db, ss, nil, WithClient(api))
	ctx := context.Background()
	if res := mgr.SyncNow(ctx); !res.OK {
		t.Fatalf("SyncNow failed: %+v", res)
	}

	res, err := mgr.LoadContext(ctx, unitKey, "thread")
	if err != nil {
		t.Fatalf("LoadContext failed: %v", err)
	}
	if len(res.Messages) != 50 {
		t.Fatalf("expected 50 messages, got %d", len(res.Messages))
	}
	if got := rxCalls.Load(); got > 20 {
		t.Fatalf("LoadContext fired %d fallback GetReactions calls for 50 posts (want <= 20)", got)
	}
	last := res.Messages[len(res.Messages)-1]
	if len(last.Reactions) != 1 || last.Reactions[0].EmojiName != "eyes" {
		t.Fatalf("expected focal/latest message reactions to still be enriched, got %+v", last.Reactions)
	}
}
