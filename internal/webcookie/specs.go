package webcookie

// Login recipes for the browser-cookie providers this router actually serves.
//
// A spec is only added here once a transport exists for the provider: storing a
// harvested session for a provider with no executor would leave a connection
// that can never be used.

import (
	"strings"
	"time"
)

// PerplexityLogin is the perplexity.ai web session. The executor sends the bare
// token as a __Secure-next-auth.session-token cookie, so the value is handed
// back unwrapped.
var PerplexityLogin = LoginSpec{
	Provider:         "perplexity-web",
	Name:             "Perplexity Web",
	LoginURL:         "https://www.perplexity.ai/",
	CookieName:       ".perplexity.ai",
	CredentialCookie: "__Secure-next-auth.session-token",
	Mode:             CookieValue,
	Sources: []TokenSource{{
		Kind: SourceCookie,
		Name: "__Secure-next-auth.session-token",
		// Guests get no session cookie at all, but a truncated or empty one has
		// been seen after a failed sign-in, so length is still checked.
		Validate: func(v string) bool { return len(strings.TrimSpace(v)) >= 20 },
	}},
	Instructions: "Sign in to perplexity.ai in the browser window that just opened. The window closes by itself once the router reads your session cookie.",
}

// UCWebLogin is the uncensored.com (Clerk) session. The durable __client cookie
// alone is not proof of a login: Clerk hands every anonymous visitor one, so the
// capture also requires __client_uat to carry a real timestamp.
var UCWebLogin = LoginSpec{
	Provider:   "uc-web",
	Name:       "UC Web",
	LoginURL:   "https://uncensored.com/",
	CookieName: ".uncensored.com",
	Mode:       CookieHeader,
	Sources: []TokenSource{
		{
			Kind:     SourceCookie,
			Name:     "__client",
			Validate: func(v string) bool { return len(strings.TrimSpace(v)) >= 20 },
		},
		{
			Kind: SourceCookie,
			Name: "__client_uat",
			// Clerk writes "0" for visitors who are not signed in.
			Validate: func(v string) bool { return strings.TrimSpace(v) != "0" && strings.TrimSpace(v) != "" },
		},
	},
	// cf_clearance keeps the browser-jar session usable from the router's own
	// HTTP client while Cloudflare still recognises the profile.
	KeepCookies:  []string{"__session", "cf_clearance", "__cf_bm"},
	Instructions: "Sign in to uncensored.com in the browser window that just opened. The window closes by itself once the router reads your session cookies.",
}

// GrokWebLogin is the grok.com (X) session. The `sso` cookie is the credential;
// `sso-rw` and the Cloudflare pair ride along in the harvested header because
// grok.com's anti-bot rejects an sso sent without sso-rw, and the Imagine
// endpoints are Cloudflare-gated once an account has been challenged.
var GrokWebLogin = LoginSpec{
	Provider:   "grok-web",
	Name:       "Grok Web",
	LoginURL:   "https://grok.com/",
	CookieName: ".grok.com",
	Mode:       CookieHeader,
	Sources: []TokenSource{{
		Kind: SourceCookie,
		Name: "sso",
		// Anonymous visitors get no sso cookie at all, but a truncated one has
		// been seen after a failed sign-in, so a value check still runs.
		Validate: func(v string) bool { return len(strings.TrimSpace(v)) >= 20 },
	}},
	KeepCookies:  []string{"sso-rw", "cf_clearance", "__cf_bm"},
	Instructions: "Sign in to grok.com in the browser window that just opened. The window closes by itself once the router reads your session cookies.",
}

// GeminiWebLogin is the Google account session used by gemini.google.com.
// __Secure-1PSID is the only cookie that identifies the session; __Secure-1PSIDTS
// rotates and is optional because the browser refreshes it on load. The rest ride
// along so the seeded browser looks like the one that signed in.
var GeminiWebLogin = LoginSpec{
	Provider:   "gemini-web",
	Name:       "Gemini Web",
	LoginURL:   "https://gemini.google.com/app",
	CookieName: ".google.com",
	Mode:       CookieHeader,
	Sources: []TokenSource{{
		Kind:     SourceCookie,
		Name:     "__Secure-1PSID",
		Validate: func(v string) bool { return len(strings.TrimSpace(v)) >= 20 },
	}},
	KeepCookies: []string{
		"__Secure-1PSIDTS", "__Secure-1PSIDCC", "__Secure-3PSID",
		"__Secure-1PAPISID", "__Secure-3PAPISID",
		"SID", "HSID", "SSID", "APISID", "SAPISID",
	},
	// Google writes __Secure-1PSID as soon as the password is accepted, before
	// it decides whether the account may use Gemini. Without this gate the
	// harvester returns a session that Gemini then refuses, and the operator
	// only sees a verification error several steps later.
	SignedInJS: `(() => {
  try {
    if (document.querySelector('a[href*="ServiceLogin"]')) return false;
    const text = document.body && document.body.innerText || '';
    if (text.includes('Sign in to save activity')) return false;
    return document.querySelectorAll(".ql-editor, [contenteditable='true']").length > 0;
  } catch (e) {
    return false;
  }
})()`,
	AfterLoginURL: "https://www.google.com/",
	// A profile that still holds Google cookies from an earlier attempt makes
	// the new sign-in look like a replay: Google issues __Secure-1PSIDTS and
	// deletes it a second later. Starting empty removes that whole class of
	// failure, and the previous profile is kept beside it for comparison.
	ResetProfile: true,
	// The account used here has been dropped by Google seconds after signing
	// in. Checking the page again after a pause turns that silent loss into an
	// immediate, accurate message instead of a credential that fails later.
	SettleDelay: 12 * time.Second,
	// Requests type into this same window, so it must stay open. Google binds
	// the session to the browser process that created it: closing the window
	// and replaying the cookie into a fresh Chromium is what makes Google serve
	// the anonymous page seconds after a successful sign-in.
	KeepBrowser: true,
	LoginIssues: []PageIssue{
		{
			Contains: "Verify your account",
			Message:  "Google asks this account to verify itself before Gemini opens. Finish the verification at accounts.google.com, then run the browser login again.",
		},
		{
			Contains: "take a selfie",
			Message:  "Google is holding this account behind a selfie check. Finish that check in the Google app or at accounts.google.com. The window cannot complete it, so the browser login cannot finish until Google releases the account.",
		},
		{
			Contains: "ambil selfie",
			Message:  "Google menahan akun ini di pemeriksaan selfie. Selesaikan di aplikasi Google atau di accounts.google.com. Jendela ini tidak bisa menyelesaikannya, jadi browser login tidak akan selesai sampai Google melepas akun.",
		},
		{
			Contains: "verifikasi akun anda",
			Message:  "Google meminta verifikasi akun ini. Selesaikan di accounts.google.com, lalu jalankan browser login lagi.",
		},
		{
			Contains: "verify it's you",
			Message:  "Google asked for a second factor that did not complete inside the login window. Sign in again and finish the prompt in the window.",
		},
		{
			Contains: "Couldn’t sign you in",
			Message:  "Google refused the sign-in. Check the account at accounts.google.com, then try again.",
		},
		{
			Contains: "This browser or app may not be secure",
			Message:  "Google blocked this browser for the account. Sign in with an app password or a different account.",
		},
		{
			Contains: "not available for your account",
			Message:  "Gemini is not enabled for this account. Turn on Gemini Apps Activity for the account, then try again.",
		},
	},
	Instructions: "Sign in to Google inside the Chromium window that just opened — not in your daily browser. The router can only read cookies from its own window. The window closes by itself once the session cookie appears.",
}

// MuseWebLogin is the muse.ai Hatch session. hatch_sess is the only durable
// cookie; the gateway and VM cookies rotate through /api/session on every call,
// so they are worth carrying but not worth requiring.
var MuseWebLogin = LoginSpec{
	Provider:   "muse-web",
	Name:       "Muse Web",
	LoginURL:   "https://muse.ai/",
	CookieName: ".muse.ai",
	Mode:       CookieHeader,
	Sources: []TokenSource{{
		Kind:     SourceCookie,
		Name:     "hatch_sess",
		Validate: func(v string) bool { return len(strings.TrimSpace(v)) >= 20 },
	}},
	KeepCookies:  []string{"hatch_gw", "hatch_vml", "hatch_native_auth_device"},
	Instructions: "Sign in to muse.ai in the browser window that just opened. The window closes by itself once the router reads your session cookies.",
}

// LoginSpecs is the lookup table used by the web-login endpoint.
var LoginSpecs = map[string]LoginSpec{
	PerplexityLogin.Provider: PerplexityLogin,
	UCWebLogin.Provider:      UCWebLogin,
	GrokWebLogin.Provider:    GrokWebLogin,
	GeminiWebLogin.Provider:  GeminiWebLogin,
	MuseWebLogin.Provider:    MuseWebLogin,
}

// GetLoginSpec returns the recipe for a provider id.
func GetLoginSpec(provider string) (LoginSpec, bool) {
	spec, ok := LoginSpecs[strings.ToLower(strings.TrimSpace(provider))]
	return spec, ok
}

// DomainMatches is exported for tests that assert jar filtering.
func DomainMatches(host, spec string) bool { return domainMatches(host, spec) }
