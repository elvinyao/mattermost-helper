//go:build windows

package web

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	openURLShell32    = windows.NewLazySystemDLL("shell32.dll")
	procShellExecuteW = openURLShell32.NewProc("ShellExecuteW")
)

const swShowNormal = 1

// openExternalURLPlatform launches cleanURL via Win32 ShellExecuteW directly rather than
// cmd.exe, preventing shell metacharacter injection and %VAR% environment-variable expansion
// while supporting query strings (&), percent-encoded UTF-8 paths (%), and parentheses.
func openExternalURLPlatform(cleanURL string) error {
	verbPtr, err := windows.UTF16PtrFromString("open")
	if err != nil {
		return err
	}
	urlPtr, err := windows.UTF16PtrFromString(cleanURL)
	if err != nil {
		return err
	}
	ret, _, callErr := procShellExecuteW.Call(
		0,
		uintptr(unsafe.Pointer(verbPtr)),
		uintptr(unsafe.Pointer(urlPtr)),
		0,
		0,
		swShowNormal,
	)
	// ShellExecuteW returns an HINSTANCE > 32 on success.
	if ret <= 32 {
		if callErr != nil && callErr != windows.ERROR_SUCCESS {
			return fmt.Errorf("ShellExecuteW failed (code %d): %w", ret, callErr)
		}
		return fmt.Errorf("ShellExecuteW failed (code %d)", ret)
	}
	return nil
}
