package main

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestPopupWindowsNoBrokenWebView2PackageOrInvalidCallbacks verifies that:
//  1. Windows desktop binaries (amd64 & arm64) NEVER link github.com/wailsapp/go-webview2/pkg/webview2
//     (whose package init() calls windows.NewCallback with 16-byte `string` args and panics before main(),
//     and whose generated COM wrappers have fatal ABI bugs).
//  2. popup_windows.go / popup_webview2_windows.go NEVER import pkg/edge (whose errorCallback calls os.Exit(1)).
//  3. Every function passed to windows.NewCallback or combridge.RegisterVTable in our Windows files uses
//     only <=8-byte scalar/pointer parameters (never string, slice, interface, or multi-word structs).
func TestPopupWindowsNoBrokenWebView2PackageOrInvalidCallbacks(t *testing.T) {
	// 1. Real dependency-graph check for both Windows desktop targets.
	for _, arch := range []string{"amd64", "arm64"} {
		cmd := exec.Command("go", "list", "-tags", "desktop,production", "-deps", ".")
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=windows", "GOARCH="+arch)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go list -tags desktop,production -deps (windows/%s) failed: %v\n%s", arch, err, string(out))
		}
		for _, line := range strings.Split(string(out), "\n") {
			pkg := strings.TrimSpace(line)
			if pkg == "github.com/wailsapp/go-webview2/pkg/webview2" {
				t.Errorf("windows/%s binary links broken package %s (panics in init() before main() on Windows)", arch, pkg)
			}
		}
	}

	// 2. AST audit of ALL *_windows.go files across the entire repository (skipping .git/bak/dist).
	var winFiles []string
	if err := filepath.WalkDir(".", func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "bak", "dist":
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(d.Name(), "_windows.go") {
			winFiles = append(winFiles, path)
		}
		return nil
	}); err != nil || len(winFiles) == 0 {
		t.Fatalf("walk *_windows.go: %v (files=%v)", err, winFiles)
	}
	fset := token.NewFileSet()
	type parsedWinFile struct {
		dir  string
		path string
		file *ast.File
	}
	funcsByDir := make(map[string]map[string]*ast.FuncDecl)
	var parsedFiles []parsedWinFile

	for _, name := range winFiles {
		f, pErr := parser.ParseFile(fset, name, nil, 0)
		if pErr != nil {
			t.Fatalf("parse %s: %v", name, pErr)
		}
		dir := filepath.Dir(name)
		if funcsByDir[dir] == nil {
			funcsByDir[dir] = make(map[string]*ast.FuncDecl)
		}
		parsedFiles = append(parsedFiles, parsedWinFile{dir: dir, path: name, file: f})

		for _, imp := range f.Imports {
			p := strings.Trim(imp.Path.Value, `"`)
			if p == "github.com/wailsapp/go-webview2/pkg/webview2" {
				t.Errorf("%s imports broken %s (init() panics on Windows)", name, p)
			}
			if p == "github.com/wailsapp/go-webview2/pkg/edge" {
				t.Errorf("%s imports %s (its errorCallback calls os.Exit(1))", name, p)
			}
		}
		for _, decl := range f.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok && fd.Recv == nil {
				funcsByDir[dir][fd.Name.Name] = fd
			}
			// Guard against re-entrant COM teardown or DestroyWindow inside ProcessFailed.
			if fd, ok := decl.(*ast.FuncDecl); ok && fd.Name.Name == "ProcessFailed" && fd.Body != nil {
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					if sel, ok := n.(*ast.SelectorExpr); ok {
						if sel.Sel.Name == "teardownWebViewOnUIThread" || sel.Sel.Name == "CloseAndRelease" {
							t.Errorf("%s: ProcessFailed must defer teardown via PostMessageW, not call %s re-entrantly", name, sel.Sel.Name)
						}
					}
					if id, ok := n.(*ast.Ident); ok && id.Name == "procDestroyWindow" {
						t.Errorf("%s: ProcessFailed must defer DestroyWindow via PostMessageW, not call it re-entrantly", name)
					}
					return true
				})
			}
			// Guard against hijacking Esc at the WebView2 accelerator level (breaks IME & modals).
			if fd, ok := decl.(*ast.FuncDecl); ok && fd.Name.Name == "AcceleratorKeyPressed" && fd.Body != nil {
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					if id, ok := n.(*ast.Ident); ok && id.Name == "vkEscape" {
						t.Errorf("%s: AcceleratorKeyPressed must not hijack vkEscape (breaks IME/modals); delegate via bubble-phase WebMessageReceived", name)
					}
					return true
				})
			}
		}
	}

	isValidWinCallbackParam := func(expr ast.Expr) bool {
		switch e := expr.(type) {
		case *ast.StarExpr:
			return true // pointer (8 bytes on 64-bit Windows)
		case *ast.Ident:
			switch e.Name {
			case "uintptr", "int8", "uint8", "byte", "int16", "uint16", "int32", "uint32", "int64", "uint64", "int", "uint":
				return true
			default:
				return false // rejects string, bool, multi-word structs, etc.
			}
		case *ast.SelectorExpr:
			switch e.Sel.Name {
			case "Handle", "HRESULT", "Pointer":
				return true
			default:
				return false
			}
		default:
			return false
		}
	}

	isValidWinCallbackResult := func(expr ast.Expr) bool {
		switch e := expr.(type) {
		case *ast.StarExpr:
			return true
		case *ast.Ident:
			switch e.Name {
			case "uintptr", "int", "uint":
				return true
			default:
				return false // Go compileCallback requires exactly one uintptr-sized non-float result
			}
		case *ast.SelectorExpr:
			return e.Sel.Name == "Handle" || e.Sel.Name == "Pointer"
		default:
			return false
		}
	}

	checkFuncType := func(callSite, label string, ft *ast.FuncType) {
		if ft == nil {
			t.Errorf("%s callback %s has nil FuncType", callSite, label)
			return
		}
		if ft.Params != nil {
			for _, field := range ft.Params.List {
				if !isValidWinCallbackParam(field.Type) {
					t.Errorf("%s callback %s has unsafe Windows callback parameter type %T (must be <=8-byte scalar/pointer, never string)", callSite, label, field.Type)
				}
			}
		}
		// Go runtime.compileCallback panics unless the callback returns exactly one uintptr-sized value.
		resultCount := 0
		var resultType ast.Expr
		if ft.Results != nil {
			for _, field := range ft.Results.List {
				n := len(field.Names)
				if n == 0 {
					n = 1
				}
				resultCount += n
				resultType = field.Type
			}
		}
		if resultCount != 1 || !isValidWinCallbackResult(resultType) {
			t.Errorf("%s callback %s must return exactly one uintptr-sized result (got count=%d type=%T)", callSite, label, resultCount, resultType)
		}
	}

	checkCallbackArg := func(dir, callSite string, arg ast.Expr) {
		switch a := arg.(type) {
		case *ast.Ident:
			fd, ok := funcsByDir[dir][a.Name]
			if !ok {
				t.Errorf("%s references unknown callback func %q in %s", callSite, a.Name, dir)
				return
			}
			checkFuncType(callSite, a.Name, fd.Type)
		case *ast.FuncLit:
			checkFuncType(callSite, "<closure>", a.Type)
		default:
			t.Errorf("%s passes unsupported callback expression %T (must be named func or func literal)", callSite, arg)
		}
	}

	callbackCount := 0
	for _, pf := range parsedFiles {
		ast.Inspect(pf.file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				// Handle generic calls like combridge.RegisterVTable[A, B](...)
				if idx, ok2 := call.Fun.(*ast.IndexListExpr); ok2 {
					sel, ok = idx.X.(*ast.SelectorExpr)
				} else if idx1, ok2 := call.Fun.(*ast.IndexExpr); ok2 {
					sel, ok = idx1.X.(*ast.SelectorExpr)
				}
			}
			if !ok {
				return true
			}
			pkgIdent, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			if pkgIdent.Name == "windows" && sel.Sel.Name == "NewCallback" && len(call.Args) == 1 {
				callbackCount++
				checkCallbackArg(pf.dir, "windows.NewCallback", call.Args[0])
			}
			if pkgIdent.Name == "combridge" && sel.Sel.Name == "RegisterVTable" && len(call.Args) >= 2 {
				for _, arg := range call.Args[1:] {
					callbackCount++
					checkCallbackArg(pf.dir, "combridge.RegisterVTable", arg)
				}
			}
			return true
		})
	}
	if callbackCount < 7 {
		t.Errorf("expected >=7 verified Windows callbacks (3 WndProc/Enum + 4 WebView2 COM handlers), found %d", callbackCount)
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
