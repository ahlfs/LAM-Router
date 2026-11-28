//go:build linux

package xdisplay

import (
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

// IconicState is the value ICCCM uses to ask a window manager to iconify a
// window.
const iconicState = 3

// titlePrefix names the window a nested desktop lives in. The display number is
// appended, because a window title is also how a server left behind by an
// earlier process is found again: Xephyr publishes no process id. Without the
// number, a test run and a live router find each other's windows and hide the
// wrong one.
const titlePrefix = "LAM-Router browser"

// hostTitleFor names the host window of one nested display.
func hostTitleFor(display string) string { return titlePrefix + " " + display }

// displayFromTitle reads the display a window title names. It reports false for
// a window that belongs to something else.
func displayFromTitle(title string) (string, bool) {
	rest, ok := strings.CutPrefix(title, titlePrefix+" ")
	if !ok {
		return "", false
	}
	rest = strings.TrimSpace(rest)
	if !strings.HasPrefix(rest, ":") {
		return "", false
	}
	return rest, true
}

// Server is one running Xephyr process and the nested display it serves.
type Server struct {
	cmd     *exec.Cmd
	display string
	title   string
	pid     int
	host    xproto.Window // client window of the Xephyr host, on the real desktop
	root    xproto.Window // root window of the real desktop
	conn    *xgb.Conn     // connection to the real desktop
	mu      sync.Mutex
}

var (
	currentMu sync.Mutex
	current   *Server
)

// Current returns the nested server this process knows about. A router that
// restarted keeps no memory of the server it started, so a server left running
// by an earlier process is adopted by finding its window on the desktop.
func Current() *Server {
	currentMu.Lock()
	defer currentMu.Unlock()
	if current != nil && current.alive() {
		return current
	}
	if s := adopt(); s != nil {
		current = s
		return s
	}
	return nil
}

// statePath names the file that records which nested display this machine is
// running.
//
// Adoption reads it so a router that restarts returns to the same screen
// instead of guessing among whatever nested windows the desktop happens to
// hold. LAMROUTER_NESTED_STATE moves it, which is how tests keep their own
// record instead of overwriting the router's.
func statePath() string {
	if p := strings.TrimSpace(os.Getenv("LAMROUTER_NESTED_STATE")); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".lam-router", "nested-display")
}

// writeState records the display a server was started on.
func writeState(display string) {
	path := statePath()
	if path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	_ = os.WriteFile(path, []byte(display+"\n"), 0o600)
}

// readState returns the recorded display, or an empty string when nothing was
// recorded.
func readState() string {
	path := statePath()
	if path == "" {
		return ""
	}
	blob, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(blob))
}

// adopt looks for a host window an earlier router left behind.
func adopt() *Server {
	host := resolveHostDisplay()
	if host == "" {
		return nil
	}
	conn, err := xgb.NewConnDisplay(host)
	if err != nil {
		return nil
	}
	setup := xproto.Setup(conn)
	if len(setup.Roots) == 0 {
		conn.Close()
		return nil
	}
	root := setup.Roots[0].Root

	// findWindow returns the first host window whose display is live. When want
	// is set, only that display is accepted.
	findWindow := func(want string) (xproto.Window, string) {
		var found xproto.Window
		var foundDisplay string
		_ = walkWindows(conn, root, 0, func(w xproto.Window) bool {
			if !strings.EqualFold(windowClass(conn, w), "Xephyr") {
				return false
			}
			display, ok := displayFromTitle(windowTitle(conn, w))
			// A window whose display has no live socket belongs to a server
			// that already exited; adopting it would hide a dead window.
			if !ok || !displayLive(display) {
				return false
			}
			if want != "" && display != want {
				return false
			}
			found, foundDisplay = w, display
			return true
		})
		return found, foundDisplay
	}

	var window xproto.Window
	var display string
	if recorded := readState(); recorded != "" {
		window, display = findWindow(recorded)
	}
	if window == 0 {
		// No usable record: take whatever live nested screen exists. This is
		// the case on a machine that predates the record, or after the record
		// was lost. A process that keeps its own record — a test run — skips
		// this, because for it "no record" means "nothing of mine is
		// running", and adopting a stranger's screen would hide the wrong
		// window.
		if strings.TrimSpace(os.Getenv("LAMROUTER_NESTED_STATE")) == "" {
			window, display = findWindow("")
		}
	}
	if window == 0 {
		conn.Close()
		return nil
	}
	return &Server{
		display: display,
		title:   hostTitleFor(display),
		pid:     -1,
		host:    window,
		root:    root,
		conn:    conn,
	}
}

// Start brings up a nested server on the first free display and returns it.
// A server that is already running is reused.
func Start(width, height int) (*Server, error) {
	currentMu.Lock()
	defer currentMu.Unlock()
	if current != nil && current.alive() {
		return current, nil
	}

	// A server left behind by an earlier process is adopted instead of a second
	// one being started. The browser drawing into that screen is the one holding
	// the signed-in session, and a second screen would leak a process on every
	// router restart.
	if s := adopt(); s != nil {
		current = s
		return s, nil
	}

	hostDisplay := resolveHostDisplay()
	if hostDisplay == "" {
		return nil, fmt.Errorf("xdisplay: no desktop display to nest inside")
	}

	bin, err := exec.LookPath("Xephyr")
	if err != nil {
		return nil, fmt.Errorf("xdisplay: Xephyr not found: %w", err)
	}

	display, err := freeDisplay(hostDisplay)
	if err != nil {
		return nil, err
	}

	title := hostTitleFor(display)
	cmd, err := launchNested(bin, display, title, width, height)
	if err != nil {
		return nil, err
	}
	cmd.Env = append(os.Environ(), "DISPLAY="+hostDisplay)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("xdisplay: start Xephyr: %w", err)
	}

	s := &Server{cmd: cmd, display: display, title: title, pid: cmd.Process.Pid}
	if err := s.waitReady(15 * time.Second); err != nil {
		if pid := findNestedPID(display); pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		return nil, err
	}
	// The pid recorded above belongs to the setsid wrapper when the server was
	// double-forked, so the real one is read back from the process table.
	if pid := findNestedPID(display); pid > 0 {
		s.pid = pid
	}
	if err := s.connectHost(hostDisplay); err != nil {
		_ = cmd.Process.Kill()
		return nil, err
	}
	writeState(display)
	current = s
	return s, nil
}

// launchNested builds the Xephyr command.
//
// setsid --fork is used when it exists, so the nested server is double-forked
// and its parent becomes init. Without that, pm2's restart kills the whole
// process tree: the screen would die, the browser drawing into it would die
// with it, and the sign-in held by that browser would be lost. Measured: a
// server started as a plain child does not survive `pm2 restart`.
func launchNested(bin, display, title string, width, height int) (*exec.Cmd, error) {
	argv := []string{
		display,
		"-screen", fmt.Sprintf("%dx%d", width, height),
		"-title", title,
		"-noreset",
		"-nolisten", "tcp",
	}
	if setsid, err := exec.LookPath("setsid"); err == nil {
		return exec.Command(setsid, append([]string{"--fork", bin}, argv...)...), nil
	}
	cmd := exec.Command(bin, argv...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd, nil
}

// findNestedPID returns the Xephyr process serving a display, or zero.
//
// A server started through setsid --fork is not the child this process started,
// so its pid has to be read back from the process table. The display name is
// what identifies it: each server is given a distinct one.
func findNestedPID(display string) int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		blob, err := os.ReadFile("/proc/" + entry.Name() + "/cmdline")
		if err != nil {
			continue
		}
		args := strings.Fields(strings.ReplaceAll(string(blob), "\x00", " "))
		if len(args) == 0 || !strings.Contains(filepath.Base(args[0]), "Xephyr") {
			continue
		}
		for _, arg := range args[1:] {
			if arg == display {
				return pid
			}
		}
	}
	return 0
}

// Environ is the environment a browser needs to draw on this display. Handing
// it to the launcher as DISPLAY is what keeps the browser off the real
// desktop; there is no flag for it.
func (s *Server) Environ() []string { return []string{"DISPLAY=" + s.display} }

// Display is the value to hand a browser as DISPLAY.
func (s *Server) Display() string { return s.display }

// Mode reports how the browser is kept off the desktop on this machine.
func (s *Server) Mode() string { return ModeNested }

// Title is the window title this server gives its host window. It carries the
// display number, so a test or a later process can tell one nested screen from
// another instead of hiding the wrong window.
func (s *Server) Title() string { return s.title }

// PID is the Xephyr process id.
func (s *Server) PID() int { return s.pid }

// alive reports whether the nested display still answers. The Xephyr process is
// not this process's child when it was started through setsid --fork, so the
// display itself is what is asked.
func (s *Server) alive() bool {
	if s == nil || s.display == "" {
		return false
	}
	return displayLive(s.display)
}

// waitReady waits until the nested display accepts connections.
func (s *Server) waitReady(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	socket := "/tmp/.X11-unix/X" + s.display[1:]
	for time.Now().Before(deadline) {
		if _, err := os.Stat(socket); err == nil {
			conn, err := xgb.NewConnDisplay(s.display)
			if err == nil {
				conn.Close()
				return nil
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("xdisplay: nested display %s did not come up", s.display)
}

// connectHost connects to the real desktop, which manages the host window.
func (s *Server) connectHost(display string) error {
	conn, err := xgb.NewConnDisplay(display)
	if err != nil {
		return fmt.Errorf("xdisplay: connect to %s: %w", display, err)
	}
	s.conn = conn
	setup := xproto.Setup(conn)
	if len(setup.Roots) == 0 {
		return fmt.Errorf("xdisplay: %s reported no root window", display)
	}
	s.root = setup.Roots[0].Root
	return nil
}

// hostWindow finds the top-level window that belongs to the Xephyr process.
// A window manager reparents the client window into a frame, so the tree is
// walked and every candidate is matched by the _NET_WM_PID property.
func (s *Server) hostWindow() (xproto.Window, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.findHostLocked()
}

// findHostLocked looks the host window up once and caches it. Xephyr creates
// its window a moment after the display answers, so the lookup waits.
func (s *Server) findHostLocked() (xproto.Window, error) {
	if s.host != 0 {
		return s.host, nil
	}
	if s.conn == nil {
		return 0, fmt.Errorf("xdisplay: not connected to the desktop")
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var found xproto.Window
		_ = walkWindows(s.conn, s.root, 0, func(w xproto.Window) bool {
			// Xephyr publishes no _NET_WM_PID, and the frame the window
			// manager draws around the window carries the frame process id
			// instead. The window is recognised by the class it announces and
			// by the display this server gave it in the title.
			if !strings.EqualFold(windowClass(s.conn, w), "Xephyr") {
				return false
			}
			if windowTitle(s.conn, w) != s.title {
				return false
			}
			found = w
			return true
		})
		if found != 0 {
			s.host = found
			return found, nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return 0, fmt.Errorf("xdisplay: host window not found on %s", s.display)
}

// walkWindows visits a window tree depth first. A matching window stops it.
func walkWindows(conn *xgb.Conn, parent xproto.Window, depth int, visit func(xproto.Window) bool) bool {
	if depth > 4 {
		return false
	}
	tree, err := xproto.QueryTree(conn, parent).Reply()
	if err != nil {
		return false
	}
	for _, child := range tree.Children {
		if visit(child) {
			return true
		}
		if walkWindows(conn, child, depth+1, visit) {
			return true
		}
	}
	return false
}

// Hide iconifies the host window, so the nested screen leaves the desktop.
// The browser keeps running: only the host window changes state.
func (s *Server) Hide() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	win, err := s.findHostLocked()
	if err != nil {
		return err
	}
	if s.conn == nil {
		return fmt.Errorf("xdisplay: not connected to the desktop")
	}
	atom, err := internAtom(s.conn, "WM_CHANGE_STATE")
	if err != nil {
		return err
	}
	// The event is built by hand: the generated union writes its data through
	// a fixed-length byte array, and a hand-built 32-byte event is clearer.
	ev := make([]byte, 32)
	ev[0] = 33 // ClientMessage
	ev[1] = 32 // format
	xgb.Put32(ev[4:], uint32(win))
	xgb.Put32(ev[8:], uint32(atom))
	xgb.Put32(ev[12:], iconicState)
	mask := uint32(xproto.EventMaskSubstructureRedirect | xproto.EventMaskSubstructureNotify)
	// SendEvent answers with no reply, so there is nothing to check. Sync
	// makes the request leave the buffer and surfaces a dead connection.
	xproto.SendEvent(s.conn, false, s.root, mask, string(ev))
	s.conn.Sync()
	return nil
}

// Show maps the host window again, which is what the operator needs while
// signing in.
func (s *Server) Show() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	win, err := s.findHostLocked()
	if err != nil {
		return err
	}
	// Mapping alone does not clear the hidden flag a window manager keeps for
	// an iconified window. The desktop is asked to make the window active
	// instead, which is how a task bar restores it; source 2 marks the request
	// as coming from a pager rather than from the window itself.
	atom, err := internAtom(s.conn, "_NET_ACTIVE_WINDOW")
	if err != nil {
		return err
	}
	ev := make([]byte, 32)
	ev[0] = 33 // ClientMessage
	ev[1] = 32 // format
	xgb.Put32(ev[4:], uint32(win))
	xgb.Put32(ev[8:], uint32(atom))
	xgb.Put32(ev[12:], 2) // source: pager
	xgb.Put32(ev[16:], 0) // timestamp
	xgb.Put32(ev[20:], 0) // currently active window
	mask := uint32(xproto.EventMaskSubstructureRedirect | xproto.EventMaskSubstructureNotify)
	xproto.SendEvent(s.conn, false, s.root, mask, string(ev))
	xproto.MapWindow(s.conn, win)
	s.conn.Sync()
	return nil
}

// Stop ends the nested server. The browser that draws into it dies with it.
//
// The process is found through the process table when this process did not
// start it as a direct child, which is the case for a server started through
// setsid --fork and for one adopted after a restart.
func (s *Server) Stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil {
		s.conn.Close()
		s.conn = nil
	}
	pid := s.pid
	if pid <= 0 || syscall.Kill(pid, 0) != nil {
		pid = findNestedPID(s.display)
	}
	if pid > 0 {
		_ = syscall.Kill(pid, syscall.SIGTERM)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && displayLive(s.display) {
			time.Sleep(100 * time.Millisecond)
		}
		if displayLive(s.display) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	s.host = 0
	return nil
}

func internAtom(conn *xgb.Conn, name string) (xproto.Atom, error) {
	rep, err := xproto.InternAtom(conn, false, uint16(len(name)), name).Reply()
	if err != nil {
		return 0, fmt.Errorf("xdisplay: atom %s: %w", name, err)
	}
	return rep.Atom, nil
}

// windowClass reads WM_CLASS and returns its class part, for example "Xephyr".
func windowClass(conn *xgb.Conn, win xproto.Window) string {
	atom, err := internAtom(conn, "WM_CLASS")
	if err != nil {
		return ""
	}
	rep, err := xproto.GetProperty(conn, false, win, atom, xproto.GetPropertyTypeAny, 0, 256).Reply()
	if err != nil || rep == nil || rep.Format != 8 {
		return ""
	}
	parts := strings.Split(string(rep.Value), "\x00")
	if len(parts) >= 2 {
		return parts[1]
	}
	if len(parts) == 1 {
		return parts[0]
	}
	return ""
}

// windowTitle reads _NET_WM_NAME, which is UTF-8, and falls back to WM_NAME.
func windowTitle(conn *xgb.Conn, win xproto.Window) string {
	for _, name := range []string{"_NET_WM_NAME", "WM_NAME"} {
		atom, err := internAtom(conn, name)
		if err != nil {
			continue
		}
		rep, err := xproto.GetProperty(conn, false, win, atom, xproto.GetPropertyTypeAny, 0, 256).Reply()
		if err != nil || rep == nil || rep.Format != 8 || len(rep.Value) == 0 {
			continue
		}
		return string(rep.Value)
	}
	return ""
}

// windowPID reads _NET_WM_PID. Zero means the window does not carry one.
func windowPID(conn *xgb.Conn, win xproto.Window, atom xproto.Atom) uint32 {
	rep, err := xproto.GetProperty(conn, false, win, atom, xproto.GetPropertyTypeAny, 0, 1).Reply()
	if err != nil || rep == nil || rep.Format != 32 || len(rep.Value) < 4 {
		return 0
	}
	return binary.LittleEndian.Uint32(rep.Value[:4])
}

// resolveHostDisplay picks the desktop display from the environment, then from
// the X sockets the machine has. A service started by pm2 often has no DISPLAY,
// which is how this whole problem started.
func resolveHostDisplay() string {
	ensureAuth()
	if d := os.Getenv("DISPLAY"); d != "" {
		return d
	}
	for _, d := range []string{":1", ":0"} {
		if _, err := os.Stat("/tmp/.X11-unix/X" + d[1:]); err == nil {
			return d
		}
	}
	return ""
}

// ensureAuth fills XAUTHORITY when the service has none. A process started by
// pm2 inherits no session variables, and without the cookie the X server
// refuses the connection or hands out a limited one.
func ensureAuth() {
	if strings.TrimSpace(os.Getenv("XAUTHORITY")) != "" {
		return
	}
	uid := os.Getuid()
	candidates := []string{
		fmt.Sprintf("/run/user/%d/gdm/Xauthority", uid),
		fmt.Sprintf("/run/user/%d/.mutter-Xwaylandauth.%s", uid, hostTag()),
		fmt.Sprintf("/home/%s/.Xauthority", os.Getenv("USER")),
	}
	for _, path := range candidates {
		if _, err := os.Stat(path); err == nil {
			os.Setenv("XAUTHORITY", path)
			return
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		os.Setenv("XAUTHORITY", home+"/.Xauthority")
	}
}

// hostTag finds the short tag GNOME appends to the Xwayland auth file name,
// for example .mutter-Xwaylandauth.1ABCD2.
func hostTag() string {
	matches, _ := filepath.Glob(fmt.Sprintf("/run/user/%d/.mutter-Xwaylandauth.*", os.Getuid()))
	if len(matches) == 0 {
		return ""
	}
	return strings.TrimPrefix(filepath.Base(matches[0]), ".mutter-Xwaylandauth.")
}

// freeDisplay returns a display number nothing is using yet. A socket left
// behind by a server that died does not count as used: it is stale, and a new
// server can take that number.
func freeDisplay(hostDisplay string) (string, error) {
	for n := 9; n < 90; n++ {
		display := fmt.Sprintf(":%d", n)
		if display == hostDisplay {
			continue
		}
		if socketLive("/tmp/.X11-unix/X" + display[1:]) {
			continue
		}
		return display, nil
	}
	return "", fmt.Errorf("xdisplay: no free display number")
}

// displayLive reports whether an X server answers on a display name such as
// ":10". It is the check that matters when a window title names a display: a
// title alone proves only that a window exists, not that the screen behind it
// is still served.
func displayLive(display string) bool {
	num := strings.TrimPrefix(display, ":")
	if i := strings.IndexByte(num, '.'); i >= 0 {
		num = num[:i]
	}
	if num == "" {
		return false
	}
	return socketLive("/tmp/.X11-unix/X" + num)
}

// socketLive reports whether an X server answers on that socket.
func socketLive(socket string) bool {
	if _, err := os.Stat(socket); err != nil {
		return false
	}
	conn, err := xgb.NewConnDisplay(":" + strings.TrimPrefix(filepath.Base(socket), "X"))
	if err != nil {
		return false
	}
	conn.Close()
	return true
}
