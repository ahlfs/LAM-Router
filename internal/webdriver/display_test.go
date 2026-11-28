package webdriver

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A service usually starts without DISPLAY. The router has to find the
// operator's X session itself, or every launch silently becomes headless and
// no sign-in window ever appears.
func TestResolveDisplayFindsTheRunningXServer(t *testing.T) {
	if _, err := os.Stat("/tmp/.X11-unix"); err != nil {
		t.Skip("no local X server on this host")
	}
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "")

	if !resolveDisplay() {
		t.Fatal("resolveDisplay found no display, but /tmp/.X11-unix exists")
	}
	if got := os.Getenv("DISPLAY"); got == "" {
		t.Fatal("resolveDisplay reported success without setting DISPLAY")
	}
}

// An explicit DISPLAY that points at a dead socket must not be trusted: the
// window would be created nowhere and the launch would fail.
func TestResolveDisplayDropsAStaleSocket(t *testing.T) {
	if _, err := os.Stat("/tmp/.X11-unix"); err != nil {
		t.Skip("no local X server on this host")
	}
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("DISPLAY", ":99")

	if !resolveDisplay() {
		t.Skip("no live display to fall back to")
	}
	if got := os.Getenv("DISPLAY"); got == ":99" {
		t.Fatalf("resolveDisplay kept the stale display %q", got)
	}
}

// LiveBrowserInfo has to distinguish a headless browser from a visible one: a
// headless browser holding the profile is why the sign-in window never showed.
func TestLiveBrowserInfoReportsHeadless(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a real browser")
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	opts := Options{ProfileDir: filepath.Join(dir, "profile"), Visible: false, Timeout: 60 * time.Second}
	sess, err := LaunchDetached(ctx, opts)
	if err != nil {
		t.Fatalf("LaunchDetached: %v", err)
	}
	sess.Close()

	deadline := time.Now().Add(20 * time.Second)
	var running, headless bool
	for time.Now().Before(deadline) {
		running, headless = LiveBrowserInfo(opts.ProfileDir)
		if running {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !running {
		t.Fatal("LiveBrowserInfo did not see the detached browser")
	}
	if !headless {
		t.Fatal("LiveBrowserInfo reported a headless browser as visible")
	}
	_ = KillDetached(opts.ProfileDir)
}
