package applog

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestInitValidationAndLazyCreation(t *testing.T) {
	if _, err := Init("   "); err == nil {
		t.Fatalf("expected error for empty dataDir")
	}

	dir := filepath.Join(t.TempDir(), "data")
	lg, err := Init(dir)
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer lg.Close()

	var stderr lockedBuffer
	lg.stderr = &stderr

	wantPath := filepath.Join(dir, "error.log")
	if lg.Path() != wantPath {
		t.Fatalf("Path() = %q, want %q", lg.Path(), wantPath)
	}

	// File must NOT exist before any warning/error/fatal/panic line is written.
	if _, err := os.Stat(lg.Path()); !os.IsNotExist(err) {
		t.Fatalf("error.log must not exist on Init, got err=%v", err)
	}

	// Informational lines via stdlib log go to stderr only and do NOT create error.log.
	stdLog := log.New(lg.StdLogWriter(), "", 0)
	stdLog.Printf("Mattermost Helper listening on http://127.0.0.1:8787/")
	stdLog.Printf("sync: connected cleanly")

	if _, err := os.Stat(lg.Path()); !os.IsNotExist(err) {
		t.Fatalf("healthy informational logs must not create error.log, stat err=%v", err)
	}
	if !strings.Contains(stderr.String(), "listening on http://127.0.0.1:8787/") {
		t.Fatalf("expected info line on stderr, got: %s", stderr.String())
	}

	// First warning/error line lazily creates error.log with 0600 permissions.
	stdLog.Printf("[WARN] sync: skipping channel ch-1: permission denied")
	info, err := os.Stat(lg.Path())
	if err != nil {
		t.Fatalf("expected error.log created on first warning: %v", err)
	}
	if runtime.GOOS != "windows" {
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("error.log perm = %o, want 0600", perm)
		}
	}

	raw, err := os.ReadFile(lg.Path())
	if err != nil {
		t.Fatalf("read error.log: %v", err)
	}
	content := string(raw)
	if !strings.Contains(content, "skipping channel ch-1") {
		t.Fatalf("expected warning line in error.log, got: %s", content)
	}
	if strings.Contains(content, "listening on http://127.0.0.1:8787/") {
		t.Fatalf("info line should not be written to error.log: %s", content)
	}
}

func TestStdLogKeywordsLevelsPanicAndSecretRedaction(t *testing.T) {
	dir := t.TempDir()
	lg, err := Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	var stderr lockedBuffer
	lg.stderr = &stderr

	stdLog := log.New(lg.StdLogWriter(), "", 0)

	// Info line with secret is still redacted on stderr and not written to error.log.
	stdLog.Printf("info: Bearer pat-info-secret-111 ok")
	// All persisted keyword variations (case-insensitive) + direct methods.
	stdLog.Printf("WARNING: token=tok-warn-222 from https://alice:pass-warn-333@mm.local/api")
	stdLog.Printf("Error loading resource: {\"mm_token\":\"json-tok-444\",\"password\":\"json-pw-555\"}")
	stdLog.Printf("FATAL startup crash: secret=sec-fatal-666")
	stdLog.Printf("request FAILED with Bearer pat-fail-777")
	lg.Warn("warn direct password=pw-direct-888")
	lg.Error("error direct Bearer pat-direct-999")
	lg.LogPanic("panic with token=tok-panic-000", []byte("goroutine 1 [running]:\nmain.go:42 Bearer pat-stack-111\n"))

	// Multi-line error write beginning with [ERROR] (e.g. recovered panic stack trace) preserves full stack.
	stdLog.Printf("[ERROR] web: panic recovered on GET /api/x: Token pat-tok-hdr-555\ngoroutine 42 [running]:\nmattermost-helper/internal/web.serve()\n\t/workspace/internal/web/router.go:701 +0x42")

	// Multi-line write through StdLogWriter starting with an info line only persists matching lines.
	n, err := lg.StdLogWriter().Write([]byte("plain info line\n[ERROR] multi-line boom Bearer pat-multi-222\nanother info line\n"))
	if err != nil {
		t.Fatalf("StdLogWriter.Write failed: %v", err)
	}
	if n != len("plain info line\n[ERROR] multi-line boom Bearer pat-multi-222\nanother info line\n") {
		t.Fatalf("StdLogWriter.Write returned short count %d", n)
	}

	if err := lg.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Idempotent second Close.
	if err := lg.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	diskBytes, err := os.ReadFile(lg.Path())
	if err != nil {
		t.Fatalf("read error.log: %v", err)
	}
	disk := string(diskBytes)
	errOut := stderr.String()

	// Ensure every raw secret is absent from BOTH disk and stderr.
	secrets := []string{
		"pat-info-secret-111",
		"tok-warn-222",
		"pass-warn-333",
		"json-tok-444",
		"json-pw-555",
		"sec-fatal-666",
		"pat-fail-777",
		"pw-direct-888",
		"pat-direct-999",
		"tok-panic-000",
		"pat-stack-111",
		"pat-multi-222",
		"pat-tok-hdr-555",
	}
	for _, s := range secrets {
		if strings.Contains(disk, s) {
			t.Fatalf("secret %q leaked to error.log:\n%s", s, disk)
		}
		if strings.Contains(errOut, s) {
			t.Fatalf("secret %q leaked to stderr:\n%s", s, errOut)
		}
	}

	// Verify expected persisted entries exist on disk.
	mustContain := []string{
		"WARNING: token=[REDACTED] from https://[REDACTED]@mm.local/api",
		`"mm_token":"[REDACTED]","password":"[REDACTED]"`,
		"FATAL startup crash: secret=[REDACTED]",
		"request FAILED with Bearer [REDACTED]",
		"[WARN] warn direct password=[REDACTED]",
		"[ERROR] error direct Bearer [REDACTED]",
		"[PANIC] panic with token=[REDACTED]",
		"main.go:42 Bearer [REDACTED]",
		"[ERROR] multi-line boom Bearer [REDACTED]",
		"[ERROR] web: panic recovered on GET /api/x: Token [REDACTED]",
		"goroutine 42 [running]:",
		"/workspace/internal/web/router.go:701 +0x42",
	}
	for _, want := range mustContain {
		if !strings.Contains(disk, want) {
			t.Errorf("error.log missing %q:\n%s", want, disk)
		}
	}
	for _, notOnDisk := range []string{"plain info line", "another info line", "info: Bearer"} {
		if strings.Contains(disk, notOnDisk) {
			t.Errorf("info line %q should not appear in error.log:\n%s", notOnDisk, disk)
		}
	}

	// Non-secret email query param must NOT be mangled.
	if got := Sanitize("https://chat.example.com/api?email=alice@example.com"); got != "https://chat.example.com/api?email=alice@example.com" {
		t.Fatalf("Sanitize corrupted email URL: %q", got)
	}
}

func TestRotationAtMaxBytesAndConcurrency(t *testing.T) {
	dir := t.TempDir()
	lg, err := Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	var stderr lockedBuffer
	lg.stderr = &stderr
	lg.maxBytes = 256 // tiny limit for deterministic rotation testing

	// Write several error lines to force rotation to error.log.1.
	for i := 0; i < 8; i++ {
		lg.Error("entry-%02d %s", i, strings.Repeat("x", 60))
	}

	backupPath := lg.Path() + ".1"
	backupInfo, err := os.Stat(backupPath)
	if err != nil {
		t.Fatalf("expected rotated backup %s: %v", backupPath, err)
	}
	if backupInfo.Size() == 0 {
		t.Fatalf("expected non-empty rotated backup")
	}
	activeInfo, err := os.Stat(lg.Path())
	if err != nil {
		t.Fatalf("expected active error.log: %v", err)
	}
	if activeInfo.Size() == 0 || activeInfo.Size() > lg.maxBytes {
		t.Fatalf("unexpected active error.log size %d (max %d)", activeInfo.Size(), lg.maxBytes)
	}

	// Concurrent writes across goroutines must be race-free.
	var wg sync.WaitGroup
	w := lg.StdLogWriter()
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				lg.Error("goroutine=%d iter=%d token=tok-%d-%d", id, j, id, j)
				lg.Warn("goroutine=%d warn=%d", id, j)
				_, _ = fmt.Fprintf(w, "info %d-%d\nerror %d-%d Bearer pat-%d-%d\n", id, j, id, j, id, j)
			}
		}(g)
	}
	wg.Wait()
	if err := lg.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Writes after Close still go to stderr safely without reopening error.log.
	lg.Error("after-close Bearer secret-after-close")
	if strings.Contains(stderr.String(), "secret-after-close") {
		t.Fatalf("secret leaked after close")
	}
	if !strings.Contains(stderr.String(), "after-close Bearer [REDACTED]") {
		t.Fatalf("expected sanitized post-close stderr output")
	}
}
