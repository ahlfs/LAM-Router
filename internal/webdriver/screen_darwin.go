//go:build darwin

package webdriver

import (
	"context"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// desktopBoundsFinder asks Finder for the desktop rectangle. The answer is
// "left, top, right, bottom" for the display holding the desktop; a second
// monitor extends the coordinate space, and the margin added by the caller
// covers it.
const desktopBoundsFinder = `tell application "Finder" to get bounds of window of desktop`

var boundsNumber = regexp.MustCompile(`-?\d+`)

// desktopRight returns the x coordinate just past the right edge of the
// desktop. macOS keeps a window where it is put, so a window past this edge is
// on no display.
func desktopRight() (int, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "osascript", "-e", desktopBoundsFinder).Output()
	if err != nil {
		return 0, false
	}
	fields := boundsNumber.FindAllString(strings.TrimSpace(string(out)), -1)
	if len(fields) < 3 {
		return 0, false
	}
	right, err := strconv.Atoi(fields[2])
	if err != nil || right <= 0 {
		return 0, false
	}
	return right, true
}
