//go:build !linux

package xdisplay

// Server is empty on this platform: the operating system offers no second
// screen to draw into, so there is nothing to start. A caller that gets
// ErrUnsupported from Start parks the browser window past the edge of the
// desktop instead, which keeps the page visible because only its position
// changed.
//
// The type still exists so the rest of the router compiles unchanged on every
// platform it ships for.
type Server struct{}

// Start reports that nesting is unavailable here. It never returns a server.
func Start(width, height int) (*Server, error) {
	return nil, ErrUnsupported
}

// Current reports no nested display. Nothing can be adopted on a platform that
// cannot create one.
func Current() *Server { return nil }

// Environ is empty because no display exists to point a browser at.
func (s *Server) Environ() []string { return nil }

// Display is empty for the same reason.
func (s *Server) Display() string { return "" }

// Mode reports how the browser is kept off the desktop on this platform.
func (s *Server) Mode() string { return ModeOffscreen }

// Title is empty: no host window exists on a platform that cannot nest.
func (s *Server) Title() string { return "" }

// Hide is never reached: a nil Current means the caller parks the window
// instead of hiding a host window.
func (s *Server) Hide() error { return ErrUnsupported }

// Show is unreachable for the same reason.
func (s *Server) Show() error { return ErrUnsupported }

// Stop is a no-op: this platform starts nothing to stop.
func (s *Server) Stop() error { return nil }
