package web

import (
	"bytes"
	"context"
	"io"
	"net/http"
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
			Size:        maxProxyFileBytes + 1024,
		}, nil
	}

	rec := doReq(t, te.handler, http.MethodGet, "/api/files/"+fileID, nil)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized file (%d bytes), got %d (%s)", maxProxyFileBytes+1024, rec.Code, rec.Body.String())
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
}
