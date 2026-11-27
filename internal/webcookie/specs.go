package webcookie

// Login recipes for the browser-cookie providers this router actually serves.
//
// A spec is only added here once a transport exists for the provider: storing a
// harvested session for a provider with no executor would leave a connection
// that can never be used.

import "strings"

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

// LoginSpecs is the lookup table used by the web-login endpoint.
var LoginSpecs = map[string]LoginSpec{
	PerplexityLogin.Provider: PerplexityLogin,
	UCWebLogin.Provider:      UCWebLogin,
}

// GetLoginSpec returns the recipe for a provider id.
func GetLoginSpec(provider string) (LoginSpec, bool) {
	spec, ok := LoginSpecs[strings.ToLower(strings.TrimSpace(provider))]
	return spec, ok
}

// DomainMatches is exported for tests that assert jar filtering.
func DomainMatches(host, spec string) bool { return domainMatches(host, spec) }
