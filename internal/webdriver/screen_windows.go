//go:build windows

package webdriver

import "syscall"

// GetSystemMetrics answers the size of the virtual screen, which spans every
// monitor arranged side by side. The window manager here does not pull a window
// back the way a Linux desktop does, so a window placed past that edge stays
// there.
var (
	user32               = syscall.NewLazyDLL("user32.dll")
	procGetSystemMetrics = user32.NewProc("GetSystemMetrics")
)

const (
	smXVirtualScreen  = 76 // left edge of the virtual screen
	smCxVirtualScreen = 78 // width of the virtual screen
)

// desktopRight returns the x coordinate just past the right edge of the whole
// desktop.
func desktopRight() (int, bool) {
	left, _, _ := procGetSystemMetrics.Call(uintptr(smXVirtualScreen))
	width, _, _ := procGetSystemMetrics.Call(uintptr(smCxVirtualScreen))
	if int32(width) <= 0 {
		return 0, false
	}
	return int(int32(left)) + int(int32(width)), true
}
