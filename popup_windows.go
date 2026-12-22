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
	"time"
	"unsafe"

	"github.com/wailsapp/go-webview2/pkg/edge"
	"github.com/wailsapp/go-webview2/webviewloader"
	"golang.org/x/sys/windows"
)

const (
	popupClassName = "MMHelperMattermostPopup"
	popupTitle     = "Mattermost"

	popupDefaultWidth  = 1200
	popupDefaultHeight = 820

	coinitApartmentThreaded = 0x2

	csVRedraw = 0x0001
	csHRedraw = 0x0002

	wsOverlappedWindow = 0x00CF0000
	cwUseDefault       = 0x80000000

	swHide    = 0
	swShow    = 5
	swRestore = 9

	smCXScreen = 0
	smCYScreen = 1

	idcArrow    = 32512
	colorWindow = 5

	wmMove        = 0x0003
	wmSize        = 0x0005
	wmSetFocus    = 0x0007
	wmClose       = 0x0010
	wmMoving      = 0x0216
	wmApp         = 0x8000
	wmOpenURL     = wmApp + 1
	wmCloseApp    = wmApp + 2
	sizeMinimized = 1
)

var (
	popupOle32 = windows.NewLazySystemDLL("ole32.dll")

	procCoInitializeEx      = popupOle32.NewProc("CoInitializeEx")
	procCoUninitialize      = popupOle32.NewProc("CoUninitialize")
	procShowWindow          = notifyUser32.NewProc("ShowWindow")
	procIsIconic            = notifyUser32.NewProc("IsIconic")
	procSetForegroundWindow = notifyUser32.NewProc("SetForegroundWindow")
	procBringWindowToTop    = notifyUser32.NewProc("BringWindowToTop")
	procLoadCursorW         = notifyUser32.NewProc("LoadCursorW")

	popupClassOnce  sync.Once
	popupClassPtr   *uint16
	popupClassErr   error
	popupWndProcPtr uintptr
	popupInstances  sync.Map // map[windows.Handle]*winWebViewPopup

	errPopupClosed = errors.New("mattermost window is closed")
)

type popupSession struct {
	readyCh chan struct{}
	doneCh  chan struct{}
	initErr error
}

type winWebViewPopup struct {
	dataDir string

	mu         sync.Mutex
	closed     bool
	hwnd       windows.Handle
	pendingURL string
	hasPending bool
	session    *popupSession

	// Owned strictly by the OS-locked popup UI thread.
	chromium  *edge.Chromium
	embedded  bool
	destroyed bool
}

func newReusableWindowOpener(dataDir string) reusableWindowOpener {
	return &winWebViewPopup{
		dataDir: dataDir,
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
		case wmClose:
			// Hide instead of destroying so reopening is instant and keeps the live Mattermost session alive.
			if p.embedded && p.chromium != nil && p.chromium.GetController() != nil {
				_ = p.chromium.Hide()
			}
			_, _, _ = procShowWindow.Call(uintptr(hwnd), swHide)
			return 0
		case wmOpenURL:
			p.handleOpenURLOnUIThread(hwnd)
			return 0
		case wmCloseApp:
			if p.chromium != nil {
				p.chromium.ShuttingDown()
			}
			ret, _, _ := procDestroyWindow.Call(uintptr(hwnd))
			if ret == 0 {
				_, _, _ = procPostQuitMessage.Call(0)
			}
			return 0
		case wmDestroy:
			p.destroyed = true
			if p.chromium != nil {
				p.chromium.ShuttingDown()
			}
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

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return errPopupClosed
	}
	p.pendingURL = targetURL
	p.hasPending = true
	sess := p.session
	if sess == nil {
		sess = &popupSession{
			readyCh: make(chan struct{}),
			doneCh:  make(chan struct{}),
		}
		p.session = sess
		go p.runWindowThread(sess)
	}
	p.mu.Unlock()

	<-sess.readyCh
	if sess.initErr != nil {
		return sess.initErr
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return errPopupClosed
	}
	if p.session != sess || p.hwnd == 0 {
		p.mu.Unlock()
		return errors.New("mattermost window is unavailable")
	}
	hwnd := p.hwnd
	p.mu.Unlock()

	_, _, _ = procPostMessageW.Call(uintptr(hwnd), wmOpenURL, 0, 0)
	return nil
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
	p.mu.Unlock()

	if sess == nil {
		return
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
	}
	p.hwnd = 0
}

func (p *winWebViewPopup) runWindowThread(sess *popupSession) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(sess.doneCh)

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
		p.mu.Lock()
		p.clearSessionLocked(sess)
		p.mu.Unlock()
		finishInit(err)
		return
	}

	// Verify WebView2 Runtime availability before invoking edge.Chromium.Embed
	// (which terminates the process on loader/version errors).
	if _, err := webviewloader.GetAvailableCoreWebView2BrowserVersionString(""); err != nil {
		p.mu.Lock()
		p.clearSessionLocked(sess)
		p.mu.Unlock()
		finishInit(fmt.Errorf("webview2 runtime unavailable: %w", err))
		return
	}

	hr, _, _ := procCoInitializeEx.Call(0, coinitApartmentThreaded)
	if int32(hr) < 0 {
		p.mu.Lock()
		p.clearSessionLocked(sess)
		p.mu.Unlock()
		finishInit(fmt.Errorf("CoInitializeEx(STA) failed: 0x%08x", uint32(hr)))
		return
	}
	defer procCoUninitialize.Call()

	hInstRaw, _, _ := procGetModuleHandleW.Call(0)
	hInst := windows.Handle(hInstRaw)

	classNamePtr, err := registerPopupWindowClass(hInst)
	if err != nil {
		p.mu.Lock()
		p.clearSessionLocked(sess)
		p.mu.Unlock()
		finishInit(err)
		return
	}

	titlePtr, err := windows.UTF16PtrFromString(popupTitle)
	if err != nil {
		p.mu.Lock()
		p.clearSessionLocked(sess)
		p.mu.Unlock()
		finishInit(fmt.Errorf("encode popup window title: %w", err))
		return
	}

	x, y, width, height := computePopupWindowRect()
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
		p.mu.Lock()
		p.clearSessionLocked(sess)
		p.mu.Unlock()
		finishInit(fmt.Errorf("CreateWindowExW failed: %w", createErr))
		return
	}
	hwnd := windows.Handle(hwndRaw)

	p.embedded = false
	p.destroyed = false
	p.chromium = nil

	popupInstances.Store(hwnd, p)
	defer popupInstances.Delete(hwnd)

	// Publish hwnd before Embed so Close() can always signal wmCloseApp cleanly.
	p.mu.Lock()
	if p.closed {
		p.clearSessionLocked(sess)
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
	chromium.ProcessFailedCallback = func(_ *edge.ICoreWebView2, args *edge.ICoreWebView2ProcessFailedEventArgs) {
		kind, kindErr := args.GetProcessFailedKind()
		if kindErr != nil {
			log.Printf("[WARN] mattermost popup webview2 process failed: %v", kindErr)
			return
		}
		log.Printf("[WARN] mattermost popup webview2 process failed: kind=%d", kind)
		if kind == edge.COREWEBVIEW2_PROCESS_FAILED_KIND_BROWSER_PROCESS_EXITED {
			if p.chromium != nil {
				p.chromium.ShuttingDown()
			}
			if !p.destroyed {
				_, _, _ = procDestroyWindow.Call(uintptr(hwnd))
			}
		}
	}

	embeddedOK, panicErr := embedPopupChromium(chromium, uintptr(hwnd))
	if !embeddedOK || embedErr != nil || panicErr != nil || chromium.GetController() == nil || p.isClosed() {
		chromium.ShuttingDown()
		p.chromium = nil
		if !p.destroyed {
			_, _, _ = procDestroyWindow.Call(uintptr(hwnd))
		}
		p.mu.Lock()
		closed := p.closed
		p.clearSessionLocked(sess)
		p.mu.Unlock()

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

	p.embedded = true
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

	p.embedded = false
	if p.chromium != nil {
		p.chromium.ShuttingDown()
		p.chromium = nil
	}
	p.mu.Lock()
	p.clearSessionLocked(sess)
	p.mu.Unlock()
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

func (p *winWebViewPopup) handleOpenURLOnUIThread(hwnd windows.Handle) {
	p.mu.Lock()
	if !p.hasPending || p.closed {
		p.mu.Unlock()
		return
	}
	targetURL := p.pendingURL
	p.pendingURL = ""
	p.hasPending = false
	p.mu.Unlock()

	iconic, _, _ := procIsIconic.Call(uintptr(hwnd))
	if iconic != 0 {
		_, _, _ = procShowWindow.Call(uintptr(hwnd), swRestore)
	} else {
		_, _, _ = procShowWindow.Call(uintptr(hwnd), swShow)
	}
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
