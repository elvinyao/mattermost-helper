//go:build desktop && windows

package main

import (
	"runtime"
	"sync"

	"fyne.io/systray"

	"mattermost-helper/internal/trayicon"
)

type trayIconState int

const (
	trayIconClean trayIconState = iota
	trayIconUnread
	trayIconVIP
)

func computeTrayIconState(replyCount int, hasVIP bool, quiet bool) trayIconState {
	if replyCount <= 0 || quiet {
		return trayIconClean
	}
	if hasVIP {
		return trayIconVIP
	}
	return trayIconUnread
}

type windowsTray struct {
	cb trayCallbacks

	mu            sync.Mutex
	started       bool
	ready         bool
	stopped       bool
	doneCh        chan struct{}
	doneOnce      sync.Once
	lang          string
	replyCount    int
	vipCount      int
	quiet         bool
	applied       bool
	lastIconState trayIconState
	lastLabels    trayicon.TrayLabels
	lastQuiet     bool

	mStatus *systray.MenuItem
	mOpen   *systray.MenuItem
	mSync   *systray.MenuItem
	mQuiet  *systray.MenuItem
	mQuit   *systray.MenuItem
}

func newTrayController(cb trayCallbacks) trayController {
	return &windowsTray{
		cb:     cb,
		doneCh: make(chan struct{}),
	}
}

func (t *windowsTray) Enabled() bool {
	return true
}

func (t *windowsTray) IsQuiet() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.quiet
}

func (t *windowsTray) Start() {
	t.mu.Lock()
	if t.started || t.stopped {
		t.mu.Unlock()
		return
	}
	t.started = true
	t.mu.Unlock()

	// Run Win32 systray on its own OS-locked thread so its hidden HWND and GetMessageW
	// pump stay independent from Wails' main WebView2 UI thread.
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		systray.Run(t.onReady, t.onExit)
	}()
}

func (t *windowsTray) Update(lang string, replyCount, vipCount int) {
	if replyCount < 0 {
		replyCount = 0
	}
	if vipCount < 0 {
		vipCount = 0
	}

	t.mu.Lock()
	t.lang = lang
	t.replyCount = replyCount
	t.vipCount = vipCount
	if !t.ready || t.stopped {
		t.mu.Unlock()
		return
	}
	t.applyLocked()
	t.mu.Unlock()
}

func (t *windowsTray) Stop() {
	t.mu.Lock()
	if t.stopped {
		t.mu.Unlock()
		return
	}
	t.stopped = true
	t.closeDoneLocked()
	shouldQuit := t.started && t.ready
	t.mu.Unlock()

	if shouldQuit {
		systray.Quit()
	}
}

func (t *windowsTray) closeDoneLocked() {
	t.doneOnce.Do(func() {
		close(t.doneCh)
	})
}

func (t *windowsTray) onReady() {
	t.mu.Lock()
	if t.stopped {
		t.mu.Unlock()
		systray.Quit()
		return
	}
	replyCount := t.replyCount
	vipCount := t.vipCount
	quiet := t.quiet
	labels := trayicon.FormatTrayLabels(t.lang, replyCount, vipCount, quiet)
	t.mu.Unlock()

	// Set crisp tray icon and tooltip immediately on startup so Windows never
	// flashes a blank tray slot before menu construction finishes.
	systray.SetIcon(trayicon.RenderICO(replyCount, vipCount > 0, quiet))
	systray.SetTooltip(labels.Tooltip)

	// Left-click on Windows 11 tray icon restores & focuses the main window.
	// Right-click keeps fyne.io/systray's native popup menu behavior.
	systray.SetOnTapped(func() {
		if t.cb.OnShow != nil {
			go t.cb.OnShow()
		}
	})

	mStatus := systray.AddMenuItem(labels.Status, "")
	mStatus.Disable()
	systray.AddSeparator()
	mOpen := systray.AddMenuItem(labels.OpenWindow, "")
	mSync := systray.AddMenuItem(labels.SyncNow, "")
	mQuiet := systray.AddMenuItemCheckbox(labels.QuietMode, "", quiet)
	systray.AddSeparator()
	mQuit := systray.AddMenuItem(labels.Quit, "")

	t.mu.Lock()
	if t.stopped {
		t.mu.Unlock()
		systray.Quit()
		return
	}
	t.mStatus = mStatus
	t.mOpen = mOpen
	t.mSync = mSync
	t.mQuiet = mQuiet
	t.mQuit = mQuit
	t.ready = true
	t.applyLocked()
	doneCh := t.doneCh
	t.mu.Unlock()

	go t.eventLoop(mOpen, mSync, mQuiet, mQuit, doneCh)
}

func (t *windowsTray) onExit() {
	t.mu.Lock()
	t.stopped = true
	t.closeDoneLocked()
	t.mu.Unlock()
}

func (t *windowsTray) eventLoop(mOpen, mSync, mQuiet, mQuit *systray.MenuItem, doneCh <-chan struct{}) {
	for {
		select {
		case <-doneCh:
			return
		case _, ok := <-mOpen.ClickedCh:
			if !ok {
				return
			}
			if t.cb.OnShow != nil {
				go t.cb.OnShow()
			}
		case _, ok := <-mSync.ClickedCh:
			if !ok {
				return
			}
			if t.cb.OnSync != nil {
				go t.cb.OnSync()
			}
		case _, ok := <-mQuiet.ClickedCh:
			if !ok {
				return
			}
			t.toggleQuiet()
		case _, ok := <-mQuit.ClickedCh:
			if !ok {
				return
			}
			if t.cb.OnQuit != nil {
				go t.cb.OnQuit()
			}
			return
		}
	}
}

func (t *windowsTray) toggleQuiet() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.ready || t.stopped {
		return
	}
	t.quiet = !t.quiet
	t.applyLocked()
}

func (t *windowsTray) applyLocked() {
	labels := trayicon.FormatTrayLabels(t.lang, t.replyCount, t.vipCount, t.quiet)
	iconState := computeTrayIconState(t.replyCount, t.vipCount > 0, t.quiet)

	if !t.applied || iconState != t.lastIconState {
		systray.SetIcon(trayicon.RenderICO(t.replyCount, t.vipCount > 0, t.quiet))
		t.lastIconState = iconState
	}
	if !t.applied || labels.Tooltip != t.lastLabels.Tooltip {
		systray.SetTooltip(labels.Tooltip)
	}
	if !t.applied || labels.Status != t.lastLabels.Status {
		t.mStatus.SetTitle(labels.Status)
		t.mStatus.Disable()
	}
	if !t.applied || labels.OpenWindow != t.lastLabels.OpenWindow {
		t.mOpen.SetTitle(labels.OpenWindow)
	}
	if !t.applied || labels.SyncNow != t.lastLabels.SyncNow {
		t.mSync.SetTitle(labels.SyncNow)
	}
	if !t.applied || labels.QuietMode != t.lastLabels.QuietMode {
		t.mQuiet.SetTitle(labels.QuietMode)
	}
	if !t.applied || t.quiet != t.lastQuiet {
		if t.quiet {
			t.mQuiet.Check()
		} else {
			t.mQuiet.Uncheck()
		}
		t.lastQuiet = t.quiet
	}
	if !t.applied || labels.Quit != t.lastLabels.Quit {
		t.mQuit.SetTitle(labels.Quit)
	}

	t.lastLabels = labels
	t.applied = true
}
