package webdriver

// The persistent browser is the credential for sites that refuse a replayed
// cookie jar, so the two properties that matter are checked here:
//
//  1. the process outlives the session that started it, and
//  2. the next launch attaches to that same process instead of starting a
//     second one (which Chromium would refuse on a shared profile).

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestPersistentBrowserSurvivesSession is the point of the whole feature: the
// window that signed in has to still be there after the request that opened it
// ends.
func TestPersistentBrowserSurvivesSession(t *testing.T) {
	if BrowserPath() == "" {
		t.Skip("no Chromium binary found")
	}
	dir := t.TempDir()

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	sess, err := Launch(ctx, Options{ProfileDir: dir, Persist: true, Timeout: 60 * time.Second})
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	sess.Close()

	wsURL, ok := devToolsAddr(dir)
	if !ok {
		t.Fatal("the persistent browser wrote no DevToolsActivePort")
	}
	if !browserAnswers(wsURL) {
		t.Fatal("the browser did not survive Close")
	}

	// A second launch must attach. Chromium refuses a second process on one
	// profile, so a launch that started its own would fail rather than hang.
	again, err := Launch(ctx, Options{ProfileDir: dir, Persist: true, Timeout: 60 * time.Second})
	if err != nil {
		t.Fatalf("second launch did not attach: %v", err)
	}
	secondURL, _ := devToolsAddr(dir)
	again.Close()

	if secondURL != wsURL {
		t.Fatalf("second launch reached a different browser: %q then %q", wsURL, secondURL)
	}
	if err := ClosePersistentBrowsers(dir); err != nil {
		t.Fatalf("close persistent: %v", err)
	}

	deadline := time.Now().Add(20 * time.Second)
	for browserAnswers(wsURL) {
		if time.Now().After(deadline) {
			t.Fatal("the browser was still answering after ClosePersistentBrowsers")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// TestNonPersistentBrowserStillCloses keeps the old behaviour honest: a
// throwaway browser must not leak a process.
func TestNonPersistentBrowserStillCloses(t *testing.T) {
	if BrowserPath() == "" {
		t.Skip("no Chromium binary found")
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	sess, err := Launch(ctx, Options{ProfileDir: dir, Timeout: 60 * time.Second})
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	sess.Close()

	if _, ok := devToolsAddr(dir); ok {
		// A non-persistent launch never writes the file; if a stray one exists
		// the browser is also still up, which is the leak this guards against.
		if wsURL, _ := devToolsAddr(dir); browserAnswers(wsURL) {
			t.Fatal("a non-persistent browser outlived Close")
		}
	}
	if os.Getenv("LAMROUTER_VERBOSE") != "" {
		t.Log("throwaway browser closed")
	}
}
