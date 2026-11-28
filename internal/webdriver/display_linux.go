//go:build linux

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
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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
