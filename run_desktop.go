//go:build desktop

package main

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/options/windows"
	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

const isDesktopBuild = true

func runUI(opts uiOptions) error {
	if opts.Headless {
		return waitForSignal(opts.Ctx, opts.ServerURL, opts.StopFn)
	}

	redirectPage := []byte(fmt.Sprintf(
		`<!doctype html><html><head><meta charset="utf-8"><meta http-equiv="refresh" content="0;url=%s"><title>Mattermost Helper</title></head><body></body></html>`,
		html.EscapeString(opts.ServerURL),
	))

	bootstrapHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(redirectPage)
	})

	var (
		wailsMu  sync.RWMutex
		wailsCtx context.Context
		quitting atomic.Bool
		tray     trayController
	)

	getWailsCtx := func() context.Context {
		wailsMu.RLock()
		defer wailsMu.RUnlock()
		return wailsCtx
	}

	showWindow := func() {
		wctx := getWailsCtx()
		if wctx == nil {
			return
		}
		if wailsruntime.WindowIsMinimised(wctx) {
			wailsruntime.WindowUnminimise(wctx)
		}
		wailsruntime.WindowShow(wctx)
	}

	quitApp := func() {
		if !quitting.CompareAndSwap(false, true) {
			return
		}
		if tray != nil {
			tray.Stop()
		}
		if wctx := getWailsCtx(); wctx != nil {
			wailsruntime.Quit(wctx)
		} else {
			opts.StopFn()
		}
	}

	tray = newTrayController(trayCallbacks{
		OnShow: showWindow,
		OnSync: opts.SyncNow,
		OnQuit: quitApp,
	})
	if opts.SetDesktopHooks != nil {
		opts.SetDesktopHooks(showWindow, tray.IsQuiet)
	}

	refreshTray := func() {
		if opts.FetchTray == nil || !tray.Enabled() {
			return
		}
		lang, replyCount, vipCount := opts.FetchTray()
		tray.Update(lang, replyCount, vipCount)
	}

	err := wails.Run(&options.App{
		Title:     "Mattermost Helper",
		Width:     1280,
		Height:    820,
		MinWidth:  900,
		MinHeight: 600,
		AssetServer: &assetserver.Options{
			Handler: bootstrapHandler,
		},
		Windows: &windows.Options{
			Theme: windows.SystemDefault,
		},
		OnStartup: func(ctx context.Context) {
			wailsMu.Lock()
			wailsCtx = ctx
			wailsMu.Unlock()

			if !tray.Enabled() {
				return
			}
			refreshTray()
			tray.Start()

			if opts.Broadcaster != nil {
				go func() {
					subCh, unsub := opts.Broadcaster.Subscribe()
					defer unsub()
					refreshTray()
					for {
						select {
						case <-opts.Ctx.Done():
							return
						case _, ok := <-subCh:
							if !ok {
								return
							}
							// Coalesce burst events (e.g. backfill / rapid WS messages).
						drainLoop:
							for {
								select {
								case _, ok := <-subCh:
									if !ok {
										return
									}
								default:
									break drainLoop
								}
							}
							refreshTray()
						}
					}
				}()
			}
		},
		OnBeforeClose: func(ctx context.Context) bool {
			if tray.Enabled() && !quitting.Load() {
				wailsruntime.WindowHide(ctx)
				return true
			}
			return false
		},
		OnShutdown: func(_ context.Context) {
			quitting.Store(true)
			tray.Stop()
			opts.StopFn()
		},
	})
	quitting.Store(true)
	tray.Stop()
	opts.StopFn()
	return err
}
