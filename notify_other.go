//go:build !desktop || !windows

package main

type noopDesktopNotifier struct{}

func newDesktopNotifier(_ func()) desktopNotifier {
	return noopDesktopNotifier{}
}

func (noopDesktopNotifier) Start()               {}
func (noopDesktopNotifier) Notify(_, _ string)   {}
func (noopDesktopNotifier) Close()               {}
