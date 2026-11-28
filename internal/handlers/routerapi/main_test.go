package routerapi

// TestMain keeps the handler tests away from the browser and from the
// operator's live profile.
//
// Two separate accidents motivated this, and both were expensive to diagnose
// because they imitate a product fault. A test that reached the real harvest
// reset the profile directory under ~/.lam-router/browser-profile, so a sign-in
// the operator had just completed was cleared by a background test run and the
// next chat reported a signed-out page. And a test that launched a browser left
// a Chromium process behind, because a detached browser is reparented to init
// and nothing reaps it.
//
// The credential step is therefore stubbed, and the profile directory is
// pointed at a temporary path as a second guard in case a future test calls the
// harvest directly.

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "lamrouter-routerapi-profile-")
	if err != nil {
		panic(err)
	}
	if err := os.Setenv("LAMROUTER_WEBCOOKIE_PROFILE_DIR", dir); err != nil {
		panic(err)
	}

	// The job plumbing is what these tests cover. The credential step is the
	// browser's business, and it is exercised in internal/webcookie and
	// internal/proxy/executor against throwaway profiles.
	runWebLogin = func(_ *RouterAPIHandler, _ context.Context, _ string, _ time.Duration) (webLoginResult, error) {
		return webLoginResult{}, nil
	}

	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
