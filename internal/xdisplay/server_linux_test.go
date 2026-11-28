//go:build linux

package xdisplay

import (
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// requireDesktop skips the test when the machine has no X desktop to nest
// inside. Xephyr and the desktop are both needed.
func requireDesktop(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("Xephyr"); err != nil {
		t.Skip("Xephyr is not installed")
	}
	if resolveHostDisplay() == "" {
		t.Skip("no X desktop to nest inside")
	}
}

// windowFacts asks the desktop's own tools for the window state, so the test
// does not grade its own homework. Map State alone is not enough: a window
// manager may keep an iconified window mapped and mark it hidden instead.
func windowFacts(t *testing.T, title string) string {
	t.Helper()
	out, err := exec.Command("xwininfo", "-root", "-tree").Output()
	if err != nil {
		t.Fatalf("xwininfo: %v", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.Contains(line, `"`+title+`"`) {
			continue
		}
		id := strings.Fields(strings.TrimSpace(line))[0]
		info, _ := exec.Command("xwininfo", "-id", id).Output()
		state, _ := exec.Command("xprop", "-id", id, "_NET_WM_STATE").Output()
		facts := ""
		for _, l := range strings.Split(string(info), "\n") {
			if strings.Contains(l, "Map State") {
				facts += strings.TrimSpace(l) + " "
			}
		}
		return facts + strings.TrimSpace(string(state))
	}
	return ""
}

// hidden reports whether the facts say the window left the desktop.
func hidden(facts string) bool {
	if strings.Contains(facts, "IsUnMapped") {
		return true
	}
	if strings.Contains(facts, "_NET_WM_STATE_HIDDEN") {
		return true
	}
	return false
}

// TestHostWindowHidesAndShows proves the host window leaves the desktop and
// comes back, while the nested server keeps running.
func TestHostWindowHidesAndShows(t *testing.T) {
	requireDesktop(t)
	t.Setenv("DISPLAY", resolveHostDisplay())

	s, err := Start(1000, 700)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		_ = s.Stop()
		currentMu.Lock()
		current = nil
		currentMu.Unlock()
	}()

	if _, err := s.hostWindow(); err != nil {
		t.Fatalf("host window: %v", err)
	}
	before := windowFacts(t, s.title)
	if before == "" {
		t.Fatal("the host window is not on the desktop after start")
	}
	if hidden(before) {
		t.Fatalf("window should start visible, got %q", before)
	}

	if err := s.Hide(); err != nil {
		t.Fatalf("hide: %v", err)
	}
	time.Sleep(2 * time.Second)
	after := windowFacts(t, s.title)
	fmt.Printf("sebelum: %s\nsesudah: %s\n", before, after)
	if !hidden(after) {
		t.Fatalf("window should be off the desktop after Hide, got %q", after)
	}
	if !s.alive() {
		t.Fatal("the nested server must keep running while its window is hidden")
	}

	if err := s.Show(); err != nil {
		t.Fatalf("show: %v", err)
	}
	time.Sleep(2 * time.Second)
	back := windowFacts(t, s.title)
	if hidden(back) {
		t.Fatalf("window should be visible again after Show, got %q", back)
	}
}

// TestStartReusesRunningServer keeps one nested server per process: a second
// call must not build a second desktop.
func TestStartReusesRunningServer(t *testing.T) {
	requireDesktop(t)
	t.Setenv("DISPLAY", resolveHostDisplay())

	first, err := Start(800, 600)
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	defer func() {
		_ = first.Stop()
		currentMu.Lock()
		current = nil
		currentMu.Unlock()
	}()

	second, err := Start(800, 600)
	if err != nil {
		t.Fatalf("second start: %v", err)
	}
	if first.PID() != second.PID() {
		t.Fatalf("expected the running server to be reused: %d vs %d", first.PID(), second.PID())
	}
}

func TestFreeDisplaySkipsUsedNumbers(t *testing.T) {
	if resolveHostDisplay() == "" {
		t.Skip("no X desktop")
	}
	got, err := freeDisplay(resolveHostDisplay())
	if err != nil {
		t.Fatalf("freeDisplay: %v", err)
	}
	if got == resolveHostDisplay() {
		t.Fatalf("picked the desktop display %s", got)
	}
	if displayLive(got) {
		t.Fatalf("picked a display that is already running: %s", got)
	}
}

// TestCurrentAdoptsALeftoverServer covers a router restart: the process that
// started the nested server is gone, but the server is still running, and the
// new process has to find its window to hide or show it.
func TestCurrentAdoptsALeftoverServer(t *testing.T) {
	requireDesktop(t)
	t.Setenv("DISPLAY", resolveHostDisplay())

	s, err := Start(900, 650)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	window, err := s.hostWindow()
	if err != nil {
		t.Fatalf("host window: %v", err)
	}
	defer func() {
		_ = s.Stop()
		currentMu.Lock()
		current = nil
		currentMu.Unlock()
	}()

	// Forget the in-memory server, as a restart would.
	currentMu.Lock()
	current = nil
	currentMu.Unlock()

	adopted := Current()
	if adopted == nil {
		out, _ := exec.Command("xwininfo", "-root", "-tree").Output()
		t.Fatalf("a running nested server should be adopted; expecting title %q\nwindows:\n%s", s.title, out)
	}
	if got, err := adopted.hostWindow(); err != nil || got != window {
		t.Fatalf("adopted the wrong window: %v %v", got, err)
	}
	if err := adopted.Hide(); err != nil {
		t.Fatalf("hide through the adopted server: %v", err)
	}
	time.Sleep(1500 * time.Millisecond)
	if !hidden(windowFacts(t, adopted.title)) {
		t.Fatal("the adopted server should still be able to hide its window")
	}
}
