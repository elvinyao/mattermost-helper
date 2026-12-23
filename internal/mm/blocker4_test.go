package mm

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestDownloadFileDoesNotTimeoutDuringSlowBodyStream reproduces Blocker #4:
// DownloadFile reused c.httpClient (with a total request+body Timeout), which killed large
// file downloads mid-stream after c.timeout even though response headers arrived promptly.
func TestDownloadFileDoesNotTimeoutDuringSlowBodyStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", `attachment; filename="slow.bin"`)
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("PART1-"))
		if flusher != nil {
			flusher.Flush()
		}
		// Drip body longer than client's 120ms request timeout.
		time.Sleep(240 * time.Millisecond)
		_, _ = w.Write([]byte("PART2-COMPLETE"))
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	client, err := NewClient(srv.URL, "pat-test-token", false, WithTimeout(120*time.Millisecond))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	body, _, filename, _, err := client.DownloadFile(ctx, "file0000000000000000000001", false)
	if err != nil {
		t.Fatalf("DownloadFile headers failed: %v", err)
	}
	defer body.Close()

	data, readErr := io.ReadAll(body)
	if readErr != nil {
		t.Fatalf("DownloadFile body aborted mid-stream (c.httpClient.Timeout killed stream): %v", readErr)
	}
	if string(data) != "PART1-PART2-COMPLETE" || filename != "slow.bin" {
		t.Fatalf("unexpected body=%q filename=%q", string(data), filename)
	}
}
