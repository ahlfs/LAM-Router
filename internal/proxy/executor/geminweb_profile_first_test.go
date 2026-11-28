package executor

// Regression: a profile that already holds a live session must never be
// overwritten by the stored cookie jar. Seeding replaced the device-bound
// cookies the login window created, and Google then served the signed-out page
// seconds later.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"lamrouter/internal/webdriver"
)

func TestGeminiProfileSessionIsNotOverwritten(t *testing.T) {
	requireBrowser(t)
	page := `<!doctype html><html><body>
<div id="composer-host"><div class="ql-editor" id="composer" contenteditable="true"></div></div>
</body></html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, page)
	}))
	defer srv.Close()
	t.Setenv("LAMROUTER_GEMINI_WEB_URL", srv.URL)

	var seeded atomic.Int32
	original := seedGeminiCookies
	seedGeminiCookies = func(sess *webdriver.Session, cookies []webdriver.Cookie) error {
		seeded.Add(1)
		return original(sess, cookies)
	}
	t.Cleanup(func() { seedGeminiCookies = original })

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	sess, err := webdriver.Launch(ctx, geminiLaunchOpts())
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	defer sess.Close()

	if err := geminiOpenWithCookie(sess, ctx, "__Secure-1PSID=storedjar; SID=storedjar"); err != nil {
		t.Fatalf("a signed-in page must open without the stored jar: %v", err)
	}
	if n := seeded.Load(); n != 0 {
		t.Errorf("the stored jar was seeded %d time(s) over a live profile session", n)
	}
}

func TestGeminiStoredJarIsFallbackForSignedOutProfile(t *testing.T) {
	requireBrowser(t)
	// The page stays anonymous no matter what, so the only observable is that
	// the stored jar was tried before the failure was reported.
	page := `<!doctype html><html><body>
<a href="https://accounts.google.com/ServiceLogin">Sign in</a>
<div class="ql-editor" contenteditable="true"></div></body></html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, page)
	}))
	defer srv.Close()
	t.Setenv("LAMROUTER_GEMINI_WEB_URL", srv.URL)

	var seeded atomic.Int32
	original := seedGeminiCookies
	seedGeminiCookies = func(sess *webdriver.Session, cookies []webdriver.Cookie) error {
		seeded.Add(1)
		return original(sess, cookies)
	}
	t.Cleanup(func() { seedGeminiCookies = original })

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	sess, err := webdriver.Launch(ctx, geminiLaunchOpts())
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	defer sess.Close()

	err = geminiOpenWithCookie(sess, ctx, "__Secure-1PSID=storedjar")
	if err == nil {
		t.Fatal("an anonymous page must not open a session")
	}
	if n := seeded.Load(); n == 0 {
		t.Error("the stored jar was never seeded for a signed-out profile")
	}
}
