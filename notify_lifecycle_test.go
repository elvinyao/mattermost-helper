package main

import (
	"os"
	"strings"
	"testing"
)

// TestNotifyWindowsCleansUpTransientTrayIcon verifies Blocker #2's fix:
// notify_windows.go uses notifyIconLifecycle with NIM_DELETE on NIN_BALLOONHIDE,
// NIN_BALLOONTIMEOUT, NIN_BALLOONUSERCLICK, and a fallback WM_TIMER so no duplicate tray icon lingers.
func TestNotifyWindowsCleansUpTransientTrayIcon(t *testing.T) {
	raw, err := os.ReadFile("notify_windows.go")
	if err != nil {
		t.Fatalf("read notify_windows.go: %v", err)
	}
	src := string(raw)

	for _, want := range []string{
		"wmTimer",
		"SetTimer",
		"KillTimer",
		"n.lifecycle.HandleCallback",
		"n.lifecycle.HandleCleanupTimer",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("notify_windows.go missing transient icon cleanup primitive %q", want)
		}
	}

	lcRaw, err := os.ReadFile("notify_lifecycle.go")
	if err != nil {
		t.Fatalf("read notify_lifecycle.go: %v", err)
	}
	lcSrc := string(lcRaw)
	for _, want := range []string{"ninBalloonHide", "ninBalloonTimeout", "ninBalloonUserClick"} {
		if !strings.Contains(lcSrc, want) {
			t.Errorf("notify_lifecycle.go missing callback constant %q", want)
		}
	}
}

func TestNotifyIconLifecycleRemovesTransientIcon(t *testing.T) {
	var adds, mods, deletes, resets, cancels, clicks int
	lc := &notifyIconLifecycle{
		actions: notifyIconActions{
			addIcon:     func() bool { adds++; return true },
			modifyIcon:  func() bool { mods++; return true },
			deleteIcon:  func() { deletes++ },
			resetTimer:  func() { resets++ },
			cancelTimer: func() { cancels++ },
			onClick:     func() { clicks++ },
		},
	}

	// 1. Show balloon -> adds icon & arms cleanup timer; second rapid balloon modifies & resets timer.
	lc.Show()
	if !lc.iconAdded || adds != 1 || resets != 1 {
		t.Fatalf("after Show #1: added=%v adds=%d resets=%d", lc.iconAdded, adds, resets)
	}
	lc.Show()
	if !lc.iconAdded || adds != 1 || mods != 1 || resets != 2 {
		t.Fatalf("after Show #2: added=%v adds=%d mods=%d resets=%d", lc.iconAdded, adds, mods, resets)
	}

	// 2. Balloon timeout removes icon immediately and cancels timer.
	if !lc.HandleCallback(ninBalloonTimeout) {
		t.Fatal("expected ninBalloonTimeout to be handled")
	}
	if lc.iconAdded || deletes != 1 || cancels != 1 {
		t.Fatalf("after timeout: added=%v deletes=%d cancels=%d", lc.iconAdded, deletes, cancels)
	}

	// 3. Click fires callback AND removes icon immediately.
	lc.Show()
	if !lc.HandleCallback(ninBalloonUserClick) {
		t.Fatal("expected ninBalloonUserClick to be handled")
	}
	if clicks != 1 || lc.iconAdded || deletes != 2 {
		t.Fatalf("after click: clicks=%d added=%v deletes=%d", clicks, lc.iconAdded, deletes)
	}

	// 4. Balloon hide removes icon immediately.
	lc.Show()
	if !lc.HandleCallback(ninBalloonHide) {
		t.Fatal("expected ninBalloonHide to be handled")
	}
	if lc.iconAdded || deletes != 3 {
		t.Fatalf("after hide: added=%v deletes=%d", lc.iconAdded, deletes)
	}

	// 5. Fallback cleanup timer removes icon even if Explorer never sent a NIN_BALLOON* callback.
	lc.Show()
	lc.HandleCleanupTimer()
	if lc.iconAdded || deletes != 4 {
		t.Fatalf("after fallback timer: added=%v deletes=%d", lc.iconAdded, deletes)
	}

	// 6. Repeated Cleanup is idempotent (no duplicate NIM_DELETE).
	lc.Cleanup()
	if deletes != 4 {
		t.Fatalf("idempotent Cleanup called deleteIcon again: deletes=%d", deletes)
	}
}
