package webcookie

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/chromedp/cdproto/storage"
	"github.com/chromedp/chromedp"
)

// TestPersistSessionCookiesMakesThemDurable locks the one property that keeps a
// browser-cookie provider signed in after the harvest window closes: the session
// cookie must come back with a positive expiry, and it must still be in the jar
// after a restart. CDP reports a session cookie as expires=-1, so a filter that
// only rewrites expires==0 rewrites nothing and the profile reopens anonymous.
func TestPersistSessionCookiesMakesThemDurable(t *testing.T) {
	if testing.Short() {
		t.Skip("browser")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only the first visit sets the jar. A handler that re-issues the
		// cookies on every request would overwrite the durable copy with a
		// fresh session cookie and hide the bug under test.
		if r.URL.Path == "/" {
			// No Expires, no Max-Age: a session cookie.
			http.SetCookie(w, &http.Cookie{Name: "sessionprobe", Value: "kept", Path: "/", HttpOnly: true})
			// Already durable, so it must be left alone.
			http.SetCookie(w, &http.Cookie{Name: "persistprobe", Value: "kept", Path: "/", HttpOnly: true, Expires: time.Now().Add(time.Hour)})
		}
		fmt.Fprint(w, "<html><body>ok</body></html>")
	}))
	defer srv.Close()

	dir := t.TempDir()
	launch := func() (context.Context, context.CancelFunc) {
		opts := append([]chromedp.ExecAllocatorOption{}, chromedp.DefaultExecAllocatorOptions[:]...)
		opts = append(opts,
			chromedp.UserDataDir(dir),
			chromedp.Flag("password-store", "basic"),
			chromedp.Flag("no-first-run", true),
			chromedp.Flag("headless", true),
		)
		actx, acancel := chromedp.NewExecAllocator(context.Background(), opts...)
		ctx, ccancel := chromedp.NewContext(actx)
		return ctx, func() { ccancel(); acancel() }
	}

	ctx, stop := launch()
	if _, err := chromedp.Run(ctx, chromedp.Navigate(srv.URL)); err != nil {
		stop()
		t.Fatalf("navigate: %v", err)
	}
	res, err := chromedp.Call(ctx, storage.GetCookies, storage.GetCookiesParams{})
	if err != nil {
		stop()
		t.Fatalf("cookies: %v", err)
	}
	var before float64
	for _, c := range res.Cookies {
		if c.Name == "sessionprobe" {
			before = c.Expires
		}
	}
	if before > 0 {
		stop()
		t.Fatalf("fixture is wrong: sessionprobe already durable (expires=%v)", before)
	}

	n, err := persistSessionCookies(ctx, LoginSpec{Provider: "probe", CookieName: "127.0.0.1"}, res.Cookies)
	if err != nil {
		stop()
		t.Fatalf("persist: %v", err)
	}
	if n == 0 {
		stop()
		t.Fatalf("persist rewrote no cookies")
	}

	// The rewrite must be visible immediately, before any restart.
	after, err := chromedp.Call(ctx, storage.GetCookies, storage.GetCookiesParams{})
	if err != nil {
		stop()
		t.Fatalf("cookies after persist: %v", err)
	}
	var rewritten float64
	for _, c := range after.Cookies {
		if c.Name == "sessionprobe" {
			rewritten = c.Expires
		}
	}
	if rewritten <= 0 {
		stop()
		t.Fatalf("sessionprobe is still a session cookie after the rewrite (expires=%v)", rewritten)
	}
	t.Logf("sessionprobe expires went from %v to %v", before, rewritten)

	if err := chromedp.Cancel(ctx); err != nil {
		t.Logf("cancel: %v", err)
	}
	stop()
	// Chromium merges its cookie journal asynchronously while it shuts down.
	// Starting the next browser before that finishes would open the profile
	// mid-write.
	time.Sleep(2 * time.Second)

	ctx2, stop2 := launch()
	defer stop2()
	if _, err := chromedp.Run(ctx2, chromedp.Navigate(srv.URL+"/after")); err != nil {
		t.Fatalf("navigate2: %v", err)
	}
	res2, err := chromedp.Call(ctx2, storage.GetCookies, storage.GetCookiesParams{})
	if err != nil {
		t.Fatalf("cookies2: %v", err)
	}
	persisted := false
	for _, c := range res2.Cookies {
		if c.Name == "sessionprobe" && c.Expires > 0 {
			persisted = true
		}
	}
	if !persisted {
		t.Fatalf("sessionprobe did not survive the restart with a real expiry")
	}
}

// TestPersistSessionCookiesLeavesDurableCookiesAlone proves the filter does not
// rewrite cookies that already carry an expiry, so a harvest cannot shorten a
// two-year Google cookie down to thirty days.
func TestPersistSessionCookiesLeavesDurableCookiesAlone(t *testing.T) {
	if testing.Short() {
		t.Skip("browser")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "durable", Value: "v", Path: "/", Expires: time.Now().Add(700 * 24 * time.Hour)})
		fmt.Fprint(w, "<html><body>ok</body></html>")
	}))
	defer srv.Close()

	ctx, stop := chromedp.NewExecAllocator(context.Background(),
		append(chromedp.DefaultExecAllocatorOptions[:],
			chromedp.UserDataDir(t.TempDir()),
			chromedp.Flag("headless", true),
		)...)
	defer stop()
	bctx, bstop := chromedp.NewContext(ctx)
	defer bstop()

	if _, err := chromedp.Run(bctx, chromedp.Navigate(srv.URL)); err != nil {
		t.Fatalf("navigate: %v", err)
	}
	res, err := chromedp.Call(bctx, storage.GetCookies, storage.GetCookiesParams{})
	if err != nil {
		t.Fatalf("cookies: %v", err)
	}
	n, err := persistSessionCookies(bctx, LoginSpec{Provider: "probe", CookieName: "127.0.0.1"}, res.Cookies)
	if err != nil {
		t.Fatalf("persist: %v", err)
	}
	if n != 0 {
		t.Fatalf("rewrote %d already-durable cookies, want 0", n)
	}
}
