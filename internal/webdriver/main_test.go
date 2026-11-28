package webdriver

// TestMain cleans up after the tests that deliberately leave a detached
// Chromium running.
//
// A detached browser is reparented to init, so nothing in the test process can
// reap it by accident and no deferred Close would ever reach it. The tests do
// ask KillDetached at cleanup, but a kill that races the reparent leaves the
// process behind, and a leftover browser keeps a profile lock and several
// hundred MB. Sweeping at the end of the run is the backstop.

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func TestMain(m *testing.M) {
	code := m.Run()
	sweepOrphanTestBrowsers()
	os.Exit(code)
}

// sweepOrphanTestBrowsers kills main Chromium processes whose profile directory
// no longer exists.
//
// TempDir removes a test's profile when the test ends, so a surviving process
// points at a path that is gone. That signature cannot match the live profile,
// which exists for as long as the router does.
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

// isAbandonedTestProfile reports whether dir is a test profile that no longer
// exists, which is the only safe signature for a sweep.
//
// Both conditions are required. Being under the system temp directory alone is
// not enough: `go test ./...` runs packages in parallel, so a sweep in this
// package would otherwise kill the browser a sibling package is still driving,
// and that browser failing mid-stream looks exactly like a product bug. A
// profile is abandoned only when its directory is gone, which happens when
// testing.TempDir or TestMain cleans up a finished run. The live profile lives
// under the user's home and can never match.
func isAbandonedTestProfile(dir string) bool {
	temp := filepath.Clean(os.TempDir())
	rel, err := filepath.Rel(temp, filepath.Clean(dir))
	if err != nil || strings.HasPrefix(rel, "..") {
		return false
	}
	_, statErr := os.Stat(dir)
	return os.IsNotExist(statErr)
}
