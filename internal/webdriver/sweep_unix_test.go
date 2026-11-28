//go:build unix

package webdriver

// sweepOrphanTestBrowsers kills main Chromium processes whose profile directory
// no longer exists.
//
// TempDir removes a test's profile when the test ends, so a surviving process
// points at a path that is gone. That signature cannot match the live profile,
// which exists for as long as the router does.
//
// The process table is read from /proc, which is what makes this Unix-only.

import (
	"os"
	"strconv"
	"strings"
	"syscall"
)

func sweepOrphanTestBrowsers() {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		cmdline, err := os.ReadFile("/proc/" + entry.Name() + "/cmdline")
		if err != nil {
			continue
		}
		// Chromium here is exec'd with a single space-joined argument rather
		// than a NUL-separated argv, so both separators are flattened before
		// the flags can be read.
		args := strings.Fields(strings.ReplaceAll(string(cmdline), "\x00", " "))
		dir, mainProcess := chromiumProfileFromArgs(args)
		if dir == "" || !mainProcess {
			continue
		}
		if isAbandonedTestProfile(dir) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}
