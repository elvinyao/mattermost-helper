package main

const (
	ninBalloonHide      uint32 = 0x0403
	ninBalloonTimeout   uint32 = 0x0404
	ninBalloonUserClick uint32 = 0x0405
)

type notifyIconActions struct {
	addIcon     func() bool
	modifyIcon  func() bool
	hideIcon    func() bool
	deleteIcon  func()
	resetTimer  func()
	cancelTimer func()
	onClick     func()
}

// notifyIconLifecycle hides the Shell_NotifyIconW notification icon via NIS_HIDDEN as soon as
// the balloon is clicked, dismissed, times out, or hits the fallback timer — avoiding a permanent
// duplicate tray icon alongside fyne.io/systray while preserving Windows Action Center entries
// (which NIM_DELETE would immediately purge). NIM_DELETE runs cleanly on shutdown via Cleanup().
type notifyIconLifecycle struct {
	actions   notifyIconActions
	iconAdded bool
}

func (l *notifyIconLifecycle) Show() {
	if !l.iconAdded {
		if l.actions.addIcon != nil && l.actions.addIcon() {
			l.iconAdded = true
			if l.actions.resetTimer != nil {
				l.actions.resetTimer()
			}
		}
		return
	}
	if l.actions.modifyIcon != nil && l.actions.modifyIcon() {
		if l.actions.resetTimer != nil {
			l.actions.resetTimer()
		}
		return
	}
	// Explorer may have restarted; attempt to re-add and clear iconAdded if re-add fails too.
	if l.actions.addIcon != nil && l.actions.addIcon() {
		l.iconAdded = true
		if l.actions.resetTimer != nil {
			l.actions.resetTimer()
		}
		return
	}
	l.iconAdded = false
}

func (l *notifyIconLifecycle) Hide() {
	if l.actions.cancelTimer != nil {
		l.actions.cancelTimer()
	}
	if !l.iconAdded {
		return
	}
	if l.actions.hideIcon != nil {
		if !l.actions.hideIcon() {
			// Explorer likely restarted or dropped the icon; force NIM_ADD on next Show().
			l.iconAdded = false
		}
		return
	}
	l.Cleanup()
}

func (l *notifyIconLifecycle) HandleCallback(eventCode uint32) bool {
	switch eventCode {
	case ninBalloonUserClick:
		if l.actions.onClick != nil {
			l.actions.onClick()
		}
		l.Hide()
		return true
	case ninBalloonHide, ninBalloonTimeout:
		l.Hide()
		return true
	default:
		return false
	}
}

func (l *notifyIconLifecycle) HandleCleanupTimer() {
	l.Hide()
}

func (l *notifyIconLifecycle) HandleTaskbarCreated() {
	if l.actions.cancelTimer != nil {
		l.actions.cancelTimer()
	}
	l.iconAdded = false
}

func (l *notifyIconLifecycle) Cleanup() {
	if l.actions.cancelTimer != nil {
		l.actions.cancelTimer()
	}
	if !l.iconAdded {
		return
	}
	if l.actions.deleteIcon != nil {
		l.actions.deleteIcon()
	}
	l.iconAdded = false
}
