package mm

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
	"github.com/mattermost/mattermost/server/public/model"
)

// mmID returns a deterministic valid 26-char lowercase alphanumeric Mattermost ID from seed.
func mmID(seed string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(seed) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	s := b.String()
	if len(s) >= 26 {
		return s[:26]
	}
	return s + strings.Repeat("0", 26-len(s))
}

func zeroJitter(time.Duration) time.Duration { return 0 }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestClientBearerHeaderAndAuthVsPermissionErrors(t *testing.T) {
	var seenAuth string
	var seenCookie string

	userID := mmID("u1")
	chID := mmID("chsecret")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v4/users/me":
			seenAuth = r.Header.Get("Authorization")
			seenCookie = r.Header.Get("Cookie")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": userID, "username": "elvin"})
		case "/api/v4/users/me/teams":
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "api.context.session_expired.app_error",
				"message":     "Invalid or expired session",
				"status_code": 401,
			})
		default:
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "api.context.permissions.app_error",
				"message":     "Forbidden",
				"status_code": 403,
			})
		}
	}))
	defer srv.Close()

	client, err := NewClient(srv.URL, "secret-pat", true, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	// Redaction check.
	if strings.Contains(client.String(), "secret-pat") || strings.Contains(client.GoString(), "secret-pat") {
		t.Fatalf("client String/GoString leaked token: %s", client.String())
	}

	me, err := client.GetMe(context.Background())
	if err != nil {
		t.Fatalf("GetMe: %v", err)
	}
	if me.Id != userID || me.Username != "elvin" {
		t.Fatalf("unexpected user: %+v", me)
	}
	if !strings.EqualFold(seenAuth, "Bearer secret-pat") {
		t.Fatalf("expected Bearer auth header, got %q", seenAuth)
	}
	if seenCookie != "" {
		t.Fatalf("expected no Cookie header, got %q", seenCookie)
	}

	_, err = client.GetTeams(context.Background())
	var authErr *AuthError
	if !errors.As(err, &authErr) {
		t.Fatalf("expected *AuthError on 401, got %T: %v", err, err)
	}
	if authErr.StatusCode != 401 {
		t.Fatalf("expected status 401, got %d", authErr.StatusCode)
	}
	if strings.Contains(authErr.Error(), "secret-pat") {
		t.Fatalf("auth error leaked token: %s", authErr.Error())
	}

	// Resource endpoint 403 MUST return *PermissionError, NEVER *AuthError.
	_, err = client.GetChannel(context.Background(), chID)
	var permErr *PermissionError
	authErr = nil
	if !errors.As(err, &permErr) || permErr.StatusCode != http.StatusForbidden {
		t.Fatalf("expected *PermissionError(403) on GetChannel, got %T: %v", err, err)
	}
	if errors.As(err, &authErr) {
		t.Fatalf("resource 403 must NOT match *AuthError: %v", err)
	}
}

func TestClient401Vs403AcrossAllEndpoints(t *testing.T) {
	var statusCode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code := int(statusCode.Load())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          "api.error",
			"message":     http.StatusText(code),
			"status_code": code,
		})
	}))
	defer srv.Close()

	client, err := NewClient(srv.URL, "pat-test", true, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx := context.Background()
	tid, cid, uid, pid := mmID("team1"), mmID("chan1"), mmID("user1"), mmID("post1")

	sessionCalls := []struct {
		name string
		fn   func() error
	}{
		{"GetMe", func() error { _, err := client.GetMe(ctx); return err }},
		{"GetTeams", func() error { _, err := client.GetTeams(ctx); return err }},
	}

	resourceCalls := []struct {
		name string
		fn   func() error
	}{
		{"GetChannels", func() error { _, err := client.GetChannels(ctx); return err }},
		{"GetTeamChannels", func() error { _, err := client.GetTeamChannels(ctx, tid); return err }},
		{"GetChannel", func() error { _, err := client.GetChannel(ctx, cid); return err }},
		{"GetUser", func() error { _, err := client.GetUser(ctx, uid); return err }},
		{"GetChannelPostsSince", func() error { _, err := client.GetChannelPostsSince(ctx, cid, 100); return err }},
		{"GetPostsBefore", func() error { _, err := client.GetPostsBefore(ctx, cid, pid, 0, 5); return err }},
		{"GetPostsAfter", func() error { _, err := client.GetPostsAfter(ctx, cid, pid, 0, 5); return err }},
		{"GetPost", func() error { _, err := client.GetPost(ctx, pid); return err }},
		{"GetPostThread", func() error { _, err := client.GetPostThread(ctx, pid); return err }},
		{"GetUserThreads", func() error { _, err := client.GetUserThreads(ctx, tid, 0); return err }},
		{"SearchPosts", func() error { _, err := client.SearchPosts(ctx, tid, "from:elvin"); return err }},
		{"GetFileInfosForPost", func() error { _, err := client.GetFileInfosForPost(ctx, pid); return err }},
		{"GetPostReactions", func() error { _, err := client.GetPostReactions(ctx, pid); return err }},
		{"GetReactions", func() error { _, err := client.GetReactions(ctx, pid); return err }},
		{"SaveReaction", func() error {
			_, err := client.SaveReaction(ctx, &model.Reaction{UserId: uid, PostId: pid, EmojiName: "+1"})
			return err
		}},
		{"DeleteReaction", func() error {
			return client.DeleteReaction(ctx, &model.Reaction{UserId: uid, PostId: pid, EmojiName: "+1"})
		}},
		{"DownloadFile", func() error {
			body, _, _, _, err := client.DownloadFile(ctx, mmID("file1"), false)
			if body != nil {
				_ = body.Close()
			}
			return err
		}},
		{"CreatePost", func() error {
			_, err := client.CreatePost(ctx, &model.Post{ChannelId: cid, Message: "hi"})
			return err
		}},
	}

	// 1. Session endpoints: 401 AND 403 -> *AuthError.
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		statusCode.Store(int32(code))
		for _, tc := range sessionCalls {
			err := tc.fn()
			var authErr *AuthError
			var permErr *PermissionError
			if !errors.As(err, &authErr) || authErr.StatusCode != code {
				t.Fatalf("%s on %d: expected *AuthError(%d), got %T: %v", tc.name, code, code, err, err)
			}
			if errors.As(err, &permErr) {
				t.Fatalf("%s on %d must not be *PermissionError", tc.name, code)
			}
		}
	}

	// 2. Resource endpoints: 401 -> *AuthError, 403 -> *PermissionError (NEVER *AuthError).
	statusCode.Store(http.StatusUnauthorized)
	for _, tc := range resourceCalls {
		err := tc.fn()
		var authErr *AuthError
		if !errors.As(err, &authErr) || authErr.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s on 401: expected *AuthError(401), got %T: %v", tc.name, err, err)
		}
	}

	statusCode.Store(http.StatusForbidden)
	for _, tc := range resourceCalls {
		err := tc.fn()
		var permErr *PermissionError
		var authErr *AuthError
		if !errors.As(err, &permErr) || permErr.StatusCode != http.StatusForbidden {
			t.Fatalf("%s on 403: expected *PermissionError(403), got %T: %v", tc.name, err, err)
		}
		if errors.As(err, &authErr) {
			t.Fatalf("%s on 403 must NOT match *AuthError: %v", tc.name, err)
		}
	}

	// 3. Resource endpoints: 404 -> *MattermostError(404) (except GetUserThreads which returns nil, nil).
	statusCode.Store(http.StatusNotFound)
	for _, tc := range resourceCalls {
		err := tc.fn()
		if tc.name == "GetUserThreads" {
			if err != nil {
				t.Fatalf("GetUserThreads on 404 expected nil, got %v", err)
			}
			continue
		}
		var mmErr *MattermostError
		var authErr *AuthError
		var permErr *PermissionError
		if !errors.As(err, &mmErr) || mmErr.StatusCode != http.StatusNotFound {
			t.Fatalf("%s on 404: expected *MattermostError(404), got %T: %v", tc.name, err, err)
		}
		if errors.As(err, &authErr) || errors.As(err, &permErr) {
			t.Fatalf("%s on 404 must not be AuthError or PermissionError: %v", tc.name, err)
		}
	}
}

func TestClientRateLimit429BackoffHeadersJitterBudgetAndExhaustion(t *testing.T) {
	t.Run("x_ratelimit_reset_seconds_and_epoch_and_retry_after_http_date", func(t *testing.T) {
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

		// Integer Retry-After
		h := http.Header{"Retry-After": []string{"7"}}
		if d, ok := parseResetDelay(h, now); !ok || d != 7*time.Second {
			t.Fatalf("integer Retry-After: got (%v, %v)", d, ok)
		}

		// HTTP-date Retry-After (future)
		futureDate := now.Add(9 * time.Second).Format(http.TimeFormat)
		h = http.Header{"Retry-After": []string{futureDate}}
		if d, ok := parseResetDelay(h, now); !ok || d != 9*time.Second {
			t.Fatalf("HTTP-date Retry-After: got (%v, %v)", d, ok)
		}

		// HTTP-date Retry-After (past -> clamped to 0)
		pastDate := now.Add(-5 * time.Second).Format(http.TimeFormat)
		h = http.Header{"Retry-After": []string{pastDate}}
		if d, ok := parseResetDelay(h, now); !ok || d != 0 {
			t.Fatalf("past HTTP-date Retry-After: got (%v, %v)", d, ok)
		}

		// X-Ratelimit-Reset relative seconds
		h = http.Header{"X-Ratelimit-Reset": []string{"4"}}
		if d, ok := parseResetDelay(h, now); !ok || d != 4*time.Second {
			t.Fatalf("relative X-Ratelimit-Reset: got (%v, %v)", d, ok)
		}

		// X-Ratelimit-Reset Unix epoch timestamp
		epoch := fmt.Sprintf("%d", now.Add(6*time.Second).Unix())
		h = http.Header{"X-Ratelimit-Reset": []string{epoch}}
		if d, ok := parseResetDelay(h, now); !ok || d < 5*time.Second || d > 7*time.Second {
			t.Fatalf("epoch X-Ratelimit-Reset: got (%v, %v)", d, ok)
		}
	})

	t.Run("retries_with_jitter_and_no_double_sleep", func(t *testing.T) {
		var calls atomic.Int32
		var sleeps []time.Duration
		userID := mmID("u1")

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			n := calls.Add(1)
			if n == 1 {
				w.Header().Set("X-Ratelimit-Remaining", "0")
				w.Header().Set("X-Ratelimit-Reset", "2")
				w.WriteHeader(http.StatusTooManyRequests)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "Rate limit exceeded", "status_code": 429})
				return
			}
			if n == 2 {
				w.Header().Set("Retry-After", time.Now().UTC().Add(3*time.Second).Format(http.TimeFormat))
				w.WriteHeader(http.StatusTooManyRequests)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "Rate limit date", "status_code": 429})
				return
			}
			w.Header().Set("X-Ratelimit-Remaining", "50")
			w.Header().Set("X-Ratelimit-Reset", "1")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": userID})
		}))
		defer srv.Close()

		client, err := NewClient(
			srv.URL, "tok", true,
			WithHTTPClient(srv.Client()),
			WithMaxRetries(3),
			WithJitterFunc(func(max time.Duration) time.Duration { return 120 * time.Millisecond }),
			WithSleepFunc(func(_ context.Context, d time.Duration) error {
				sleeps = append(sleeps, d)
				return nil
			}),
		)
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		me, err := client.GetMe(context.Background())
		if err != nil {
			t.Fatalf("GetMe after 429 retries: %v", err)
		}
		if me.Id != userID {
			t.Fatalf("expected %s, got %q", userID, me.Id)
		}
		if calls.Load() != 3 {
			t.Fatalf("expected 3 calls, got %d", calls.Load())
		}
		if len(sleeps) != 2 {
			t.Fatalf("expected exactly 2 sleeps (no double-sleep), got %d: %v", len(sleeps), sleeps)
		}
		if sleeps[0] != 2120*time.Millisecond {
			t.Fatalf("expected first sleep 2s + 120ms jitter, got %v", sleeps[0])
		}
		if sleeps[1] < 2*time.Second || sleeps[1] > 4*time.Second {
			t.Fatalf("expected second sleep around 3s + jitter, got %v", sleeps[1])
		}
	})

	t.Run("max_retries_exhausted_caps_backoff_and_sets_retry_after", func(t *testing.T) {
		var sleeps []time.Duration
		srv429 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "Too many", "status_code": 429})
		}))
		defer srv429.Close()

		clientFail, err := NewClient(
			srv429.URL, "tok", true,
			WithHTTPClient(srv429.Client()),
			WithMaxRetries(2),
			WithMaxBackoff(5*time.Second),
			WithJitterFunc(func(max time.Duration) time.Duration { return 200 * time.Millisecond }),
			WithSleepFunc(func(_ context.Context, d time.Duration) error {
				sleeps = append(sleeps, d)
				return nil
			}),
		)
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		_, err = clientFail.GetMe(context.Background())
		var rlErr *RateLimitError
		if !errors.As(err, &rlErr) {
			t.Fatalf("expected *RateLimitError, got %T: %v", err, err)
		}
		if rlErr.StatusCode != 429 || rlErr.RetryAfter != 120*time.Second {
			t.Fatalf("expected StatusCode=429 RetryAfter=120s, got %+v", rlErr)
		}
		if len(sleeps) != 2 {
			t.Fatalf("expected 2 backoff sleeps, got %d: %v", len(sleeps), sleeps)
		}
		for _, s := range sleeps {
			if s > 5*time.Second {
				t.Fatalf("expected sleep <= 5s (cap applied after jitter), got %v", s)
			}
		}
	})

	t.Run("total_wait_budget_fails_fast", func(t *testing.T) {
		var calls atomic.Int32
		var sleeps []time.Duration
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "4")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "rate limited", "status_code": 429})
		}))
		defer srv.Close()

		client, err := NewClient(
			srv.URL, "tok", true,
			WithHTTPClient(srv.Client()),
			WithMaxRetries(5),
			WithMaxBackoff(30*time.Second),
			WithMaxTotalWait(6*time.Second),
			WithJitterFunc(zeroJitter),
			WithSleepFunc(func(_ context.Context, d time.Duration) error {
				sleeps = append(sleeps, d)
				return nil
			}),
		)
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		_, err = client.GetMe(context.Background())
		var rlErr *RateLimitError
		if !errors.As(err, &rlErr) {
			t.Fatalf("expected *RateLimitError on budget exceeded, got %T: %v", err, err)
		}
		if rlErr.RetryAfter != 4*time.Second {
			t.Fatalf("expected RetryAfter=4s, got %v", rlErr.RetryAfter)
		}
		// Attempt 0 sleeps 4s (total=4s <= 6s); attempt 1 would sleep 4s (4+4=8s > 6s) -> fails fast!
		if calls.Load() != 2 || len(sleeps) != 1 || sleeps[0] != 4*time.Second {
			t.Fatalf("expected 2 calls and 1 sleep of 4s, got calls=%d sleeps=%v", calls.Load(), sleeps)
		}
	})
}

func TestClientPostsSinceCapPaginatesWithAfter(t *testing.T) {
	chID := mmID("ch1")
	p1, p2, p3 := mmID("p1"), mmID("p2"), mmID("p3")

	var seenURLs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		seenURLs = append(seenURLs, r.URL.RequestURI())
		q := r.URL.Query()
		if q.Get("since") != "" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"order": []string{p2, p1},
				"posts": map[string]any{
					p1: map[string]any{"id": p1, "create_at": 1000, "message": "first"},
					p2: map[string]any{"id": p2, "create_at": 2000, "message": "second"},
				},
			})
			return
		}
		if q.Get("after") == p2 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"order": []string{p3},
				"posts": map[string]any{
					p3: map[string]any{"id": p3, "create_at": 3000, "message": "third"},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"order": []string{}, "posts": map[string]any{}})
	}))
	defer srv.Close()

	client, err := NewClient(srv.URL, "tok", true, WithHTTPClient(srv.Client()), WithSinceCap(2))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	pl, err := client.GetChannelPostsSince(context.Background(), chID, 500)
	if err != nil {
		t.Fatalf("GetChannelPostsSince: %v", err)
	}
	if len(pl.Posts) != 3 {
		t.Fatalf("expected 3 merged posts, got %d: %+v", len(pl.Posts), pl.Posts)
	}
	for _, id := range []string{p1, p2, p3} {
		if pl.Posts[id] == nil {
			t.Fatalf("missing post %s", id)
		}
	}
	var sawSince, sawAfter bool
	for _, u := range seenURLs {
		if strings.Contains(u, "since=500") {
			sawSince = true
		}
		if strings.Contains(u, "after="+p2) && strings.Contains(u, "per_page=200") {
			sawAfter = true
		}
	}
	if !sawSince || !sawAfter {
		t.Fatalf("expected since=500 and after=%s&per_page=200 requests, saw: %v", p2, seenURLs)
	}
}

func TestClientUserThreadsCRTSafeAndNullReactions(t *testing.T) {
	teamID := mmID("t1")
	postID := mmID("p1")

	var threadStatus atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/threads"):
			st := int(threadStatus.Load())
			w.WriteHeader(st)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "CRT disabled", "status_code": st})
		case strings.HasSuffix(r.URL.Path, "/reactions"):
			_, _ = w.Write([]byte("null"))
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srv.Close()

	client, err := NewClient(srv.URL, "tok", true, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	for _, status := range []int{http.StatusBadRequest, http.StatusNotFound, http.StatusNotImplemented} {
		threadStatus.Store(int32(status))
		threads, err := client.GetUserThreads(context.Background(), teamID, 0)
		if err != nil {
			t.Fatalf("status %d should return nil, nil; got err: %v", status, err)
		}
		if len(threads) != 0 {
			t.Fatalf("expected empty threads on status %d, got %d", status, len(threads))
		}
	}

	// 403 returns *PermissionError (not silently nil, and not *AuthError).
	threadStatus.Store(http.StatusForbidden)
	_, err = client.GetUserThreads(context.Background(), teamID, 0)
	var permErr *PermissionError
	if !errors.As(err, &permErr) {
		t.Fatalf("expected *PermissionError on 403 GetUserThreads, got %T: %v", err, err)
	}

	reactions, err := client.GetPostReactions(context.Background(), postID)
	if err != nil {
		t.Fatalf("GetPostReactions(null): %v", err)
	}
	if len(reactions) != 0 {
		t.Fatalf("expected 0 reactions, got %d", len(reactions))
	}
}

func TestClientCreatePostZeroRetryAndErrors(t *testing.T) {
	chID := mmID("ch1")
	rootID := mmID("proot")
	createdID := mmID("pcreated1")
	meID := mmID("ume")

	t.Run("success_and_validation", func(t *testing.T) {
		var calls atomic.Int32
		var gotAuth string
		var gotBody map[string]any

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method != http.MethodPost || r.URL.Path != "/api/v4/posts" {
				http.NotFound(w, r)
				return
			}
			calls.Add(1)
			gotAuth = r.Header.Get("Authorization")
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         createdID,
				"user_id":    meID,
				"channel_id": gotBody["channel_id"],
				"root_id":    gotBody["root_id"],
				"message":    gotBody["message"],
				"create_at":  1_700_000_009_000,
			})
		}))
		defer srv.Close()

		client, err := NewClient(srv.URL, "pat-create", true, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		if _, err := client.CreatePost(context.Background(), nil); err == nil {
			t.Fatalf("expected error on nil post")
		}

		// Flat DM reply with empty RootId is valid.
		created, err := client.CreatePost(context.Background(), &model.Post{
			ChannelId: chID,
			RootId:    "",
			Message:   "DM reply",
		})
		if err != nil || created.Id != createdID {
			t.Fatalf("flat DM CreatePost failed: %+v err=%v", created, err)
		}

		created, err = client.CreatePost(context.Background(), &model.Post{
			ChannelId: chID,
			RootId:    rootID,
			Message:   "我看下，下午给你回复",
		})
		if err != nil {
			t.Fatalf("CreatePost failed: %v", err)
		}
		if created.Id != createdID || created.ChannelId != chID || created.RootId != rootID || created.Message != "我看下，下午给你回复" {
			t.Fatalf("unexpected created post: %+v", created)
		}
		if calls.Load() != 2 {
			t.Fatalf("expected 2 total POST calls, got %d", calls.Load())
		}
		if !strings.EqualFold(gotAuth, "Bearer pat-create") {
			t.Fatalf("unexpected auth header: %q", gotAuth)
		}
	})

	t.Run("429_zero_retries_and_populates_retry_after", func(t *testing.T) {
		var calls atomic.Int32
		var sleeps atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "7")
			w.Header().Set("X-Ratelimit-Remaining", "0")
			w.Header().Set("X-Ratelimit-Reset", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "rate limited", "status_code": 429})
		}))
		defer srv.Close()

		client, err := NewClient(
			srv.URL, "pat-create", true,
			WithHTTPClient(srv.Client()),
			WithMaxRetries(5),
			WithSleepFunc(func(context.Context, time.Duration) error {
				sleeps.Add(1)
				return nil
			}),
		)
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		_, err = client.CreatePost(context.Background(), &model.Post{
			ChannelId: chID,
			RootId:    rootID,
			Message:   "do not duplicate",
		})
		var rlErr *RateLimitError
		if !errors.As(err, &rlErr) {
			t.Fatalf("expected *RateLimitError on CreatePost 429, got %T: %v", err, err)
		}
		if rlErr.StatusCode != 429 || rlErr.RetryAfter != 7*time.Second {
			t.Fatalf("expected StatusCode=429 RetryAfter=7s, got %+v", rlErr)
		}
		if calls.Load() != 1 {
			t.Fatalf("CreatePost MUST make exact 1 attempt (ZERO retries), got %d", calls.Load())
		}
		if sleeps.Load() != 0 {
			t.Fatalf("CreatePost MUST NOT sleep on 429, got %d sleeps", sleeps.Load())
		}
		// Rate-limit state was still updated from response headers.
		client.rateMu.Lock()
		rem := client.rateLimitRemaining
		resetSet := !client.rateLimitResetAt.IsZero()
		client.rateMu.Unlock()
		if rem == nil || *rem != 0 || !resetSet {
			t.Fatalf("expected rate limit state updated from CreatePost 429 headers")
		}
	})

	t.Run("pre_connect_dial_refused_returns_mattermost_error", func(t *testing.T) {
		// Reserve an ephemeral port and close it immediately so dial gets ECONNREFUSED.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		closedAddr := ln.Addr().String()
		_ = ln.Close()

		client, err := NewClient("http://"+closedAddr, "pat-create", true, WithTimeout(2*time.Second))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		defer client.Close()

		_, err = client.CreatePost(context.Background(), &model.Post{
			ChannelId: chID,
			Message:   "will fail before connect",
		})
		var mmErr *MattermostError
		var unknownErr *OutcomeUnknownError
		if !errors.As(err, &mmErr) || mmErr.StatusCode != 0 {
			t.Fatalf("expected *MattermostError(status=0) on dial refused, got %T: %v", err, err)
		}
		if errors.As(err, &unknownErr) {
			t.Fatalf("pre-connect dial error must NOT return *OutcomeUnknownError: %v", err)
		}
	})

	t.Run("pre_connect_dns_error_returns_mattermost_error", func(t *testing.T) {
		dnsTransport := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, &net.DNSError{Err: "no such host", Name: "nonexistent.invalid", IsNotFound: true}
		})
		hc := &http.Client{Transport: dnsTransport}
		client, err := NewClient("https://nonexistent.invalid", "pat-create", true, WithHTTPClient(hc))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		_, err = client.CreatePost(context.Background(), &model.Post{
			ChannelId: chID,
			Message:   "dns failure before connect",
		})
		var mmErr *MattermostError
		var unknownErr *OutcomeUnknownError
		if !errors.As(err, &mmErr) || mmErr.StatusCode != 0 {
			t.Fatalf("expected *MattermostError(status=0) on DNS error, got %T: %v", err, err)
		}
		if errors.As(err, &unknownErr) {
			t.Fatalf("pre-connect DNS error must NOT return *OutcomeUnknownError: %v", err)
		}
	})

	t.Run("mid_request_cancel_returns_context_canceled", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
		}))
		defer func() {
			close(release)
			srv.Close()
		}()

		client, err := NewClient(srv.URL, "pat-create", true, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := client.CreatePost(ctx, &model.Post{ChannelId: chID, Message: "cancelled"})
			errCh <- err
		}()
		<-started
		cancel()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled, got %T: %v", err, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("CreatePost did not abort promptly on ctx cancel")
		}
	})

	t.Run("post_write_eof_returns_outcome_unknown_error", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = io.ReadAll(r.Body)
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Errorf("ResponseWriter does not implement http.Hijacker")
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Errorf("Hijack: %v", err)
				return
			}
			_ = conn.Close()
		}))
		defer srv.Close()

		client, err := NewClient(srv.URL, "pat-create", true, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		_, err = client.CreatePost(context.Background(), &model.Post{
			ChannelId: chID,
			Message:   "sent then EOF",
		})
		var unknownErr *OutcomeUnknownError
		if !errors.As(err, &unknownErr) {
			t.Fatalf("expected *OutcomeUnknownError on post-write EOF, got %T: %v", err, err)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected exact 1 attempt on post-write EOF, got %d", calls.Load())
		}
	})

	t.Run("post_write_tcp_reset_returns_outcome_unknown_error", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = io.ReadAll(r.Body)
			hj, ok := w.(http.Hijacker)
			if !ok {
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				return
			}
			if tc, ok := conn.(*net.TCPConn); ok {
				_ = tc.SetLinger(0)
			}
			_ = conn.Close()
		}))
		defer srv.Close()

		client, err := NewClient(srv.URL, "pat-create", true, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		_, err = client.CreatePost(context.Background(), &model.Post{
			ChannelId: chID,
			Message:   "sent then RST",
		})
		var unknownErr *OutcomeUnknownError
		if !errors.As(err, &unknownErr) {
			t.Fatalf("expected *OutcomeUnknownError on post-write RST, got %T: %v", err, err)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected exact 1 attempt on post-write RST, got %d", calls.Load())
		}
	})

	t.Run("post_write_read_timeout_returns_outcome_unknown_error", func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = io.ReadAll(r.Body)
			<-release
		}))
		defer func() {
			close(release)
			srv.Close()
		}()

		// Case A: http.Client.Timeout expires while waiting for response headers.
		client, err := NewClient(srv.URL, "pat-create", true, WithTimeout(80*time.Millisecond))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		defer client.Close()

		_, err = client.CreatePost(context.Background(), &model.Post{
			ChannelId: chID,
			Message:   "sent then client timeout",
		})
		var unknownErr *OutcomeUnknownError
		if !errors.As(err, &unknownErr) {
			t.Fatalf("expected *OutcomeUnknownError on client read timeout, got %T: %v", err, err)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected 1 attempt on client timeout, got %d", calls.Load())
		}

		// Case B: caller context deadline expires after request was written.
		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		client2, err := NewClient(srv.URL, "pat-create", true, WithTimeout(5*time.Second))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		defer client2.Close()

		_, err = client2.CreatePost(ctx, &model.Post{
			ChannelId: chID,
			Message:   "sent then ctx deadline",
		})
		unknownErr = nil
		if !errors.As(err, &unknownErr) {
			t.Fatalf("expected *OutcomeUnknownError on post-write ctx deadline, got %T: %v", err, err)
		}
	})
}

func TestClient5xxHTMLProxyErrorsTruncatedAndSanitized(t *testing.T) {
	// Include multi-byte UTF-8 runes around byte 200 and embedded secrets.
	htmlBody := "<html><head><title>502 Bad Gateway</title></head><body>" +
		strings.Repeat("网关错误", 45) +
		" Authorization: Bearer secret-proxy-pat-999 token=leak_tok_123 " +
		"https://admin:proxy-pass@internal.mm.local/api/v4/users/me " +
		strings.Repeat("x", 300) +
		"</body></html>"

	for _, status := range []int{http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprintf("status_%d", status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(status)
				_, _ = w.Write([]byte(htmlBody))
			}))
			defer srv.Close()

			client, err := NewClient(srv.URL, "pat-5xx", true, WithHTTPClient(srv.Client()))
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}

			_, err = client.GetMe(context.Background())
			var mmErr *MattermostError
			if !errors.As(err, &mmErr) {
				t.Fatalf("expected *MattermostError on %d, got %T: %v", status, err, err)
			}
			if mmErr.StatusCode != status {
				t.Fatalf("expected StatusCode=%d, got %d", status, mmErr.StatusCode)
			}
			msg := mmErr.Error()
			if !utf8.ValidString(msg) {
				t.Fatalf("error message is not valid UTF-8: %q", msg)
			}
			if len([]rune(msg)) > maxErrorDetailRunes+80 {
				t.Fatalf("error message not truncated: len=%d runes", len([]rune(msg)))
			}
			for _, secret := range []string{"secret-proxy-pat-999", "leak_tok_123", "proxy-pass", "pat-5xx"} {
				if strings.Contains(msg, secret) {
					t.Fatalf("error message leaked secret %q: %s", secret, msg)
				}
			}
		})
	}
}

func TestValidateIDAndRejectedBeforeNetworkCall(t *testing.T) {
	validIDs := []string{
		"aaaaaaaaaaaaaaaaaaaaaaaaaa",
		"0123456789abcdefghijklmnop",
		mmID("chan1"),
	}
	for _, id := range validIDs {
		if err := ValidateID(id); err != nil {
			t.Fatalf("ValidateID(%q) unexpectedly failed: %v", id, err)
		}
	}

	invalidIDs := []string{
		"",
		"../admin",
		"ch/1",
		"short",
		"ch-1",
		"AAAAAAAAAAAAAAAAAAAAAAAAAA",
		"aaaaaaaaaaaaaaaaaaaaaaaaaaa", // 27 chars
		"aaaaaaaaaaaaaaaaaaaaaaaaa!",
	}
	for _, id := range invalidIDs {
		err := ValidateID(id)
		var mmErr *MattermostError
		if !errors.As(err, &mmErr) {
			t.Fatalf("ValidateID(%q): expected *MattermostError, got %T: %v", id, err, err)
		}
	}

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client, err := NewClient(srv.URL, "tok", true, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx := context.Background()
	validCh := mmID("validch")

	badCalls := []struct {
		name string
		fn   func() error
	}{
		{"GetTeamChannels", func() error { _, err := client.GetTeamChannels(ctx, "../admin"); return err }},
		{"GetChannel", func() error { _, err := client.GetChannel(ctx, "ch/1"); return err }},
		{"GetUser", func() error { _, err := client.GetUser(ctx, "u1"); return err }},
		{"GetChannelPostsSince", func() error { _, err := client.GetChannelPostsSince(ctx, "short", 0); return err }},
		{"GetPostsBefore_bad_ch", func() error { _, err := client.GetPostsBefore(ctx, "../ch", mmID("p1"), 0, 5); return err }},
		{"GetPostsBefore_bad_post", func() error { _, err := client.GetPostsBefore(ctx, validCh, "../p", 0, 5); return err }},
		{"GetPostsAfter_bad_ch", func() error { _, err := client.GetPostsAfter(ctx, "bad", mmID("p1"), 0, 5); return err }},
		{"GetPostsAfter_bad_post", func() error { _, err := client.GetPostsAfter(ctx, validCh, "bad/post", 0, 5); return err }},
		{"GetPost", func() error { _, err := client.GetPost(ctx, "../p"); return err }},
		{"GetPostThread", func() error { _, err := client.GetPostThread(ctx, "bad_id"); return err }},
		{"GetUserThreads", func() error { _, err := client.GetUserThreads(ctx, "t1", 0); return err }},
		{"SearchPosts", func() error { _, err := client.SearchPosts(ctx, "t/1", "hello"); return err }},
		{"GetFileInfosForPost", func() error { _, err := client.GetFileInfosForPost(ctx, "bad/file"); return err }},
		{"GetPostReactions", func() error { _, err := client.GetPostReactions(ctx, "p-1"); return err }},
		{"GetReactions", func() error { _, err := client.GetReactions(ctx, "p-1"); return err }},
		{"SaveReaction_bad_user", func() error {
			_, err := client.SaveReaction(ctx, &model.Reaction{UserId: "bad", PostId: mmID("p1"), EmojiName: "+1"})
			return err
		}},
		{"SaveReaction_bad_post", func() error {
			_, err := client.SaveReaction(ctx, &model.Reaction{UserId: mmID("u1"), PostId: "../p", EmojiName: "+1"})
			return err
		}},
		{"SaveReaction_bad_emoji", func() error {
			_, err := client.SaveReaction(ctx, &model.Reaction{UserId: mmID("u1"), PostId: mmID("p1"), EmojiName: "../evil"})
			return err
		}},
		{"DeleteReaction_bad_emoji", func() error {
			return client.DeleteReaction(ctx, &model.Reaction{UserId: mmID("u1"), PostId: mmID("p1"), EmojiName: ":::"})
		}},
		{"DownloadFile_bad_id", func() error {
			_, _, _, _, err := client.DownloadFile(ctx, "../etc/passwd", false)
			return err
		}},
		{"CreatePost_bad_channel", func() error {
			_, err := client.CreatePost(ctx, &model.Post{ChannelId: "../admin", Message: "hi"})
			return err
		}},
		{"CreatePost_bad_root", func() error {
			_, err := client.CreatePost(ctx, &model.Post{ChannelId: validCh, RootId: "bad/root", Message: "hi"})
			return err
		}},
	}

	for _, tc := range badCalls {
		err := tc.fn()
		var mmErr *MattermostError
		if !errors.As(err, &mmErr) {
			t.Fatalf("%s: expected *MattermostError, got %T: %v", tc.name, err, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("invalid IDs must be rejected BEFORE any HTTP request, got %d hits", hits.Load())
	}
}

func TestSanitizeSecretAndClientErrorRedaction(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		forbids []string
	}{
		{
			in:      "Authorization: Bearer my-super-secret-pat-123 failed",
			want:    "Authorization: Bearer [REDACTED] failed",
			forbids: []string{"my-super-secret-pat-123"},
		},
		{
			in:      "GET https://alice:s3cr3tPass@chat.example.com/api/v4/users/me?token=abc123&foo=bar",
			want:    "GET https://[REDACTED]@chat.example.com/api/v4/users/me?token=[REDACTED]&foo=bar",
			forbids: []string{"alice:s3cr3tPass", "s3cr3tPass", "abc123"},
		},
		{
			in:      "dial wss://bot:pw99@mm.internal:8065/api/v4/websocket",
			want:    "dial wss://[REDACTED]@mm.internal:8065/api/v4/websocket",
			forbids: []string{"bot:pw99", "pw99"},
		},
		{
			in:      `{"token":"json-tok-777","secret":"sec-888","password":"pw-999","user":"alice"}`,
			want:    `{"token":"[REDACTED]","secret":"[REDACTED]","password":"[REDACTED]","user":"alice"}`,
			forbids: []string{"json-tok-777", "sec-888", "pw-999"},
		},
		{
			in:      "secret=mysec password=mypw mm_token=pat_555",
			want:    "secret=[REDACTED] password=[REDACTED] mm_token=[REDACTED]",
			forbids: []string{"mysec", "mypw", "pat_555"},
		},
		{
			in:   "https://chat.example.com/api?email=alice@example.com",
			want: "https://chat.example.com/api?email=alice@example.com",
		},
	}

	for _, tc := range cases {
		got := SanitizeSecret(tc.in)
		if got != tc.want {
			t.Fatalf("SanitizeSecret(%q)\n got: %q\nwant: %q", tc.in, got, tc.want)
		}
		for _, f := range tc.forbids {
			if strings.Contains(got, f) {
				t.Fatalf("SanitizeSecret leaked %q in %q", f, got)
			}
		}
	}

	// Real client error with URL userinfo redacts credentials in returned error and String().
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()

	client, err := NewClient("http://deploy:topsecret99@"+closedAddr, "bearer-pat-888", true, WithTimeout(time.Second))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	if strings.Contains(client.String(), "topsecret99") || strings.Contains(client.String(), "bearer-pat-888") {
		t.Fatalf("Client.String leaked secret: %s", client.String())
	}

	_, err = client.GetMe(context.Background())
	if err == nil {
		t.Fatalf("expected dial error")
	}
	if strings.Contains(err.Error(), "topsecret99") || strings.Contains(err.Error(), "bearer-pat-888") {
		t.Fatalf("client error leaked secret: %s", err.Error())
	}
}

func TestClientContextCancellationMidRequestAndMidBackoff(t *testing.T) {
	t.Run("mid_request_cancel", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-started:
			default:
				close(started)
			}
			<-release
		}))
		defer func() {
			close(release)
			srv.Close()
		}()

		client, err := NewClient(srv.URL, "tok", true, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := client.GetMe(ctx)
			errCh <- err
		}()

		<-started
		cancel()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled, got %T: %v", err, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("GetMe did not abort promptly on context cancel")
		}
	})

	t.Run("mid_backoff_sleep_cancel", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "25")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "slow down", "status_code": 429})
		}))
		defer srv.Close()

		// Use real defaultSleep to verify timer aborts immediately when ctx cancels!
		client, err := NewClient(srv.URL, "tok", true, WithHTTPClient(srv.Client()), WithMaxRetries(3))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err = client.GetMe(ctx)
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded during backoff sleep, got %T: %v", err, err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("backoff sleep did not wake on ctx cancel: elapsed=%v", elapsed)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected 1 HTTP call before cancelled sleep, got %d", calls.Load())
		}
	})
}

func TestClientSSLCertFileAndInsecureSkipVerify(t *testing.T) {
	// Generate a self-signed PEM certificate file to validate SSL_CERT_FILE loading.
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		IsCA:         true,
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	certPath := filepath.Join(t.TempDir(), "custom-ca.pem")
	pemData := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(certPath, pemData, 0o600); err != nil {
		t.Fatalf("write cert: %v", err)
	}

	c1, err := NewClient("https://127.0.0.1:8443", "tok", true, WithCertFile(certPath))
	if err != nil {
		t.Fatalf("NewClient with cert file: %v", err)
	}
	if c1.tlsConfig == nil || c1.tlsConfig.RootCAs == nil || c1.tlsConfig.InsecureSkipVerify {
		t.Fatalf("expected custom RootCAs with VerifySSL=true, got %+v", c1.tlsConfig)
	}

	c2, err := NewClient("https://127.0.0.1:8443", "tok", false)
	if err != nil {
		t.Fatalf("NewClient verifySSL=false: %v", err)
	}
	if c2.tlsConfig == nil || !c2.tlsConfig.InsecureSkipVerify {
		t.Fatalf("expected InsecureSkipVerify=true, got %+v", c2.tlsConfig)
	}

	// Missing cert file returns clean error.
	if _, err := NewClient("https://127.0.0.1:8443", "tok", true, WithCertFile(filepath.Join(t.TempDir(), "missing.pem"))); err == nil {
		t.Fatalf("expected error for missing SSL_CERT_FILE")
	}
}

func TestBuildWSURLAndDialWebSocket(t *testing.T) {
	if got := BuildWSURL("https://chat.example.com", "", 0); got != "wss://chat.example.com/api/v4/websocket" {
		t.Fatalf("unexpected initial WS URL: %s", got)
	}
	if got := BuildWSURL("https://chat.example.com/sub/", "c1", 5); got != "wss://chat.example.com/sub/api/v4/websocket?connection_id=c1&sequence_number=5" {
		t.Fatalf("unexpected reliable WS URL: %s", got)
	}
	if got := BuildWSURL("http://127.0.0.1:8065", "c2", 1); got != "ws://127.0.0.1:8065/api/v4/websocket?connection_id=c2&sequence_number=1" {
		t.Fatalf("unexpected ws:// URL: %s", got)
	}

	// Live httptest WebSocket server checking Reliable WS query params, Authorization header, and hello event.
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var (
		mu       sync.Mutex
		gotQuery string
		gotAuth  string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v4/websocket" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		gotQuery = r.URL.RawQuery
		gotAuth = r.Header.Get("Authorization")
		mu.Unlock()
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		// Read auth challenge sent by model.WebSocketClient.
		var req map[string]any
		_ = conn.ReadJSON(&req)
		_ = conn.WriteJSON(map[string]any{"status": "OK", "seq_reply": 1})
		_ = conn.WriteJSON(map[string]any{
			"event": "hello",
			"seq":   0,
			"data":  map[string]any{"connection_id": "conn-next"},
		})
		time.Sleep(150 * time.Millisecond)
	}))
	defer srv.Close()

	client, err := NewClient(srv.URL, "pat-ws", true, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ws, err := client.DialWebSocket(ctx, "conn-prev", 7)
	if err != nil {
		t.Fatalf("DialWebSocket: %v", err)
	}
	defer ws.Close()

	select {
	case ev := <-ws.Events():
		if ev == nil || ev.EventType() != model.WebsocketEventHello {
			t.Fatalf("expected hello event, got %+v", ev)
		}
		if ev.GetData()["connection_id"] != "conn-next" {
			t.Fatalf("unexpected connection_id: %v", ev.GetData()["connection_id"])
		}
	case <-ctx.Done():
		t.Fatalf("timed out waiting for hello event")
	}

	mu.Lock()
	q, a := gotQuery, gotAuth
	mu.Unlock()
	if !strings.Contains(q, "connection_id=conn-prev") || !strings.Contains(q, "sequence_number=7") {
		t.Fatalf("expected reliable WS query params, got %q", q)
	}
	if a != "Bearer pat-ws" {
		t.Fatalf("expected Bearer auth header on reliable WS upgrade, got %q", a)
	}
}

func TestDialWebSocketHandshakeAuthTransientAndStalledCancel(t *testing.T) {
	// 401 and 403 -> *AuthError.
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(fmt.Sprintf("handshake_%d_auth_error", status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
			}))
			defer srv.Close()

			client, err := NewClient(srv.URL, "bad-tok", true, WithHTTPClient(srv.Client()))
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}

			_, err = client.DialWebSocket(context.Background(), "conn-1", 1)
			var authErr *AuthError
			if !errors.As(err, &authErr) || authErr.StatusCode != status {
				t.Fatalf("expected *AuthError(%d) on WS handshake, got %T: %v", status, err, err)
			}
		})
	}

	// 502 and 503 -> transient *MattermostError (NOT *AuthError).
	for _, status := range []int{http.StatusBadGateway, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprintf("handshake_%d_transient", status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				_, _ = w.Write([]byte("<html>502 Bad Gateway</html>"))
			}))
			defer srv.Close()

			client, err := NewClient(srv.URL, "tok", true, WithHTTPClient(srv.Client()))
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}

			_, err = client.DialWebSocket(context.Background(), "", 0)
			var mmErr *MattermostError
			var authErr *AuthError
			if !errors.As(err, &mmErr) {
				t.Fatalf("expected *MattermostError on %d WS handshake, got %T: %v", status, err, err)
			}
			if errors.As(err, &authErr) {
				t.Fatalf("5xx WS handshake must NOT return *AuthError: %v", err)
			}
		})
	}

	// TCP refused -> transient *MattermostError.
	t.Run("tcp_refused_transient", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		_ = ln.Close()

		client, err := NewClient("http://"+addr, "tok", true, WithTimeout(2*time.Second))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		defer client.Close()

		_, err = client.DialWebSocket(context.Background(), "", 0)
		var mmErr *MattermostError
		var authErr *AuthError
		if !errors.As(err, &mmErr) || errors.As(err, &authErr) {
			t.Fatalf("expected transient *MattermostError on TCP refused, got %T: %v", err, err)
		}
	})

	// Stalled HTTP upgrade after TCP accept aborts immediately on ctx cancel.
	t.Run("stalled_upgrade_aborts_on_ctx_cancel", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		accepted := make(chan struct{})
		release := make(chan struct{})
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			close(accepted)
			<-release
		}()
		defer close(release)

		client, err := NewClient("http://"+ln.Addr().String(), "tok", true, WithTimeout(10*time.Second))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		defer client.Close()

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := client.DialWebSocket(ctx, "", 0)
			errCh <- err
		}()

		<-accepted
		cancel()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled on stalled WS upgrade, got %T: %v", err, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("DialWebSocket hung on stalled upgrade after ctx cancel")
		}
	})
}

func TestClientProactiveRateLimitWindowAndAdditionalEndpoints(t *testing.T) {
	u2 := mmID("u2")
	p1, p2 := mmID("p1"), mmID("p2")
	t1, c1 := mmID("t1"), mmID("c1")

	var sleeps []time.Duration
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v4/users/" + u2:
			w.Header().Set("X-Ratelimit-Remaining", "0")
			w.Header().Set("X-Ratelimit-Reset", "3")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": u2, "username": "bob"})
		case "/api/v4/posts/" + p1:
			w.Header().Set("X-Ratelimit-Remaining", "10")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": p1, "message": "hello", "create_at": 100})
		case "/api/v4/posts/" + p1 + "/thread":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"order": []string{p2, p1},
				"posts": map[string]any{
					p2: map[string]any{"id": p2, "create_at": 200, "message": "reply"},
					p1: map[string]any{"id": p1, "create_at": 100, "message": "root"},
				},
			})
		case "/api/v4/teams/" + t1 + "/posts/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"order": []string{p1},
				"posts": map[string]any{p1: map[string]any{"id": p1, "create_at": 100}},
			})
		case "/api/v4/users/me/teams/" + t1 + "/channels":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": c1, "name": "town-square"}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := NewClient(
		srv.URL, "tok", true,
		WithHTTPClient(srv.Client()),
		WithSleepFunc(func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		}),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	u, err := client.GetUser(context.Background(), u2)
	if err != nil || u.Username != "bob" {
		t.Fatalf("GetUser: %+v err=%v", u, err)
	}
	// Next call must sleep proactively because X-Ratelimit-Remaining was 0!
	p, err := client.GetPost(context.Background(), p1)
	if err != nil || p.Id != p1 {
		t.Fatalf("GetPost: %+v err=%v", p, err)
	}
	if len(sleeps) != 1 || sleeps[0] <= 0 || sleeps[0] > 3*time.Second {
		t.Fatalf("expected 1 proactive rate-limit sleep <=3s, got %v", sleeps)
	}

	thread, err := client.GetPostThread(context.Background(), p1)
	if err != nil {
		t.Fatalf("GetPostThread: %v", err)
	}
	sorted := ExtractSortedPosts(thread)
	if len(sorted) != 2 || sorted[0].Id != p1 || sorted[1].Id != p2 {
		t.Fatalf("expected oldest-first sorted posts [%s, %s], got %+v", p1, p2, sorted)
	}

	found, err := client.SearchPosts(context.Background(), t1, "from:bob")
	if err != nil || len(found.Posts) != 1 {
		t.Fatalf("SearchPosts: %+v err=%v", found, err)
	}

	chs, err := client.GetTeamChannels(context.Background(), t1)
	if err != nil || len(chs) != 1 || chs[0].Id != c1 {
		t.Fatalf("GetTeamChannels: %+v err=%v", chs, err)
	}
}

func TestDialWebSocketForcesHTTP11ALPNOverHTTP2TLSServer(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	userID := mmID("uh2me")

	var (
		mu             sync.Mutex
		restProtoMajor int
		wsProtoMajor   int
		wsALPN         string
		helloProtos    [][]string
	)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v4/users/me":
			mu.Lock()
			restProtoMajor = r.ProtoMajor
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": userID, "username": "elvin"})
		case "/api/v4/websocket":
			mu.Lock()
			wsProtoMajor = r.ProtoMajor
			if r.TLS != nil {
				wsALPN = r.TLS.NegotiatedProtocol
			}
			mu.Unlock()
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			var req map[string]any
			_ = conn.ReadJSON(&req)
			_ = conn.WriteJSON(map[string]any{"status": "OK", "seq_reply": 1})
			_ = conn.WriteJSON(map[string]any{
				"event": "hello",
				"seq":   0,
				"data":  map[string]any{"connection_id": "conn-h11-ws"},
			})
			time.Sleep(150 * time.Millisecond)
		default:
			http.NotFound(w, r)
		}
	}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{
		NextProtos: []string{"h2", "http/1.1"},
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			cp := append([]string(nil), hello.SupportedProtos...)
			mu.Lock()
			helloProtos = append(helloProtos, cp)
			mu.Unlock()
			return nil, nil
		},
	}
	srv.StartTLS()
	defer srv.Close()

	// Case 1: Owned http.Transport with ForceAttemptHTTP2:true and verifySSL=false.
	client, err := NewClient(srv.URL, "pat-h2-ws", false)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	tr, ok := client.httpClient.Transport.(*http.Transport)
	if !ok || tr.TLSClientConfig == nil {
		t.Fatalf("expected owned *http.Transport with cloned TLSClientConfig")
	}
	if tr.TLSClientConfig == client.tlsConfig {
		t.Fatalf("http.Transport.TLSClientConfig must be cloned, not shared with Client.tlsConfig")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// REST call negotiates HTTP/2 and mutates transport's TLSClientConfig.NextProtos with "h2".
	me, err := client.GetMe(ctx)
	if err != nil || me.Id != userID {
		t.Fatalf("GetMe over HTTP/2 TLS failed: me=%+v err=%v", me, err)
	}
	mu.Lock()
	gotRestProto := restProtoMajor
	mu.Unlock()
	if gotRestProto != 2 {
		t.Fatalf("expected REST call to use HTTP/2, got HTTP/%d", gotRestProto)
	}
	for _, proto := range client.tlsConfig.NextProtos {
		if proto == "h2" {
			t.Fatalf("Client.tlsConfig.NextProtos was unexpectedly mutated with h2: %v", client.tlsConfig.NextProtos)
		}
	}

	// Simulate an even stronger transport mutation and verify DialWebSocket still negotiates http/1.1.
	tr.TLSClientConfig.NextProtos = []string{"h2"}

	ws, err := client.DialWebSocket(ctx, "", 0)
	if err != nil {
		t.Fatalf("DialWebSocket against HTTP/2 TLS server failed: %v", err)
	}
	defer ws.Close()

	select {
	case ev := <-ws.Events():
		if ev == nil || ev.EventType() != model.WebsocketEventHello {
			t.Fatalf("expected hello event, got %+v", ev)
		}
	case <-ctx.Done():
		t.Fatalf("timed out waiting for hello event over WSS")
	}

	mu.Lock()
	gotWSProto, gotALPN := wsProtoMajor, wsALPN
	var lastHello []string
	if len(helloProtos) > 0 {
		lastHello = helloProtos[len(helloProtos)-1]
	}
	mu.Unlock()
	if gotWSProto != 1 || gotALPN != "http/1.1" {
		t.Fatalf("expected WebSocket to negotiate HTTP/1.1 (ALPN http/1.1), got HTTP/%d ALPN=%q", gotWSProto, gotALPN)
	}
	if !slices.Equal(lastHello, []string{"http/1.1"}) {
		t.Fatalf("expected WebSocket ClientHello SupportedProtos=[http/1.1], got %v", lastHello)
	}

	// Case 2: Injected http.Client whose Transport already carries NextProtos=["h2", "http/1.1"].
	hc := srv.Client()
	if htr, ok := hc.Transport.(*http.Transport); ok && htr.TLSClientConfig != nil {
		htr.TLSClientConfig.NextProtos = []string{"h2", "http/1.1"}
	}
	client2, err := NewClient(srv.URL, "pat-h2-ws", true, WithHTTPClient(hc))
	if err != nil {
		t.Fatalf("NewClient with injected HTTP/2 client: %v", err)
	}
	ws2, err := client2.DialWebSocket(ctx, "", 0)
	if err != nil {
		t.Fatalf("DialWebSocket with injected HTTP/2 client failed: %v", err)
	}
	defer ws2.Close()
	select {
	case ev := <-ws2.Events():
		if ev == nil || ev.EventType() != model.WebsocketEventHello {
			t.Fatalf("expected hello event on client2, got %+v", ev)
		}
	case <-ctx.Done():
		t.Fatalf("timed out waiting for hello event on client2")
	}
}

func TestClientDrawerEndpointsWriteSafetyAndDownloadFile(t *testing.T) {
	chID := mmID("chctx")
	postID := mmID("postctx")
	beforeID := mmID("postbefore")
	afterID := mmID("postafter")
	userID := mmID("userctx")
	fileID := mmID("filectx")
	file429 := mmID("file429")
	file403 := mmID("file403")
	file401 := mmID("file401")

	var (
		saveHits   atomic.Int32
		deleteHits atomic.Int32
		lastSaved  model.Reaction
		lastDelURL string
		saveMode   atomic.Int32 // 0=ok, 1=429
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/channels/"+chID+"/posts":
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Get("before") == postID {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"order": []string{beforeID},
					"posts": map[string]any{beforeID: map[string]any{"id": beforeID, "channel_id": chID, "message": "before msg", "create_at": 1000}},
				})
				return
			}
			if r.URL.Query().Get("after") == postID {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"order": []string{afterID},
					"posts": map[string]any{afterID: map[string]any{"id": afterID, "channel_id": chID, "message": "after msg", "create_at": 3000}},
				})
				return
			}
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/posts/"+postID+"/files/info":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": fileID, "name": "trace.png", "extension": "png", "mime_type": "image/png", "size": 1234, "width": 640, "height": 360, "has_preview_image": true},
			})
			return
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/posts/"+postID+"/reactions":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"user_id": userID, "post_id": postID, "emoji_name": "eyes"},
			})
			return
		case r.Method == http.MethodPost && r.URL.Path == "/api/v4/reactions":
			saveHits.Add(1)
			if saveMode.Load() == 1 {
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(http.StatusTooManyRequests)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "slow down", "status_code": 429})
				return
			}
			_ = json.NewDecoder(r.Body).Decode(&lastSaved)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(lastSaved)
			return
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v4/users/"+userID+"/posts/"+postID+"/reactions/"):
			deleteHits.Add(1)
			lastDelURL = r.URL.Path
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"OK"}`))
			return
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/files/"+fileID:
			if r.Header.Get("Authorization") != "Bearer pat-drawer" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Disposition", `attachment; filename="latency.png"`)
			_, _ = w.Write([]byte("PNGDATA123"))
			return
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/files/"+fileID+"/thumbnail":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Disposition", `inline; filename="latency_thumb.jpg"`)
			_, _ = w.Write([]byte("THUMBDATA"))
			return
		case r.URL.Path == "/api/v4/files/"+file401:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"expired Bearer secret-xyz"}`))
			return
		case r.URL.Path == "/api/v4/files/"+file403:
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"channel forbidden"}`))
			return
		case r.URL.Path == "/api/v4/files/"+file429:
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"message":"rate limit hit"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	client, err := NewClient(srv.URL, "pat-drawer", true, WithHTTPClient(srv.Client()), WithJitterFunc(zeroJitter))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx := context.Background()

	// GetPostsBefore & GetPostsAfter.
	beforePL, err := client.GetPostsBefore(ctx, chID, postID, 0, 5)
	if err != nil || len(beforePL.Posts) != 1 || beforePL.Posts[beforeID].Message != "before msg" {
		t.Fatalf("GetPostsBefore = (%+v, %v)", beforePL, err)
	}
	afterPL, err := client.GetPostsAfter(ctx, chID, postID, 0, 5)
	if err != nil || len(afterPL.Posts) != 1 || afterPL.Posts[afterID].Message != "after msg" {
		t.Fatalf("GetPostsAfter = (%+v, %v)", afterPL, err)
	}

	// GetFileInfosForPost & GetReactions.
	infos, err := client.GetFileInfosForPost(ctx, postID)
	if err != nil || len(infos) != 1 || infos[0].Id != fileID || infos[0].Name != "trace.png" {
		t.Fatalf("GetFileInfosForPost = (%+v, %v)", infos, err)
	}
	rxs, err := client.GetReactions(ctx, postID)
	if err != nil || len(rxs) != 1 || rxs[0].EmojiName != "eyes" {
		t.Fatalf("GetReactions = (%+v, %v)", rxs, err)
	}

	// SaveReaction normalizes emoji name.
	saved, err := client.SaveReaction(ctx, &model.Reaction{UserId: userID, PostId: postID, EmojiName: " :+1: "})
	if err != nil || saved.EmojiName != "+1" || lastSaved.EmojiName != "+1" {
		t.Fatalf("SaveReaction = (%+v, %v) lastSaved=%+v", saved, err, lastSaved)
	}

	// SaveReaction has ZERO automatic retries on 429!
	saveMode.Store(1)
	beforeSaveHits := saveHits.Load()
	_, err = client.SaveReaction(ctx, &model.Reaction{UserId: userID, PostId: postID, EmojiName: "eyes"})
	var rlErr *RateLimitError
	if !errors.As(err, &rlErr) || saveHits.Load()-beforeSaveHits != 1 {
		t.Fatalf("SaveReaction 429 must not retry: hits=%d err=%v", saveHits.Load()-beforeSaveHits, err)
	}
	saveMode.Store(0)

	// DeleteReaction normalizes emoji and hits exact DELETE endpoint.
	if err := client.DeleteReaction(ctx, &model.Reaction{UserId: userID, PostId: postID, EmojiName: ":EYES:"}); err != nil {
		t.Fatalf("DeleteReaction: %v", err)
	}
	if deleteHits.Load() != 1 || !strings.HasSuffix(lastDelURL, "/reactions/eyes") {
		t.Fatalf("unexpected DeleteReaction call: hits=%d path=%q", deleteHits.Load(), lastDelURL)
	}

	// SaveReaction post-write transport EOF -> *OutcomeUnknownError with ZERO retries!
	var rtHits atomic.Int32
	eofClient, err := NewClient("http://mm.local", "pat-eof", true, WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rtHits.Add(1)
			return nil, io.ErrUnexpectedEOF
		}),
	}))
	if err != nil {
		t.Fatalf("NewClient eof: %v", err)
	}
	_, err = eofClient.SaveReaction(ctx, &model.Reaction{UserId: userID, PostId: postID, EmojiName: "pushpin"})
	var unkErr *OutcomeUnknownError
	if !errors.As(err, &unkErr) || rtHits.Load() != 1 {
		t.Fatalf("SaveReaction post-write EOF expected *OutcomeUnknownError with 1 attempt, got hits=%d err=%T:%v", rtHits.Load(), err, err)
	}

	// DownloadFile streaming full & thumbnail.
	body, ct, fn, sz, err := client.DownloadFile(ctx, fileID, false)
	if err != nil {
		t.Fatalf("DownloadFile full: %v", err)
	}
	rawBytes, _ := io.ReadAll(body)
	_ = body.Close()
	if string(rawBytes) != "PNGDATA123" || ct != "image/png" || fn != "latency.png" || sz != 10 {
		t.Fatalf("unexpected full DownloadFile: data=%q ct=%q fn=%q sz=%d", string(rawBytes), ct, fn, sz)
	}

	tbody, tct, tfn, tsz, err := client.DownloadFile(ctx, fileID, true)
	if err != nil {
		t.Fatalf("DownloadFile thumb: %v", err)
	}
	thumbBytes, _ := io.ReadAll(tbody)
	_ = tbody.Close()
	if string(thumbBytes) != "THUMBDATA" || tct != "image/jpeg" || tfn != "latency_thumb.jpg" || tsz != 9 {
		t.Fatalf("unexpected thumb DownloadFile: data=%q ct=%q fn=%q sz=%d", string(thumbBytes), tct, tfn, tsz)
	}

	// DownloadFile error mapping & secret redaction.
	_, _, _, _, err = client.DownloadFile(ctx, file401, false)
	var authErr *AuthError
	if !errors.As(err, &authErr) || authErr.StatusCode != 401 || strings.Contains(err.Error(), "secret-xyz") {
		t.Fatalf("DownloadFile 401 expected redacted *AuthError, got %T: %v", err, err)
	}

	_, _, _, _, err = client.DownloadFile(ctx, file403, false)
	var permErr *PermissionError
	if !errors.As(err, &permErr) || permErr.StatusCode != 403 {
		t.Fatalf("DownloadFile 403 expected *PermissionError, got %T: %v", err, err)
	}

	_, _, _, _, err = client.DownloadFile(ctx, file429, false)
	var mmErr *MattermostError
	if !errors.As(err, &mmErr) || mmErr.StatusCode != 429 || !errors.As(err, &rlErr) {
		t.Fatalf("DownloadFile 429 expected *MattermostError(429) & *RateLimitError, got %T: %v", err, err)
	}
}

func TestSanitizeSecretRedactsTokenSchemeAndWSHandshakeNoProbeWAF403(t *testing.T) {
	if got := SanitizeSecret("Authorization: Token pat-token-999 failed"); got != "Authorization: Token [REDACTED] failed" {
		t.Fatalf("SanitizeSecret missed Token scheme: %q", got)
	}

	// Server returns 502 on real WebSocket Upgrade, and 403 on plain non-Upgrade GET (simulating WAF).
	// DialWebSocket MUST observe 502 directly from the Upgrade response (1 request total) and return
	// transient *MattermostError, NEVER issuing a second GET probe that gets misclassified as *AuthError!
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	client, err := NewClient(srv.URL, "pat-test", true, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	_, err = client.DialWebSocket(context.Background(), "", 0)
	var authErr *AuthError
	var mmErr *MattermostError
	if errors.As(err, &authErr) {
		t.Fatalf("non-Upgrade WAF 403 must NOT trigger *AuthError: %v", err)
	}
	if !errors.As(err, &mmErr) || mmErr.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected *MattermostError(502), got %T: %v", err, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected exactly 1 WS handshake request (no second HTTP probe), got %d", hits.Load())
	}
}
