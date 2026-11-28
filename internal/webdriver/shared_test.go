package webdriver

import (
	"context"
	"testing"
	"time"
)

// TestAcquireSharedReusesBrowser proves the lease hands back the same browser
// for a second request instead of launching a new process. That is the whole
// point of the lease: a fresh Chromium per turn makes the site read the session
// as arriving from another device.
func TestAcquireSharedReusesBrowser(t *testing.T) {
	if !displayAvailable() {
		t.Skip("no display")
	}
	opts := Options{ProfileDir: t.TempDir(), Visible: true}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	first, release, err := AcquireShared(ctx, opts, time.Minute)
	if err != nil {
		t.Fatalf("AcquireShared first: %v", err)
	}
	release()

	second, release2, err := AcquireShared(ctx, opts, time.Minute)
	if err != nil {
		t.Fatalf("AcquireShared second: %v", err)
	}
	if first != second {
		t.Fatalf("lease launched a second browser: first=%p second=%p", first, second)
	}
	release2()

	CloseShared()

	third, release3, err := AcquireShared(ctx, opts, time.Minute)
	if err != nil {
		t.Fatalf("AcquireShared after CloseShared: %v", err)
	}
	if third == first {
		t.Fatal("CloseShared did not retire the browser")
	}
	release3()
	CloseShared()
}

// TestSharedLeaseIdleRetires checks that an idle lease closes itself, so a
// router with no traffic does not keep a browser resident.
func TestSharedLeaseIdleRetires(t *testing.T) {
	if !displayAvailable() {
		t.Skip("no display")
	}
	opts := Options{ProfileDir: t.TempDir(), Visible: true}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	sess, release, err := AcquireShared(ctx, opts, 600*time.Millisecond)
	if err != nil {
		t.Fatalf("AcquireShared: %v", err)
	}
	release()

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := sess.EvalRaw(ctx, "1", 2*time.Second); err != nil {
			return // browser is gone, as intended
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatal("idle lease kept the browser alive")
}
