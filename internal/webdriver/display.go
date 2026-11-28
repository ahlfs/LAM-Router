package webdriver

// Display discovery.
//
// The router runs as a pm2 service, and a service inherits whatever environment
// pm2 happened to have when it was started. On a desktop host that often means
// no DISPLAY at all, even though the operator is sitting in front of a running
// X session. Every launch then falls back to headless, which breaks the two
// things a site ties a web session to: a visible window and a non-HeadlessChrome
// user agent.
//
// Rather than depend on the shell that started pm2, the package finds the
// operator's display itself: the X sockets in /tmp/.X11-unix are readable, and
// the gdm Xauthority file lives at a fixed per-user path.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// resolveDisplay makes DISPLAY and XAUTHORITY usable for child processes and
// reports whether an X or Wayland display was found.
//
// An explicit DISPLAY is trusted as-is: it may point at another host, and
// overriding an operator's choice would be worse than a failed launch.
func resolveDisplay() bool {
	if strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY")) != "" {
		return true
	}
	if d := strings.TrimSpace(os.Getenv("DISPLAY")); d != "" {
		if strings.HasPrefix(d, ":") && !xSocketExists(d) {
			// A DISPLAY left over from a session that ended: fall through and
			// look for the live one instead of launching a window nowhere.
			os.Unsetenv("DISPLAY")
		} else {
			return true
		}
	}

	socket := firstXSocket()
	if socket == "" {
		return false
	}
	os.Setenv("DISPLAY", socket)
	if strings.TrimSpace(os.Getenv("XAUTHORITY")) == "" {
		if auth := firstXAuthority(); auth != "" {
			os.Setenv("XAUTHORITY", auth)
		}
	}
	return true
}

// xSocketExists reports whether /tmp/.X11-unix has the socket for display ":N".
func xSocketExists(display string) bool {
	num := strings.TrimPrefix(display, ":")
	if i := strings.IndexByte(num, '.'); i >= 0 {
		num = num[:i]
	}
	if num == "" {
		return false
	}
	_, err := os.Stat(filepath.Join("/tmp/.X11-unix", "X"+num))
	return err == nil
}

// firstXSocket returns the lowest numbered local display socket, e.g. ":1".
// The socket is created by the X server and is world-readable, so its presence
// is the cheapest proof that a session is up.
func firstXSocket() string {
	entries, err := os.ReadDir("/tmp/.X11-unix")
	if err != nil {
		return ""
	}
	best := -1
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "X") {
			continue
		}
		num, err := strconv.Atoi(strings.TrimPrefix(name, "X"))
		if err != nil {
			continue
		}
		if best == -1 || num < best {
			best = num
		}
	}
	if best < 0 {
		return ""
	}
	return fmt.Sprintf(":%d", best)
}

// firstXAuthority returns the first readable X cookie file for this user.
//
// gdm writes one per session under /run/user/<uid>/gdm/Xauthority; a plain
// startx session writes ~/.Xauthority. Without it Chromium starts but the X
// server refuses the connection, which looks like a browser crash.
func firstXAuthority() string {
	candidates := []string{
		fmt.Sprintf("/run/user/%d/gdm/Xauthority", os.Getuid()),
		filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "gdm", "Xauthority"),
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, ".Xauthority"))
	}
	for _, c := range candidates {
		if strings.TrimSpace(c) == "" {
			continue
		}
		f, err := os.Open(c)
		if err != nil {
			continue
		}
		f.Close()
		return c
	}
	return ""
}

// waitForBrowserExit blocks until the browser serving dir stops answering, or
// the timeout expires. A SIGTERM is asynchronous, and starting a visible launch
// while the old process still holds the profile lock fails the same way as
// never stopping it.
func waitForBrowserExit(dir string, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !PersistentBrowserRunning(dir) {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// LiveBrowserInfo reports whether a browser serves the profile, and whether it
// is headless.
//
// The distinction matters twice. A headless browser that holds the profile can
// never show a sign-in window, so a harvest has to replace it; and attaching a
// chat to it replays the session as HeadlessChrome, which sites treat as a
// stolen cookie.
func LiveBrowserInfo(profileDir string) (running bool, headless bool) {
	dir := strings.TrimSpace(profileDir)
	if dir == "" {
		return false, false
	}
	wsURL, ok := devToolsAddr(dir)
	if !ok {
		return false, false
	}
	rest := strings.TrimPrefix(wsURL, "ws://")
	host, _, ok := strings.Cut(rest, "/")
	if !ok {
		return false, false
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + host + "/json/version")
	if err != nil {
		return false, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, false
	}
	var info struct {
		UserAgent string `json:"User-Agent"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		// It answers, so it is running; the UA is simply unknown.
		return true, false
	}
	return true, strings.Contains(info.UserAgent, "HeadlessChrome")
}
