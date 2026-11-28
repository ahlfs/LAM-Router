package webdriver

// A nested desktop is one window of the real desktop that holds a screen of
// its own. The browser draws into that screen, so the browser window is never a
// window of the operator's session. Hiding the one host window takes the whole
// thing off the desktop, and the browser keeps running: measured with a real
// click and real keystrokes while the host window was hidden.
//
// Only Linux can do this. Windows and macOS offer no second screen to draw
// into, so on those systems nestedEnviron reports an error and the caller parks
// the browser window past the edge of the desktop instead. Both answers keep
// the page visible, which is the part the sites care about; see package
// xdisplay.

import (
	"fmt"

	"lamrouter/internal/xdisplay"
)

// nestedSize is the nested screen. It must be at least the browser window, or
// the page lays itself out for a smaller viewport.
const (
	nestedWidth  = 1400
	nestedHeight = 1000
)

// nestedEnviron starts the nested screen when it is not running yet and returns
// the environment the browser needs to draw on it. An error means nesting is
// unavailable: the platform cannot nest, Xephyr is missing, or no desktop was
// found. The caller then parks the window instead.
func nestedEnviron() ([]string, error) {
	s, err := xdisplay.Start(nestedWidth, nestedHeight)
	if err != nil {
		return nil, err
	}
	return s.Environ(), nil
}

// showNestedHost puts the host window back on the desktop. Signing in happens
// in that window, so it has to be reachable while the operator types.
func showNestedHost() {
	if s := xdisplay.Current(); s != nil {
		if err := s.Show(); err != nil {
			fmt.Printf("[browser] nested window stays hidden: %v\n", err)
		}
	}
}

// hideNestedHost takes the host window off the desktop and leaves the browser
// running inside it.
func hideNestedHost() error {
	s := xdisplay.Current()
	if s == nil {
		return nil
	}
	return s.Hide()
}

// nestedRunning reports whether a nested desktop exists in this process.
func nestedRunning() bool { return xdisplay.Current() != nil }

// DisplayMode names how this machine keeps a browser off the desktop, so a log
// line or a health check can say which answer it got instead of leaving the
// operator to guess.
func DisplayMode() string {
	if s := xdisplay.Current(); s != nil {
		return s.Mode()
	}
	if OffscreenEnabled() {
		return xdisplay.ModeOffscreen
	}
	return "visible"
}

// HideNestedHost takes the nested desktop's window off the screen. Call it
// after a sign-in finished: the browser keeps running inside that window, and
// only the window that carries the nested screen leaves the desktop.
func HideNestedHost() error { return hideNestedHost() }
