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
	"time"
	"unsafe"

	"github.com/wailsapp/go-webview2/pkg/webview2"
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
	wmInitDone    = wmApp + 4
	sizeMinimized = 1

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
	procGetClientRect            = notifyUser32.NewProc("GetClientRect")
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
)

// popupCOMHost manages typed WebView2 COM interfaces directly via pkg/webview2 (never pkg/edge,
// whose errorCallback calls os.Exit(1) on any COM error).
type popupCOMHost struct {
	hwnd     windows.Handle
	popup    *winWebViewPopup
	initDone atomic.Bool
	initErr  error

	env        *webview2.ICoreWebView2Environment
	controller *webview2.ICoreWebView2Controller
	webview    *webview2.ICoreWebView2

	// Keep COM handler structs pinned for the lifetime of the host.
	ctrlHandler    *webview2.ICoreWebView2CreateCoreWebView2ControllerCompletedHandler
	accelHandler   *webview2.ICoreWebView2AcceleratorKeyPressedEventHandler
	msgHandler     *webview2.ICoreWebView2WebMessageReceivedEventHandler
	processHandler *webview2.ICoreWebView2ProcessFailedEventHandler

	hasAccelToken   bool
	accelToken      webview2.EventRegistrationToken
	hasMsgToken     bool
	msgToken        webview2.EventRegistrationToken
	hasProcessToken bool
	processToken    webview2.EventRegistrationToken
	closed          bool
}

func (h *popupCOMHost) QueryInterface(_, _ uintptr) uintptr { return 0 }
func (h *popupCOMHost) AddRef() uintptr                     { return 1 }
func (h *popupCOMHost) Release() uintptr                    { return 1 }

func (h *popupCOMHost) markInitDone(err error) {
	if h.initDone.CompareAndSwap(false, true) {
		h.initErr = err
		_, _, _ = procPostMessageW.Call(uintptr(h.hwnd), wmInitDone, 0, 0)
	}
}

func (h *popupCOMHost) EnvironmentCompleted(errorCode webviewloader.HRESULT, createdEnv *webviewloader.ICoreWebView2Environment) webviewloader.HRESULT {
	if int32(errorCode) < 0 || createdEnv == nil {
		h.markInitDone(fmt.Errorf("create WebView2 environment failed: 0x%08x", uint32(errorCode)))
		return 0
	}
	if h.closed {
		return 0
	}
	env := (*webview2.ICoreWebView2Environment)(unsafe.Pointer(createdEnv))
	env.AddRef()
	h.env = env
	if err := env.CreateCoreWebView2Controller(webview2.HWND(h.hwnd), h.ctrlHandler); err != nil {
		h.markInitDone(fmt.Errorf("CreateCoreWebView2Controller failed: %w", err))
	}
	return 0
}

func (h *popupCOMHost) CreateCoreWebView2ControllerCompleted(res uintptr, ctrl *webview2.ICoreWebView2Controller) uintptr {
	if int32(res) < 0 || ctrl == nil {
		h.markInitDone(fmt.Errorf("create WebView2 controller failed: 0x%08x", uint32(res)))
		return 0
	}
	if h.closed {
		_ = ctrl.Close()
		return 0
	}
	ctrl.AddRef()
	h.controller = ctrl

	wv, err := ctrl.GetCoreWebView2()
	if err != nil || wv == nil {
		h.markInitDone(fmt.Errorf("GetCoreWebView2 failed: %w", err))
		return 0
	}
	wv.AddRef()
	h.webview = wv

	if tok, err := ctrl.AddAcceleratorKeyPressed(h.accelHandler); err == nil {
		h.accelToken = tok
		h.hasAccelToken = true
	} else {
		log.Printf("[WARN] mattermost popup AddAcceleratorKeyPressed failed: %v", err)
	}
	if tok, err := wv.AddWebMessageReceived(h.msgHandler); err == nil {
		h.msgToken = tok
		h.hasMsgToken = true
	} else {
		log.Printf("[WARN] mattermost popup AddWebMessageReceived failed: %v", err)
	}
	if tok, err := wv.AddProcessFailed(h.processHandler); err == nil {
		h.processToken = tok
		h.hasProcessToken = true
	} else {
		log.Printf("[WARN] mattermost popup AddProcessFailed failed: %v", err)
	}
	if err := wv.AddScriptToExecuteOnDocumentCreated(popupEscapeInitScript, nil); err != nil {
		log.Printf("[WARN] mattermost popup AddScriptToExecuteOnDocumentCreated failed: %v", err)
	}

	h.markInitDone(nil)
	return 0
}

func (h *popupCOMHost) AcceleratorKeyPressed(_ *webview2.ICoreWebView2Controller, args *webview2.ICoreWebView2AcceleratorKeyPressedEventArgs) uintptr {
	if h.closed || args == nil {
		return 0
	}
	kind, err := args.GetKeyEventKind()
	if err != nil {
		return 0
	}
	if kind == webview2.COREWEBVIEW2_KEY_EVENT_KIND_KEY_DOWN ||
		kind == webview2.COREWEBVIEW2_KEY_EVENT_KIND_SYSTEM_KEY_DOWN {
		vkey, vErr := args.GetVirtualKey()
		status, sErr := args.GetPhysicalKeyStatus()
		if vErr == nil && sErr == nil && !status.WasKeyDown && vkey == vkEscape {
			_ = args.PutHandled(true)
			_, _, _ = procPostMessageW.Call(uintptr(h.hwnd), wmMinimize, 0, 0)
			return 0
		}
	}
	return 0
}

func (h *popupCOMHost) WebMessageReceived(_ *webview2.ICoreWebView2, args *webview2.ICoreWebView2WebMessageReceivedEventArgs) uintptr {
	if h.closed || args == nil {
		return 0
	}
	msg, err := args.TryGetWebMessageAsString()
	if err == nil && msg == popupMinimizeMessage {
		_, _, _ = procPostMessageW.Call(uintptr(h.hwnd), wmMinimize, 0, 0)
	}
	return 0
}

func (h *popupCOMHost) ProcessFailed(_ *webview2.ICoreWebView2, args *webview2.ICoreWebView2ProcessFailedEventArgs) uintptr {
	if h.closed || args == nil {
		return 0
	}
	kind, err := args.GetProcessFailedKind()
	if err != nil {
		log.Printf("[WARN] mattermost popup webview2 process failed: %v", err)
		return 0
	}
	log.Printf("[WARN] mattermost popup webview2 process failed: kind=%d", kind)
	if kind == webview2.COREWEBVIEW2_PROCESS_FAILED_KIND_BROWSER_PROCESS_EXITED {
		h.popup.teardownWebViewOnUIThread()
		if !h.popup.destroyed {
			_, _, _ = procDestroyWindow.Call(uintptr(h.hwnd))
		}
	}
	return 0
}

func putWebViewBounds(ctrl *webview2.ICoreWebView2Controller, r webview2.RECT) error {
	if ctrl == nil {
		return nil
	}
	if runtime.GOARCH == "arm64" {
		// On Windows ARM64 ABI, 16-byte RECT is passed by value across two 64-bit registers.
		words := (*[2]uintptr)(unsafe.Pointer(&r))
		hr, _, _ := ctrl.Vtbl.PutBounds.Call(
			uintptr(unsafe.Pointer(ctrl)),
			words[0],
			words[1],
		)
		if windows.Handle(hr) != windows.S_OK {
			return windows.Errno(hr)
		}
		return nil
	}
	return ctrl.PutBounds(r)
}

func (h *popupCOMHost) Resize() {
	if h == nil || h.closed || h.controller == nil || h.hwnd == 0 {
		return
	}
	var cr winRect
	ret, _, _ := procGetClientRect.Call(uintptr(h.hwnd), uintptr(unsafe.Pointer(&cr)))
	if ret == 0 {
		return
	}
	bounds := webview2.RECT{
		Left:   cr.Left,
		Top:    cr.Top,
		Right:  cr.Right,
		Bottom: cr.Bottom,
	}
	if err := putWebViewBounds(h.controller, bounds); err != nil {
		log.Printf("[WARN] mattermost popup PutBounds failed: %v", err)
	}
}

func (h *popupCOMHost) CloseAndRelease() {
	if h == nil || h.closed {
		return
	}
	h.closed = true

	if h.webview != nil {
		if h.hasMsgToken {
			_ = h.webview.RemoveWebMessageReceived(h.msgToken)
			h.hasMsgToken = false
		}
		if h.hasProcessToken {
			_ = h.webview.RemoveProcessFailed(h.processToken)
			h.hasProcessToken = false
		}
		h.webview.Vtbl.CallRelease(unsafe.Pointer(h.webview))
		h.webview = nil
	}
	if h.controller != nil {
		if h.hasAccelToken {
			_ = h.controller.RemoveAcceleratorKeyPressed(h.accelToken)
			h.hasAccelToken = false
		}
		if err := h.controller.Close(); err != nil {
			log.Printf("[WARN] mattermost popup controller.Close failed: %v", err)
		}
		h.controller.Vtbl.CallRelease(unsafe.Pointer(h.controller))
		h.controller = nil
	}
	if h.env != nil {
		h.env.Vtbl.CallRelease(unsafe.Pointer(h.env))
		h.env = nil
	}
}

type winWebViewPopup struct {
	dataDir string
	mgr     *popupSessionManager

	// Owned strictly by the OS-locked popup UI thread.
	host      *popupCOMHost
	embedded  bool
	destroyed bool
}

func newReusableWindowOpener(dataDir string, onStateChange func(open bool)) reusableWindowOpener {
	p := &winWebViewPopup{
		dataDir: dataDir,
	}
	p.mgr = newPopupSessionManager(popupSessionCallbacks{
		startThread: p.runWindowThread,
		postOpen: func(handle uintptr) {
			_, _, _ = procPostMessageW.Call(handle, wmOpenURL, 0, 0)
		},
		postClose: func(handle uintptr) {
			_, _, _ = procPostMessageW.Call(handle, wmCloseApp, 0, 0)
		},
		onStateChange: onStateChange,
		closeTimeout:  3 * time.Second,
	})
	return p
}

func (p *winWebViewPopup) Open(rawURL string) error { return p.mgr.Open(rawURL) }
func (p *winWebViewPopup) ForceClose() error        { return p.mgr.ForceClose() }
func (p *winWebViewPopup) IsOpen() bool             { return p.mgr.IsOpen() }
func (p *winWebViewPopup) Close()                   { p.mgr.Close() }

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
			if wParam != sizeMinimized && p.embedded && p.host != nil {
				p.host.Resize()
			}
			return 0
		case wmMove, wmMoving:
			if p.embedded && p.host != nil && p.host.controller != nil {
				_ = p.host.controller.NotifyParentWindowPositionChanged()
			}
		case wmSetFocus:
			if p.embedded && p.host != nil && p.host.controller != nil {
				_ = p.host.controller.MoveFocus(webview2.COREWEBVIEW2_MOVE_FOCUS_REASON_PROGRAMMATIC)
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
		case wmInitDone:
			return 0
		}
	}
	ret, _, _ := procDefWindowProcW.Call(uintptr(hwnd), uintptr(msg), wParam, lParam)
	return ret
}

func (p *winWebViewPopup) teardownWebViewOnUIThread() {
	p.embedded = false
	if p.host != nil {
		p.host.CloseAndRelease()
		p.host = nil
	}
}

func (p *winWebViewPopup) runWindowThread(sess *popupSession) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	notifiedOpen := false
	defer func() {
		p.mgr.finishSession(sess, notifiedOpen)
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

	userDataDir, err := p.prepareUserDataDir()
	if err != nil {
		finishInit(err)
		return
	}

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
	p.host = nil

	popupInstances.Store(hwnd, p)
	defer popupInstances.Delete(hwnd)

	if !p.mgr.publishHandle(sess, uintptr(hwnd)) {
		_, _, _ = procDestroyWindow.Call(uintptr(hwnd))
		finishInit(errPopupClosed)
		return
	}

	host := &popupCOMHost{
		hwnd:  hwnd,
		popup: p,
	}
	host.ctrlHandler = webview2.NewICoreWebView2CreateCoreWebView2ControllerCompletedHandler(host)
	host.accelHandler = webview2.NewICoreWebView2AcceleratorKeyPressedEventHandler(host)
	host.msgHandler = webview2.NewICoreWebView2WebMessageReceivedEventHandler(host)
	host.processHandler = webview2.NewICoreWebView2ProcessFailedEventHandler(host)
	p.host = host

	if envErr := webviewloader.CreateCoreWebView2EnvironmentWithOptions(
		host,
		webviewloader.WithUserDataFolder(userDataDir),
	); envErr != nil {
		p.teardownWebViewOnUIThread()
		_, _, _ = procDestroyWindow.Call(uintptr(hwnd))
		finishInit(fmt.Errorf("CreateCoreWebView2EnvironmentWithOptions failed: %w", envErr))
		return
	}

	// Pump Win32 messages until async WebView2 environment + controller creation completes.
	var m winMsg
	for !host.initDone.Load() {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}

	if host.initErr != nil || host.controller == nil || host.webview == nil || p.mgr.isClosed() || sess.closing.Load() {
		p.teardownWebViewOnUIThread()
		if !p.destroyed {
			_, _, _ = procDestroyWindow.Call(uintptr(hwnd))
		}
		var finalErr error
		switch {
		case p.mgr.isClosed() || sess.closing.Load():
			finalErr = errPopupClosed
		case host.initErr != nil:
			finalErr = host.initErr
		default:
			finalErr = errors.New("failed to initialize WebView2 controller")
		}
		finishInit(finalErr)
		return
	}

	p.embedded = true
	notifiedOpen = true
	p.mgr.notifyOpen()
	finishInit(nil)

	// Drain any URL queued before initialization finished.
	_, _, _ = procPostMessageW.Call(uintptr(hwnd), wmOpenURL, 0, 0)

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
		} else if !isWindowVisible(mainHWND) {
			_, _, _ = procShowWindow.Call(uintptr(mainHWND), swShow)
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
	targetURL, ok := p.mgr.takePendingURL()
	if !ok {
		return
	}

	p.syncBoundsToMainWindow(hwnd)
	_, _, _ = procBringWindowToTop.Call(uintptr(hwnd))
	_, _, _ = procSetForegroundWindow.Call(uintptr(hwnd))

	if !p.embedded || p.host == nil || p.host.controller == nil || p.host.webview == nil {
		return
	}

	if err := p.host.controller.PutIsVisible(true); err != nil {
		log.Printf("[WARN] mattermost popup PutIsVisible failed: %v", err)
	}
	p.host.Resize()
	if navErr := p.host.webview.Navigate(targetURL); navErr != nil {
		log.Printf("[WARN] mattermost popup navigate failed: %v", navErr)
	}
	if err := p.host.controller.MoveFocus(webview2.COREWEBVIEW2_MOVE_FOCUS_REASON_PROGRAMMATIC); err != nil {
		log.Printf("[WARN] mattermost popup focus failed: %v", err)
	}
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
