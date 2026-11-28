//go:build !linux

package webdriver

// resolveDisplay reports that a desktop exists.
//
// Linux has to go looking for one, because a service usually starts without
// DISPLAY. Windows and macOS always run inside a window server when a user is
// signed in, and a browser launched there is a windowed browser by default. No
// search is needed, and searching for X sockets here would wrongly report "no
// display" — which is exactly what forces a browser to go headless.
func resolveDisplay() bool { return true }
