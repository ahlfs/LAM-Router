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

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/chromedp/chromedp"
)

const (
	// offscreenWindowX sits past the right edge of any plausible desktop. The
	// window manager may clamp the request; the result is still off-screen,
	// which is all this needs.
	offscreenWindowX = 6000
	offscreenWindowY = 60
	offscreenWidth   = 1280
	offscreenHeight  = 900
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

// parkOffscreen moves a borrowed window out of sight when the caller asked for
// it. A failure is not fatal: the browser works wherever its window sits, and
// keeping it out of the way is a comfort, not a requirement.
func parkOffscreen(sess *Session, opts Options) {
	if sess == nil || !opts.Offscreen || !OffscreenEnabled() {
		return
	}
	if err := sess.MoveWindowOffscreen(); err != nil {
		fmt.Printf("[browser] window stays on screen: %v\n", err)
	}
}

// MoveWindowOffscreen drags the window holding this session's tab past the
// right edge of the desktop. Only the position changes: the page still reports
// itself as visible and keeps running.
func (s *Session) MoveWindowOffscreen() error {
	if s == nil || s.browserCtx == nil {
		return fmt.Errorf("browser: no session to move")
	}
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
		return t.Call(ctx, "Browser.setWindowBounds", map[string]any{
			"windowId": win.WindowID,
			"bounds": map[string]any{
				"left":        offscreenWindowX,
				"top":         offscreenWindowY,
				"width":       offscreenWidth,
				"height":      offscreenHeight,
				"windowState": "normal",
			},
		}, nil)
	}))
	if err != nil {
		return fmt.Errorf("browser: move the window off the desktop: %w", err)
	}
	return nil
}
