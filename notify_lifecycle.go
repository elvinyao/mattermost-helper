package main

const (
	ninBalloonHide      uint32 = 0x0403
	ninBalloonTimeout   uint32 = 0x0404
	ninBalloonUserClick uint32 = 0x0405
)

type notifyIconActions struct {
	addIcon     func() bool
	modifyIcon  func() bool
	deleteIcon  func()
	resetTimer  func()
	cancelTimer func()
	onClick     func()
}

// notifyIconLifecycle ensures the transient Shell_NotifyIconW balloon icon is removed as soon
// as the balloon is clicked, dismissed, times out, or hits the fallback timer — preventing a
// permanent duplicate tray icon alongside fyne.io/systray.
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
	// Explorer may have restarted; re-add transient icon cleanly.
	if l.actions.addIcon != nil && l.actions.addIcon() {
		l.iconAdded = true
		if l.actions.resetTimer != nil {
			l.actions.resetTimer()
		}
	}
}

func (l *notifyIconLifecycle) HandleCallback(eventCode uint32) bool {
	switch eventCode {
	case ninBalloonUserClick:
		if l.actions.onClick != nil {
			l.actions.onClick()
		}
		l.Cleanup()
		return true
	case ninBalloonHide, ninBalloonTimeout:
		l.Cleanup()
		return true
	default:
		return false
	}
}

func (l *notifyIconLifecycle) HandleCleanupTimer() {
	l.Cleanup()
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
