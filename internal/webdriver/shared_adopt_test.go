package webdriver

import (
	"context"
	"testing"
	"time"
)

// TestAdoptSharedSurvivesParentCancel is the regression for a lease that looked
// dead seconds after a successful sign-in. The harvest runs inside a job
// goroutine that cancels its context the moment the credential is returned,
// while the browser keeps running because it is detached from the process tree.
// If the control channel stayed bound to that job context, the first request
// would fail its liveness probe, launch a second Chromium on the same profile,
// and die with "Opening in existing browser session".
func TestAdoptSharedSurvivesParentCancel(t *testing.T) {
	requireBrowser(t)

	dir := t.TempDir()
	t.Cleanup(func() {
		CloseShared()
		_ = KillDetached(dir)
	})

	parent, cancelParent := context.WithCancel(context.Background())
	launchCtx, cancelLaunch := context.WithTimeout(parent, 90*time.Second)
	defer cancelLaunch()

	opts := Options{ProfileDir: dir, Timeout: 60 * time.Second}
	sess, err := LaunchDetached(launchCtx, opts)
	if err != nil {
		cancelParent()
		t.Fatalf("detached launch: %v", err)
	}

	opts.Persist = true
	adopted := AdoptShared(opts, sess.BrowserContext(), sess.Close)

	// The job returns and cancels its context, exactly like web_login_jobs.go.
	cancelParent()

	acquired, release, err := AcquireShared(context.Background(), opts, 0)
	if err != nil {
		t.Fatalf("lease could not use the adopted browser: %v", err)
	}
	defer release()
	if acquired != adopted {
		t.Fatalf("lease returned a different session: adopted=%p acquired=%p", adopted, acquired)
	}
	if _, err := acquired.EvalRaw(context.Background(), "1+1", 10*time.Second); err != nil {
		t.Fatalf("adopted browser no longer answers after the job context died: %v", err)
	}
}
