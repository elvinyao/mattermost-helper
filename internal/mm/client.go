package mm

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/mattermost/mattermost/server/public/model"
)

const (
	defaultTimeout       = 20 * time.Second
	defaultMaxRetries    = 3
	defaultMaxBackoff    = 30 * time.Second
	defaultSinceCap      = 1000
	defaultAfterPerPage  = 200
	maxExtraSincePages   = 25
	unixTimestampThresh  = 1_000_000_000
)

// MattermostError represents a non-2xx Mattermost API or transport failure.
type MattermostError struct {
	Message    string
	StatusCode int
	Err        error
}

func (e *MattermostError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("Mattermost API error (%d)", e.StatusCode)
}

func (e *MattermostError) Unwrap() error {
	return e.Err
}

// AuthError is returned on HTTP 401/403 or WebSocket auth failure so sync stops reconnect storms.
type AuthError struct {
	Message    string
	StatusCode int
	Err        error
}

func (e *AuthError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("Mattermost authentication failed (%d)", e.StatusCode)
}

func (e *AuthError) Unwrap() error {
	return e.Err
}

// RateLimitError is returned when HTTP 429 retries are exhausted.
type RateLimitError struct {
	Message    string
	StatusCode int
	Err        error
}

func (e *RateLimitError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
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
	GetPost(ctx context.Context, postID string) (*model.Post, error)
	CreatePost(ctx context.Context, post *model.Post) (*model.Post, error)
	GetPostThread(ctx context.Context, postID string) (*model.PostList, error)
	GetUserThreads(ctx context.Context, teamID string, sinceMs int64) ([]*model.ThreadResponse, error)
	SearchPosts(ctx context.Context, teamID, terms string) (*model.PostList, error)
	GetPostReactions(ctx context.Context, postID string) ([]*model.Reaction, error)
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

// WithCertFile sets a PEM CA bundle path (defaults to SSL_CERT_FILE env var when empty).
func WithCertFile(path string) Option {
	return func(c *Client) {
		c.certFile = strings.TrimSpace(path)
	}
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
	sinceCap       int
	sleep          SleepFunc
	tlsConfig      *tls.Config
	httpClient     *http.Client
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
		sinceCap:       defaultSinceCap,
		sleep:          defaultSleep,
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
		tr := &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			TLSClientConfig:     tlsCfg,
			DialContext:         (&net.Dialer{Timeout: c.timeout, KeepAlive: 30 * time.Second}).DialContext,
			ForceAttemptHTTP2:   true,
			MaxIdleConns:        32,
			IdleConnTimeout:     90 * time.Second,
			TLSHandshakeTimeout: 10 * time.Second,
		}
		c.httpClient = &http.Client{
			Transport: tr,
			Timeout:   c.timeout,
		}
	} else if c.tlsConfig == nil {
		if tr, ok := c.httpClient.Transport.(*http.Transport); ok && tr.TLSClientConfig != nil {
			c.tlsConfig = tr.TLSClientConfig.Clone()
		}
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

// String redacts the authentication token.
func (c *Client) String() string {
	return fmt.Sprintf("mm.Client{baseURL:%q verifySSL:%t}", c.baseURL, c.verifySSL)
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

func (c *Client) respectRateLimitWindow(ctx context.Context) error {
	var waitFor time.Duration
	c.rateMu.Lock()
	if c.rateLimitRemaining != nil && *c.rateLimitRemaining == 0 && !c.rateLimitResetAt.IsZero() {
		waitFor = time.Until(c.rateLimitResetAt)
		if waitFor > c.maxBackoff {
			waitFor = c.maxBackoff
		}
		c.rateLimitRemaining = nil
		c.rateLimitResetAt = time.Time{}
	}
	c.rateMu.Unlock()

	if waitFor > 0 {
		return c.sleep(ctx, waitFor)
	}
	return nil
}

func extractErrorDetail(err error, status int) string {
	if err == nil {
		return http.StatusText(status)
	}
	if appErr := model.AsAppError(err); appErr != nil {
		if strings.TrimSpace(appErr.Message) != "" {
			return strings.TrimSpace(appErr.Message)
		}
		if strings.TrimSpace(appErr.DetailedError) != "" {
			return strings.TrimSpace(appErr.DetailedError)
		}
	}
	msg := strings.TrimSpace(err.Error())
	if len(msg) > 200 {
		return msg[:200]
	}
	return msg
}

func doWithRetry[T any](
	ctx context.Context,
	c *Client,
	op string,
	call func() (T, *model.Response, error),
) (T, error) {
	var zero T
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if err := c.respectRateLimitWindow(ctx); err != nil {
			return zero, err
		}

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

		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		if status == 0 {
			if appErr := model.AsAppError(err); appErr != nil {
				status = appErr.StatusCode
			}
		}

		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			detail := extractErrorDetail(err, status)
			return zero, &AuthError{
				StatusCode: status,
				Message:    fmt.Sprintf("Mattermost authentication failed (%d): %s", status, detail),
				Err:        err,
			}
		}

		if status == http.StatusTooManyRequests {
			if attempt >= c.maxRetries {
				return zero, &RateLimitError{
					StatusCode: http.StatusTooManyRequests,
					Message:    fmt.Sprintf("Mattermost rate limit exceeded on %s after %d attempts", op, c.maxRetries+1),
					Err:        err,
				}
			}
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
			if wait > c.maxBackoff {
				wait = c.maxBackoff
			}
			if sleepErr := c.sleep(ctx, wait); sleepErr != nil {
				return zero, sleepErr
			}
			// Clear tracked rate-limit window after backoff so retry never double-sleeps.
			c.resetRateLimitWindow()
			continue
		}

		detail := extractErrorDetail(err, status)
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

func (c *Client) GetMe(ctx context.Context) (*model.User, error) {
	return doWithRetry(ctx, c, "GET /users/me", func() (*model.User, *model.Response, error) {
		return c.api.GetMe(ctx, "")
	})
}

func (c *Client) GetTeams(ctx context.Context) ([]*model.Team, error) {
	teams, err := doWithRetry(ctx, c, "GET /users/me/teams", func() ([]*model.Team, *model.Response, error) {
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
	channels, err := doWithRetry(ctx, c, "GET /users/me/channels", func() ([]*model.Channel, *model.Response, error) {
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
	op := fmt.Sprintf("GET /users/me/teams/%s/channels", teamID)
	channels, err := doWithRetry(ctx, c, op, func() ([]*model.Channel, *model.Response, error) {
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
	op := fmt.Sprintf("GET /channels/%s", channelID)
	return doWithRetry(ctx, c, op, func() (*model.Channel, *model.Response, error) {
		return c.api.GetChannel(ctx, channelID)
	})
}

func (c *Client) GetUser(ctx context.Context, userID string) (*model.User, error) {
	op := fmt.Sprintf("GET /users/%s", userID)
	return doWithRetry(ctx, c, op, func() (*model.User, *model.Response, error) {
		return c.api.GetUser(ctx, userID, "")
	})
}

func (c *Client) getChannelPostsAfter(ctx context.Context, channelID, afterPostID string, perPage int) (*model.PostList, error) {
	op := fmt.Sprintf("GET /channels/%s/posts?after=%s", channelID, afterPostID)
	pl, err := doWithRetry(ctx, c, op, func() (*model.PostList, *model.Response, error) {
		return c.api.GetPostsAfter(ctx, channelID, afterPostID, 0, perPage, "", false, false)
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

// GetChannelPostsSince fetches posts updated since sinceMs and paginates past Mattermost's
// 1000-post `since` cap using GetPostsAfter(perPage=200).
func (c *Client) GetChannelPostsSince(ctx context.Context, channelID string, sinceMs int64) (*model.PostList, error) {
	op := fmt.Sprintf("GET /channels/%s/posts?since=%d", channelID, sinceMs)
	initial, err := doWithRetry(ctx, c, op, func() (*model.PostList, *model.Response, error) {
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
	op := fmt.Sprintf("GET /posts/%s", postID)
	return doWithRetry(ctx, c, op, func() (*model.Post, *model.Response, error) {
		return c.api.GetPost(ctx, postID, "")
	})
}

func (c *Client) CreatePost(ctx context.Context, post *model.Post) (*model.Post, error) {
	if post == nil {
		return nil, &MattermostError{Message: "CreatePost requires a non-nil post"}
	}
	return doWithRetry(ctx, c, "POST /posts", func() (*model.Post, *model.Response, error) {
		return c.api.CreatePost(ctx, post)
	})
}

func (c *Client) GetPostThread(ctx context.Context, postID string) (*model.PostList, error) {
	op := fmt.Sprintf("GET /posts/%s/thread", postID)
	pl, err := doWithRetry(ctx, c, op, func() (*model.PostList, *model.Response, error) {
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
	opts := model.GetUserThreadsOpts{
		Extended: true,
	}
	if sinceMs > 0 {
		opts.Since = uint64(sinceMs)
	}
	op := fmt.Sprintf("GET /users/me/teams/%s/threads", teamID)
	threads, err := doWithRetry(ctx, c, op, func() (*model.Threads, *model.Response, error) {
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
	op := fmt.Sprintf("POST /teams/%s/posts/search", teamID)
	pl, err := doWithRetry(ctx, c, op, func() (*model.PostList, *model.Response, error) {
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

func (c *Client) GetPostReactions(ctx context.Context, postID string) ([]*model.Reaction, error) {
	op := fmt.Sprintf("GET /posts/%s/reactions", postID)
	reactions, err := doWithRetry(ctx, c, op, func() ([]*model.Reaction, *model.Response, error) {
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
	}
	dialer := &websocket.Dialer{
		Proxy:            http.ProxyFromEnvironment,
		HandshakeTimeout: c.timeout,
		TLSClientConfig:  tlsClone,
		NetDialContext: func(_ context.Context, network, addr string) (net.Conn, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			nd := &net.Dialer{Timeout: c.timeout, KeepAlive: 30 * time.Second}
			return nd.DialContext(ctx, network, addr)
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
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, websocket.ErrBadHandshake) {
			if authErr := c.checkHandshakeAuthError(ctx, connID, seq); authErr != nil {
				return nil, authErr
			}
		}
		return nil, &MattermostError{
			Message: fmt.Sprintf("WebSocket connect failed: %s", extractErrorDetail(err, 0)),
			Err:     err,
		}
	}

	wsc.Listen()
	return &modelWSConn{wsc: wsc}, nil
}

// checkHandshakeAuthError probes the WebSocket URL via HTTP when gorilla/websocket returns
// ErrBadHandshake (since model.NewWebSocketClient discards the *http.Response status code).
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
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return &AuthError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("WebSocket handshake rejected (%d)", resp.StatusCode),
		}
	}
	return nil
}
