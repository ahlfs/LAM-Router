package webdriver

// The browser profile is the only long-lived state this package has, so its
// two guarantees are tested against a real Chromium: a session cookie written
// during one launch must still be there on the next, and two launches must not
// fight over the same directory.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func requireBrowser(t *testing.T) {
	t.Helper()
	if !browserAvailableForTest() {
		t.Skip("no Chromium binary found")
	}
}

func browserAvailableForTest() bool { return BrowserPath() != "" }

// cookieServer sets one persistent cookie on every request.
func cookieServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{
			Name:   "lr_probe",
			Value:  "kept",
			Path:   "/",
			MaxAge: 3600,
		})
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><body>probe</body></html>"))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func readProbeCookie(t *testing.T, sess *Session, ctx context.Context, url string) string {
	t.Helper()
	if err := sess.Navigate(ctx, url, 30*time.Second); err != nil {
		t.Fatalf("navigate: %v", err)
	}
	raw, err := sess.EvalRaw(ctx, `document.cookie`, 10*time.Second)
	if err != nil {
		t.Fatalf("read cookie: %v", err)
	}
	return string(raw)
}

func TestPersistentProfileKeepsCookiesAcrossLaunches(t *testing.T) {
	requireBrowser(t)
	dir := filepath.Join(t.TempDir(), "profile")
	srv := cookieServer(t)

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	first, err := Launch(ctx, Options{ProfileDir: dir})
	if err != nil {
		t.Fatalf("first launch: %v", err)
	}
	if got := readProbeCookie(t, first, ctx, srv.URL); !strings.Contains(got, "lr_probe=kept") {
		t.Fatalf("first launch did not receive the cookie: %s", got)
	}
	first.Close()

	second, err := Launch(ctx, Options{ProfileDir: dir})
	if err != nil {
		t.Fatalf("second launch: %v", err)
	}
	defer second.Close()

	// The second visit must still carry the cookie, which proves the first
	// browser merged its jar to disk instead of being killed with it in memory.
	if got := readProbeCookie(t, second, ctx, srv.URL); !strings.Contains(got, "lr_probe=kept") {
		t.Fatalf("cookie did not survive the close: %s", got)
	}
}

func TestSharedProfileSerialisesLaunches(t *testing.T) {
	requireBrowser(t)
	dir := filepath.Join(t.TempDir(), "profile")

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	first, err := Launch(ctx, Options{ProfileDir: dir})
	if err != nil {
		t.Fatalf("first launch: %v", err)
	}

	// A second launch on the same directory must wait, not fail. Chromium
	// refuses to start on a profile another process owns.
	acquired := make(chan error, 1)
	go func() {
		second, err := Launch(ctx, Options{ProfileDir: dir})
		if err == nil {
			second.Close()
		}
		acquired <- err
	}()

	select {
	case err := <-acquired:
		t.Fatalf("second launch did not wait for the profile lock: %v", err)
	case <-time.After(2 * time.Second):
	}

	first.Close()
	select {
	case err := <-acquired:
		if err != nil {
			t.Fatalf("second launch failed after the lock was released: %v", err)
		}
	case <-time.After(120 * time.Second):
		t.Fatal("second launch never acquired the profile lock")
	}
}
