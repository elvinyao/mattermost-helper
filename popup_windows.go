//go:build windows && desktop

package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/wailsapp/go-webview2/pkg/edge"
	"github.com/wailsapp/go-webview2/webviewloader"
	"golang.org/x/sys/windows"
)

const (
	popupClassName  = "MMHelperMattermostPopup"
	popupTitle      = "Mattermost"
	mainWindowTitle = "Mattermost Helper"

	popupDefaultWidth   = 1200
	popupDefaultHeight  = 820
	minMainWindowWidth  = 320
	minMainWindowHeight = 240

	coinitApartmentThreaded = 0x2

	csVRedraw = 0x0001
	csHRedraw = 0x0002

	wsOverlappedWindow = 0x00CF0000
	cwUseDefault       = 0x80000000

	swShowMaximized = 3
	swShow          = 5
	swMinimize      = 6
	swRestore       = 9

	swpNoZOrder   = 0x0004
	swpNoActivate = 0x0010
	swpShowWindow = 0x0040

	smCXScreen = 0
	smCYScreen = 1

	idcArrow    = 32512
	colorWindow = 5

	vkEscape = 0x1B

	wmMove        = 0x0003
	wmSize        = 0x0005
	wmSetFocus    = 0x0007
	wmClose       = 0x0010
	wmKeyDown     = 0x0100
	wmMoving      = 0x0216
	wmApp         = 0x8000
	wmOpenURL     = wmApp + 1
	wmCloseApp    = wmApp + 2
	wmMinimize    = wmApp + 3
	sizeMinimized = 1

	// COM vtable indices matching go-webview2/pkg/edge definitions.
	comIUnknownReleaseIndex  = 2
	controllerVtblCloseIndex = 24

	popupMinimizeMessage  = "mm_helper:minimize"
	popupEscapeInitScript = `(function(){if(window.__mmHelperEscHooked){return;}window.__mmHelperEscHooked=true;window.addEventListener("keydown",function(ev){if(ev.key==="Escape"&&!ev.isComposing&&ev.keyCode!==229&&!ev.ctrlKey&&!ev.altKey&&!ev.metaKey){try{if(window.chrome&&window.chrome.webview){window.chrome.webview.postMessage("mm_helper:minimize");}}catch(_){}}},true);})();`
)

type winRect struct {
	Left   int32
	Top    int32
	Right  int32
	Bottom int32
}

type winWindowPlacement struct {
	Length           uint32
	Flags            uint32
	ShowCmd          uint32
	PtMinPosition    winPoint
	PtMaxPosition    winPoint
	RcNormalPosition winRect
}

// Compile-time check that winWindowPlacement matches Win32 WINDOWPLACEMENT (44 bytes).
var _ [44]byte = [unsafe.Sizeof(winWindowPlacement{})]byte{}

type comIUnknownVtbl [3]uintptr

type comIUnknownRaw struct {
	vtbl *comIUnknownVtbl
}

type comControllerVtbl [26]uintptr

type comControllerRaw struct {
	vtbl *comControllerVtbl
}

type enumMainWindowState struct {
	pid      uint32
	exclude  windows.Handle
	found    windows.Handle
	fallback windows.Handle
}

var (
	popupOle32 = windows.NewLazySystemDLL("ole32.dll")

	procCoInitializeEx           = popupOle32.NewProc("CoInitializeEx")
	procCoUninitialize           = popupOle32.NewProc("CoUninitialize")
	procShowWindow               = notifyUser32.NewProc("ShowWindow")
	procIsIconic                 = notifyUser32.NewProc("IsIconic")
	procIsZoomed                 = notifyUser32.NewProc("IsZoomed")
	procIsWindowVisible          = notifyUser32.NewProc("IsWindowVisible")
	procSetForegroundWindow      = notifyUser32.NewProc("SetForegroundWindow")
	procBringWindowToTop         = notifyUser32.NewProc("BringWindowToTop")
	procLoadCursorW              = notifyUser32.NewProc("LoadCursorW")
	procEnumWindows              = notifyUser32.NewProc("EnumWindows")
	procGetWindowThreadProcessId = notifyUser32.NewProc("GetWindowThreadProcessId")
	procGetWindowTextW           = notifyUser32.NewProc("GetWindowTextW")
	procGetWindowRect            = notifyUser32.NewProc("GetWindowRect")
	procGetWindowPlacement       = notifyUser32.NewProc("GetWindowPlacement")
	procSetWindowPos             = notifyUser32.NewProc("SetWindowPos")
	procGetCurrentProcessId      = notifyKernel32.NewProc("GetCurrentProcessId")

	popupClassOnce  sync.Once
	popupClassPtr   *uint16
	popupClassErr   error
	popupWndProcPtr uintptr
	popupInstances  sync.Map // map[windows.Handle]*winWebViewPopup

	enumMainWindowMu     sync.Mutex
	enumMainWindowOnce   sync.Once
	enumMainWindowPtr    uintptr
	enumMainWindowActive *enumMainWindowState

	errPopupClosed = errors.New("mattermost window is closed")
)

type popupSession struct {
	readyCh chan struct{}
	doneCh  chan struct{}
	initErr error
	closing atomic.Bool
}

type winWebViewPopup struct {
	dataDir       string
	onStateChange func(open bool)

	mu         sync.Mutex
	closed     bool
	hwnd       windows.Handle
	pendingURL string
	hasPending bool
	session    *popupSession

	// Owned strictly by the OS-locked popup UI thread.
	chromium         *edge.Chromium
	embedded         bool
	destroyed        bool
	controllerClosed bool
}

func newReusableWindowOpener(dataDir string, onStateChange func(open bool)) reusableWindowOpener {
	return &winWebViewPopup{
		dataDir:       dataDir,
		onStateChange: onStateChange,
	}
}

func getEnumMainWindowProc() uintptr {
	enumMainWindowOnce.Do(func() {
		enumMainWindowPtr = windows.NewCallback(enumMainWindowProc)
	})
	return enumMainWindowPtr
}

func enumMainWindowProc(hwnd windows.Handle, _ uintptr) uintptr {
	state := enumMainWindowActive
	if state == nil || hwnd == 0 || hwnd == state.exclude {
		return 1
	}
	var pid uint32
	_, _, _ = procGetWindowThreadProcessId.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&pid)))
	if pid != state.pid {
		return 1
	}
	var titleBuf [256]uint16
	n, _, _ := procGetWindowTextW.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&titleBuf[0])), uintptr(len(titleBuf)))
	if n == 0 {
		return 1
	}
	if windows.UTF16ToString(titleBuf[:n]) != mainWindowTitle {
		return 1
	}
	if isWindowVisible(hwnd) {
		state.found = hwnd
		return 0
	}
	// Skip 0x0 hidden helper message windows (e.g. MattermostHelperNotifyWnd) when hidden to tray.
	if state.fallback == 0 {
		if r, ok := getWindowNormalRect(hwnd); ok && isUsableWindowRect(r) {
			state.fallback = hwnd
		}
	}
	return 1
}

func findMainWindowHWND(exclude windows.Handle) windows.Handle {
	pidRaw, _, _ := procGetCurrentProcessId.Call()
	state := &enumMainWindowState{
		pid:     uint32(pidRaw),
		exclude: exclude,
	}

	enumMainWindowMu.Lock()
	enumMainWindowActive = state
	_, _, _ = procEnumWindows.Call(getEnumMainWindowProc(), 0)
	enumMainWindowActive = nil
	enumMainWindowMu.Unlock()

	if state.found != 0 {
		return state.found
	}
	return state.fallback
}

func isIconic(hwnd windows.Handle) bool {
	ret, _, _ := procIsIconic.Call(uintptr(hwnd))
	return ret != 0
}

func isZoomed(hwnd windows.Handle) bool {
	ret, _, _ := procIsZoomed.Call(uintptr(hwnd))
	return ret != 0
}

func isWindowVisible(hwnd windows.Handle) bool {
	ret, _, _ := procIsWindowVisible.Call(uintptr(hwnd))
	return ret != 0
}

func getWindowRect(hwnd windows.Handle, r *winRect) bool {
	ret, _, _ := procGetWindowRect.Call(uintptr(hwnd), uintptr(unsafe.Pointer(r)))
	return ret != 0
}

func getWindowNormalRect(hwnd windows.Handle) (winRect, bool) {
	wp := winWindowPlacement{
		Length: uint32(unsafe.Sizeof(winWindowPlacement{})),
	}
	ret, _, _ := procGetWindowPlacement.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&wp)))
	if ret == 0 {
		return winRect{}, false
	}
	return wp.RcNormalPosition, true
}

func isUsableWindowRect(r winRect) bool {
	return (r.Right-r.Left) >= minMainWindowWidth && (r.Bottom-r.Top) >= minMainWindowHeight
}

func closeWebViewController(ctrl *edge.ICoreWebView2Controller) {
	if ctrl == nil {
		return
	}
	raw := (*comControllerRaw)(unsafe.Pointer(ctrl))
	if raw.vtbl != nil && raw.vtbl[controllerVtblCloseIndex] != 0 {
		_, _, _ = syscall.SyscallN(raw.vtbl[controllerVtblCloseIndex], uintptr(unsafe.Pointer(ctrl)))
	}
	ctrl.Release()
}

func releaseWebViewEnvironment(env *edge.ICoreWebView2Environment) {
	if env == nil {
		return
	}
	raw := (*comIUnknownRaw)(unsafe.Pointer(env))
	if raw.vtbl != nil && raw.vtbl[comIUnknownReleaseIndex] != 0 {
		_, _, _ = syscall.SyscallN(raw.vtbl[comIUnknownReleaseIndex], uintptr(unsafe.Pointer(env)))
	}
}

func registerPopupWindowClass(hInst windows.Handle) (*uint16, error) {
	popupClassOnce.Do(func() {
		classNamePtr, err := windows.UTF16PtrFromString(popupClassName)
		if err != nil {
			popupClassErr = fmt.Errorf("encode popup window class name: %w", err)
			return
		}
		popupClassPtr = classNamePtr
		popupWndProcPtr = windows.NewCallback(popupWndProc)

		cursor, _, _ := procLoadCursorW.Call(0, uintptr(idcArrow))
		wc := winWndClassExW{
			Size:       uint32(unsafe.Sizeof(winWndClassExW{})),
			Style:      csHRedraw | csVRedraw,
			WndProc:    popupWndProcPtr,
			Instance:   hInst,
			Icon:       loadPopupIcon(hInst, smCXIcon, smCYIcon),
			IconSm:     loadPopupIcon(hInst, smCXSmallIcon, smCYSmallIcon),
			Cursor:     windows.Handle(cursor),
			Background: windows.Handle(colorWindow + 1),
			ClassName:  popupClassPtr,
		}

		atom, _, regErr := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
		if atom == 0 && !errors.Is(regErr, windows.ERROR_CLASS_ALREADY_EXISTS) {
			popupClassErr = fmt.Errorf("RegisterClassExW(%s) failed: %w", popupClassName, regErr)
		}
	})
	return popupClassPtr, popupClassErr
}

func loadPopupIcon(hInst windows.Handle, cxMetric, cyMetric int) windows.Handle {
	cx, _, _ := procGetSystemMetrics.Call(uintptr(cxMetric))
	cy, _, _ := procGetSystemMetrics.Call(uintptr(cyMetric))
	// Prefer embedded .syso app icon resource #32512 (IDI_APPLICATION).
	h, _, _ := procLoadImageW.Call(
		uintptr(hInst),
		uintptr(idiApplication),
		imageIcon,
		cx,
		cy,
		lrShared,
	)
	if h != 0 {
		return windows.Handle(h)
	}
	h, _, _ = procLoadIconW.Call(uintptr(hInst), uintptr(idiApplication))
	if h != 0 {
		return windows.Handle(h)
	}
	return loadAppIcon(hInst, cxMetric, cyMetric)
}

func popupWndProc(hwnd windows.Handle, msg uint32, wParam, lParam uintptr) uintptr {
	if raw, ok := popupInstances.Load(hwnd); ok {
		p := raw.(*winWebViewPopup)
		switch msg {
		case wmSize:
			if wParam != sizeMinimized && p.embedded && p.chromium != nil && p.chromium.GetController() != nil {
				p.chromium.Resize()
			}
			return 0
		case wmMove, wmMoving:
			if p.embedded && p.chromium != nil {
				_ = p.chromium.NotifyParentWindowPositionChanged()
			}
		case wmSetFocus:
			if p.embedded && p.chromium != nil {
				if ctrl := p.chromium.GetController(); ctrl != nil {
					_ = ctrl.MoveFocus(edge.COREWEBVIEW2_MOVE_FOCUS_REASON_PROGRAMMATIC)
				}
			}
			return 0
		case wmKeyDown:
			if wParam == vkEscape {
				p.minimizeOnUIThread(hwnd)
				return 0
			}
		case wmClose, wmMinimize:
			// Minimize instead of destroying so reopening is instant and keeps the live Mattermost session alive.
			p.minimizeOnUIThread(hwnd)
			return 0
		case wmOpenURL:
			p.handleOpenURLOnUIThread(hwnd)
			return 0
		case wmCloseApp:
			p.teardownWebViewOnUIThread()
			ret, _, _ := procDestroyWindow.Call(uintptr(hwnd))
			if ret == 0 {
				_, _, _ = procPostQuitMessage.Call(0)
			}
			return 0
		case wmDestroy:
			p.destroyed = true
			p.teardownWebViewOnUIThread()
			_, _, _ = procPostQuitMessage.Call(0)
			return 0
		}
	}
	ret, _, _ := procDefWindowProcW.Call(uintptr(hwnd), uintptr(msg), wParam, lParam)
	return ret
}

func (p *winWebViewPopup) Open(rawURL string) error {
	targetURL := strings.TrimSpace(rawURL)
	if targetURL == "" {
		return errors.New("url is required")
	}

	var sess *popupSession
	for {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return errPopupClosed
		}
		if p.session != nil && p.session.closing.Load() {
			closingSess := p.session
			p.mu.Unlock()
			select {
			case <-closingSess.doneCh:
			case <-time.After(3 * time.Second):
				return errors.New("mattermost window is closing")
			}
			continue
		}
		p.pendingURL = targetURL
		p.hasPending = true
		sess = p.session
		if sess == nil {
			sess = &popupSession{
				readyCh: make(chan struct{}),
				doneCh:  make(chan struct{}),
			}
			p.session = sess
			go p.runWindowThread(sess)
		}
		p.mu.Unlock()
		break
	}

	<-sess.readyCh
	if sess.initErr != nil {
		return sess.initErr
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return errPopupClosed
	}
	if p.session != sess || sess.closing.Load() || p.hwnd == 0 {
		p.mu.Unlock()
		return errors.New("mattermost window is unavailable")
	}
	hwnd := p.hwnd
	p.mu.Unlock()

	_, _, _ = procPostMessageW.Call(uintptr(hwnd), wmOpenURL, 0, 0)
	return nil
}

func (p *winWebViewPopup) ForceClose() error {
	p.mu.Lock()
	sess := p.session
	hwnd := p.hwnd
	if sess == nil {
		p.mu.Unlock()
		return nil
	}
	sess.closing.Store(true)
	p.pendingURL = ""
	p.hasPending = false
	p.mu.Unlock()

	if hwnd == 0 {
		select {
		case <-sess.readyCh:
		case <-sess.doneCh:
		case <-time.After(3 * time.Second):
		}
		p.mu.Lock()
		if p.session == sess {
			hwnd = p.hwnd
		}
		p.mu.Unlock()
	}

	if hwnd != 0 {
		_, _, _ = procPostMessageW.Call(uintptr(hwnd), wmCloseApp, 0, 0)
	}

	select {
	case <-sess.doneCh:
	case <-time.After(3 * time.Second):
	}

	p.mu.Lock()
	p.clearSessionLocked(sess)
	p.mu.Unlock()
	return nil
}

func (p *winWebViewPopup) IsOpen() bool {
	p.mu.Lock()
	open := p.session != nil && !p.session.closing.Load() && p.hwnd != 0 && !p.closed
	p.mu.Unlock()
	return open
}

func (p *winWebViewPopup) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	sess := p.session
	hwnd := p.hwnd
	if sess != nil {
		sess.closing.Store(true)
	}
	p.pendingURL = ""
	p.hasPending = false
	p.mu.Unlock()

	if sess == nil {
		return
	}
	if hwnd == 0 {
		select {
		case <-sess.readyCh:
		case <-sess.doneCh:
		case <-time.After(3 * time.Second):
		}
		p.mu.Lock()
		if p.session == sess {
			hwnd = p.hwnd
		}
		p.mu.Unlock()
	}
	if hwnd != 0 {
		_, _, _ = procPostMessageW.Call(uintptr(hwnd), wmCloseApp, 0, 0)
	}

	select {
	case <-sess.doneCh:
	case <-time.After(3 * time.Second):
	}
}

func (p *winWebViewPopup) isClosed() bool {
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	return closed
}

func (p *winWebViewPopup) clearSessionLocked(sess *popupSession) {
	if p.session == sess {
		p.session = nil
		p.hwnd = 0
		p.pendingURL = ""
		p.hasPending = false
	}
}

func (p *winWebViewPopup) notifyStateChange(open bool) {
	if p.onStateChange != nil {
		p.onStateChange(open)
	}
}

func (p *winWebViewPopup) teardownWebViewOnUIThread() {
	p.embedded = false
	if p.chromium == nil {
		return
	}
	p.chromium.ShuttingDown()
	if !p.controllerClosed {
		p.controllerClosed = true
		closeWebViewController(p.chromium.GetController())
		releaseWebViewEnvironment(p.chromium.Environment())
	}
	p.chromium = nil
}

func (p *winWebViewPopup) runWindowThread(sess *popupSession) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	notifiedOpen := false
	defer func() {
		p.mu.Lock()
		p.clearSessionLocked(sess)
		p.mu.Unlock()
		if notifiedOpen {
			p.notifyStateChange(false)
		}
		close(sess.doneCh)
	}()

	readyClosed := false
	finishInit := func(err error) {
		if readyClosed {
			return
		}
		if err != nil {
			sess.initErr = err
		}
		readyClosed = true
		close(sess.readyCh)
	}

	// Ensure user data directory exists before initializing WebView2 so Mattermost
	// session cookies persist across restarts independently of the helper window.
	userDataDir, err := p.prepareUserDataDir()
	if err != nil {
		finishInit(err)
		return
	}

	// Verify WebView2 Runtime availability before invoking edge.Chromium.Embed
	// (which terminates the process on loader/version errors).
	if _, err := webviewloader.GetAvailableCoreWebView2BrowserVersionString(""); err != nil {
		finishInit(fmt.Errorf("webview2 runtime unavailable: %w", err))
		return
	}

	hr, _, _ := procCoInitializeEx.Call(0, coinitApartmentThreaded)
	if int32(hr) < 0 {
		finishInit(fmt.Errorf("CoInitializeEx(STA) failed: 0x%08x", uint32(hr)))
		return
	}
	defer procCoUninitialize.Call()

	hInstRaw, _, _ := procGetModuleHandleW.Call(0)
	hInst := windows.Handle(hInstRaw)

	classNamePtr, err := registerPopupWindowClass(hInst)
	if err != nil {
		finishInit(err)
		return
	}

	titlePtr, err := windows.UTF16PtrFromString(popupTitle)
	if err != nil {
		finishInit(fmt.Errorf("encode popup window title: %w", err))
		return
	}

	x, y, width, height := computeInitialPopupWindowRect()
	hwndRaw, _, createErr := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(classNamePtr)),
		uintptr(unsafe.Pointer(titlePtr)),
		wsOverlappedWindow,
		x, y, width, height,
		0, 0,
		uintptr(hInst),
		0,
	)
	if hwndRaw == 0 {
		finishInit(fmt.Errorf("CreateWindowExW failed: %w", createErr))
		return
	}
	hwnd := windows.Handle(hwndRaw)

	p.embedded = false
	p.destroyed = false
	p.controllerClosed = false
	p.chromium = nil

	popupInstances.Store(hwnd, p)
	defer popupInstances.Delete(hwnd)

	// Publish hwnd before Embed so Close()/ForceClose() can always signal wmCloseApp cleanly.
	p.mu.Lock()
	if p.closed || sess.closing.Load() {
		p.mu.Unlock()
		_, _, _ = procDestroyWindow.Call(uintptr(hwnd))
		finishInit(errPopupClosed)
		return
	}
	p.hwnd = hwnd
	p.mu.Unlock()

	chromium := edge.NewChromium()
	chromium.DataPath = userDataDir
	p.chromium = chromium

	var embedErr error
	chromium.SetErrorCallback(func(cbErr error) {
		if cbErr == nil {
			return
		}
		log.Printf("[WARN] mattermost popup webview2 error: %v", cbErr)
		if !p.embedded && embedErr == nil {
			embedErr = cbErr
			// Break out of edge.Chromium.Embed's internal GetMessageW pump.
			_, _, _ = procPostQuitMessage.Call(0)
		}
	})
	chromium.AcceleratorKeyCallback = func(vkey uint) bool {
		if vkey == vkEscape {
			_, _, _ = procPostMessageW.Call(uintptr(hwnd), wmMinimize, 0, 0)
			return true
		}
		return false
	}
	chromium.MessageCallback = func(message string, _ *edge.ICoreWebView2, _ *edge.ICoreWebView2WebMessageReceivedEventArgs) {
		if message == popupMinimizeMessage {
			_, _, _ = procPostMessageW.Call(uintptr(hwnd), wmMinimize, 0, 0)
		}
	}
	chromium.ProcessFailedCallback = func(_ *edge.ICoreWebView2, args *edge.ICoreWebView2ProcessFailedEventArgs) {
		kind, kindErr := args.GetProcessFailedKind()
		if kindErr != nil {
			log.Printf("[WARN] mattermost popup webview2 process failed: %v", kindErr)
			return
		}
		log.Printf("[WARN] mattermost popup webview2 process failed: kind=%d", kind)
		if kind == edge.COREWEBVIEW2_PROCESS_FAILED_KIND_BROWSER_PROCESS_EXITED {
			p.teardownWebViewOnUIThread()
			if !p.destroyed {
				_, _, _ = procDestroyWindow.Call(uintptr(hwnd))
			}
		}
	}

	embeddedOK, panicErr := embedPopupChromium(chromium, uintptr(hwnd))
	if !embeddedOK || embedErr != nil || panicErr != nil || chromium.GetController() == nil || p.isClosed() || sess.closing.Load() {
		p.teardownWebViewOnUIThread()
		if !p.destroyed {
			_, _, _ = procDestroyWindow.Call(uintptr(hwnd))
		}
		closed := p.isClosed() || sess.closing.Load()

		var finalErr error
		switch {
		case closed:
			finalErr = errPopupClosed
		case embedErr != nil:
			finalErr = embedErr
		case panicErr != nil:
			finalErr = panicErr
		default:
			finalErr = errors.New("failed to initialize WebView2 controller")
		}
		finishInit(finalErr)
		return
	}

	chromium.Init(popupEscapeInitScript)
	p.embedded = true
	notifiedOpen = true
	p.notifyStateChange(true)
	finishInit(nil)

	// Drain any URL queued before initialization finished.
	_, _, _ = procPostMessageW.Call(uintptr(hwnd), wmOpenURL, 0, 0)

	var m winMsg
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}

	p.teardownWebViewOnUIThread()
}

func (p *winWebViewPopup) prepareUserDataDir() (string, error) {
	base := strings.TrimSpace(p.dataDir)
	if base == "" {
		base = "data"
	}
	userDataDir := filepath.Join(base, "webview2-mm")
	if abs, err := filepath.Abs(userDataDir); err == nil {
		userDataDir = abs
	}
	if err := os.MkdirAll(userDataDir, 0o700); err != nil {
		return "", fmt.Errorf("create webview2 user data dir %s: %w", userDataDir, err)
	}
	return userDataDir, nil
}

func (p *winWebViewPopup) syncBoundsToMainWindow(hwnd windows.Handle) {
	mainHWND := findMainWindowHWND(hwnd)
	if mainHWND == 0 {
		if isIconic(hwnd) {
			_, _, _ = procShowWindow.Call(uintptr(hwnd), swRestore)
		} else {
			_, _, _ = procShowWindow.Call(uintptr(hwnd), swShow)
		}
		return
	}

	if isZoomed(mainHWND) {
		var mainRect winRect
		hasRect := getWindowRect(mainHWND, &mainRect) && isUsableWindowRect(mainRect)
		if !hasRect {
			mainRect, hasRect = getWindowNormalRect(mainHWND)
			hasRect = hasRect && isUsableWindowRect(mainRect)
		}
		var popupRect winRect
		alreadyMatchedMaximized := !isIconic(hwnd) && isZoomed(hwnd) &&
			hasRect && getWindowRect(hwnd, &popupRect) && popupRect == mainRect
		if !alreadyMatchedMaximized {
			if isIconic(hwnd) || isZoomed(hwnd) {
				_, _, _ = procShowWindow.Call(uintptr(hwnd), swRestore)
			}
			if hasRect {
				w := mainRect.Right - mainRect.Left
				h := mainRect.Bottom - mainRect.Top
				_, _, _ = procSetWindowPos.Call(
					uintptr(hwnd),
					0,
					uintptr(mainRect.Left),
					uintptr(mainRect.Top),
					uintptr(w),
					uintptr(h),
					swpNoZOrder|swpNoActivate,
				)
			}
		}
		_, _, _ = procShowWindow.Call(uintptr(hwnd), swShowMaximized)
		return
	}

	var targetRect winRect
	hasTarget := false
	if !isIconic(mainHWND) {
		if getWindowRect(mainHWND, &targetRect) && isUsableWindowRect(targetRect) {
			hasTarget = true
		}
	}
	if !hasTarget {
		if normalRect, ok := getWindowNormalRect(mainHWND); ok && isUsableWindowRect(normalRect) {
			targetRect = normalRect
			hasTarget = true
		}
	}

	if hasTarget {
		if isIconic(hwnd) || isZoomed(hwnd) {
			_, _, _ = procShowWindow.Call(uintptr(hwnd), swRestore)
		}
		w := targetRect.Right - targetRect.Left
		h := targetRect.Bottom - targetRect.Top
		_, _, _ = procSetWindowPos.Call(
			uintptr(hwnd),
			0, // HWND_TOP
			uintptr(targetRect.Left),
			uintptr(targetRect.Top),
			uintptr(w),
			uintptr(h),
			swpShowWindow,
		)
		return
	}

	if isIconic(hwnd) {
		_, _, _ = procShowWindow.Call(uintptr(hwnd), swRestore)
	} else {
		_, _, _ = procShowWindow.Call(uintptr(hwnd), swShow)
	}
}

func (p *winWebViewPopup) minimizeOnUIThread(hwnd windows.Handle) {
	if isIconic(hwnd) {
		return
	}
	mainHWND := findMainWindowHWND(hwnd)
	if mainHWND != 0 {
		if isIconic(mainHWND) {
			_, _, _ = procShowWindow.Call(uintptr(mainHWND), swRestore)
		}
		_, _, _ = procSetForegroundWindow.Call(uintptr(mainHWND))
		_, _, _ = procBringWindowToTop.Call(uintptr(mainHWND))
	}
	_, _, _ = procShowWindow.Call(uintptr(hwnd), swMinimize)
	if mainHWND != 0 {
		_, _, _ = procSetForegroundWindow.Call(uintptr(mainHWND))
	}
}

func (p *winWebViewPopup) handleOpenURLOnUIThread(hwnd windows.Handle) {
	p.mu.Lock()
	if !p.hasPending || p.closed || (p.session != nil && p.session.closing.Load()) {
		p.mu.Unlock()
		return
	}
	targetURL := p.pendingURL
	p.pendingURL = ""
	p.hasPending = false
	p.mu.Unlock()

	p.syncBoundsToMainWindow(hwnd)
	_, _, _ = procBringWindowToTop.Call(uintptr(hwnd))
	_, _, _ = procSetForegroundWindow.Call(uintptr(hwnd))

	if !p.embedded || p.chromium == nil {
		return
	}
	ctrl := p.chromium.GetController()
	if ctrl == nil {
		return
	}

	_ = p.chromium.Show()
	p.chromium.Resize()
	if wv, err := ctrl.GetCoreWebView2(); err == nil && wv != nil {
		if navErr := wv.Navigate(targetURL); navErr != nil {
			log.Printf("[WARN] mattermost popup navigate failed: %v", navErr)
		}
		wv.Release()
	} else {
		p.chromium.Navigate(targetURL)
	}
	if err := ctrl.MoveFocus(edge.COREWEBVIEW2_MOVE_FOCUS_REASON_PROGRAMMATIC); err != nil {
		log.Printf("[WARN] mattermost popup focus failed: %v", err)
	}
}

func embedPopupChromium(chromium *edge.Chromium, hwnd uintptr) (ok bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			ok = false
			err = fmt.Errorf("webview2 embed interrupted: %v", r)
		}
	}()
	return chromium.Embed(hwnd), nil
}

func computeInitialPopupWindowRect() (x, y, width, height uintptr) {
	if mainHWND := findMainWindowHWND(0); mainHWND != 0 {
		var r winRect
		if !isIconic(mainHWND) && getWindowRect(mainHWND, &r) && isUsableWindowRect(r) {
			return uintptr(r.Left), uintptr(r.Top), uintptr(r.Right - r.Left), uintptr(r.Bottom - r.Top)
		}
		if nr, ok := getWindowNormalRect(mainHWND); ok && isUsableWindowRect(nr) {
			return uintptr(nr.Left), uintptr(nr.Top), uintptr(nr.Right - nr.Left), uintptr(nr.Bottom - nr.Top)
		}
	}
	return computePopupWindowRect()
}

func computePopupWindowRect() (x, y, width, height uintptr) {
	w := int32(popupDefaultWidth)
	h := int32(popupDefaultHeight)
	screenW, _, _ := procGetSystemMetrics.Call(smCXScreen)
	screenH, _, _ := procGetSystemMetrics.Call(smCYScreen)
	if screenW == 0 || screenH == 0 {
		return cwUseDefault, cwUseDefault, uintptr(w), uintptr(h)
	}
	sw := int32(screenW)
	sh := int32(screenH)
	if sw < w {
		if sw > 680 {
			w = sw - 40
		} else {
			w = sw
		}
	}
	if sh < h {
		if sh > 540 {
			h = sh - 60
		} else {
			h = sh
		}
	}
	posX := (sw - w) / 2
	posY := (sh - h) / 2
	if posX < 0 {
		posX = 0
	}
	if posY < 0 {
		posY = 0
	}
	return uintptr(posX), uintptr(posY), uintptr(w), uintptr(h)
}
