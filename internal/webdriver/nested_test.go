package webdriver

// The nested desktop exists so the browser can leave the operator's screen
// without closing. These tests hold that promise: the window must be a real
// window that a person can type in, it must leave the desktop when hidden, and
// the page must still report itself as visible and still accept input.

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"lamrouter/internal/xdisplay"
)

func nestedTestReady(t *testing.T) {
	t.Helper()
	if !OffscreenEnabled() {
		t.Skip("LAMROUTER_BROWSER_OFFSCREEN disables the nested desktop")
	}
	if _, err := exec.LookPath("Xephyr"); err != nil {
		t.Skip("Xephyr is not installed")
	}
	if !displayAvailable() {
		t.Skip("no display to nest inside")
	}
}

// hostFacts reads the host window state with the desktop's own tools.
//
// The window is named by the server's own title, which carries the display
// number. Matching the bare prefix would also match a nested desktop another
// process is running — a test run would then report the state of the router's
// live window instead of its own.
func hostFacts(t *testing.T) string {
	t.Helper()
	server := xdisplay.Current()
	if server == nil {
		t.Fatal("no nested server is running, so there is no host window to read")
	}
	title := server.Title()
	if title == "" {
		t.Fatal("the nested server reported no window title")
	}
	out, err := exec.Command("xwininfo", "-root", "-tree").Output()
	if err != nil {
		return ""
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

// typeInto types through real Chromium input events, not through a DOM call,
// because a site that ignores synthetic events must still accept the input.
func typeInto(ctx context.Context, t *testing.T, sess *Session, selector, text string) string {
	t.Helper()
	if err := sess.FocusElement(ctx, selector, 10*time.Second); err != nil {
		t.Fatalf("focus %s: %v", selector, err)
	}
	// InsertText sends a real input event into the focused element.
	if err := sess.InsertText(text); err != nil {
		t.Fatalf("type: %v", err)
	}
	time.Sleep(400 * time.Millisecond)
	var got string
	if err := sess.EvalInto(ctx, `document.querySelector("`+selector+`").value`, &got); err != nil {
		t.Fatalf("read %s: %v", selector, err)
	}
	return got
}

// TestNestedBrowserLeavesTheDesktopAndKeepsTyping is the whole point of the
// package: hide the window, keep the browser.
func TestNestedBrowserLeavesTheDesktopAndKeepsTyping(t *testing.T) {
	nestedTestReady(t)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()

	sess, err := Launch(ctx, Options{ProfileDir: t.TempDir(), Visible: true, Nested: true})
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	defer sess.Close()
	defer func() {
		if s := xdisplay.Current(); s != nil {
			_ = s.Stop()
		}
	}()

	if !sess.nested {
		t.Fatal("a nested launch must mark the session as nested")
	}

	if err := sess.Navigate(ctx, `data:text/html,<input id=t style="font-size:30px">`, 30*time.Second); err != nil {
		t.Fatalf("navigate: %v", err)
	}
	before := hostFacts(t)
	if before == "" {
		t.Fatal("the nested window is not on the desktop while a person signs in")
	}
	if strings.Contains(before, "_NET_WM_STATE_HIDDEN") {
		t.Fatalf("the window should start visible, got %q", before)
	}
	if got := typeInto(ctx, t, sess, "#t", "abc"); got != "abc" {
		t.Fatalf("typing before hiding produced %q", got)
	}

	if err := HideNestedHost(); err != nil {
		t.Fatalf("hide: %v", err)
	}
	time.Sleep(2 * time.Second)

	after := hostFacts(t)
	if !strings.Contains(after, "_NET_WM_STATE_HIDDEN") && !strings.Contains(after, "IsUnMapped") {
		t.Fatalf("the window should leave the desktop, got %q", after)
	}

	var visibility string
	if err := sess.EvalInto(ctx, `document.visibilityState`, &visibility); err != nil {
		t.Fatalf("read visibility: %v", err)
	}
	if visibility != "visible" {
		t.Fatalf("the page must stay visible while hidden, got %q", visibility)
	}
	if got := typeInto(ctx, t, sess, "#t", "def"); got != "abcdef" {
		t.Fatalf("typing while hidden produced %q, want %q", got, "abcdef")
	}

	// Restoring the window must not need a new browser.
	if err := xdisplay.Current().Show(); err != nil {
		t.Fatalf("show: %v", err)
	}
	time.Sleep(1500 * time.Millisecond)
	if back := hostFacts(t); strings.Contains(back, "_NET_WM_STATE_HIDDEN") {
		t.Fatalf("the window should return to the desktop, got %q", back)
	}
}
