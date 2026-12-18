package webcookie

// Unit tests for the parts of the harvester that do not need a browser: domain
// filtering, jar rendering, and the per-provider validation rules. The browser
// loop itself is covered by the smoke test that is skipped unless an operator
// asks for it.

import (
	"testing"

	"github.com/chromedp/cdproto/network"
)

func TestDomainMatches(t *testing.T) {
	cases := []struct {
		host, spec string
		want       bool
	}{
		{".perplexity.ai", ".perplexity.ai", true},
		{"perplexity.ai", ".perplexity.ai", true},
		{".clerk.perplexity.ai", ".perplexity.ai", true},
		{".evilperplexity.ai", ".perplexity.ai", false},
		{".chat.deepseek.com", ".deepseek.com", true},
		{".example.com", ".perplexity.ai", false},
	}
	for _, c := range cases {
		if got := DomainMatches(c.host, c.spec); got != c.want {
			t.Errorf("DomainMatches(%q, %q) = %v, want %v", c.host, c.spec, got, c.want)
		}
	}
}

func TestCookieHeaderKeepsOnlyWantedNames(t *testing.T) {
	jar := []*network.Cookie{
		{Name: "__Secure-next-auth.session-token", Value: "abc", Domain: ".perplexity.ai", Path: "/"},
		{Name: "cf_clearance", Value: "clear", Domain: ".perplexity.ai", Path: "/"},
		{Name: "analytics", Value: "should-not-appear", Domain: ".perplexity.ai", Path: "/"},
		// A duplicate name must appear once.
		{Name: "cf_clearance", Value: "duplicate", Domain: ".perplexity.ai", Path: "/"},
	}
	got := cookieHeader(jar, map[string]bool{
		"__Secure-next-auth.session-token": true, "cf_clearance": true,
	}, ".perplexity.ai")
	want := "__Secure-next-auth.session-token=abc; cf_clearance=clear"
	if got != want {
		t.Fatalf("cookieHeader = %q, want %q", got, want)
	}
}

// A browser jar is shared by every site: the same cookie name exists on sibling
// hosts and on several paths. Sending a sibling's value makes the session fail
// in a way that looks unrelated to the cookie, so the domain and path are part
// of the selection.
func TestCookieHeaderPicksTheMostSpecificCookie(t *testing.T) {
	jar := []*network.Cookie{
		{Name: "SID", Value: "youtube", Domain: ".youtube.com", Path: "/"},
		{Name: "SID", Value: "google", Domain: ".google.com", Path: "/"},
		{Name: "SID", Value: "deep", Domain: ".google.com", Path: "/app"},
		{Name: "HSID", Value: "accounts", Domain: "accounts.google.com", Path: "/"},
	}
	got := cookieHeader(jar, map[string]bool{"SID": true, "HSID": true}, ".google.com")
	want := "SID=deep; HSID=accounts"
	if got != want {
		t.Fatalf("cookieHeader = %q, want %q", got, want)
	}
}

func TestPerplexitySpecMode(t *testing.T) {
	if PerplexityLogin.Mode != CookieValue {
		t.Fatalf("perplexity mode = %q, want %q", PerplexityLogin.Mode, CookieValue)
	}
	if PerplexityLogin.CredentialCookie != "__Secure-next-auth.session-token" {
		t.Fatalf("credential cookie = %q", PerplexityLogin.CredentialCookie)
	}
	src := PerplexityLogin.Sources[0]
	if src.Validate("short") {
		t.Error("a short token must be rejected")
	}
	if !src.Validate("0123456789abcdefghijklmnop") {
		t.Error("a long token must be accepted")
	}
}

func TestLoginSpecsLookup(t *testing.T) {
	for _, id := range []string{"perplexity-web", "  PERPLEXITY-WEB  "} {
		if _, ok := GetLoginSpec(id); !ok {
			t.Errorf("GetLoginSpec(%q) not found", id)
		}
	}
	for _, id := range []string{"deepseek-web", "uc-web"} {
		if _, ok := GetLoginSpec(id); ok {
			t.Errorf("GetLoginSpec(%q) must not exist: the provider has no cookie login", id)
		}
	}
}
