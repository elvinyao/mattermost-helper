//go:build desktop && windows

package main

import (
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	winAppIconResID = 3
	winNotifyUID    = 0x4D4D

	wmDestroy        = 0x0002
	wmTimer          = 0x0113
	wmUser           = 0x0400
	wmNotifyCallback = wmUser + 0x20
	wmAppNotify      = wmUser + 0x21
	wmAppClose       = wmUser + 0x22

	notifyCleanupTimerID uintptr = 1
	notifyCleanupDelayMs uintptr = 15000

	nimAdd    = 0x00000000
	nimModify = 0x00000001
	nimDelete = 0x00000002

	nifMessage = 0x00000001
	nifIcon    = 0x00000002
	nifTip     = 0x00000004
	nifState   = 0x00000008
	nifInfo    = 0x00000010

	nisHidden = 0x00000001

	niifUser      = 0x00000004
	niifLargeIcon = 0x00000020

	imageIcon       = 1
	lrDefaultSize   = 0x00000040
	lrShared        = 0x00008000
	idiApplication  = 32512
	smCXIcon        = 11
	smCYIcon        = 12
	smCXSmallIcon   = 49
	smCYSmallIcon   = 50
	notifyClassName = "MattermostHelperNotifyWnd"
)

var (
	notifyKernel32 = windows.NewLazySystemDLL("kernel32.dll")
	notifyUser32   = windows.NewLazySystemDLL("user32.dll")
	notifyShell32  = windows.NewLazySystemDLL("shell32.dll")

	procGetModuleHandleW      = notifyKernel32.NewProc("GetModuleHandleW")
	procRegisterClassExW      = notifyUser32.NewProc("RegisterClassExW")
	procUnregisterClassW      = notifyUser32.NewProc("UnregisterClassW")
	procCreateWindowExW       = notifyUser32.NewProc("CreateWindowExW")
	procDestroyWindow         = notifyUser32.NewProc("DestroyWindow")
	procDefWindowProcW        = notifyUser32.NewProc("DefWindowProcW")
	procGetMessageW           = notifyUser32.NewProc("GetMessageW")
	procTranslateMessage      = notifyUser32.NewProc("TranslateMessage")
	procDispatchMessageW      = notifyUser32.NewProc("DispatchMessageW")
	procPostMessageW          = notifyUser32.NewProc("PostMessageW")
	procPostQuitMessage       = notifyUser32.NewProc("PostQuitMessage")
	procLoadImageW            = notifyUser32.NewProc("LoadImageW")
	procLoadIconW             = notifyUser32.NewProc("LoadIconW")
	procGetSystemMetrics      = notifyUser32.NewProc("GetSystemMetrics")
	procRegisterWindowMessage = notifyUser32.NewProc("RegisterWindowMessageW")
	procSetTimer              = notifyUser32.NewProc("SetTimer")
	procKillTimer             = notifyUser32.NewProc("KillTimer")
	procShellNotifyIconW      = notifyShell32.NewProc("Shell_NotifyIconW")
)

type winWndClassExW struct {
	Size       uint32
	Style      uint32
	WndProc    uintptr
	ClsExtra   int32
	WndExtra   int32
	Instance   windows.Handle
	Icon       windows.Handle
	Cursor     windows.Handle
	Background windows.Handle
	MenuName   *uint16
	ClassName  *uint16
	IconSm     windows.Handle
}

type winPoint struct {
	X int32
	Y int32
}

type winMsg struct {
	HWnd    windows.Handle
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      winPoint
}

// notifyIconDataW matches Win32 NOTIFYICONDATAW (Vista+ / Windows 10 / 11).
// Note: TimeoutOrVersion is a single uint32 union field (uTimeout / uVersion).
type notifyIconDataW struct {
	CbSize           uint32
	HWnd             windows.Handle
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	HIcon            windows.Handle
	SzTip            [128]uint16
	DwState          uint32
	DwStateMask      uint32
	SzInfo           [256]uint16
	TimeoutOrVersion uint32
	SzInfoTitle      [64]uint16
	DwInfoFlags      uint32
	GuidItem         windows.GUID
	HBalloonIcon     windows.Handle
}

// Compile-time check that notifyIconDataW matches Win32 NOTIFYICONDATAW (976 bytes on 64-bit Windows).
var _ [976]byte = [unsafe.Sizeof(notifyIconDataW{})]byte{}

type pendingNotification struct {
	title string
	body  string
}

var (
	notifyWndProcOnce sync.Once
	notifyWndProcPtr  uintptr
	notifyInstances   sync.Map // map[windows.Handle]*windowsNotifier
)

func getNotifyWndProc() uintptr {
	notifyWndProcOnce.Do(func() {
		notifyWndProcPtr = windows.NewCallback(notifyWndProc)
	})
	return notifyWndProcPtr
}

func notifyWndProc(hwnd windows.Handle, msg uint32, wParam, lParam uintptr) uintptr {
	if raw, ok := notifyInstances.Load(hwnd); ok {
		n := raw.(*windowsNotifier)
		switch msg {
		case wmNotifyCallback:
			// LOWORD(lParam) carries NIN_BALLOON* codes; remove transient icon immediately when done.
			if n.lifecycle.HandleCallback(uint32(lParam & 0xFFFF)) {
				return 0
			}
		case wmTimer:
			if wParam == notifyCleanupTimerID {
				n.lifecycle.HandleCleanupTimer()
				return 0
			}
		case wmAppNotify:
			n.flushPendingOnUIThread()
			return 0
		case wmAppClose:
			n.deleteIconOnUIThread()
			_, _, _ = procDestroyWindow.Call(uintptr(hwnd))
			return 0
		case wmDestroy:
			n.deleteIconOnUIThread()
			_, _, _ = procPostQuitMessage.Call(0)
			return 0
		default:
			if n.taskbarCreatedMsg != 0 && msg == n.taskbarCreatedMsg {
				// Windows Explorer restarted; re-register transient icon on next notification.
				n.lifecycle.HandleTaskbarCreated()
				return 0
			}
		}
	}
	ret, _, _ := procDefWindowProcW.Call(uintptr(hwnd), uintptr(msg), wParam, lParam)
	return ret
}

type windowsNotifier struct {
	onClick func()

	mu      sync.Mutex
	started bool
	closed  bool
	hwnd    windows.Handle
	pending []pendingNotification

	readyCh chan struct{}
	doneCh  chan struct{}

	// Owned strictly by the OS-locked message-loop goroutine.
	hInstance         windows.Handle
	hIconSmall        windows.Handle
	hIconLarge        windows.Handle
	lifecycle         notifyIconLifecycle
	taskbarCreatedMsg uint32
	closing           atomic.Bool
}

func newDesktopNotifier(onClick func()) desktopNotifier {
	return &windowsNotifier{
		onClick: onClick,
		readyCh: make(chan struct{}),
		doneCh:  make(chan struct{}),
	}
}

func (n *windowsNotifier) Start() {
	n.mu.Lock()
	if n.started || n.closed {
		n.mu.Unlock()
		return
	}
	n.started = true
	n.mu.Unlock()

	go n.runMessageLoop()
}

func (n *windowsNotifier) Notify(title, body string) {
	title = strings.TrimSpace(title)
	body = strings.TrimSpace(body)
	if title == "" && body == "" {
		return
	}

	n.mu.Lock()
	if !n.started || n.closed {
		n.mu.Unlock()
		return
	}
	// Cap queue to prevent unbounded memory growth under bursty traffic.
	if len(n.pending) >= 8 {
		n.pending = n.pending[1:]
	}
	n.pending = append(n.pending, pendingNotification{title: title, body: body})
	hwnd := n.hwnd
	n.mu.Unlock()

	if hwnd != 0 {
		_, _, _ = procPostMessageW.Call(uintptr(hwnd), wmAppNotify, 0, 0)
	}
}

func (n *windowsNotifier) Close() {
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return
	}
	n.closed = true
	wasStarted := n.started
	hwnd := n.hwnd
	n.mu.Unlock()

	n.closing.Store(true)
	if !wasStarted {
		return
	}

	// Wait briefly for window initialization if Close races right after Start.
	<-n.readyCh

	n.mu.Lock()
	hwnd = n.hwnd
	n.mu.Unlock()
	if hwnd != 0 {
		_, _, _ = procPostMessageW.Call(uintptr(hwnd), wmAppClose, 0, 0)
	}
	select {
	case <-n.doneCh:
	case <-time.After(2 * time.Second):
	}
}

func (n *windowsNotifier) runMessageLoop() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(n.doneCh)

	hInst, _, _ := procGetModuleHandleW.Call(0)
	n.hInstance = windows.Handle(hInst)

	classNamePtr, err := windows.UTF16PtrFromString(notifyClassName)
	if err != nil {
		close(n.readyCh)
		return
	}
	wndTitlePtr, _ := windows.UTF16PtrFromString("Mattermost Helper")
	if tbMsgName, err := windows.UTF16PtrFromString("TaskbarCreated"); err == nil {
		ret, _, _ := procRegisterWindowMessage.Call(uintptr(unsafe.Pointer(tbMsgName)))
		n.taskbarCreatedMsg = uint32(ret)
	}

	wc := winWndClassExW{
		Size:      uint32(unsafe.Sizeof(winWndClassExW{})),
		WndProc:   getNotifyWndProc(),
		Instance:  n.hInstance,
		ClassName: classNamePtr,
	}
	// Ignore ERROR_CLASS_ALREADY_EXISTS when a previous instance registered the class.
	_, _, _ = procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	hwndRaw, _, _ := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(classNamePtr)),
		uintptr(unsafe.Pointer(wndTitlePtr)),
		0,
		0, 0, 0, 0,
		0, 0,
		uintptr(n.hInstance),
		0,
	)
	if hwndRaw == 0 {
		close(n.readyCh)
		return
	}
	hwnd := windows.Handle(hwndRaw)

	n.hIconSmall = loadAppIcon(n.hInstance, smCXSmallIcon, smCYSmallIcon)
	n.hIconLarge = loadAppIcon(n.hInstance, smCXIcon, smCYIcon)
	notifyInstances.Store(hwnd, n)
	defer notifyInstances.Delete(hwnd)
	defer func() {
		_, _, _ = procUnregisterClassW.Call(uintptr(unsafe.Pointer(classNamePtr)), uintptr(n.hInstance))
	}()

	n.mu.Lock()
	n.hwnd = hwnd
	shouldClose := n.closed
	hasPending := len(n.pending) > 0
	n.mu.Unlock()
	close(n.readyCh)

	if shouldClose {
		_, _, _ = procDestroyWindow.Call(uintptr(hwnd))
	} else if hasPending {
		_, _, _ = procPostMessageW.Call(uintptr(hwnd), wmAppNotify, 0, 0)
	}

	var m winMsg
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}

	n.deleteIconOnUIThread()
	n.mu.Lock()
	n.hwnd = 0
	n.mu.Unlock()
}

func (n *windowsNotifier) flushPendingOnUIThread() {
	if n.closing.Load() {
		return
	}
	n.mu.Lock()
	if len(n.pending) == 0 {
		n.mu.Unlock()
		return
	}
	batch := n.pending
	n.pending = nil
	hwnd := n.hwnd
	n.mu.Unlock()

	if hwnd == 0 {
		return
	}
	// Display the latest queued notification (or each in order; throttling already spaces them).
	for _, notice := range batch {
		n.showBalloonOnUIThread(hwnd, notice.title, notice.body)
	}
}

func (n *windowsNotifier) showBalloonOnUIThread(hwnd windows.Handle, title, body string) {
	nid := notifyIconDataW{
		CbSize:           uint32(unsafe.Sizeof(notifyIconDataW{})),
		HWnd:             hwnd,
		UID:              winNotifyUID,
		UFlags:           nifMessage | nifIcon | nifTip | nifInfo,
		UCallbackMessage: wmNotifyCallback,
		HIcon:            n.hIconSmall,
		DwInfoFlags:      niifUser | niifLargeIcon,
		HBalloonIcon:     n.hIconLarge,
	}
	copyUTF16(nid.SzTip[:], "Mattermost Helper")
	copyUTF16(nid.SzInfoTitle[:], title)
	copyUTF16(nid.SzInfo[:], body)

	n.lifecycle.actions = notifyIconActions{
		addIcon: func() bool {
			addNID := nid
			addNID.UFlags = nifMessage | nifIcon | nifTip | nifState | nifInfo
			addNID.DwState = 0
			addNID.DwStateMask = nisHidden
			res, _, _ := procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&addNID)))
			return res != 0
		},
		modifyIcon: func() bool {
			modNID := nid
			modNID.UFlags = nifInfo | nifIcon | nifMessage | nifState
			modNID.DwState = 0
			modNID.DwStateMask = nisHidden
			res, _, _ := procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&modNID)))
			return res != 0
		},
		// shortcut: Win32 Shell_NotifyIconW(NIF_INFO) briefly needs a visible icon to display the toast banner
		// (hidden immediately on NIN_BALLOON* or 15s fallback); upgrade to WinRT ToastNotifier if zero flicker is required.
		hideIcon: func() bool {
			hideNID := notifyIconDataW{
				CbSize:      uint32(unsafe.Sizeof(notifyIconDataW{})),
				HWnd:        hwnd,
				UID:         winNotifyUID,
				UFlags:      nifState,
				DwState:     nisHidden,
				DwStateMask: nisHidden,
			}
			res, _, _ := procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&hideNID)))
			return res != 0
		},
		deleteIcon: func() {
			delNID := notifyIconDataW{
				CbSize: uint32(unsafe.Sizeof(notifyIconDataW{})),
				HWnd:   hwnd,
				UID:    winNotifyUID,
			}
			_, _, _ = procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&delNID)))
		},
		resetTimer: func() {
			_, _, _ = procSetTimer.Call(uintptr(hwnd), notifyCleanupTimerID, notifyCleanupDelayMs, 0)
		},
		cancelTimer: func() {
			_, _, _ = procKillTimer.Call(uintptr(hwnd), notifyCleanupTimerID)
		},
		onClick: func() {
			if n.onClick != nil {
				go n.onClick()
			}
		},
	}
	n.lifecycle.Show()
}

func (n *windowsNotifier) deleteIconOnUIThread() {
	n.lifecycle.Cleanup()
}

func loadAppIcon(hInst windows.Handle, cxMetric, cyMetric int) windows.Handle {
	cx, _, _ := procGetSystemMetrics.Call(uintptr(cxMetric))
	cy, _, _ := procGetSystemMetrics.Call(uintptr(cyMetric))
	h, _, _ := procLoadImageW.Call(
		uintptr(hInst),
		uintptr(winAppIconResID),
		imageIcon,
		cx,
		cy,
		lrShared,
	)
	if h != 0 {
		return windows.Handle(h)
	}
	h, _, _ = procLoadImageW.Call(
		uintptr(hInst),
		uintptr(winAppIconResID),
		imageIcon,
		0,
		0,
		lrDefaultSize|lrShared,
	)
	if h != 0 {
		return windows.Handle(h)
	}
	h, _, _ = procLoadIconW.Call(0, uintptr(idiApplication))
	return windows.Handle(h)
}

func copyUTF16(dst []uint16, s string) {
	if len(dst) == 0 {
		return
	}
	clean := strings.ReplaceAll(s, "\x00", "")
	encoded := utf16.Encode([]rune(clean))
	maxLen := len(dst) - 1
	if len(encoded) > maxLen {
		encoded = encoded[:maxLen]
		// Avoid leaving an unpaired UTF-16 high surrogate at the truncation boundary.
		if len(encoded) > 0 && encoded[len(encoded)-1] >= 0xD800 && encoded[len(encoded)-1] <= 0xDBFF {
			encoded = encoded[:len(encoded)-1]
		}
	}
	copy(dst, encoded)
	dst[len(encoded)] = 0
}
