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
		{".uncensored.com", ".uncensored.com", true},
		{"uncensored.com", ".uncensored.com", true},
		{".clerk.uncensored.com", ".uncensored.com", true},
		{".eviluncensored.com", ".uncensored.com", false},
		{".perplexity.ai", ".perplexity.ai", true},
		{".chat.deepseek.com", ".deepseek.com", true},
		{".example.com", ".uncensored.com", false},
	}
	for _, c := range cases {
		if got := DomainMatches(c.host, c.spec); got != c.want {
			t.Errorf("DomainMatches(%q, %q) = %v, want %v", c.host, c.spec, got, c.want)
		}
	}
}

func TestCookieHeaderKeepsOnlyWantedNames(t *testing.T) {
	jar := []*network.Cookie{
		{Name: "__client", Value: "abc", Domain: ".uncensored.com", Path: "/"},
		{Name: "__client_uat", Value: "1700000000", Domain: ".uncensored.com", Path: "/"},
		{Name: "cf_clearance", Value: "clear", Domain: ".uncensored.com", Path: "/"},
		{Name: "analytics", Value: "should-not-appear", Domain: ".uncensored.com", Path: "/"},
		// A duplicate name must appear once.
		{Name: "__client", Value: "duplicate", Domain: ".uncensored.com", Path: "/"},
	}
	got := cookieHeader(jar, map[string]bool{
		"__client": true, "__client_uat": true, "cf_clearance": true,
	}, ".uncensored.com")
	want := "__client=abc; __client_uat=1700000000; cf_clearance=clear"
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

func TestUCSpecRejectsAnonymousSession(t *testing.T) {
	var uatValidate func(string) bool
	for _, src := range UCWebLogin.Sources {
		if src.Name == "__client_uat" {
			uatValidate = src.Validate
		}
	}
	if uatValidate == nil {
		t.Fatal("uc-web spec has no __client_uat validator")
	}
	// Clerk hands these to visitors who never signed in.
	for _, v := range []string{"0", "", " "} {
		if uatValidate(v) {
			t.Errorf("__client_uat %q must be rejected", v)
		}
	}
	if !uatValidate("1700000000") {
		t.Error("a real timestamp must be accepted")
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
	for _, id := range []string{"perplexity-web", "uc-web", "  UC-WEB  "} {
		if _, ok := GetLoginSpec(id); !ok {
			t.Errorf("GetLoginSpec(%q) not found", id)
		}
	}
	if _, ok := GetLoginSpec("deepseek-web"); ok {
		t.Error("deepseek-web keeps its own localStorage harvester and must not gain a cookie spec")
	}
}
