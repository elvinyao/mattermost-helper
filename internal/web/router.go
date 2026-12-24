package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"mattermost-helper/internal/config"
	"mattermost-helper/internal/mm"
	"mattermost-helper/internal/store"
	syncmgr "mattermost-helper/internal/sync"
)

const (
	CSPHeader = "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

	defaultSSEKeepalive = 25 * time.Second
	maxRequestBodyBytes      = 1 << 20 // 1 MiB
	defaultMaxProxyFileBytes = int64(50 << 20)
	maxReplyRunes            = 16000
	maxBulkRestoreItems      = 500
	maxBackfillHours         = 720
)

var (
	// ErrNotFound maps to HTTP 404 in item action endpoints.
	ErrNotFound = syncmgr.ErrNotFound
	// ErrNotConnected maps to HTTP 409 in item action endpoints.
	ErrNotConnected = syncmgr.ErrNotConnected
	// ErrInvalidBackfillHours maps to HTTP 400 in POST /api/sync/backfill.
	ErrInvalidBackfillHours = syncmgr.ErrInvalidBackfillHours

	errUnsupportedMediaType = errors.New("Content-Type must be application/json")

	validEmojiNameRe  = regexp.MustCompile(`^[a-z0-9_+-]{1,64}$`)
	validDemoFileIDRe = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)

	safeInlineImageMIME = map[string]bool{
		"image/png":  true,
		"image/jpeg": true,
		"image/gif":  true,
		"image/webp": true,
		"image/bmp":  true,
		"image/avif": true,
	}
)

// ReplyResult describes the outcome of posting a direct reply via SyncController.
type ReplyResult struct {
	Item          *store.Item `json:"item"`
	PostID        string      `json:"post_id"`
	MatchedAction string      `json:"matched_action"`
	MatchedToken  string      `json:"matched_token"`
}

// ContextResult describes thread or surrounding channel messages loaded via SyncController.
type ContextResult struct {
	Messages    []store.Message `json:"messages"`
	Mode        string          `json:"mode"`
	FocalPostID string          `json:"focal_post_id"`
	Count       int             `json:"count"`
}

// ReactionResult describes the outcome of toggling an emoji reaction via SyncController.
type ReactionResult struct {
	Item          *store.Item             `json:"item"`
	PostID        string                  `json:"post_id"`
	EmojiName     string                  `json:"emoji_name"`
	Added         bool                    `json:"added"`
	Reactions     []store.MessageReaction `json:"reactions"`
	MatchedAction string                  `json:"matched_action,omitempty"`
	MatchedToken  string                  `json:"matched_token,omitempty"`
}

// FileStream wraps a proxied Mattermost file or thumbnail stream.
type FileStream struct {
	Body        io.ReadCloser
	ContentType string
	Filename    string
	Size        int64
}

// SyncController abstracts internal/sync.Manager for HTTP handlers and tests.
type SyncController interface {
	SyncNow(ctx context.Context) (any, error)
	Backfill(ctx context.Context, hours int) (any, error)
	Reload(conn config.ResolvedConnection)
	Status() any
	ReplyToItem(ctx context.Context, unitKey, text string) (*ReplyResult, error)
	LoadFullThread(ctx context.Context, unitKey string) ([]store.Message, error)
	LoadContext(ctx context.Context, unitKey, mode string) (*ContextResult, error)
	ToggleReaction(ctx context.Context, unitKey, postID, emojiName string, add bool) (*ReactionResult, error)
	ProxyFile(ctx context.Context, fileID string, thumbnail bool) (*FileStream, error)
}

// Broadcaster fans out SSE JSON events to connected clients without blocking publishers.
type Broadcaster struct {
	mu          sync.Mutex
	subscribers map[chan []byte]struct{}
	closed      bool
}

// NewBroadcaster creates an active SSE event broadcaster.
func NewBroadcaster() *Broadcaster {
	return &Broadcaster{
		subscribers: make(map[chan []byte]struct{}),
	}
}

// Subscribe registers a new SSE listener and returns its channel and an idempotent unsubscribe func.
func (b *Broadcaster) Subscribe() (<-chan []byte, func()) {
	ch := make(chan []byte, 64)
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		close(ch)
		return ch, func() {}
	}
	b.subscribers[ch] = struct{}{}
	b.mu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			b.mu.Lock()
			if _, ok := b.subscribers[ch]; ok {
				delete(b.subscribers, ch)
				close(ch)
			}
			b.mu.Unlock()
		})
	}
	return ch, unsub
}

// Publish marshals event to JSON and delivers it non-blockingly to all active subscribers.
func (b *Broadcaster) Publish(event map[string]any) {
	payload, err := json.Marshal(event)
	if err != nil {
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	for ch := range b.subscribers {
		select {
		case ch <- payload:
		default:
			// Drop oldest buffered event for slow client and retry once.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- payload:
			default:
			}
		}
	}
}

// Close closes all active subscriber channels so streaming SSE handlers terminate cleanly.
func (b *Broadcaster) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	for ch := range b.subscribers {
		delete(b.subscribers, ch)
		close(ch)
	}
}

func validateSafeURL(raw string, allowMattermost bool) (string, error) {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" {
		return "", errors.New("url is required")
	}
	for _, r := range cleaned {
		if r < 0x20 || r == 0x7f {
			return "", errors.New("url contains control characters")
		}
	}
	if strings.ContainsAny(cleaned, " \t\r\n<>\"'`\\|") {
		return "", errors.New("url contains disallowed characters")
	}
	u, err := url.Parse(cleaned)
	if err != nil {
		return "", fmt.Errorf("invalid url: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "https", "http":
	case "mattermost":
		if !allowMattermost {
			return "", fmt.Errorf("disallowed url scheme: %q", u.Scheme)
		}
	default:
		return "", fmt.Errorf("disallowed url scheme: %q", u.Scheme)
	}
	if u.Host == "" || u.Hostname() == "" {
		return "", errors.New("url host is required")
	}
	if u.User != nil {
		return "", errors.New("url userinfo is not allowed")
	}
	u.Scheme = scheme
	return u.String(), nil
}

// ValidateExternalURL enforces an allowlist of safe schemes (https, http, mattermost),
// a non-empty host, and rejects control characters, whitespace, and shell metacharacters.
func ValidateExternalURL(raw string) (string, error) {
	return validateSafeURL(raw, true)
}

// ValidateHTTPURL enforces an allowlist of HTTP(S) schemes (https, http),
// a non-empty host, and rejects control characters, whitespace, and shell metacharacters.
func ValidateHTTPURL(raw string) (string, error) {
	return validateSafeURL(raw, false)
}

func normalizedOrigin(u *url.URL) (scheme, host, port string) {
	scheme = strings.ToLower(u.Scheme)
	host = strings.ToLower(u.Hostname())
	port = u.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else if scheme == "http" {
			port = "80"
		}
	}
	return scheme, host, port
}

var (
	errOriginNotConfigured = errors.New("Mattermost server URL is not configured")
	errOriginMismatch      = errors.New("url must match the configured Mattermost server origin")
)

func validateSameOriginHTTPURL(raw, allowedBaseURL string) (string, error) {
	clean, err := ValidateHTTPURL(raw)
	if err != nil {
		return "", err
	}
	baseRaw := strings.TrimSpace(allowedBaseURL)
	if baseRaw == "" {
		return "", errOriginNotConfigured
	}
	baseClean, err := ValidateHTTPURL(baseRaw)
	if err != nil {
		return "", errOriginNotConfigured
	}
	targetU, err := url.Parse(clean)
	if err != nil {
		return "", fmt.Errorf("invalid url: %w", err)
	}
	baseU, err := url.Parse(baseClean)
	if err != nil {
		return "", errOriginNotConfigured
	}
	ts, th, tp := normalizedOrigin(targetU)
	bs, bh, bp := normalizedOrigin(baseU)
	if ts != bs || th != bh || tp != bp {
		return "", errOriginMismatch
	}
	return clean, nil
}

// OpenExternalURL validates rawURL and launches it using the OS default handler
// (ShellExecuteW on Windows, open on macOS, xdg-open on Linux — never via a shell).
func OpenExternalURL(rawURL string) error {
	clean, err := ValidateExternalURL(rawURL)
	if err != nil {
		return err
	}
	return openExternalURLPlatform(clean)
}

// RouterConfig configures the Gin HTTP/SSE server.
type RouterConfig struct {
	Env          config.EnvConfig
	DB           *store.DB
	Settings     *config.SettingsStore
	Connections  *config.ConnectionStore
	Sync         SyncController
	Broadcaster  *Broadcaster
	DesktopMode       bool
	Version           string
	BuildTime         string
	BuildCommit       string
	SSEKeepalive      time.Duration
	MaxProxyFileBytes int64
	OpenURL           func(string) error
	OpenWindow   func(string) error
	CloseWindow  func() error
	WindowOpen   func() bool
}

type nullableInt64 struct {
	Set   bool
	Value *int64
}

func (n *nullableInt64) UnmarshalJSON(data []byte) error {
	n.Set = true
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "null" {
		n.Value = nil
		return nil
	}
	var v int64
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	n.Value = &v
	return nil
}

type itemPatchPayload struct {
	State          *string       `json:"state"`
	PrevState      *string       `json:"prev_state"`
	Title          *string       `json:"title"`
	Note           *string       `json:"note"`
	Priority       *string       `json:"priority"`
	Tag            *string       `json:"tag"`
	SnoozeHours    *float64      `json:"snooze_hours"`
	NeedsReply     *bool         `json:"needs_reply"`
	DueAt          nullableInt64 `json:"due_at"`
	WaitingSince   nullableInt64 `json:"waiting_since"`
	SnoozeUntil    nullableInt64 `json:"snooze_until"`
	WaitingOverdue *bool         `json:"waiting_overdue"`
	UnreadCount    *int          `json:"unread_count"`
}

type itemReplyPayload struct {
	Message string `json:"message"`
}

type loadThreadPayload struct {
	Mode string `json:"mode"`
}

type itemReactionPayload struct {
	PostID string `json:"post_id"`
	Emoji  string `json:"emoji"`
	Action string `json:"action"`
}

type itemRestoreEntry struct {
	UnitKey        string        `json:"unit_key"`
	State          *string       `json:"state"`
	PrevState      *string       `json:"prev_state"`
	NeedsReply     *bool         `json:"needs_reply"`
	WaitingSince   nullableInt64 `json:"waiting_since"`
	SnoozeUntil    nullableInt64 `json:"snooze_until"`
	WaitingOverdue *bool         `json:"waiting_overdue"`
	UnreadCount    *int          `json:"unread_count"`
	DueAt          nullableInt64 `json:"due_at"`
}

type bulkRestorePayload struct {
	Items []itemRestoreEntry `json:"items"`
}

type connectionPatchPayload struct {
	MMURL      string `json:"mm_url"`
	MMToken    string `json:"mm_token"`
	ClearToken bool   `json:"clear_token"`
	VerifySSL  *bool  `json:"verify_ssl"`
}

type openURLPayload struct {
	URL string `json:"url"`
}

type backfillPayload struct {
	Hours int `json:"hours"`
}

type directoryUser struct {
	ID          string `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
}

type directoryChannel struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Type        string `json:"type"`
	TeamName    string `json:"team_name"`
}

func securityHeadersMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		h := c.Writer.Header()
		h.Set("Content-Security-Policy", CSPHeader)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		c.Next()
	}
}

func isStateChangingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

func requireSameOriginMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !isStateChangingMethod(c.Request.Method) {
			c.Next()
			return
		}
		block := func() {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"error":  "cross-origin request blocked",
				"detail": "cross-origin request blocked",
				"code":   "csrf_blocked",
			})
		}

		if sfs := strings.TrimSpace(c.GetHeader("Sec-Fetch-Site")); sfs != "" {
			lower := strings.ToLower(sfs)
			if lower != "same-origin" && lower != "none" {
				block()
				return
			}
		}

		if origin := strings.TrimSpace(c.GetHeader("Origin")); origin != "" {
			if strings.EqualFold(origin, "null") {
				block()
				return
			}
			u, err := url.Parse(origin)
			if err != nil || u.Host == "" || !strings.EqualFold(u.Host, c.Request.Host) {
				block()
				return
			}
		} else if referer := strings.TrimSpace(c.GetHeader("Referer")); referer != "" {
			u, err := url.Parse(referer)
			if err != nil || u.Host == "" || !strings.EqualFold(u.Host, c.Request.Host) {
				block()
				return
			}
		}

		c.Next()
	}
}

func extractHostWithoutPort(rawHost string) string {
	h := strings.TrimSpace(rawHost)
	if h == "" {
		return ""
	}
	if parsedHost, _, err := net.SplitHostPort(h); err == nil {
		h = parsedHost
	}
	h = strings.TrimPrefix(strings.TrimSuffix(h, "]"), "[")
	return strings.ToLower(strings.TrimSuffix(h, "."))
}

func isAllowedHostHeader(rawHost, bindHost string) bool {
	host := extractHostWithoutPort(rawHost)
	if host == "" {
		return false
	}
	switch host {
	case "127.0.0.1", "localhost", "::1":
		return true
	}
	cleanBind := extractHostWithoutPort(bindHost)
	if cleanBind == "0.0.0.0" || cleanBind == "::" {
		return net.ParseIP(host) != nil
	}
	if cleanBind != "" && host == cleanBind {
		return true
	}
	return false
}

// requireAllowedHostMiddleware rejects DNS-rebound Host headers (e.g. evil.example:8787)
// before any read or write route executes.
func requireAllowedHostMiddleware(bindHost string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !isAllowedHostHeader(c.Request.Host, bindHost) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"error":  "invalid host header",
				"detail": "invalid host header",
				"code":   "invalid_host",
			})
			return
		}
		c.Next()
	}
}

func checkJSONContentType(raw string) error {
	ct := strings.TrimSpace(raw)
	if ct == "" {
		return nil
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil || !strings.EqualFold(mediaType, "application/json") {
		return errUnsupportedMediaType
	}
	return nil
}

func checkRequestJSONContentType(req *http.Request) error {
	if req == nil {
		return nil
	}
	ct := strings.TrimSpace(req.Header.Get("Content-Type"))
	if ct == "" {
		// Require explicit application/json on browser-originated requests to block no-cors POSTs.
		if strings.TrimSpace(req.Header.Get("Origin")) != "" || strings.TrimSpace(req.Header.Get("Sec-Fetch-Site")) != "" {
			return errUnsupportedMediaType
		}
		return nil
	}
	return checkJSONContentType(ct)
}

func safeErrMsg(err error) string {
	if err == nil {
		return ""
	}
	return mm.SanitizeSecret(err.Error())
}

func writeDecodeError(c *gin.Context, err error) {
	if errors.Is(err, errUnsupportedMediaType) {
		c.JSON(http.StatusUnsupportedMediaType, gin.H{
			"error":  err.Error(),
			"detail": err.Error(),
			"code":   "unsupported_media_type",
		})
		return
	}
	c.JSON(http.StatusBadRequest, gin.H{"detail": err.Error()})
}

func writeSyncActionError(c *gin.Context, err error) {
	var unknownErr *mm.OutcomeUnknownError
	if errors.As(err, &unknownErr) {
		c.JSON(http.StatusGatewayTimeout, gin.H{
			"error":  unknownErr.Error(),
			"detail": unknownErr.Error(),
			"code":   "outcome_unknown",
		})
		return
	}
	var authErr *mm.AuthError
	if errors.As(err, &authErr) {
		c.JSON(http.StatusUnauthorized, gin.H{
			"error":  authErr.Error(),
			"detail": authErr.Error(),
			"code":   "auth_error",
		})
		return
	}
	var permErr *mm.PermissionError
	if errors.As(err, &permErr) {
		c.JSON(http.StatusForbidden, gin.H{
			"error":  permErr.Error(),
			"detail": permErr.Error(),
			"code":   "permission_denied",
		})
		return
	}
	var rlErr *mm.RateLimitError
	if errors.As(err, &rlErr) {
		retrySec := 0
		if rlErr.RetryAfter > 0 {
			retrySec = int(math.Ceil(rlErr.RetryAfter.Seconds()))
		}
		if retrySec > 0 {
			c.Header("Retry-After", strconv.Itoa(retrySec))
		}
		c.JSON(http.StatusTooManyRequests, gin.H{
			"error":           rlErr.Error(),
			"detail":          rlErr.Error(),
			"code":            "rate_limited",
			"retry_after_sec": retrySec,
		})
		return
	}
	switch {
	case errors.Is(err, syncmgr.ErrNotFound):
		c.JSON(http.StatusNotFound, gin.H{
			"error":  err.Error(),
			"detail": err.Error(),
			"code":   "not_found",
		})
	case errors.Is(err, syncmgr.ErrNotConnected):
		c.JSON(http.StatusConflict, gin.H{
			"error":  err.Error(),
			"detail": err.Error(),
			"code":   "not_connected",
		})
	default:
		msg := safeErrMsg(err)
		c.JSON(http.StatusBadGateway, gin.H{
			"error":  msg,
			"detail": msg,
		})
	}
}

func truncateRunes(s string, maxLen int) string {
	if maxLen <= 0 || utf8.RuneCountInString(s) <= maxLen {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxLen])
}

func contentTypeForPath(name string, data []byte) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".js":
		return "text/javascript; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".json":
		return "application/json; charset=utf-8"
	case ".png":
		return "image/png"
	case ".ico":
		return "image/x-icon"
	default:
		return http.DetectContentType(data)
	}
}

func decodeOptionalJSONBody(req *http.Request, dst any) error {
	if req == nil || req.Body == nil {
		return checkRequestJSONContentType(req)
	}
	if err := checkRequestJSONContentType(req); err != nil {
		return err
	}
	limited := io.LimitReader(req.Body, maxRequestBodyBytes)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

func decodeJSONBody(req *http.Request, dst any) error {
	if req == nil || req.Body == nil {
		return errors.New("request body is empty")
	}
	if err := checkRequestJSONContentType(req); err != nil {
		return err
	}
	limited := io.LimitReader(req.Body, maxRequestBodyBytes)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return errors.New("request body is empty")
	}
	return json.Unmarshal(raw, dst)
}

// NewRouter constructs the Gin engine serving the embedded UI, REST API, and SSE stream.
func NewRouter(cfg RouterConfig) (*gin.Engine, *Broadcaster, error) {
	if cfg.DB == nil {
		return nil, nil, errors.New("router requires non-nil DB")
	}
	if cfg.Settings == nil {
		cfg.Settings = config.NewSettingsStore(cfg.Env.DataDir)
	}
	if cfg.Connections == nil {
		cfg.Connections = config.NewConnectionStore(cfg.Env.DataDir)
	}
	broadcaster := cfg.Broadcaster
	if broadcaster == nil {
		broadcaster = NewBroadcaster()
	}
	keepalive := cfg.SSEKeepalive
	if keepalive <= 0 {
		keepalive = defaultSSEKeepalive
	}
	maxProxyBytes := cfg.MaxProxyFileBytes
	if maxProxyBytes <= 0 {
		maxProxyBytes = defaultMaxProxyFileBytes
	}
	openURLFn := cfg.OpenURL
	if openURLFn == nil {
		openURLFn = OpenExternalURL
	}
	openWindowFn := cfg.OpenWindow
	if openWindowFn == nil {
		openWindowFn = openURLFn
	}
	isWindowOpen := func() bool {
		return cfg.WindowOpen != nil && cfg.WindowOpen()
	}

	staticSub, err := fs.Sub(StaticFS, "static")
	if err != nil {
		return nil, nil, fmt.Errorf("load embedded static fs: %w", err)
	}
	indexHTML, err := fs.ReadFile(staticSub, "index.html")
	if err != nil {
		return nil, nil, fmt.Errorf("read embedded index.html: %w", err)
	}

	syncStatus := func() any {
		if cfg.Sync == nil {
			return map[string]any{"state": "unconfigured"}
		}
		return cfg.Sync.Status()
	}

	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		defer func() {
			if rec := recover(); rec != nil {
				if rec == http.ErrAbortHandler {
					panic(http.ErrAbortHandler)
				}
				log.Printf("[ERROR] web: panic recovered on %s %s: %s\n%s",
					c.Request.Method,
					mm.SanitizeSecret(c.Request.URL.Path),
					mm.SanitizeSecret(fmt.Sprint(rec)),
					mm.SanitizeSecret(string(debug.Stack())),
				)
				if !c.Writer.Written() {
					c.AbortWithStatus(http.StatusInternalServerError)
				} else {
					c.Abort()
				}
			}
		}()
		c.Next()
	}, requireAllowedHostMiddleware(cfg.Env.Host), securityHeadersMiddleware())

	// Embedded Web UI
	serveIndex := func(c *gin.Context) {
		c.Header("Cache-Control", "no-cache")
		if c.Request.Method == http.MethodHead {
			c.Header("Content-Type", "text/html; charset=utf-8")
			c.Status(http.StatusOK)
			return
		}
		c.Data(http.StatusOK, "text/html; charset=utf-8", indexHTML)
	}
	r.GET("/", serveIndex)
	r.HEAD("/", serveIndex)

	serveStatic := func(c *gin.Context) {
		rawPath := strings.TrimPrefix(c.Param("filepath"), "/")
		clean := path.Clean("/" + rawPath)
		clean = strings.TrimPrefix(clean, "/")
		if clean == "" || clean == "." || strings.Contains(clean, "..") {
			c.Status(http.StatusNotFound)
			return
		}
		data, readErr := fs.ReadFile(staticSub, clean)
		if readErr != nil {
			c.Status(http.StatusNotFound)
			return
		}
		c.Header("Cache-Control", "no-cache")
		ct := contentTypeForPath(clean, data)
		if c.Request.Method == http.MethodHead {
			c.Header("Content-Type", ct)
			c.Status(http.StatusOK)
			return
		}
		c.Data(http.StatusOK, ct, data)
	}
	r.GET("/static/*filepath", serveStatic)
	r.HEAD("/static/*filepath", serveStatic)

	api := r.Group("/api", requireSameOriginMiddleware())

	// Health
	api.GET("/health", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"ok":           true,
			"desktop":      cfg.DesktopMode,
			"version":      cfg.Version,
			"build_time":   cfg.BuildTime,
			"build_commit": cfg.BuildCommit,
			"window_open":  isWindowOpen(),
			"sync":         syncStatus(),
		})
	})

	// Items collection, bulk clear & bulk restore
	api.GET("/items", func(c *gin.Context) {
		cleanState := strings.TrimSpace(c.Query("state"))
		if cleanState != "" && !store.IsValidState(cleanState) {
			c.JSON(http.StatusBadRequest, gin.H{"detail": fmt.Sprintf("Invalid state: %s", cleanState)})
			return
		}
		cleanQuery := strings.TrimSpace(c.Query("q"))
		cleanChannel := strings.TrimSpace(c.Query("channel"))
		cleanTag := strings.TrimSpace(c.Query("tag"))

		items, listErr := cfg.DB.ListItemsFiltered(cleanState, cleanQuery, cleanChannel, cleanTag)
		if listErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"detail": listErr.Error()})
			return
		}
		if items == nil {
			items = []store.Item{}
		}
		counts, countErr := cfg.DB.CountsByState()
		if countErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"detail": countErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"items":  items,
			"counts": counts,
			"sync":   syncStatus(),
		})
	})

	api.POST("/items/bulk-clear-fyi", func(c *gin.Context) {
		if ctErr := checkRequestJSONContentType(c.Request); ctErr != nil {
			writeDecodeError(c, ctErr)
			return
		}
		fyiItems, clearErr := cfg.DB.BulkClearFYIWithItems()
		if clearErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"detail": safeErrMsg(clearErr)})
			return
		}
		cleared := len(fyiItems)
		if fyiItems == nil {
			fyiItems = []store.Item{}
		}
		if cleared > 0 {
			broadcaster.Publish(map[string]any{
				"type":   "refresh",
				"reason": "bulk_clear_fyi",
			})
		}
		counts, countErr := cfg.DB.CountsByState()
		if countErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"detail": safeErrMsg(countErr)})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"cleared":       cleared,
			"cleared_items": fyiItems,
			"counts":        counts,
		})
	})

	api.POST("/items/bulk-clear-done", func(c *gin.Context) {
		if ctErr := checkRequestJSONContentType(c.Request); ctErr != nil {
			writeDecodeError(c, ctErr)
			return
		}
		deleted, clearErr := cfg.DB.BulkClearDone()
		if clearErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"detail": safeErrMsg(clearErr)})
			return
		}
		if deleted > 0 {
			broadcaster.Publish(map[string]any{
				"type":   "refresh",
				"reason": "bulk_clear_done",
			})
		}
		counts, countErr := cfg.DB.CountsByState()
		if countErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"detail": countErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"deleted": deleted,
			"counts":  counts,
		})
	})

	api.POST("/items/bulk-restore", func(c *gin.Context) {
		var payload bulkRestorePayload
		if decErr := decodeJSONBody(c.Request, &payload); decErr != nil {
			writeDecodeError(c, decErr)
			return
		}
		if len(payload.Items) == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"detail": "items is required"})
			return
		}
		if len(payload.Items) > maxBulkRestoreItems {
			c.JSON(http.StatusBadRequest, gin.H{"detail": fmt.Sprintf("items exceeds maximum of %d", maxBulkRestoreItems)})
			return
		}

		// Validate all entries before applying any updates atomically in one transaction.
		prepared := make([]store.BulkItemUpdate, 0, len(payload.Items))

		for i, entry := range payload.Items {
			unitKey := strings.TrimSpace(entry.UnitKey)
			if unitKey == "" {
				c.JSON(http.StatusBadRequest, gin.H{"detail": fmt.Sprintf("items[%d].unit_key is required", i)})
				return
			}
			upd := make(map[string]any)
			if entry.State != nil {
				if !store.IsValidState(*entry.State) {
					c.JSON(http.StatusBadRequest, gin.H{"detail": fmt.Sprintf("Invalid state: %s", *entry.State)})
					return
				}
				upd["state"] = *entry.State
			}
			if entry.PrevState != nil {
				if *entry.PrevState != "" && !store.IsValidState(*entry.PrevState) {
					c.JSON(http.StatusBadRequest, gin.H{"detail": fmt.Sprintf("Invalid prev_state: %s", *entry.PrevState)})
					return
				}
				upd["prev_state"] = *entry.PrevState
			}
			if entry.NeedsReply != nil {
				upd["needs_reply"] = *entry.NeedsReply
			}
			if entry.WaitingSince.Set {
				if entry.WaitingSince.Value == nil {
					upd["waiting_since"] = nil
				} else if *entry.WaitingSince.Value < 0 {
					c.JSON(http.StatusBadRequest, gin.H{"detail": "waiting_since must be non-negative or null"})
					return
				} else {
					upd["waiting_since"] = *entry.WaitingSince.Value
				}
			}
			if entry.SnoozeUntil.Set {
				if entry.SnoozeUntil.Value == nil {
					upd["snooze_until"] = nil
				} else if *entry.SnoozeUntil.Value < 0 {
					c.JSON(http.StatusBadRequest, gin.H{"detail": "snooze_until must be non-negative or null"})
					return
				} else {
					upd["snooze_until"] = *entry.SnoozeUntil.Value
				}
			}
			if entry.WaitingOverdue != nil {
				upd["waiting_overdue"] = *entry.WaitingOverdue
			}
			if entry.UnreadCount != nil {
				if *entry.UnreadCount < 0 {
					c.JSON(http.StatusBadRequest, gin.H{"detail": "unread_count must be non-negative"})
					return
				}
				upd["unread_count"] = *entry.UnreadCount
			}
			if entry.DueAt.Set {
				if entry.DueAt.Value == nil {
					upd["due_at"] = nil
				} else if *entry.DueAt.Value <= 0 {
					c.JSON(http.StatusBadRequest, gin.H{"detail": "due_at must be a positive timestamp or null"})
					return
				} else {
					upd["due_at"] = *entry.DueAt.Value
				}
			}
			prepared = append(prepared, store.BulkItemUpdate{UnitKey: unitKey, Patch: upd})
		}

		restored, updErr := cfg.DB.BulkUpdateItems(prepared)
		if updErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"detail": safeErrMsg(updErr)})
			return
		}

		if restored > 0 {
			broadcaster.Publish(map[string]any{
				"type":   "refresh",
				"reason": "bulk_restore",
			})
		}
		counts, countErr := cfg.DB.CountsByState()
		if countErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"detail": countErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"restored": restored,
			"counts":   counts,
		})
	})

	// Single item detail & patch (uses :unit_key so POST /api/items/bulk-clear-fyi coexists cleanly)
	api.GET("/items/:unit_key", func(c *gin.Context) {
		unitKey := unescapeParam(c.Param("unit_key"))
		item, getErr := cfg.DB.GetItem(unitKey)
		if getErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"detail": getErr.Error()})
			return
		}
		if item == nil {
			c.JSON(http.StatusNotFound, gin.H{"detail": "Item not found"})
			return
		}
		msgs, msgErr := cfg.DB.ListMessages(unitKey, 0)
		if msgErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"detail": msgErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"item":     item,
			"messages": msgs,
		})
	})

	api.PATCH("/items/:unit_key", func(c *gin.Context) {
		unitKey := unescapeParam(c.Param("unit_key"))
		existing, getErr := cfg.DB.GetItem(unitKey)
		if getErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"detail": getErr.Error()})
			return
		}
		if existing == nil {
			c.JSON(http.StatusNotFound, gin.H{"detail": "Item not found"})
			return
		}

		var payload itemPatchPayload
		if decErr := decodeJSONBody(c.Request, &payload); decErr != nil {
			writeDecodeError(c, decErr)
			return
		}

		nowMs := time.Now().UnixMilli()
		updates := make(map[string]any)

		if payload.SnoozeHours != nil {
			hrs := *payload.SnoozeHours
			if math.IsNaN(hrs) || math.IsInf(hrs, 0) || hrs <= 0 || hrs > 8760 {
				c.JSON(http.StatusBadRequest, gin.H{"detail": "snooze_hours must be between 0 and 8760"})
				return
			}
			prev := existing.State
			if existing.State == "snoozed" {
				prev = existing.PrevState
				if prev == "" {
					prev = "reply"
				}
			}
			updates["prev_state"] = prev
			updates["state"] = "snoozed"
			updates["snooze_until"] = nowMs + int64(hrs*3_600_000)
			updates["waiting_since"] = nil
			updates["waiting_overdue"] = false
		} else if payload.State != nil {
			nextState := *payload.State
			if !store.IsValidState(nextState) {
				c.JSON(http.StatusBadRequest, gin.H{"detail": fmt.Sprintf("Invalid state: %s", nextState)})
				return
			}
			updates["state"] = nextState
			if nextState == "snoozed" {
				defaultHours := cfg.Settings.Load().DefaultSnoozeHours
				if defaultHours < 1 {
					defaultHours = 1
				}
				prev := existing.State
				if existing.State == "snoozed" {
					prev = existing.PrevState
					if prev == "" {
						prev = "reply"
					}
				}
				updates["prev_state"] = prev
				updates["snooze_until"] = nowMs + int64(defaultHours)*3_600_000
				updates["waiting_since"] = nil
				updates["waiting_overdue"] = false
			} else {
				updates["snooze_until"] = nil
				updates["waiting_overdue"] = false
				if nextState == "waiting" {
					updates["waiting_since"] = nowMs
					updates["needs_reply"] = false
				} else {
					updates["waiting_since"] = nil
					switch nextState {
					case "done":
						updates["needs_reply"] = false
						updates["unread_count"] = 0
					case "reply":
						updates["needs_reply"] = true
					case "fyi":
						updates["needs_reply"] = false
					}
				}
			}
		}

		if payload.PrevState != nil {
			if *payload.PrevState != "" && !store.IsValidState(*payload.PrevState) {
				c.JSON(http.StatusBadRequest, gin.H{"detail": fmt.Sprintf("Invalid prev_state: %s", *payload.PrevState)})
				return
			}
			updates["prev_state"] = *payload.PrevState
		}
		if payload.NeedsReply != nil {
			updates["needs_reply"] = *payload.NeedsReply
		}
		if payload.WaitingSince.Set {
			if payload.WaitingSince.Value == nil {
				updates["waiting_since"] = nil
			} else if *payload.WaitingSince.Value < 0 {
				c.JSON(http.StatusBadRequest, gin.H{"detail": "waiting_since must be non-negative or null"})
				return
			} else {
				updates["waiting_since"] = *payload.WaitingSince.Value
			}
		}
		if payload.SnoozeUntil.Set {
			if payload.SnoozeUntil.Value == nil {
				updates["snooze_until"] = nil
			} else if *payload.SnoozeUntil.Value < 0 {
				c.JSON(http.StatusBadRequest, gin.H{"detail": "snooze_until must be non-negative or null"})
				return
			} else {
				updates["snooze_until"] = *payload.SnoozeUntil.Value
			}
		}
		if payload.WaitingOverdue != nil {
			updates["waiting_overdue"] = *payload.WaitingOverdue
		}
		if payload.UnreadCount != nil {
			if *payload.UnreadCount < 0 {
				c.JSON(http.StatusBadRequest, gin.H{"detail": "unread_count must be non-negative"})
				return
			}
			updates["unread_count"] = *payload.UnreadCount
		}
		if payload.DueAt.Set {
			if payload.DueAt.Value == nil {
				updates["due_at"] = nil
			} else if *payload.DueAt.Value <= 0 {
				c.JSON(http.StatusBadRequest, gin.H{"detail": "due_at must be a positive timestamp or null"})
				return
			} else {
				updates["due_at"] = *payload.DueAt.Value
			}
		}
		if payload.Title != nil {
			updates["title"] = truncateRunes(strings.TrimSpace(*payload.Title), 300)
		}
		if payload.Note != nil {
			updates["note"] = truncateRunes(*payload.Note, 10000)
		}
		if payload.Priority != nil {
			if !store.IsValidPriority(*payload.Priority) {
				c.JSON(http.StatusBadRequest, gin.H{"detail": fmt.Sprintf("Invalid priority: %s", *payload.Priority)})
				return
			}
			updates["priority"] = *payload.Priority
		}
		if payload.Tag != nil {
			updates["tag"] = truncateRunes(strings.TrimSpace(*payload.Tag), 64)
		}

		updated := existing
		if len(updates) > 0 {
			var updErr error
			updated, updErr = cfg.DB.UpdateItem(unitKey, updates)
			if updErr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"detail": updErr.Error()})
				return
			}
		}

		broadcaster.Publish(map[string]any{
			"type":     "refresh",
			"reason":   "item_updated",
			"unit_key": unitKey,
		})
		counts, countErr := cfg.DB.CountsByState()
		if countErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"detail": countErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"item":   updated,
			"counts": counts,
		})
	})

	api.POST("/items/:unit_key/reply", func(c *gin.Context) {
		unitKey := unescapeParam(c.Param("unit_key"))
		var payload itemReplyPayload
		if decErr := decodeJSONBody(c.Request, &payload); decErr != nil {
			writeDecodeError(c, decErr)
			return
		}
		msg := strings.TrimSpace(payload.Message)
		if msg == "" {
			c.JSON(http.StatusBadRequest, gin.H{"detail": "message is required"})
			return
		}
		if utf8.RuneCountInString(msg) > maxReplyRunes {
			c.JSON(http.StatusBadRequest, gin.H{"detail": fmt.Sprintf("message exceeds maximum length of %d characters", maxReplyRunes)})
			return
		}
		if cfg.Sync == nil {
			c.JSON(http.StatusConflict, gin.H{
				"error":  ErrNotConnected.Error(),
				"detail": ErrNotConnected.Error(),
				"code":   "not_connected",
			})
			return
		}

		res, replyErr := cfg.Sync.ReplyToItem(c.Request.Context(), unitKey, msg)
		if replyErr != nil {
			writeSyncActionError(c, replyErr)
			return
		}

		counts, countErr := cfg.DB.CountsByState()
		if countErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"detail": countErr.Error()})
			return
		}

		var (
			item          *store.Item
			postID        string
			matchedAction string
			matchedToken  string
		)
		if res != nil {
			item = res.Item
			postID = res.PostID
			matchedAction = res.MatchedAction
			matchedToken = res.MatchedToken
		}

		broadcaster.Publish(map[string]any{
			"type":     "refresh",
			"reason":   "item_replied",
			"unit_key": unitKey,
		})
		c.JSON(http.StatusOK, gin.H{
			"item":           item,
			"post_id":        postID,
			"matched_action": matchedAction,
			"matched_token":  matchedToken,
			"counts":         counts,
		})
	})

	api.POST("/items/:unit_key/load-thread", func(c *gin.Context) {
		var payload loadThreadPayload
		if decErr := decodeOptionalJSONBody(c.Request, &payload); decErr != nil {
			writeDecodeError(c, decErr)
			return
		}
		mode := strings.ToLower(strings.TrimSpace(payload.Mode))
		if mode == "" {
			mode = "auto"
		}
		switch mode {
		case "auto", "thread", "channel":
		default:
			msg := fmt.Sprintf("invalid context mode: %s", mode)
			c.JSON(http.StatusBadRequest, gin.H{
				"error":  msg,
				"detail": msg,
				"code":   "invalid_mode",
			})
			return
		}

		unitKey := unescapeParam(c.Param("unit_key"))
		if cfg.Sync == nil {
			c.JSON(http.StatusConflict, gin.H{
				"error":  ErrNotConnected.Error(),
				"detail": ErrNotConnected.Error(),
				"code":   "not_connected",
			})
			return
		}
		res, loadErr := cfg.Sync.LoadContext(c.Request.Context(), unitKey, mode)
		if loadErr != nil {
			writeSyncActionError(c, loadErr)
			return
		}
		var (
			msgs        []store.Message
			resMode     = mode
			focalPostID string
		)
		if res != nil {
			msgs = res.Messages
			if res.Mode != "" {
				resMode = res.Mode
			}
			focalPostID = res.FocalPostID
		}
		if msgs == nil {
			msgs = []store.Message{}
		}
		c.JSON(http.StatusOK, gin.H{
			"messages":      msgs,
			"mode":          resMode,
			"focal_post_id": focalPostID,
			"count":         len(msgs),
		})
	})

	api.POST("/items/:unit_key/reactions", func(c *gin.Context) {
		unitKey := unescapeParam(c.Param("unit_key"))
		var payload itemReactionPayload
		if decErr := decodeJSONBody(c.Request, &payload); decErr != nil {
			writeDecodeError(c, decErr)
			return
		}
		action := strings.ToLower(strings.TrimSpace(payload.Action))
		if action != "add" && action != "remove" {
			c.JSON(http.StatusBadRequest, gin.H{
				"error":  "action must be add or remove",
				"detail": "action must be add or remove",
				"code":   "invalid_action",
			})
			return
		}
		emoji := normalizeEmojiName(payload.Emoji)
		if !validEmojiNameRe.MatchString(emoji) {
			c.JSON(http.StatusBadRequest, gin.H{
				"error":  "invalid emoji name",
				"detail": "invalid emoji name",
				"code":   "invalid_emoji",
			})
			return
		}
		if cfg.Sync == nil {
			c.JSON(http.StatusConflict, gin.H{
				"error":  ErrNotConnected.Error(),
				"detail": ErrNotConnected.Error(),
				"code":   "not_connected",
			})
			return
		}

		res, rxErr := cfg.Sync.ToggleReaction(c.Request.Context(), unitKey, strings.TrimSpace(payload.PostID), emoji, action == "add")
		if rxErr != nil {
			writeSyncActionError(c, rxErr)
			return
		}

		counts, countErr := cfg.DB.CountsByState()
		if countErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"detail": countErr.Error()})
			return
		}

		var (
			item          *store.Item
			resPostID     = strings.TrimSpace(payload.PostID)
			resEmoji      = emoji
			added         = action == "add"
			reactions     []store.MessageReaction
			matchedAction string
			matchedToken  string
		)
		if res != nil {
			item = res.Item
			if res.PostID != "" {
				resPostID = res.PostID
			}
			if res.EmojiName != "" {
				resEmoji = res.EmojiName
			}
			added = res.Added
			reactions = res.Reactions
			matchedAction = res.MatchedAction
			matchedToken = res.MatchedToken
		}
		reactionsKnown := res != nil && res.Reactions != nil
		if reactions == nil {
			reactions = []store.MessageReaction{}
		}

		broadcaster.Publish(map[string]any{
			"type":     "refresh",
			"reason":   "item_reaction",
			"unit_key": unitKey,
		})
		c.JSON(http.StatusOK, gin.H{
			"item":            item,
			"post_id":         resPostID,
			"emoji_name":      resEmoji,
			"added":           added,
			"reactions":       reactions,
			"reactions_known": reactionsKnown,
			"matched_action":  matchedAction,
			"matched_token":   matchedToken,
			"counts":          counts,
		})
	})

	serveProxiedFile := func(isThumbnail bool) gin.HandlerFunc {
		return func(c *gin.Context) {
			fileID := strings.TrimSpace(c.Param("file_id"))
			if !isValidProxyFileID(fileID) {
				c.JSON(http.StatusBadRequest, gin.H{
					"error":  "invalid file_id",
					"detail": "invalid file_id",
					"code":   "invalid_file_id",
				})
				return
			}
			if cfg.Sync == nil {
				c.JSON(http.StatusConflict, gin.H{
					"error":  ErrNotConnected.Error(),
					"detail": ErrNotConnected.Error(),
					"code":   "not_connected",
				})
				return
			}

			stream, proxyErr := cfg.Sync.ProxyFile(c.Request.Context(), fileID, isThumbnail)
			if proxyErr != nil {
				writeSyncActionError(c, proxyErr)
				return
			}
			if stream == nil || stream.Body == nil {
				c.JSON(http.StatusBadGateway, gin.H{
					"error":  "empty file stream",
					"detail": "empty file stream",
				})
				return
			}
			defer func() { _ = stream.Body.Close() }()

			mediaType := "application/octet-stream"
			outContentType := "application/octet-stream"
			if rawCT := strings.TrimSpace(stream.ContentType); rawCT != "" {
				if mt, params, parseErr := mime.ParseMediaType(rawCT); parseErr == nil && strings.TrimSpace(mt) != "" {
					mediaType = strings.ToLower(strings.TrimSpace(mt))
					if formatted := mime.FormatMediaType(mediaType, params); formatted != "" {
						outContentType = formatted
					} else {
						outContentType = mediaType
					}
				}
			}

			cleanName := sanitizeDownloadFilename(stream.Filename, fileID)
			forceDownload := c.Query("download") == "1" || strings.EqualFold(c.Query("download"), "true")
			dispType := "attachment"
			if !forceDownload && safeInlineImageMIME[mediaType] {
				dispType = "inline"
			}
			disposition := mime.FormatMediaType(dispType, map[string]string{"filename": cleanName})
			if disposition == "" {
				disposition = fmt.Sprintf("%s; filename=%q", dispType, fileID)
			}

			if stream.Size > maxProxyBytes {
				c.JSON(http.StatusRequestEntityTooLarge, gin.H{
					"error":  fmt.Sprintf("file exceeds maximum proxy size of %d bytes", maxProxyBytes),
					"detail": fmt.Sprintf("file exceeds maximum proxy size of %d bytes", maxProxyBytes),
					"code":   "file_too_large",
				})
				return
			}

			c.Header("X-Content-Type-Options", "nosniff")
			c.Header("Cross-Origin-Resource-Policy", "same-origin")
			c.Header("Cache-Control", "private, max-age=300")
			c.Header("Content-Security-Policy", "default-src 'none'; sandbox")
			c.Header("Content-Disposition", disposition)
			c.Header("Content-Type", outContentType)
			if stream.Size > 0 {
				c.Header("Content-Length", strconv.FormatInt(stream.Size, 10))
			}
			c.Status(http.StatusOK)
			written, copyErr := io.Copy(c.Writer, io.LimitReader(stream.Body, maxProxyBytes))
			if copyErr != nil {
				log.Printf("[WARN] web: file proxy stream interrupted (%s): %s", fileID, mm.SanitizeSecret(copyErr.Error()))
				return
			}
			// For unknown/chunked upstream sizes, probe 1 extra byte (looping across zero-byte reads)
			// so oversized files abort instead of delivering a silently truncated 200 OK body.
			if stream.Size <= 0 && written == maxProxyBytes {
				if n, _ := io.CopyN(io.Discard, stream.Body, 1); n > 0 {
					log.Printf("[WARN] web: chunked file proxy exceeded %d bytes (%s); aborting stream", maxProxyBytes, fileID)
					panic(http.ErrAbortHandler)
				}
			}
		}
	}
	api.GET("/files/:file_id", serveProxiedFile(false))
	api.GET("/files/:file_id/thumbnail", serveProxiedFile(true))

	// Manual sync trigger
	api.POST("/sync", func(c *gin.Context) {
		if ctErr := checkRequestJSONContentType(c.Request); ctErr != nil {
			writeDecodeError(c, ctErr)
			return
		}
		var (
			result  any
			syncErr error
		)
		if cfg.Sync != nil {
			result, syncErr = cfg.Sync.SyncNow(c.Request.Context())
			if syncErr != nil {
				c.JSON(http.StatusBadGateway, gin.H{"detail": safeErrMsg(syncErr)})
				return
			}
		}
		status := syncStatus()
		broadcaster.Publish(map[string]any{
			"type":   "refresh",
			"reason": "manual_sync",
			"sync":   status,
		})
		c.JSON(http.StatusOK, gin.H{
			"ok":     true,
			"result": result,
			"sync":   status,
		})
	})

	// Historical backfill trigger
	api.POST("/sync/backfill", func(c *gin.Context) {
		var payload backfillPayload
		if decErr := decodeOptionalJSONBody(c.Request, &payload); decErr != nil {
			writeDecodeError(c, decErr)
			return
		}
		if payload.Hours < 0 || payload.Hours > maxBackfillHours {
			msg := fmt.Sprintf("hours must be between 0 and %d", maxBackfillHours)
			c.JSON(http.StatusBadRequest, gin.H{
				"error":  msg,
				"detail": msg,
				"code":   "invalid_backfill_hours",
			})
			return
		}
		if cfg.Sync == nil {
			c.JSON(http.StatusConflict, gin.H{
				"error":  ErrNotConnected.Error(),
				"detail": ErrNotConnected.Error(),
				"code":   "not_connected",
			})
			return
		}

		res, bfErr := cfg.Sync.Backfill(c.Request.Context(), payload.Hours)
		if bfErr != nil {
			var authErr *mm.AuthError
			switch {
			case errors.Is(bfErr, syncmgr.ErrInvalidBackfillHours):
				c.JSON(http.StatusBadRequest, gin.H{
					"error":  bfErr.Error(),
					"detail": bfErr.Error(),
					"code":   "invalid_backfill_hours",
				})
			case errors.Is(bfErr, syncmgr.ErrNotConnected):
				c.JSON(http.StatusConflict, gin.H{
					"error":  bfErr.Error(),
					"detail": bfErr.Error(),
					"code":   "not_connected",
				})
			case errors.As(bfErr, &authErr):
				c.JSON(http.StatusUnauthorized, gin.H{
					"error":  authErr.Error(),
					"detail": authErr.Error(),
					"code":   "auth_error",
				})
			default:
				msg := safeErrMsg(bfErr)
				c.JSON(http.StatusBadGateway, gin.H{
					"error":  msg,
					"detail": msg,
				})
			}
			return
		}

		status := syncStatus()
		broadcaster.Publish(map[string]any{
			"type":   "refresh",
			"reason": "backfill",
			"sync":   status,
		})
		c.JSON(http.StatusOK, gin.H{
			"ok":     true,
			"result": res,
			"sync":   status,
		})
	})

	// Cached users (+ optional local data/user_aliases.txt overrides) & channels for mention display and Settings autocomplete
	api.GET("/directory", func(c *gin.Context) {
		users, uErr := cfg.DB.ListUsers()
		if uErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"detail": safeErrMsg(uErr)})
			return
		}
		channels, chErr := cfg.DB.ListChannels()
		if chErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"detail": safeErrMsg(chErr)})
			return
		}

		dirUsers := make([]directoryUser, 0, len(users))
		idxByUser := make(map[string]int, len(users))
		for _, u := range users {
			uname := strings.TrimSpace(u.Username)
			if uname == "" {
				continue
			}
			key := strings.ToLower(uname)
			idxByUser[key] = len(dirUsers)
			dirUsers = append(dirUsers, directoryUser{
				ID:          u.ID,
				Username:    uname,
				DisplayName: u.DisplayName,
			})
		}

		aliasDir := strings.TrimSpace(cfg.Env.DataDir)
		if aliasDir == "" && cfg.Settings != nil {
			aliasDir = filepath.Dir(cfg.Settings.Path())
		}
		if aliases, aErr := config.LoadUserAliases(aliasDir); aErr != nil {
			log.Printf("[WARN] web: load %s failed: %s", config.UserAliasesFilename, safeErrMsg(aErr))
		} else if len(aliases) > 0 {
			for uname, display := range aliases {
				if idx, exists := idxByUser[uname]; exists {
					dirUsers[idx].DisplayName = display
				} else {
					idxByUser[uname] = len(dirUsers)
					dirUsers = append(dirUsers, directoryUser{
						Username:    uname,
						DisplayName: display,
					})
				}
			}
			sort.Slice(dirUsers, func(i, j int) bool {
				li := strings.ToLower(dirUsers[i].Username)
				lj := strings.ToLower(dirUsers[j].Username)
				if li != lj {
					return li < lj
				}
				return dirUsers[i].ID < dirUsers[j].ID
			})
		}

		dirChannels := make([]directoryChannel, 0, len(channels))
		for _, ch := range channels {
			chType := strings.ToUpper(strings.TrimSpace(ch.Type))
			if chType == "D" || chType == "G" {
				continue
			}
			dirChannels = append(dirChannels, directoryChannel{
				ID:          ch.ID,
				Name:        ch.Name,
				DisplayName: ch.DisplayName,
				Type:        ch.Type,
				TeamName:    ch.TeamName,
			})
		}

		c.JSON(http.StatusOK, gin.H{
			"users":    dirUsers,
			"channels": dirChannels,
		})
	})

	// User Settings
	api.GET("/settings", func(c *gin.Context) {
		c.JSON(http.StatusOK, cfg.Settings.Load())
	})

	api.PUT("/settings", func(c *gin.Context) {
		var parsed config.UserSettings
		if decErr := decodeJSONBody(c.Request, &parsed); decErr != nil {
			writeDecodeError(c, decErr)
			return
		}
		saved, saveErr := cfg.Settings.Save(parsed)
		if saveErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"detail": saveErr.Error()})
			return
		}
		broadcaster.Publish(map[string]any{
			"type":   "refresh",
			"reason": "settings_updated",
		})
		c.JSON(http.StatusOK, saved)
	})

	// Mattermost Connection (NEVER leaks raw PAT!)
	api.GET("/connection", func(c *gin.Context) {
		c.JSON(http.StatusOK, cfg.Connections.PublicView(cfg.Env))
	})

	api.PUT("/connection", func(c *gin.Context) {
		var payload connectionPatchPayload
		if decErr := decodeJSONBody(c.Request, &payload); decErr != nil {
			writeDecodeError(c, decErr)
			return
		}

		currentResolved := cfg.Connections.Resolve(cfg.Env)
		verifySSL := currentResolved.VerifySSL
		if payload.VerifySSL != nil {
			verifySSL = *payload.VerifySSL
		}

		// Preserve active env token if connection.json doesn't exist yet and user didn't replace
		// or clear it — ONLY when targeting the same Mattermost origin (never forward an env PAT
		// to a different host).
		effectiveToken := strings.TrimSpace(payload.MMToken)
		if !payload.ClearToken && effectiveToken == "" {
			if _, exists, loadErr := cfg.Connections.Load(); loadErr == nil && !exists {
				if strings.TrimSpace(cfg.Env.MMURL) == "" || config.SameOriginURL(cfg.Env.MMURL, payload.MMURL) {
					effectiveToken = strings.TrimSpace(cfg.Env.MMToken)
				}
			}
		}

		if _, saveErr := cfg.Connections.Save(payload.MMURL, effectiveToken, payload.ClearToken, verifySSL); saveErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"detail": safeErrMsg(saveErr)})
			return
		}

		resolved := cfg.Connections.Resolve(cfg.Env)
		if !cfg.Env.DemoMode && cfg.Sync != nil {
			cfg.Sync.Reload(resolved)
		}

		status := syncStatus()
		broadcaster.Publish(map[string]any{
			"type":   "refresh",
			"reason": "connection_updated",
			"sync":   status,
		})
		c.JSON(http.StatusOK, gin.H{
			"connection": cfg.Connections.PublicView(cfg.Env),
			"sync":       status,
		})
	})

	// External URL launcher for desktop mode
	api.POST("/open-url", func(c *gin.Context) {
		if !cfg.DesktopMode && cfg.OpenURL == nil {
			c.JSON(http.StatusForbidden, gin.H{
				"error":  "open-url is only available in desktop mode",
				"detail": "open-url is only available in desktop mode",
				"code":   "desktop_only",
			})
			return
		}
		var payload openURLPayload
		if decErr := decodeJSONBody(c.Request, &payload); decErr != nil {
			writeDecodeError(c, decErr)
			return
		}
		clean, valErr := ValidateExternalURL(payload.URL)
		if valErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"detail": valErr.Error()})
			return
		}
		if openErr := openURLFn(clean); openErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"detail": safeErrMsg(openErr)})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	// Reusable dedicated Mattermost window launcher for desktop mode (scoped to configured Mattermost origin)
	api.POST("/open-window", func(c *gin.Context) {
		var payload openURLPayload
		if decErr := decodeJSONBody(c.Request, &payload); decErr != nil {
			writeDecodeError(c, decErr)
			return
		}
		allowedOrigin := ""
		if cfg.Env.DemoMode {
			allowedOrigin = "https://demo.mattermost.local"
		} else if cfg.Connections != nil {
			allowedOrigin = cfg.Connections.Resolve(cfg.Env).MMURL
		} else {
			allowedOrigin = cfg.Env.MMURL
		}
		clean, valErr := validateSameOriginHTTPURL(payload.URL, allowedOrigin)
		if valErr != nil {
			switch {
			case errors.Is(valErr, errOriginMismatch):
				c.JSON(http.StatusForbidden, gin.H{
					"error":  valErr.Error(),
					"detail": valErr.Error(),
					"code":   "origin_mismatch",
				})
			case errors.Is(valErr, errOriginNotConfigured):
				c.JSON(http.StatusConflict, gin.H{
					"error":  valErr.Error(),
					"detail": valErr.Error(),
					"code":   "not_configured",
				})
			default:
				c.JSON(http.StatusBadRequest, gin.H{"detail": valErr.Error()})
			}
			return
		}
		if openErr := openWindowFn(clean); openErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"detail": safeErrMsg(openErr)})
			return
		}
		open := isWindowOpen()
		broadcaster.Publish(map[string]any{
			"type":        "window",
			"window_open": open,
		})
		c.JSON(http.StatusOK, gin.H{
			"ok":          true,
			"window_open": open,
		})
	})

	// Force-close dedicated reusable Mattermost window for desktop mode
	api.POST("/close-window", func(c *gin.Context) {
		if ctErr := checkRequestJSONContentType(c.Request); ctErr != nil {
			writeDecodeError(c, ctErr)
			return
		}
		if cfg.CloseWindow != nil {
			if closeErr := cfg.CloseWindow(); closeErr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"detail": safeErrMsg(closeErr)})
				return
			}
		}
		open := isWindowOpen()
		broadcaster.Publish(map[string]any{
			"type":        "window",
			"window_open": open,
		})
		c.JSON(http.StatusOK, gin.H{
			"ok":          true,
			"window_open": open,
		})
	})

	// SSE live events stream
	api.GET("/events", func(c *gin.Context) {
		c.Header("Content-Type", "text/event-stream")
		c.Header("Cache-Control", "no-cache")
		c.Header("Connection", "keep-alive")
		c.Header("X-Accel-Buffering", "no")
		c.Status(http.StatusOK)

		ch, unsub := broadcaster.Subscribe()
		defer unsub()

		initial, _ := json.Marshal(map[string]any{
			"type":        "connected",
			"sync":        syncStatus(),
			"window_open": isWindowOpen(),
		})
		if _, wErr := fmt.Fprintf(c.Writer, "data: %s\n\n", initial); wErr != nil {
			return
		}
		c.Writer.Flush()

		ticker := time.NewTicker(keepalive)
		defer ticker.Stop()

		ctx := c.Request.Context()
		for {
			select {
			case <-ctx.Done():
				return
			case msg, ok := <-ch:
				if !ok {
					return
				}
				if _, wErr := fmt.Fprintf(c.Writer, "data: %s\n\n", msg); wErr != nil {
					return
				}
				c.Writer.Flush()
			case <-ticker.C:
				if _, wErr := io.WriteString(c.Writer, ": keepalive\n\n"); wErr != nil {
					return
				}
				c.Writer.Flush()
			}
		}
	})

	return r, broadcaster, nil
}

func unescapeParam(raw string) string {
	if unescaped, err := url.PathUnescape(raw); err == nil {
		return unescaped
	}
	return raw
}

func normalizeEmojiName(raw string) string {
	return strings.ToLower(strings.Trim(strings.TrimSpace(raw), ":"))
}

func isValidProxyFileID(fileID string) bool {
	if mm.ValidateID(fileID) == nil {
		return true
	}
	return strings.HasPrefix(fileID, "demo-file-") && len(fileID) > len("demo-file-") && validDemoFileIDRe.MatchString(fileID)
}

func sanitizeDownloadFilename(raw, fallback string) string {
	s := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		s = s[idx+1:]
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == '"' || r == '\'' || r == ';' {
			continue
		}
		b.WriteRune(r)
	}
	clean := strings.TrimSpace(b.String())
	clean = strings.TrimLeft(clean, ".")
	clean = strings.TrimSpace(clean)
	clean = truncateRunes(clean, 180)
	if clean == "" {
		return fallback
	}
	return clean
}
