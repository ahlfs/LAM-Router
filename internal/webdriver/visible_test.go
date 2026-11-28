package webdriver

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A credential harvested in a visible window cannot be replayed from headless
// Chromium: the headless user agent carries "HeadlessChrome", which the issuing
// site reads as a different browser and answers by dropping the session. This
// test holds Options.Visible to its promise, because a silent regression here
// looks exactly like "the site revoked the account".
func TestVisibleLaunchOmitsHeadlessToken(t *testing.T) {
	if !displayAvailable() {
		t.Skip("no display: a visible window cannot start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	sess, err := Launch(ctx, Options{Visible: true})
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	defer sess.Close()

	var ua string
	if err := sess.EvalInto(ctx, `navigator.userAgent`, &ua); err != nil {
		t.Fatalf("read user agent: %v", err)
	}
	t.Logf("visible user agent: %s", ua)
	if strings.Contains(ua, "HeadlessChrome") {
		t.Fatalf("visible launch advertised %q", ua)
	}
}

// The default stays headless, so a provider that never needed a window keeps
// its cheap launch.
func TestDefaultLaunchIsHeadless(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	sess, err := Launch(ctx, Options{})
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	defer sess.Close()

	var ua string
	if err := sess.EvalInto(ctx, `navigator.userAgent`, &ua); err != nil {
		t.Fatalf("read user agent: %v", err)
	}
	t.Logf("default user agent: %s", ua)
	if !strings.Contains(ua, "HeadlessChrome") {
		t.Fatalf("default launch advertised %q, want a headless browser", ua)
	}
}
