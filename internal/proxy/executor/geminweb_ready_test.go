package executor

// Regression: the gate used to accept a page as signed in as soon as the
// composer existed and no sign-in link was visible. The guest shell has both
// properties during its first paint — the banner and the link arrive after the
// composer — so a turn was typed into a page whose account context was not
// loaded yet, and the request answered as an anonymous session.
//
// Readiness is now positive evidence from Google's own bootstrap values plus a
// quiet network, so a guest page cannot pass the gate while it is still
// painting.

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

func TestGeminiDelayedGuestBannerIsNotTakenAsSignedIn(t *testing.T) {
	requireBrowser(t)
	// The composer is there immediately and the sign-in link only appears late,
	// which is exactly the shape of the real guest shell.
	page := `<!doctype html><html><body>
<div class="ql-editor" contenteditable="true"></div>
<script>
setTimeout(function () {
  var banner = document.createElement('div');
  banner.textContent = 'Sign in to save activity';
  document.body.appendChild(banner);
  var a = document.createElement('a');
  a.href = 'https://accounts.google.com/ServiceLogin';
  a.textContent = 'Sign in';
  document.body.appendChild(a);
}, 1500);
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

	start := time.Now()
	err = geminiOpenWithCookie(sess, ctx, "")
	elapsed := time.Since(start)

	if !errors.Is(err, errGeminiSignedOut) {
		t.Fatalf("a guest page must be refused, got %v after %s", err, elapsed)
	}
	if elapsed < 1500*time.Millisecond {
		t.Fatalf("the gate decided after %s, before the guest banner could paint", elapsed)
	}
}

func TestGeminiAccountBootstrapOpensTheComposer(t *testing.T) {
	requireBrowser(t)
	// S06Grb and SNlM0e are what Google writes once the stored session is
	// applied. A page that carries them is a loaded account, even without any
	// other marker.
	page := `<!doctype html><html><body>
<div class="ql-editor" contenteditable="true"></div>
<script>
setTimeout(function () {
  window.WIZ_global_data = { S06Grb: 'someone@example.com', SNlM0e: 'token-value' };
}, 900);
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

	start := time.Now()
	if err := geminiOpenWithCookie(sess, ctx, ""); err != nil {
		t.Fatalf("a page that restores its account must open: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= geminiSignOutGrace {
		t.Fatalf("the gate opened only after %s, which is the guest fallback — the account values were ignored", elapsed)
	}
}
