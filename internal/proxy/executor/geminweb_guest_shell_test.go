package executor

// Regression: the guest shell and a restored session render the same composer.
// The sign-in link arrives with the server HTML and is removed only after the
// stored session is applied, so sampling it once reported "signed out" on a
// page that was about to show the account — which is what made the request
// right after a successful turn fail.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"lamrouter/internal/webdriver"
)

func TestGeminiGuestShellIsNotTakenAsSignedOut(t *testing.T) {
	requireBrowser(t)
	page := `<!doctype html><html><body>
<a id="signin" href="https://accounts.google.com/ServiceLogin">Sign in</a>
<div class="ql-editor" contenteditable="true"></div>
<script>
setTimeout(function () {
  var el = document.getElementById('signin');
  if (el) { el.remove(); }
}, 1200);
</script>
</body></html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, page)
	}))
	defer srv.Close()
	t.Setenv("LAMROUTER_GEMINI_WEB_URL", srv.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	sess, err := webdriver.Launch(ctx, geminiLaunchOpts())
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	defer sess.Close()

	if err := geminiOpenWithCookie(sess, ctx, ""); err != nil {
		t.Fatalf("a page that restores its session must open: %v", err)
	}
}

func TestGeminiPermanentGuestIsReportedAfterTheGraceWindow(t *testing.T) {
	requireBrowser(t)
	// The sign-in link never goes away, so the answer must stay "signed out" —
	// the grace window only delays it, it does not hide it.
	page := `<!doctype html><html><body>
<a href="https://accounts.google.com/ServiceLogin">Sign in</a>
<div class="ql-editor" contenteditable="true"></div>
</body></html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, page)
	}))
	defer srv.Close()
	t.Setenv("LAMROUTER_GEMINI_WEB_URL", srv.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	sess, err := webdriver.Launch(ctx, geminiLaunchOpts())
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	defer sess.Close()

	start := time.Now()
	err = geminiOpenWithCookie(sess, ctx, "")
	elapsed := time.Since(start)

	if !errors.Is(err, errGeminiSignedOut) {
		t.Fatalf("want a signed-out error, got %v", err)
	}
	if elapsed < geminiSignOutGrace-time.Second {
		t.Fatalf("the page was judged after %s, before the %s grace window", elapsed, geminiSignOutGrace)
	}
}
