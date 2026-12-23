package web

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"strings"
	"testing"
)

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
