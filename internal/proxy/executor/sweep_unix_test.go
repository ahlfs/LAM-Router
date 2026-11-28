//go:build unix

package executor

// sweepOrphanTestBrowsers kills main Chromium processes whose profile directory
// no longer exists. A persistent browser is reparented to init, so nothing in
// the test process reaps it, and it keeps a profile lock and several hundred MB
// after the test that started it has finished.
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

		dir := ""
		mainProcess := true
		for _, arg := range args {
			if strings.HasPrefix(arg, "--user-data-dir=") {
				dir = strings.TrimPrefix(arg, "--user-data-dir=")
			}
			if strings.HasPrefix(arg, "--type=") {
				mainProcess = false
			}
		}
		if dir == "" || !mainProcess {
			continue
		}
		if isAbandonedTestProfile(dir) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}
