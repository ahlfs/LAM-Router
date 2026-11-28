package webdriver

// A site that signs a browser in keeps that session alive only while the window
// that created it runs, so the window cannot be closed. It does not have to sit
// on the operator's desktop: moving it past the right edge of every monitor
// leaves the process, the profile lock and the rendered page untouched while
// the desktop stays clear.
//
// Hiding is not the same thing and is not used here. A minimised or unmapped
// window reports visibilityState "hidden", and both the pages this package
// drives and Chromium's own timer throttling behave differently for a hidden
// page. An off-screen window still counts as visible, so the composer keeps
// rendering and a submitted prompt still produces a reply.
//
// Where the desktop is wider than any fixed guess, the edge is asked for
// instead of assumed: a window parked at a hard-coded distance lands on the
// second monitor of a two-monitor desktop, which is exactly what an operator
// sees as "the window still shows up".

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/chromedp/chromedp"
)

const (
	// offscreenWindowY keeps the window below the menu bar and clear of the
	// top edge, where some panels reserve space.
	offscreenWindowY = 60
	// offscreenMargin is the distance kept past the desktop edge, so a border
	// or a shadow cannot reach back onto a monitor.
	offscreenMargin = 200
	// offscreenFallbackX is used when the platform does not say how wide the
	// desktop is. It sits past any single-monitor setup.
	offscreenFallbackX = 6000
	offscreenWidth     = 1280
	offscreenHeight    = 900
)

// OffscreenEnabled reports whether browser windows should be parked outside the
// desktop. LAMROUTER_BROWSER_OFFSCREEN=0 keeps them on screen, which is what
// someone watching the automation from the same machine wants.
func OffscreenEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LAMROUTER_BROWSER_OFFSCREEN"))) {
	case "0", "false", "off", "no":
		return false
	}
	return true
}

// OffscreenOrigin returns the position that puts a browser window past the
// right edge of this desktop. It is exported so the launch flag and a later
// move agree on the same place.
func OffscreenOrigin() (int, int) {
	x := offscreenFallbackX
	if right, ok := desktopRight(); ok && right+offscreenMargin > x {
		x = right + offscreenMargin
	}
	return x, offscreenWindowY
}

// parkOffscreen takes a borrowed window out of sight when the caller asked for
// it. A failure is not fatal: the browser works wherever its window sits, and
// keeping it out of the way is a comfort, not a requirement.
func parkOffscreen(sess *Session, opts Options) {
	if sess == nil || !opts.Offscreen || !OffscreenEnabled() {
		return
	}
	// On a nested desktop the whole screen is one window of the real desktop,
	// so hiding that window is what takes the browser off the screen. Moving
	// the browser's own window would only move it inside the nested screen.
	if sess.nested {
		if err := hideNestedHost(); err != nil {
			fmt.Printf("[browser] nested window stays on screen: %v\n", err)
		}
		return
	}
	if err := sess.MoveWindowOffscreen(); err != nil {
		fmt.Printf("[browser] window stays on screen: %v\n", err)
	}
}

// windowBounds is the position a browser reports for a window it owns.
type windowBounds struct {
	Left int `json:"left"`
	Top  int `json:"top"`
}

// MoveWindowOffscreen drags the window holding this session's tab past the
// right edge of the desktop. Only the position changes: the page still reports
// itself as visible and keeps running.
func (s *Session) MoveWindowOffscreen() error {
	if s == nil || s.browserCtx == nil {
		return fmt.Errorf("browser: no session to move")
	}
	x, y := OffscreenOrigin()
	// The result is read back, because a window manager may refuse the
	// request. A silent refusal is what made an earlier version claim the
	// window was out of sight while the operator watched it on screen.
	var landed windowBounds
	_, err := chromedp.Run(s.browserCtx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		if t == nil {
			return fmt.Errorf("browser: no tab to move")
		}
		var win struct {
			WindowID int64 `json:"windowId"`
		}
		// The session's own target is named explicitly: a browser can hold
		// several windows, and this call must move the one that carries the
		// page being driven.
		if err := t.Call(ctx, "Browser.getWindowForTarget", map[string]any{"targetId": string(t.TargetID)}, &win); err != nil {
			return err
		}
		if win.WindowID == 0 {
			return fmt.Errorf("browser: the browser named no window for this tab")
		}
		if err := t.Call(ctx, "Browser.setWindowBounds", map[string]any{
			"windowId": win.WindowID,
			"bounds": map[string]any{
				"left":        x,
				"top":         y,
				"width":       offscreenWidth,
				"height":      offscreenHeight,
				"windowState": "normal",
			},
		}, nil); err != nil {
			return err
		}
		var got struct {
			Bounds *windowBounds `json:"bounds"`
		}
		if err := t.Call(ctx, "Browser.getWindowBounds", map[string]any{"windowId": win.WindowID}, &got); err != nil {
			return err
		}
		if got.Bounds != nil {
			landed = *got.Bounds
		}
		return nil
	}))
	if err != nil {
		return fmt.Errorf("browser: move the window off the desktop: %w", err)
	}
	if landed.Left != x || landed.Top != y {
		fmt.Printf("[browser] the desktop put the window at %d,%d instead of %d,%d: it may still be on a monitor\n",
			landed.Left, landed.Top, x, y)
	}
	return nil
}
