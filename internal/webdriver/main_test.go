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
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	// The nested-display record names the display this machine runs. A test
	// run must keep its own, or it could point a later router start at a
	// display the test already stopped.
	stateDir, err := os.MkdirTemp("", "lamrouter-webdriver-state-")
	if err == nil {
		_ = os.Setenv("LAMROUTER_NESTED_STATE", filepath.Join(stateDir, "nested-display"))
	}
	code := m.Run()
	sweepOrphanTestBrowsers()
	if stateDir != "" {
		_ = os.RemoveAll(stateDir)
	}
	os.Exit(code)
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

// chromiumProfileFromArgs reads the profile directory and whether this process
// is the browser itself rather than one of its renderers, from a command line
// already flattened into fields.
func chromiumProfileFromArgs(args []string) (dir string, mainProcess bool) {
	mainProcess = true
	for _, arg := range args {
		if strings.HasPrefix(arg, "--user-data-dir=") {
			dir = strings.TrimPrefix(arg, "--user-data-dir=")
		}
		if strings.HasPrefix(arg, "--type=") {
			mainProcess = false
		}
	}
	return dir, mainProcess
}
