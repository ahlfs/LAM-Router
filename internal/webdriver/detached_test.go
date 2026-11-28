package webdriver

// The point of a detached launch is survival: the browser must outlive the
// process that started it. These tests pin the mechanism that makes that true,
// because a launch that merely looks detached fails exactly when it matters —
// on the next router restart.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// chromiumPids returns the pids of Chromium processes bound to dir.
func chromiumPids(t *testing.T, dir string) []int {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Skipf("no /proc on this host: %v", err)
	}
	var pids []int
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		cmdline, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
		if err != nil {
			continue
		}
		comm, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "comm"))
		if err != nil {
			continue
		}
		if !strings.Contains(strings.ToLower(string(comm)), "chrom") {
			continue
		}
		if strings.Contains(string(cmdline), "user-data-dir="+dir) &&
			strings.Contains(string(cmdline), "--remote-debugging-port=") {
			pids = append(pids, pid)
		}
	}
	return pids
}

// sessionOf reads the session id and the process group id from /proc/PID/stat.
func sessionOf(t *testing.T, pid int) (sid int, pgid int) {
	t.Helper()
	fields := statFields(t, pid)
	pgid, err := strconv.Atoi(fields[2])
	if err != nil {
		t.Fatalf("parse pgrp: %v", err)
	}
	sid, err = strconv.Atoi(fields[3])
	if err != nil {
		t.Fatalf("parse session: %v", err)
	}
	return sid, pgid
}

// parentOf reads the parent pid from /proc/PID/stat.
func parentOf(t *testing.T, pid int) int {
	t.Helper()
	fields := statFields(t, pid)
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		t.Fatalf("parse ppid: %v", err)
	}
	return ppid
}

// statFields returns the fields of /proc/PID/stat after the command name.
func statFields(t *testing.T, pid int) []string {
	t.Helper()
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		t.Fatalf("read stat of %d: %v", pid, err)
	}
	text := string(raw)
	idx := strings.LastIndex(text, ")")
	if idx < 0 {
		t.Fatalf("unexpected stat format: %q", text)
	}
	fields := strings.Fields(text[idx+1:])
	// After the command: state ppid pgrp session ...
	if len(fields) < 4 {
		t.Fatalf("unexpected stat fields: %v", fields)
	}
	return fields
}

// A detached browser must not be a child of the router: pm2 kills the whole
// process tree on restart, and a child is in that tree no matter which session
// it belongs to.
func TestLaunchDetachedReparentsToInit(t *testing.T) {
	if BrowserPath() == "" {
		t.Skip("no chromium on this host")
	}
	dir := filepath.Join(t.TempDir(), "profile")
	t.Cleanup(func() { _ = KillDetached(dir) })

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	sess, err := LaunchDetached(ctx, Options{ProfileDir: dir, Timeout: 60 * time.Second})
	if err != nil {
		t.Fatalf("LaunchDetached: %v", err)
	}
	defer sess.Close()

	leaders := 0
	for _, pid := range chromiumPids(t, dir) {
		if sid, pgid := sessionOf(t, pid); sid == pid && pgid == pid {
			leaders++
			if ppid := parentOf(t, pid); ppid == os.Getpid() {
				t.Fatalf("the browser is still a child of this process, so pm2's tree kill would reach it")
			}
		}
	}
	if leaders == 0 {
		t.Fatal("no browser process leads its own session")
	}
}

// A detached browser must lead its own session, so a signal sent to the router's
// process group never reaches it.
func TestLaunchDetachedStartsItsOwnSession(t *testing.T) {
	if BrowserPath() == "" {
		t.Skip("no chromium on this host")
	}
	dir := filepath.Join(t.TempDir(), "profile")
	t.Cleanup(func() { _ = KillDetached(dir) })

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	sess, err := LaunchDetached(ctx, Options{ProfileDir: dir, Timeout: 60 * time.Second})
	if err != nil {
		t.Fatalf("LaunchDetached: %v", err)
	}
	defer sess.Close()

	pids := chromiumPids(t, dir)
	if len(pids) == 0 {
		t.Fatal("no chromium process bound to the profile")
	}

	leader := false
	for _, pid := range pids {
		sid, pgid := sessionOf(t, pid)
		if sid == pid && pgid == pid {
			leader = true
			break
		}
	}
	if !leader {
		t.Fatalf("no chromium process leads its own session, so a signal to the router's group would kill it (pids %v)", pids)
	}
}

// A second launch on the same profile must attach to the running browser rather
// than start another one: two Chromium processes cannot own one profile, and the
// running process is the one holding the session.
func TestLaunchDetachedAttachesToTheRunningBrowser(t *testing.T) {
	if BrowserPath() == "" {
		t.Skip("no chromium on this host")
	}
	dir := filepath.Join(t.TempDir(), "profile")
	t.Cleanup(func() { _ = KillDetached(dir) })

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	first, err := LaunchDetached(ctx, Options{ProfileDir: dir, Timeout: 60 * time.Second})
	if err != nil {
		t.Fatalf("first launch: %v", err)
	}
	defer first.Close()

	before := leaderCount(t, dir)
	if before != 1 {
		t.Fatalf("the first launch should own one browser process, got %d", before)
	}

	second, err := LaunchDetached(ctx, Options{ProfileDir: dir, Timeout: 60 * time.Second})
	if err != nil {
		t.Fatalf("second launch: %v", err)
	}
	defer second.Close()

	if after := leaderCount(t, dir); after != before {
		t.Errorf("second launch started another browser: %d before, %d after", before, after)
	}
}

// leaderCount counts the browser processes that lead their own session. An
// attached tab adds a renderer, never a second browser, so the renderers are
// not counted.
func leaderCount(t *testing.T, dir string) int {
	t.Helper()
	leaders := 0
	for _, pid := range chromiumPids(t, dir) {
		if sid, pgid := sessionOf(t, pid); sid == pid && pgid == pid {
			leaders++
		}
	}
	return leaders
}

// Close must release the tab and leave the browser running: the sign-in lives in
// the browser process, so closing it is what loses the session.
func TestSessionCloseLeavesDetachedBrowserRunning(t *testing.T) {
	if BrowserPath() == "" {
		t.Skip("no chromium on this host")
	}
	dir := filepath.Join(t.TempDir(), "profile")
	t.Cleanup(func() { _ = KillDetached(dir) })

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	sess, err := LaunchDetached(ctx, Options{ProfileDir: dir, Timeout: 60 * time.Second})
	if err != nil {
		t.Fatalf("LaunchDetached: %v", err)
	}
	sess.Close()

	time.Sleep(500 * time.Millisecond)

	if len(chromiumPids(t, dir)) == 0 {
		t.Fatal("closing the session killed the browser, so the session it holds is lost")
	}
	if !PersistentBrowserRunning(dir) {
		t.Fatal("the browser no longer answers on its debugging port after Close")
	}
}
