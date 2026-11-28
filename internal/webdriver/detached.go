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
	"strings"
	"syscall"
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

	if sess, ok := attachPersistent(ctx, realDir, timeout); ok {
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
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	}
	cmd.Stdout = nil
	cmd.Stderr = nil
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

// KillDetached stops the browser serving on a profile. The process is not a
// child of this program, so it is stopped through its pid rather than by a
// signal to a process group.
func KillDetached(profileDir string) error {
	dir := strings.TrimSpace(profileDir)
	if dir == "" {
		return nil
	}
	wsURL, ok := devToolsAddr(dir)
	if !ok || !browserAnswers(wsURL) {
		return nil
	}
	// ws://127.0.0.1:PORT/devtools/browser/ID -> read PORT/json/list for its pid
	port := portOf(wsURL)
	if port == "" {
		return fmt.Errorf("browser: no port in %s", wsURL)
	}
	pids, err := os.ReadDir("/proc")
	if err != nil {
		return err
	}
	for _, entry := range pids {
		if !entry.IsDir() {
			continue
		}
		pid := 0
		if _, err := fmt.Sscanf(entry.Name(), "%d", &pid); err != nil || pid <= 0 {
			continue
		}
		raw, err := os.ReadFile("/proc/" + entry.Name() + "/cmdline")
		if err != nil {
			continue
		}
		cmdline := strings.ReplaceAll(string(raw), "\x00", " ")
		if !strings.Contains(cmdline, "user-data-dir="+dir) {
			continue
		}
		if !strings.Contains(cmdline, "--remote-debugging-port="+port) {
			continue
		}
		if proc, err := os.FindProcess(pid); err == nil {
			_ = proc.Signal(syscall.SIGTERM)
		}
	}
	return nil
}

func portOf(wsURL string) string {
	rest := strings.TrimPrefix(wsURL, "ws://")
	host, _, ok := strings.Cut(rest, "/")
	if !ok {
		return ""
	}
	_, port, ok := strings.Cut(host, ":")
	if !ok {
		return ""
	}
	return port
}
