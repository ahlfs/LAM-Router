package webcookie

import (
	"reflect"
	"testing"

	"github.com/chromedp/cdproto/network"
)

func TestCookieNamesDropsValues(t *testing.T) {
	header := "SID=secret-a; __Secure-1PSID=secret-b; HSID=secret-c"
	got := CookieNames(header)
	want := []string{"HSID", "SID", "__Secure-1PSID"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("CookieNames = %#v, want %#v", got, want)
	}
	for _, name := range got {
		if name == "" {
			t.Fatal("empty cookie name")
		}
	}
}

func TestCookieNamesEmpty(t *testing.T) {
	if got := CookieNames(""); len(got) != 0 {
		t.Fatalf("CookieNames(\"\") = %#v, want empty", got)
	}
}

// The jar holds every host, so one name can exist on a parent domain and on the
// host itself. The host-only copy is the one the site set last and the one that
// authenticates; taking whichever copy the protocol listed first sent a
// sibling's value and the session was then rejected for an unrelated reason.
func TestPickCookiePrefersHostOnly(t *testing.T) {
	cookies := []*network.Cookie{
		{Name: "__Secure-1PSID", Domain: ".google.com", Path: "/", Value: "parent"},
		{Name: "__Secure-1PSID", Domain: "accounts.google.com", Path: "/", Value: "host-other"},
		{Name: "__Secure-1PSID", Domain: "gemini.google.com", Path: "/", Value: "host-gemini"},
	}
	got, ok := pickCookie(cookies, "__Secure-1PSID", ".google.com")
	if !ok {
		t.Fatal("pickCookie found nothing")
	}
	// Both host-only copies outrank the parent; the first host-only copy wins.
	if got.Value != "host-other" && got.Value != "host-gemini" {
		t.Fatalf("pickCookie picked a parent-domain value: %q", got.Value)
	}
}

func TestPickCookiePrefersDeeperPath(t *testing.T) {
	cookies := []*network.Cookie{
		{Name: "NID", Domain: ".google.com", Path: "/", Value: "root"},
		{Name: "NID", Domain: ".google.com", Path: "/app", Value: "app"},
	}
	got, ok := pickCookie(cookies, "NID", ".google.com")
	if !ok {
		t.Fatal("pickCookie found nothing")
	}
	if got.Value != "app" {
		t.Fatalf("pickCookie = %q, want the deeper path", got.Value)
	}
}

func TestPickCookieRejectsForeignDomain(t *testing.T) {
	cookies := []*network.Cookie{
		{Name: "SID", Domain: ".youtube.com", Value: "yt"},
	}
	// youtube.com is a sibling, not a child of google.com.
	if _, ok := pickCookie(cookies, "SID", ".google.com"); ok {
		t.Fatal("pickCookie accepted a youtube.com cookie for google.com")
	}
}

func TestCookieHeaderKeepsOnlyWanted(t *testing.T) {
	cookies := []*network.Cookie{
		{Name: "SID", Domain: ".google.com", Path: "/", Value: "1"},
		{Name: "_ga", Domain: ".google.com", Path: "/", Value: "analytics"},
	}
	header := cookieHeader(cookies, map[string]bool{"SID": true}, ".google.com")
	if header != "SID=1" {
		t.Fatalf("cookieHeader = %q, want %q", header, "SID=1")
	}
}
