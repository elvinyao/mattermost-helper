//go:build !desktop

package main

import "context"

const isDesktopBuild = false

func runUI(ctx context.Context, serverURL string, _ bool, stopFn func()) error {
	return waitForSignal(ctx, serverURL, stopFn)
}
