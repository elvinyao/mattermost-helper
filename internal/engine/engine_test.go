package engine

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/mattermost/mattermost/server/public/model"

	"mattermost-helper/internal/config"
	"mattermost-helper/internal/store"
)

const (
	testMMURL   = "https://chat.example.com"
	testMeID    = "u-me"
	testMeUser  = "elvin"
	testAliceID = "u-alice"
	testBobID   = "u-bob"
)

func setupEngineEnv(t *testing.T) (*store.DB, *config.SettingsStore, *ActionEngine) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ss := config.NewSettingsStore(dir)
	eng := New(db, ss, testMMURL, testMeID, testMeUser, "")
	return db, ss, eng
}

func makeChannel(id, ctype, name, display, team string) *store.Channel {
	return &store.Channel{
		ID:          id,
		Type:        ctype,
		Name:        name,
		DisplayName: display,
		TeamName:    team,
	}
}

func defaultEngChannel() *store.Channel {
	return makeChannel("ch-eng", "O", "engineering", "Engineering", "acme")
}

func aliceSender() Sender {
	return Sender{ID: testAliceID, Username: "alice", DisplayName: "Alice Lin"}
}

func meSender() Sender {
	return Sender{ID: testMeID, Username: testMeUser, DisplayName: "Elvin"}
}

func makePost(id, msg string, opts ...func(*model.Post)) *model.Post {
	p := &model.Post{
		Id:        id,
		UserId:    testAliceID,
		ChannelId: "ch-eng",
		Message:   msg,
		CreateAt:  1_700_000_000_000,
		UpdateAt:  1_700_000_000_000,
		Props:     model.StringInterface{},
	}
	for _, fn := range opts {
		fn(p)
	}
	return p
}

func TestDeepLinksAndUnitKeys(t *testing.T) {
	web, desk := BuildDeepLinks("https://chat.example.com/", "p123", "O", "core", "fallback")
	if web != "https://chat.example.com/core/pl/p123" || desk != "mattermost://chat.example.com/core/pl/p123" {
		t.Fatalf("unexpected channel links: %s | %s", web, desk)
	}

	// DM/GM with defaultTeamName use /<defaultTeam>/pl/<postID>.
	webDM, deskDM := BuildDeepLinks("https://chat.example.com", "p456", "D", "", "acme")
	if webDM != "https://chat.example.com/acme/pl/p456" || deskDM != "mattermost://chat.example.com/acme/pl/p456" {
		t.Fatalf("unexpected DM links with defaultTeam: %s | %s", webDM, deskDM)
	}

	webGM, deskGM := BuildDeepLinks("http://mm.local:8065/sub", "p789", "G", "", "acme")
	if webGM != "http://mm.local:8065/sub/acme/pl/p789" || deskGM != "mattermost://mm.local:8065/sub/acme/pl/p789" {
		t.Fatalf("unexpected GM links with defaultTeam: %s | %s", webGM, deskGM)
	}

	// Only when both teamName and defaultTeamName are empty do we fall back to /_redirect/pl/.
	webFallback, deskFallback := BuildDeepLinks("https://chat.example.com", "p999", "D", "", "")
	if webFallback != "https://chat.example.com/_redirect/pl/p999" || deskFallback != "mattermost://chat.example.com/_redirect/pl/p999" {
		t.Fatalf("unexpected empty-team fallback links: %s | %s", webFallback, deskFallback)
	}

	if got := UnitKeyForPost(&model.Post{Id: "p1", ChannelId: "c1"}, "O", ""); got != "thread:p1" {
		t.Fatalf("got %q", got)
	}
	if got := UnitKeyForPost(&model.Post{Id: "p2", ChannelId: "c1", RootId: "p1"}, "O", ""); got != "thread:p1" {
		t.Fatalf("got %q", got)
	}
	if got := UnitKeyForPost(&model.Post{Id: "p3", ChannelId: "dm1"}, "D", ""); got != "dm:dm1" {
		t.Fatalf("got %q", got)
	}
	if got := UnitKeyForPost(&model.Post{Id: "p4", ChannelId: "dm1", RootId: "p3"}, "D", ""); got != "thread:p3" {
		t.Fatalf("got %q", got)
	}

	// ReplyTargetRootID cases.
	if got := ReplyTargetRootID(nil); got != "" {
		t.Fatalf("nil item -> %q", got)
	}
	if got := ReplyTargetRootID(&store.Item{UnitKey: "dm:ch1", ChannelType: "D", LatestPostID: "p1"}); got != "" {
		t.Fatalf("flat DM -> %q, want empty", got)
	}
	if got := ReplyTargetRootID(&store.Item{UnitKey: "dm:ch2", ChannelType: "G", LatestPostID: "p2"}); got != "" {
		t.Fatalf("flat GM -> %q, want empty", got)
	}
	if got := ReplyTargetRootID(&store.Item{UnitKey: "thread:p-dm-root", ChannelType: "D", RootID: "p-dm-root", LatestPostID: "p3"}); got != "p-dm-root" {
		t.Fatalf("threaded DM -> %q", got)
	}
	if got := ReplyTargetRootID(&store.Item{UnitKey: "thread:p-ch-root", ChannelType: "O", RootID: "", LatestPostID: "p-ch-root"}); got != "p-ch-root" {
		t.Fatalf("channel root post -> %q", got)
	}
	if got := ReplyTargetRootID(&store.Item{UnitKey: "custom:1", ChannelType: "O", RootID: "", LatestPostID: "p-last"}); got != "p-last" {
		t.Fatalf("fallback to latest_post_id -> %q", got)
	}
}

func TestStripCodeAndQuotes(t *testing.T) {
	raw := "Intro\n" +
		"> @elvin quoted line\n" +
		"Inline `@elvin` snippet\n" +
		"```python\n@elvin\n@all\n```\n" +
		"Real text"
	cleaned := StripCodeAndQuotes(raw)
	if strings.Contains(cleaned, "@elvin") || strings.Contains(cleaned, "@all") {
		t.Fatalf("expected code/quotes stripped, got %q", cleaned)
	}
	if !strings.Contains(cleaned, "Intro") || !strings.Contains(cleaned, "Real text") {
		t.Fatalf("expected surrounding text preserved, got %q", cleaned)
	}
}

func TestDMGMAndSelfDMFiltering(t *testing.T) {
	db, _, eng := setupEngineEnv(t)

	// Self-DM ignored completely.
	selfDM := makeChannel("ch-self", "D", testMeID+"__"+testMeID, "", "")
	if it, err := eng.ProcessPost(
		makePost("p-self", "scratch", func(p *model.Post) { p.UserId = testMeID; p.ChannelId = "ch-self" }),
		selfDM, meSender(), nil, false,
	); err != nil || it != nil {
		t.Fatalf("self-DM from me should be ignored: item=%v err=%v", it, err)
	}
	if it, err := eng.ProcessPost(
		makePost("p-self2", "weird", func(p *model.Post) { p.ChannelId = "ch-self" }),
		selfDM, aliceSender(), nil, false,
	); err != nil || it != nil {
		t.Fatalf("self-DM from other should be ignored: item=%v err=%v", it, err)
	}

	// Regular 1:1 DM creates reply item and folds consecutive messages.
	dm := makeChannel("ch-dm1", "D", testAliceID+"__"+testMeID, "", "")
	item1, err := eng.ProcessPost(
		makePost("p1", "Hey, have 5 mins?", func(p *model.Post) { p.ChannelId = "ch-dm1"; p.CreateAt = 1000 }),
		dm, aliceSender(), nil, false,
	)
	if err != nil || item1 == nil {
		t.Fatalf("DM item1 failed: item=%v err=%v", item1, err)
	}
	if item1.UnitKey != "dm:ch-dm1" || item1.State != "reply" || !item1.NeedsReply ||
		item1.TriggerKind != "dm" || item1.UnreadCount != 1 ||
		item1.WebURL != "https://chat.example.com/_redirect/pl/p1" ||
		item1.DesktopURL != "mattermost://chat.example.com/_redirect/pl/p1" {
		t.Fatalf("unexpected DM item1: %+v", item1)
	}

	item2, err := eng.ProcessPost(
		makePost("p2", "Need sign-off on v2", func(p *model.Post) { p.ChannelId = "ch-dm1"; p.CreateAt = 2000 }),
		dm, aliceSender(), nil, false,
	)
	if err != nil || item2 == nil {
		t.Fatalf("DM item2 failed: %v", err)
	}
	if item2.UnreadCount != 2 || item2.TriggerAt != 1000 || item2.LastActivityAt != 2000 {
		t.Fatalf("unexpected folded DM item2: %+v", item2)
	}
	msgs, _ := db.ListMessages("dm:ch-dm1", 30)
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(msgs))
	}

	// Replying in DM auto-resolves to done.
	resolved, err := eng.ProcessPost(
		makePost("p2-me", "Signed off!", func(p *model.Post) { p.UserId = testMeID; p.ChannelId = "ch-dm1"; p.CreateAt = 2500 }),
		dm, meSender(), nil, false,
	)
	if err != nil || resolved == nil {
		t.Fatalf("DM resolve failed: %v", err)
	}
	if resolved.State != "done" || resolved.NeedsReply || resolved.UnreadCount != 0 {
		t.Fatalf("expected done item, got %+v", resolved)
	}
	msgs, _ = db.ListMessages("dm:ch-dm1", 30)
	if len(msgs) != 3 {
		t.Fatalf("expected 3 messages, got %d", len(msgs))
	}

	// Group message -> trigger_kind="gm", state="reply".
	gm := makeChannel("ch-gm1", "G", "gm-hash", "Alice, Bob", "")
	gmItem, err := eng.ProcessPost(
		makePost("p3", "Let's sync at 3pm", func(p *model.Post) { p.ChannelId = "ch-gm1"; p.CreateAt = 3000 }),
		gm, aliceSender(), nil, false,
	)
	if err != nil || gmItem == nil {
		t.Fatalf("GM item failed: %v", err)
	}
	if gmItem.UnitKey != "dm:ch-gm1" || gmItem.TriggerKind != "gm" || gmItem.State != "reply" {
		t.Fatalf("unexpected GM item: %+v", gmItem)
	}
}

func TestSystemAndDeletedMessagesIgnored(t *testing.T) {
	_, _, eng := setupEngineEnv(t)
	ch := defaultEngChannel()
	if it, err := eng.ProcessPost(
		makePost("p1", "@elvin joined", func(p *model.Post) { p.Type = "system_join_channel" }),
		ch, aliceSender(), nil, false,
	); err != nil || it != nil {
		t.Fatalf("expected system post ignored")
	}
	if it, err := eng.ProcessPost(
		makePost("p2", "@elvin deleted", func(p *model.Post) { p.DeleteAt = 1_700_000_000_001 }),
		ch, aliceSender(), nil, false,
	); err != nil || it != nil {
		t.Fatalf("expected deleted post ignored")
	}
}

func TestDirectMentionCodeblockExclusionKeywordsAndPostEdited(t *testing.T) {
	_, ss, eng := setupEngineEnv(t)
	settings := ss.Load()
	settings.Keywords = []string{"oncall", "紧急发布"}
	if _, err := ss.Save(settings); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	ch := defaultEngChannel()

	negatives := []string{
		"```\n@elvin please check\n```",
		"Run `@elvin` locally",
		"> @elvin said something earlier",
		"Contact foo@elvin.com",
		"Hey @elvin_yao and @elvin2",
		"Just a normal channel message",
	}
	for i, msg := range negatives {
		it, err := eng.ProcessPost(makePost("p-neg-"+string(rune('a'+i)), msg), ch, aliceSender(), nil, false)
		if err != nil || it != nil {
			t.Fatalf("negative message %q should not trigger, got %+v (err=%v)", msg, it, err)
		}
	}

	wsStripped := []string{
		"```\n@elvin please check\n```",
		"Run `@elvin` locally",
		"> @elvin said something earlier",
		"`@all` inside code",
	}
	for i, msg := range wsStripped {
		it, err := eng.ProcessPost(
			makePost("p-neg-ws-"+string(rune('a'+i)), msg),
			ch, aliceSender(), []string{testMeID}, false,
		)
		if err != nil || it != nil {
			t.Fatalf("WS stripped mention %q should not trigger, got %+v (err=%v)", msg, it, err)
		}
	}

	// Mention inside code AND also outside code triggers.
	mixed, err := eng.ProcessPost(
		makePost("p-mixed", "Run `@elvin` — @elvin does this work?", func(p *model.Post) { p.CreateAt = 900 }),
		ch, aliceSender(), []string{testMeID}, false,
	)
	if err != nil || mixed == nil || mixed.State != "reply" || mixed.TriggerKind != "mention" {
		t.Fatalf("mixed code + real mention should trigger: %+v err=%v", mixed, err)
	}

	// CJK adjacency works.
	cjk, err := eng.ProcessPost(
		makePost("p-pos-1", "请@elvin看下这个PR", func(p *model.Post) { p.CreateAt = 1000 }),
		ch, aliceSender(), nil, false,
	)
	if err != nil || cjk == nil || cjk.UnitKey != "thread:p-pos-1" || cjk.State != "reply" ||
		cjk.TriggerKind != "mention" || cjk.WebURL != "https://chat.example.com/acme/pl/p-pos-1" {
		t.Fatalf("CJK adjacent mention failed: %+v err=%v", cjk, err)
	}

	// Trailing period at sentence end works; email domain does not.
	period, err := eng.ProcessPost(
		makePost("p-period", "Can you check @elvin.", func(p *model.Post) { p.CreateAt = 1100 }),
		ch, aliceSender(), nil, false,
	)
	if err != nil || period == nil || period.TriggerKind != "mention" {
		t.Fatalf("trailing period mention should trigger: %+v err=%v", period, err)
	}

	// Keyword triggers (ASCII word boundary & CJK substring).
	if it, _ := eng.ProcessPost(makePost("p-kw-neg", "noncalling"), ch, aliceSender(), nil, false); it != nil {
		t.Fatalf("noncalling must not match keyword oncall")
	}
	if it, _ := eng.ProcessPost(makePost("p-kw-1", "Who is oncall tonight?"), ch, aliceSender(), nil, false); it == nil || it.TriggerKind != "mention" {
		t.Fatalf("oncall keyword failed: %+v", it)
	}
	if it, _ := eng.ProcessPost(makePost("p-kw-2", "今天下午需要紧急发布一版"), ch, aliceSender(), nil, false); it == nil || it.TriggerKind != "mention" {
		t.Fatalf("CJK keyword failed: %+v", it)
	}

	// post_edited adding @me creates item; editing same post again does not inflate unread_count.
	if it, _ := eng.ProcessPost(makePost("p-edit-1", "Original text", func(p *model.Post) { p.CreateAt = 5000 }), ch, aliceSender(), nil, false); it != nil {
		t.Fatalf("unmentioned post should not trigger")
	}
	edited, err := eng.ProcessPost(
		makePost("p-edit-1", "Updated text: @elvin can you review?", func(p *model.Post) { p.CreateAt = 5000 }),
		ch, aliceSender(), nil, true,
	)
	if err != nil || edited == nil || edited.State != "reply" || edited.UnreadCount != 1 {
		t.Fatalf("edited mention failed: %+v err=%v", edited, err)
	}
	editedAgain, err := eng.ProcessPost(
		makePost("p-edit-1", "Updated text: @elvin can you review asap?", func(p *model.Post) { p.CreateAt = 5000 }),
		ch, aliceSender(), nil, true,
	)
	if err != nil || editedAgain == nil || editedAgain.UnreadCount != 1 {
		t.Fatalf("second edit inflated unread_count: %+v err=%v", editedAgain, err)
	}
}

func TestBroadcastFYIVIPEscalationAndNoDowngrade(t *testing.T) {
	_, ss, eng := setupEngineEnv(t)
	settings := ss.Load()
	settings.VIPUsers = []string{"boss"}
	settings.VIPChannels = []string{"incidents"}
	_, _ = ss.Save(settings)

	chGeneral := makeChannel("ch-gen", "O", "general", "General", "acme")
	chVIP := makeChannel("ch-inc", "O", "incidents", "Incidents", "acme")

	// Regular @all -> FYI even when server WS mentions includes ME_ID.
	fyi, err := eng.ProcessPost(
		makePost("p-all-1", "@all Town hall starts in 10 minutes", func(p *model.Post) { p.ChannelId = "ch-gen"; p.CreateAt = 1000 }),
		chGeneral, aliceSender(), []string{testMeID, testBobID}, false,
	)
	if err != nil || fyi == nil || fyi.State != "fyi" || fyi.NeedsReply || fyi.Priority != "normal" || fyi.TriggerKind != "broadcast" {
		t.Fatalf("unexpected FYI item: %+v err=%v", fyi, err)
	}

	// Combined @all + explicit @me -> direct mention wins.
	both, err := eng.ProcessPost(
		makePost("p-all-me", "@all FYI, @elvin please approve", func(p *model.Post) { p.ChannelId = "ch-gen"; p.CreateAt = 1500 }),
		chGeneral, aliceSender(), []string{testMeID, testBobID}, false,
	)
	if err != nil || both == nil || both.State != "reply" || both.TriggerKind != "mention" {
		t.Fatalf("direct mention should win over @all: %+v err=%v", both, err)
	}

	// Server group mention (`mentions=[ME_ID]` without broadcast token) -> direct mention!
	grp, err := eng.ProcessPost(
		makePost("p-grp", "Hey @backend-team check dashboard", func(p *model.Post) { p.ChannelId = "ch-gen"; p.CreateAt = 1600 }),
		chGeneral, aliceSender(), []string{testMeID}, false,
	)
	if err != nil || grp == nil || grp.State != "reply" || grp.TriggerKind != "mention" {
		t.Fatalf("server group mention should trigger: %+v err=%v", grp, err)
	}

	// VIP sender posting @channel -> reply + high priority.
	vipPost, err := eng.ProcessPost(
		makePost("p-vip-1", "@channel Please confirm Q4 goals by EOD", func(p *model.Post) { p.UserId = "u-boss"; p.ChannelId = "ch-gen"; p.CreateAt = 2000 }),
		chGeneral, Sender{ID: "u-boss", Username: "boss", DisplayName: "Big Boss"}, nil, false,
	)
	if err != nil || vipPost == nil || vipPost.State != "reply" || !vipPost.NeedsReply || vipPost.Priority != "high" {
		t.Fatalf("VIP sender escalation failed: %+v err=%v", vipPost, err)
	}

	// VIP channel @here -> reply + high priority.
	incPost, err := eng.ProcessPost(
		makePost("p-inc-1", "@here API latency spike on us-east", func(p *model.Post) { p.UserId = testBobID; p.ChannelId = "ch-inc"; p.CreateAt = 3000 }),
		chVIP, Sender{ID: testBobID, Username: "bob", DisplayName: "Bob"}, nil, false,
	)
	if err != nil || incPost == nil || incPost.State != "reply" || incPost.Priority != "high" {
		t.Fatalf("VIP channel escalation failed: %+v err=%v", incPost, err)
	}

	// Broadcast reply in an existing `reply` thread must NOT downgrade it to `fyi`.
	root, _ := eng.ProcessPost(
		makePost("p-root", "@elvin please check auth logs", func(p *model.Post) { p.ChannelId = "ch-gen"; p.CreateAt = 4000 }),
		chGeneral, aliceSender(), nil, false,
	)
	if root == nil || root.State != "reply" {
		t.Fatalf("expected reply root")
	}
	follow, err := eng.ProcessPost(
		makePost("p-follow", "@here sharing context for everyone", func(p *model.Post) { p.UserId = testBobID; p.ChannelId = "ch-gen"; p.RootId = "p-root"; p.CreateAt = 5000 }),
		chGeneral, Sender{ID: testBobID, Username: "bob"}, nil, false,
	)
	if err != nil || follow == nil || follow.UnitKey != "thread:p-root" || follow.State != "reply" || !follow.NeedsReply {
		t.Fatalf("broadcast downgraded existing reply item: %+v err=%v", follow, err)
	}
}

func TestBotAndMutedChannelFilters(t *testing.T) {
	_, ss, eng := setupEngineEnv(t)
	settings := ss.Load()
	settings.MutedChannels = []string{"noisy-alerts"}
	settings.VIPChannels = []string{"vip-ops"}
	settings.IgnoreBots = true
	_, _ = ss.Save(settings)

	chNormal := makeChannel("ch-1", "O", "dev", "Dev", "acme")
	chMuted := makeChannel("ch-2", "O", "noisy-alerts", "Noisy Alerts", "acme")
	chVIP := makeChannel("ch-3", "O", "vip-ops", "VIP Ops", "acme")

	// Bot posting @all in normal channel -> ignored.
	if it, _ := eng.ProcessPost(
		makePost("p-b1", "@all build succeeded", func(p *model.Post) { p.ChannelId = "ch-1"; p.Props = model.StringInterface{"from_bot": "true"} }),
		chNormal, Sender{ID: "u-ci", Username: "ci-bot"}, nil, false,
	); it != nil {
		t.Fatalf("expected normal bot broadcast ignored")
	}

	// Bot directly mentioning @elvin -> allowed!
	if it, _ := eng.ProcessPost(
		makePost("p-b2", "@elvin your PR failed CI", func(p *model.Post) { p.ChannelId = "ch-1"; p.Props = model.StringInterface{"from_webhook": "true"} }),
		chNormal, Sender{ID: "u-ci", Username: "ci-bot"}, nil, false,
	); it == nil || it.State != "reply" {
		t.Fatalf("bot direct mention should be allowed: %+v", it)
	}

	// Bot posting @all in VIP channel -> allowed!
	if it, _ := eng.ProcessPost(
		makePost("p-b3", "@all P0 alert fired", func(p *model.Post) { p.ChannelId = "ch-3"; p.Props = model.StringInterface{"from_bot": "true"} }),
		chVIP, Sender{ID: "u-alert", Username: "pager-bot"}, nil, false,
	); it == nil || it.Priority != "high" {
		t.Fatalf("VIP channel bot alert should be allowed: %+v", it)
	}

	// Muted channel skips @all, allows direct @mention.
	if it, _ := eng.ProcessPost(
		makePost("p-m1", "@all weekly digest", func(p *model.Post) { p.ChannelId = "ch-2" }),
		chMuted, aliceSender(), nil, false,
	); it != nil {
		t.Fatalf("muted channel broadcast should be skipped")
	}
	if it, _ := eng.ProcessPost(
		makePost("p-m2", "@elvin please take a look", func(p *model.Post) { p.ChannelId = "ch-2" }),
		chMuted, aliceSender(), nil, false,
	); it == nil || it.State != "reply" {
		t.Fatalf("muted channel direct mention should pass: %+v", it)
	}
}

func TestTrackedThreadFollowupAndPoliteClosingFilter(t *testing.T) {
	db, _, eng := setupEngineEnv(t)
	ch := defaultEngChannel()

	// Step 1: I start a thread -> tracked_threads recorded.
	if it, err := eng.ProcessPost(
		makePost("p-t1", "I deployed v1.2 to staging", func(p *model.Post) { p.UserId = testMeID; p.CreateAt = 1000 }),
		ch, meSender(), nil, false,
	); err != nil || it != nil {
		t.Fatalf("my own root post should not create inbox item: %+v err=%v", it, err)
	}
	tracked, _ := db.GetTrackedThread("p-t1")
	if tracked == nil || tracked.MyLastPostAt != 1000 {
		t.Fatalf("expected tracked thread at 1000, got %+v", tracked)
	}

	// Step 2: Polite closings do NOT create reply item.
	for i, closing := range []string{"好的", "收到！", "ok thanks", "LGTM 👍", "👍"} {
		res, err := eng.ProcessPost(
			makePost("p-close-"+string(rune('a'+i)), closing, func(p *model.Post) { p.RootId = "p-t1"; p.CreateAt = int64(2000 + i) }),
			ch, aliceSender(), nil, false,
		)
		if err != nil || res != nil {
			t.Fatalf("polite closing %q should not open reply item: %+v err=%v", closing, res, err)
		}
	}

	// Step 3: Substantive reply (or question mark) opens reply item.
	sub, err := eng.ProcessPost(
		makePost("p-sub-1", "收到，顺便问下数据库迁移脚本跑了吗？", func(p *model.Post) { p.RootId = "p-t1"; p.CreateAt = 3000 }),
		ch, aliceSender(), nil, false,
	)
	if err != nil || sub == nil || sub.UnitKey != "thread:p-t1" || sub.State != "reply" || sub.TriggerKind != "thread" {
		t.Fatalf("substantive reply failed: %+v err=%v", sub, err)
	}

	// Step 4: My reply auto-resolves reply -> done.
	resolved, err := eng.ProcessPost(
		makePost("p-me-2", "跑完了，验证通过", func(p *model.Post) { p.UserId = testMeID; p.RootId = "p-t1"; p.CreateAt = 4000 }),
		ch, meSender(), nil, false,
	)
	if err != nil || resolved == nil || resolved.State != "done" || resolved.NeedsReply || resolved.UnreadCount != 0 {
		t.Fatalf("my reply should resolve to done: %+v err=%v", resolved, err)
	}

	// Step 5: Polite closing after done does NOT reopen, but appends message.
	afterDone, err := eng.ProcessPost(
		makePost("p-close-after", "谢谢！", func(p *model.Post) { p.RootId = "p-t1"; p.CreateAt = 5000 }),
		ch, aliceSender(), nil, false,
	)
	if err != nil || afterDone != nil {
		t.Fatalf("polite closing after done should not reopen: %+v err=%v", afterDone, err)
	}
	if cur, _ := db.GetItem("thread:p-t1"); cur == nil || cur.State != "done" {
		t.Fatalf("expected item to stay done, got %+v", cur)
	}
	msgs, _ := db.ListMessages("thread:p-t1", 30)
	foundClose := false
	for _, m := range msgs {
		if m.PostID == "p-close-after" {
			foundClose = true
		}
	}
	if !foundClose {
		t.Fatalf("expected polite closing appended to timeline")
	}

	// Step 6: Real follow-up reopens to reply.
	reopened, err := eng.ProcessPost(
		makePost("p-reopen", "Wait, staging auth is returning 500 now", func(p *model.Post) { p.RootId = "p-t1"; p.CreateAt = 6000 }),
		ch, aliceSender(), nil, false,
	)
	if err != nil || reopened == nil || reopened.State != "reply" || !reopened.NeedsReply || reopened.UnreadCount != 1 {
		t.Fatalf("real follow-up should reopen: %+v err=%v", reopened, err)
	}

	// Step 7: Waiting -> follow-up reopens & clears waiting_overdue and waiting_since.
	_, _ = db.UpdateItem("thread:p-t1", map[string]any{
		"state":           "waiting",
		"waiting_since":   int64(6500),
		"waiting_overdue": true,
		"needs_reply":     false,
	})
	woke, err := eng.ProcessPost(
		makePost("p-wait-reply", "Here are the 500 stack traces", func(p *model.Post) { p.RootId = "p-t1"; p.CreateAt = 7000 }),
		ch, aliceSender(), nil, false,
	)
	if err != nil || woke == nil || woke.State != "reply" || woke.WaitingOverdue || woke.WaitingSince != nil {
		t.Fatalf("follow-up on waiting failed: %+v err=%v", woke, err)
	}
}

func TestReplyAutoResolveVsTaskDecoupling(t *testing.T) {
	db, _, eng := setupEngineEnv(t)
	ch := defaultEngChannel()

	item, _ := eng.ProcessPost(
		makePost("p-task-1", "@elvin please rotate the staging cert", func(p *model.Post) { p.CreateAt = 1000 }),
		ch, aliceSender(), nil, false,
	)
	if item == nil || item.State != "reply" {
		t.Fatalf("expected reply item")
	}

	alice := aliceSender()
	task, err := eng.ProcessReaction(
		&model.Reaction{UserId: testMeID, PostId: "p-task-1", EmojiName: ":pushpin:"},
		makePost("p-task-1", "@elvin please rotate the staging cert", func(p *model.Post) { p.CreateAt = 1000 }),
		ch, &alice, false, 0,
	)
	if err != nil || task == nil || task.State != "task" || !task.NeedsReply {
		t.Fatalf("pushpin upgrade to task should preserve needs_reply: %+v err=%v", task, err)
	}

	// My reply clears needs_reply=false, NEVER closes task!
	afterReply, err := eng.ProcessPost(
		makePost("p-task-2", "Got it, doing this afternoon", func(p *model.Post) { p.UserId = testMeID; p.RootId = "p-task-1"; p.CreateAt = 2000 }),
		ch, meSender(), nil, false,
	)
	if err != nil || afterReply == nil || afterReply.State != "task" || afterReply.NeedsReply {
		t.Fatalf("reply on task must keep task open and clear needs_reply: %+v err=%v", afterReply, err)
	}

	// Follow-up from other sets needs_reply=true while staying task.
	followup, err := eng.ProcessPost(
		makePost("p-task-3", "Also rotate webhook secret?", func(p *model.Post) { p.RootId = "p-task-1"; p.CreateAt = 3000 }),
		ch, aliceSender(), nil, false,
	)
	if err != nil || followup == nil || followup.State != "task" || !followup.NeedsReply {
		t.Fatalf("follow-up on task failed: %+v err=%v", followup, err)
	}
	msgs, _ := db.ListMessages("thread:p-task-1", 30)
	if len(msgs) != 3 {
		t.Fatalf("expected 3 messages, got %d", len(msgs))
	}
}

func TestCustomEmojiCaptureAndActions(t *testing.T) {
	db, ss, eng := setupEngineEnv(t)
	settings := ss.Load()
	settings.EmojiRules = append(settings.EmojiRules,
		config.EmojiRule{Emoji: "fire", Action: "task", Priority: "high", Tag: "urgent", SnoozeHours: 4},
		config.EmojiRule{Emoji: "zzz", Action: "snooze", Priority: "normal", SnoozeHours: 6},
		config.EmojiRule{Emoji: "eyes", Action: "fyi", Priority: "normal", SnoozeHours: 4},
		config.EmojiRule{Emoji: "no_entry", Action: "ignore", Priority: "normal", SnoozeHours: 4},
	)
	if _, err := ss.Save(settings); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	ch := defaultEngChannel()
	randomPost := makePost("p-any", "Interesting architecture proposal in #engineering", func(p *model.Post) { p.CreateAt = 1000 })
	alice := aliceSender()

	// Ignored reactions: other user, removed, unknown emoji.
	if it, _ := eng.ProcessReaction(&model.Reaction{UserId: testAliceID, PostId: "p-any", EmojiName: "fire"}, randomPost, ch, &alice, false, 0); it != nil {
		t.Fatalf("other user reaction must be ignored")
	}
	if it, _ := eng.ProcessReaction(&model.Reaction{UserId: testMeID, PostId: "p-any", EmojiName: "fire"}, randomPost, ch, &alice, true, 0); it != nil {
		t.Fatalf("removed reaction must be ignored")
	}
	if it, _ := eng.ProcessReaction(&model.Reaction{UserId: testMeID, PostId: "p-any", EmojiName: "unknown_emoji"}, randomPost, ch, &alice, false, 0); it != nil {
		t.Fatalf("unconfigured emoji must be ignored")
	}

	// Capture unmentioned post with custom :FIRE: -> high-priority tagged task.
	captured, err := eng.ProcessReaction(&model.Reaction{UserId: testMeID, PostId: "p-any", EmojiName: ":FIRE:"}, randomPost, ch, &alice, false, 10_000)
	if err != nil || captured == nil || captured.UnitKey != "thread:p-any" || captured.TriggerKind != "emoji" ||
		captured.State != "task" || captured.Priority != "high" || captured.Tag != "urgent" {
		t.Fatalf("custom emoji capture failed: %+v err=%v", captured, err)
	}
	msgs, _ := db.ListMessages("thread:p-any", 30)
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}

	// Snooze preserves prev_state="task" and sets snooze_until = now + 6h.
	snoozed, err := eng.ProcessReaction(&model.Reaction{UserId: testMeID, PostId: "p-any", EmojiName: "zzz"}, randomPost, ch, &alice, false, 20_000)
	if err != nil || snoozed == nil || snoozed.State != "snoozed" || snoozed.PrevState != "task" ||
		snoozed.SnoozeUntil == nil || *snoozed.SnoozeUntil != 20_000+6*msPerHour {
		t.Fatalf("snooze reaction failed: %+v err=%v", snoozed, err)
	}

	// Waiting sets waiting_since and clears needs_reply.
	waiting, err := eng.ProcessReaction(&model.Reaction{UserId: testMeID, PostId: "p-any", EmojiName: "hourglass_flowing_sand"}, randomPost, ch, &alice, false, 30_000)
	if err != nil || waiting == nil || waiting.State != "waiting" || waiting.WaitingSince == nil || *waiting.WaitingSince != 30_000 || waiting.WaitingOverdue {
		t.Fatalf("waiting reaction failed: %+v err=%v", waiting, err)
	}

	// Ignore marks done.
	ignored, err := eng.ProcessReaction(&model.Reaction{UserId: testMeID, PostId: "p-any", EmojiName: "no_entry"}, randomPost, ch, &alice, false, 40_000)
	if err != nil || ignored == nil || ignored.State != "done" || ignored.NeedsReply {
		t.Fatalf("ignore reaction failed: %+v err=%v", ignored, err)
	}
}

func TestMaintenanceTickSnoozeWaitingAndFYI(t *testing.T) {
	db, ss, eng := setupEngineEnv(t)
	settings := ss.Load()
	settings.WaitingTimeoutHours = 24
	settings.FYIAutoArchiveDays = 3
	_, _ = ss.Save(settings)

	now := int64(1_700_500_000_000)
	duePast := now - 1000
	dueNow := now
	future := now + 2*msPerHour
	waitOld := now - 25*msPerHour
	waitFresh := now - 2*msPerHour

	items := []store.Item{
		{UnitKey: "thread:s-due-reply", State: "snoozed", PrevState: "reply", TriggerKind: "mention", TriggerAt: now - 5*msPerHour, LastActivityAt: now - 5*msPerHour, SnoozeUntil: &duePast},
		{UnitKey: "thread:s-due-task", State: "snoozed", PrevState: "task", NeedsReply: false, TriggerKind: "emoji", TriggerAt: now - 5*msPerHour, LastActivityAt: now - 5*msPerHour, SnoozeUntil: &dueNow},
		{UnitKey: "thread:s-future", State: "snoozed", PrevState: "reply", TriggerKind: "mention", TriggerAt: now - msPerHour, LastActivityAt: now - msPerHour, SnoozeUntil: &future},
		{UnitKey: "thread:w-overdue", State: "waiting", WaitingSince: &waitOld, TriggerKind: "thread", TriggerAt: now - 26*msPerHour, LastActivityAt: now - 25*msPerHour},
		{UnitKey: "thread:w-fresh", State: "waiting", WaitingSince: &waitFresh, TriggerKind: "thread", TriggerAt: now - 3*msPerHour, LastActivityAt: now - 2*msPerHour},
		{UnitKey: "thread:f-old", State: "fyi", TriggerKind: "broadcast", TriggerAt: now - 4*msPerDay, LastActivityAt: now - 4*msPerDay},
		{UnitKey: "thread:f-new", State: "fyi", TriggerKind: "broadcast", TriggerAt: now - 1*msPerDay, LastActivityAt: now - 1*msPerDay},
	}
	for _, it := range items {
		if _, err := db.UpsertItem(it); err != nil {
			t.Fatalf("upsert %s: %v", it.UnitKey, err)
		}
	}

	changed, err := eng.RunMaintenanceTick(now)
	if err != nil {
		t.Fatalf("RunMaintenanceTick: %v", err)
	}
	if changed != 4 {
		t.Fatalf("expected 4 changes, got %d", changed)
	}

	wokeReply, _ := db.GetItem("thread:s-due-reply")
	if wokeReply.State != "reply" || !wokeReply.NeedsReply || wokeReply.SnoozeUntil != nil {
		t.Fatalf("unexpected wokeReply: %+v", wokeReply)
	}
	wokeTask, _ := db.GetItem("thread:s-due-task")
	if wokeTask.State != "task" || wokeTask.NeedsReply || wokeTask.SnoozeUntil != nil {
		t.Fatalf("unexpected wokeTask: %+v", wokeTask)
	}
	if sFut, _ := db.GetItem("thread:s-future"); sFut.State != "snoozed" {
		t.Fatalf("future snooze should remain snoozed")
	}
	if wOver, _ := db.GetItem("thread:w-overdue"); !wOver.WaitingOverdue {
		t.Fatalf("overdue waiting should be marked")
	}
	if wFresh, _ := db.GetItem("thread:w-fresh"); wFresh.WaitingOverdue {
		t.Fatalf("fresh waiting should not be overdue")
	}
	if fOld, _ := db.GetItem("thread:f-old"); fOld.State != "done" {
		t.Fatalf("old FYI should auto-archive to done")
	}
	if fNew, _ := db.GetItem("thread:f-new"); fNew.State != "fyi" {
		t.Fatalf("recent FYI should stay fyi")
	}
}

func TestAutoResolveLastActivityAndIdempotentOutOfOrderGuards(t *testing.T) {
	db, _, eng := setupEngineEnv(t)
	dm := makeChannel("ch-dm-ord", "D", testAliceID+"__"+testMeID, "", "")

	i1, _ := eng.ProcessPost(makePost("p-dm-1", "First question", func(p *model.Post) { p.ChannelId = "ch-dm-ord"; p.CreateAt = 1000 }), dm, aliceSender(), nil, false)
	i2, _ := eng.ProcessPost(makePost("p-dm-2", "Second urgent question", func(p *model.Post) { p.ChannelId = "ch-dm-ord"; p.CreateAt = 3000 }), dm, aliceSender(), nil, false)
	if i1 == nil || i2 == nil || i2.TriggerAt != 1000 || i2.LastActivityAt != 3000 || i2.UnreadCount != 2 {
		t.Fatalf("unexpected i1/i2: %+v | %+v", i1, i2)
	}

	// Idempotent replay of latest_post_id (non-edit) does NOT inflate unread_count.
	if it, _ := eng.ProcessPost(makePost("p-dm-2", "Second urgent question", func(p *model.Post) { p.ChannelId = "ch-dm-ord"; p.CreateAt = 3000 }), dm, aliceSender(), nil, false); it != nil {
		t.Fatalf("replay of latest_post_id should return nil")
	}
	if cur, _ := db.GetItem("dm:ch-dm-ord"); cur.UnreadCount != 2 {
		t.Fatalf("expected unread_count=2, got %d", cur.UnreadCount)
	}

	// Out-of-order older incoming post records message without overwriting newer metadata.
	if it, _ := eng.ProcessPost(
		makePost("p-dm-mid", "Middle context", func(p *model.Post) { p.UserId = testBobID; p.ChannelId = "ch-dm-ord"; p.CreateAt = 2000 }),
		dm, Sender{ID: testBobID, Username: "bob", DisplayName: "Bob"}, nil, false,
	); it != nil {
		t.Fatalf("out-of-order older post should return nil")
	}
	cur, _ := db.GetItem("dm:ch-dm-ord")
	if cur.LatestPostID != "p-dm-2" || cur.Preview != "Second urgent question" ||
		cur.SenderName != "Alice Lin" || !strings.HasSuffix(cur.WebURL, "/pl/p-dm-2") {
		t.Fatalf("older post overwrote newer metadata: %+v", cur)
	}
	msgs, _ := db.ListMessages("dm:ch-dm-ord", 30)
	foundMid := false
	for _, m := range msgs {
		if m.PostID == "p-dm-mid" {
			foundMid = true
		}
	}
	if !foundMid {
		t.Fatalf("older post should still be recorded in messages")
	}

	// Older reply from me (t=2500 < last_activity_at=3000) must NOT resolve Alice's t=3000 post.
	if it, _ := eng.ProcessPost(
		makePost("p-me-old", "Earlier reply", func(p *model.Post) { p.UserId = testMeID; p.ChannelId = "ch-dm-ord"; p.CreateAt = 2500 }),
		dm, meSender(), nil, false,
	); it != nil {
		t.Fatalf("older my-post must not auto-resolve newer incoming message")
	}
	if cur, _ := db.GetItem("dm:ch-dm-ord"); cur.State != "reply" {
		t.Fatalf("expected state=reply, got %s", cur.State)
	}

	// Newer reply from me (t=3500 >= last_activity_at=3000) resolves to done.
	resolved, _ := eng.ProcessPost(
		makePost("p-me-new", "Answered second q too", func(p *model.Post) { p.UserId = testMeID; p.ChannelId = "ch-dm-ord"; p.CreateAt = 3500 }),
		dm, meSender(), nil, false,
	)
	if resolved == nil || resolved.State != "done" {
		t.Fatalf("newer my-post should resolve to done: %+v", resolved)
	}

	// Replaying latest_post_id or older post after done must NOT reopen done!
	if it, _ := eng.ProcessPost(makePost("p-dm-2", "Second urgent question", func(p *model.Post) { p.ChannelId = "ch-dm-ord"; p.CreateAt = 3000 }), dm, aliceSender(), nil, false); it != nil {
		t.Fatalf("replaying latest_post_id must not reopen done")
	}
	if it, _ := eng.ProcessPost(makePost("p-dm-1", "First question", func(p *model.Post) { p.ChannelId = "ch-dm-ord"; p.CreateAt = 1000 }), dm, aliceSender(), nil, false); it != nil {
		t.Fatalf("replaying older post must not reopen done")
	}
	if cur, _ := db.GetItem("dm:ch-dm-ord"); cur.State != "done" {
		t.Fatalf("expected item to remain done, got %s", cur.State)
	}
}

func TestMatchReplyRulePriorityKeywordsShortcodesUnicodeAndCodeStrip(t *testing.T) {
	rules := []config.EmojiRule{
		{Emoji: "white_check_mark", ReplyKeywords: []string{"all set"}, Action: "done", Priority: "normal", SnoozeHours: 4},
		{Emoji: "alarm_clock", ReplyKeywords: []string{"明天再看", "明日確認"}, Action: "snooze", Priority: "normal", SnoozeHours: 4},
		{Emoji: "hourglass_flowing_sand", ReplyKeywords: []string{"麻烦确认", "お願いします"}, Action: "waiting", Priority: "normal", SnoozeHours: 4},
		{Emoji: "pushpin", ReplyKeywords: []string{"我看下", "確認します", "todo", "on it"}, Action: "task", Priority: "normal", Tag: "t1", SnoozeHours: 4},
		{Emoji: "rocket", ReplyKeywords: []string{"ship"}, Action: "task", Priority: "high", Tag: "release", SnoozeHours: 4},
	}

	// Action priority: task beats snooze even though snooze appeared earlier in slice.
	r, tok, ok := MatchReplyRule("好的，明天再看，先我看下日志", rules)
	if !ok || r.Action != "task" || tok != "我看下" {
		t.Fatalf("expected task/我看下 to beat snooze, got action=%q tok=%q ok=%v", r.Action, tok, ok)
	}

	// Equal action priority preserves slice order: pushpin rule before rocket rule.
	r, tok, ok = MatchReplyRule("todo and ship today", rules)
	if !ok || r.Tag != "t1" || tok != "todo" {
		t.Fatalf("expected first task rule to win on tie, got %+v tok=%q ok=%v", r, tok, ok)
	}

	// ASCII single-word boundary rejects substring inside longer word.
	if _, _, ok := MatchReplyRule("autodo list", rules); ok {
		t.Fatalf("autodo should not match ASCII keyword todo")
	}
	// Multi-word ASCII phrase matches case-insensitively.
	r, tok, ok = MatchReplyRule("Sure, I'm On It right now", rules)
	if !ok || r.Action != "task" || tok != "on it" {
		t.Fatalf("multi-word phrase failed: %+v tok=%q ok=%v", r, tok, ok)
	}

	// Inline :shortcode: matches case-insensitively.
	r, tok, ok = MatchReplyRule("Please check :HOURGLASS_FLOWING_SAND:", rules)
	if !ok || r.Action != "waiting" || tok != ":hourglass_flowing_sand:" {
		t.Fatalf("inline shortcode failed: %+v tok=%q ok=%v", r, tok, ok)
	}

	// Common Unicode emoji symbols match.
	unicodeCases := []struct {
		text   string
		action string
		token  string
	}{
		{"先记下 📌", "task", "📌"},
		{"等你回复 ⏳", "waiting", "⏳"},
		{"等你回复 ⌛", "waiting", "⌛"},
		{"晚点看 ⏰", "snooze", "⏰"},
		{"处理完了 ✅", "done", "✅"},
		{"准备发布 🚀", "task", "🚀"},
	}
	for _, tc := range unicodeCases {
		gotR, gotTok, gotOK := MatchReplyRule(tc.text, rules)
		if !gotOK || gotR.Action != tc.action || gotTok != tc.token {
			t.Errorf("unicode %q -> (%s, %q, %v), want (%s, %q, true)", tc.text, gotR.Action, gotTok, gotOK, tc.action, tc.token)
		}
	}

	// Code blocks, inline code, and markdown quotes are stripped before matching.
	for _, stripped := range []string{
		"```\n我看下\n:pushpin:\n📌\n```",
		"Run `我看下` or `:pushpin:`",
		"> 麻烦确认一下这个",
	} {
		if gotR, gotTok, gotOK := MatchReplyRule(stripped, rules); gotOK {
			t.Errorf("code/quote %q should not match, got (%s, %q)", stripped, gotR.Action, gotTok)
		}
	}
}

func TestUnifiedReplyRulesOutgoingWaitingDefaultTeamAndDueAtPreservation(t *testing.T) {
	db, ss, eng := setupEngineEnv(t)
	eng.SetDefaultTeam("acme")

	settings := ss.Load()
	settings.EmojiRules = append(settings.EmojiRules, config.EmojiRule{
		Emoji:         "",
		ReplyKeywords: []string{"escalate"},
		Action:        "task",
		Priority:      "high",
		Tag:           "ops",
		SnoozeHours:   4,
	})
	if _, err := ss.Save(settings); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	dm := makeChannel("ch-dm-u", "D", testAliceID+"__"+testMeID, "Alice Lin", "")
	chEng := defaultEngChannel()

	// 1. Incoming DM gets /acme/pl/ deep link via defaultTeamName.
	dmItem, err := eng.ProcessPost(
		makePost("p-dm-10", "Can you verify the failover script?", func(p *model.Post) { p.ChannelId = "ch-dm-u"; p.CreateAt = 1000 }),
		dm, aliceSender(), nil, false,
	)
	if err != nil || dmItem == nil {
		t.Fatalf("DM incoming failed: %+v err=%v", dmItem, err)
	}
	if dmItem.WebURL != "https://chat.example.com/acme/pl/p-dm-10" || dmItem.DesktopURL != "mattermost://chat.example.com/acme/pl/p-dm-10" {
		t.Fatalf("expected /acme/pl/ DM deep links, got web=%s desktop=%s", dmItem.WebURL, dmItem.DesktopURL)
	}

	// 2. My reply matching "我看下" upgrades existing DM reply -> task (keeping counterparty SenderName & updating preview/links).
	asTask, err := eng.ProcessPost(
		makePost("p-dm-11", "我看下，半小时内确认", func(p *model.Post) { p.UserId = testMeID; p.ChannelId = "ch-dm-u"; p.CreateAt = 2000 }),
		dm, meSender(), nil, false,
	)
	if err != nil || asTask == nil || asTask.State != "task" || asTask.NeedsReply ||
		asTask.LatestPostID != "p-dm-11" || asTask.SenderName != "Alice Lin" ||
		!strings.Contains(asTask.Preview, "我看下") ||
		asTask.WebURL != "https://chat.example.com/acme/pl/p-dm-11" {
		t.Fatalf("reply keyword -> task failed: %+v err=%v", asTask, err)
	}

	// 3. Set due_at on task, then incoming follow-up must preserve due_at!
	dueTS := int64(9_999_999_999_000)
	if _, err := db.UpdateItem(asTask.UnitKey, map[string]any{"due_at": dueTS}); err != nil {
		t.Fatalf("set due_at: %v", err)
	}
	afterFollow, err := eng.ProcessPost(
		makePost("p-dm-12", "Thanks, ping me when done!", func(p *model.Post) { p.ChannelId = "ch-dm-u"; p.CreateAt = 3000 }),
		dm, aliceSender(), nil, false,
	)
	if err != nil || afterFollow == nil || afterFollow.State != "task" || !afterFollow.NeedsReply ||
		afterFollow.DueAt == nil || *afterFollow.DueAt != dueTS {
		t.Fatalf("follow-up must preserve due_at on task: %+v err=%v", afterFollow, err)
	}

	// 4. My reply matching "麻烦确认" -> waiting (with waiting_since = post.CreateAt).
	asWaiting, err := eng.ProcessPost(
		makePost("p-dm-13", "改好了，麻烦确认一下结果", func(p *model.Post) { p.UserId = testMeID; p.ChannelId = "ch-dm-u"; p.CreateAt = 4000 }),
		dm, meSender(), nil, false,
	)
	if err != nil || asWaiting == nil || asWaiting.State != "waiting" || asWaiting.NeedsReply ||
		asWaiting.WaitingSince == nil || *asWaiting.WaitingSince != 4000 || asWaiting.WaitingOverdue {
		t.Fatalf("reply keyword -> waiting failed: %+v err=%v", asWaiting, err)
	}

	// 5. My reply matching "明天再看" -> snoozed (prev_state="waiting", snooze_until > now).
	asSnoozed, err := eng.ProcessPost(
		makePost("p-dm-14", "先放一放，明天再看", func(p *model.Post) { p.UserId = testMeID; p.ChannelId = "ch-dm-u"; p.CreateAt = 5000 }),
		dm, meSender(), nil, false,
	)
	if err != nil || asSnoozed == nil || asSnoozed.State != "snoozed" || asSnoozed.PrevState != "waiting" ||
		asSnoozed.SnoozeUntil == nil || *asSnoozed.SnoozeUntil <= nowMs() {
		t.Fatalf("reply keyword -> snooze failed: %+v err=%v", asSnoozed, err)
	}

	// 6. Keyword-only rule ("escalate") sets Tag="ops" and Priority="high"; ProcessReaction skips empty-emoji rules.
	asEscalated, err := eng.ProcessPost(
		makePost("p-dm-15", "Need to escalate this right away", func(p *model.Post) { p.UserId = testMeID; p.ChannelId = "ch-dm-u"; p.CreateAt = 6000 }),
		dm, meSender(), nil, false,
	)
	if err != nil || asEscalated == nil || asEscalated.State != "task" || asEscalated.Tag != "ops" || asEscalated.Priority != "high" {
		t.Fatalf("keyword-only rule failed: %+v err=%v", asEscalated, err)
	}
	if reactRes, err := eng.ProcessReaction(&model.Reaction{UserId: testMeID, PostId: "p-dm-15", EmojiName: ""}, nil, dm, nil, false, 0); err != nil || reactRes != nil {
		t.Fatalf("empty emoji reaction should be ignored: %+v err=%v", reactRes, err)
	}

	// 7. Untracked thread reply matching "確認します" creates new task item with trigger_kind="reply_rule".
	newThreadTask, err := eng.ProcessPost(
		makePost("p-thr-2", "承知しました、確認します", func(p *model.Post) { p.UserId = testMeID; p.RootId = "p-thr-root"; p.CreateAt = 7000 }),
		chEng, meSender(), nil, false,
	)
	if err != nil || newThreadTask == nil || newThreadTask.UnitKey != "thread:p-thr-root" ||
		newThreadTask.State != "task" || newThreadTask.TriggerKind != "reply_rule" {
		t.Fatalf("untracked thread reply_rule failed: %+v err=%v", newThreadTask, err)
	}
	msgs, _ := db.ListMessages("thread:p-thr-root", 10)
	if len(msgs) != 1 || !msgs[0].IsMe {
		t.Fatalf("expected my message recorded on new reply_rule item, got %+v", msgs)
	}

	// 8. Untracked thread reply matching done (✅) does NOT pollute Done!
	if doneNew, err := eng.ProcessPost(
		makePost("p-done-untracked", "done ✅", func(p *model.Post) { p.UserId = testMeID; p.RootId = "p-never-tracked"; p.CreateAt = 7500 }),
		chEng, meSender(), nil, false,
	); err != nil || doneNew != nil {
		t.Fatalf("done rule on untracked thread should not create card: %+v err=%v", doneNew, err)
	}

	// 9. Proactive outgoing waiting root post in channel: creates waiting when TrackOutgoingWaiting=true.
	proactive, err := eng.ProcessPost(
		makePost("p-out-wait-1", "@alice 麻烦确认这个接口文档", func(p *model.Post) { p.UserId = testMeID; p.CreateAt = 8000 }),
		chEng, meSender(), nil, false,
	)
	if err != nil || proactive == nil || proactive.UnitKey != "thread:p-out-wait-1" ||
		proactive.State != "waiting" || proactive.TriggerKind != "reply_rule" ||
		proactive.WaitingSince == nil || *proactive.WaitingSince != 8000 {
		t.Fatalf("proactive outgoing waiting failed: %+v err=%v", proactive, err)
	}

	// Non-waiting root post in channel (e.g. "我看下") does NOT create an item.
	if rootTask, err := eng.ProcessPost(
		makePost("p-out-task-1", "我看下今天的部署计划", func(p *model.Post) { p.UserId = testMeID; p.CreateAt = 8100 }),
		chEng, meSender(), nil, false,
	); err != nil || rootTask != nil {
		t.Fatalf("channel root post with task keyword should not create item: %+v err=%v", rootTask, err)
	}

	// Disabling TrackOutgoingWaiting stops proactive outgoing waiting root posts.
	settings = ss.Load()
	settings.TrackOutgoingWaiting = false
	_, _ = ss.Save(settings)
	if skipped, err := eng.ProcessPost(
		makePost("p-out-wait-2", "@bob 麻烦确认下测试结果", func(p *model.Post) { p.UserId = testMeID; p.CreateAt = 8200 }),
		chEng, meSender(), nil, false,
	); err != nil || skipped != nil {
		t.Fatalf("proactive outgoing waiting should be skipped when disabled: %+v err=%v", skipped, err)
	}
}

func TestMutedChannelStrictEnforcementAndWebhookAttachments(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ss := config.NewSettingsStore(dir)
	// Configure FirstName="Elvin" so FirstName bypasses are actively exercised.
	eng := New(db, ss, testMMURL, testMeID, testMeUser, "Elvin")

	settings := ss.Load()
	settings.MutedChannels = []string{"noisy-alerts", "#Space Alerts"}
	settings.VIPUsers = []string{"boss"}
	settings.VIPChannels = []string{" #VIP Ops "}
	settings.Keywords = []string{"oncall", "紧急发布"}
	settings.IgnoreBots = true
	if _, err := ss.Save(settings); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	chMuted := makeChannel("ch-muted", "O", "noisy-alerts", "Noisy Alerts", "acme")
	chMutedDisplay := makeChannel("ch-muted-disp", "O", "space-slug", " #Space Alerts ", "acme")
	chNormal := makeChannel("ch-normal", "O", "general", "General", "acme")
	chVIPDisp := makeChannel("ch-vip-disp", "O", "vip-slug", " #VIP Ops ", "acme")

	boss := Sender{ID: "u-boss", Username: "boss", DisplayName: "Big Boss"}
	botSender := Sender{ID: "u-bot", Username: "alert-bot", DisplayName: "Alert Bot", IsBot: true}

	// Seed a tracked thread in the muted channel (my own root post).
	if it, err := eng.ProcessPost(
		makePost("p-mt-root", "Tracking deployment", func(p *model.Post) {
			p.UserId = testMeID
			p.ChannelId = chMuted.ID
			p.CreateAt = 1000
		}),
		chMuted, meSender(), nil, false,
	); err != nil || it != nil {
		t.Fatalf("my own root post should not create item: %+v err=%v", it, err)
	}

	blockedCases := []struct {
		name     string
		post     *model.Post
		ch       *store.Channel
		sender   Sender
		mentions []string
	}{
		{
			name:     "muted @all",
			post:     makePost("p-m-all", "@all weekly status", func(p *model.Post) { p.ChannelId = chMuted.ID; p.CreateAt = 2001 }),
			ch:       chMuted,
			sender:   aliceSender(),
			mentions: []string{testMeID},
		},
		{
			name:     "muted VIP @all",
			post:     makePost("p-m-vip-all", "@all urgent company update", func(p *model.Post) { p.UserId = boss.ID; p.ChannelId = chMuted.ID; p.CreateAt = 2002 }),
			ch:       chMuted,
			sender:   boss,
			mentions: []string{testMeID},
		},
		{
			name:     "muted @all + FirstName",
			post:     makePost("p-m-fname", "@all Hey Elvin please check", func(p *model.Post) { p.ChannelId = chMuted.ID; p.CreateAt = 2003 }),
			ch:       chMuted,
			sender:   aliceSender(),
			mentions: []string{testMeID},
		},
		{
			name:     "muted @all + keyword",
			post:     makePost("p-m-kw", "@all oncall handoff", func(p *model.Post) { p.ChannelId = chMuted.ID; p.CreateAt = 2004 }),
			ch:       chMuted,
			sender:   aliceSender(),
			mentions: []string{testMeID},
		},
		{
			name: "muted attachment @all with mentions:[meID]",
			post: makePost("p-m-att-map", "", func(p *model.Post) {
				p.ChannelId = chMuted.ID
				p.CreateAt = 2005
				p.Props = model.StringInterface{
					"from_webhook": "true",
					"attachments": []any{
						map[string]any{
							"pretext": "@all CI alert",
							"text":    "Pipeline failed",
						},
					},
				}
			}),
			ch:       chMuted,
			sender:   aliceSender(),
			mentions: []string{testMeID},
		},
		{
			name:     "muted server group mention",
			post:     makePost("p-m-group", "Hey @dev-team check this dashboard", func(p *model.Post) { p.ChannelId = chMuted.ID; p.CreateAt = 2006 }),
			ch:       chMuted,
			sender:   aliceSender(),
			mentions: []string{testMeID},
		},
		{
			name: "muted bot writing @me (from_bot)",
			post: makePost("p-m-bot-prop", "@elvin build failed", func(p *model.Post) {
				p.UserId = botSender.ID
				p.ChannelId = chMuted.ID
				p.CreateAt = 2007
				p.Props = model.StringInterface{"from_bot": "true"}
			}),
			ch:       chMuted,
			sender:   Sender{ID: "u-bot2", Username: "ci-bot"},
			mentions: []string{testMeID},
		},
		{
			name: "muted bot writing @me (sender.IsBot)",
			post: makePost("p-m-bot-flag", "@elvin alert fired", func(p *model.Post) {
				p.UserId = botSender.ID
				p.ChannelId = chMuted.ID
				p.CreateAt = 2008
			}),
			ch:       chMuted,
			sender:   botSender,
			mentions: []string{testMeID},
		},
		{
			name: "muted tracked thread reply without @me",
			post: makePost("p-m-thread", "Any update on the deploy?", func(p *model.Post) {
				p.ChannelId = chMuted.ID
				p.RootId = "p-mt-root"
				p.CreateAt = 2009
			}),
			ch:       chMuted,
			sender:   aliceSender(),
			mentions: nil,
		},
		{
			name:     "muted DisplayName with leading # and spaces",
			post:     makePost("p-m-disp", "@all space alerts digest", func(p *model.Post) { p.ChannelId = chMutedDisplay.ID; p.CreateAt = 2010 }),
			ch:       chMutedDisplay,
			sender:   aliceSender(),
			mentions: []string{testMeID},
		},
		{
			name:     "muted @me inside fenced code block",
			post:     makePost("p-m-code", "```text\n@elvin please check\n```", func(p *model.Post) { p.ChannelId = chMuted.ID; p.CreateAt = 2011 }),
			ch:       chMuted,
			sender:   aliceSender(),
			mentions: []string{testMeID},
		},
	}

	for _, tc := range blockedCases {
		it, err := eng.ProcessPost(tc.post, tc.ch, tc.sender, tc.mentions, false)
		if err != nil || it != nil {
			t.Fatalf("%s: expected blocked (nil), got item=%+v err=%v", tc.name, it, err)
		}
	}

	// Muted channel allows real human explicitly writing @me outside code/quotes.
	allowed, err := eng.ProcessPost(
		makePost("p-m-allow", "@elvin can you approve this release?", func(p *model.Post) {
			p.ChannelId = chMuted.ID
			p.CreateAt = 3000
		}),
		chMuted, aliceSender(), []string{testMeID}, false,
	)
	if err != nil || allowed == nil || allowed.State != "reply" || allowed.TriggerKind != "mention" || !allowed.NeedsReply {
		t.Fatalf("muted channel explicit human @me should be allowed: item=%+v err=%v", allowed, err)
	}

	// Normalized VIP channel DisplayName with leading # and spaces still matches VIPChannels.
	vipItem, err := eng.ProcessPost(
		makePost("p-vip-disp", "@here latency spike", func(p *model.Post) {
			p.ChannelId = chVIPDisp.ID
			p.CreateAt = 3100
		}),
		chVIPDisp, aliceSender(), []string{testMeID}, false,
	)
	if err != nil || vipItem == nil || vipItem.State != "reply" || vipItem.Priority != "high" {
		t.Fatalf("normalized VIP channel DisplayName should match: item=%+v err=%v", vipItem, err)
	}

	// Non-muted channel: Bot cannot bypass IgnoreBots=true via FirstName or keywords.
	for _, tc := range []struct {
		id  string
		msg string
	}{
		{"p-bot-fname", "Hey Elvin build finished"},
		{"p-bot-kw", "oncall rotation reminder"},
	} {
		it, err := eng.ProcessPost(
			makePost(tc.id, tc.msg, func(p *model.Post) {
				p.UserId = botSender.ID
				p.ChannelId = chNormal.ID
				p.CreateAt = 3200
			}),
			chNormal, botSender, []string{testMeID}, false,
		)
		if err != nil || it != nil {
			t.Fatalf("bot %s should be blocked when IgnoreBots=true, got %+v err=%v", tc.id, it, err)
		}
	}

	// Non-muted channel: Webhook attachment @all (empty Message, mentions:[meID])
	// is NOT falsely treated as isDirectMention: blocked when IgnoreBots=true.
	webhookAttachmentCases := []struct {
		id    string
		props model.StringInterface
	}{
		{
			id: "p-wh-any",
			props: model.StringInterface{
				"from_webhook": "true",
				"attachments": []any{
					map[string]any{
						"fallback": "deploy",
						"fields": []any{
							map[string]any{"title": "Notify", "value": "@all deployment complete"},
						},
					},
				},
			},
		},
		{
			id: "p-wh-struct",
			props: model.StringInterface{
				"from_webhook": "true",
				"attachments": []*model.MessageAttachment{
					{
						Title:  "Alert",
						Text:   "@channel disk usage 95%",
						Fields: []*model.MessageAttachmentField{{Title: "Host", Value: "db-1"}},
					},
				},
			},
		},
		{
			id: "p-wh-mapslice",
			props: model.StringInterface{
				"from_webhook": "true",
				"attachments": []map[string]any{
					{"fallback": "@here scheduled maintenance"},
				},
			},
		},
	}

	for i, tc := range webhookAttachmentCases {
		p := makePost(tc.id+"-blocked", "", func(p *model.Post) {
			p.ChannelId = chNormal.ID
			p.CreateAt = int64(4000 + i)
			p.Props = tc.props
		})
		if it, err := eng.ProcessPost(p, chNormal, aliceSender(), []string{testMeID}, false); err != nil || it != nil {
			t.Fatalf("webhook attachment %s should be blocked when IgnoreBots=true, got %+v err=%v", tc.id, it, err)
		}
	}

	// With IgnoreBots=false:
	// - Non-muted webhook attachment @all lands in fyi (broadcast), NOT reply (direct mention).
	// - Muted channel STILL blocks bots even when writing @elvin!
	settings = ss.Load()
	settings.IgnoreBots = false
	if _, err := ss.Save(settings); err != nil {
		t.Fatalf("save settings IgnoreBots=false: %v", err)
	}

	for i, tc := range webhookAttachmentCases {
		p := makePost(tc.id+"-fyi", "", func(p *model.Post) {
			p.ChannelId = chNormal.ID
			p.CreateAt = int64(5000 + i)
			p.Props = tc.props
		})
		it, err := eng.ProcessPost(p, chNormal, aliceSender(), []string{testMeID}, false)
		if err != nil || it == nil || it.State != "fyi" || it.TriggerKind != "broadcast" || it.NeedsReply {
			t.Fatalf("webhook attachment %s with IgnoreBots=false should land in fyi/broadcast, got %+v err=%v", tc.id, it, err)
		}
	}

	if it, err := eng.ProcessPost(
		makePost("p-m-bot-ignore-off", "@elvin still muted", func(p *model.Post) {
			p.UserId = botSender.ID
			p.ChannelId = chMuted.ID
			p.CreateAt = 6000
		}),
		chMuted, botSender, []string{testMeID}, false,
	); err != nil || it != nil {
		t.Fatalf("muted channel must still block bot @me even when IgnoreBots=false, got %+v err=%v", it, err)
	}
}

func TestFilesAndReactionsExtractionAndAttachmentOnlyPreview(t *testing.T) {
	db, _, eng := setupEngineEnv(t)

	// 1. FilesFromModel skips nil/deleted/empty ID and normalizes extensions.
	files := FilesFromModel([]*model.FileInfo{
		nil,
		{Id: "", Name: "empty.txt"},
		{Id: "f-del", Name: "gone.png", DeleteAt: 100},
		{Id: "f-1", Name: "latency.png", Extension: ".PNG", MimeType: "image/png", Size: 4096, Width: 640, Height: 360, HasPreviewImage: true},
	})
	if len(files) != 1 || files[0].ID != "f-1" || files[0].Extension != "png" || !files[0].HasPreview {
		t.Fatalf("unexpected FilesFromModel: %+v", files)
	}

	// 2. ReactionsFromModel aggregates per normalized emoji, dedupes user, deterministic order, sets Me.
	rx := ReactionsFromModel([]*model.Reaction{
		nil,
		{UserId: "u-alice", EmojiName: "eyes"},
		{UserId: "u-bob", EmojiName: ":+1:"},
		{UserId: testMeID, EmojiName: ":EYES:"},
		{UserId: testMeID, EmojiName: "eyes"}, // duplicate same user+emoji ignored
		{UserId: "u-del", EmojiName: "rocket", DeleteAt: 500},
	}, testMeID)
	if len(rx) != 2 ||
		rx[0].EmojiName != "eyes" || rx[0].Count != 2 || !rx[0].Me ||
		rx[1].EmojiName != "+1" || rx[1].Count != 1 || rx[1].Me {
		t.Fatalf("unexpected ReactionsFromModel: %+v", rx)
	}

	// 3. Attachment-only DM with metadata files -> preview uses filename and persists Files + Reactions.
	dmCh := &store.Channel{ID: "ch-dm-att", Type: "D", Name: "u-alice__" + testMeID, DisplayName: "alice"}
	p1 := makePost("p-att-1", "   ", func(p *model.Post) {
		p.ChannelId = dmCh.ID
		p.CreateAt = 1000
		p.FileIds = model.StringArray{"f-1"}
		p.Metadata = &model.PostMetadata{
			Files: []*model.FileInfo{
				{Id: "f-1", Name: "latency.png", Extension: "png", MimeType: "image/png", Size: 4096, HasPreviewImage: true},
			},
			Reactions: []*model.Reaction{
				{UserId: testMeID, EmojiName: "+1"},
			},
		}
	})
	it1, err := eng.ProcessPost(p1, dmCh, aliceSender(), nil, false)
	if err != nil || it1 == nil || it1.Preview != "[📎 latency.png]" {
		t.Fatalf("single attachment DM preview = (%+v, %v)", it1, err)
	}
	stored1, err := db.GetMessage("p-att-1")
	if err != nil || stored1 == nil || len(stored1.Files) != 1 || stored1.Files[0].ID != "f-1" || len(stored1.Reactions) != 1 || !stored1.Reactions[0].Me {
		t.Fatalf("stored message missing files/reactions: %+v err=%v", stored1, err)
	}

	// 4. Multi-file attachment-only DM without metadata -> preview falls back to count.
	p2 := makePost("p-att-2", "", func(p *model.Post) {
		p.ChannelId = dmCh.ID
		p.CreateAt = 2000
		p.FileIds = model.StringArray{"f-a", "f-b"}
	})
	it2, err := eng.ProcessPost(p2, dmCh, aliceSender(), nil, false)
	if err != nil || it2 == nil || it2.Preview != "[📎 2 files]" {
		t.Fatalf("multi attachment DM preview = (%+v, %v)", it2, err)
	}
}
