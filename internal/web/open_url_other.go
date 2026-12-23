//go:build !windows

package web

import (
	"os/exec"
	"runtime"
)

func openExternalURLPlatform(cleanURL string) error {
	var cmd *exec.Cmd
	if runtime.GOOS == "darwin" {
		cmd = exec.Command("open", cleanURL)
	} else {
		cmd = exec.Command("xdg-open", cleanURL)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}
