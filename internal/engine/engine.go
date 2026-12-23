package engine

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mattermost/mattermost/server/public/model"

	"mattermost-helper/internal/config"
	"mattermost-helper/internal/store"
)

const (
	defaultPreviewLimit = 240
	politeEdgePunct     = " \t\r\n.,!?;:~'\"()[]{}<>。，！？；：～、（）【】《》「」『』-"
	msPerHour           = 3_600_000
	msPerDay            = 86_400_000
)

var (
	fencedCodeRe          = regexp.MustCompile("(?s)```.*?```|~~~.*?~~~")
	inlineCodeRe          = regexp.MustCompile("`[^`\\n]+`")
	quoteLineRe           = regexp.MustCompile(`(?m)^[ \t\r\f\v]*>.*$`)
	broadcastTokenRe      = regexp.MustCompile(`(?i)@(?:all|channel|here)`)
	slackBroadcastTokenRe = regexp.MustCompile(`(?i)<!(?:all|channel|here|everyone)(?:\|[^>\r\n]+)?>`)
	asciiKeywordRe        = regexp.MustCompile(`^[A-Za-z0-9_.\-]+$`)
	politeInnerPunctRe = regexp.MustCompile(`[\s.,!?;:~'"()\[\]{}<>。，！？；：～、（）【】《》「」『』\-/]+`)
	keywordReCache     sync.Map // map[string]*regexp.Regexp

	emojiUnicodeSymbols = map[string][]string{
		"pushpin":                {"📌"},
		"white_check_mark":       {"✅"},
		"hourglass_flowing_sand": {"⏳", "⌛"},
		"hourglass":              {"⌛", "⏳"},
		"alarm_clock":            {"⏰"},
		"rocket":                 {"🚀"},
		"eyes":                   {"👀"},
		"bookmark":               {"🔖"},
		"fire":                   {"🔥"},
		"star":                   {"⭐"},
		"warning":                {"⚠️", "⚠"},
		"memo":                   {"📝"},
		"bell":                   {"🔔"},
	}
)

// Sender carries normalized metadata about a post author.
type Sender struct {
	ID          string
	Username    string
	DisplayName string
	FirstName   string
	LastName    string
	Nickname    string
	IsBot       bool
}

// SenderFromModelUser converts a Mattermost model.User into a Sender.
func SenderFromModelUser(u *model.User) Sender {
	if u == nil {
		return Sender{}
	}
	return Sender{
		ID:        u.Id,
		Username:  u.Username,
		FirstName: u.FirstName,
		LastName:  u.LastName,
		Nickname:  u.Nickname,
		IsBot:     u.IsBot,
	}
}

// SenderFromStoreUser converts a cached store.User plus tracked bot flag into a Sender.
func SenderFromStoreUser(u *store.User, isBot bool) Sender {
	if u == nil {
		return Sender{IsBot: isBot}
	}
	return Sender{
		ID:          u.ID,
		Username:    u.Username,
		DisplayName: u.DisplayName,
		IsBot:       isBot,
	}
}

func nowMs() int64 {
	return time.Now().UnixMilli()
}

func isTruthy(val any) bool {
	if val == nil {
		return false
	}
	switch v := val.(type) {
	case bool:
		return v
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "1", "yes":
			return true
		default:
			return false
		}
	case int:
		return v != 0
	case int64:
		return v != 0
	case float64:
		return v != 0
	default:
		return false
	}
}

// FilesFromModel converts Mattermost FileInfo records into compact store.FileAttachment structs.
func FilesFromModel(infos []*model.FileInfo) []store.FileAttachment {
	if len(infos) == 0 {
		return nil
	}
	out := make([]store.FileAttachment, 0, len(infos))
	for _, f := range infos {
		if f == nil || f.DeleteAt > 0 {
			continue
		}
		id := strings.TrimSpace(f.Id)
		if id == "" {
			continue
		}
		name := strings.TrimSpace(f.Name)
		if name == "" {
			name = id
		}
		out = append(out, store.FileAttachment{
			ID:         id,
			Name:       name,
			Extension:  strings.ToLower(strings.TrimPrefix(strings.TrimSpace(f.Extension), ".")),
			MimeType:   strings.TrimSpace(f.MimeType),
			Size:       f.Size,
			Width:      f.Width,
			Height:     f.Height,
			HasPreview: f.HasPreviewImage,
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ReactionsFromModel aggregates raw Mattermost Reaction rows per normalized emoji_name,
// preserving deterministic first-seen order and marking Me when any reaction matches meUserID.
func ReactionsFromModel(rx []*model.Reaction, meUserID string) []store.MessageReaction {
	if len(rx) == 0 {
		return nil
	}
	me := strings.TrimSpace(meUserID)
	out := make([]store.MessageReaction, 0, len(rx))
	idxByEmoji := make(map[string]int, len(rx))
	type userEmojiKey struct {
		emoji string
		user  string
	}
	seen := make(map[userEmojiKey]struct{}, len(rx))
	for _, r := range rx {
		if r == nil || r.DeleteAt > 0 {
			continue
		}
		emoji := strings.ToLower(strings.Trim(strings.TrimSpace(r.EmojiName), ":"))
		if emoji == "" {
			continue
		}
		uid := strings.TrimSpace(r.UserId)
		if uid != "" {
			k := userEmojiKey{emoji: emoji, user: uid}
			if _, dup := seen[k]; dup {
				continue
			}
			seen[k] = struct{}{}
		}
		isMe := me != "" && uid == me
		if idx, ok := idxByEmoji[emoji]; ok {
			out[idx].Count++
			if isMe {
				out[idx].Me = true
			}
		} else {
			idxByEmoji[emoji] = len(out)
			out = append(out, store.MessageReaction{
				EmojiName: emoji,
				Count:     1,
				Me:        isMe,
			})
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func makePostPreview(text string, files []store.FileAttachment, fileIDs []string, limit int) string {
	if strings.TrimSpace(text) != "" {
		return makePreview(text, limit)
	}
	if len(files) == 1 {
		if name := strings.TrimSpace(files[0].Name); name != "" {
			return makePreview("[📎 "+name+"]", limit)
		}
		return "[📎 1 file]"
	}
	if len(files) > 1 {
		return fmt.Sprintf("[📎 %d files]", len(files))
	}
	if len(fileIDs) == 1 {
		return "[📎 1 file]"
	}
	if len(fileIDs) > 1 {
		return fmt.Sprintf("[📎 %d files]", len(fileIDs))
	}
	return ""
}

// MakePostPreview formats a single-line truncated inbox preview from message text or file attachments.
func MakePostPreview(text string, files []store.FileAttachment, fileIDs []string) string {
	return makePostPreview(text, files, fileIDs, defaultPreviewLimit)
}

func (e *ActionEngine) postFilesAndReactions(post *model.Post) ([]store.FileAttachment, []store.MessageReaction) {
	if post == nil || post.Metadata == nil {
		return nil, nil
	}
	return FilesFromModel(post.Metadata.Files), ReactionsFromModel(post.Metadata.Reactions, e.meUserID)
}

func makePreview(text string, limit int) string {
	collapsed := strings.Join(strings.Fields(text), " ")
	runes := []rune(collapsed)
	if len(runes) <= limit {
		return collapsed
	}
	if limit <= 1 {
		return "…"
	}
	trimmed := strings.TrimRight(string(runes[:limit-1]), " \t\r\n")
	return trimmed + "…"
}

func senderDisplayName(sender *Sender, fallbackID string) string {
	if sender == nil {
		return fallbackID
	}
	if d := strings.TrimSpace(sender.DisplayName); d != "" {
		return d
	}
	if full := strings.TrimSpace(strings.TrimSpace(sender.FirstName) + " " + strings.TrimSpace(sender.LastName)); full != "" {
		return full
	}
	if nick := strings.TrimSpace(sender.Nickname); nick != "" {
		return nick
	}
	if uname := strings.TrimSpace(sender.Username); uname != "" {
		return uname
	}
	if sender.ID != "" {
		return sender.ID
	}
	return fallbackID
}

// IsIgnoredPostType reports whether a Mattermost post type should be skipped as a
// system-generated or ephemeral message (preserving normal posts, slack_attachment webhooks, and custom_* plugins).
func IsIgnoredPostType(postType string) bool {
	t := strings.TrimSpace(postType)
	if model.IsSystemMessagePostType(t) {
		return true
	}
	switch t {
	case model.PostTypeAddBotTeamsChannels, model.PostTypeBurnOnRead:
		return true
	default:
		return false
	}
}

// IsFromWebhook reports whether post props indicate an incoming webhook message.
func IsFromWebhook(props map[string]any) bool {
	if len(props) == 0 {
		return false
	}
	return isTruthy(props["from_webhook"])
}

// WebhookOverrideUsername returns the webhook's override_username (preferring
// Mattermost's webhook_display_name over the generic literal "webhook") when present.
func WebhookOverrideUsername(props map[string]any) string {
	if !IsFromWebhook(props) {
		return ""
	}
	override := ""
	if s, ok := props["override_username"].(string); ok {
		override = strings.TrimSpace(s)
	}
	if override != "" && !strings.EqualFold(override, "webhook") {
		return override
	}
	if s, ok := props["webhook_display_name"].(string); ok {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			return trimmed
		}
	}
	return override
}

func formatAttachmentScalar(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(x)
	case json.Number:
		return strings.TrimSpace(x.String())
	case bool:
		return strconv.FormatBool(x)
	case int:
		return strconv.Itoa(x)
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case int64:
		return strconv.FormatInt(x, 10)
	case uint:
		return strconv.FormatUint(uint64(x), 10)
	case uint32:
		return strconv.FormatUint(uint64(x), 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case float32:
		return strconv.FormatFloat(float64(x), 'f', -1, 32)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		return ""
	}
}

func extractAttachmentText(props map[string]any, forDisplay bool) string {
	if len(props) == 0 {
		return ""
	}
	raw, ok := props["attachments"]
	if !ok || raw == nil {
		return ""
	}

	var parts []string
	appendPart := func(dst *[]string, v any) {
		if trimmed := formatAttachmentScalar(v); trimmed != "" {
			*dst = append(*dst, trimmed)
		}
	}
	appendField := func(dst *[]string, titleAny, valueAny any) {
		title := formatAttachmentScalar(titleAny)
		val := formatAttachmentScalar(valueAny)
		switch {
		case title != "" && val != "":
			*dst = append(*dst, title+": "+val)
		case val != "":
			*dst = append(*dst, val)
		case title != "":
			*dst = append(*dst, title)
		}
	}
	addAttachment := func(a *model.MessageAttachment) {
		if a == nil {
			return
		}
		var attParts []string
		appendPart(&attParts, a.Pretext)
		appendPart(&attParts, a.Title)
		appendPart(&attParts, a.Text)
		for _, f := range a.Fields {
			if f != nil {
				appendField(&attParts, f.Title, f.Value)
			}
		}
		if !forDisplay || len(attParts) == 0 {
			appendPart(&attParts, a.Fallback)
		}
		parts = append(parts, attParts...)
	}
	addMap := func(m map[string]any) {
		if len(m) == 0 {
			return
		}
		var attParts []string
		for _, key := range []string{"pretext", "title", "text"} {
			appendPart(&attParts, m[key])
		}
		switch fields := m["fields"].(type) {
		case []any:
			for _, f := range fields {
				switch fv := f.(type) {
				case map[string]any:
					appendField(&attParts, fv["title"], fv["value"])
				case model.StringInterface:
					appendField(&attParts, fv["title"], fv["value"])
				case *model.MessageAttachmentField:
					if fv != nil {
						appendField(&attParts, fv.Title, fv.Value)
					}
				case model.MessageAttachmentField:
					appendField(&attParts, fv.Title, fv.Value)
				}
			}
		case []map[string]any:
			for _, f := range fields {
				appendField(&attParts, f["title"], f["value"])
			}
		case []model.StringInterface:
			for _, f := range fields {
				appendField(&attParts, f["title"], f["value"])
			}
		case []*model.MessageAttachmentField:
			for _, f := range fields {
				if f != nil {
					appendField(&attParts, f.Title, f.Value)
				}
			}
		case []model.MessageAttachmentField:
			for _, f := range fields {
				appendField(&attParts, f.Title, f.Value)
			}
		}
		if !forDisplay || len(attParts) == 0 {
			appendPart(&attParts, m["fallback"])
		}
		parts = append(parts, attParts...)
	}

	switch atts := raw.(type) {
	case []*model.MessageAttachment:
		for _, a := range atts {
			addAttachment(a)
		}
	case []model.MessageAttachment:
		for i := range atts {
			addAttachment(&atts[i])
		}
	case []map[string]any:
		for _, m := range atts {
			addMap(m)
		}
	case []model.StringInterface:
		for _, m := range atts {
			addMap(m)
		}
	case []any:
		for _, item := range atts {
			switch a := item.(type) {
			case map[string]any:
				addMap(a)
			case model.StringInterface:
				addMap(a)
			case *model.MessageAttachment:
				addAttachment(a)
			case model.MessageAttachment:
				addAttachment(&a)
			}
		}
	case string:
		trimmed := strings.TrimSpace(atts)
		if strings.HasPrefix(trimmed, "[") {
			var decoded []map[string]any
			if err := json.Unmarshal([]byte(trimmed), &decoded); err == nil {
				for _, m := range decoded {
					addMap(m)
				}
			}
		}
	}

	return strings.Join(parts, "\n")
}

// ExtractAttachmentText extracts human-readable display text from Slack/Mattermost post attachments.
func ExtractAttachmentText(props map[string]any) string {
	return extractAttachmentText(props, true)
}

// EffectivePostText returns the post message combined with any Slack-style attachment body
// so attachment-only webhook alerts display properly in inbox cards and the detail drawer.
func EffectivePostText(post *model.Post) string {
	if post == nil {
		return ""
	}
	msg := strings.TrimSpace(post.Message)
	att := ExtractAttachmentText(post.Props)
	switch {
	case msg == "":
		return att
	case att == "":
		return post.Message
	case strings.Contains(msg, att):
		return post.Message
	default:
		return post.Message + "\n\n" + att
	}
}

// StripCodeOnly removes fenced and inline code blocks while keeping blockquote lines intact
// (used for webhook alerts that format notifications with Markdown ">" callouts).
func StripCodeOnly(text string) string {
	if text == "" {
		return ""
	}
	cleaned := fencedCodeRe.ReplaceAllString(text, " ")
	cleaned = inlineCodeRe.ReplaceAllString(cleaned, " ")
	return cleaned
}

// StripCodeAndQuotes removes fenced code blocks, inline code, and markdown quote lines
// before mention/broadcast/keyword matching.
func StripCodeAndQuotes(text string) string {
	if text == "" {
		return ""
	}
	cleaned := StripCodeOnly(text)
	cleaned = quoteLineRe.ReplaceAllString(cleaned, " ")
	return cleaned
}

// BuildDeepLinks builds (webURL, desktopURL) permalinks for a Mattermost post.
// Uses teamName, falling back to defaultTeamName (including for DMs and GMs so
// Mattermost's /<team>/pl/<post_id> permalink route works reliably instead of /_redirect/pl/).
func BuildDeepLinks(mmURL, postID, channelType, teamName, defaultTeamName string) (webURL string, desktopURL string) {
	raw := strings.TrimRight(strings.TrimSpace(mmURL), "/")
	parsed, err := url.Parse(raw)

	var scheme, hostAndPath string
	if err == nil && parsed.Host != "" {
		scheme = parsed.Scheme
		if scheme == "" {
			scheme = "https"
		}
		hostAndPath = strings.TrimRight(parsed.Host+parsed.Path, "/")
	} else {
		scheme = "https"
		hostAndPath = strings.TrimLeft(raw, "/")
	}

	team := strings.Trim(strings.TrimSpace(teamName), "/")
	if team == "" {
		team = strings.Trim(strings.TrimSpace(defaultTeamName), "/")
	}

	var path string
	if team != "" {
		path = "/" + team + "/pl/" + postID
	} else {
		path = "/_redirect/pl/" + postID
	}

	webURL = scheme + "://" + hostAndPath + path
	desktopURL = "mattermost://" + hostAndPath + path
	return webURL, desktopURL
}

// ReplyTargetRootID determines the Mattermost root_id to target when replying directly to an item.
// Returns item.RootID when non-empty; for channel threads without RootID returns the thread root post ID
// (from unit_key or latest_post_id); returns "" for flat DM/GM conversations.
func ReplyTargetRootID(item *store.Item) string {
	if item == nil {
		return ""
	}
	if r := strings.TrimSpace(item.RootID); r != "" {
		return r
	}
	if item.ChannelType == "D" || item.ChannelType == "G" {
		return ""
	}
	if after, ok := strings.CutPrefix(item.UnitKey, "thread:"); ok && strings.TrimSpace(after) != "" {
		return strings.TrimSpace(after)
	}
	if strings.HasPrefix(item.UnitKey, "dm:") {
		return ""
	}
	return strings.TrimSpace(item.LatestPostID)
}

// UnitKeyForPost derives a deterministic conversation unit key so replies fold into one card.
func UnitKeyForPost(post *model.Post, channelType, channelID string) string {
	if post == nil {
		return ""
	}
	if rootID := strings.TrimSpace(post.RootId); rootID != "" {
		return "thread:" + rootID
	}
	cid := strings.TrimSpace(post.ChannelId)
	if cid == "" {
		cid = strings.TrimSpace(channelID)
	}
	if channelType == "D" || channelType == "G" {
		return "dm:" + cid
	}
	return "thread:" + post.Id
}

func isMentionPrevChar(b byte) bool {
	return (b >= 'A' && b <= 'Z') ||
		(b >= 'a' && b <= 'z') ||
		(b >= '0' && b <= '9') ||
		b == '.' || b == '_' || b == '-'
}

func isMentionNextDisallowed(text string, end int) bool {
	if end >= len(text) {
		return false
	}
	b := text[end]
	if (b >= 'A' && b <= 'Z') ||
		(b >= 'a' && b <= 'z') ||
		(b >= '0' && b <= '9') ||
		b == '_' || b == '-' {
		return true
	}
	if b == '.' && end+1 < len(text) {
		b2 := text[end+1]
		if (b2 >= 'A' && b2 <= 'Z') ||
			(b2 >= 'a' && b2 <= 'z') ||
			(b2 >= '0' && b2 <= '9') ||
			b2 == '_' || b2 == '-' {
			return true
		}
	}
	return false
}

func isASCIIWordChar(b byte) bool {
	return (b >= 'A' && b <= 'Z') ||
		(b >= 'a' && b <= 'z') ||
		(b >= '0' && b <= '9') ||
		b == '_'
}

func findWithBoundary(text string, tokenRe *regexp.Regexp, check func(text string, start, end int) bool) bool {
	offset := 0
	for offset < len(text) {
		loc := tokenRe.FindStringIndex(text[offset:])
		if loc == nil {
			return false
		}
		start := offset + loc[0]
		end := offset + loc[1]
		if check(text, start, end) {
			return true
		}
		// Advance past start by at least 1 byte (or next UTF-8 rune) to catch overlapping occurrences.
		_, size := utf8.DecodeRuneInString(text[start:])
		if size <= 0 {
			size = 1
		}
		offset = start + size
	}
	return false
}

func mentionBoundaryCheck(text string, start, end int) bool {
	if start > 0 && isMentionPrevChar(text[start-1]) {
		return false
	}
	if isMentionNextDisallowed(text, end) {
		return false
	}
	return true
}

func asciiWordBoundaryCheck(text string, start, end int) bool {
	if start > 0 && isASCIIWordChar(text[start-1]) {
		return false
	}
	if end < len(text) && isASCIIWordChar(text[end]) {
		return false
	}
	return true
}

func matchesBroadcast(text string, allowSlackSyntax bool) bool {
	if findWithBoundary(text, broadcastTokenRe, mentionBoundaryCheck) {
		return true
	}
	return allowSlackSyntax && slackBroadcastTokenRe.MatchString(text)
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func cachedCaseInsensitiveLiteralRe(kw string) *regexp.Regexp {
	if cached, ok := keywordReCache.Load(kw); ok {
		return cached.(*regexp.Regexp)
	}
	compiled := regexp.MustCompile("(?i)" + regexp.QuoteMeta(kw))
	actual, _ := keywordReCache.LoadOrStore(kw, compiled)
	return actual.(*regexp.Regexp)
}

func matchesKeyword(cleanedText, keyword string) bool {
	kw := strings.TrimSpace(keyword)
	if kw == "" {
		return false
	}
	if strings.HasPrefix(kw, "@") {
		return findWithBoundary(cleanedText, cachedCaseInsensitiveLiteralRe(kw), mentionBoundaryCheck)
	}
	if isASCII(kw) && asciiKeywordRe.MatchString(kw) {
		return findWithBoundary(cleanedText, cachedCaseInsensitiveLiteralRe(kw), asciiWordBoundaryCheck)
	}
	return strings.Contains(strings.ToLower(cleanedText), strings.ToLower(kw))
}

func replyRuleActionRank(action string) int {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "task":
		return 0
	case "waiting":
		return 1
	case "snooze":
		return 2
	case "reply":
		return 3
	case "fyi":
		return 4
	case "done":
		return 5
	case "ignore":
		return 6
	default:
		return 99
	}
}

func matchesReplyKeyword(cleaned, cleanedLower, kw string) bool {
	if isASCII(kw) && asciiKeywordRe.MatchString(kw) {
		return findWithBoundary(cleaned, cachedCaseInsensitiveLiteralRe(kw), asciiWordBoundaryCheck)
	}
	return strings.Contains(cleanedLower, strings.ToLower(kw))
}

// MatchReplyRule checks a user's reply text against unified trigger rules
// (reply keywords, inline :shortcode:, or mapped common Unicode emoji symbols).
// Code blocks, inline code, and markdown quotes are stripped first.
// Rules are checked by action priority (task > waiting > snooze > reply > fyi > done > ignore),
// preserving configured slice order within equal priority.
func MatchReplyRule(text string, rules []config.EmojiRule) (rule config.EmojiRule, matchedToken string, ok bool) {
	if len(rules) == 0 || strings.TrimSpace(text) == "" {
		return config.EmojiRule{}, "", false
	}
	cleaned := StripCodeAndQuotes(text)
	if strings.TrimSpace(cleaned) == "" {
		return config.EmojiRule{}, "", false
	}
	cleanedLower := strings.ToLower(cleaned)

	ordered := make([]config.EmojiRule, len(rules))
	copy(ordered, rules)
	slices.SortStableFunc(ordered, func(a, b config.EmojiRule) int {
		return replyRuleActionRank(a.Action) - replyRuleActionRank(b.Action)
	})

	for _, cand := range ordered {
		for _, rawKW := range cand.ReplyKeywords {
			kw := strings.TrimSpace(rawKW)
			if kw == "" {
				continue
			}
			if matchesReplyKeyword(cleaned, cleanedLower, kw) {
				return cand, kw, true
			}
		}
		emoji := strings.ToLower(strings.Trim(strings.TrimSpace(cand.Emoji), ":"))
		if emoji != "" {
			shortcode := ":" + emoji + ":"
			if strings.Contains(cleanedLower, shortcode) {
				return cand, shortcode, true
			}
			if syms, exists := emojiUnicodeSymbols[emoji]; exists {
				for _, sym := range syms {
					if strings.Contains(cleaned, sym) {
						return cand, sym, true
					}
				}
			}
		}
	}
	return config.EmojiRule{}, "", false
}

func isPoliteClosing(text string, politeClosings []string) bool {
	if text == "" || strings.Contains(text, "?") || strings.Contains(text, "？") {
		return false
	}

	politeSet := make(map[string]struct{}, len(politeClosings))
	for _, p := range politeClosings {
		cleaned := strings.ToLower(strings.Trim(p, politeEdgePunct))
		if cleaned != "" {
			politeSet[cleaned] = struct{}{}
		}
	}
	if len(politeSet) == 0 {
		return false
	}

	norm := strings.ToLower(strings.Trim(text, politeEdgePunct))
	norm = strings.Join(strings.Fields(norm), " ")
	if norm == "" {
		return false
	}
	if _, ok := politeSet[norm]; ok {
		return true
	}

	if utf8.RuneCountInString(norm) <= 12 {
		phrases := make([]string, 0, len(politeSet))
		for p := range politeSet {
			phrases = append(phrases, p)
		}
		sort.Slice(phrases, func(i, j int) bool {
			ri := utf8.RuneCountInString(phrases[i])
			rj := utf8.RuneCountInString(phrases[j])
			if ri != rj {
				return ri > rj
			}
			return phrases[i] < phrases[j]
		})
		remaining := norm
		for _, phrase := range phrases {
			remaining = strings.ReplaceAll(remaining, phrase, " ")
		}
		remaining = politeInnerPunctRe.ReplaceAllString(remaining, "")
		if remaining == "" {
			return true
		}
	}

	return false
}

// ActionEngine is a pure, deterministic Mattermost detection and action-inbox state machine.
type ActionEngine struct {
	db            *store.DB
	settingsStore *config.SettingsStore
	mmURL         string
	meUserID      string
	meUsername    string
	meFirstName   string
	mentionRe     *regexp.Regexp

	mu              sync.RWMutex
	defaultTeamName string
}

// SetDefaultTeam sets the fallback team slug used for DM/GM permalink deep links.
func (e *ActionEngine) SetDefaultTeam(name string) {
	clean := strings.Trim(strings.TrimSpace(name), "/")
	e.mu.Lock()
	e.defaultTeamName = clean
	e.mu.Unlock()
}

// DefaultTeam returns the current fallback team slug.
func (e *ActionEngine) DefaultTeam() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.defaultTeamName
}

// New creates a new ActionEngine bound to db, settingsStore, and the authenticated user's identity.
func New(
	db *store.DB,
	settingsStore *config.SettingsStore,
	mmURL string,
	meUserID string,
	meUsername string,
	meFirstName string,
) *ActionEngine {
	cleanUser := strings.TrimSpace(meUsername)
	var mentionRe *regexp.Regexp
	if cleanUser != "" {
		mentionRe = regexp.MustCompile("(?i)@" + regexp.QuoteMeta(cleanUser))
	}
	return &ActionEngine{
		db:            db,
		settingsStore: settingsStore,
		mmURL:         strings.TrimRight(strings.TrimSpace(mmURL), "/"),
		meUserID:      strings.TrimSpace(meUserID),
		meUsername:    cleanUser,
		meFirstName:   strings.TrimSpace(meFirstName),
		mentionRe:     mentionRe,
	}
}

func (e *ActionEngine) matchesExplicitUsername(cleanedText string) bool {
	return e.mentionRe != nil && findWithBoundary(cleanedText, e.mentionRe, mentionBoundaryCheck)
}

func (e *ActionEngine) matchesKeywordOrFirstName(cleanedText string, keywords []string) bool {
	if e.meFirstName != "" && matchesKeyword(cleanedText, e.meFirstName) {
		return true
	}
	for _, kw := range keywords {
		if matchesKeyword(cleanedText, kw) {
			return true
		}
	}
	return false
}

func (e *ActionEngine) isSelfDM(channelType, channelName string) bool {
	return channelType == "D" && e.meUserID != "" && channelName == e.meUserID+"__"+e.meUserID
}

func (e *ActionEngine) displayChannelName(ch *store.Channel, sender *Sender) string {
	if ch == nil {
		return ""
	}
	display := strings.TrimSpace(ch.DisplayName)
	name := strings.TrimSpace(ch.Name)
	if ch.Type == "D" {
		if display != "" {
			return display
		}
		if sender != nil {
			if u := strings.TrimSpace(sender.Username); u != "" {
				return u
			}
			return strings.TrimSpace(senderDisplayName(sender, ""))
		}
		return name
	}
	if display != "" {
		return display
	}
	if name != "" {
		return name
	}
	return ch.ID
}

func applyReplyRuleAction(
	base *store.Item,
	existing *store.Item,
	rule config.EmojiRule,
	settings config.UserSettings,
	postCreateAt int64,
	now int64,
) bool {
	switch strings.ToLower(strings.TrimSpace(rule.Action)) {
	case "task":
		base.State = "task"
		base.NeedsReply = false
		base.WaitingOverdue = false
		base.SnoozeUntil = nil
		base.WaitingSince = nil
		base.UnreadCount = 0
	case "waiting":
		w := postCreateAt
		base.State = "waiting"
		base.NeedsReply = false
		base.WaitingSince = &w
		base.WaitingOverdue = false
		base.SnoozeUntil = nil
		base.UnreadCount = 0
	case "snooze":
		var prevState string
		if existing != nil && existing.State != "snoozed" && existing.State != "" {
			prevState = existing.State
		} else if existing != nil && existing.PrevState != "" && existing.PrevState != "snoozed" {
			prevState = existing.PrevState
		} else {
			prevState = "reply"
		}
		snoozeHours := rule.SnoozeHours
		if snoozeHours <= 0 {
			snoozeHours = settings.DefaultSnoozeHours
		}
		until := now + int64(snoozeHours)*msPerHour
		base.PrevState = prevState
		base.State = "snoozed"
		base.SnoozeUntil = &until
		base.WaitingOverdue = false
		base.WaitingSince = nil
		base.UnreadCount = 0
	case "done", "ignore":
		base.State = "done"
		base.NeedsReply = false
		base.WaitingOverdue = false
		base.UnreadCount = 0
		base.SnoozeUntil = nil
		base.WaitingSince = nil
	case "reply":
		base.State = "reply"
		base.NeedsReply = true
		base.WaitingOverdue = false
		base.SnoozeUntil = nil
		base.WaitingSince = nil
	case "fyi":
		base.State = "fyi"
		base.NeedsReply = false
		base.WaitingOverdue = false
		base.UnreadCount = 0
		base.SnoozeUntil = nil
		base.WaitingSince = nil
	default:
		return false
	}
	return true
}

// ProcessPost evaluates a Mattermost post against triage rules and updates the SQLite store.
// Returns the created/updated item, or (nil, nil) if no inbox state change occurred.
func (e *ActionEngine) ProcessPost(
	post *model.Post,
	channel *store.Channel,
	sender Sender,
	mentions []string,
	isEdit bool,
) (*store.Item, error) {
	return e.processPost(post, channel, sender, mentions, isEdit, false)
}

// BackfillPost evaluates a historical Mattermost post during manual/window backfill.
// To prevent replaying history from reopening done items or inflating unread_count, it skips
// any post that is already stored in messages OR is not newer than the existing item's last_activity_at.
func (e *ActionEngine) BackfillPost(
	post *model.Post,
	channel *store.Channel,
	sender Sender,
	mentions []string,
) (*store.Item, error) {
	return e.processPost(post, channel, sender, mentions, false, true)
}

func (e *ActionEngine) processPost(
	post *model.Post,
	channel *store.Channel,
	sender Sender,
	mentions []string,
	isEdit bool,
	isBackfill bool,
) (*store.Item, error) {
	if post == nil {
		return nil, nil
	}
	// Ignore system messages and deleted posts (keep slack_attachment webhooks and custom_* plugin posts).
	if IsIgnoredPostType(post.Type) || post.DeleteAt > 0 || post.Id == "" {
		return nil, nil
	}

	postID := post.Id
	rootID := post.RootId
	userID := post.UserId
	createAt := post.CreateAt
	if createAt == 0 {
		createAt = nowMs()
	}
	rawMessage := post.Message
	text := EffectivePostText(post)
	postFiles, postReactions := e.postFilesAndReactions(post)

	var fromBot, fromWebhook bool
	if post.Props != nil {
		fromBot = isTruthy(post.Props["from_bot"])
		fromWebhook = isTruthy(post.Props["from_webhook"])
	}

	ch := store.Channel{}
	if channel != nil {
		ch = *channel
	}
	channelID := post.ChannelId
	if channelID == "" {
		channelID = ch.ID
	}
	channelType := ch.Type
	channelNameRaw := ch.Name
	channelDisplayRaw := ch.DisplayName
	teamName := ch.TeamName

	// Self-DM is never an incoming trigger.
	if e.isSelfDM(channelType, channelNameRaw) {
		return nil, nil
	}

	unitKey := UnitKeyForPost(post, channelType, channelID)
	if isBackfill {
		seen, err := e.db.HasMessage(postID)
		if err != nil {
			return nil, err
		}
		if seen {
			return nil, nil
		}
		existing, err := e.db.GetItem(unitKey)
		if err != nil {
			return nil, err
		}
		if existing != nil && createAt <= existing.LastActivityAt {
			return nil, nil
		}
	}
	senderDisplay := senderDisplayName(&sender, userID)
	if override := WebhookOverrideUsername(post.Props); override != "" {
		senderDisplay = override
	}

	// Branch A: My own message -> track thread + unified reply rules (or auto-resolve reply).
	// Incoming webhooks created by my account carry my user_id + props.from_webhook=true and
	// must flow into Branch B as incoming notifications rather than self-replies.
	// Plugin/custom posts emitted under my user_id must not auto-close items, while /me still works.
	if userID == e.meUserID && !fromWebhook {
		if pt := strings.TrimSpace(post.Type); pt != "" && pt != model.PostTypeMe {
			return nil, nil
		}
		trackedRoot := rootID
		if trackedRoot == "" {
			trackedRoot = postID
		}
		if err := e.db.TouchTrackedThread(trackedRoot, channelID, createAt, 0); err != nil {
			return nil, err
		}

		existing, err := e.db.GetItem(unitKey)
		if err != nil {
			return nil, err
		}

		meName := senderDisplay
		if meName == "" {
			meName = e.meUsername
		}
		if meName == "" {
			meName = userID
		}

		if existing != nil {
			if err := e.db.AddMessage(store.Message{
				PostID:     postID,
				UnitKey:    unitKey,
				SenderID:   userID,
				SenderName: meName,
				Text:       text,
				CreateAt:   createAt,
				IsMe:       true,
				Files:      postFiles,
				Reactions:  postReactions,
			}); err != nil {
				return nil, err
			}
		}

		settings := e.settingsStore.Load()
		matchedRule, _, ruleMatched := MatchReplyRule(rawMessage, settings.EmojiRules)
		if ruleMatched {
			action := strings.ToLower(strings.TrimSpace(matchedRule.Action))
			now := nowMs()

			if existing != nil {
				if !isEdit && (existing.LatestPostID == postID || createAt < existing.LastActivityAt) {
					return nil, nil
				}

				base := *existing
				effectiveType := channelType
				if effectiveType == "" {
					effectiveType = existing.ChannelType
				}
				effectiveTeam := teamName
				if effectiveTeam == "" {
					effectiveTeam = existing.TeamName
				}
				webURL, desktopURL := BuildDeepLinks(e.mmURL, postID, effectiveType, effectiveTeam, e.DefaultTeam())

				lastActivity := existing.LastActivityAt
				if createAt > lastActivity {
					lastActivity = createAt
				}
				base.LatestPostID = postID
				base.Preview = makePostPreview(text, postFiles, post.FileIds, defaultPreviewLimit)
				base.LastActivityAt = lastActivity
				base.WebURL = webURL
				base.DesktopURL = desktopURL
				if base.RootID == "" && rootID != "" {
					base.RootID = rootID
				}
				if matchedRule.Tag != "" {
					base.Tag = matchedRule.Tag
				}
				if matchedRule.Priority == "high" {
					base.Priority = "high"
				}

				if !applyReplyRuleAction(&base, existing, matchedRule, settings, createAt, now) {
					return nil, nil
				}
				base.UpdatedAt = now
				return e.db.UpsertItem(base)
			}

			// Do not create brand-new done/ignore cards for untracked threads.
			if action == "done" || action == "ignore" {
				return nil, nil
			}
			canCreate := rootID != "" ||
				channelType == "D" || channelType == "G" ||
				(settings.TrackOutgoingWaiting && action == "waiting")
			if !canCreate {
				return nil, nil
			}

			webURL, desktopURL := BuildDeepLinks(e.mmURL, postID, channelType, teamName, e.DefaultTeam())
			displayChannel := e.displayChannelName(&ch, nil)
			priority := "normal"
			if matchedRule.Priority == "high" {
				priority = "high"
			}

			base := store.Item{
				UnitKey:        unitKey,
				State:          "reply",
				PrevState:      "reply",
				NeedsReply:     false,
				WaitingOverdue: false,
				Priority:       priority,
				Tag:            matchedRule.Tag,
				TriggerKind:    "reply_rule",
				ChannelID:      channelID,
				ChannelName:    displayChannel,
				ChannelType:    channelType,
				TeamName:       teamName,
				RootID:         rootID,
				LatestPostID:   postID,
				SenderID:       userID,
				SenderName:     meName,
				Preview:        makePostPreview(text, postFiles, post.FileIds, defaultPreviewLimit),
				UnreadCount:    0,
				TriggerAt:      createAt,
				LastActivityAt: createAt,
				DesktopURL:     desktopURL,
				WebURL:         webURL,
				UpdatedAt:      now,
			}
			if !applyReplyRuleAction(&base, nil, matchedRule, settings, createAt, now) {
				return nil, nil
			}
			saved, err := e.db.UpsertItem(base)
			if err != nil {
				return nil, err
			}
			if err := e.db.AddMessage(store.Message{
				PostID:     postID,
				UnitKey:    unitKey,
				SenderID:   userID,
				SenderName: meName,
				Text:       text,
				CreateAt:   createAt,
				IsMe:       true,
				Files:      postFiles,
				Reactions:  postReactions,
			}); err != nil {
				return nil, err
			}
			return saved, nil
		}

		// No reply rule matched -> preserve existing auto-resolve behavior.
		if existing == nil {
			return nil, nil
		}
		if createAt < existing.LastActivityAt {
			return nil, nil
		}

		lastActivity := existing.LastActivityAt
		if createAt > lastActivity {
			lastActivity = createAt
		}

		if existing.State == "reply" {
			return e.db.UpdateItem(unitKey, map[string]any{
				"state":            "done",
				"needs_reply":      false,
				"unread_count":     0,
				"last_activity_at": lastActivity,
			})
		}
		if existing.State == "task" {
			if existing.NeedsReply {
				return e.db.UpdateItem(unitKey, map[string]any{
					"needs_reply":      false,
					"unread_count":     0,
					"last_activity_at": lastActivity,
				})
			}
			return nil, nil
		}
		if existing.State == "snoozed" {
			if existing.PrevState == "task" {
				return e.db.UpdateItem(unitKey, map[string]any{
					"state":            "task",
					"needs_reply":      false,
					"snooze_until":     nil,
					"unread_count":     0,
					"last_activity_at": lastActivity,
				})
			}
			return e.db.UpdateItem(unitKey, map[string]any{
				"state":            "done",
				"needs_reply":      false,
				"snooze_until":     nil,
				"unread_count":     0,
				"last_activity_at": lastActivity,
			})
		}
		return nil, nil
	}

	// Branch B: Incoming message from someone else.
	settings := e.settingsStore.Load()
	senderUsername := sender.Username

	vipUsers := make(map[string]struct{}, len(settings.VIPUsers))
	for _, u := range settings.VIPUsers {
		if t := strings.ToLower(strings.TrimLeft(strings.TrimSpace(u), "@")); t != "" {
			vipUsers[t] = struct{}{}
		}
	}
	vipChannels := make(map[string]struct{}, len(settings.VIPChannels))
	for _, c := range settings.VIPChannels {
		if t := strings.ToLower(strings.TrimLeft(strings.TrimSpace(c), "#")); t != "" {
			vipChannels[t] = struct{}{}
		}
	}
	mutedChannels := make(map[string]struct{}, len(settings.MutedChannels))
	for _, c := range settings.MutedChannels {
		if t := strings.ToLower(strings.TrimLeft(strings.TrimSpace(c), "#")); t != "" {
			mutedChannels[t] = struct{}{}
		}
	}
	mutedUsers := make(map[string]struct{}, len(settings.MutedUsers))
	for _, u := range settings.MutedUsers {
		if t := strings.ToLower(strings.TrimLeft(strings.TrimSpace(u), "@")); t != "" {
			mutedUsers[t] = struct{}{}
		}
	}

	// Muted users suppress 1:1 DMs only; channel direct @mentions remain captured.
	// For incoming webhooks, match muted_users against the webhook's override/display name
	// rather than the human creator's user_id.
	if channelType == "D" && len(mutedUsers) > 0 {
		if fromWebhook {
			if whName := strings.ToLower(strings.TrimLeft(strings.TrimSpace(WebhookOverrideUsername(post.Props)), "@")); whName != "" {
				if _, muted := mutedUsers[whName]; muted {
					return nil, nil
				}
			}
		} else {
			normSenderUser := strings.ToLower(strings.TrimLeft(strings.TrimSpace(senderUsername), "@"))
			normUserID := strings.ToLower(strings.TrimSpace(userID))
			normSenderID := strings.ToLower(strings.TrimSpace(sender.ID))
			if _, muted := mutedUsers[normSenderUser]; muted {
				return nil, nil
			}
			if _, muted := mutedUsers[normUserID]; muted {
				return nil, nil
			}
			if normSenderID != "" {
				if _, muted := mutedUsers[normSenderID]; muted {
					return nil, nil
				}
			}
		}
	}

	// Incoming webhooks carry the human creator's user_id; do NOT inherit the creator's VIP status.
	// Match vip_users against the webhook's override/display name instead.
	var isVIPSender bool
	if fromWebhook {
		if whName := strings.ToLower(strings.TrimLeft(strings.TrimSpace(WebhookOverrideUsername(post.Props)), "@")); whName != "" {
			_, isVIPSender = vipUsers[whName]
		}
	} else {
		_, vipByUser := vipUsers[strings.ToLower(senderUsername)]
		_, vipByID := vipUsers[strings.ToLower(userID)]
		isVIPSender = vipByUser || vipByID
	}

	isVIPChannel := false
	isMutedChannel := false
	for _, tok := range []string{channelID, channelNameRaw, channelDisplayRaw} {
		low := strings.ToLower(strings.TrimLeft(strings.TrimSpace(tok), "#"))
		if low == "" {
			continue
		}
		if _, ok := vipChannels[low]; ok {
			isVIPChannel = true
		}
		if _, ok := mutedChannels[low]; ok {
			isMutedChannel = true
		}
	}

	isBot := fromBot || fromWebhook || sender.IsBot
	attachmentText := extractAttachmentText(post.Props, false)

	// Broadcast detection allows ">" blockquotes for webhooks (alert callouts) and self-delimited
	// Slack <!channel>/<!here>/<!everyone> tokens for bots/webhooks or attachment payloads.
	broadcastStrip := StripCodeAndQuotes
	if fromWebhook {
		broadcastStrip = StripCodeOnly
	}
	cleanedForBroadcast := broadcastStrip(rawMessage)
	cleanedAttForBroadcast := broadcastStrip(attachmentText)
	hasBroadcast := matchesBroadcast(cleanedForBroadcast, isBot) || matchesBroadcast(cleanedAttForBroadcast, true)
	rawHadBroadcast := matchesBroadcast(rawMessage, isBot) || matchesBroadcast(attachmentText, true)

	// Direct @mention / keyword detection ALWAYS strips code AND ">" quotes on both message and
	// attachments so quoted comments (e.g. GitHub/Jira webhook echoing "> @me") never bypass ignore_bots.
	cleanedForMention := StripCodeAndQuotes(rawMessage)
	cleanedAttForMention := StripCodeAndQuotes(attachmentText)
	hasExplicitMention := e.matchesExplicitUsername(cleanedForMention) || e.matchesExplicitUsername(cleanedAttForMention)
	rawHadExplicitMention := e.matchesExplicitUsername(rawMessage) || e.matchesExplicitUsername(attachmentText)
	hasDirectTextMention := hasExplicitMention ||
		e.matchesKeywordOrFirstName(cleanedForMention, settings.Keywords) ||
		e.matchesKeywordOrFirstName(cleanedAttForMention, settings.Keywords)
	rawHadDirectMention := rawHadExplicitMention ||
		e.matchesKeywordOrFirstName(rawMessage, settings.Keywords) ||
		e.matchesKeywordOrFirstName(attachmentText, settings.Keywords)
	inServerMentions := e.meUserID != "" && slices.Contains(mentions, e.meUserID)

	// Mattermost WS `mentions` includes all channel members on @all/@channel/@here (including
	// inside webhook/bot attachments) and may also fire on tokens inside code/quotes. Only trust
	// server `mentions` as a direct mention when neither a broadcast token nor a stripped
	// code/quote mention caused it.
	isDirectMention := hasDirectTextMention || (inServerMentions &&
		!hasBroadcast &&
		!rawHadBroadcast &&
		!rawHadDirectMention)

	if isBot && settings.IgnoreBots && !hasExplicitMention && !isVIPChannel && !isVIPSender {
		return nil, nil
	}

	// Muted channels allow ONLY explicit human @<me_username> mentions.
	if isMutedChannel && (isBot || !hasExplicitMention) {
		return nil, nil
	}

	existing, err := e.db.GetItem(unitKey)
	if err != nil {
		return nil, err
	}

	var triggerKind, desiredState string

	// Priority 1: Direct Message / Group Message.
	if channelType == "D" || channelType == "G" {
		if channelType == "D" {
			triggerKind = "dm"
		} else {
			triggerKind = "gm"
		}
		desiredState = "reply"
	} else if isDirectMention {
		// Priority 2: Direct @mention / keyword (also works on post_edited).
		triggerKind = "mention"
		desiredState = "reply"
	} else if rootID != "" {
		// Priority 3: Tracked thread reply after my last post.
		tracked, err := e.db.GetTrackedThread(rootID)
		if err != nil {
			return nil, err
		}
		if tracked != nil && createAt > tracked.MyLastPostAt {
			if err := e.db.TouchTrackedThread(rootID, channelID, 0, createAt); err != nil {
				return nil, err
			}
			// Never suppress brief confirmations ("ok", "好的", "👍") when we are actively
			// waiting for a reply (state == "waiting") or already in reply state.
			if isPoliteClosing(rawMessage, settings.PoliteClosings) &&
				(existing == nil || (existing.State != "reply" && existing.State != "waiting")) {
				if existing != nil {
					if err := e.db.AddMessage(store.Message{
						PostID:     postID,
						UnitKey:    unitKey,
						SenderID:   userID,
						SenderName: senderDisplay,
						Text:       text,
						CreateAt:   createAt,
						IsMe:       false,
						Files:      postFiles,
						Reactions:  postReactions,
					}); err != nil {
						return nil, err
					}
				}
				return nil, nil
			}
			triggerKind = "thread"
			desiredState = "reply"
		}
	}

	// Priority 4: Channel broadcast (@all / @channel / @here).
	if triggerKind == "" && hasBroadcast {
		triggerKind = "broadcast"
		if isVIPSender || isVIPChannel {
			desiredState = "reply"
		} else {
			desiredState = "fyi"
		}
	}

	if triggerKind == "" || desiredState == "" {
		return nil, nil
	}

	// Idempotent replay & out-of-order guard for non-edit posts on an existing item.
	if existing != nil && !isEdit {
		if existing.LatestPostID == postID || createAt < existing.LastActivityAt {
			if err := e.db.AddMessage(store.Message{
				PostID:     postID,
				UnitKey:    unitKey,
				SenderID:   userID,
				SenderName: senderDisplay,
				Text:       text,
				CreateAt:   createAt,
				IsMe:       false,
				Files:      postFiles,
				Reactions:  postReactions,
			}); err != nil {
				return nil, err
			}
			return nil, nil
		}
	}

	priority := "normal"
	if isVIPSender || isVIPChannel || (existing != nil && existing.Priority == "high") {
		priority = "high"
	}

	webURL, desktopURL := BuildDeepLinks(e.mmURL, postID, channelType, teamName, e.DefaultTeam())
	displayChannel := e.displayChannelName(&ch, &sender)
	preview := makePostPreview(text, postFiles, post.FileIds, defaultPreviewLimit)

	var (
		newState         string
		prevState        string
		needsReply       bool
		waitingOverdue   bool
		unreadCount      int
		triggerAt        int64
		lastActivityAt   int64
		snoozeUntil      *int64
		waitingSince     *int64
		dueAt            *int64
		finalTriggerKind string
		title            string
		note             string
		tag              string
	)

	if existing == nil {
		newState = desiredState
		prevState = newState
		needsReply = desiredState == "reply"
		unreadCount = 1
		triggerAt = createAt
		lastActivityAt = createAt
		finalTriggerKind = triggerKind
	} else {
		title = existing.Title
		note = existing.Note
		tag = existing.Tag
		prevState = existing.PrevState
		if prevState == "" {
			prevState = "reply"
		}
		snoozeUntil = existing.SnoozeUntil
		waitingSince = existing.WaitingSince
		dueAt = existing.DueAt
		waitingOverdue = existing.WaitingOverdue
		if existing.State == "task" {
			finalTriggerKind = existing.TriggerKind
		} else {
			finalTriggerKind = triggerKind
		}

		if desiredState == "reply" {
			if existing.State == "task" {
				newState = "task"
				needsReply = true
			} else {
				newState = "reply"
				needsReply = true
				waitingOverdue = false
				snoozeUntil = nil
				waitingSince = nil
			}
		} else {
			// Never downgrade reply/task/waiting/snoozed to fyi.
			switch existing.State {
			case "reply", "task", "waiting", "snoozed":
				newState = existing.State
				needsReply = existing.NeedsReply
			default:
				newState = "fyi"
				needsReply = false
			}
		}

		if isEdit && existing.LatestPostID == postID {
			if existing.UnreadCount < 1 {
				unreadCount = 1
			} else {
				unreadCount = existing.UnreadCount
			}
		} else if existing.State == "done" {
			unreadCount = 1
		} else {
			unreadCount = existing.UnreadCount + 1
		}

		// Refresh trigger_at when reopening or when needs_reply flips from false -> true.
		if desiredState == "reply" && (existing.State == "done" ||
			existing.State == "waiting" ||
			existing.State == "snoozed" ||
			existing.State == "fyi" ||
			!existing.NeedsReply) {
			triggerAt = createAt
		} else {
			triggerAt = existing.TriggerAt
		}

		lastActivityAt = existing.LastActivityAt
		if createAt > lastActivityAt {
			lastActivityAt = createAt
		}
	}

	item := store.Item{
		UnitKey:        unitKey,
		State:          newState,
		PrevState:      prevState,
		NeedsReply:     needsReply,
		WaitingOverdue: waitingOverdue,
		Priority:       priority,
		Tag:            tag,
		Title:          title,
		Note:           note,
		TriggerKind:    finalTriggerKind,
		ChannelID:      channelID,
		ChannelName:    displayChannel,
		ChannelType:    channelType,
		TeamName:       teamName,
		RootID:         rootID,
		LatestPostID:   postID,
		SenderID:       userID,
		SenderName:     senderDisplay,
		Preview:        preview,
		UnreadCount:    unreadCount,
		TriggerAt:      triggerAt,
		LastActivityAt: lastActivityAt,
		SnoozeUntil:    snoozeUntil,
		WaitingSince:   waitingSince,
		DueAt:          dueAt,
		DesktopURL:     desktopURL,
		WebURL:         webURL,
	}

	saved, err := e.db.UpsertItem(item)
	if err != nil {
		return nil, err
	}
	if err := e.db.AddMessage(store.Message{
		PostID:     postID,
		UnitKey:    unitKey,
		SenderID:   userID,
		SenderName: senderDisplay,
		Text:       text,
		CreateAt:   createAt,
		IsMe:       false,
		Files:      postFiles,
		Reactions:  postReactions,
	}); err != nil {
		return nil, err
	}
	return saved, nil
}

// ProcessReaction applies a user-configured emoji reaction rule to an existing or newly captured post.
// Pass nowMs == 0 to use the current time.
func (e *ActionEngine) ProcessReaction(
	reaction *model.Reaction,
	post *model.Post,
	channel *store.Channel,
	sender *Sender,
	removed bool,
	nowMsOverride int64,
) (*store.Item, error) {
	if removed || reaction == nil {
		return nil, nil
	}
	if reaction.UserId != e.meUserID {
		return nil, nil
	}

	emojiName := strings.ToLower(strings.Trim(strings.TrimSpace(reaction.EmojiName), ":"))
	if emojiName == "" {
		return nil, nil
	}

	settings := e.settingsStore.Load()
	var matchedRule *config.EmojiRule
	for i := range settings.EmojiRules {
		cand := settings.EmojiRules[i]
		candEmoji := strings.ToLower(strings.Trim(strings.TrimSpace(cand.Emoji), ":"))
		if candEmoji == "" {
			continue
		}
		if candEmoji == emojiName {
			matchedRule = &cand
			break
		}
	}
	if matchedRule == nil {
		return nil, nil
	}

	now := nowMsOverride
	if now <= 0 {
		now = nowMs()
	}

	var ch store.Channel
	if channel != nil {
		ch = *channel
	}
	channelType := ch.Type

	var (
		postID    string
		channelID string
		unitKey   string
		existing  *store.Item
		err       error
	)

	if post != nil {
		postID = post.Id
		if postID == "" {
			postID = reaction.PostId
		}
		channelID = post.ChannelId
		if channelID == "" {
			channelID = ch.ID
		}
		unitKey = UnitKeyForPost(post, channelType, channelID)
		existing, err = e.db.GetItem(unitKey)
		if err != nil {
			return nil, err
		}
	} else {
		postID = reaction.PostId
		if postID == "" {
			return nil, nil
		}
		existing, err = e.db.GetItem("thread:" + postID)
		if err != nil || existing == nil {
			return nil, err
		}
		unitKey = existing.UnitKey
		channelID = existing.ChannelID
		channelType = existing.ChannelType
	}

	postFiles, postReactions := e.postFilesAndReactions(post)

	var base store.Item
	if existing == nil {
		createAt := post.CreateAt
		if createAt == 0 {
			createAt = now
		}
		postUserID := post.UserId
		teamName := ch.TeamName
		text := EffectivePostText(post)
		senderDisplay := senderDisplayName(sender, postUserID)
		if override := WebhookOverrideUsername(post.Props); override != "" {
			senderDisplay = override
		}
		webURL, desktopURL := BuildDeepLinks(e.mmURL, postID, channelType, teamName, e.DefaultTeam())

		base = store.Item{
			UnitKey:        unitKey,
			State:          "reply",
			PrevState:      "reply",
			NeedsReply:     false,
			WaitingOverdue: false,
			Priority:       "normal",
			TriggerKind:    "emoji",
			ChannelID:      channelID,
			ChannelName:    e.displayChannelName(&ch, sender),
			ChannelType:    channelType,
			TeamName:       teamName,
			RootID:         post.RootId,
			LatestPostID:   postID,
			SenderID:       postUserID,
			SenderName:     senderDisplay,
			Preview:        makePostPreview(text, postFiles, post.FileIds, defaultPreviewLimit),
			UnreadCount:    1,
			TriggerAt:      createAt,
			LastActivityAt: createAt,
			DesktopURL:     desktopURL,
			WebURL:         webURL,
		}
	} else {
		base = *existing
	}

	if matchedRule.Tag != "" {
		base.Tag = matchedRule.Tag
	}
	if matchedRule.Priority == "high" {
		base.Priority = "high"
	} else if existing == nil && matchedRule.Priority != "" {
		base.Priority = matchedRule.Priority
	}

	switch matchedRule.Action {
	case "task":
		base.State = "task"
		// Preserve needs_reply when upgrading an existing item to a task.
		if existing != nil {
			base.NeedsReply = existing.NeedsReply
		} else {
			base.NeedsReply = false
		}
		base.WaitingOverdue = false
		base.SnoozeUntil = nil
		base.WaitingSince = nil
	case "done", "ignore":
		base.State = "done"
		base.NeedsReply = false
		base.WaitingOverdue = false
		base.UnreadCount = 0
		base.SnoozeUntil = nil
		base.WaitingSince = nil
	case "waiting":
		w := now
		base.State = "waiting"
		base.NeedsReply = false
		base.WaitingSince = &w
		base.WaitingOverdue = false
		base.SnoozeUntil = nil
	case "snooze":
		var prevState string
		if existing != nil && existing.State != "snoozed" {
			prevState = existing.State
		} else if existing != nil && existing.PrevState != "" {
			prevState = existing.PrevState
		} else {
			prevState = "reply"
		}
		snoozeHours := matchedRule.SnoozeHours
		if snoozeHours <= 0 {
			snoozeHours = settings.DefaultSnoozeHours
		}
		until := now + int64(snoozeHours)*msPerHour
		base.PrevState = prevState
		base.State = "snoozed"
		base.SnoozeUntil = &until
		base.WaitingOverdue = false
	case "reply":
		base.State = "reply"
		base.NeedsReply = true
		base.WaitingOverdue = false
		base.SnoozeUntil = nil
		base.WaitingSince = nil
	case "fyi":
		base.State = "fyi"
		base.NeedsReply = false
		base.WaitingOverdue = false
		base.SnoozeUntil = nil
		base.WaitingSince = nil
	default:
		return nil, nil
	}

	base.UpdatedAt = now
	saved, err := e.db.UpsertItem(base)
	if err != nil {
		return nil, err
	}

	if post != nil {
		postUserID := post.UserId
		msgPostID := post.Id
		if msgPostID == "" {
			msgPostID = postID
		}
		createAt := post.CreateAt
		if createAt == 0 {
			createAt = now
		}
		msgSenderName := senderDisplayName(sender, postUserID)
		if override := WebhookOverrideUsername(post.Props); override != "" {
			msgSenderName = override
		}
		if err := e.db.AddMessage(store.Message{
			PostID:     msgPostID,
			UnitKey:    unitKey,
			SenderID:   postUserID,
			SenderName: msgSenderName,
			Text:       EffectivePostText(post),
			CreateAt:   createAt,
			IsMe:       postUserID == e.meUserID && !IsFromWebhook(post.Props),
			Files:      postFiles,
			Reactions:  postReactions,
		}); err != nil {
			return nil, err
		}
	}

	return saved, nil
}

// RunMaintenanceTick wakes due snoozes, marks overdue waiting items, and auto-archives old FYI items.
func (e *ActionEngine) RunMaintenanceTick(now int64) (int, error) {
	settings := e.settingsStore.Load()
	changed := 0

	dueSnoozes, err := e.db.ListDueSnoozes(now)
	if err != nil {
		return changed, err
	}
	for _, item := range dueSnoozes {
		target := item.PrevState
		if target == "" || target == "snoozed" || !store.IsValidState(target) {
			target = "reply"
		}
		patch := map[string]any{
			"state":        target,
			"snooze_until": nil,
			"updated_at":   now,
		}
		if target == "reply" {
			patch["needs_reply"] = true
		} else if target == "waiting" && item.WaitingSince == nil {
			patch["waiting_since"] = now
		}
		if _, err := e.db.UpdateItem(item.UnitKey, patch); err != nil {
			return changed, err
		}
		changed++
	}

	waitingCutoff := now - int64(settings.WaitingTimeoutHours)*msPerHour
	n, err := e.db.MarkOverdueWaiting(waitingCutoff)
	if err != nil {
		return changed, err
	}
	changed += n

	fyiCutoff := now - int64(settings.FYIAutoArchiveDays)*msPerDay
	n, err = e.db.AutoArchiveOldFYI(fyiCutoff)
	if err != nil {
		return changed, err
	}
	changed += n

	if settings.DoneRetentionDays > 0 {
		doneCutoff := now - int64(settings.DoneRetentionDays)*msPerDay
		n, err = e.db.PurgeOldDone(doneCutoff)
		if err != nil {
			return changed, err
		}
		changed += n
	}

	return changed, nil
}
