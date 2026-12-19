//go:build !desktop

package main

const isDesktopBuild = false

func runUI(opts uiOptions) error {
	return waitForSignal(opts.Ctx, opts.ServerURL, opts.StopFn)
}
