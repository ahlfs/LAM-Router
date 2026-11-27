package webcookie

// Cookie-jar harvesting shared by every browser-cookie provider.
//
// The browser-based transports in this package all need the same three things:
// a visible Chromium window bound to a persistent profile, the full cookie jar
// for one registrable domain (httpOnly cookies are invisible to
// document.cookie, so the jar has to come from the DevTools protocol), and a
// poll that ends as soon as the operator has actually signed in.
//
// The per-provider differences are pure data, so they live in LoginSpec instead
// of one bespoke function per provider.

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/storage"
	"github.com/chromedp/chromedp"
)

// SourceKind says where in the browser a credential part is read from.
type SourceKind string

const (
	// SourceCookie reads an httpOnly-safe cookie out of the DevTools jar.
	SourceCookie SourceKind = "cookie"
	// SourceLocalStorage reads a value the page keeps in localStorage.
	SourceLocalStorage SourceKind = "localStorage"
)

// TokenSource is one required (or optional) piece of the login artefact.
type TokenSource struct {
	Kind     SourceKind
	Name     string
	Optional bool
	// Validate rejects a value the site hands to anonymous visitors. A
	// presence-only check is what lets a guest session pass for a login.
	Validate func(value string) bool
}

// CredentialMode selects what the harvester returns.
type CredentialMode string

const (
	// ModeCookieValue returns a single cookie's value (executors that set the
	// Cookie header themselves).
	CookieValue CredentialMode = "cookieValue"
	// ModeCookieHeader returns a full "a=1; b=2" header for the domain.
	CookieHeader CredentialMode = "cookieHeader"
	// ModeLocalStorageValue returns the raw localStorage string.
	LocalStorageValue CredentialMode = "localStorageValue"
)

// LoginSpec is one provider's browser-login recipe.
type LoginSpec struct {
	Provider   string
	Name       string
	LoginURL   string
	CookieName string // registrable domain filter, e.g. ".uncensored.com"
	Sources    []TokenSource
	Mode       CredentialMode
	// CredentialCookie names the cookie whose value is returned in
	// CookieValue mode.
	CredentialCookie string
	// KeepCookies lists extra cookie names that ride along in CookieHeader
	// mode even though they are not token sources (Cloudflare clearance,
	// session-rotation cookies).
	KeepCookies  []string
	Instructions string
}

// domainMatches reports whether a cookie belongs to the spec's domain. The
// leading dot is optional in both the spec and the jar, so the comparison is
// done on the bare registrable name, host-only cookies included.
func domainMatches(host, spec string) bool {
	host = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(host)), ".")
	spec = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(spec)), ".")
	if spec == "" {
		return true
	}
	return host == spec || strings.HasSuffix(host, "."+spec) || strings.HasSuffix(spec, "."+host)
}

// openBrowser launches a visible Chromium bound to the shared persistent
// profile. Callers own the returned cancel functions.
func openBrowser(ctx context.Context) (context.Context, func(), error) {
	dir, err := profileDir()
	if err != nil {
		return nil, nil, err
	}
	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.Flag("headless", false),
		chromedp.Flag("no-first-run", true),
		chromedp.Flag("no-default-browser-check", true),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.UserDataDir(dir),
		chromedp.WindowSize(1100, 780),
	)
	if path := browserPath(); path != "" {
		opts = append(opts, chromedp.ExecPath(path))
	}
	allocCtx, cancelAlloc := chromedp.NewExecAllocator(ctx, opts...)
	browserCtx, cancelBrowser := chromedp.NewContext(allocCtx)
	return browserCtx, func() {
		cancelBrowser()
		cancelAlloc()
	}, nil
}

// cookieHeader renders a jar into a request Cookie header, keeping only the
// names the credential actually needs. A browser sends the most specific path
// for a repeated name; the first occurrence per name wins here for the same
// reason.
func cookieHeader(cookies []*network.Cookie, want map[string]bool) string {
	parts := make([]string, 0, len(want))
	seen := map[string]bool{}
	for _, c := range cookies {
		if seen[c.Name] || !want[c.Name] {
			continue
		}
		seen[c.Name] = true
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, "; ")
}

// harvestOnce reads every source from the live page once. The bool reports
// whether all non-optional sources were present and valid.
func harvestOnce(ctx context.Context, spec LoginSpec) (string, map[string]string, bool, error) {
	// Storage.getCookies reads the whole browser jar, httpOnly cookies
	// included; document.cookie would miss every __Secure-* session cookie.
	jarRes, err := chromedp.Call(ctx, storage.GetCookies, storage.GetCookiesParams{})
	if err != nil {
		return "", nil, false, err
	}
	cookies := jarRes.Cookies

	jar := make(map[string]string)
	values := make(map[string]string)
	for _, src := range spec.Sources {
		switch src.Kind {
		case SourceLocalStorage:
			expr := fmt.Sprintf(`(() => { try { return window.localStorage.getItem(%q) || ''; } catch (e) { return ''; } })()`, src.Name)
			raw, lerr := chromedp.Run(ctx, chromedp.Evaluate[string](expr))
			if lerr == nil && raw != "" {
				values[src.Name] = raw
			}
		default:
			for _, c := range cookies {
				if c.Name != src.Name || !domainMatches(c.Domain, spec.CookieName) {
					continue
				}
				jar[c.Name] = c.Value
				copied := *c
				if _, ok := values[src.Name]; !ok {
					values[src.Name] = copied.Value
				}
				break
			}
		}
	}

	all := true
	for _, src := range spec.Sources {
		v, ok := values[src.Name]
		if !ok || strings.TrimSpace(v) == "" {
			if !src.Optional {
				all = false
			}
			continue
		}
		if src.Validate != nil && !src.Validate(v) {
			all = false
		}
	}
	if !all {
		return "", values, false, nil
	}

	switch spec.Mode {
	case CookieValue:
		name := spec.CredentialCookie
		if name == "" && len(spec.Sources) > 0 {
			name = spec.Sources[0].Name
		}
		if v := values[name]; v != "" {
			return v, values, true, nil
		}
		return "", values, false, nil
	case LocalStorageValue:
		name := spec.Sources[0].Name
		if v := values[name]; v != "" {
			return v, values, true, nil
		}
		return "", values, false, nil
	default:
		want := map[string]bool{}
		for _, src := range spec.Sources {
			if src.Kind == SourceCookie {
				want[src.Name] = true
			}
		}
		for _, name := range spec.KeepCookies {
			want[name] = true
		}
		header := cookieHeader(cookies, want)
		if header == "" {
			return "", values, false, nil
		}
		return header, values, true, nil
	}
}

// HarvestCookie opens the provider's login page and polls until every required
// source is present, then returns the credential in the spec's mode.
func HarvestCookie(ctx context.Context, spec LoginSpec, timeout time.Duration) (string, error) {
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	if spec.LoginURL == "" {
		return "", fmt.Errorf("%s: login spec has no URL", spec.Provider)
	}
	if _, err := url.Parse(spec.LoginURL); err != nil {
		return "", fmt.Errorf("%s: invalid login URL: %w", spec.Provider, err)
	}

	browserCtx, cleanup, err := openBrowser(ctx)
	if err != nil {
		return "", err
	}
	defer cleanup()

	// First Run binds the browser lifetime to browserCtx; a per-call timeout
	// there would kill the window while the operator is still typing.
	if _, err := chromedp.Run(browserCtx, chromedp.Navigate(spec.LoginURL)); err != nil {
		return "", fmt.Errorf("%s: open the sign-in page: %w", spec.Provider, err)
	}

	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		pollCtx, cancelPoll := context.WithTimeout(browserCtx, 15*time.Second)
		credential, _, ok, herr := harvestOnce(pollCtx, spec)
		cancelPoll()
		if herr != nil {
			lastErr = herr
		} else if ok {
			return credential, nil
		}

		select {
		case <-ctx.Done():
			return "", fmt.Errorf("%s: no credential appeared before the timeout — finish signing in inside the browser window that opened", spec.Provider)
		case <-time.After(1500 * time.Millisecond):
		}
	}
	if lastErr != nil {
		return "", fmt.Errorf("%s: no credential appeared before the timeout (last read error: %w)", spec.Provider, lastErr)
	}
	return "", fmt.Errorf("%s: no credential appeared before the timeout — finish signing in inside the browser window", spec.Provider)
}
