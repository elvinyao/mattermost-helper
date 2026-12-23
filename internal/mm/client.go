package mm

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	mathrand "math/rand/v2"
	"mime"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	"github.com/mattermost/mattermost/server/public/model"
)

const (
	defaultTimeout       = 20 * time.Second
	defaultMaxRetries    = 3
	defaultMaxBackoff    = 30 * time.Second
	defaultMaxJitter     = 250 * time.Millisecond
	defaultMaxTotalWait  = 45 * time.Second
	defaultSinceCap      = 1000
	defaultAfterPerPage  = 200
	maxExtraSincePages   = 25
	unixTimestampThresh  = 1_000_000_000
	maxErrorDetailRunes  = 200
)

var (
	mmIDRe         = regexp.MustCompile(`^[a-z0-9]{26}$`)
	emojiNameRe    = regexp.MustCompile(`^[a-z0-9_+-]{1,64}$`)
	urlUserinfoRe  = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*)://[^/\s?#@]+@`)
	bearerSecretRe = regexp.MustCompile(`(?i)\b(Bearer|Token)\s+[^\s"',;}\]]+`)
	jsonSecretRe   = regexp.MustCompile(`(?i)"([^"]*(?:token|secret|password|passwd)[^"]*)"\s*:\s*"(?:\\.|[^"\\])*"`)
	kvSecretRe     = regexp.MustCompile(`(?i)\b([a-z0-9_.-]*(?:token|secret|password|passwd)[a-z0-9_.-]*)\s*=\s*("[^"]*"|'[^']*'|[^\s&"',;}\]]+)`)
)

// ValidateID checks that id is a valid 26-character lowercase alphanumeric Mattermost ID.
func ValidateID(id string) error {
	if !mmIDRe.MatchString(id) {
		safe := truncateRunes(SanitizeSecret(id), 64)
		return &MattermostError{
			Message: fmt.Sprintf("invalid Mattermost ID %q: must match ^[a-z0-9]{26}$", safe),
		}
	}
	return nil
}

// NormalizeEmojiName trims whitespace and surrounding colons, lowercases, and validates
// the Mattermost emoji shortcode against ^[a-z0-9_+-]{1,64}$.
func NormalizeEmojiName(raw string) (string, error) {
	clean := strings.ToLower(strings.Trim(strings.TrimSpace(raw), ":"))
	if !emojiNameRe.MatchString(clean) {
		safe := truncateRunes(SanitizeSecret(raw), 64)
		return "", &MattermostError{
			Message: fmt.Sprintf("invalid emoji name %q: must match ^[a-z0-9_+-]{1,64}$", safe),
		}
	}
	return clean, nil
}

// SanitizeSecret redacts Bearer tokens, URL userinfo credentials, and token/secret/password
// key-value or JSON fields from error messages and log lines.
func SanitizeSecret(s string) string {
	if s == "" {
		return ""
	}
	out := urlUserinfoRe.ReplaceAllString(s, "${1}://[REDACTED]@")
	out = bearerSecretRe.ReplaceAllString(out, "${1} [REDACTED]")
	out = jsonSecretRe.ReplaceAllString(out, `"${1}":"[REDACTED]"`)
	out = kvSecretRe.ReplaceAllString(out, "${1}=[REDACTED]")
	return out
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}

// MattermostError represents a non-2xx Mattermost API or transport failure.
type MattermostError struct {
	Message    string
	StatusCode int
	Err        error
}

func (e *MattermostError) Error() string {
	if e.Message != "" {
		return SanitizeSecret(e.Message)
	}
	if e.Err != nil {
		return SanitizeSecret(e.Err.Error())
	}
	return fmt.Sprintf("Mattermost API error (%d)", e.StatusCode)
}

func (e *MattermostError) Unwrap() error {
	return e.Err
}

// AuthError is returned on HTTP 401 (or 403 on session-level endpoints /users/me, /users/me/teams,
// and WebSocket handshake) or WebSocket auth failure so sync stops reconnect storms.
type AuthError struct {
	Message    string
	StatusCode int
	Err        error
}

func (e *AuthError) Error() string {
	if e.Message != "" {
		return SanitizeSecret(e.Message)
	}
	if e.Err != nil {
		return SanitizeSecret(e.Err.Error())
	}
	return fmt.Sprintf("Mattermost authentication failed (%d)", e.StatusCode)
}

func (e *AuthError) Unwrap() error {
	return e.Err
}

// PermissionError is returned on HTTP 403 for resource-scoped endpoints (channels, posts, users,
// threads, search, reactions, CreatePost) so callers can skip or surface permission errors without
// entering global auth_error state.
type PermissionError struct {
	StatusCode int
	Message    string
	Err        error
}

func (e *PermissionError) Error() string {
	if e.Message != "" {
		return SanitizeSecret(e.Message)
	}
	if e.Err != nil {
		return SanitizeSecret(e.Err.Error())
	}
	return fmt.Sprintf("Mattermost permission denied (%d)", e.StatusCode)
}

func (e *PermissionError) Unwrap() error {
	return e.Err
}

// OutcomeUnknownError is returned for write requests (CreatePost) that fail after the request
// bytes may have been transmitted to the server, so callers avoid automatic duplicate retries.
type OutcomeUnknownError struct {
	Message string
	Err     error
}

func (e *OutcomeUnknownError) Error() string {
	if e.Message != "" {
		return SanitizeSecret(e.Message)
	}
	if e.Err != nil {
		return SanitizeSecret(e.Err.Error())
	}
	return "Mattermost write outcome unknown"
}

func (e *OutcomeUnknownError) Unwrap() error {
	return e.Err
}

// RateLimitError is returned when HTTP 429 retries are exhausted, total retry wait budget is
// exceeded, or a zero-retry write receives HTTP 429.
type RateLimitError struct {
	Message    string
	StatusCode int
	RetryAfter time.Duration
	Err        error
}

func (e *RateLimitError) Error() string {
	if e.Message != "" {
		return SanitizeSecret(e.Message)
	}
	if e.Err != nil {
		return SanitizeSecret(e.Err.Error())
	}
	return "Mattermost rate limit exceeded (429)"
}

func (e *RateLimitError) Unwrap() error {
	return e.Err
}

// WSConn abstracts a live Mattermost WebSocket connection for deterministic testing.
type WSConn interface {
	Events() <-chan *model.WebSocketEvent
	Responses() <-chan *model.WebSocketResponse
	PingTimeouts() <-chan bool
	ListenError() error
	Close() error
}

// API is the Mattermost REST + WebSocket interface consumed by internal/sync.
type API interface {
	GetMe(ctx context.Context) (*model.User, error)
	GetTeams(ctx context.Context) ([]*model.Team, error)
	GetChannels(ctx context.Context) ([]*model.Channel, error)
	GetTeamChannels(ctx context.Context, teamID string) ([]*model.Channel, error)
	GetChannel(ctx context.Context, channelID string) (*model.Channel, error)
	GetUser(ctx context.Context, userID string) (*model.User, error)
	GetChannelPostsSince(ctx context.Context, channelID string, sinceMs int64) (*model.PostList, error)
	GetPostsBefore(ctx context.Context, channelID, postID string, page, perPage int) (*model.PostList, error)
	GetPostsAfter(ctx context.Context, channelID, postID string, page, perPage int) (*model.PostList, error)
	GetPost(ctx context.Context, postID string) (*model.Post, error)
	CreatePost(ctx context.Context, post *model.Post) (*model.Post, error)
	GetPostThread(ctx context.Context, postID string) (*model.PostList, error)
	GetUserThreads(ctx context.Context, teamID string, sinceMs int64) ([]*model.ThreadResponse, error)
	SearchPosts(ctx context.Context, teamID, terms string) (*model.PostList, error)
	GetFileInfosForPost(ctx context.Context, postID string) ([]*model.FileInfo, error)
	GetPostReactions(ctx context.Context, postID string) ([]*model.Reaction, error)
	GetReactions(ctx context.Context, postID string) ([]*model.Reaction, error)
	SaveReaction(ctx context.Context, reaction *model.Reaction) (*model.Reaction, error)
	DeleteReaction(ctx context.Context, reaction *model.Reaction) error
	DownloadFile(ctx context.Context, fileID string, thumbnail bool) (body io.ReadCloser, contentType string, filename string, size int64, err error)
	DialWebSocket(ctx context.Context, connID string, seq int64) (WSConn, error)
	Close() error
}

// SleepFunc sleeps for d or returns early if ctx is cancelled.
type SleepFunc func(ctx context.Context, d time.Duration) error

func defaultSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Option customizes a Client.
type Option func(*Client)

// WithHTTPClient injects a custom *http.Client (caller owns its lifecycle).
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) {
		if hc != nil {
			c.httpClient = hc
			c.ownsHTTPClient = false
		}
	}
}

// WithTimeout configures the HTTP & WebSocket handshake timeout.
func WithTimeout(d time.Duration) Option {
	return func(c *Client) {
		if d > 0 {
			c.timeout = d
		}
	}
}

// WithMaxRetries sets how many times HTTP 429 responses are retried.
func WithMaxRetries(n int) Option {
	return func(c *Client) {
		if n >= 0 {
			c.maxRetries = n
		}
	}
}

// WithMaxBackoff sets the upper bound for rate-limit and 429 retry waits.
func WithMaxBackoff(d time.Duration) Option {
	return func(c *Client) {
		if d > 0 {
			c.maxBackoff = d
		}
	}
}

// WithSinceCap overrides the post count threshold that triggers GetPostsAfter pagination.
func WithSinceCap(cap int) Option {
	return func(c *Client) {
		if cap > 0 {
			c.sinceCap = cap
		}
	}
}

// WithSleepFunc overrides sleeping (for deterministic unit tests).
func WithSleepFunc(fn SleepFunc) Option {
	return func(c *Client) {
		if fn != nil {
			c.sleep = fn
		}
	}
}

// WithJitterFunc overrides bounded retry jitter generation (for deterministic unit tests).
func WithJitterFunc(fn func(max time.Duration) time.Duration) Option {
	return func(c *Client) {
		if fn != nil {
			c.jitter = fn
		}
	}
}

// WithMaxTotalWait sets the maximum cumulative backoff wait budget for a single read call.
func WithMaxTotalWait(d time.Duration) Option {
	return func(c *Client) {
		if d > 0 {
			c.maxTotalWait = d
		}
	}
}

// WithCertFile sets a PEM CA bundle path (defaults to SSL_CERT_FILE env var when empty).
func WithCertFile(path string) Option {
	return func(c *Client) {
		c.certFile = strings.TrimSpace(path)
	}
}

func defaultJitter(max time.Duration) time.Duration {
	if max <= 0 {
		return 0
	}
	return time.Duration(mathrand.Int64N(int64(max) + 1))
}

// Client wraps the official Mattermost Go SDK Client4 and WebSocketClient with
// rate-limit awareness, capped 429 backoff, custom TLS/proxy support, and typed auth errors.
type Client struct {
	baseURL        string
	token          string
	verifySSL      bool
	certFile       string
	timeout        time.Duration
	maxRetries     int
	maxBackoff     time.Duration
	maxTotalWait   time.Duration
	sinceCap       int
	sleep          SleepFunc
	jitter         func(max time.Duration) time.Duration
	tlsConfig      *tls.Config
	httpClient     *http.Client
	downloadClient *http.Client
	ownsHTTPClient bool
	api            *model.Client4

	rateMu             sync.Mutex
	rateLimitRemaining *int
	rateLimitResetAt   time.Time
}

var _ API = (*Client)(nil)

// NewClient constructs a Mattermost REST + WebSocket client.
func NewClient(baseURL, token string, verifySSL bool, opts ...Option) (*Client, error) {
	c := &Client{
		baseURL:        strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		token:          strings.TrimSpace(token),
		verifySSL:      verifySSL,
		timeout:        defaultTimeout,
		maxRetries:     defaultMaxRetries,
		maxBackoff:     defaultMaxBackoff,
		maxTotalWait:   defaultMaxTotalWait,
		sinceCap:       defaultSinceCap,
		sleep:          defaultSleep,
		jitter:         defaultJitter,
		ownsHTTPClient: true,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}

	tlsCfg, err := buildTLSConfig(c.verifySSL, c.certFile)
	if err != nil {
		return nil, err
	}
	c.tlsConfig = tlsCfg

	if c.httpClient == nil {
		// Clone tlsCfg before assigning to http.Transport so ForceAttemptHTTP2
		// never mutates c.tlsConfig.NextProtos in place with "h2".
		var transportTLS *tls.Config
		if tlsCfg != nil {
			transportTLS = tlsCfg.Clone()
		}
		tr := &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			TLSClientConfig:       transportTLS,
			DialContext:           (&net.Dialer{Timeout: c.timeout, KeepAlive: 30 * time.Second}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          32,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: c.timeout,
		}
		c.httpClient = &http.Client{
			Transport: tr,
			Timeout:   c.timeout,
		}
		// Streaming file downloads share the same TLS/proxy transport and header timeout,
		// without capping the full body-read duration to c.timeout.
		c.downloadClient = &http.Client{
			Transport: tr,
			Timeout:   0,
		}
	} else {
		if c.tlsConfig == nil {
			if tr, ok := c.httpClient.Transport.(*http.Transport); ok && tr.TLSClientConfig != nil {
				c.tlsConfig = tr.TLSClientConfig.Clone()
			}
		}
		dlCopy := *c.httpClient
		dlCopy.Timeout = 0
		if tr, ok := dlCopy.Transport.(*http.Transport); ok && tr.ResponseHeaderTimeout == 0 {
			trClone := tr.Clone()
			trClone.ResponseHeaderTimeout = c.timeout
			dlCopy.Transport = trClone
		}
		c.downloadClient = &dlCopy
	}

	api := model.NewAPIv4Client(c.baseURL)
	api.HTTPClient = c.httpClient
	api.HTTPHeader = map[string]string{
		"Accept": "application/json",
	}
	if c.token != "" {
		api.SetToken(c.token)
	}
	c.api = api
	return c, nil
}

// String redacts the authentication token and any URL userinfo.
func (c *Client) String() string {
	return fmt.Sprintf("mm.Client{baseURL:%q verifySSL:%t}", SanitizeSecret(c.baseURL), c.verifySSL)
}

// GoString redacts the authentication token.
func (c *Client) GoString() string {
	return c.String()
}

// Close releases idle HTTP connections if owned by this Client.
func (c *Client) Close() error {
	if c.ownsHTTPClient && c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
	return nil
}

func buildTLSConfig(verifySSL bool, explicitCertFile string) (*tls.Config, error) {
	if !verifySSL {
		return &tls.Config{InsecureSkipVerify: true}, nil //nolint:gosec // user explicitly disabled TLS verification
	}
	certPath := strings.TrimSpace(explicitCertFile)
	if certPath == "" {
		certPath = strings.TrimSpace(os.Getenv("SSL_CERT_FILE"))
	}
	if certPath == "" {
		return nil, nil
	}
	pemBytes, err := os.ReadFile(certPath)
	if err != nil {
		return nil, fmt.Errorf("read SSL_CERT_FILE %q: %w", certPath, err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, fmt.Errorf("parse SSL_CERT_FILE %q: no valid PEM certificates found", certPath)
	}
	return &tls.Config{RootCAs: pool}, nil
}

// BuildWSBaseURL converts an http(s) Mattermost base URL into a ws(s) base URL.
func BuildWSBaseURL(mmURL string) string {
	clean := strings.TrimRight(strings.TrimSpace(mmURL), "/")
	parsed, err := url.Parse(clean)
	if err != nil || parsed.Host == "" {
		return clean
	}
	scheme := "ws"
	if strings.EqualFold(parsed.Scheme, "https") || strings.EqualFold(parsed.Scheme, "wss") {
		scheme = "wss"
	}
	basePath := strings.TrimRight(parsed.Path, "/")
	return fmt.Sprintf("%s://%s%s", scheme, parsed.Host, basePath)
}

// BuildWSURL builds the full WebSocket endpoint URL including optional Reliable WS parameters.
func BuildWSURL(mmURL, connID string, seq int64) string {
	base := BuildWSBaseURL(mmURL) + model.APIURLSuffix + "/websocket"
	if connID == "" {
		return base
	}
	q := url.Values{}
	q.Set("connection_id", connID)
	q.Set("sequence_number", strconv.FormatInt(seq, 10))
	return base + "?" + q.Encode()
}

// ExtractSortedPosts returns unique non-nil posts from a PostList sorted oldest-first by (CreateAt, Id).
func ExtractSortedPosts(postList *model.PostList) []*model.Post {
	if postList == nil || len(postList.Posts) == 0 {
		return nil
	}
	posts := make([]*model.Post, 0, len(postList.Posts))
	for _, p := range postList.Posts {
		if p != nil {
			posts = append(posts, p)
		}
	}
	sort.Slice(posts, func(i, j int) bool {
		if posts[i].CreateAt != posts[j].CreateAt {
			return posts[i].CreateAt < posts[j].CreateAt
		}
		return posts[i].Id < posts[j].Id
	})
	return posts
}

func parseResetDelay(headers http.Header, now time.Time) (time.Duration, bool) {
	if headers == nil {
		return 0, false
	}
	if retryAfter := strings.TrimSpace(headers.Get("Retry-After")); retryAfter != "" {
		if secs, err := strconv.ParseFloat(retryAfter, 64); err == nil && !math.IsNaN(secs) && !math.IsInf(secs, 0) {
			if secs < 0 {
				secs = 0
			}
			return time.Duration(secs * float64(time.Second)), true
		}
		if ts, err := http.ParseTime(retryAfter); err == nil {
			delay := ts.Sub(now)
			if delay < 0 {
				delay = 0
			}
			return delay, true
		}
	}
	if resetRaw := strings.TrimSpace(headers.Get("X-Ratelimit-Reset")); resetRaw != "" {
		resetVal, err := strconv.ParseFloat(resetRaw, 64)
		if err != nil || math.IsNaN(resetVal) || math.IsInf(resetVal, 0) {
			return 0, false
		}
		// Mattermost may emit seconds-until-reset or a Unix timestamp.
		if resetVal > unixTimestampThresh {
			secs := resetVal - float64(now.UnixNano())/float64(time.Second)
			if secs < 0 {
				secs = 0
			}
			return time.Duration(secs * float64(time.Second)), true
		}
		if resetVal < 0 {
			resetVal = 0
		}
		return time.Duration(resetVal * float64(time.Second)), true
	}
	return 0, false
}

func parseIntHeader(headers http.Header, name string) (int, bool) {
	if headers == nil {
		return 0, false
	}
	raw := strings.TrimSpace(headers.Get(name))
	if raw == "" {
		return 0, false
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, false
	}
	return v, true
}

func (c *Client) updateRateLimitState(headers http.Header) {
	if headers == nil {
		return
	}
	remaining, hasRem := parseIntHeader(headers, "X-Ratelimit-Remaining")
	delay, hasDelay := parseResetDelay(headers, time.Now())

	c.rateMu.Lock()
	defer c.rateMu.Unlock()

	if hasRem {
		v := remaining
		c.rateLimitRemaining = &v
	}
	if hasRem && remaining == 0 && hasDelay {
		capped := delay
		if capped > c.maxBackoff {
			capped = c.maxBackoff
		}
		c.rateLimitResetAt = time.Now().Add(capped)
	} else if hasRem && remaining > 0 {
		c.rateLimitResetAt = time.Time{}
	}
}

func (c *Client) resetRateLimitWindow() {
	c.rateMu.Lock()
	c.rateLimitRemaining = nil
	c.rateLimitResetAt = time.Time{}
	c.rateMu.Unlock()
}

func (c *Client) respectRateLimitWindow(ctx context.Context) (time.Duration, error) {
	var waitFor time.Duration
	c.rateMu.Lock()
	if c.rateLimitRemaining != nil && *c.rateLimitRemaining == 0 && !c.rateLimitResetAt.IsZero() {
		waitFor = time.Until(c.rateLimitResetAt)
		if waitFor > c.maxBackoff {
			waitFor = c.maxBackoff
		}
		if c.maxTotalWait > 0 && waitFor > c.maxTotalWait {
			waitFor = c.maxTotalWait
		}
		c.rateLimitRemaining = nil
		c.rateLimitResetAt = time.Time{}
	}
	c.rateMu.Unlock()

	if waitFor > 0 {
		if err := c.sleep(ctx, waitFor); err != nil {
			return 0, err
		}
		return waitFor, nil
	}
	return 0, nil
}

func (c *Client) boundedJitter() time.Duration {
	if c.jitter == nil {
		return 0
	}
	j := c.jitter(defaultMaxJitter)
	if j < 0 {
		return 0
	}
	if j > defaultMaxJitter {
		return defaultMaxJitter
	}
	return j
}

func extractStatusCode(resp *model.Response, err error) int {
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	if status == 0 && err != nil {
		// Use errors.As instead of model.AsAppError (which fabricates a fake 500 AppError on transport errors).
		var appErr *model.AppError
		if errors.As(err, &appErr) && appErr != nil {
			status = appErr.StatusCode
		}
	}
	return status
}

func extractErrorDetail(err error, status int) string {
	if err == nil {
		return http.StatusText(status)
	}
	var raw string
	var appErr *model.AppError
	if errors.As(err, &appErr) && appErr != nil {
		msg := strings.TrimSpace(appErr.Message)
		detail := strings.TrimSpace(appErr.DetailedError)
		if msg != "" && msg != appErr.Id {
			raw = msg
		} else if detail != "" {
			raw = detail
		} else if unwrapped := appErr.Unwrap(); unwrapped != nil {
			raw = strings.TrimSpace(unwrapped.Error())
		} else if msg != "" {
			raw = msg
		}
	}
	if raw == "" {
		raw = strings.TrimSpace(err.Error())
	}
	if raw == "" {
		return http.StatusText(status)
	}
	return truncateRunes(SanitizeSecret(raw), maxErrorDetailRunes)
}

func isPreConnectError(err error) bool {
	if err == nil {
		return false
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	if errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETUNREACH) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}
	var certErr x509.UnknownAuthorityError
	if errors.As(err, &certErr) {
		return true
	}
	var hostErr x509.HostnameError
	if errors.As(err, &hostErr) {
		return true
	}
	var recordErr tls.RecordHeaderError
	if errors.As(err, &recordErr) {
		return true
	}
	return false
}

func doWithRetry[T any](
	ctx context.Context,
	c *Client,
	op string,
	authOn403 bool,
	call func() (T, *model.Response, error),
) (T, error) {
	var zero T
	var totalWait time.Duration

	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		proactiveWait, err := c.respectRateLimitWindow(ctx)
		if err != nil {
			return zero, err
		}
		totalWait += proactiveWait

		res, resp, err := call()
		if resp != nil && resp.Header != nil {
			c.updateRateLimitState(resp.Header)
		}
		if err == nil {
			return res, nil
		}
		if ctx.Err() != nil {
			return zero, ctx.Err()
		}

		status := extractStatusCode(resp, err)
		detail := extractErrorDetail(err, status)

		if status == http.StatusUnauthorized || (status == http.StatusForbidden && authOn403) {
			return zero, &AuthError{
				StatusCode: status,
				Message:    fmt.Sprintf("Mattermost authentication failed (%d): %s", status, detail),
				Err:        err,
			}
		}
		if status == http.StatusForbidden {
			return zero, &PermissionError{
				StatusCode: status,
				Message:    fmt.Sprintf("Mattermost permission denied (403) on %s: %s", op, detail),
				Err:        err,
			}
		}

		if status == http.StatusTooManyRequests {
			var hdr http.Header
			if resp != nil {
				hdr = resp.Header
			}
			headerDelay, _ := parseResetDelay(hdr, time.Now())
			expDelay := time.Duration(1<<attempt) * time.Second
			if expDelay > c.maxBackoff {
				expDelay = c.maxBackoff
			}
			wait := headerDelay
			if expDelay > wait {
				wait = expDelay
			}
			wait += c.boundedJitter()
			if wait > c.maxBackoff {
				wait = c.maxBackoff
			}

			retryAfter := headerDelay
			if retryAfter <= 0 {
				retryAfter = wait
			}

			if attempt >= c.maxRetries {
				return zero, &RateLimitError{
					StatusCode: http.StatusTooManyRequests,
					RetryAfter: retryAfter,
					Message:    fmt.Sprintf("Mattermost rate limit exceeded on %s after %d attempts", op, c.maxRetries+1),
					Err:        err,
				}
			}
			if c.maxTotalWait > 0 && totalWait+wait > c.maxTotalWait {
				return zero, &RateLimitError{
					StatusCode: http.StatusTooManyRequests,
					RetryAfter: retryAfter,
					Message:    fmt.Sprintf("Mattermost rate limit wait budget (%s) exceeded on %s", c.maxTotalWait, op),
					Err:        err,
				}
			}
			if sleepErr := c.sleep(ctx, wait); sleepErr != nil {
				return zero, sleepErr
			}
			totalWait += wait
			// Clear tracked rate-limit window after backoff so retry never double-sleeps.
			c.resetRateLimitWindow()
			continue
		}

		if status > 0 {
			return zero, &MattermostError{
				StatusCode: status,
				Message:    fmt.Sprintf("Mattermost API error %d on %s: %s", status, op, detail),
				Err:        err,
			}
		}
		return zero, &MattermostError{
			Message: fmt.Sprintf("Request %s failed: %s", op, detail),
			Err:     err,
		}
	}

	return zero, &RateLimitError{
		StatusCode: http.StatusTooManyRequests,
		Message:    fmt.Sprintf("Mattermost rate limit exceeded on %s", op),
	}
}

// doWrite executes a non-idempotent write request with ZERO automatic retries.
// It distinguishes pre-connect failures (*MattermostError) from post-send failures (*OutcomeUnknownError).
func doWrite[T any](
	ctx context.Context,
	c *Client,
	op string,
	call func(reqCtx context.Context) (T, *model.Response, error),
) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}

	var wroteRequest atomic.Bool
	trace := &httptrace.ClientTrace{
		WroteHeaders: func() {
			wroteRequest.Store(true)
		},
		WroteRequest: func(httptrace.WroteRequestInfo) {
			wroteRequest.Store(true)
		},
	}
	reqCtx := httptrace.WithClientTrace(ctx, trace)

	res, resp, err := call(reqCtx)
	if resp != nil && resp.Header != nil {
		c.updateRateLimitState(resp.Header)
	}
	if err == nil {
		return res, nil
	}

	if errors.Is(ctx.Err(), context.Canceled) {
		return zero, ctx.Err()
	}

	status := extractStatusCode(resp, err)
	detail := extractErrorDetail(err, status)

	if ctx.Err() != nil {
		if status == 0 && wroteRequest.Load() {
			return zero, &OutcomeUnknownError{
				Message: fmt.Sprintf("Request %s may have been sent before timeout: %s", op, detail),
				Err:     err,
			}
		}
		return zero, ctx.Err()
	}

	if status == http.StatusUnauthorized {
		return zero, &AuthError{
			StatusCode: status,
			Message:    fmt.Sprintf("Mattermost authentication failed (%d): %s", status, detail),
			Err:        err,
		}
	}
	if status == http.StatusForbidden {
		return zero, &PermissionError{
			StatusCode: status,
			Message:    fmt.Sprintf("Mattermost permission denied (403) on %s: %s", op, detail),
			Err:        err,
		}
	}
	if status == http.StatusTooManyRequests {
		var hdr http.Header
		if resp != nil {
			hdr = resp.Header
		}
		delay, _ := parseResetDelay(hdr, time.Now())
		return zero, &RateLimitError{
			StatusCode: http.StatusTooManyRequests,
			RetryAfter: delay,
			Message:    fmt.Sprintf("Mattermost rate limit exceeded on %s: %s", op, detail),
			Err:        err,
		}
	}
	if status > 0 {
		return zero, &MattermostError{
			StatusCode: status,
			Message:    fmt.Sprintf("Mattermost API error %d on %s: %s", status, op, detail),
			Err:        err,
		}
	}

	var opErr *net.OpError
	isReadOrWriteOp := errors.As(err, &opErr) && (opErr.Op == "read" || opErr.Op == "write")
	if wroteRequest.Load() || (!isPreConnectError(err) && (errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		isReadOrWriteOp)) {
		return zero, &OutcomeUnknownError{
			Message: fmt.Sprintf("Request %s may have been sent but response was not received: %s", op, detail),
			Err:     err,
		}
	}
	return zero, &MattermostError{
		Message: fmt.Sprintf("Request %s failed: %s", op, detail),
		Err:     err,
	}
}

func (c *Client) GetMe(ctx context.Context) (*model.User, error) {
	return doWithRetry(ctx, c, "GET /users/me", true, func() (*model.User, *model.Response, error) {
		return c.api.GetMe(ctx, "")
	})
}

func (c *Client) GetTeams(ctx context.Context) ([]*model.Team, error) {
	teams, err := doWithRetry(ctx, c, "GET /users/me/teams", true, func() ([]*model.Team, *model.Response, error) {
		return c.api.GetTeamsForUser(ctx, "me", "")
	})
	if err != nil {
		return nil, err
	}
	if teams == nil {
		return []*model.Team{}, nil
	}
	return teams, nil
}

func (c *Client) GetChannels(ctx context.Context) ([]*model.Channel, error) {
	channels, err := doWithRetry(ctx, c, "GET /users/me/channels", false, func() ([]*model.Channel, *model.Response, error) {
		return c.api.GetChannelsForUserWithLastDeleteAt(ctx, "me", 0)
	})
	if err != nil {
		return nil, err
	}
	if channels == nil {
		return []*model.Channel{}, nil
	}
	return channels, nil
}

func (c *Client) GetTeamChannels(ctx context.Context, teamID string) ([]*model.Channel, error) {
	if err := ValidateID(teamID); err != nil {
		return nil, err
	}
	op := fmt.Sprintf("GET /users/me/teams/%s/channels", teamID)
	channels, err := doWithRetry(ctx, c, op, false, func() ([]*model.Channel, *model.Response, error) {
		return c.api.GetChannelsForTeamForUser(ctx, teamID, "me", false, "")
	})
	if err != nil {
		return nil, err
	}
	if channels == nil {
		return []*model.Channel{}, nil
	}
	return channels, nil
}

func (c *Client) GetChannel(ctx context.Context, channelID string) (*model.Channel, error) {
	if err := ValidateID(channelID); err != nil {
		return nil, err
	}
	op := fmt.Sprintf("GET /channels/%s", channelID)
	return doWithRetry(ctx, c, op, false, func() (*model.Channel, *model.Response, error) {
		return c.api.GetChannel(ctx, channelID)
	})
}

func (c *Client) GetUser(ctx context.Context, userID string) (*model.User, error) {
	if err := ValidateID(userID); err != nil {
		return nil, err
	}
	op := fmt.Sprintf("GET /users/%s", userID)
	return doWithRetry(ctx, c, op, false, func() (*model.User, *model.Response, error) {
		return c.api.GetUser(ctx, userID, "")
	})
}

func (c *Client) GetPostsBefore(ctx context.Context, channelID, postID string, page, perPage int) (*model.PostList, error) {
	if err := ValidateID(channelID); err != nil {
		return nil, err
	}
	if err := ValidateID(postID); err != nil {
		return nil, err
	}
	if page < 0 {
		page = 0
	}
	if perPage <= 0 {
		perPage = 20
	}
	op := fmt.Sprintf("GET /channels/%s/posts?before=%s", channelID, postID)
	pl, err := doWithRetry(ctx, c, op, false, func() (*model.PostList, *model.Response, error) {
		return c.api.GetPostsBefore(ctx, channelID, postID, page, perPage, "", false, false)
	})
	if err != nil {
		return nil, err
	}
	if pl == nil {
		return model.NewPostList(), nil
	}
	if pl.Posts == nil {
		pl.Posts = map[string]*model.Post{}
	}
	return pl, nil
}

func (c *Client) GetPostsAfter(ctx context.Context, channelID, postID string, page, perPage int) (*model.PostList, error) {
	if err := ValidateID(channelID); err != nil {
		return nil, err
	}
	if err := ValidateID(postID); err != nil {
		return nil, err
	}
	if page < 0 {
		page = 0
	}
	if perPage <= 0 {
		perPage = 20
	}
	op := fmt.Sprintf("GET /channels/%s/posts?after=%s", channelID, postID)
	pl, err := doWithRetry(ctx, c, op, false, func() (*model.PostList, *model.Response, error) {
		return c.api.GetPostsAfter(ctx, channelID, postID, page, perPage, "", false, false)
	})
	if err != nil {
		return nil, err
	}
	if pl == nil {
		return model.NewPostList(), nil
	}
	if pl.Posts == nil {
		pl.Posts = map[string]*model.Post{}
	}
	return pl, nil
}

func (c *Client) getChannelPostsAfter(ctx context.Context, channelID, afterPostID string, perPage int) (*model.PostList, error) {
	return c.GetPostsAfter(ctx, channelID, afterPostID, 0, perPage)
}

// GetChannelPostsSince fetches posts updated since sinceMs and paginates past Mattermost's
// 1000-post `since` cap using GetPostsAfter(perPage=200).
func (c *Client) GetChannelPostsSince(ctx context.Context, channelID string, sinceMs int64) (*model.PostList, error) {
	if err := ValidateID(channelID); err != nil {
		return nil, err
	}
	op := fmt.Sprintf("GET /channels/%s/posts?since=%d", channelID, sinceMs)
	initial, err := doWithRetry(ctx, c, op, false, func() (*model.PostList, *model.Response, error) {
		return c.api.GetPostsSince(ctx, channelID, sinceMs, false)
	})
	if err != nil {
		return nil, err
	}

	merged := model.NewPostList()
	seenOrder := make(map[string]struct{})
	if initial != nil {
		for _, id := range initial.Order {
			if _, ok := seenOrder[id]; !ok {
				merged.Order = append(merged.Order, id)
				seenOrder[id] = struct{}{}
			}
		}
		for pid, p := range initial.Posts {
			if p != nil {
				merged.Posts[pid] = p
			}
		}
	}

	// Mattermost caps `since` queries at 1000 posts and forbids combining `since` with `after`.
	if len(merged.Posts) >= c.sinceCap {
		for range maxExtraSincePages {
			sorted := ExtractSortedPosts(merged)
			if len(sorted) == 0 {
				break
			}
			newestID := sorted[len(sorted)-1].Id
			page, err := c.getChannelPostsAfter(ctx, channelID, newestID, defaultAfterPerPage)
			if err != nil {
				return nil, err
			}
			newCount := 0
			for pid, p := range page.Posts {
				if p == nil {
					continue
				}
				if _, exists := merged.Posts[pid]; !exists {
					merged.Posts[pid] = p
					newCount++
				}
				if _, ok := seenOrder[pid]; !ok {
					merged.Order = append(merged.Order, pid)
					seenOrder[pid] = struct{}{}
				}
			}
			if newCount == 0 || len(page.Posts) < defaultAfterPerPage {
				break
			}
		}
	}

	return merged, nil
}

func (c *Client) GetPost(ctx context.Context, postID string) (*model.Post, error) {
	if err := ValidateID(postID); err != nil {
		return nil, err
	}
	op := fmt.Sprintf("GET /posts/%s", postID)
	return doWithRetry(ctx, c, op, false, func() (*model.Post, *model.Response, error) {
		return c.api.GetPost(ctx, postID, "")
	})
}

func (c *Client) CreatePost(ctx context.Context, post *model.Post) (*model.Post, error) {
	if post == nil {
		return nil, &MattermostError{Message: "CreatePost requires a non-nil post"}
	}
	if err := ValidateID(post.ChannelId); err != nil {
		return nil, err
	}
	if post.RootId != "" {
		if err := ValidateID(post.RootId); err != nil {
			return nil, err
		}
	}
	return doWrite(ctx, c, "POST /posts", func(reqCtx context.Context) (*model.Post, *model.Response, error) {
		return c.api.CreatePost(reqCtx, post)
	})
}

func (c *Client) GetPostThread(ctx context.Context, postID string) (*model.PostList, error) {
	if err := ValidateID(postID); err != nil {
		return nil, err
	}
	op := fmt.Sprintf("GET /posts/%s/thread", postID)
	pl, err := doWithRetry(ctx, c, op, false, func() (*model.PostList, *model.Response, error) {
		return c.api.GetPostThread(ctx, postID, "", false)
	})
	if err != nil {
		return nil, err
	}
	if pl == nil {
		return model.NewPostList(), nil
	}
	if pl.Posts == nil {
		pl.Posts = map[string]*model.Post{}
	}
	return pl, nil
}

// GetUserThreads fetches CRT user threads, returning (nil, nil) gracefully on HTTP 400/404/501.
func (c *Client) GetUserThreads(ctx context.Context, teamID string, sinceMs int64) ([]*model.ThreadResponse, error) {
	if err := ValidateID(teamID); err != nil {
		return nil, err
	}
	opts := model.GetUserThreadsOpts{
		Extended: true,
	}
	if sinceMs > 0 {
		opts.Since = uint64(sinceMs)
	}
	op := fmt.Sprintf("GET /users/me/teams/%s/threads", teamID)
	threads, err := doWithRetry(ctx, c, op, false, func() (*model.Threads, *model.Response, error) {
		return c.api.GetUserThreads(ctx, "me", teamID, opts)
	})
	if err != nil {
		var authErr *AuthError
		if errors.As(err, &authErr) {
			return nil, err
		}
		var mmErr *MattermostError
		if errors.As(err, &mmErr) && (mmErr.StatusCode == http.StatusBadRequest ||
			mmErr.StatusCode == http.StatusNotFound ||
			mmErr.StatusCode == http.StatusNotImplemented) {
			return nil, nil
		}
		return nil, err
	}
	if threads == nil || len(threads.Threads) == 0 {
		return nil, nil
	}
	return threads.Threads, nil
}

func (c *Client) SearchPosts(ctx context.Context, teamID, terms string) (*model.PostList, error) {
	if err := ValidateID(teamID); err != nil {
		return nil, err
	}
	op := fmt.Sprintf("POST /teams/%s/posts/search", teamID)
	pl, err := doWithRetry(ctx, c, op, false, func() (*model.PostList, *model.Response, error) {
		return c.api.SearchPosts(ctx, teamID, terms, false)
	})
	if err != nil {
		return nil, err
	}
	if pl == nil {
		return model.NewPostList(), nil
	}
	if pl.Posts == nil {
		pl.Posts = map[string]*model.Post{}
	}
	return pl, nil
}

func (c *Client) GetFileInfosForPost(ctx context.Context, postID string) ([]*model.FileInfo, error) {
	if err := ValidateID(postID); err != nil {
		return nil, err
	}
	op := fmt.Sprintf("GET /posts/%s/files/info", postID)
	infos, err := doWithRetry(ctx, c, op, false, func() ([]*model.FileInfo, *model.Response, error) {
		return c.api.GetFileInfosForPost(ctx, postID, "")
	})
	if err != nil {
		return nil, err
	}
	if infos == nil {
		return []*model.FileInfo{}, nil
	}
	return infos, nil
}

func (c *Client) GetReactions(ctx context.Context, postID string) ([]*model.Reaction, error) {
	if err := ValidateID(postID); err != nil {
		return nil, err
	}
	op := fmt.Sprintf("GET /posts/%s/reactions", postID)
	reactions, err := doWithRetry(ctx, c, op, false, func() ([]*model.Reaction, *model.Response, error) {
		return c.api.GetReactions(ctx, postID)
	})
	if err != nil {
		return nil, err
	}
	if reactions == nil {
		return []*model.Reaction{}, nil
	}
	return reactions, nil
}

func (c *Client) GetPostReactions(ctx context.Context, postID string) ([]*model.Reaction, error) {
	return c.GetReactions(ctx, postID)
}

func (c *Client) SaveReaction(ctx context.Context, reaction *model.Reaction) (*model.Reaction, error) {
	if reaction == nil {
		return nil, &MattermostError{Message: "SaveReaction requires a non-nil reaction"}
	}
	if err := ValidateID(reaction.UserId); err != nil {
		return nil, err
	}
	if err := ValidateID(reaction.PostId); err != nil {
		return nil, err
	}
	emoji, err := NormalizeEmojiName(reaction.EmojiName)
	if err != nil {
		return nil, err
	}
	r := *reaction
	r.EmojiName = emoji
	return doWrite(ctx, c, "POST /reactions", func(reqCtx context.Context) (*model.Reaction, *model.Response, error) {
		return c.api.SaveReaction(reqCtx, &r)
	})
}

func (c *Client) DeleteReaction(ctx context.Context, reaction *model.Reaction) error {
	if reaction == nil {
		return &MattermostError{Message: "DeleteReaction requires a non-nil reaction"}
	}
	if err := ValidateID(reaction.UserId); err != nil {
		return err
	}
	if err := ValidateID(reaction.PostId); err != nil {
		return err
	}
	emoji, err := NormalizeEmojiName(reaction.EmojiName)
	if err != nil {
		return err
	}
	r := *reaction
	r.EmojiName = emoji
	op := fmt.Sprintf("DELETE /users/%s/posts/%s/reactions/%s", r.UserId, r.PostId, r.EmojiName)
	_, err = doWrite(ctx, c, op, func(reqCtx context.Context) (struct{}, *model.Response, error) {
		resp, delErr := c.api.DeleteReaction(reqCtx, &r)
		return struct{}{}, resp, delErr
	})
	return err
}

func extractBodyErrorDetail(snippet []byte, status int) string {
	trimmed := strings.TrimSpace(string(snippet))
	if trimmed != "" {
		var appErr model.AppError
		if json.Unmarshal(snippet, &appErr) == nil {
			if msg := strings.TrimSpace(appErr.Message); msg != "" && msg != appErr.Id {
				return truncateRunes(SanitizeSecret(msg), maxErrorDetailRunes)
			}
			if det := strings.TrimSpace(appErr.DetailedError); det != "" {
				return truncateRunes(SanitizeSecret(det), maxErrorDetailRunes)
			}
		}
		return truncateRunes(SanitizeSecret(trimmed), maxErrorDetailRunes)
	}
	return http.StatusText(status)
}

// DownloadFile streams a Mattermost file (or its thumbnail) without buffering the body in RAM.
// Callers must close the returned body on success.
func (c *Client) DownloadFile(ctx context.Context, fileID string, thumbnail bool) (body io.ReadCloser, contentType string, filename string, size int64, err error) {
	if err := ValidateID(fileID); err != nil {
		return nil, "", "", 0, err
	}
	if err := ctx.Err(); err != nil {
		return nil, "", "", 0, err
	}
	if _, err := c.respectRateLimitWindow(ctx); err != nil {
		return nil, "", "", 0, err
	}

	pathSuffix := "/files/" + fileID
	if thumbnail {
		pathSuffix += "/thumbnail"
	}
	op := "GET " + pathSuffix
	reqURL := c.baseURL + model.APIURLSuffix + pathSuffix

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, "", "", 0, &MattermostError{
			Message: fmt.Sprintf("Build request %s failed: %s", op, extractErrorDetail(err, 0)),
			Err:     err,
		}
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	dlClient := c.downloadClient
	if dlClient == nil {
		dlClient = c.httpClient
	}
	resp, err := dlClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", "", 0, ctx.Err()
		}
		return nil, "", "", 0, &MattermostError{
			Message: fmt.Sprintf("Request %s failed: %s", op, extractErrorDetail(err, 0)),
			Err:     err,
		}
	}
	c.updateRateLimitState(resp.Header)

	if resp.StatusCode == http.StatusOK {
		ct := strings.TrimSpace(resp.Header.Get("Content-Type"))
		fn := ""
		if cd := strings.TrimSpace(resp.Header.Get("Content-Disposition")); cd != "" {
			if _, params, parseErr := mime.ParseMediaType(cd); parseErr == nil {
				fn = strings.TrimSpace(params["filename"])
			}
		}
		return resp.Body, ct, fn, resp.ContentLength, nil
	}

	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()

	detail := extractBodyErrorDetail(snippet, resp.StatusCode)
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return nil, "", "", 0, &AuthError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("Mattermost authentication failed (401): %s", detail),
		}
	case http.StatusForbidden:
		return nil, "", "", 0, &PermissionError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("Mattermost permission denied (403) on %s: %s", op, detail),
		}
	case http.StatusTooManyRequests:
		delay, _ := parseResetDelay(resp.Header, time.Now())
		mmErr := &MattermostError{
			StatusCode: http.StatusTooManyRequests,
			Message:    fmt.Sprintf("Mattermost API error 429 on %s: %s", op, detail),
		}
		return nil, "", "", 0, &RateLimitError{
			StatusCode: http.StatusTooManyRequests,
			RetryAfter: delay,
			Message:    fmt.Sprintf("Mattermost rate limit exceeded on %s: %s", op, detail),
			Err:        mmErr,
		}
	default:
		return nil, "", "", 0, &MattermostError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("Mattermost API error %d on %s: %s", resp.StatusCode, op, detail),
		}
	}
}

type modelWSConn struct {
	wsc *model.WebSocketClient
}

func (w *modelWSConn) Events() <-chan *model.WebSocketEvent {
	return w.wsc.EventChannel
}

func (w *modelWSConn) Responses() <-chan *model.WebSocketResponse {
	return w.wsc.ResponseChannel
}

func (w *modelWSConn) PingTimeouts() <-chan bool {
	return w.wsc.PingTimeoutChannel
}

func (w *modelWSConn) ListenError() error {
	if w.wsc.ListenError == nil {
		return nil
	}
	return w.wsc.ListenError
}

func (w *modelWSConn) Close() error {
	w.wsc.Close()
	return nil
}

// wsStatusSniffConn peeks the first HTTP status line ("HTTP/1.x NNN ...") from the real
// WebSocket upgrade response without buffering or mutating any stream bytes.
type wsStatusSniffConn struct {
	net.Conn
	status *atomic.Int32
	done   bool
	line   []byte
}

func newWSStatusSniffConn(c net.Conn, status *atomic.Int32) net.Conn {
	return &wsStatusSniffConn{Conn: c, status: status}
}

func (c *wsStatusSniffConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if !c.done && n > 0 {
		for i := 0; i < n && len(c.line) < 64; i++ {
			b := p[i]
			c.line = append(c.line, b)
			if b == '\n' {
				c.parseLine()
				c.done = true
				break
			}
		}
		if !c.done && len(c.line) >= 64 {
			c.parseLine()
			c.done = true
		}
	}
	return n, err
}

func (c *wsStatusSniffConn) parseLine() {
	parts := strings.SplitN(strings.TrimSpace(string(c.line)), " ", 3)
	if len(parts) >= 2 && strings.HasPrefix(strings.ToUpper(parts[0]), "HTTP/") {
		if code, err := strconv.Atoi(parts[1]); err == nil && code >= 100 && code <= 599 {
			c.status.Store(int32(code))
		}
	}
}

// DialWebSocket opens a Mattermost v4 WebSocket connection using the official SDK client,
// with proxy + custom TLS config and Reliable WebSocket query params when connID != "".
func (c *Client) DialWebSocket(ctx context.Context, connID string, seq int64) (WSConn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	wsBase := BuildWSBaseURL(c.baseURL)
	var tlsClone *tls.Config
	if c.tlsConfig != nil {
		tlsClone = c.tlsConfig.Clone()
	} else {
		tlsClone = &tls.Config{}
	}
	// WebSocket upgrades require HTTP/1.1; force ALPN http/1.1 even when REST uses HTTP/2.
	tlsClone.NextProtos = []string{"http/1.1"}

	// Abort an in-flight WebSocket HTTP upgrade if ctx cancels after TCP dial succeeds.
	var (
		connMu        sync.Mutex
		dialedConn    net.Conn
		handshakeOK   bool
		sniffedStatus atomic.Int32
	)
	doneCh := make(chan struct{})
	defer close(doneCh)
	go func() {
		select {
		case <-ctx.Done():
			connMu.Lock()
			if !handshakeOK && dialedConn != nil {
				_ = dialedConn.Close()
			}
			connMu.Unlock()
		case <-doneCh:
		}
	}()

	dialRaw := func(_ context.Context, network, addr string) (net.Conn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		nd := &net.Dialer{Timeout: c.timeout, KeepAlive: 30 * time.Second}
		conn, err := nd.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		connMu.Lock()
		if ctx.Err() != nil {
			connMu.Unlock()
			_ = conn.Close()
			return nil, ctx.Err()
		}
		dialedConn = conn
		connMu.Unlock()
		return conn, nil
	}

	isTLS := strings.HasPrefix(strings.ToLower(wsBase), "wss://")
	dialer := &websocket.Dialer{
		Proxy:            http.ProxyFromEnvironment,
		HandshakeTimeout: c.timeout,
		TLSClientConfig:  tlsClone,
		NetDialContext: func(dctx context.Context, network, addr string) (net.Conn, error) {
			raw, err := dialRaw(dctx, network, addr)
			if err != nil {
				return nil, err
			}
			if !isTLS {
				return newWSStatusSniffConn(raw, &sniffedStatus), nil
			}
			return raw, nil
		},
		NetDialTLSContext: func(dctx context.Context, network, addr string) (net.Conn, error) {
			raw, err := dialRaw(dctx, network, addr)
			if err != nil {
				return nil, err
			}
			cfg := tlsClone.Clone()
			if cfg.ServerName == "" {
				if host, _, splitErr := net.SplitHostPort(addr); splitErr == nil {
					cfg.ServerName = host
				}
			}
			tlsConn := tls.Client(raw, cfg)
			if err := tlsConn.HandshakeContext(ctx); err != nil {
				_ = raw.Close()
				return nil, err
			}
			return newWSStatusSniffConn(tlsConn, &sniffedStatus), nil
		},
	}

	var (
		wsc *model.WebSocketClient
		err error
	)
	if connID != "" {
		wsc, err = model.NewReliableWebSocketClientWithDialer(
			dialer,
			wsBase,
			c.token,
			url.QueryEscape(connID),
			int(seq),
			true,
		)
	} else {
		wsc, err = model.NewWebSocketClient4WithDialer(dialer, wsBase, c.token)
	}
	connMu.Lock()
	handshakeOK = true
	connMu.Unlock()

	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, websocket.ErrBadHandshake) {
			if code := int(sniffedStatus.Load()); code > 0 {
				if code == http.StatusUnauthorized || code == http.StatusForbidden {
					return nil, &AuthError{
						StatusCode: code,
						Message:    fmt.Sprintf("WebSocket handshake rejected (%d)", code),
						Err:        err,
					}
				}
				return nil, &MattermostError{
					StatusCode: code,
					Message:    fmt.Sprintf("WebSocket handshake failed (%d): %s", code, extractErrorDetail(err, code)),
					Err:        err,
				}
			}
			// Fallback only when an HTTP CONNECT proxy bypassed NetDialTLSContext;
			// accept only 401 here so non-Upgrade WAF 403s never permanently halt sync.
			if authErr := c.checkHandshakeAuthError(ctx, connID, seq); authErr != nil {
				return nil, authErr
			}
		}
		return nil, &MattermostError{
			Message: fmt.Sprintf("WebSocket connect failed: %s", extractErrorDetail(err, 0)),
			Err:     err,
		}
	}
	if ctx.Err() != nil {
		wsc.Close()
		return nil, ctx.Err()
	}

	wsc.Listen()
	return &modelWSConn{wsc: wsc}, nil
}

// checkHandshakeAuthError probes the WebSocket URL via HTTP only as a proxy fallback when
// the real upgrade status could not be observed directly; only 401 is treated as AuthError.
func (c *Client) checkHandshakeAuthError(ctx context.Context, connID string, seq int64) *AuthError {
	probeURL := c.baseURL + model.APIURLSuffix + "/websocket"
	if connID != "" {
		q := url.Values{}
		q.Set("connection_id", connID)
		q.Set("sequence_number", strconv.FormatInt(seq, 10))
		probeURL += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
	if err != nil {
		return nil
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil || resp == nil {
		return nil
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode == http.StatusUnauthorized {
		return &AuthError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("WebSocket handshake rejected (%d)", resp.StatusCode),
		}
	}
	return nil
}
