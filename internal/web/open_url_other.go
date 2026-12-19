//go:build !windows

package web

import (
	"os/exec"
	"runtime"
)

func buildOpenURLCmd(cleanURL string) *exec.Cmd {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", cleanURL)
	}
	return exec.Command("xdg-open", cleanURL)
}
