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
