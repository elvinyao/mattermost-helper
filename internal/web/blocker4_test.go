package web

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func doRawReq(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestFileProxyRejectsOversizedFileWith413 reproduces Blocker #4:
// serveProxiedFile silently truncated files exceeding maxProxyFileBytes under HTTP 200 OK
// instead of failing fast with 413 Request Entity Too Large.
func TestFileProxyRejectsOversizedFileWith413(t *testing.T) {
	te := setupTestRouter(t, nil)
	const fileID = "fileoversize00000000000001"

	te.sync.proxyFileFn = func(_ context.Context, _ string, _ bool) (*FileStream, error) {
		return &FileStream{
			Body:        io.NopCloser(bytes.NewReader([]byte("prefix"))),
			ContentType: "application/octet-stream",
			Filename:    "huge.zip",
			Size:        defaultMaxProxyFileBytes + 1024,
		}, nil
	}

	rec := doReq(t, te.handler, http.MethodGet, "/api/files/"+fileID, nil)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized file (%d bytes), got %d (%s)", defaultMaxProxyFileBytes+1024, rec.Code, rec.Body.String())
	}
}

// TestFileProxyAndAPISetCORPSameOrigin reproduces Blocker #4:
// /api/files/* lacked Cross-Origin-Resource-Policy: same-origin, allowing arbitrary browser pages
// to embed/probe local proxied Mattermost attachments cross-origin.
func TestFileProxyAndAPISetCORPSameOrigin(t *testing.T) {
	te := setupTestRouter(t, nil)
	const fileID = "filecorp000000000000000001"

	te.sync.proxyFileFn = func(_ context.Context, _ string, _ bool) (*FileStream, error) {
		return &FileStream{
			Body:        io.NopCloser(bytes.NewReader([]byte("\x89PNG\r\n\x1a\n"))),
			ContentType: "image/png",
			Filename:    "shot.png",
			Size:        8,
		}, nil
	}

	for _, path := range []string{"/api/files/" + fileID, "/api/files/" + fileID + "/thumbnail", "/api/items"} {
		rec := doReq(t, te.handler, http.MethodGet, path, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, rec.Code)
		}
		if got := rec.Header().Get("Cross-Origin-Resource-Policy"); got != "same-origin" {
			t.Errorf("GET %s missing Cross-Origin-Resource-Policy: same-origin (got %q)", path, got)
		}
	}
}

// TestOpenWindowScopedToConfiguredMattermostOrigin reproduces Blocker #4:
// POST /api/open-window accepted any arbitrary http(s):// host into the privileged Mattermost
// SSO WebView2 window instead of restricting to the configured Mattermost server origin.
func TestOpenWindowScopedToConfiguredMattermostOrigin(t *testing.T) {
	te := setupTestRouter(t, func(cfg *RouterConfig) {
		cfg.Env.MMURL = "https://chat.example.com"
	})

	// Same origin (including case/default :443 normalization) is allowed.
	for _, okURL := range []string{
		"https://chat.example.com/acme/pl/abc123",
		"HTTPS://CHAT.EXAMPLE.COM:443/acme/pl/abc123",
	} {
		rec := doReq(t, te.handler, http.MethodPost, "/api/open-window", map[string]string{"url": okURL})
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 for same-origin Mattermost URL %q, got %d (%s)", okURL, rec.Code, rec.Body.String())
		}
	}

	// Off-origin URLs (different host, scheme downgrade, different port) must be rejected.
	for _, badURL := range []string{
		"https://evil.example.net/phish",
		"http://chat.example.com/acme/pl/downgrade",
		"https://chat.example.com:8443/acme/pl/wrongport",
	} {
		rec := doReq(t, te.handler, http.MethodPost, "/api/open-window", map[string]string{"url": badURL})
		if rec.Code != http.StatusBadRequest && rec.Code != http.StatusForbidden {
			t.Fatalf("expected 400/403 for off-origin URL %q, got %d (%s)", badURL, rec.Code, rec.Body.String())
		}
	}

	// Unconfigured server (not demo mode) must reject open-window cleanly.
	teUnconf := setupTestRouter(t, func(cfg *RouterConfig) {
		cfg.Env.MMURL = ""
		cfg.Env.DemoMode = false
	})
	rec := doReq(t, teUnconf.handler, http.MethodPost, "/api/open-window", map[string]string{"url": "https://evil.example.net/x"})
	if rec.Code != http.StatusBadRequest && rec.Code != http.StatusConflict && rec.Code != http.StatusForbidden {
		t.Fatalf("expected rejection when Mattermost URL is unconfigured, got %d", rec.Code)
	}

	// Demo mode must allow https://demo.mattermost.local EVEN WHEN .env / connection.json has a real MMURL.
	teDemoWithEnv := setupTestRouter(t, func(cfg *RouterConfig) {
		cfg.Env.MMURL = "https://real-company.example.com"
		cfg.Env.DemoMode = true
	})
	recDemo := doReq(t, teDemoWithEnv.handler, http.MethodPost, "/api/open-window", map[string]string{"url": "https://demo.mattermost.local/acme/pl/demo1"})
	if recDemo.Code != http.StatusOK {
		t.Fatalf("expected 200 in demo mode even with real MMURL in env, got %d (%s)", recDemo.Code, recDemo.Body.String())
	}
	recDemoOff := doReq(t, teDemoWithEnv.handler, http.MethodPost, "/api/open-window", map[string]string{"url": "https://real-company.example.com/acme/pl/other"})
	if recDemoOff.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-demo origin in demo mode, got %d (%s)", recDemoOff.Code, recDemoOff.Body.String())
	}
}

func TestFileProxyAbortsChunkedStreamExceedingLimit(t *testing.T) {
	te := setupTestRouter(t, func(cfg *RouterConfig) {
		cfg.MaxProxyFileBytes = 16
	})
	const fileID = "filechunked000000000000001"
	te.sync.proxyFileFn = func(_ context.Context, _ string, _ bool) (*FileStream, error) {
		return &FileStream{
			Body:        io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("A"), 32))),
			ContentType: "application/octet-stream",
			Filename:    "chunked.bin",
			Size:        -1, // unknown/chunked Content-Length
		}, nil
	}

	aborted := false
	func() {
		defer func() {
			if rec := recover(); rec == http.ErrAbortHandler {
				aborted = true
			} else if rec != nil {
				t.Fatalf("unexpected panic: %v", rec)
			}
		}()
		_ = doReq(t, te.handler, http.MethodGet, "/api/files/"+fileID, nil)
	}()
	if !aborted {
		t.Fatal("expected chunked stream exceeding MaxProxyFileBytes to abort via http.ErrAbortHandler instead of returning truncated 200 OK")
	}
}

func TestRouterRecoveryLogsSanitizedStackTrace(t *testing.T) {
	te := setupTestRouter(t, nil)
	te.sync.proxyFileFn = func(_ context.Context, _ string, _ bool) (*FileStream, error) {
		panic("boom Authorization: Bearer super-secret-pat-123456")
	}

	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(origOut)

	rec := doReq(t, te.handler, http.MethodGet, "/api/files/filepanic00000000000000001", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on recovered panic, got %d", rec.Code)
	}
	logged := logBuf.String()
	if strings.Contains(logged, "super-secret-pat-123456") {
		t.Fatalf("recovery middleware leaked secret in log: %s", logged)
	}
	if !strings.Contains(logged, "goroutine ") {
		t.Fatalf("recovery middleware missing stack trace in log: %s", logged)
	}
}

func TestToggleReactionReportsReactionsKnownFalseWhenNil(t *testing.T) {
	te := setupTestRouter(t, nil)
	te.sync.reactionFn = func(_ context.Context, _, postID, emoji string, add bool) (*ReactionResult, error) {
		return &ReactionResult{
			PostID:    postID,
			EmojiName: emoji,
			Added:     add,
			Reactions: nil, // unknown (e.g. demo context post or GetReactions error)
		}, nil
	}
	rec := doReq(t, te.handler, http.MethodPost, "/api/items/dm:ch-alice/reactions", map[string]any{
		"post_id": "demo-ctx-before-1",
		"emoji":   "+1",
		"action":  "remove",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"reactions_known":false`)) {
		t.Fatalf("expected reactions_known:false when res.Reactions==nil, got %s", rec.Body.String())
	}
}

type zeroReadThenDataReader struct {
	sentData  bool
	zeroReads int
	data      []byte
}

func (r *zeroReadThenDataReader) Read(p []byte) (int, error) {
	if !r.sentData {
		r.sentData = true
		n := copy(p, r.data)
		return n, nil
	}
	if r.zeroReads < 2 {
		r.zeroReads++
		return 0, nil
	}
	if len(p) > 0 {
		p[0] = 'X'
		return 1, nil
	}
	return 0, nil
}

func TestDNSRebindingHostAllowlistBrowserEmptyCTHeadlessOpenURLAndZeroReadProbe(t *testing.T) {
	te := setupTestRouter(t, nil)

	// 1. DNS rebinding Host header rejected on BOTH GET and PUT even with matching Origin & Sec-Fetch-Site!
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/items", ""},
		{http.MethodPut, "/api/connection", `{"mm_url":"https://evil.tld"}`},
	} {
		req, _ := http.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Host = "evil.example:8787"
		req.Header.Set("Origin", "http://evil.example:8787")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Content-Type", "application/json")
		rec := doRawReq(te.handler, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("DNS rebinding %s %s expected 403, got %d (%s)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"invalid_host"`) {
			t.Fatalf("expected invalid_host code, got %s", rec.Body.String())
		}
	}

	// 2. Browser request (with Origin or Sec-Fetch-Site) omitting Content-Type must be rejected with 415.
	reqNoCT, _ := http.NewRequest(http.MethodPost, "/api/sync", nil)
	reqNoCT.Host = "127.0.0.1:8787"
	reqNoCT.Header.Set("Origin", "http://127.0.0.1:8787")
	reqNoCT.Header.Set("Sec-Fetch-Site", "same-origin")
	recNoCT := doRawReq(te.handler, reqNoCT)
	if recNoCT.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("browser POST without Content-Type expected 415, got %d (%s)", recNoCT.Code, recNoCT.Body.String())
	}

	// 3. Headless mode (DesktopMode=false, OpenURL=nil) blocks POST /api/open-url with 403 desktop_only.
	teHeadless := setupTestRouter(t, func(cfg *RouterConfig) {
		cfg.DesktopMode = false
		cfg.OpenURL = nil
	})
	recHeadless := doReq(t, teHeadless.handler, http.MethodPost, "/api/open-url", map[string]string{"url": "https://chat.example.com/pl/1"})
	if recHeadless.Code != http.StatusForbidden || !strings.Contains(recHeadless.Body.String(), `"desktop_only"`) {
		t.Fatalf("headless POST /api/open-url expected 403 desktop_only, got %d (%s)", recHeadless.Code, recHeadless.Body.String())
	}

	// 4. Chunked proxy probe still aborts via http.ErrAbortHandler even if underlying Reader returns (0, nil) before overflow byte.
	teChunk := setupTestRouter(t, func(cfg *RouterConfig) {
		cfg.MaxProxyFileBytes = 8
	})
	teChunk.sync.proxyFileFn = func(_ context.Context, _ string, _ bool) (*FileStream, error) {
		return &FileStream{
			Body:        io.NopCloser(&zeroReadThenDataReader{data: []byte("12345678")}),
			ContentType: "application/octet-stream",
			Filename:    "chunked.bin",
			Size:        -1,
		}, nil
	}
	aborted := false
	func() {
		defer func() {
			if rec := recover(); rec == http.ErrAbortHandler {
				aborted = true
			} else if rec != nil {
				panic(rec)
			}
		}()
		_ = doReq(t, teChunk.handler, http.MethodGet, "/api/files/filezeroread00000000000001", nil)
	}()
	if !aborted {
		t.Fatal("expected chunked probe to handle (0, nil) reads and abort via http.ErrAbortHandler")
	}

	// 5. Raw secret in sync error response is sanitized before returning JSON.
	te.sync.backfillFn = func(_ context.Context, _ int) (any, error) {
		return nil, io.ErrUnexpectedEOF
	}
	te.sync.replyFn = func(_ context.Context, _, _ string) (*ReplyResult, error) {
		return nil, context.DeadlineExceeded
	}
	te.sync.backfillFn = func(_ context.Context, _ int) (any, error) {
		return nil, errors.New("upstream failed Authorization: Bearer raw-pat-leak-999")
	}
	recLeak := doReq(t, te.handler, http.MethodPost, "/api/sync/backfill", map[string]any{"hours": 1})
	if recLeak.Code != http.StatusBadGateway || strings.Contains(recLeak.Body.String(), "raw-pat-leak-999") {
		t.Fatalf("backfill error response leaked secret or wrong status %d: %s", recLeak.Code, recLeak.Body.String())
	}
}

func TestFrontendReplyRaceSSEReconnectAndMarkdownHardeningContracts(t *testing.T) {
	appBytes, err := fs.ReadFile(StaticFS, "static/app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	appSrc := string(appBytes)
	if !strings.Contains(appSrc, "const stillOpen = appState.openKey === unitKey;") {
		t.Errorf("app.js sendDirectReply must guard drawer DOM/state mutations with appState.openKey === unitKey")
	}
	if !strings.Contains(appSrc, "if (hasConnectedOnce)") {
		t.Errorf("app.js connectEvents must refresh on SSE reconnect (subsequent connected frame)")
	}
	if !strings.Contains(appSrc, `curState !== "auth_error"`) {
		t.Errorf("app.js SSE onerror must preserve auth_error status instead of overwriting with reconnecting")
	}

	mdBytes, err := fs.ReadFile(StaticFS, "static/markdown.js")
	if err != nil {
		t.Fatalf("read markdown.js: %v", err)
	}
	mdSrc := string(mdBytes)
	if !strings.Contains(mdSrc, "MAX_MARKDOWN_CHARS") || !strings.Contains(mdSrc, "MAX_INLINE_SCAN") {
		t.Errorf("markdown.js must bound input length and inline delimiter scan distance")
	}
	if !strings.Contains(mdSrc, "findClosingBackticks") {
		t.Errorf("markdown.js must match exact-length closing backtick runs")
	}
	if !strings.Contains(mdSrc, ".replace(/\\\\([\\\\`*_~[\\]()#+-])/g, \"$1\")") {
		t.Errorf("markdown.js extractLabelHost must unescape backslash-escaped domain labels before lookalike host check")
	}
}
