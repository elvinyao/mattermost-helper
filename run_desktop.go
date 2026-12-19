//go:build desktop

package main

import (
	"context"
	"fmt"
	"html"
	"net/http"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/options/windows"
)

const isDesktopBuild = true

func runUI(ctx context.Context, serverURL string, headless bool, stopFn func()) error {
	if headless {
		return waitForSignal(ctx, serverURL, stopFn)
	}

	redirectPage := []byte(fmt.Sprintf(
		`<!doctype html><html><head><meta charset="utf-8"><meta http-equiv="refresh" content="0;url=%s"><title>Mattermost Helper</title></head><body></body></html>`,
		html.EscapeString(serverURL),
	))

	bootstrapHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(redirectPage)
	})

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
		OnShutdown: func(_ context.Context) {
			stopFn()
		},
	})
	stopFn()
	return err
}
