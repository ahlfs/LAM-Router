package webcookie

// Smoke test for the browser harness. It is opt-in because it launches a real
// Chromium window on the operator's desktop: run it with
//
//	DISPLAY=:1 LAMROUTER_HARVEST_SMOKE=1 go test ./internal/webcookie/ -run Smoke -v -timeout 120s
//
// A timeout error is a PASS: it proves the browser launched, navigated, and the
// poll loop ran. Only a launch or navigation failure fails the test.

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func TestHarvestSmoke(t *testing.T) {
	if os.Getenv("LAMROUTER_HARVEST_SMOKE") != "1" {
		t.Skip("set LAMROUTER_HARVEST_SMOKE=1 to launch a real browser")
	}
	if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		t.Skip("no graphical session in this environment")
	}
	t.Setenv("LAMROUTER_WEBCOOKIE_PROFILE_DIR", t.TempDir())

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	start := time.Now()
	token, err := HarvestDeepSeekToken(ctx, 12*time.Second)
	elapsed := time.Since(start)
	t.Logf("harvest finished in %s (token length %d)", elapsed, len(token))

	if err != nil {
		msg := err.Error()
		if strings.Contains(msg, "open the DeepSeek sign-in page") {
			t.Fatalf("browser failed to launch or navigate: %v", err)
		}
		if strings.Contains(msg, "no DeepSeek userToken appeared") {
			t.Log("expected timeout without a signed-in session: the window opened and was polled")
			return
		}
		t.Fatalf("unexpected harvest error: %v", err)
	}
	if len(token) < 20 {
		t.Fatalf("harvested a token that is too short: %d chars", len(token))
	}
	t.Log("harvested a live token from the existing browser profile")
}
