package engine

import (
	"strings"
	"testing"

	"github.com/mattermost/mattermost/server/public/model"

	"mattermost-helper/internal/store"
)

func TestWebhookSlackAttachmentAndCustomTypeCapturedWhenIgnoreBotsOff(t *testing.T) {
	db, ss, eng := setupEngineEnv(t)

	s := ss.Load()
	s.IgnoreBots = false
	s.VIPChannels = []string{"prod-alerts"}
	s.MutedChannels = []string{"muted-alerts"}
	s.Keywords = []string{"P1-INCIDENT"}
	if _, err := ss.Save(s); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	chAlerts := &store.Channel{ID: "ch-alerts", TeamID: "t-1", TeamName: "acme", Type: "O", Name: "ops-alerts", DisplayName: "Ops Alerts"}
	chVIP := &store.Channel{ID: "ch-vip", TeamID: "t-1", TeamName: "acme", Type: "O", Name: "prod-alerts", DisplayName: "Prod Alerts"}
	chMuted := &store.Channel{ID: "ch-muted", TeamID: "t-1", TeamName: "acme", Type: "O", Name: "muted-alerts", DisplayName: "Muted Alerts"}

	// 1. Mattermost sets post.Type = "slack_attachment" for incoming webhooks with attachments.
	slackAttPost := makePost("p-wh-slack-att", "", func(p *model.Post) {
		p.Type = model.PostTypeMessageAttachment // "slack_attachment"
		p.ChannelId = chAlerts.ID
		p.CreateAt = 1000
		p.Props = model.StringInterface{
			"from_webhook":      "true",
			"override_username": "Alertmanager",
			"attachments": []any{
				map[string]any{
					"pretext":  "@all [FIRING:1] HighErrorRate",
					"title":    "api-gateway 5xx > 5%",
					"text":     "Cluster prod-ap-northeast-1",
					"fallback": "@all [FIRING:1] HighErrorRate - api-gateway 5xx > 5%",
					"fields": []any{
						map[string]any{"title": "Severity", "value": "critical"},
					},
				},
			},
		}
	})
	item, err := eng.ProcessPost(slackAttPost, chAlerts, aliceSender(), []string{testMeID}, false)
	if err != nil {
		t.Fatalf("ProcessPost slack_attachment: %v", err)
	}
	if item == nil {
		t.Fatal("expected slack_attachment webhook @all post to be captured when IgnoreBots=false, got nil")
	}
	if item.State != "fyi" || item.TriggerKind != "broadcast" {
		t.Fatalf("expected fyi/broadcast for normal alert channel, got state=%q trigger=%q", item.State, item.TriggerKind)
	}
	if item.SenderName != "Alertmanager" {
		t.Errorf("expected override_username 'Alertmanager', got %q", item.SenderName)
	}
	if !strings.Contains(item.Preview, "HighErrorRate") || !strings.Contains(item.Preview, "api-gateway") {
		t.Errorf("expected non-empty preview with attachment content, got %q", item.Preview)
	}
	storedMsg, err := db.GetMessage("p-wh-slack-att")
	if err != nil || storedMsg == nil {
		t.Fatalf("expected stored message, got %+v err=%v", storedMsg, err)
	}
	if !strings.Contains(storedMsg.Text, "HighErrorRate") || !strings.Contains(storedMsg.Text, "Severity: critical") {
		t.Errorf("expected stored drawer message to include attachment text & field title, got %q", storedMsg.Text)
	}

	// 2. Same slack_attachment webhook in VIP channel -> lands in Reply (high priority).
	vipPost := makePost("p-wh-vip-att", "", func(p *model.Post) {
		p.Type = model.PostTypeMessageAttachment
		p.ChannelId = chVIP.ID
		p.CreateAt = 2000
		p.Props = model.StringInterface{
			"from_webhook":      "true",
			"override_username": "Grafana",
			"attachments": []any{
				map[string]any{"text": "<!channel> DB connection pool exhausted"},
			},
		}
	})
	vipItem, err := eng.ProcessPost(vipPost, chVIP, aliceSender(), []string{testMeID}, false)
	if err != nil || vipItem == nil {
		t.Fatalf("expected VIP channel <!channel> webhook captured, got item=%+v err=%v", vipItem, err)
	}
	if vipItem.State != "reply" || vipItem.Priority != "high" || !vipItem.NeedsReply {
		t.Fatalf("expected reply/high for VIP channel webhook broadcast, got %+v", vipItem)
	}

	// 3. Plugin custom_* post type with @all -> captured (system_* still ignored).
	customPost := makePost("p-wh-custom", "@all Deployment failed on staging", func(p *model.Post) {
		p.Type = "custom_alert_plugin"
		p.ChannelId = chAlerts.ID
		p.CreateAt = 3000
		p.Props = model.StringInterface{"from_webhook": "true"}
	})
	customItem, err := eng.ProcessPost(customPost, chAlerts, aliceSender(), []string{testMeID}, false)
	if err != nil || customItem == nil || customItem.State != "fyi" {
		t.Fatalf("expected custom_* webhook post captured in fyi, got item=%+v err=%v", customItem, err)
	}

	for _, sysType := range []string{"system_join_channel", "system_generic", "system_ephemeral", "system_header_change"} {
		sysPost := makePost("p-sys-"+sysType, "@all @elvin system notice", func(p *model.Post) {
			p.Type = sysType
			p.ChannelId = chAlerts.ID
			p.CreateAt = 3100
		})
		if got, err := eng.ProcessPost(sysPost, chAlerts, aliceSender(), []string{testMeID}, false); err != nil || got != nil {
			t.Fatalf("system post %s must remain ignored, got %+v err=%v", sysType, got, err)
		}
	}

	// 4. Webhook using Markdown blockquote "> @all ..." is captured, while human "> @all" stays ignored.
	whQuotePost := makePost("p-wh-quote", "> @all Redis failover completed", func(p *model.Post) {
		p.ChannelId = chAlerts.ID
		p.CreateAt = 4000
		p.Props = model.StringInterface{"from_webhook": "true"}
	})
	if got, err := eng.ProcessPost(whQuotePost, chAlerts, aliceSender(), []string{testMeID}, false); err != nil || got == nil || got.State != "fyi" {
		t.Fatalf("expected webhook blockquote @all captured in fyi, got %+v err=%v", got, err)
	}
	humanQuotePost := makePost("p-human-quote", "> @all quoted earlier announcement", func(p *model.Post) {
		p.ChannelId = chAlerts.ID
		p.CreateAt = 4100
	})
	if got, err := eng.ProcessPost(humanQuotePost, chAlerts, aliceSender(), []string{testMeID}, false); err != nil || got != nil {
		t.Fatalf("human quoted @all must still be ignored, got %+v err=%v", got, err)
	}

	// 5. Webhook attachment containing keyword or @username triggers direct mention.
	kwAttPost := makePost("p-wh-kw-att", "", func(p *model.Post) {
		p.Type = model.PostTypeMessageAttachment
		p.ChannelId = chAlerts.ID
		p.CreateAt = 5000
		p.Props = model.StringInterface{
			"from_webhook": "true",
			"attachments": []any{
				map[string]any{"title": "P1-INCIDENT detected on billing"},
			},
		}
	})
	if got, err := eng.ProcessPost(kwAttPost, chAlerts, aliceSender(), nil, false); err != nil || got == nil || got.State != "reply" || got.TriggerKind != "mention" {
		t.Fatalf("expected keyword inside webhook attachment to trigger reply/mention, got %+v err=%v", got, err)
	}

	// 6. Self-owned incoming webhook (post.UserId == meUserID with from_webhook=true) is treated as incoming, not self-reply.
	selfOwnedWH := makePost("p-wh-self-owner", "@all nightly backup failed", func(p *model.Post) {
		p.UserId = testMeID
		p.Type = model.PostTypeMessageAttachment
		p.ChannelId = chAlerts.ID
		p.CreateAt = 6000
		p.Props = model.StringInterface{
			"from_webhook":      "true",
			"override_username": "BackupBot",
		}
	})
	if got, err := eng.ProcessPost(selfOwnedWH, chAlerts, Sender{ID: testMeID, Username: "elvin"}, []string{testMeID}, false); err != nil || got == nil || got.State != "fyi" {
		t.Fatalf("expected self-owned incoming webhook @all captured in fyi, got %+v err=%v", got, err)
	}

	// 7. Generic Mattermost override_username="webhook" prefers webhook_display_name.
	genericWH := makePost("p-wh-generic-name", "@all generic hook alert", func(p *model.Post) {
		p.Type = model.PostTypeMessageAttachment
		p.ChannelId = chAlerts.ID
		p.CreateAt = 6500
		p.Props = model.StringInterface{
			"from_webhook":         "true",
			"override_username":    "webhook",
			"webhook_display_name": "Ops Alert Hook",
		}
	})
	if got, err := eng.ProcessPost(genericWH, chAlerts, aliceSender(), []string{testMeID}, false); err != nil || got == nil || got.SenderName != "Ops Alert Hook" {
		t.Fatalf("expected webhook_display_name 'Ops Alert Hook' over generic 'webhook', got %+v err=%v", got, err)
	}

	// 8. Muted channel STILL strictly blocks slack_attachment webhook @all and @elvin.
	mutedWH := makePost("p-wh-muted-att", "", func(p *model.Post) {
		p.Type = model.PostTypeMessageAttachment
		p.ChannelId = chMuted.ID
		p.CreateAt = 7000
		p.Props = model.StringInterface{
			"from_webhook": "true",
			"attachments": []any{
				map[string]any{"text": "@all @elvin noisy muted alert"},
			},
		}
	})
	if got, err := eng.ProcessPost(mutedWH, chMuted, aliceSender(), []string{testMeID}, false); err != nil || got != nil {
		t.Fatalf("muted channel must still block slack_attachment webhook, got %+v err=%v", got, err)
	}
}

func TestWebhookReviewRegressions(t *testing.T) {
	db, ss, eng := setupEngineEnv(t)

	s := ss.Load()
	s.IgnoreBots = false
	s.VIPUsers = []string{"boss", "PagerDutyVIP"}
	s.MutedUsers = []string{"muted-admin"}
	if _, err := ss.Save(s); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	chNormal := &store.Channel{ID: "ch-ci", TeamID: "t-1", TeamName: "acme", Type: "O", Name: "ci-builds", DisplayName: "CI Builds"}
	boss := Sender{ID: "u-boss", Username: "boss", DisplayName: "Boss"}

	// 1. Webhook created by a VIP human ("boss") must NOT inherit boss's VIP status (stays fyi/normal).
	bossCreatedWH := makePost("p-wh-boss-creator", "@all build #42 passed", func(p *model.Post) {
		p.UserId = boss.ID
		p.ChannelId = chNormal.ID
		p.CreateAt = 1000
		p.Props = model.StringInterface{
			"from_webhook":      "true",
			"override_username": "CI-Bot",
		}
	})
	it, err := eng.ProcessPost(bossCreatedWH, chNormal, boss, []string{testMeID}, false)
	if err != nil || it == nil || it.State != "fyi" || it.Priority != "normal" {
		t.Fatalf("webhook created by VIP user must NOT inherit VIP status: got %+v err=%v", it, err)
	}

	// 2. Webhook whose own override_username matches vip_users ("PagerDutyVIP") DOES escalate to reply/high.
	vipNamedWH := makePost("p-wh-vip-name", "@all DB down", func(p *model.Post) {
		p.ChannelId = chNormal.ID
		p.CreateAt = 1100
		p.Props = model.StringInterface{
			"from_webhook":      "true",
			"override_username": "PagerDutyVIP",
		}
	})
	it, err = eng.ProcessPost(vipNamedWH, chNormal, aliceSender(), []string{testMeID}, false)
	if err != nil || it == nil || it.State != "reply" || it.Priority != "high" {
		t.Fatalf("webhook matching override_username in vip_users should escalate: got %+v err=%v", it, err)
	}

	// 3. Non-system_* Mattermost special post types (add_bot_teams_channels, burn_on_read) are ignored.
	for _, pt := range []string{model.PostTypeAddBotTeamsChannels, model.PostTypeBurnOnRead} {
		p := makePost("p-ign-"+pt, "@elvin @all secret", func(p *model.Post) {
			p.Type = pt
			p.ChannelId = chNormal.ID
			p.CreateAt = 1200
		})
		if got, err := eng.ProcessPost(p, chNormal, aliceSender(), []string{testMeID}, false); err != nil || got != nil {
			t.Fatalf("post type %q must be ignored, got %+v err=%v", pt, got, err)
		}
	}

	// 4. Plugin custom_* post under my user_id must NOT auto-close an open reply item or trigger MatchReplyRule.
	openPost := makePost("p-open-root", "@elvin please check", func(p *model.Post) {
		p.ChannelId = chNormal.ID
		p.CreateAt = 1300
	})
	openItem, err := eng.ProcessPost(openPost, chNormal, aliceSender(), []string{testMeID}, false)
	if err != nil || openItem == nil || openItem.State != "reply" {
		t.Fatalf("setup open item failed: %+v err=%v", openItem, err)
	}
	myPluginPost := makePost("p-my-plugin", "確認します plugin card", func(p *model.Post) {
		p.UserId = testMeID
		p.Type = "custom_jira_card"
		p.ChannelId = chNormal.ID
		p.RootId = openPost.Id
		p.CreateAt = 1400
	})
	if got, err := eng.ProcessPost(myPluginPost, chNormal, Sender{ID: testMeID, Username: "elvin"}, nil, false); err != nil || got != nil {
		t.Fatalf("my custom_* plugin post must not alter open item, got %+v err=%v", got, err)
	}
	afterPlugin, _ := db.GetItem(openItem.UnitKey)
	if afterPlugin == nil || afterPlugin.State != "reply" {
		t.Fatalf("open item must remain in reply after custom_* plugin post, got %+v", afterPlugin)
	}

	// 5. MatchReplyRule and isPoliteClosing must inspect rawMessage only, NOT link-unfurl/plugin attachments.
	myPlainReplyWithCard := makePost("p-my-reply-card", "Done, fixed in prod.", func(p *model.Post) {
		p.UserId = testMeID
		p.ChannelId = chNormal.ID
		p.RootId = openPost.Id
		p.CreateAt = 1500
		p.Props = model.StringInterface{
			"attachments": []model.StringInterface{
				{"title": "Jira-123", "text": "確認します / お願いします"},
			},
		}
	})
	resolved, err := eng.ProcessPost(myPlainReplyWithCard, chNormal, Sender{ID: testMeID, Username: "elvin"}, nil, false)
	if err != nil || resolved == nil || resolved.State != "done" {
		t.Fatalf("attachment text on my reply must NOT trigger MatchReplyRule (want auto-resolved done), got %+v err=%v", resolved, err)
	}
	politeWithCard := makePost("p-polite-card", "了解", func(p *model.Post) {
		p.ChannelId = chNormal.ID
		p.RootId = openPost.Id
		p.CreateAt = 1600
		p.Props = model.StringInterface{
			"attachments": []model.StringInterface{
				{"title": "Status", "fields": []model.StringInterface{{"title": "Code", "value": 200}}},
			},
		}
	})
	if reopened, err := eng.ProcessPost(politeWithCard, chNormal, aliceSender(), nil, false); err != nil || reopened != nil {
		t.Fatalf("polite closing with attachment must NOT reopen done item, got %+v err=%v", reopened, err)
	}

	// 6. Self-delimited <!channel> works even adjacent to ASCII text on webhooks,
	//    while plain human posts mentioning <!channel> do NOT trigger broadcast FYI.
	adjSlackWH := makePost("p-wh-adj-slack", "Alert:<!channel>db-down", func(p *model.Post) {
		p.ChannelId = chNormal.ID
		p.CreateAt = 1700
		p.Props = model.StringInterface{"from_webhook": "true"}
	})
	if got, err := eng.ProcessPost(adjSlackWH, chNormal, aliceSender(), nil, false); err != nil || got == nil || got.State != "fyi" {
		t.Fatalf("adjacent <!channel> on webhook should match fyi, got %+v err=%v", got, err)
	}
	humanSlackSyntax := makePost("p-human-slack", "Use <!channel> in Slack webhooks instead of tagging everyone", func(p *model.Post) {
		p.ChannelId = chNormal.ID
		p.CreateAt = 1800
	})
	if got, err := eng.ProcessPost(humanSlackSyntax, chNormal, aliceSender(), nil, false); err != nil || got != nil {
		t.Fatalf("human discussing <!channel> must NOT trigger broadcast FYI, got %+v err=%v", got, err)
	}

	// 7. Quoted "> @elvin" inside a webhook attachment must NOT bypass ignore_bots=true.
	s = ss.Load()
	s.IgnoreBots = true
	if _, err := ss.Save(s); err != nil {
		t.Fatalf("save ignore_bots=true: %v", err)
	}
	quotedMentionWH := makePost("p-wh-quoted-me", "", func(p *model.Post) {
		p.Type = model.PostTypeMessageAttachment
		p.ChannelId = chNormal.ID
		p.CreateAt = 1900
		p.Props = model.StringInterface{
			"from_webhook": "true",
			"attachments": []any{
				map[string]any{"text": "> @elvin quoted PR comment\nBuild succeeded"},
			},
		}
	})
	if got, err := eng.ProcessPost(quotedMentionWH, chNormal, aliceSender(), []string{testMeID}, false); err != nil || got != nil {
		t.Fatalf("quoted > @elvin inside webhook attachment must NOT bypass ignore_bots=true, got %+v err=%v", got, err)
	}

	// 8. Numeric/boolean attachment field values (including int32/uint32/float32) & []model.StringInterface are preserved.
	scalarPost := makePost("p-wh-scalars", "", func(p *model.Post) {
		p.Props = model.StringInterface{
			"from_webhook": "true",
			"attachments": []model.StringInterface{
				{
					"title": "HTTP Check",
					"fields": []model.StringInterface{
						{"title": "HTTP Status", "value": int32(502)},
						{"title": "LatencyMs", "value": float32(12.5)},
						{"title": "Retryable", "value": true},
					},
				},
			},
		}
	})
	eff := EffectivePostText(scalarPost)
	if !strings.Contains(eff, "HTTP Status: 502") || !strings.Contains(eff, "LatencyMs: 12.5") || !strings.Contains(eff, "Retryable: true") {
		t.Fatalf("expected scalar attachment field values preserved, got %q", eff)
	}

	// 9. VIP webhook ("PagerDutyVIP") and VIP bot ("alertbot") bypass IgnoreBots=true (just like vip_channels).
	s = ss.Load()
	s.IgnoreBots = true
	s.VIPUsers = []string{"PagerDutyVIP", "alertbot"}
	s.MutedUsers = []string{"muted-admin", "NoisyDMHook"}
	if _, err := ss.Save(s); err != nil {
		t.Fatalf("save VIP bot/webhook settings: %v", err)
	}
	vipWHUnderIgnore := makePost("p-wh-vip-ignore-on", "@all prod outage", func(p *model.Post) {
		p.ChannelId = chNormal.ID
		p.CreateAt = 2000
		p.Props = model.StringInterface{"from_webhook": "true", "override_username": "PagerDutyVIP"}
	})
	if got, err := eng.ProcessPost(vipWHUnderIgnore, chNormal, aliceSender(), []string{testMeID}, false); err != nil || got == nil || got.State != "reply" || got.Priority != "high" {
		t.Fatalf("VIP webhook in vip_users must pass even when IgnoreBots=true, got %+v err=%v", got, err)
	}
	vipBotUnderIgnore := makePost("p-bot-vip-ignore-on", "@all disk full", func(p *model.Post) {
		p.UserId = "u-alertbot"
		p.ChannelId = chNormal.ID
		p.CreateAt = 2100
	})
	if got, err := eng.ProcessPost(vipBotUnderIgnore, chNormal, Sender{ID: "u-alertbot", Username: "alertbot", IsBot: true}, []string{testMeID}, false); err != nil || got == nil || got.State != "reply" || got.Priority != "high" {
		t.Fatalf("VIP bot in vip_users must pass even when IgnoreBots=true, got %+v err=%v", got, err)
	}

	// 10. Webhook 1:1 DM matches muted_users by override_username, NOT human creator.
	s = ss.Load()
	s.IgnoreBots = false
	if _, err := ss.Save(s); err != nil {
		t.Fatalf("save ignore_bots=false: %v", err)
	}
	dmCh := &store.Channel{ID: "dm-wh", TeamID: "t-1", TeamName: "acme", Type: "D", Name: "u-me__u-muted-admin"}
	mutedAdmin := Sender{ID: "u-muted-admin", Username: "muted-admin"}
	mutedWHdm := makePost("p-wh-dm-muted", "spam digest", func(p *model.Post) {
		p.UserId = aliceSender().ID
		p.ChannelId = dmCh.ID
		p.CreateAt = 2200
		p.Props = model.StringInterface{"from_webhook": "true", "override_username": "NoisyDMHook"}
	})
	if got, err := eng.ProcessPost(mutedWHdm, dmCh, aliceSender(), nil, false); err != nil || got != nil {
		t.Fatalf("webhook DM matching muted_users by override_username must be blocked, got %+v err=%v", got, err)
	}
	allowedWHdm := makePost("p-wh-dm-allowed", "real alert", func(p *model.Post) {
		p.UserId = mutedAdmin.ID
		p.ChannelId = dmCh.ID
		p.CreateAt = 2300
		p.Props = model.StringInterface{"from_webhook": "true", "override_username": "ImportantHook"}
	})
	if got, err := eng.ProcessPost(allowedWHdm, dmCh, mutedAdmin, nil, false); err != nil || got == nil || got.State != "reply" {
		t.Fatalf("webhook DM created by muted human with non-muted override_username should be allowed, got %+v err=%v", got, err)
	}

	// 11. /me self-reply (post.Type == "me") in Branch A still auto-resolves an open reply item.
	openForMe := makePost("p-open-me", "@elvin check this", func(p *model.Post) {
		p.ChannelId = chNormal.ID
		p.CreateAt = 2400
	})
	itMe, err := eng.ProcessPost(openForMe, chNormal, aliceSender(), []string{testMeID}, false)
	if err != nil || itMe == nil || itMe.State != "reply" {
		t.Fatalf("setup openForMe failed: %+v err=%v", itMe, err)
	}
	slashMeReply := makePost("p-slash-me", "is on it", func(p *model.Post) {
		p.UserId = testMeID
		p.Type = model.PostTypeMe
		p.ChannelId = chNormal.ID
		p.RootId = openForMe.Id
		p.CreateAt = 2500
	})
	resolvedMe, err := eng.ProcessPost(slashMeReply, chNormal, Sender{ID: testMeID, Username: "elvin"}, nil, false)
	if err != nil || resolvedMe == nil || resolvedMe.State != "done" {
		t.Fatalf("/me self-reply should auto-resolve open reply item to done, got %+v err=%v", resolvedMe, err)
	}

	// 12. Brief confirmation ("ok" / "好的" / "👍") wakes a `waiting` item instead of being swallowed by polite closings.
	waitRoot := makePost("p-wait-root", "Can we deploy v2 tonight? 麻烦确认", func(p *model.Post) {
		p.UserId = testMeID
		p.ChannelId = chNormal.ID
		p.CreateAt = 2600
	})
	waitItem, err := eng.ProcessPost(waitRoot, chNormal, Sender{ID: testMeID, Username: "elvin"}, nil, false)
	if err != nil || waitItem == nil || waitItem.State != "waiting" {
		t.Fatalf("setup waiting item failed: %+v err=%v", waitItem, err)
	}
	okReply := makePost("p-wait-ok", "ok", func(p *model.Post) {
		p.UserId = aliceSender().ID
		p.ChannelId = chNormal.ID
		p.RootId = waitRoot.Id
		p.CreateAt = 2700
	})
	wokenWait, err := eng.ProcessPost(okReply, chNormal, aliceSender(), nil, false)
	if err != nil || wokenWait == nil || wokenWait.State != "reply" {
		t.Fatalf("brief confirmation 'ok' must wake a waiting item to reply, got %+v err=%v", wokenWait, err)
	}

	// 13. Replying to a snoozed item without matching a reply rule auto-resolves it instead of letting it wake later.
	snzRoot := makePost("p-snz-root", "@elvin check metrics", func(p *model.Post) {
		p.ChannelId = chNormal.ID
		p.CreateAt = 2800
	})
	snzItem, err := eng.ProcessPost(snzRoot, chNormal, aliceSender(), []string{testMeID}, false)
	if err != nil || snzItem == nil {
		t.Fatalf("setup snzItem failed: %v", err)
	}
	until := int64(99_000)
	if _, err := db.UpdateItem(snzItem.UnitKey, map[string]any{"state": "snoozed", "prev_state": "reply", "snooze_until": until}); err != nil {
		t.Fatalf("snooze update: %v", err)
	}
	snzReply := makePost("p-snz-reply", "Metrics look healthy, all set.", func(p *model.Post) {
		p.UserId = testMeID
		p.ChannelId = chNormal.ID
		p.RootId = snzRoot.Id
		p.CreateAt = 2900
	})
	snzResolved, err := eng.ProcessPost(snzReply, chNormal, Sender{ID: testMeID, Username: "elvin"}, nil, false)
	if err != nil || snzResolved == nil || snzResolved.State != "done" || snzResolved.SnoozeUntil != nil {
		t.Fatalf("replying to snoozed reply item should resolve to done with nil snooze_until, got %+v err=%v", snzResolved, err)
	}

	// 14. Waking a snoozed waiting item (whose waiting_since was cleared on snooze) sets waiting_since so overdue tracking resumes.
	snzWaitKey := "thread:p-snz-wait"
	snzUntil := int64(5000)
	if _, err := db.UpsertItem(store.Item{
		UnitKey:     snzWaitKey,
		State:       "snoozed",
		PrevState:   "waiting",
		TriggerKind: "reply_rule",
		SnoozeUntil: &snzUntil,
	}); err != nil {
		t.Fatalf("seed snoozed waiting item: %v", err)
	}
	if _, err := eng.RunMaintenanceTick(6000); err != nil {
		t.Fatalf("RunMaintenanceTick wake: %v", err)
	}
	woken, err := db.GetItem(snzWaitKey)
	if err != nil || woken == nil || woken.State != "waiting" || woken.WaitingSince == nil || *woken.WaitingSince != 6000 {
		t.Fatalf("woken snoozed waiting item must restore waiting_since=6000, got %+v err=%v", woken, err)
	}
}
