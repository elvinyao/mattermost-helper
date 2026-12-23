package sync

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/mattermost/mattermost/server/public/model"

	"mattermost-helper/internal/config"
)

func TestWSEventAndLoadContextPreserveSlackAttachmentWebhooks(t *testing.T) {
	db, ss := setupSyncEnv(t)
	s := ss.Load()
	s.IgnoreBots = false
	if _, err := ss.Save(s); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	chID := mmID("chwhalrt")
	ownerID := mmID("uowner1")
	postID := mmID("pwhpost1")
	ctxPostID := mmID("pwhctx2")

	api := newDefaultMockAPI()
	api.getChannelsFn = func(context.Context) ([]*model.Channel, error) {
		return []*model.Channel{
			{Id: chID, TeamId: "t-eng", Type: model.ChannelTypeOpen, Name: "ops-alerts", DisplayName: "Ops Alerts", LastPostAt: 5000},
		}, nil
	}
	api.getUserFn = func(_ context.Context, _ string) (*model.User, error) {
		return &model.User{Id: ownerID, Username: "webhook-owner", FirstName: "Ops"}, nil
	}
	api.getPostThreadFn = func(_ context.Context, _ string) (*model.PostList, error) {
		pl := model.NewPostList()
		pl.AddOrder(postID)
		pl.AddPost(&model.Post{
			Id:        postID,
			UserId:    ownerID,
			ChannelId: chID,
			Type:      model.PostTypeMessageAttachment,
			Message:   "",
			CreateAt:  4000,
			Props: model.StringInterface{
				"from_webhook":      "true",
				"override_username": "Alertmanager",
				"attachments": []any{
					map[string]any{"pretext": "@all Alert fired", "text": "Service payments-api degraded"},
				},
			},
		})
		return pl, nil
	}
	api.getPostsBeforeFn = func(_ context.Context, _, _ string, _, _ int) (*model.PostList, error) {
		pl := model.NewPostList()
		pl.AddOrder(ctxPostID)
		pl.AddPost(&model.Post{
			Id:        ctxPostID,
			UserId:    ownerID,
			ChannelId: chID,
			Type:      model.PostTypeMessageAttachment,
			Message:   "",
			CreateAt:  3000,
			Props: model.StringInterface{
				"from_webhook":      "true",
				"override_username": "Alertmanager",
				"attachments": []any{
					map[string]any{"title": "Previous deploy finished"},
				},
			},
		})
		return pl, nil
	}
	api.getPostsAfterFn = func(_ context.Context, _, _ string, _, _ int) (*model.PostList, error) {
		return model.NewPostList(), nil
	}

	conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-live", VerifySSL: true, Source: "env"}
	mgr := NewManager(false, conn, db, ss, nil, WithClient(api))
	ctx := context.Background()
	if res := mgr.SyncNow(ctx); !res.OK {
		t.Fatalf("SyncNow: %+v", res)
	}

	wsPostJSON, _ := json.Marshal(map[string]any{
		"id":         postID,
		"user_id":    ownerID,
		"channel_id": chID,
		"type":       model.PostTypeMessageAttachment,
		"message":    "",
		"create_at":  4000,
		"props": map[string]any{
			"from_webhook":      "true",
			"override_username": "Alertmanager",
			"attachments": []any{
				map[string]any{"pretext": "@all Alert fired", "text": "Service payments-api degraded"},
			},
		},
	})
	updated, err := mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventPosted, 1, map[string]any{
		"post":     string(wsPostJSON),
		"mentions": `["u-me"]`,
	}))
	if err != nil {
		t.Fatalf("HandleWSEvent: %v", err)
	}
	if updated == nil || updated.State != "fyi" {
		t.Fatalf("expected slack_attachment WS webhook captured in fyi, got %+v", updated)
	}

	ctxRes, err := mgr.LoadContext(ctx, updated.UnitKey, "channel")
	if err != nil {
		t.Fatalf("LoadContext: %v", err)
	}
	if len(ctxRes.Messages) != 2 {
		t.Fatalf("expected both focal and surrounding slack_attachment webhook messages in LoadContext, got %d (%+v)", len(ctxRes.Messages), ctxRes.Messages)
	}
	if !strings.Contains(ctxRes.Messages[0].Text, "Previous deploy finished") || ctxRes.Messages[0].SenderName != "Alertmanager" {
		t.Errorf("unexpected surrounding webhook context message: %+v", ctxRes.Messages[0])
	}
	if !strings.Contains(ctxRes.Messages[1].Text, "payments-api degraded") || ctxRes.Messages[1].SenderName != "Alertmanager" {
		t.Errorf("unexpected focal webhook message: %+v", ctxRes.Messages[1])
	}
}

func TestEnrichStoredPostFilesPreservesSlackAttachmentPreviewAndHandlesEditedFiles(t *testing.T) {
	db, ss := setupSyncEnv(t)
	s := ss.Load()
	s.IgnoreBots = false
	if _, err := ss.Save(s); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	chID := mmID("chwhfile")
	ownerID := mmID("uowner2")
	postID := mmID("pwhfile1")
	f1 := mmID("fchart01")
	f2 := mmID("fchart02")

	api := newDefaultMockAPI()
	api.getChannelsFn = func(context.Context) ([]*model.Channel, error) {
		return []*model.Channel{
			{Id: chID, TeamId: "t-eng", Type: model.ChannelTypeOpen, Name: "ops-alerts", DisplayName: "Ops Alerts", LastPostAt: 5000},
		}, nil
	}
	api.getUserFn = func(_ context.Context, _ string) (*model.User, error) {
		return &model.User{Id: ownerID, Username: "ops", FirstName: "Ops"}, nil
	}
	fileInfos := []*model.FileInfo{
		{Id: f1, Name: "latency-chart.png", Extension: "png", MimeType: "image/png", Size: 2048},
	}
	api.getFileInfosFn = func(_ context.Context, _ string) ([]*model.FileInfo, error) {
		out := make([]*model.FileInfo, len(fileInfos))
		copy(out, fileInfos)
		return out, nil
	}

	conn := config.ResolvedConnection{MMURL: "https://chat.example.com", MMToken: "pat-live", VerifySSL: true, Source: "env"}
	mgr := NewManager(false, conn, db, ss, nil, WithClient(api))
	ctx := context.Background()
	if res := mgr.SyncNow(ctx); !res.OK {
		t.Fatalf("SyncNow: %+v", res)
	}

	// 1. slack_attachment webhook with Message=="" AND an attached chart image:
	//    enrichStoredPostFiles must attach the file WITHOUT overwriting the alert preview!
	wsPostJSON, _ := json.Marshal(map[string]any{
		"id":         postID,
		"user_id":    ownerID,
		"channel_id": chID,
		"type":       model.PostTypeMessageAttachment,
		"message":    "",
		"create_at":  4000,
		"file_ids":   []string{f1},
		"props": map[string]any{
			"from_webhook":      "true",
			"override_username": "Grafana",
			"attachments": []any{
				map[string]any{"pretext": "@all Latency spike > 500ms", "title": "checkout-api"},
			},
		},
	})
	updated, err := mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventPosted, 1, map[string]any{
		"post": string(wsPostJSON),
	}))
	if err != nil || updated == nil {
		t.Fatalf("HandleWSEvent posted: item=%+v err=%v", updated, err)
	}
	if !strings.Contains(updated.Preview, "Latency spike") {
		t.Fatalf("enrichStoredPostFiles overwrote slack_attachment alert preview: got %q", updated.Preview)
	}
	msg, _ := db.GetMessage(postID)
	if msg == nil || len(msg.Files) != 1 || msg.Files[0].ID != f1 {
		t.Fatalf("expected 1 enriched file on message, got %+v", msg)
	}

	// 2. post_edited adding a second file_id must re-enrich and store both files.
	fileInfos = append(fileInfos, &model.FileInfo{Id: f2, Name: "trace.png", Extension: "png", MimeType: "image/png", Size: 1024})
	wsEditJSON, _ := json.Marshal(map[string]any{
		"id":         postID,
		"user_id":    ownerID,
		"channel_id": chID,
		"type":       model.PostTypeMessageAttachment,
		"message":    "",
		"create_at":  4000,
		"update_at":  4500,
		"file_ids":   []string{f1, f2},
		"props": map[string]any{
			"from_webhook":      "true",
			"override_username": "Grafana",
			"attachments": []any{
				map[string]any{"pretext": "@all Latency spike > 500ms", "title": "checkout-api"},
			},
		},
	})
	if _, err := mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventPostEdited, 2, map[string]any{
		"post": string(wsEditJSON),
	})); err != nil {
		t.Fatalf("HandleWSEvent edited: %v", err)
	}
	msg2, _ := db.GetMessage(postID)
	if msg2 == nil || len(msg2.Files) != 2 {
		t.Fatalf("expected 2 enriched files after post_edited, got %+v", msg2)
	}

	// 3. post_edited replacing f1+f2 with a new single file f3 (smaller count) updates stored files cleanly.
	f3 := mmID("fchart03")
	fileInfos = []*model.FileInfo{{Id: f3, Name: "replaced.png", Extension: "png", MimeType: "image/png", Size: 512}}
	editPost := func(seq int64, updateAt int64, fids []string) {
		raw, _ := json.Marshal(map[string]any{
			"id": postID, "user_id": ownerID, "channel_id": chID,
			"type": model.PostTypeMessageAttachment, "message": "", "create_at": 4000, "update_at": updateAt,
			"file_ids": fids,
			"props": map[string]any{
				"from_webhook": "true", "override_username": "Grafana",
				"attachments": []any{map[string]any{"pretext": "@all Latency spike > 500ms", "title": "checkout-api"}},
			},
		})
		if _, err := mgr.HandleWSEvent(ctx, makeWSEvent(model.WebsocketEventPostEdited, seq, map[string]any{"post": string(raw)})); err != nil {
			t.Fatalf("HandleWSEvent edited seq=%d: %v", seq, err)
		}
	}
	editPost(3, 5000, []string{f3})
	msg3, _ := db.GetMessage(postID)
	if msg3 == nil || len(msg3.Files) != 1 || msg3.Files[0].ID != f3 {
		t.Fatalf("expected stored files replaced with [%s], got %+v", f3, msg3)
	}

	// 4. post_edited replacing f3 with f4 (SAME length 1 == 1!) still re-enriches and updates stored files.
	f4 := mmID("fchart04")
	fileInfos = []*model.FileInfo{{Id: f4, Name: "swapped.png", Extension: "png", MimeType: "image/png", Size: 512}}
	editPost(4, 5500, []string{f4})
	msg4, _ := db.GetMessage(postID)
	if msg4 == nil || len(msg4.Files) != 1 || msg4.Files[0].ID != f4 {
		t.Fatalf("expected stored files swapped 1->1 to [%s], got %+v", f4, msg4)
	}

	// 5. Post with a deleted file (DeleteAt > 0 filtered out) must NOT loop GetFileInfosForPost forever on replays.
	f5 := mmID("fchart05")
	fDel := mmID("fdel0006")
	var fetchCalls int
	api.getFileInfosFn = func(_ context.Context, _ string) ([]*model.FileInfo, error) {
		fetchCalls++
		return []*model.FileInfo{
			{Id: f5, Name: "live.png", Extension: "png", MimeType: "image/png", Size: 512},
			{Id: fDel, Name: "gone.png", Extension: "png", MimeType: "image/png", Size: 512, DeleteAt: 6000},
		}, nil
	}
	editPost(5, 6100, []string{f5, fDel})
	editPost(6, 6200, []string{f5, fDel})
	if fetchCalls != 1 {
		t.Fatalf("expected exactly 1 GetFileInfosForPost call for unchanged FileIds with deleted file, got %d", fetchCalls)
	}

	// 6. post_edited removing all attachments clears stored files locally.
	editPost(7, 6500, nil)
	msg7, _ := db.GetMessage(postID)
	if msg7 == nil || len(msg7.Files) != 0 {
		t.Fatalf("expected stored files cleared when edit removes all attachments, got %+v", msg7)
	}
}
