package executor

// TestMain keeps the suite away from the operator's live browser profile.
//
// The Gemini executor resolves its profile through the environment, so without
// this the tests launched Chromium on ~/.lam-router/browser-profile — the very
// profile a real sign-in lives in. A background test run then competed for the
// profile lock and threw away the session, which is indistinguishable from the
// site revoking it. Tests must never touch state a human created.

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"lamrouter/internal/webdriver"
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "lamrouter-executor-profile-")
	if err != nil {
		panic(err)
	}
	if err := os.Setenv("LAMROUTER_WEBCOOKIE_PROFILE_DIR", dir); err != nil {
		panic(err)
	}

	code := m.Run()
	// The executor keeps one shared profile for the whole package, so a browser
	// some test left behind is bound to this very directory. Stopping it before
	// the directory is removed makes the clean-up deterministic; the sweep is
	// the backstop for anything that outlived its own test.
	_ = webdriver.KillDetached(dir)
	_ = os.RemoveAll(dir)
	sweepOrphanTestBrowsers()
	os.Exit(code)
}

// sweepOrphanTestBrowsers kills main Chromium processes whose profile directory
// no longer exists. A persistent browser is reparented to init, so nothing in
// the test process reaps it, and it keeps a profile lock and several hundred MB
// after the test that started it has finished.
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
// not enough: `go test ./...` runs packages in parallel, so a sweep here would
// otherwise kill the browser a sibling package is still driving, and that
// browser failing mid-stream looks exactly like a product bug. A profile is
// abandoned only when its directory is gone, which happens when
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
