package webcookie

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

// The sign-in gate is the difference between "a cookie exists" and "the
// operator finished signing in". Google writes __Secure-1PSID before it decides
// whether the account may use Gemini, so a presence-only harvest returns a
// session that the next step rejects. These fixtures are the pages the gate has
// to tell apart.
func TestGeminiSignedInGate(t *testing.T) {
	if testing.Short() {
		t.Skip("needs a browser")
	}
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		return "file://" + p
	}

	// Signed out: Google serves a working anonymous chat, so the composer is
	// present — only the sign-in link and the banner give it away.
	guestURL := write("guest.html", `<html><body>
	  <a href="https://accounts.google.com/ServiceLogin?continue=x">Sign in</a>
	  <div class="ql-editor" contenteditable="true"></div>
	  <p>Sign in to save activity</p>
	</body></html>`)

	// Signed in: composer, no sign-in link, no banner.
	signedURL := write("signed.html", `<html><body>
	  <div class="ql-editor" contenteditable="true"></div>
	  <button>Settings</button>
	</body></html>`)

	// Blocked: the account gate Google shows after the password is accepted.
	verifyURL := write("verify.html", `<html><body>
	  <h1>Verify your account</h1>
	  <p>This account needs verification before it can use Gemini.</p>
	</body></html>`)

	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.Flag("headless", true),
		chromedp.Flag("no-first-run", true),
		chromedp.Flag("no-default-browser-check", true),
		chromedp.UserDataDir(t.TempDir()),
	)
	if path := browserPath(); path != "" {
		opts = append(opts, chromedp.ExecPath(path))
	}
	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.Background(), opts...)
	defer cancelAlloc()
	ctx, cancelBrowser := chromedp.NewContext(allocCtx)
	defer cancelBrowser()
	ctx, cancelTimeout := context.WithTimeout(ctx, 90*time.Second)
	defer cancelTimeout()

	if _, err := chromedp.Run(ctx, chromedp.Navigate("about:blank")); err != nil {
		t.Fatalf("launch browser: %v", err)
	}

	check := func(name, url string, wantSignedIn bool, wantIssue string) {
		if _, err := chromedp.Run(ctx, chromedp.Navigate(url)); err != nil {
			t.Fatalf("%s: navigate: %v", name, err)
		}
		if got := signedIn(ctx, GeminiWebLogin); got != wantSignedIn {
			t.Errorf("%s: signedIn = %v, want %v", name, got, wantSignedIn)
		}
		rule, found := loginBlocker(ctx, GeminiWebLogin)
		if wantIssue == "" {
			if found {
				t.Errorf("%s: unexpected issue %q", name, rule.Message)
			}
			return
		}
		if !found {
			t.Errorf("%s: expected the page to be reported as blocked", name)
			return
		}
		if !strings.Contains(rule.Message, wantIssue) {
			t.Errorf("%s: message = %q, want it to mention %q", name, rule.Message, wantIssue)
		}
	}

	check("guest", guestURL, false, "")
	check("signed-in", signedURL, true, "")
	check("verify-wall", verifyURL, false, "verify itself")
}
