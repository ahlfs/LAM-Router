//go:build !linux && !windows && !darwin

package webdriver

// desktopRight reports that this platform did not say how wide its desktop is.
// The caller falls back to a fixed distance past any plausible screen.
func desktopRight() (int, bool) { return 0, false }
