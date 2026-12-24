package config

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const (
	DefaultHost                 = "127.0.0.1"
	DefaultPort                 = 8787
	DefaultWaitingTimeoutHrs    = 24
	DefaultFYIAutoArchiveDays   = 3
	DefaultSnoozeHrs            = 4
	DefaultInitialLookbackHours = 72
	DefaultDoneRetentionDays    = 30

	UserAliasesFilename = "user_aliases.txt"

	maxWaitingTimeoutHrs    = 24 * 90 // 2160
	maxFYIAutoArchiveDays   = 365
	maxSnoozeHrs            = 24 * 30 // 720
	maxInitialLookbackHours = 720
	maxDoneRetentionDays    = 3650
	maxUserAliasesBytes     = 2 << 20 // 2 MiB
)

var (
	ValidEmojiActions = []string{
		"task",
		"done",
		"waiting",
		"snooze",
		"reply",
		"fyi",
		"ignore",
	}
	ValidPriorities = []string{"normal", "high"}
	ValidLanguages  = []string{"", "ja", "en", "zh"}

	DefaultPoliteClosings = []string{
		"ok",
		"okay",
		"thx",
		"thanks",
		"ty",
		"got it",
		"roger",
		"lgtm",
		"np",
		"好的",
		"收到",
		"谢谢",
		"感谢",
		"明白",
		"了解",
		"知道了",
		"没问题",
		"👍",
		"👌",
		"🙏",
	}

	emojiNameRe = regexp.MustCompile(`^[a-z0-9_+-]+$`)
)

// LoadDotEnv parses simple KEY=VALUE .env files without overwriting
// already-set OS environment variables. Missing files are ignored.
// When called with no paths, it checks ./.env and <exeDir>/.env.
func LoadDotEnv(paths ...string) error {
	if len(paths) == 0 {
		paths = defaultDotEnvPaths()
	}
	seen := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			abs = filepath.Clean(p)
		}
		if _, dup := seen[abs]; dup {
			continue
		}
		seen[abs] = struct{}{}

		if err := loadSingleDotEnv(p); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
	}
	return nil
}

func defaultDotEnvPaths() []string {
	var paths []string
	paths = append(paths, ".env")
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		if !isTempBuildDir(exeDir) {
			paths = append(paths, filepath.Join(exeDir, ".env"))
		}
	}
	return paths
}

func loadSingleDotEnv(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	firstLine := true
	for scanner.Scan() {
		line := scanner.Text()
		if firstLine {
			line = strings.TrimPrefix(line, "\uFEFF")
			firstLine = false
		}
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:idx])
		if key == "" {
			continue
		}
		val := parseDotEnvValue(line[idx+1:])
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, val)
		}
	}
	return scanner.Err()
}

func parseDotEnvValue(raw string) string {
	val := strings.TrimSpace(raw)
	if len(val) >= 2 {
		if val[0] == '"' && val[len(val)-1] == '"' {
			inner := val[1 : len(val)-1]
			var b strings.Builder
			b.Grow(len(inner))
			for i := 0; i < len(inner); i++ {
				if inner[i] == '\\' && i+1 < len(inner) {
					i++
					switch inner[i] {
					case 'n':
						b.WriteByte('\n')
					case 'r':
						b.WriteByte('\r')
					case 't':
						b.WriteByte('\t')
					case '"':
						b.WriteByte('"')
					case '\\':
						b.WriteByte('\\')
					default:
						b.WriteByte('\\')
						b.WriteByte(inner[i])
					}
					continue
				}
				b.WriteByte(inner[i])
			}
			return b.String()
		}
		if val[0] == '\'' && val[len(val)-1] == '\'' {
			return val[1 : len(val)-1]
		}
	}
	// Strip inline comment preceded by whitespace for unquoted values.
	for i := 0; i < len(val); i++ {
		if val[i] == '#' && i > 0 && (val[i-1] == ' ' || val[i-1] == '\t') {
			val = strings.TrimSpace(val[:i])
			break
		}
	}
	return val
}

func parseBoolEnv(raw string, exists bool, defaultVal bool) bool {
	if !exists || strings.TrimSpace(raw) == "" {
		return defaultVal
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

func isTempBuildDir(dir string) bool {
	clean := filepath.Clean(dir)
	tmp := filepath.Clean(os.TempDir())
	if strings.HasPrefix(clean, tmp+string(filepath.Separator)) || clean == tmp {
		return true
	}
	return strings.Contains(clean, "go-build")
}

func defaultDataDir() string {
	if _, err := os.Stat("data"); err == nil {
		return "./data"
	}
	if _, err := os.Stat("go.mod"); err == nil {
		return "./data"
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		if !isTempBuildDir(exeDir) {
			return filepath.Join(exeDir, "data")
		}
	}
	return "./data"
}

// EnvConfig holds process configuration parsed from environment variables.
type EnvConfig struct {
	MMURL        string
	MMToken      string
	DataDir      string
	Host         string
	Port         int
	PortExplicit bool
	DemoMode     bool
	VerifySSL    bool
}

func redactSecret(s string) string {
	if s == "" {
		return ""
	}
	return "[REDACTED]"
}

// String redacts MMToken so logs never expose credentials.
func (c EnvConfig) String() string {
	return fmt.Sprintf(
		"EnvConfig{MMURL:%q MMToken:%q DataDir:%q Host:%q Port:%d PortExplicit:%t DemoMode:%t VerifySSL:%t}",
		c.MMURL, redactSecret(c.MMToken), c.DataDir, c.Host, c.Port, c.PortExplicit, c.DemoMode, c.VerifySSL,
	)
}

// GoString redacts MMToken for %#v formatting.
func (c EnvConfig) GoString() string {
	return c.String()
}

// LoadEnv reads configuration from process environment variables.
func LoadEnv() EnvConfig {
	mmURL := strings.TrimRight(strings.TrimSpace(os.Getenv("MM_URL")), "/")
	mmToken := strings.TrimSpace(os.Getenv("MM_TOKEN"))

	dataDir := strings.TrimSpace(os.Getenv("MM_DATA_DIR"))
	if dataDir == "" {
		dataDir = defaultDataDir()
	}

	host := strings.TrimSpace(os.Getenv("MM_HOST"))
	if host == "" {
		host = DefaultHost
	}

	port := DefaultPort
	portExplicit := false
	if portRaw := strings.TrimSpace(os.Getenv("MM_PORT")); portRaw != "" {
		if parsed, err := strconv.Atoi(portRaw); err == nil && parsed >= 0 && parsed <= 65535 {
			port = parsed
			portExplicit = true
		}
	}

	demoRaw, demoExists := os.LookupEnv("MM_DEMO")
	verifyRaw, verifyExists := os.LookupEnv("MM_VERIFY_SSL")

	return EnvConfig{
		MMURL:        mmURL,
		MMToken:      mmToken,
		DataDir:      dataDir,
		Host:         host,
		Port:         port,
		PortExplicit: portExplicit,
		DemoMode:     parseBoolEnv(demoRaw, demoExists, false),
		VerifySSL:    parseBoolEnv(verifyRaw, verifyExists, true),
	}
}

// ConnectionFile is persisted atomically in <data_dir>/connection.json (0600).
type ConnectionFile struct {
	MMURL     string `json:"mm_url"`
	MMToken   string `json:"mm_token"`
	VerifySSL *bool  `json:"verify_ssl,omitempty"`
}

func (c ConnectionFile) String() string {
	var verify any
	if c.VerifySSL != nil {
		verify = *c.VerifySSL
	}
	return fmt.Sprintf("ConnectionFile{MMURL:%q MMToken:%q VerifySSL:%v}", c.MMURL, redactSecret(c.MMToken), verify)
}

func (c ConnectionFile) GoString() string {
	return c.String()
}

// ResolvedConnection is the effective Mattermost connection (UI settings override env).
type ResolvedConnection struct {
	MMURL     string
	MMToken   string
	VerifySSL bool
	Source    string // "settings", "env", or "none"
}

func (r ResolvedConnection) IsConfigured() bool {
	return r.MMURL != "" && r.MMToken != ""
}

func (r ResolvedConnection) String() string {
	return fmt.Sprintf(
		"ResolvedConnection{MMURL:%q MMToken:%q VerifySSL:%t Source:%q}",
		r.MMURL, redactSecret(r.MMToken), r.VerifySSL, r.Source,
	)
}

func (r ResolvedConnection) GoString() string {
	return r.String()
}

// ConnectionView is the safe, token-redacted payload returned to the UI.
type ConnectionView struct {
	MMURL     string `json:"mm_url"`
	HasToken  bool   `json:"has_token"`
	TokenHint string `json:"token_hint"`
	VerifySSL bool   `json:"verify_ssl"`
	Source    string `json:"source"`
}

// MaskToken returns a masked hint like "••••abcd" without exposing short tokens in full.
func MaskToken(token string) string {
	t := strings.TrimSpace(token)
	if t == "" {
		return ""
	}
	runes := []rune(t)
	if len(runes) <= 4 {
		return "••••"
	}
	return "••••" + string(runes[len(runes)-4:])
}

// ValidateMMURL validates that raw is either empty or an http/https URL with a host,
// no control characters, no whitespace, and no embedded userinfo credentials.
func ValidateMMURL(raw string) (string, error) {
	cleaned := strings.TrimRight(strings.TrimSpace(raw), "/")
	if cleaned == "" {
		return "", nil
	}
	for _, r := range cleaned {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("invalid mm_url: must not contain control characters")
		}
	}
	if strings.ContainsAny(cleaned, " \t\r\n") {
		return "", fmt.Errorf("invalid mm_url: must not contain whitespace")
	}
	u, err := url.Parse(cleaned)
	if err != nil {
		return "", fmt.Errorf("invalid mm_url: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("invalid mm_url scheme %q: must be http or https", u.Scheme)
	}
	if u.Host == "" || u.Hostname() == "" {
		return "", fmt.Errorf("invalid mm_url: host is required")
	}
	if u.User != nil {
		return "", fmt.Errorf("invalid mm_url: userinfo is not allowed")
	}
	u.Scheme = scheme
	return strings.TrimRight(u.String(), "/"), nil
}

// SameOriginURL reports whether two HTTP(S) URLs share the same normalized (scheme, host, port).
func SameOriginURL(a, b string) bool {
	ca, errA := ValidateMMURL(a)
	cb, errB := ValidateMMURL(b)
	if errA != nil || errB != nil || ca == "" || cb == "" {
		return false
	}
	ua, errA := url.Parse(ca)
	ub, errB := url.Parse(cb)
	if errA != nil || errB != nil {
		return false
	}
	norm := func(u *url.URL) (string, string, string) {
		s := strings.ToLower(u.Scheme)
		h := strings.ToLower(u.Hostname())
		p := u.Port()
		if p == "" {
			if s == "https" {
				p = "443"
			} else if s == "http" {
				p = "80"
			}
		}
		return s, h, p
	}
	sa, ha, pa := norm(ua)
	sb, hb, pb := norm(ub)
	return sa == sb && ha == hb && pa == pb
}

// ConnectionStore manages <data_dir>/connection.json atomically with 0600 permissions.
type ConnectionStore struct {
	dataDir string
	path    string
	mu      sync.RWMutex
}

func NewConnectionStore(dataDir string) *ConnectionStore {
	cleanDir := filepath.Clean(dataDir)
	return &ConnectionStore{
		dataDir: cleanDir,
		path:    filepath.Join(cleanDir, "connection.json"),
	}
}

func (s *ConnectionStore) Path() string {
	return s.path
}

// Load returns the stored ConnectionFile and whether connection.json exists.
func (s *ConnectionStore) Load() (ConnectionFile, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.loadUnlocked()
}

func (s *ConnectionStore) loadUnlocked() (ConnectionFile, bool, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ConnectionFile{}, false, nil
		}
		return ConnectionFile{}, false, err
	}
	var cf ConnectionFile
	if err := json.Unmarshal(data, &cf); err != nil {
		return ConnectionFile{}, false, fmt.Errorf("parse connection.json: %w", err)
	}
	cf.MMURL = strings.TrimRight(strings.TrimSpace(cf.MMURL), "/")
	cf.MMToken = strings.TrimSpace(cf.MMToken)
	return cf, true, nil
}

// Save validates and persists connection settings atomically (mode 0600).
// If mmToken is empty and clearToken is false, a previously saved token is preserved
// ONLY when mmURL targets the same origin as the previously saved URL (preventing
// accidental or malicious PAT exfiltration when changing servers).
func (s *ConnectionStore) Save(mmURL, mmToken string, clearToken bool, verifySSL bool) (ConnectionFile, error) {
	cleanURL, err := ValidateMMURL(mmURL)
	if err != nil {
		return ConnectionFile{}, err
	}
	cleanToken := strings.TrimSpace(mmToken)

	s.mu.Lock()
	defer s.mu.Unlock()

	var (
		existingURL   string
		existingToken string
	)
	if existing, ok, loadErr := s.loadUnlocked(); loadErr == nil && ok {
		existingURL = existing.MMURL
		existingToken = existing.MMToken
	}

	finalToken := ""
	if clearToken {
		finalToken = ""
	} else if cleanToken != "" {
		finalToken = cleanToken
	} else if existingToken != "" && (existingURL == "" || SameOriginURL(existingURL, cleanURL)) {
		finalToken = existingToken
	}

	v := verifySSL
	cf := ConnectionFile{
		MMURL:     cleanURL,
		MMToken:   finalToken,
		VerifySSL: &v,
	}

	payload, err := json.MarshalIndent(cf, "", "  ")
	if err != nil {
		return ConnectionFile{}, err
	}
	payload = append(payload, '\n')

	if err := writeFileAtomic(s.dataDir, s.path, ".connection.", payload, 0o600); err != nil {
		return ConnectionFile{}, err
	}
	return cf, nil
}

// Resolve returns the effective Mattermost connection. Saved connection.json takes precedence over env.
func (s *ConnectionStore) Resolve(env EnvConfig) ResolvedConnection {
	cf, exists, err := s.Load()
	if err == nil && exists {
		verifySSL := env.VerifySSL
		if cf.VerifySSL != nil {
			verifySSL = *cf.VerifySSL
		}
		source := "settings"
		if cf.MMURL == "" && cf.MMToken == "" {
			source = "none"
		}
		return ResolvedConnection{
			MMURL:     cf.MMURL,
			MMToken:   cf.MMToken,
			VerifySSL: verifySSL,
			Source:    source,
		}
	}

	mmURL := strings.TrimRight(strings.TrimSpace(env.MMURL), "/")
	mmToken := strings.TrimSpace(env.MMToken)
	source := "none"
	if mmURL != "" || mmToken != "" {
		source = "env"
	}
	return ResolvedConnection{
		MMURL:     mmURL,
		MMToken:   mmToken,
		VerifySSL: env.VerifySSL,
		Source:    source,
	}
}

// PublicView returns a safe UI view that never includes the raw token.
func (s *ConnectionStore) PublicView(env EnvConfig) ConnectionView {
	resolved := s.Resolve(env)
	return ConnectionView{
		MMURL:     resolved.MMURL,
		HasToken:  resolved.MMToken != "",
		TokenHint: MaskToken(resolved.MMToken),
		VerifySSL: resolved.VerifySSL,
		Source:    resolved.Source,
	}
}

// NormalizeEmoji strips whitespace/colons, lowercases, and validates an emoji shortcode.
func NormalizeEmoji(name string) (string, error) {
	cleaned := strings.ToLower(strings.Trim(strings.TrimSpace(name), ":"))
	if cleaned == "" || !emojiNameRe.MatchString(cleaned) {
		return "", fmt.Errorf("invalid emoji name: %q", name)
	}
	return cleaned, nil
}

// EmojiRule maps a user's Mattermost reaction emoji and/or reply keywords to an inbox action.
type EmojiRule struct {
	Emoji         string   `json:"emoji"`
	ReplyKeywords []string `json:"reply_keywords"`
	Action        string   `json:"action"`
	Priority      string   `json:"priority"`
	Tag           string   `json:"tag"`
	SnoozeHours   int      `json:"snooze_hours"`
}

// NewEmojiRule constructs an EmojiRule with default Priority ("normal") and SnoozeHours (4).
func NewEmojiRule(emoji, action string) EmojiRule {
	return EmojiRule{
		Emoji:         emoji,
		ReplyKeywords: []string{},
		Action:        action,
		Priority:      "normal",
		Tag:           "",
		SnoozeHours:   DefaultSnoozeHrs,
	}
}

// Validate normalizes and validates an EmojiRule.
func (r EmojiRule) Validate() (EmojiRule, error) {
	replyKeywords := cleanStringList(r.ReplyKeywords)
	var emoji string
	if strings.TrimSpace(r.Emoji) != "" {
		var err error
		emoji, err = NormalizeEmoji(r.Emoji)
		if err != nil {
			return EmojiRule{}, err
		}
	}
	if emoji == "" && len(replyKeywords) == 0 {
		return EmojiRule{}, errors.New("emoji rule must specify an emoji or at least one reply keyword")
	}
	action := strings.ToLower(strings.TrimSpace(r.Action))
	if !slices.Contains(ValidEmojiActions, action) {
		return EmojiRule{}, fmt.Errorf("invalid emoji action: %q", r.Action)
	}
	priority := strings.ToLower(strings.TrimSpace(r.Priority))
	if !slices.Contains(ValidPriorities, priority) {
		return EmojiRule{}, fmt.Errorf("invalid priority: %q", r.Priority)
	}
	if r.SnoozeHours < 1 || r.SnoozeHours > maxSnoozeHrs {
		return EmojiRule{}, fmt.Errorf("snooze_hours must be between 1 and %d", maxSnoozeHrs)
	}
	return EmojiRule{
		Emoji:         emoji,
		ReplyKeywords: replyKeywords,
		Action:        action,
		Priority:      priority,
		Tag:           strings.TrimSpace(r.Tag),
		SnoozeHours:   r.SnoozeHours,
	}, nil
}

// UnmarshalJSON applies defaults for omitted fields ("priority": "normal", "snooze_hours": 4)
// while rejecting explicitly invalid values such as snooze_hours: 0.
func (r *EmojiRule) UnmarshalJSON(data []byte) error {
	type alias EmojiRule
	aux := alias{
		ReplyKeywords: []string{},
		Priority:      "normal",
		SnoozeHours:   DefaultSnoozeHrs,
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	validated, err := EmojiRule(aux).Validate()
	if err != nil {
		return err
	}
	*r = validated
	return nil
}

// DefaultEmojiRules returns a fresh slice of default unified reaction/reply trigger rules.
func DefaultEmojiRules() []EmojiRule {
	return []EmojiRule{
		{Emoji: "pushpin", ReplyKeywords: []string{"我看下", "確認します"}, Action: "task", Priority: "normal", Tag: "", SnoozeHours: DefaultSnoozeHrs},
		{Emoji: "hourglass_flowing_sand", ReplyKeywords: []string{"麻烦确认", "お願いします"}, Action: "waiting", Priority: "normal", Tag: "", SnoozeHours: DefaultSnoozeHrs},
		{Emoji: "alarm_clock", ReplyKeywords: []string{"明天再看", "明日確認"}, Action: "snooze", Priority: "normal", Tag: "", SnoozeHours: DefaultSnoozeHrs},
		{Emoji: "white_check_mark", ReplyKeywords: []string{}, Action: "done", Priority: "normal", Tag: "", SnoozeHours: DefaultSnoozeHrs},
	}
}

// UserSettings holds user-editable triage rules, filters, timeouts, and UI language.
type UserSettings struct {
	EmojiRules           []EmojiRule `json:"emoji_rules"`
	TrackOutgoingWaiting bool        `json:"track_outgoing_waiting"`
	VIPUsers             []string    `json:"vip_users"`
	VIPChannels          []string    `json:"vip_channels"`
	MutedChannels        []string    `json:"muted_channels"`
	MutedUsers           []string    `json:"muted_users"`
	IgnoreBots           bool        `json:"ignore_bots"`
	Keywords             []string    `json:"keywords"`
	PoliteClosings       []string    `json:"polite_closings"`
	WaitingTimeoutHours  int         `json:"waiting_timeout_hours"`
	FYIAutoArchiveDays   int         `json:"fyi_auto_archive_days"`
	DefaultSnoozeHours   int         `json:"default_snooze_hours"`
	InitialLookbackHours int         `json:"initial_lookback_hours"`
	DoneRetentionDays    int         `json:"done_retention_days"`
	NotificationsEnabled bool        `json:"notifications_enabled"`
	Language             string      `json:"language"`
}

// DefaultUserSettings returns a fresh UserSettings populated with defaults.
func DefaultUserSettings() UserSettings {
	closings := make([]string, len(DefaultPoliteClosings))
	copy(closings, DefaultPoliteClosings)
	return UserSettings{
		EmojiRules:           DefaultEmojiRules(),
		TrackOutgoingWaiting: true,
		VIPUsers:             []string{},
		VIPChannels:          []string{},
		MutedChannels:        []string{},
		MutedUsers:           []string{},
		IgnoreBots:           true,
		Keywords:             []string{},
		PoliteClosings:       closings,
		WaitingTimeoutHours:  DefaultWaitingTimeoutHrs,
		FYIAutoArchiveDays:   DefaultFYIAutoArchiveDays,
		DefaultSnoozeHours:   DefaultSnoozeHrs,
		InitialLookbackHours: DefaultInitialLookbackHours,
		DoneRetentionDays:    DefaultDoneRetentionDays,
		NotificationsEnabled: true,
		Language:             "ja",
	}
}

func cleanStringList(items []string) []string {
	out := make([]string, 0, len(items))
	for _, s := range items {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// Validate normalizes and validates all UserSettings fields.
func (u UserSettings) Validate() (UserSettings, error) {
	rules := make([]EmojiRule, 0, len(u.EmojiRules))
	for _, rule := range u.EmojiRules {
		v, err := rule.Validate()
		if err != nil {
			return UserSettings{}, err
		}
		rules = append(rules, v)
	}

	if u.WaitingTimeoutHours < 1 || u.WaitingTimeoutHours > maxWaitingTimeoutHrs {
		return UserSettings{}, fmt.Errorf("waiting_timeout_hours must be between 1 and %d", maxWaitingTimeoutHrs)
	}
	if u.FYIAutoArchiveDays < 1 || u.FYIAutoArchiveDays > maxFYIAutoArchiveDays {
		return UserSettings{}, fmt.Errorf("fyi_auto_archive_days must be between 1 and %d", maxFYIAutoArchiveDays)
	}
	if u.DefaultSnoozeHours < 1 || u.DefaultSnoozeHours > maxSnoozeHrs {
		return UserSettings{}, fmt.Errorf("default_snooze_hours must be between 1 and %d", maxSnoozeHrs)
	}
	if u.InitialLookbackHours < 1 || u.InitialLookbackHours > maxInitialLookbackHours {
		return UserSettings{}, fmt.Errorf("initial_lookback_hours must be between 1 and %d", maxInitialLookbackHours)
	}
	if u.DoneRetentionDays < 0 || u.DoneRetentionDays > maxDoneRetentionDays {
		return UserSettings{}, fmt.Errorf("done_retention_days must be between 0 and %d", maxDoneRetentionDays)
	}

	lang := strings.ToLower(strings.TrimSpace(u.Language))
	if !slices.Contains(ValidLanguages, lang) {
		return UserSettings{}, fmt.Errorf("invalid language: %q", u.Language)
	}

	return UserSettings{
		EmojiRules:           rules,
		TrackOutgoingWaiting: u.TrackOutgoingWaiting,
		VIPUsers:             cleanStringList(u.VIPUsers),
		VIPChannels:          cleanStringList(u.VIPChannels),
		MutedChannels:        cleanStringList(u.MutedChannels),
		MutedUsers:           cleanStringList(u.MutedUsers),
		IgnoreBots:           u.IgnoreBots,
		Keywords:             cleanStringList(u.Keywords),
		PoliteClosings:       cleanStringList(u.PoliteClosings),
		WaitingTimeoutHours:  u.WaitingTimeoutHours,
		FYIAutoArchiveDays:   u.FYIAutoArchiveDays,
		DefaultSnoozeHours:   u.DefaultSnoozeHours,
		InitialLookbackHours: u.InitialLookbackHours,
		DoneRetentionDays:    u.DoneRetentionDays,
		NotificationsEnabled: u.NotificationsEnabled,
		Language:             lang,
	}, nil
}

// UnmarshalJSON starts from DefaultUserSettings so omitted keys keep defaults,
// while explicit values (including empty arrays or invalid values) are honored and validated.
func (u *UserSettings) UnmarshalJSON(data []byte) error {
	// Reject non-object JSON explicitly.
	trimmed := strings.TrimSpace(string(data))
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("settings must be a JSON object")
	}
	type alias UserSettings
	aux := alias(DefaultUserSettings())
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	validated, err := UserSettings(aux).Validate()
	if err != nil {
		return err
	}
	*u = validated
	return nil
}

// SettingsStore persists UserSettings atomically in <data_dir>/settings.json.
type SettingsStore struct {
	dataDir string
	path    string
	mu      sync.RWMutex
}

func NewSettingsStore(dataDir string) *SettingsStore {
	cleanDir := filepath.Clean(dataDir)
	return &SettingsStore{
		dataDir: cleanDir,
		path:    filepath.Join(cleanDir, "settings.json"),
	}
}

func (s *SettingsStore) Path() string {
	return s.path
}

// Load reads settings.json, creating it with defaults if missing.
func (s *SettingsStore) Load() UserSettings {
	s.mu.RLock()
	data, err := os.ReadFile(s.path)
	s.mu.RUnlock()

	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			defaults := DefaultUserSettings()
			if saved, saveErr := s.Save(defaults); saveErr == nil {
				return saved
			}
			return defaults
		}
		return DefaultUserSettings()
	}

	var parsed UserSettings
	if err := json.Unmarshal(data, &parsed); err != nil {
		return DefaultUserSettings()
	}
	return parsed
}

// Save validates and atomically writes settings.json.
func (s *SettingsStore) Save(settings UserSettings) (UserSettings, error) {
	validated, err := settings.Validate()
	if err != nil {
		return UserSettings{}, err
	}
	payload, err := json.MarshalIndent(validated, "", "  ")
	if err != nil {
		return UserSettings{}, err
	}
	payload = append(payload, '\n')

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := writeFileAtomic(s.dataDir, s.path, ".settings.", payload, 0o600); err != nil {
		return UserSettings{}, err
	}
	return validated, nil
}

func writeFileAtomic(dir, targetPath, prefix string, payload []byte, perm os.FileMode) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, prefix+"*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func trimOptionalQuotes(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

func splitAliasLine(line string) (string, string, bool) {
	for i, r := range line {
		if r == ',' || r == '，' || r == '\t' {
			return line[:i], line[i+len(string(r)):], true
		}
	}
	return "", "", false
}

// LoadUserAliases reads optional 2-column username->name mappings from <dataDir>/user_aliases.txt
// (format: "nts03174,张三" per line; supports comma, full-width comma, or tab delimiters,
// optional leading "@", and "#" comments). Returns an empty map if the file does not exist.
func LoadUserAliases(dataDir string) (map[string]string, error) {
	out := make(map[string]string)
	trimmedDir := strings.TrimSpace(dataDir)
	if trimmedDir == "" {
		return out, nil
	}
	aliasPath := filepath.Join(filepath.Clean(trimmedDir), UserAliasesFilename)
	f, err := os.Open(aliasPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, nil
		}
		return out, err
	}
	defer f.Close()

	scanner := bufio.NewScanner(io.LimitReader(f, maxUserAliasesBytes))
	firstLine := true
	for scanner.Scan() {
		line := scanner.Text()
		if firstLine {
			line = strings.TrimPrefix(line, "\uFEFF")
			firstLine = false
		}
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		rawUser, rawName, ok := splitAliasLine(line)
		if !ok {
			continue
		}
		uname := strings.ToLower(strings.TrimLeft(trimOptionalQuotes(rawUser), "@"))
		display := trimOptionalQuotes(rawName)
		if uname == "" || display == "" {
			continue
		}
		out[uname] = display
	}
	if err := scanner.Err(); err != nil {
		return out, err
	}
	return out, nil
}
