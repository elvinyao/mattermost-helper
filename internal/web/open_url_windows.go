//go:build windows

package web

import (
	"os/exec"
	"syscall"
)

func buildOpenURLCmd(cleanURL string) *exec.Cmd {
	cmd := exec.Command("cmd", "/c", "start", "", cleanURL)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd
}
