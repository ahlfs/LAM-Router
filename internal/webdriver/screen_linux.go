//go:build linux

package webdriver

import (
	"os/exec"
	"regexp"
	"strconv"
)

// dimensionsLine reads the size of the X screen, which spans every monitor
// arranged side by side. It is only used when a nested screen is unavailable;
// with a nested screen the browser is hidden instead of parked.
var dimensionsLine = regexp.MustCompile(`dimensions:\s+(\d+)x(\d+)\s+pixels`)

// currentLine reads the same number from xrandr, which is installed on some
// hosts that lack xdpyinfo.
var currentLine = regexp.MustCompile(`current\s+(\d+)\s*x\s*(\d+)`)

// desktopRight returns the x coordinate just past the right edge of the whole
// desktop. A window placed there is on no monitor at all.
func desktopRight() (int, bool) {
	if w, ok := screenWidth("xdpyinfo", dimensionsLine); ok {
		return w, true
	}
	// xrandr prints "current 4480 x 1440" on its first line.
	return screenWidth("xrandr", currentLine, "--current")
}

// screenWidth runs a desktop tool and pulls the screen width out of its output.
func screenWidth(tool string, pattern *regexp.Regexp, args ...string) (int, bool) {
	out, err := exec.Command(tool, args...).Output()
	if err != nil {
		return 0, false
	}
	m := pattern.FindStringSubmatch(string(out))
	if len(m) < 2 {
		return 0, false
	}
	w, err := strconv.Atoi(m[1])
	if err != nil || w <= 0 {
		return 0, false
	}
	return w, true
}
