// Package xdisplay keeps a browser window off the operator's desktop without
// closing the browser.
//
// The browser cannot simply be closed, and that is the whole reason this
// package exists. A site that signs a browser in keeps that session alive only
// while the browser process runs. Closing the process ends the sign-in.
//
// Hiding is not a workaround either. A minimised or unmapped window reports
// visibilityState "hidden", and the pages this router drives behave differently
// for a hidden page: the composer stops accepting input and a submitted prompt
// never produces a reply.
//
// Each platform answers the question its own way, and the answer is allowed to
// be "not possible":
//
//   - Linux with a desktop: a nested X server (Xephyr) draws a screen of its
//     own inside one window of the real desktop. The browser runs on that
//     screen. Iconifying the single host window takes the browser off the
//     desktop while the nested screen keeps reporting visible.
//   - Windows and macOS: there is no nested screen to draw into. Start returns
//     ErrUnsupported and the caller parks the browser window past the edge of
//     the desktop instead. That keeps the page visible, because only its
//     position changed.
//
// A caller asks Start for a display, uses it when err is nil, and falls back to
// parking the window when it is not.
package xdisplay

import "errors"

// ErrUnsupported reports that this platform cannot nest a display, so the
// caller must fall back to moving the window off the desktop.
var ErrUnsupported = errors.New("xdisplay: nesting is not available on this platform")

// Mode names how the browser is kept off the desktop. It is reported in logs
// and by the health endpoint, so an operator can see which answer this machine
// gave.
const (
	// ModeNested means the browser draws into a screen of its own.
	ModeNested = "nested"
	// ModeOffscreen means the browser window is parked past the desktop edge.
	ModeOffscreen = "offscreen"
)
