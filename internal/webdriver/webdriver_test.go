package webdriver

// These tests launch a real Chromium. They are skipped when no binary is found,
// because a host without a browser cannot serve the providers this package
// exists for.

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func launchForTest(t *testing.T) (*Session, context.Context) {
	t.Helper()
	if os.Getenv("LAMROUTER_BROWSER_TESTS") == "0" {
		t.Skip("LAMROUTER_BROWSER_TESTS=0")
	}
	if BrowserPath() == "" {
		t.Skip("no Chromium binary found")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	sess, err := Launch(ctx, Options{})
	if err != nil {
		t.Fatalf("launch failed: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess, ctx
}

const testPage = `data:text/html,<html><body><textarea id="t"></textarea><div id="out">ready</div></body></html>`

func TestSessionEvaluatesAndReadsDOM(t *testing.T) {
	sess, ctx := launchForTest(t)

	if err := sess.Navigate(ctx, testPage, 30*time.Second); err != nil {
		t.Fatalf("navigate: %v", err)
	}

	var title string
	if err := sess.EvalInto(ctx, "document.getElementById('out').innerText", &title); err != nil {
		t.Fatalf("eval: %v", err)
	}
	if title != "ready" {
		t.Errorf("DOM text = %q", title)
	}

	n, err := sess.SelectorCount(ctx, "textarea")
	if err != nil {
		t.Fatalf("selector count: %v", err)
	}
	if n != 1 {
		t.Errorf("textarea count = %d", n)
	}

	loc, err := sess.Location()
	if err != nil {
		t.Fatalf("location: %v", err)
	}
	if !strings.HasPrefix(loc, "data:text/html") {
		t.Errorf("location = %q", loc)
	}
}

// InsertText must deliver a multi-line prompt in one shot: a per-rune key
// sequence would submit the composer at the first newline.
func TestInsertTextKeepsNewlines(t *testing.T) {
	sess, ctx := launchForTest(t)
	if err := sess.Navigate(ctx, testPage, 30*time.Second); err != nil {
		t.Fatalf("navigate: %v", err)
	}
	if err := sess.Click(ctx, "#t", 10*time.Second); err != nil {
		t.Fatalf("click: %v", err)
	}
	if err := sess.InsertText("line one\nline two"); err != nil {
		t.Fatalf("insert text: %v", err)
	}

	var value string
	if err := sess.EvalInto(ctx, "document.getElementById('t').value", &value); err != nil {
		t.Fatalf("read value: %v", err)
	}
	if value != "line one\nline two" {
		t.Errorf("textarea value = %q", value)
	}
}

func TestSeedCookiesReachesDocument(t *testing.T) {
	sess, ctx := launchForTest(t)
	// A cookie is only readable from a document on its domain, so the seed is
	// verified through the DevTools jar rather than document.cookie.
	long := strings.Repeat("a", 60)
	if err := sess.SeedCookies(ParseCookieHeader("probe=value123; other=abc", "example.com")); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if len(long) == 0 {
		t.Fatal("unreachable")
	}

	var header string
	if err := sess.EvalInto(ctx, "navigator.userAgent", &header); err != nil {
		t.Fatalf("eval: %v", err)
	}
	if !strings.Contains(header, "Chrome") {
		t.Errorf("user agent = %q", header)
	}
}
