package main

import (
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestPopupWindowsNoEdgeOsExitOrRawVtableCast verifies Blocker #1's COM/crash fix:
// popup_windows.go uses typed pkg/webview2 bindings directly (zero pkg/edge os.Exit(1) traps,
// zero hardcoded raw COM vtable casts, and releases webview, controller, and environment).
func TestPopupWindowsNoEdgeOsExitOrRawVtableCast(t *testing.T) {
	raw, err := os.ReadFile("popup_windows.go")
	if err != nil {
		t.Fatalf("read popup_windows.go: %v", err)
	}
	src := string(raw)

	if strings.Contains(src, "github.com/wailsapp/go-webview2/pkg/edge") {
		t.Errorf("popup_windows.go must not import go-webview2/pkg/edge (its errorCallback calls os.Exit(1)); use pkg/webview2 directly")
	}
	if strings.Contains(src, "controllerVtblCloseIndex") || strings.Contains(src, "comControllerRaw") {
		t.Errorf("popup_windows.go must not use hardcoded raw COM vtable casts; use typed webview2.ICoreWebView2Controller.Close()")
	}
	if !strings.Contains(src, "github.com/wailsapp/go-webview2/pkg/webview2") {
		t.Errorf("popup_windows.go must use typed github.com/wailsapp/go-webview2/pkg/webview2 bindings")
	}
	for _, want := range []string{"h.controller.Close()", "h.webview.Vtbl.CallRelease", "h.controller.Vtbl.CallRelease", "h.env.Vtbl.CallRelease"} {
		if !strings.Contains(src, want) {
			t.Errorf("popup_windows.go missing typed COM cleanup %q", want)
		}
	}
}

// TestPopupForceCloseTimeoutDoesNotClearLiveSessionOrSpawnConcurrent verifies that when
// ForceClose times out while the old WebView2 thread still holds resources, it returns
// errPopupCloseTimeout, keeps IsOpen() accurate, and prevents a second concurrent session.
func TestPopupForceCloseTimeoutDoesNotClearLiveSessionOrSpawnConcurrent(t *testing.T) {
	var (
		activeThreads atomic.Int32
		maxConcurrent atomic.Int32
		totalStarts   atomic.Int32
		nextHandle    atomic.Uintptr
	)
	releaseHungTeardown := make(chan struct{})
	closePosted := make(chan uintptr, 4)

	var mgr *popupSessionManager
	mgr = newPopupSessionManager(popupSessionCallbacks{
		closeTimeout: 40 * time.Millisecond,
		startThread: func(sess *popupSession) {
			cur := activeThreads.Add(1)
			for {
				prev := maxConcurrent.Load()
				if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
					break
				}
			}
			n := totalStarts.Add(1)
			defer activeThreads.Add(-1)

			notified := false
			defer func() {
				mgr.finishSession(sess, notified)
			}()

			h := nextHandle.Add(1)
			if !mgr.publishHandle(sess, h) {
				sess.initErr = errPopupClosed
				close(sess.readyCh)
				return
			}
			notified = true
			mgr.notifyOpen()
			close(sess.readyCh)

			// Wait for close signal.
			<-closePosted
			if n == 1 {
				// Simulate a hung WebView2 teardown exceeding ForceClose timeout.
				<-releaseHungTeardown
			}
		},
		postClose: func(handle uintptr) {
			closePosted <- handle
		},
	})

	if err := mgr.Open("https://mm.example.com/acme/pl/post1"); err != nil {
		t.Fatalf("first Open failed: %v", err)
	}
	if !mgr.IsOpen() {
		t.Fatal("expected IsOpen() == true after first Open")
	}

	// ForceClose times out while thread #1 is still blocked on teardown.
	err := mgr.ForceClose()
	if !errors.Is(err, errPopupCloseTimeout) {
		t.Fatalf("expected errPopupCloseTimeout, got %v", err)
	}
	if !mgr.IsOpen() {
		t.Fatal("IsOpen() must remain true while hung session thread is still alive")
	}

	// Attempting to Open while thread #1 is still shutting down must fail rather than spawn a 2nd thread.
	if openErr := mgr.Open("https://mm.example.com/acme/pl/post2"); openErr == nil {
		t.Fatal("expected Open while previous session is still closing to fail, got nil")
	}
	if got := maxConcurrent.Load(); got != 1 {
		t.Fatalf("concurrent popup sessions detected: maxConcurrent=%d (want 1)", got)
	}

	// Once the hung teardown completes, IsOpen becomes false and a new Open succeeds cleanly.
	close(releaseHungTeardown)
	deadline := time.Now().Add(time.Second)
	for mgr.IsOpen() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if mgr.IsOpen() {
		t.Fatal("expected IsOpen() == false after hung teardown completed")
	}

	if err := mgr.Open("https://mm.example.com/acme/pl/post3"); err != nil {
		t.Fatalf("reopen after teardown failed: %v", err)
	}
	if got := maxConcurrent.Load(); got != 1 {
		t.Fatalf("concurrent popup sessions after reopen: maxConcurrent=%d (want 1)", got)
	}
	if err := mgr.ForceClose(); err != nil {
		t.Fatalf("clean ForceClose failed: %v", err)
	}
	if mgr.IsOpen() {
		t.Fatal("expected IsOpen() == false after clean ForceClose")
	}
}

func TestPopupSessionReuseAndPermanentClose(t *testing.T) {
	var (
		mu         sync.Mutex
		openedURLs []string
		states     []bool
		mgr        *popupSessionManager
	)
	openCh := make(chan uintptr, 4)
	closeCh := make(chan uintptr, 4)
	navigatedCh := make(chan string, 4)

	mgr = newPopupSessionManager(popupSessionCallbacks{
		closeTimeout: time.Second,
		startThread: func(sess *popupSession) {
			notified := false
			defer func() { mgr.finishSession(sess, notified) }()

			if !mgr.publishHandle(sess, 42) {
				sess.initErr = errPopupClosed
				close(sess.readyCh)
				return
			}
			notified = true
			mgr.notifyOpen()
			close(sess.readyCh)

			for {
				select {
				case <-openCh:
					if u, ok := mgr.takePendingURL(); ok {
						mu.Lock()
						openedURLs = append(openedURLs, u)
						mu.Unlock()
						navigatedCh <- u
					}
				case <-closeCh:
					return
				}
			}
		},
		postOpen:  func(h uintptr) { openCh <- h },
		postClose: func(h uintptr) { closeCh <- h },
		onStateChange: func(open bool) {
			mu.Lock()
			states = append(states, open)
			mu.Unlock()
		},
	})

	if err := mgr.Open("https://mm.example.com/acme/pl/1"); err != nil {
		t.Fatalf("Open #1 failed: %v", err)
	}
	select {
	case got := <-navigatedCh:
		if got != "https://mm.example.com/acme/pl/1" {
			t.Fatalf("navigated #1 = %q, want post 1", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first navigation")
	}
	if err := mgr.Open("https://mm.example.com/acme/pl/2"); err != nil {
		t.Fatalf("Open #2 failed: %v", err)
	}
	select {
	case got := <-navigatedCh:
		if got != "https://mm.example.com/acme/pl/2" {
			t.Fatalf("navigated #2 = %q, want post 2", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for second navigation")
	}
	mgr.Close()
	if err := mgr.Open("https://mm.example.com/acme/pl/3"); !errors.Is(err, errPopupClosed) {
		t.Fatalf("Open after Close = %v, want errPopupClosed", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(states) != 2 || !states[0] || states[1] {
		t.Fatalf("unexpected state transitions: %v", states)
	}
	if len(openedURLs) < 1 {
		t.Fatalf("expected at least one navigated URL, got %v", openedURLs)
	}
}
