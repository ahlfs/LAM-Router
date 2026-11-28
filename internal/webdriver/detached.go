package webdriver

// A detached launch gives the browser a life of its own.
//
// Google keeps a session alive only while the browser process that created it
// runs, and drops it once the process is gone. A browser started as a child of
// the router is as short-lived as the router: one restart and the sign-in is
// lost. Starting Chromium in its own session, then attaching to it, lets the
// sign-in survive a router restart, a pm2 restart and the exit of the program.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// LaunchDetached starts Chromium as an independent process and attaches to it.
//
// The returned session owns one tab, not the browser: Close closes that tab and
// leaves Chromium running, so a later launch or a later router process can
// attach to the same live session.
//
// When a browser is already serving on the profile, this attaches to it instead
// of starting a second one. Two Chromium processes cannot own one profile, and
// the running one is the one holding the session.
func LaunchDetached(ctx context.Context, opts Options) (*Session, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	dir := strings.TrimSpace(opts.ProfileDir)
	if dir == "" {
		return nil, fmt.Errorf("browser: a detached launch needs a profile directory")
	}
	realDir, err := profileDirAt(dir)
	if err != nil {
		return nil, err
	}

	// The nested desktop has to exist before Chromium starts: the browser
	// inherits DISPLAY at launch and cannot be moved to another screen later.
	nested := false
	var nestedEnv []string
	if opts.Nested && OffscreenEnabled() {
		if env, err := nestedEnviron(); err == nil {
			nested = true
			// A sign-in needs the window on screen; a request does not.
			if !opts.Offscreen {
				showNestedHost()
			}
			nestedEnv = append(nestedEnv, env...)
		} else {
			fmt.Printf("[browser] no second screen (%v); the window is parked off the desktop instead\n", err)
		}
	}

	if sess, ok := attachPersistent(ctx, realDir, timeout); ok {
		// An attached browser keeps the display it was started on.
		sess.nested = nestedRunning()
		parkOffscreen(sess, opts)
		return sess, nil
	}

	path := BrowserPath()
	if path == "" {
		return nil, fmt.Errorf("browser: no chromium binary found")
	}

	args := []string{
		"--user-data-dir=" + realDir,
		// Port zero asks Chromium to pick one and write it to
		// DevToolsActivePort in the profile, which is what a later attach
		// reads. A fixed port would collide with whatever else runs.
		"--remote-debugging-port=0",
		"--profile-directory=Default",
		"--no-first-run",
		"--no-default-browser-check",
		// Cookies are encrypted with a key from the OS keyring when one is
		// reachable, and with a built-in key when it is not. Two processes
		// that land on different keys silently drop each other's cookies, so
		// the store is pinned for every launch.
		"--password-store=basic",
		"--disable-dev-shm-usage",
		// The sites this package drives branch on the automation flag and on
		// navigator.webdriver, so both are turned off to look like a browser a
		// person started.
		"--disable-blink-features=AutomationControlled",
		"--noerrdialogs",
		"--window-size=1280,900",
		"--disable-features=Translate",
	}
	if !opts.Visible || !displayAvailable() {
		// A headless browser announces HeadlessChrome and sends no client-hint
		// brands. A site that signed a session in a real window reads the
		// mismatch as a stolen cookie, so this path is only for machines with
		// no display at all.
		args = append(args, "--headless=new")
	} else if opts.Offscreen && !nested {
		// Parked before the first paint, so the automation window never
		// blinks onto the desktop at all.
		parkX, parkY := OffscreenOrigin()
		args = append(args, fmt.Sprintf("--window-position=%d,%d", parkX, parkY))
	}
	args = append(args, "about:blank")

	// A new session alone is not enough: pm2 kills the whole process tree, and a
	// child of the router is in that tree however detached its session is.
	// Running the browser through "setsid --fork" double-forks it, so its parent
	// becomes init and no walk of the router's children can reach it.
	launcher := ""
	if p, err := exec.LookPath("setsid"); err == nil {
		launcher = p
	}
	var cmd *exec.Cmd
	if launcher != "" {
		cmd = exec.Command(launcher, append([]string{"--fork", path}, args...)...)
	} else {
		cmd = exec.Command(path, args...)
		startDetached(cmd)
	}
	cmd.Stdout = nil
	cmd.Stderr = nil
	if len(nestedEnv) > 0 {
		cmd.Env = append(os.Environ(), nestedEnv...)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("browser: start the detached chromium: %w", err)
	}
	// Release so the Go runtime neither waits for the process nor sends it a
	// signal when this program exits.
	_ = cmd.Process.Release()

	deadline := time.Now().Add(timeout)
	for {
		if wsURL, ok := devToolsAddr(realDir); ok && browserAnswers(wsURL) {
			if sess, attached := attachPersistent(ctx, realDir, 10*time.Second); attached {
				sess.nested = nested
				parkOffscreen(sess, opts)
				return sess, nil
			}
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("browser: the detached chromium did not answer on its debugging port within %s", timeout)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("browser: wait for the detached chromium: %w", ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// KillDetached stops every process serving profileDir and waits for them to go.
//
// The kill is driven by the process table, not by the DevTools port file: the
// port file is written by a browser that has already finished starting, and it
// is gone in exactly the case that matters, a browser left behind by a finished
// run. The old version returned quietly when the file was missing, so a
// leftover kept its profile lock and several hundred MB for good.
//
// SIGTERM comes first so Chromium can flush its cookie database, and SIGKILL is
// only for a process that ignored the polite request.
func KillDetached(profileDir string) error {
	dir := strings.TrimSpace(profileDir)
	if dir == "" {
		return nil
	}
	dir = filepath.Clean(dir)

	pids := pidsForProfile(dir)
	if len(pids) == 0 {
		return nil
	}
	for _, pid := range pids {
		if proc, err := os.FindProcess(pid); err == nil {
			_ = stopGracefully(proc)
		}
	}
	if waitPidsGone(pids, 5*time.Second) {
		return nil
	}
	for _, pid := range pidsForProfile(dir) {
		if proc, err := os.FindProcess(pid); err == nil {
			_ = stopForcibly(proc)
		}
	}
	waitPidsGone(pids, 5*time.Second)
	return nil
}

// pidsForProfile lists the processes whose command line names profileDir.
//
// The match is guarded by a boundary check: a plain prefix test would also
// match ".../profile2" and kill an unrelated browser.
func pidsForProfile(dir string) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	needle := "--user-data-dir=" + dir
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		raw, err := os.ReadFile("/proc/" + entry.Name() + "/cmdline")
		if err != nil {
			continue
		}
		cmdline := strings.ReplaceAll(string(raw), "\x00", " ") + " "
		at := strings.Index(cmdline, needle)
		if at < 0 {
			continue
		}
		if rest := cmdline[at+len(needle):]; rest[0] != ' ' {
			continue
		}
		pids = append(pids, pid)
	}
	return pids
}

// waitPidsGone reports whether every listed process exited before the timeout.
// A killed process lingers briefly as a zombie, so a zombie counts as gone: it
// holds no profile lock and no memory.
func waitPidsGone(pids []int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		alive := 0
		for _, pid := range pids {
			if !processAlive(pid) {
				continue
			}
			alive++
		}
		if alive == 0 {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func processAlive(pid int) bool {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	// state follows the parenthesised command name, which may itself contain
	// spaces, so the fields are read from the last ')'.
	fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
	if len(fields) == 0 {
		return false
	}
	return fields[0] != "Z"
}
