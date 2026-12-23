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
		"nisHidden",
		"hideIcon:",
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

func TestNotifyIconLifecycleHidesTransientIconAndPreservesActionCenter(t *testing.T) {
	var adds, mods, hides, deletes, resets, cancels, clicks int
	addOK := true
	modOK := true
	hideOK := true
	lc := &notifyIconLifecycle{
		actions: notifyIconActions{
			addIcon:     func() bool { adds++; return addOK },
			modifyIcon:  func() bool { mods++; return modOK },
			hideIcon:    func() bool { hides++; return hideOK },
			deleteIcon:  func() { deletes++ },
			resetTimer:  func() { resets++ },
			cancelTimer: func() { cancels++ },
			onClick:     func() { clicks++ },
		},
	}

	// 1. Show balloon -> adds icon & arms timer; second rapid balloon modifies & resets timer.
	lc.Show()
	if !lc.iconAdded || adds != 1 || resets != 1 {
		t.Fatalf("after Show #1: added=%v adds=%d resets=%d", lc.iconAdded, adds, resets)
	}
	lc.Show()
	if !lc.iconAdded || adds != 1 || mods != 1 || resets != 2 {
		t.Fatalf("after Show #2: added=%v adds=%d mods=%d resets=%d", lc.iconAdded, adds, mods, resets)
	}

	// 2. Balloon timeout hides icon via NIS_HIDDEN (keeping Action Center toast intact; NO NIM_DELETE!).
	if !lc.HandleCallback(ninBalloonTimeout) {
		t.Fatal("expected ninBalloonTimeout to be handled")
	}
	if !lc.iconAdded || hides != 1 || deletes != 0 || cancels != 1 {
		t.Fatalf("after timeout: added=%v hides=%d deletes=%d cancels=%d", lc.iconAdded, hides, deletes, cancels)
	}

	// 3. Subsequent Show un-hides via modifyIcon (no duplicate NIM_ADD) and click fires callback + hides.
	lc.Show()
	if adds != 1 || mods != 2 {
		t.Fatalf("expected Show after hide to reuse icon via modifyIcon: adds=%d mods=%d", adds, mods)
	}
	if !lc.HandleCallback(ninBalloonUserClick) {
		t.Fatal("expected ninBalloonUserClick to be handled")
	}
	if clicks != 1 || hides != 2 || deletes != 0 {
		t.Fatalf("after click: clicks=%d hides=%d deletes=%d", clicks, hides, deletes)
	}

	// 4. Balloon hide & fallback timer both hide icon without purging Action Center.
	lc.Show()
	if !lc.HandleCallback(ninBalloonHide) || hides != 3 || deletes != 0 {
		t.Fatalf("after hide: hides=%d deletes=%d", hides, deletes)
	}
	lc.Show()
	lc.HandleCleanupTimer()
	if hides != 4 || deletes != 0 {
		t.Fatalf("after fallback timer: hides=%d deletes=%d", hides, deletes)
	}

	// 5. If hideIcon fails (e.g. Explorer dropped the icon), iconAdded resets to false so next Show re-adds.
	hideOK = false
	lc.Show()
	lc.HandleCleanupTimer()
	if lc.iconAdded {
		t.Fatal("expected iconAdded == false when hideIcon fails")
	}
	hideOK = true
	lc.Show()
	if !lc.iconAdded || adds != 2 {
		t.Fatalf("expected re-add after hideIcon failure: added=%v adds=%d", lc.iconAdded, adds)
	}

	// 6. If both modifyIcon and fallback addIcon fail (e.g. Explorer down), iconAdded resets to false.
	modOK = false
	addOK = false
	lc.Show()
	if lc.iconAdded {
		t.Fatal("expected iconAdded == false when both modifyIcon and fallback addIcon fail")
	}

	// 7. Re-add succeeds once Explorer recovers, and Cleanup() runs NIM_DELETE exactly once on shutdown.
	addOK = true
	modOK = true
	lc.Show()
	if !lc.iconAdded {
		t.Fatal("expected iconAdded == true after recovery")
	}
	lc.Cleanup()
	if lc.iconAdded || deletes != 1 {
		t.Fatalf("after shutdown Cleanup: added=%v deletes=%d", lc.iconAdded, deletes)
	}
	lc.Cleanup()
	if deletes != 1 {
		t.Fatalf("idempotent Cleanup called deleteIcon again: deletes=%d", deletes)
	}
}
