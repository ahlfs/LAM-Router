//go:build linux

package webdriver

import "testing"

// TestDesktopRightMatchesTheXScreen proves the parking origin is derived from
// the desktop and not from a constant. The earlier constant landed on the
// second monitor of a two-monitor desktop, and the operator saw the window.
func TestDesktopRightMatchesTheXScreen(t *testing.T) {
	// The probe runs on the operator's session, so DISPLAY has to be resolved
	// first — a service has none, which is how this whole area of the code
	// started.
	if !displayAvailable() {
		t.Skip("no display to measure")
	}
	right, ok := desktopRight()
	if !ok {
		t.Skip("neither xdpyinfo nor xrandr reported a screen")
	}
	if right < 640 {
		t.Fatalf("desktop right edge measured as %d, which cannot be a real screen", right)
	}
	x, y := OffscreenOrigin()
	if x < right+offscreenMargin {
		t.Fatalf("parking origin %d does not clear the desktop edge %d plus margin %d", x, right, offscreenMargin)
	}
	if y != offscreenWindowY {
		t.Fatalf("vertical origin = %d, want %d", y, offscreenWindowY)
	}
}

// TestOffscreenOriginNeverMovesLeft keeps the fallback meaningful: when the
// desktop is narrower than the fallback the window must still be parked past
// any single monitor, never pulled back on screen.
func TestOffscreenOriginNeverMovesLeft(t *testing.T) {
	x, _ := OffscreenOrigin()
	if x < offscreenFallbackX {
		t.Fatalf("origin %d is closer than the fallback %d", x, offscreenFallbackX)
	}
}
