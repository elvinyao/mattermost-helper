//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mattermost/mattermost/server/public/model"

	"mattermost-helper/internal/config"
	"mattermost-helper/internal/store"
	syncmgr "mattermost-helper/internal/sync"
	"mattermost-helper/internal/web"
)

func postIncomingWebhook(t *testing.T, mmURL, hookID string, payload map[string]any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal webhook payload: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(mmURL, "/")+"/hooks/"+hookID, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("new webhook request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("POST /hooks/%s: %v", hookID, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /hooks/%s status=%d body=%s", hookID, resp.StatusCode, string(body))
	}
}

func waitForChannelPostMatching(
	t *testing.T,
	ctx context.Context,
	client *model.Client4,
	channelID string,
	afterCreateAt int64,
	desc string,
	match func(*model.Post) bool,
) *model.Post {
	t.Helper()
	var found *model.Post
	waitUntil(t, 15*time.Second, "Mattermost post ("+desc+")", func() (bool, string) {
		pl, _, err := client.GetPostsForChannel(ctx, channelID, 0, 20, "", false, false)
		if err != nil {
			return false, err.Error()
		}
		for _, id := range pl.Order {
			p := pl.Posts[id]
			if p == nil || p.CreateAt <= afterCreateAt {
				continue
			}
			if match(p) {
				found = p
				return true, ""
			}
		}
		return false, fmt.Sprintf("no matching post yet after %d (checked %d posts)", afterCreateAt, len(pl.Order))
	})
	return found
}

func postContainsToken(p *model.Post, token string) bool {
	if p == nil {
		return false
	}
	if strings.Contains(p.Message, token) {
		return true
	}
	if p.Props != nil {
		b, _ := json.Marshal(p.Props)
		if strings.Contains(string(b), token) {
			return true
		}
	}
	return false
}

type notifyCollector struct {
	mu     sync.Mutex
	events []syncmgr.NotificationEvent
}

func (c *notifyCollector) Record(ev syncmgr.NotificationEvent) {
	c.mu.Lock()
	c.events = append(c.events, ev)
	c.mu.Unlock()
}

func (c *notifyCollector) HasUnitKey(unitKey string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ev := range c.events {
		if ev.UnitKey == unitKey {
			return true
		}
	}
	return false
}

func (c *notifyCollector) WaitForUnitKey(t *testing.T, unitKey, desc string) {
	t.Helper()
	waitUntil(t, wsPollTimeout, "desktop notification for "+desc, func() (bool, string) {
		if c.HasUnitKey(unitKey) {
			return true, ""
		}
		c.mu.Lock()
		n := len(c.events)
		c.mu.Unlock()
		return false, fmt.Sprintf("total notify events=%d", n)
	})
}

func TestLiveMattermostNotificationPatterns(t *testing.T) {
	mmURL := strings.TrimRight(strings.TrimSpace(os.Getenv("MM_E2E_URL")), "/")
	if mmURL == "" {
		mmURL = defaultE2EURL
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	// Bootstrap base admin (`me`), `alice`, `bob`, PAT, and team.
	boot := bootstrapMattermost(t, mmURL)

	// Ensure Incoming Webhooks, Username Overrides, and Bot Account Creation are enabled live.
	if cfg, _, err := boot.meClient.GetConfig(ctx); err == nil && cfg != nil {
		enabled := true
		changed := false
		if cfg.ServiceSettings.EnableIncomingWebhooks == nil || !*cfg.ServiceSettings.EnableIncomingWebhooks {
			cfg.ServiceSettings.EnableIncomingWebhooks = &enabled
			changed = true
		}
		if cfg.ServiceSettings.EnablePostUsernameOverride == nil || !*cfg.ServiceSettings.EnablePostUsernameOverride {
			cfg.ServiceSettings.EnablePostUsernameOverride = &enabled
			changed = true
		}
		if cfg.ServiceSettings.EnableBotAccountCreation == nil || !*cfg.ServiceSettings.EnableBotAccountCreation {
			cfg.ServiceSettings.EnableBotAccountCreation = &enabled
			changed = true
		}
		if changed {
			if _, _, err := boot.meClient.UpdateConfig(ctx, cfg); err != nil {
				t.Fatalf("UpdateConfig enable webhooks/bots: %v", err)
			}
		}
	}

	uniq := fmt.Sprintf("%d", time.Now().UnixNano()%1_000_000)

	// Create a separate team member `opsadmin` who owns the alert incoming webhooks (NOT `me`).
	opsUsername := "opsadmin_" + uniq
	opsUser, _, err := boot.meClient.CreateUser(ctx, &model.User{
		Username:  opsUsername,
		Email:     opsUsername + "@acme.test",
		Password:  e2ePassword,
		FirstName: "Ops",
		LastName:  "Admin",
	})
	if err != nil {
		t.Fatalf("CreateUser(%s): %v", opsUsername, err)
	}
	if _, err := boot.meClient.UpdateUserRoles(ctx, opsUser.Id, "system_user system_admin"); err != nil {
		t.Fatalf("promote opsadmin: %v", err)
	}
	if _, _, err := boot.meClient.AddTeamMember(ctx, boot.team.Id, opsUser.Id); err != nil {
		t.Fatalf("AddTeamMember(opsadmin): %v", err)
	}
	opsClient := model.NewAPIv4Client(mmURL)
	if _, _, err := opsClient.Login(ctx, opsUser.Username, e2ePassword); err != nil {
		t.Fatalf("login opsadmin: %v", err)
	}

	// Create a REAL Mattermost Bot account `alertbot` with its own access token.
	botUsername := "alertbot_" + uniq
	botObj, _, err := boot.meClient.CreateBot(ctx, &model.Bot{
		Username:    botUsername,
		DisplayName: "Alert Bot",
		Description: "E2E real Mattermost bot account",
	})
	if err != nil {
		t.Fatalf("CreateBot(%s): %v", botUsername, err)
	}
	if _, _, err := boot.meClient.AddTeamMember(ctx, boot.team.Id, botObj.UserId); err != nil {
		t.Fatalf("AddTeamMember(bot): %v", err)
	}
	botTok, _, err := boot.meClient.CreateUserAccessToken(ctx, botObj.UserId, "e2e-bot-token", 0)
	if err != nil {
		t.Fatalf("CreateUserAccessToken(bot): %v", err)
	}
	botClient := model.NewAPIv4Client(mmURL)
	botClient.SetToken(botTok.Token)

	// Create 3 dedicated test channels: normal alert, VIP alert, and muted noisy channel.
	chAlerts, _, err := boot.meClient.CreateChannel(ctx, &model.Channel{
		TeamId:      boot.team.Id,
		Name:        "ops-alerts-" + uniq,
		DisplayName: "Ops Alerts",
		Type:        model.ChannelTypeOpen,
	})
	if err != nil {
		t.Fatalf("CreateChannel(ops-alerts): %v", err)
	}
	chVIP, _, err := boot.meClient.CreateChannel(ctx, &model.Channel{
		TeamId:      boot.team.Id,
		Name:        "prod-vip-alerts-" + uniq,
		DisplayName: "Prod VIP Alerts",
		Type:        model.ChannelTypeOpen,
	})
	if err != nil {
		t.Fatalf("CreateChannel(prod-vip-alerts): %v", err)
	}
	chMuted, _, err := boot.meClient.CreateChannel(ctx, &model.Channel{
		TeamId:      boot.team.Id,
		Name:        "noisy-muted-" + uniq,
		DisplayName: "Noisy Muted",
		Type:        model.ChannelTypeOpen,
	})
	if err != nil {
		t.Fatalf("CreateChannel(noisy-muted): %v", err)
	}

	for _, ch := range []*model.Channel{chAlerts, chVIP, chMuted} {
		for _, uid := range []string{boot.aliceUser.Id, boot.bobUser.Id, opsUser.Id, botObj.UserId} {
			if _, _, err := boot.meClient.AddChannelMember(ctx, ch.Id, uid); err != nil {
				t.Fatalf("AddChannelMember(%s, %s): %v", ch.Name, uid, err)
			}
		}
	}

	// Create 1:1 DMs with bob (muted user) and alertbot (real bot DM).
	dmBob, _, err := boot.meClient.CreateDirectChannel(ctx, boot.meUser.Id, boot.bobUser.Id)
	if err != nil {
		t.Fatalf("CreateDirectChannel(me, bob): %v", err)
	}
	dmBot, _, err := boot.meClient.CreateDirectChannel(ctx, boot.meUser.Id, botObj.UserId)
	if err != nil {
		t.Fatalf("CreateDirectChannel(me, bot): %v", err)
	}

	// Create REAL Incoming Webhooks:
	// - 3 created by `opsadmin` (NOT `me`) on ops-alerts, prod-vip-alerts, noisy-muted
	// - 1 created by `me` (self-owned incoming webhook) on ops-alerts
	hookOpsAlerts, _, err := opsClient.CreateIncomingWebhook(ctx, &model.IncomingWebhook{
		ChannelId:   chAlerts.Id,
		DisplayName: "Ops Alert Hook",
		Description: "External alert webhook owned by opsadmin",
	})
	if err != nil {
		t.Fatalf("CreateIncomingWebhook(ops-alerts): %v", err)
	}
	hookOpsVIP, _, err := opsClient.CreateIncomingWebhook(ctx, &model.IncomingWebhook{
		ChannelId:   chVIP.Id,
		DisplayName: "Prod VIP Alert Hook",
	})
	if err != nil {
		t.Fatalf("CreateIncomingWebhook(prod-vip-alerts): %v", err)
	}
	hookOpsMuted, _, err := opsClient.CreateIncomingWebhook(ctx, &model.IncomingWebhook{
		ChannelId:   chMuted.Id,
		DisplayName: "Muted Noisy Hook",
	})
	if err != nil {
		t.Fatalf("CreateIncomingWebhook(noisy-muted): %v", err)
	}
	hookSelfAlerts, _, err := boot.meClient.CreateIncomingWebhook(ctx, &model.IncomingWebhook{
		ChannelId:   chAlerts.Id,
		DisplayName: "Self Owned Hook",
	})
	if err != nil {
		t.Fatalf("CreateIncomingWebhook(self ops-alerts): %v", err)
	}

	t.Logf("Bootstrapped notification matrix: me=%s opsadmin=%s bot=%s chAlerts=%s chVIP=%s chMuted=%s hooks=[%s,%s,%s,%s]",
		boot.meUser.Username, opsUser.Username, botObj.Username, chAlerts.Name, chVIP.Name, chMuted.Name,
		hookOpsAlerts.Id, hookOpsVIP.Id, hookOpsMuted.Id, hookSelfAlerts.Id)

	// Start mattermost-helper stack with a live desktop-notification collector hooked in.
	dataDir := t.TempDir()
	notifier := &notifyCollector{}
	stack := startHelperStackWithNotify(t, dataDir, notifier.Record)
	defer stack.Close()

	// Connect helper to live Mattermost via real PAT.
	code, raw := doJSON(t, http.MethodPut, stack.server.URL+"/api/connection", map[string]any{
		"mm_url":     mmURL,
		"mm_token":   boot.pat,
		"verify_ssl": false,
	})
	if code != http.StatusOK {
		t.Fatalf("PUT /api/connection status=%d body=%s", code, string(raw))
	}
	waitForConnected(t, stack.server.URL, boot.meUser.Username)

	// Configure settings for Phase A: ignore_bots = true, VIP channel, VIP user (bob), muted channel, muted user (bob), keyword.
	s := getSettings(t, stack.server.URL)
	s.IgnoreBots = true
	s.VIPChannels = []string{chVIP.Name}
	s.VIPUsers = []string{boot.bobUser.Username}
	s.MutedChannels = []string{chMuted.Name}
	s.MutedUsers = []string{boot.bobUser.Username}
	s.Keywords = []string{"P1-INCIDENT"}
	s.NotificationsEnabled = true
	putSettings(t, stack.server.URL, s)

	// =========================================================================
	// PHASE A: ignore_bots = true (Default Strict Mode)
	// =========================================================================
	tsA := time.Now().UnixMilli() - 1000

	// P01: opsadmin webhook plain @all on #ops-alerts -> BLOCKED when ignore_bots=true.
	tokP01 := "E2E-P01-PLAIN-" + uniq
	postIncomingWebhook(t, mmURL, hookOpsAlerts.Id, map[string]any{
		"text":     "@all " + tokP01 + " plain webhook alert",
		"username": "Alertmanager",
	})
	p01 := waitForChannelPostMatching(t, ctx, boot.meClient, chAlerts.Id, tsA, "P01", func(p *model.Post) bool {
		return postContainsToken(p, tokP01)
	})
	t.Logf("P01 real MM post: id=%s type=%q user=%s props=%v", p01.Id, p01.Type, p01.UserId, p01.Props)

	// P02: opsadmin webhook Slack attachments-only (text=="") @all on #ops-alerts -> BLOCKED when ignore_bots=true.
	tokP02 := "E2E-P02-SLACKATT-" + uniq
	postIncomingWebhook(t, mmURL, hookOpsAlerts.Id, map[string]any{
		"username": "Alertmanager",
		"attachments": []map[string]any{
			{
				"color":    "#D00000",
				"pretext":  "@all [FIRING:1] " + tokP02,
				"title":    "api-gateway 5xx spike",
				"text":     "Cluster prod-tokyo error rate > 5%",
				"fallback": "@all [FIRING:1] " + tokP02 + " api-gateway 5xx spike",
				"fields": []map[string]any{
					{"title": "Severity", "value": "critical", "short": true},
				},
			},
		},
	})
	p02 := waitForChannelPostMatching(t, ctx, boot.meClient, chAlerts.Id, tsA, "P02", func(p *model.Post) bool {
		return postContainsToken(p, tokP02)
	})
	t.Logf("P02 real MM slack_attachment post: id=%s type=%q user=%s msg=%q props=%v", p02.Id, p02.Type, p02.UserId, p02.Message, p02.Props)

	// P03: Real Bot account @all on #ops-alerts -> BLOCKED when ignore_bots=true.
	tokP03 := "E2E-P03-BOTALL-" + uniq
	p03, _, err := botClient.CreatePost(ctx, &model.Post{
		ChannelId: chAlerts.Id,
		Message:   "@all " + tokP03 + " bot broadcast",
	})
	if err != nil {
		t.Fatalf("P03 CreatePost: %v", err)
	}

	// P04: Real Bot account keyword P1-INCIDENT on #ops-alerts -> BLOCKED when ignore_bots=true.
	tokP04 := "E2E-P04-BOTKW-" + uniq
	p04, _, err := botClient.CreatePost(ctx, &model.Post{
		ChannelId: chAlerts.Id,
		Message:   "P1-INCIDENT " + tokP04 + " payment latency degraded",
	})
	if err != nil {
		t.Fatalf("P04 CreatePost: %v", err)
	}

	// P05: Real Bot account explicit @me on #ops-alerts -> CAPTURED (reply/mention + desktop notify) even when ignore_bots=true!
	tokP05 := "E2E-P05-BOTME-" + uniq
	p05, _, err := botClient.CreatePost(ctx, &model.Post{
		ChannelId: chAlerts.Id,
		Message:   "@" + boot.meUser.Username + " " + tokP05 + " please approve deploy",
	})
	if err != nil {
		t.Fatalf("P05 CreatePost: %v", err)
	}
	p05Key := "thread:" + p05.Id
	waitForItem(t, stack.server.URL, p05Key, "P05 bot explicit @me -> reply", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.TriggerKind == "mention" && it.NeedsReply, "want reply/mention"
	})
	notifier.WaitForUnitKey(t, p05Key, "P05 bot explicit @me")

	// P06: opsadmin webhook Slack attachments @all on VIP channel (#prod-vip-alerts) -> CAPTURED (reply/high + desktop notify) even when ignore_bots=true!
	tokP06 := "E2E-P06-VIPWH-" + uniq
	postIncomingWebhook(t, mmURL, hookOpsVIP.Id, map[string]any{
		"username": "Alertmanager",
		"attachments": []map[string]any{
			{
				"pretext": "@all [PROD] " + tokP06,
				"title":   "Database primary failover",
				"text":    "Primary DB switched to standby",
			},
		},
	})
	p06 := waitForChannelPostMatching(t, ctx, boot.meClient, chVIP.Id, tsA, "P06", func(p *model.Post) bool {
		return postContainsToken(p, tokP06)
	})
	p06Key := "thread:" + p06.Id
	p06Detail := waitForItem(t, stack.server.URL, p06Key, "P06 VIP webhook slack_attachment @all -> reply high", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.Priority == "high" && it.TriggerKind == "broadcast" && it.NeedsReply, "want reply/high/broadcast"
	})
	notifier.WaitForUnitKey(t, p06Key, "P06 VIP webhook @all")
	if p06Detail.Item.SenderName != "Alertmanager" {
		t.Errorf("P06 expected SenderName='Alertmanager', got %q", p06Detail.Item.SenderName)
	}
	if !strings.Contains(p06Detail.Item.Preview, "Database primary failover") {
		t.Errorf("P06 expected attachment preview text, got %q", p06Detail.Item.Preview)
	}

	// Confirm P01..P04 were NOT captured while ignore_bots=true.
	assertNotCaptured(t, stack.server.URL, "thread:"+p01.Id, "P01 plain webhook @all while ignore_bots=true")
	assertNotCaptured(t, stack.server.URL, "thread:"+p02.Id, "P02 slack_attachment webhook @all while ignore_bots=true")
	assertNotCaptured(t, stack.server.URL, "thread:"+p03.Id, "P03 bot @all while ignore_bots=true")
	assertNotCaptured(t, stack.server.URL, "thread:"+p04.Id, "P04 bot keyword while ignore_bots=true")
	t.Logf("PASS Phase A (ignore_bots=true): P01-P04 blocked; P05 bot @me -> reply+notify; P06 VIP slack_attachment webhook -> reply/high+notify")

	// =========================================================================
	// PHASE B: Turn ignore_bots = false + Backfill missed alerts (P07)
	// =========================================================================
	s = getSettings(t, stack.server.URL)
	s.IgnoreBots = false
	putSettings(t, stack.server.URL, s)

	bfCode, bfRaw := doJSON(t, http.MethodPost, stack.server.URL+"/api/sync/backfill", map[string]any{"hours": 1})
	if bfCode != http.StatusOK {
		t.Fatalf("POST /api/sync/backfill status=%d body=%s", bfCode, string(bfRaw))
	}

	// P07: Backfill recovers P01, P02 (slack_attachment!), P03 as fyi, and P04 (keyword) as reply!
	waitForItem(t, stack.server.URL, "thread:"+p01.Id, "P07 backfill P01 plain webhook -> fyi", func(it *store.Item) (bool, string) {
		return it.State == "fyi" && it.TriggerKind == "broadcast", "want fyi/broadcast"
	})
	p02Detail := waitForItem(t, stack.server.URL, "thread:"+p02.Id, "P07 backfill P02 slack_attachment webhook -> fyi", func(it *store.Item) (bool, string) {
		return it.State == "fyi" && it.TriggerKind == "broadcast", "want fyi/broadcast"
	})
	if p02Detail.Item.SenderName != "Alertmanager" {
		t.Errorf("P02 expected override_username 'Alertmanager', got %q", p02Detail.Item.SenderName)
	}
	if !strings.Contains(p02Detail.Item.Preview, "api-gateway 5xx spike") {
		t.Errorf("P02 preview missing attachment title/text: %q", p02Detail.Item.Preview)
	}
	if len(p02Detail.Messages) == 0 || !strings.Contains(p02Detail.Messages[0].Text, "Severity: critical") {
		t.Errorf("P02 drawer message missing attachment fields: %+v", p02Detail.Messages)
	}
	waitForItem(t, stack.server.URL, "thread:"+p03.Id, "P07 backfill P03 bot @all -> fyi", func(it *store.Item) (bool, string) {
		return it.State == "fyi" && it.TriggerKind == "broadcast", "want fyi/broadcast"
	})
	waitForItem(t, stack.server.URL, "thread:"+p04.Id, "P07 backfill P04 bot keyword -> reply", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.TriggerKind == "mention", "want reply/mention"
	})
	t.Logf("PASS Phase B (Backfill after ignore_bots=false): recovered P01, P02 (type=%q, sender=%q), P03, P04", p02.Type, p02Detail.Item.SenderName)

	// =========================================================================
	// PHASE C: Live WebSocket Matrix with ignore_bots = false (P08 - P21)
	// =========================================================================
	tsC := time.Now().UnixMilli() - 1000

	// P08: Live opsadmin webhook plain @all on #ops-alerts -> fyi (NO desktop notify).
	tokP08 := "E2E-P08-LIVEPLAIN-" + uniq
	postIncomingWebhook(t, mmURL, hookOpsAlerts.Id, map[string]any{
		"text":     "@all " + tokP08 + " live plain webhook alert",
		"username": "DeployHook",
	})
	p08 := waitForChannelPostMatching(t, ctx, boot.meClient, chAlerts.Id, tsC, "P08", func(p *model.Post) bool {
		return postContainsToken(p, tokP08)
	})
	p08Key := "thread:" + p08.Id
	p08Detail := waitForItem(t, stack.server.URL, p08Key, "P08 live plain webhook @all -> fyi", func(it *store.Item) (bool, string) {
		return it.State == "fyi" && it.TriggerKind == "broadcast", "want fyi/broadcast"
	})
	if p08Detail.Item.SenderName != "DeployHook" {
		t.Errorf("P08 expected SenderName='DeployHook', got %q", p08Detail.Item.SenderName)
	}
	if notifier.HasUnitKey(p08Key) {
		t.Errorf("P08 FYI broadcast should NOT trigger desktop notification")
	}

	// P09: Live opsadmin webhook Slack attachments-only (text=="") @all on #ops-alerts -> fyi with attachment body!
	tokP09 := "E2E-P09-LIVESLACK-" + uniq
	postIncomingWebhook(t, mmURL, hookOpsAlerts.Id, map[string]any{
		"username": "Alertmanager",
		"attachments": []map[string]any{
			{
				"pretext": "@all [ALERT] " + tokP09,
				"title":   "Redis memory > 90%",
				"text":    "Node redis-03 eviction active",
				"fields": []map[string]any{
					{"title": "Env", "value": "production"},
				},
			},
		},
	})
	p09 := waitForChannelPostMatching(t, ctx, boot.meClient, chAlerts.Id, tsC, "P09", func(p *model.Post) bool {
		return postContainsToken(p, tokP09)
	})
	p09Key := "thread:" + p09.Id
	p09Detail := waitForItem(t, stack.server.URL, p09Key, "P09 live slack_attachment webhook @all -> fyi", func(it *store.Item) (bool, string) {
		return it.State == "fyi" && it.TriggerKind == "broadcast", "want fyi/broadcast"
	})
	if !strings.Contains(p09Detail.Item.Preview, "Redis memory > 90%") || len(p09Detail.Messages) == 0 || !strings.Contains(p09Detail.Messages[0].Text, "Env: production") {
		t.Errorf("P09 attachment content missing: preview=%q msgs=%+v", p09Detail.Item.Preview, p09Detail.Messages)
	}

	// P10: Live opsadmin webhook Slack attachments with <!channel> on #prod-vip-alerts -> reply/high + desktop notify!
	tokP10 := "E2E-P10-SLACKSYNTAX-" + uniq
	postIncomingWebhook(t, mmURL, hookOpsVIP.Id, map[string]any{
		"username": "Grafana",
		"attachments": []map[string]any{
			{
				"text": "<!channel> " + tokP10 + " Checkout errors spiking",
			},
		},
	})
	p10 := waitForChannelPostMatching(t, ctx, boot.meClient, chVIP.Id, tsC, "P10", func(p *model.Post) bool {
		return postContainsToken(p, tokP10)
	})
	p10Key := "thread:" + p10.Id
	waitForItem(t, stack.server.URL, p10Key, "P10 live <!channel> VIP webhook -> reply/high", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.Priority == "high" && it.NeedsReply, "want reply/high"
	})
	notifier.WaitForUnitKey(t, p10Key, "P10 <!channel> VIP webhook")

	// P11: Live webhook Markdown blockquote "> @all ..." on #ops-alerts -> fyi.
	tokP11 := "E2E-P11-WHQUOTE-" + uniq
	postIncomingWebhook(t, mmURL, hookOpsAlerts.Id, map[string]any{
		"text": "> @all " + tokP11 + " quoted alert summary",
	})
	p11 := waitForChannelPostMatching(t, ctx, boot.meClient, chAlerts.Id, tsC, "P11", func(p *model.Post) bool {
		return postContainsToken(p, tokP11)
	})
	waitForItem(t, stack.server.URL, "thread:"+p11.Id, "P11 webhook blockquote @all -> fyi", func(it *store.Item) (bool, string) {
		return it.State == "fyi" && it.TriggerKind == "broadcast", "want fyi/broadcast"
	})

	// P12: Live human (alice) Markdown blockquote "> @all ..." on #ops-alerts -> BLOCKED.
	tokP12 := "E2E-P12-HUMANQUOTE-" + uniq
	p12, _, err := boot.aliceClient.CreatePost(ctx, &model.Post{
		ChannelId: chAlerts.Id,
		Message:   "> @all " + tokP12 + " just quoting someone else",
	})
	if err != nil {
		t.Fatalf("P12 CreatePost: %v", err)
	}

	// P13: Live webhook plain alert WITHOUT @all / @me / keyword -> BLOCKED (no trigger).
	tokP13 := "E2E-P13-NOAT-" + uniq
	postIncomingWebhook(t, mmURL, hookOpsAlerts.Id, map[string]any{
		"username": "InfoHook",
		"attachments": []map[string]any{
			{"title": tokP13 + " Routine healthcheck OK", "text": "All green"},
		},
	})
	p13 := waitForChannelPostMatching(t, ctx, boot.meClient, chAlerts.Id, tsC, "P13", func(p *model.Post) bool {
		return postContainsToken(p, tokP13)
	})

	// P14: Live webhook attachment with configured keyword P1-INCIDENT (no @all) -> reply/mention + desktop notify!
	tokP14 := "E2E-P14-WHKW-" + uniq
	postIncomingWebhook(t, mmURL, hookOpsAlerts.Id, map[string]any{
		"username": "PagerDuty",
		"attachments": []map[string]any{
			{"title": "P1-INCIDENT " + tokP14, "text": "On-call escalated"},
		},
	})
	p14 := waitForChannelPostMatching(t, ctx, boot.meClient, chAlerts.Id, tsC, "P14", func(p *model.Post) bool {
		return postContainsToken(p, tokP14)
	})
	p14Key := "thread:" + p14.Id
	waitForItem(t, stack.server.URL, p14Key, "P14 webhook attachment keyword -> reply/mention", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.TriggerKind == "mention" && it.NeedsReply, "want reply/mention"
	})
	notifier.WaitForUnitKey(t, p14Key, "P14 webhook attachment keyword")

	// P15: Live self-owned incoming webhook (created by `me`, user_id == me.Id, from_webhook == true) -> fyi (NOT dropped as self-reply!).
	tokP15 := "E2E-P15-SELFWH-" + uniq
	postIncomingWebhook(t, mmURL, hookSelfAlerts.Id, map[string]any{
		"username": "MyOwnHook",
		"attachments": []map[string]any{
			{"pretext": "@all " + tokP15 + " nightly cron failed"},
		},
	})
	p15 := waitForChannelPostMatching(t, ctx, boot.meClient, chAlerts.Id, tsC, "P15", func(p *model.Post) bool {
		return postContainsToken(p, tokP15)
	})
	if p15.UserId != boot.meUser.Id {
		t.Fatalf("P15 expected Mattermost self-owned webhook UserId==%s, got %s", boot.meUser.Id, p15.UserId)
	}
	p15Detail := waitForItem(t, stack.server.URL, "thread:"+p15.Id, "P15 self-owned webhook @all -> fyi", func(it *store.Item) (bool, string) {
		return it.State == "fyi" && it.TriggerKind == "broadcast", "want fyi/broadcast"
	})
	if p15Detail.Item.SenderName != "MyOwnHook" {
		t.Errorf("P15 expected SenderName='MyOwnHook', got %q", p15Detail.Item.SenderName)
	}

	// P16: Live real Bot account @all on #ops-alerts (-> fyi) and @channel on #prod-vip-alerts (-> reply/high + notify).
	tokP16a := "E2E-P16A-BOTFYI-" + uniq
	p16a, _, err := botClient.CreatePost(ctx, &model.Post{
		ChannelId: chAlerts.Id,
		Message:   "@all " + tokP16a + " bot live broadcast",
	})
	if err != nil {
		t.Fatalf("P16a CreatePost: %v", err)
	}
	waitForItem(t, stack.server.URL, "thread:"+p16a.Id, "P16a live bot @all -> fyi", func(it *store.Item) (bool, string) {
		return it.State == "fyi" && it.TriggerKind == "broadcast", "want fyi/broadcast"
	})
	tokP16b := "E2E-P16B-BOTVIP-" + uniq
	p16b, _, err := botClient.CreatePost(ctx, &model.Post{
		ChannelId: chVIP.Id,
		Message:   "@channel " + tokP16b + " bot VIP broadcast",
	})
	if err != nil {
		t.Fatalf("P16b CreatePost: %v", err)
	}
	p16bKey := "thread:" + p16b.Id
	waitForItem(t, stack.server.URL, p16bKey, "P16b live bot VIP @channel -> reply/high", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.Priority == "high" && it.NeedsReply, "want reply/high"
	})
	notifier.WaitForUnitKey(t, p16bKey, "P16b live bot VIP @channel")

	// P17: Live real Bot account 1:1 DM -> reply/dm + notify.
	tokP17 := "E2E-P17-BOTDM-" + uniq
	_, _, err = botClient.CreatePost(ctx, &model.Post{
		ChannelId: dmBot.Id,
		Message:   tokP17 + " bot direct message alert",
	})
	if err != nil {
		t.Fatalf("P17 CreatePost: %v", err)
	}
	dmBotKey := "dm:" + dmBot.Id
	waitForItem(t, stack.server.URL, dmBotKey, "P17 live bot DM -> reply/dm", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.TriggerKind == "dm" && strings.Contains(it.Preview, tokP17), "want reply/dm"
	})
	notifier.WaitForUnitKey(t, dmBotKey, "P17 live bot DM")

	// P18: Muted channel (#noisy-muted) strictness with ignore_bots = false!
	// All bots, webhooks (even @me), human @all, VIP @all must be BLOCKED; only real human explicit @me allowed!
	tokP18whAll := "E2E-P18-MWHALL-" + uniq
	postIncomingWebhook(t, mmURL, hookOpsMuted.Id, map[string]any{
		"text": "@all " + tokP18whAll,
	})
	p18whAll := waitForChannelPostMatching(t, ctx, boot.meClient, chMuted.Id, tsC, "P18whAll", func(p *model.Post) bool {
		return postContainsToken(p, tokP18whAll)
	})

	tokP18whAtt := "E2E-P18-MWHATT-" + uniq
	postIncomingWebhook(t, mmURL, hookOpsMuted.Id, map[string]any{
		"attachments": []map[string]any{
			{"pretext": "@all @" + boot.meUser.Username + " " + tokP18whAtt},
		},
	})
	p18whAtt := waitForChannelPostMatching(t, ctx, boot.meClient, chMuted.Id, tsC, "P18whAtt", func(p *model.Post) bool {
		return postContainsToken(p, tokP18whAtt)
	})

	p18botMe, _, err := botClient.CreatePost(ctx, &model.Post{
		ChannelId: chMuted.Id,
		Message:   "@" + boot.meUser.Username + " bot ping in muted channel",
	})
	if err != nil {
		t.Fatalf("P18 bot @me: %v", err)
	}
	p18humanAll, _, err := boot.aliceClient.CreatePost(ctx, &model.Post{
		ChannelId: chMuted.Id,
		Message:   "@all noisy announcement in muted channel",
	})
	if err != nil {
		t.Fatalf("P18 alice @all: %v", err)
	}
	p18vipAll, _, err := boot.bobClient.CreatePost(ctx, &model.Post{
		ChannelId: chMuted.Id,
		Message:   "@all VIP broadcast in muted channel",
	})
	if err != nil {
		t.Fatalf("P18 bob @all: %v", err)
	}
	// Sentinel allowed post in #noisy-muted: real human alice explicitly @me.
	p18allow, _, err := boot.aliceClient.CreatePost(ctx, &model.Post{
		ChannelId: chMuted.Id,
		Message:   "@" + boot.meUser.Username + " real human ping in muted channel",
	})
	if err != nil {
		t.Fatalf("P18 alice @me: %v", err)
	}
	p18allowKey := "thread:" + p18allow.Id
	waitForItem(t, stack.server.URL, p18allowKey, "P18 muted channel human @me -> reply", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.TriggerKind == "mention" && it.NeedsReply, "want reply/mention"
	})
	notifier.WaitForUnitKey(t, p18allowKey, "P18 muted channel human @me")

	// Because p18allow arrived AFTER all blocked muted posts on the same WS stream, assert all blocked ones stayed 404.
	assertNotCaptured(t, stack.server.URL, "thread:"+p12.Id, "P12 human blockquote @all")
	assertNotCaptured(t, stack.server.URL, "thread:"+p13.Id, "P13 plain webhook without trigger")
	assertNotCaptured(t, stack.server.URL, "thread:"+p18whAll.Id, "P18 muted webhook plain @all")
	assertNotCaptured(t, stack.server.URL, "thread:"+p18whAtt.Id, "P18 muted webhook attachment @all/@me")
	assertNotCaptured(t, stack.server.URL, "thread:"+p18botMe.Id, "P18 muted bot @me")
	assertNotCaptured(t, stack.server.URL, "thread:"+p18humanAll.Id, "P18 muted human @all")
	assertNotCaptured(t, stack.server.URL, "thread:"+p18vipAll.Id, "P18 muted VIP @all")

	// P19: Muted user (bob) 1:1 DM blocked, while bob's channel @me is captured as high-priority VIP!
	if _, _, err := boot.bobClient.CreatePost(ctx, &model.Post{
		ChannelId: dmBob.Id,
		Message:   "Hey this 1v1 DM from muted user bob should be ignored",
	}); err != nil {
		t.Fatalf("P19 bob DM: %v", err)
	}
	p19ch, _, err := boot.bobClient.CreatePost(ctx, &model.Post{
		ChannelId: chAlerts.Id,
		Message:   "@" + boot.meUser.Username + " bob channel mention still arrives",
	})
	if err != nil {
		t.Fatalf("P19 bob channel @me: %v", err)
	}
	p19Key := "thread:" + p19ch.Id
	waitForItem(t, stack.server.URL, p19Key, "P19 muted-DM VIP user channel @me -> reply/high", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.Priority == "high" && it.TriggerKind == "mention", "want reply/high"
	})
	notifier.WaitForUnitKey(t, p19Key, "P19 bob channel @me")
	assertNotCaptured(t, stack.server.URL, "dm:"+dmBob.Id, "P19 muted user 1v1 DM")

	// P20: Real Mattermost LoadContext (mode="channel") on slack_attachment webhook item includes surrounding webhook posts!
	ctxLoaded := loadContext(t, stack.server.URL, p09Key, map[string]any{"mode": "channel"})
	if ctxLoaded.Mode != "channel" || ctxLoaded.Count < 2 {
		t.Fatalf("P20 LoadContext expected mode=channel with >=2 msgs (including surrounding webhook posts), got mode=%q count=%d", ctxLoaded.Mode, ctxLoaded.Count)
	}
	foundSurroundingWH := false
	for _, m := range ctxLoaded.Messages {
		if m.IsContext && (strings.Contains(m.Text, tokP08) || strings.Contains(m.Text, tokP11) || strings.Contains(m.Text, tokP13) || strings.Contains(m.Text, tokP14)) {
			foundSurroundingWH = true
			break
		}
	}
	if !foundSurroundingWH {
		t.Errorf("P20 LoadContext missing surrounding webhook posts in channel context: %+v", ctxLoaded.Messages)
	}

	// P21: Real Mattermost system message (system_header_change containing @all @me) stays ignored!
	chPatch := &model.ChannelPatch{
		Header: model.NewPointer("@all @" + boot.meUser.Username + " system header change " + uniq),
	}
	if _, _, err := boot.meClient.PatchChannel(ctx, chAlerts.Id, chPatch); err != nil {
		t.Fatalf("P21 PatchChannel header: %v", err)
	}
	sysPost := waitForChannelPostMatching(t, ctx, boot.meClient, chAlerts.Id, tsC, "P21 system_header_change", func(p *model.Post) bool {
		return p.Type == model.PostTypeHeaderChange
	})
	// Post one final sentinel from alice so we know WS processed events past sysPost.
	sentinel, _, err := boot.aliceClient.CreatePost(ctx, &model.Post{
		ChannelId: chAlerts.Id,
		Message:   "@" + boot.meUser.Username + " sentinel after system header " + uniq,
	})
	if err != nil {
		t.Fatalf("P21 sentinel post: %v", err)
	}
	waitForItem(t, stack.server.URL, "thread:"+sentinel.Id, "P21 sentinel", func(it *store.Item) (bool, string) {
		return it.State == "reply", "want reply"
	})
	assertNotCaptured(t, stack.server.URL, "thread:"+sysPost.Id, "P21 real system_header_change post")

	// =========================================================================
	// PHASE D: Extended Real-World Edge Patterns (P22 - P30)
	// =========================================================================
	tsD := time.Now().UnixMilli() - 1000

	// P22: Webhook WITHOUT "username" field falls back to Mattermost's props["webhook_display_name"] ("Ops Alert Hook").
	tokP22 := "E2E-P22-HOOKDISP-" + uniq
	postIncomingWebhook(t, mmURL, hookOpsAlerts.Id, map[string]any{
		"attachments": []map[string]any{
			{"title": "@all " + tokP22, "text": "No override_username provided"},
		},
	})
	p22 := waitForChannelPostMatching(t, ctx, boot.meClient, chAlerts.Id, tsD, "P22", func(p *model.Post) bool {
		return postContainsToken(p, tokP22)
	})
	p22Detail := waitForItem(t, stack.server.URL, "thread:"+p22.Id, "P22 webhook_display_name fallback -> fyi", func(it *store.Item) (bool, string) {
		return it.State == "fyi" && it.TriggerKind == "broadcast", "want fyi/broadcast"
	})
	if p22Detail.Item.SenderName != "Ops Alert Hook" {
		t.Errorf("P22 expected webhook_display_name 'Ops Alert Hook', got %q", p22Detail.Item.SenderName)
	}

	// P23: Channel muted INSIDE Mattermost (mark_unread=mention, desktop=none) but NOT muted in helper -> still captured!
	if _, err := boot.meClient.UpdateChannelNotifyProps(ctx, chAlerts.Id, boot.meUser.Id, map[string]string{
		"mark_unread": "mention",
		"desktop":     "none",
	}); err != nil {
		t.Fatalf("P23 UpdateChannelNotifyProps: %v", err)
	}
	tokP23 := "E2E-P23-MMMUTED-" + uniq
	postIncomingWebhook(t, mmURL, hookOpsAlerts.Id, map[string]any{
		"attachments": []map[string]any{
			{"pretext": "@all " + tokP23 + " alert on MM-muted channel"},
		},
	})
	p23 := waitForChannelPostMatching(t, ctx, boot.meClient, chAlerts.Id, tsD, "P23", func(p *model.Post) bool {
		return postContainsToken(p, tokP23)
	})
	waitForItem(t, stack.server.URL, "thread:"+p23.Id, "P23 MM-muted channel webhook @all -> fyi", func(it *store.Item) (bool, string) {
		return it.State == "fyi" && it.TriggerKind == "broadcast", "want fyi/broadcast"
	})

	// P24: Webhook with BOTH text AND attachments -> both header and attachment body preserved.
	tokP24 := "E2E-P24-BOTH-" + uniq
	postIncomingWebhook(t, mmURL, hookOpsAlerts.Id, map[string]any{
		"text":     "@all 障害検知 " + tokP24,
		"username": "Datadog",
		"attachments": []map[string]any{
			{"title": "DB CPU 99%", "text": "Primary writer saturated"},
		},
	})
	p24 := waitForChannelPostMatching(t, ctx, boot.meClient, chAlerts.Id, tsD, "P24", func(p *model.Post) bool {
		return postContainsToken(p, tokP24)
	})
	p24Detail := waitForItem(t, stack.server.URL, "thread:"+p24.Id, "P24 text+attachments -> fyi", func(it *store.Item) (bool, string) {
		return it.State == "fyi" && it.TriggerKind == "broadcast", "want fyi/broadcast"
	})
	if len(p24Detail.Messages) == 0 || !strings.Contains(p24Detail.Messages[0].Text, tokP24) || !strings.Contains(p24Detail.Messages[0].Text, "DB CPU 99%") {
		t.Errorf("P24 expected both text and attachment body preserved, got %+v", p24Detail.Messages)
	}

	// P25: @all ONLY in attachment fields[].value + <!here> / <!everyone> variants.
	tokP25a := "E2E-P25A-FIELDALL-" + uniq
	postIncomingWebhook(t, mmURL, hookOpsAlerts.Id, map[string]any{
		"attachments": []map[string]any{
			{
				"fields": []map[string]any{
					{"title": "Target", "value": "@all " + tokP25a + " field-only broadcast"},
				},
			},
		},
	})
	p25a := waitForChannelPostMatching(t, ctx, boot.meClient, chAlerts.Id, tsD, "P25a", func(p *model.Post) bool {
		return postContainsToken(p, tokP25a)
	})
	waitForItem(t, stack.server.URL, "thread:"+p25a.Id, "P25a field-only @all -> fyi", func(it *store.Item) (bool, string) {
		return it.State == "fyi" && it.TriggerKind == "broadcast", "want fyi/broadcast"
	})

	tokP25b := "E2E-P25B-EVERYONE-" + uniq
	postIncomingWebhook(t, mmURL, hookOpsAlerts.Id, map[string]any{
		"text": "<!everyone> " + tokP25b + " maintenance window",
	})
	p25b := waitForChannelPostMatching(t, ctx, boot.meClient, chAlerts.Id, tsD, "P25b", func(p *model.Post) bool {
		return postContainsToken(p, tokP25b)
	})
	waitForItem(t, stack.server.URL, "thread:"+p25b.Id, "P25b <!everyone> -> fyi", func(it *store.Item) (bool, string) {
		return it.State == "fyi" && it.TriggerKind == "broadcast", "want fyi/broadcast"
	})

	// P26: CJK zero-space @all alerts (Japanese & Chinese without ASCII space boundaries).
	for i, text := range []string{
		"@all障害が発生しました E2E-P26-JA1-" + uniq,
		"【緊急】@all：本番アラート E2E-P26-JA2-" + uniq,
		"各位@all请注意生产告警 E2E-P26-ZH1-" + uniq,
	} {
		marker := fmt.Sprintf("E2E-P26-%s", []string{"JA1", "JA2", "ZH1"}[i])
		postIncomingWebhook(t, mmURL, hookOpsAlerts.Id, map[string]any{
			"attachments": []map[string]any{{"text": text}},
		})
		post := waitForChannelPostMatching(t, ctx, boot.meClient, chAlerts.Id, tsD, marker, func(p *model.Post) bool {
			return postContainsToken(p, marker+"-"+uniq)
		})
		waitForItem(t, stack.server.URL, "thread:"+post.Id, "P26 CJK zero-space @all ("+marker+") -> fyi", func(it *store.Item) (bool, string) {
			return it.State == "fyi" && it.TriggerKind == "broadcast", "want fyi/broadcast"
		})
	}

	// P27: Brand-new PRIVATE channel in a SECOND team created AFTER helper connected + Incoming Webhook!
	team2Name := "sre-ops-" + uniq
	team2, _, err := boot.meClient.CreateTeam(ctx, &model.Team{
		Name:        team2Name,
		DisplayName: "SRE Ops",
		Type:        model.TeamOpen,
	})
	if err != nil {
		t.Fatalf("P27 CreateTeam(%s): %v", team2Name, err)
	}
	if _, _, err := boot.meClient.AddTeamMember(ctx, team2.Id, opsUser.Id); err != nil {
		t.Fatalf("P27 AddTeamMember(opsadmin): %v", err)
	}
	chPriv2, _, err := boot.meClient.CreateChannel(ctx, &model.Channel{
		TeamId:      team2.Id,
		Name:        "private-incidents-" + uniq,
		DisplayName: "Private Incidents",
		Type:        model.ChannelTypePrivate,
	})
	if err != nil {
		t.Fatalf("P27 CreateChannel(private): %v", err)
	}
	if _, _, err := boot.meClient.AddChannelMember(ctx, chPriv2.Id, opsUser.Id); err != nil {
		t.Fatalf("P27 AddChannelMember(opsadmin): %v", err)
	}
	hookPriv2, _, err := opsClient.CreateIncomingWebhook(ctx, &model.IncomingWebhook{
		ChannelId:   chPriv2.Id,
		DisplayName: "SRE Private Hook",
	})
	if err != nil {
		t.Fatalf("P27 CreateIncomingWebhook(private): %v", err)
	}
	tokP27 := "E2E-P27-PRIVTEAM2-" + uniq
	postIncomingWebhook(t, mmURL, hookPriv2.Id, map[string]any{
		"attachments": []map[string]any{
			{"pretext": "@all " + tokP27 + " private team2 incident"},
		},
	})
	p27 := waitForChannelPostMatching(t, ctx, boot.meClient, chPriv2.Id, tsD, "P27", func(p *model.Post) bool {
		return postContainsToken(p, tokP27)
	})
	p27Detail := waitForItem(t, stack.server.URL, "thread:"+p27.Id, "P27 brand-new private channel in 2nd team -> fyi", func(it *store.Item) (bool, string) {
		return it.State == "fyi" && it.TriggerKind == "broadcast", "want fyi/broadcast"
	})
	assertDeepLinks(t, "P27 2nd-team private webhook", p27Detail.Item, team2.Name, p27.Id)
	if p27Detail.Item.SenderName != "SRE Private Hook" {
		t.Errorf("P27 expected SenderName='SRE Private Hook', got %q", p27Detail.Item.SenderName)
	}

	// P28: Self-owned webhook thread reply on an open `reply` item must NOT auto-close it to `done`.
	p28Root, _, err := boot.aliceClient.CreatePost(ctx, &model.Post{
		ChannelId: chAlerts.Id,
		Message:   "@" + boot.meUser.Username + " E2E-P28-ROOT-" + uniq + " please investigate",
	})
	if err != nil {
		t.Fatalf("P28 CreatePost root: %v", err)
	}
	p28Key := "thread:" + p28Root.Id
	waitForItem(t, stack.server.URL, p28Key, "P28 open reply item", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.NeedsReply, "want reply"
	})
	// Post a thread reply using `me`'s own incoming webhook (`root_id` set).
	tokP28Sub := "E2E-P28-SELFHOOK-REPLY-" + uniq
	postIncomingWebhook(t, mmURL, hookSelfAlerts.Id, map[string]any{
		"root_id":  p28Root.Id,
		"username": "SelfCIHook",
		"text":     tokP28Sub + " CI logs uploaded",
	})
	waitForChannelPostMatching(t, ctx, boot.meClient, chAlerts.Id, p28Root.CreateAt, "P28 self-hook reply", func(p *model.Post) bool {
		return postContainsToken(p, tokP28Sub)
	})
	// Post a sentinel after it so WS drains past the self-hook reply, then confirm p28Key is STILL `reply` (not auto-closed to `done`).
	p28Sent, _, err := boot.aliceClient.CreatePost(ctx, &model.Post{
		ChannelId: chAlerts.Id,
		Message:   "@" + boot.meUser.Username + " P28 sentinel " + uniq,
	})
	if err != nil {
		t.Fatalf("P28 sentinel: %v", err)
	}
	waitForItem(t, stack.server.URL, "thread:"+p28Sent.Id, "P28 sentinel", func(it *store.Item) (bool, string) {
		return it.State == "reply", "want reply"
	})
	_, p28After := getItemDetail(t, stack.server.URL, p28Key)
	if p28After == nil || p28After.Item.State != "reply" {
		t.Fatalf("P28 self-owned webhook reply must NOT auto-close open reply item to done, got %+v", p28After)
	}

	// P29: User replies to webhook alert thread -> polite closing "了解" does NOT reopen done item; real follow-up DOES wake it up.
	replyToItem(t, stack.server.URL, p24Detail.Item.UnitKey, "確認しました、対応完了です")
	// Move p24 to done explicitly (it was fyi -> replying tracked the thread; patch to done to test reopening).
	patchItem(t, stack.server.URL, p24Detail.Item.UnitKey, map[string]any{"state": "done"})
	if _, _, err := boot.aliceClient.CreatePost(ctx, &model.Post{
		ChannelId: chAlerts.Id,
		RootId:    p24.Id,
		Message:   "了解",
	}); err != nil {
		t.Fatalf("P29 polite closing: %v", err)
	}
	// Follow up with a substantive question from alice -> wakes up to reply/thread.
	p29Follow, _, err := boot.aliceClient.CreatePost(ctx, &model.Post{
		ChannelId: chAlerts.Id,
		RootId:    p24.Id,
		Message:   "Can you also check replica lag on db-02?",
	})
	if err != nil {
		t.Fatalf("P29 follow-up: %v", err)
	}
	waitForItem(t, stack.server.URL, p24Detail.Item.UnitKey, "P29 follow-up wakes webhook thread -> reply", func(it *store.Item) (bool, string) {
		return it.State == "reply" && it.LatestPostID == p29Follow.Id, "want reply with latest=" + p29Follow.Id
	})

	// P30: Offline gap catch-up (SyncNow) recovers a slack_attachment webhook posted while helper was stopped!
	stack.Close()
	tokP30 := "E2E-P30-OFFLINEWH-" + uniq
	postIncomingWebhook(t, mmURL, hookOpsAlerts.Id, map[string]any{
		"username": "OfflineMonitor",
		"attachments": []map[string]any{
			{
				"pretext": "@all " + tokP30 + " offline slack_attachment alert",
				"title":   "Disk 95% on worker-09",
			},
		},
	})
	p30 := waitForChannelPostMatching(t, ctx, boot.meClient, chAlerts.Id, tsD, "P30 offline webhook", func(p *model.Post) bool {
		return postContainsToken(p, tokP30)
	})
	stack2 := startHelperStack(t, dataDir)
	defer stack2.Close()
	waitForConnected(t, stack2.server.URL, boot.meUser.Username)
	p30Detail := waitForItem(t, stack2.server.URL, "thread:"+p30.Id, "P30 offline SyncNow recovers slack_attachment webhook", func(it *store.Item) (bool, string) {
		return it.State == "fyi" && it.TriggerKind == "broadcast", "want fyi/broadcast"
	})
	if p30Detail.Item.SenderName != "OfflineMonitor" || !strings.Contains(p30Detail.Item.Preview, "Disk 95% on worker-09") {
		t.Errorf("P30 unexpected recovered webhook item: sender=%q preview=%q", p30Detail.Item.SenderName, p30Detail.Item.Preview)
	}

	t.Logf("PASS ALL 30 LIVE MATTERMOST NOTIFICATION PATTERNS (P01-P30)!")
}

func startHelperStackWithNotify(t *testing.T, dataDir string, onNotify func(syncmgr.NotificationEvent)) *helperStack {
	t.Helper()

	db, err := store.Open(filepath.Join(dataDir, "mm_helper.db"))
	if err != nil {
		t.Fatalf("store.Open(%s): %v", dataDir, err)
	}

	settingsStore := config.NewSettingsStore(dataDir)
	_ = settingsStore.Load()
	connStore := config.NewConnectionStore(dataDir)

	env := config.EnvConfig{
		DataDir:   dataDir,
		Host:      "127.0.0.1",
		Port:      0,
		DemoMode:  false,
		VerifySSL: true,
	}
	resolved := connStore.Resolve(env)

	broadcaster := web.NewBroadcaster()
	mgr := syncmgr.NewManager(false, resolved, db, settingsStore, broadcaster.Publish, syncmgr.WithNotificationHandler(onNotify))

	router, _, err := web.NewRouter(web.RouterConfig{
		Env:         env,
		DB:          db,
		Settings:    settingsStore,
		Connections: connStore,
		Sync:        syncAdapter{m: mgr},
		Broadcaster: broadcaster,
		DesktopMode: false,
	})
	if err != nil {
		_ = db.Close()
		t.Fatalf("web.NewRouter: %v", err)
	}

	srv := httptest.NewServer(router)
	ctx, cancel := context.WithCancel(context.Background())
	mgr.Start(ctx)

	return &helperStack{
		db:          db,
		settings:    settingsStore,
		connections: connStore,
		broadcaster: broadcaster,
		syncMgr:     mgr,
		server:      srv,
		cancel:      cancel,
	}
}
