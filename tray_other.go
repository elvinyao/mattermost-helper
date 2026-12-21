//go:build !desktop || !windows

package main

type noopTray struct{}

func newTrayController(_ trayCallbacks) trayController {
	return noopTray{}
}

func (noopTray) Enabled() bool             { return false }
func (noopTray) IsQuiet() bool             { return false }
func (noopTray) Start()                    {}
func (noopTray) Update(_ string, _, _ int) {}
func (noopTray) Stop()                     {}
