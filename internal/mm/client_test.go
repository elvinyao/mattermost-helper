package mm

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/mattermost/mattermost/server/public/model"
)

func TestClientBearerHeaderAndAuthErrors(t *testing.T) {
	var seenAuth string
	var seenCookie string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v4/users/me":
			seenAuth = r.Header.Get("Authorization")
			seenCookie = r.Header.Get("Cookie")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u1", "username": "elvin"})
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
	if me.Id != "u1" || me.Username != "elvin" {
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

	_, err = client.GetChannel(context.Background(), "ch-secret")
	authErr = nil
	if !errors.As(err, &authErr) || authErr.StatusCode != 403 {
		t.Fatalf("expected *AuthError(403), got %T: %v", err, err)
	}
}

func TestClientRateLimit429BackoffAndExhaustion(t *testing.T) {
	var calls atomic.Int32
	var sleeps []time.Duration

	fakeSleep := func(_ context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		n := calls.Add(1)
		if n <= 2 {
			w.Header().Set("X-Ratelimit-Remaining", "0")
			w.Header().Set("X-Ratelimit-Reset", "2")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "Rate limit exceeded", "status_code": 429})
			return
		}
		w.Header().Set("X-Ratelimit-Remaining", "50")
		w.Header().Set("X-Ratelimit-Reset", "1")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "u1"})
	}))
	defer srv.Close()

	client, err := NewClient(
		srv.URL,
		"tok",
		true,
		WithHTTPClient(srv.Client()),
		WithMaxRetries(3),
		WithSleepFunc(fakeSleep),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	me, err := client.GetMe(context.Background())
	if err != nil {
		t.Fatalf("GetMe after 429 retries: %v", err)
	}
	if me.Id != "u1" {
		t.Fatalf("expected u1, got %q", me.Id)
	}
	if calls.Load() != 3 {
		t.Fatalf("expected 3 calls, got %d", calls.Load())
	}
	// Exactly one sleep per 429 retry (no duplicate sleep from rate-limit window reset).
	if len(sleeps) != 2 {
		t.Fatalf("expected exactly 2 sleeps (no double-sleep), got %d: %v", len(sleeps), sleeps)
	}
	for _, s := range sleeps {
		if s > 30*time.Second {
			t.Fatalf("sleep exceeded cap: %v", s)
		}
	}

	// Exhausting retries returns *RateLimitError and caps backoff at maxBackoff.
	srv429 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(map[string]any{"message": "Too many", "status_code": 429})
	}))
	defer srv429.Close()

	sleeps = nil
	clientFail, err := NewClient(
		srv429.URL,
		"tok",
		true,
		WithHTTPClient(srv429.Client()),
		WithMaxRetries(2),
		WithMaxBackoff(5*time.Second),
		WithSleepFunc(fakeSleep),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	_, err = clientFail.GetMe(context.Background())
	var rlErr *RateLimitError
	if !errors.As(err, &rlErr) {
		t.Fatalf("expected *RateLimitError, got %T: %v", err, err)
	}
	if len(sleeps) != 2 {
		t.Fatalf("expected 2 backoff sleeps, got %d: %v", len(sleeps), sleeps)
	}
	for _, s := range sleeps {
		if s > 5*time.Second {
			t.Fatalf("expected sleep <= 5s, got %v", s)
		}
	}
}

func TestClientPostsSinceCapPaginatesWithAfter(t *testing.T) {
	var seenURLs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		seenURLs = append(seenURLs, r.URL.RequestURI())
		q := r.URL.Query()
		if q.Get("since") != "" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"order": []string{"p2", "p1"},
				"posts": map[string]any{
					"p1": map[string]any{"id": "p1", "create_at": 1000, "message": "first"},
					"p2": map[string]any{"id": "p2", "create_at": 2000, "message": "second"},
				},
			})
			return
		}
		if q.Get("after") == "p2" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"order": []string{"p3"},
				"posts": map[string]any{
					"p3": map[string]any{"id": "p3", "create_at": 3000, "message": "third"},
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

	pl, err := client.GetChannelPostsSince(context.Background(), "ch-1", 500)
	if err != nil {
		t.Fatalf("GetChannelPostsSince: %v", err)
	}
	if len(pl.Posts) != 3 {
		t.Fatalf("expected 3 merged posts, got %d: %+v", len(pl.Posts), pl.Posts)
	}
	for _, id := range []string{"p1", "p2", "p3"} {
		if pl.Posts[id] == nil {
			t.Fatalf("missing post %s", id)
		}
	}
	var sawSince, sawAfter bool
	for _, u := range seenURLs {
		if strings.Contains(u, "since=500") {
			sawSince = true
		}
		if strings.Contains(u, "after=p2") && strings.Contains(u, "per_page=200") {
			sawAfter = true
		}
	}
	if !sawSince || !sawAfter {
		t.Fatalf("expected since=500 and after=p2&per_page=200 requests, saw: %v", seenURLs)
	}
}

func TestClientUserThreadsCRTSafeAndNullReactions(t *testing.T) {
	var threadStatus int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/threads"):
			w.WriteHeader(threadStatus)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "CRT disabled", "status_code": threadStatus})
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
		threadStatus = status
		threads, err := client.GetUserThreads(context.Background(), "t1", 0)
		if err != nil {
			t.Fatalf("status %d should return nil, nil; got err: %v", status, err)
		}
		if len(threads) != 0 {
			t.Fatalf("expected empty threads on status %d, got %d", status, len(threads))
		}
	}

	reactions, err := client.GetPostReactions(context.Background(), "p1")
	if err != nil {
		t.Fatalf("GetPostReactions(null): %v", err)
	}
	if len(reactions) != 0 {
		t.Fatalf("expected 0 reactions, got %d", len(reactions))
	}
}

func TestClientCreatePostAndRetries(t *testing.T) {
	var calls atomic.Int32
	var gotAuth string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost || r.URL.Path != "/api/v4/posts" {
			http.NotFound(w, r)
			return
		}
		n := calls.Add(1)
		if n == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "rate limited", "status_code": 429})
			return
		}
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":         "p-created-1",
			"user_id":    "u-me",
			"channel_id": gotBody["channel_id"],
			"root_id":    gotBody["root_id"],
			"message":    gotBody["message"],
			"create_at":  1_700_000_009_000,
		})
	}))
	defer srv.Close()

	client, err := NewClient(
		srv.URL,
		"pat-create",
		true,
		WithHTTPClient(srv.Client()),
		WithSleepFunc(func(context.Context, time.Duration) error { return nil }),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	if _, err := client.CreatePost(context.Background(), nil); err == nil {
		t.Fatalf("expected error on nil post")
	}

	created, err := client.CreatePost(context.Background(), &model.Post{
		ChannelId: "ch-1",
		RootId:    "p-root",
		Message:   "我看下，下午给你回复",
	})
	if err != nil {
		t.Fatalf("CreatePost failed: %v", err)
	}
	if created.Id != "p-created-1" || created.ChannelId != "ch-1" || created.RootId != "p-root" || created.Message != "我看下，下午给你回复" {
		t.Fatalf("unexpected created post: %+v", created)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 attempts (429 retry + 201), got %d", calls.Load())
	}
	if !strings.EqualFold(gotAuth, "Bearer pat-create") {
		t.Fatalf("unexpected auth header: %q", gotAuth)
	}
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
	var gotQuery string
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v4/websocket" {
			http.NotFound(w, r)
			return
		}
		gotQuery = r.URL.RawQuery
		gotAuth = r.Header.Get("Authorization")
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

	if !strings.Contains(gotQuery, "connection_id=conn-prev") || !strings.Contains(gotQuery, "sequence_number=7") {
		t.Fatalf("expected reliable WS query params, got %q", gotQuery)
	}
	if gotAuth != "Bearer pat-ws" {
		t.Fatalf("expected Bearer auth header on reliable WS upgrade, got %q", gotAuth)
	}
}

func TestDialWebSocketHandshake401ReturnsAuthError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	client, err := NewClient(srv.URL, "bad-tok", true, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	_, err = client.DialWebSocket(context.Background(), "conn-1", 1)
	var authErr *AuthError
	if !errors.As(err, &authErr) || authErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected *AuthError(401) on 401 WS handshake, got %T: %v", err, err)
	}
}

func TestClientProactiveRateLimitWindowAndAdditionalEndpoints(t *testing.T) {
	var sleeps []time.Duration
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		callCount++
		switch {
		case r.URL.Path == "/api/v4/users/u2":
			w.Header().Set("X-Ratelimit-Remaining", "0")
			w.Header().Set("X-Ratelimit-Reset", "3")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u2", "username": "bob"})
		case r.URL.Path == "/api/v4/posts/p1":
			w.Header().Set("X-Ratelimit-Remaining", "10")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "p1", "message": "hello", "create_at": 100})
		case r.URL.Path == "/api/v4/posts/p1/thread":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"order": []string{"p2", "p1"},
				"posts": map[string]any{
					"p2": map[string]any{"id": "p2", "create_at": 200, "message": "reply"},
					"p1": map[string]any{"id": "p1", "create_at": 100, "message": "root"},
				},
			})
		case r.URL.Path == "/api/v4/teams/t1/posts/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"order": []string{"p1"},
				"posts": map[string]any{"p1": map[string]any{"id": "p1", "create_at": 100}},
			})
		case r.URL.Path == "/api/v4/users/me/teams/t1/channels":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": "c1", "name": "town-square"}})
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

	u, err := client.GetUser(context.Background(), "u2")
	if err != nil || u.Username != "bob" {
		t.Fatalf("GetUser: %+v err=%v", u, err)
	}
	// Next call must sleep proactively because X-Ratelimit-Remaining was 0!
	p, err := client.GetPost(context.Background(), "p1")
	if err != nil || p.Id != "p1" {
		t.Fatalf("GetPost: %+v err=%v", p, err)
	}
	if len(sleeps) != 1 || sleeps[0] <= 0 || sleeps[0] > 3*time.Second {
		t.Fatalf("expected 1 proactive rate-limit sleep <=3s, got %v", sleeps)
	}

	thread, err := client.GetPostThread(context.Background(), "p1")
	if err != nil {
		t.Fatalf("GetPostThread: %v", err)
	}
	sorted := ExtractSortedPosts(thread)
	if len(sorted) != 2 || sorted[0].Id != "p1" || sorted[1].Id != "p2" {
		t.Fatalf("expected oldest-first sorted posts [p1, p2], got %+v", sorted)
	}

	found, err := client.SearchPosts(context.Background(), "t1", "from:bob")
	if err != nil || len(found.Posts) != 1 {
		t.Fatalf("SearchPosts: %+v err=%v", found, err)
	}

	chs, err := client.GetTeamChannels(context.Background(), "t1")
	if err != nil || len(chs) != 1 || chs[0].Id != "c1" {
		t.Fatalf("GetTeamChannels: %+v err=%v", chs, err)
	}
}
