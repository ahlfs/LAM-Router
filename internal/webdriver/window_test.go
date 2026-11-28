package webdriver

// An off-screen window is a comfort with a catch: the page must keep behaving
// as if someone were watching it. These tests pin both halves — the window
// moves past the desktop, and the page still reports itself as visible and
// still answers script afterwards.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

func TestOffscreenEnabledParsesEnv(t *testing.T) {
	cases := map[string]bool{
		"":      true,
		"1":     true,
		"on":    true,
		"0":     false,
		"false": false,
		"OFF":   false,
		"no":    false,
	}
	for value, want := range cases {
		t.Setenv("LAMROUTER_BROWSER_OFFSCREEN", value)
		if got := OffscreenEnabled(); got != want {
			t.Errorf("LAMROUTER_BROWSER_OFFSCREEN=%q: got %t, want %t", value, got, want)
		}
	}
}

// TestOffscreenWindowLeavesTheDesktop moves a real window and then asks the page
// what it thinks of its own visibility. A hidden window would answer "hidden",
// and the sites this package drives stop rendering for a hidden page.
func TestOffscreenWindowLeavesTheDesktop(t *testing.T) {
	if BrowserPath() == "" {
		t.Skip("no Chromium binary found")
	}
	if !displayAvailable() {
		t.Skip("no display to park a window on")
	}
	t.Setenv("LAMROUTER_BROWSER_OFFSCREEN", "1")

	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	sess, err := Launch(ctx, Options{ProfileDir: dir, Persist: true, Visible: true, Offscreen: true, Timeout: 60 * time.Second})
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	defer func() {
		sess.Close()
		if err := KillDetached(dir); err != nil {
			t.Logf("kill detached: %v", err)
		}
	}()

	if err := sess.MoveWindowOffscreen(); err != nil {
		t.Fatalf("move the window: %v", err)
	}

	left, err := sess.windowLeft(ctx)
	if err != nil {
		t.Fatalf("read the window position: %v", err)
	}
	if left < 1920 {
		t.Fatalf("the window is still on the desktop: left=%d", left)
	}

	got, err := sess.EvalRaw(ctx, `document.visibilityState`, 10*time.Second)
	if err != nil {
		t.Fatalf("the page stopped answering after the move: %v", err)
	}
	if !strings.Contains(string(got), "visible") {
		t.Fatalf("an off-screen window must still count as visible, got %s", got)
	}
	sum, err := sess.EvalRaw(ctx, `1 + 1`, 10*time.Second)
	if err != nil {
		t.Fatalf("script after the move: %v", err)
	}
	if strings.TrimSpace(string(sum)) != "2" {
		t.Fatalf("script after the move returned %s", sum)
	}
}

// windowLeft asks the browser where the window of this session's tab sits.
func (s *Session) windowLeft(ctx context.Context) (int64, error) {
	var left int64
	_, err := chromedp.Run(s.browserCtx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		var win struct {
			WindowID int64 `json:"windowId"`
		}
		if err := t.Call(ctx, "Browser.getWindowForTarget", map[string]any{"targetId": string(t.TargetID)}, &win); err != nil {
			return err
		}
		var bounds struct {
			Bounds struct {
				Left *int64 `json:"left"`
			} `json:"bounds"`
		}
		if err := t.Call(ctx, "Browser.getWindowBounds", map[string]any{"windowId": win.WindowID}, &bounds); err != nil {
			return err
		}
		if bounds.Bounds.Left != nil {
			left = *bounds.Bounds.Left
		}
		return nil
	}))
	return left, err
}
