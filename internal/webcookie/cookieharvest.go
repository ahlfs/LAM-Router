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
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/storage"
	"github.com/chromedp/chromedp"

	"lamrouter/internal/webdriver"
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
	// SignedInJS is a boolean JS expression evaluated in the live window. The
	// harvest does not return while it is false: sites hand out their session
	// cookie part-way through a sign-in, so a present cookie is not proof that
	// the operator finished. Empty means "no gate" (presence is enough).
	SignedInJS string
	// LoginIssues explain a sign-in the site will not finish. The first rule
	// whose text appears on the page aborts the harvest with that message, so
	// the operator reads the real cause instead of a verification failure two
	// steps later.
	LoginIssues []PageIssue
	// AfterLoginURL is visited once, after the sign-in gate passes and before
	// the jar is read. Some sites issue the durable half of a session only on a
	// round trip to the parent domain: Google writes __Secure-1PSID at sign-in
	// but __Secure-1PSIDTS only after a google.com visit, and a jar without the
	// second cookie is refused when replayed in another profile.
	AfterLoginURL string
	// ResetProfile discards the shared profile before the window opens. A
	// profile that still carries cookies from an earlier sign-in makes the new
	// one look like a replay: Google issues __Secure-1PSIDTS and deletes it
	// again a second later, so the jar is complete yet authenticates nobody.
	ResetProfile bool
	// SettleDelay re-opens the login page after the gate passes, waits, and
	// checks the gate again. Some accounts get a session that the site revokes
	// seconds later; without this wait the dead jar is stored as a credential
	// and the first request reports a misleading signed-out page.
	SettleDelay time.Duration
	// KeepBrowser hands the signed-in window to the shared lease instead of
	// closing it. Use it for every provider whose request path drives the same
	// browser: the site binds the session to the process that created it, so
	// closing the window and replaying the cookie into a fresh process is read
	// as a stolen credential and the session is dropped. HTTP-only providers
	// leave it false, because their credential is replayed by design.
	KeepBrowser bool
}

// PageIssue maps page text to the reason a login cannot complete.
type PageIssue struct {
	Contains string
	Message  string
}

// errHarvestFatal marks a failure no amount of waiting repairs: a block page, a
// security gate, a session the site revoked. HarvestCookie returns at once so the
// operator reads the reason instead of a timeout five minutes later.
var errHarvestFatal = errors.New("the login cannot finish")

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

// resetProfileDir moves the shared profile aside and leaves an empty one, so a
// fresh sign-in starts with no cookies from an earlier attempt. Old copies are
// pruned to the two most recent: each one is a full browser profile, and the
// only reason to keep any is to compare a failed run against a working one.
func resetProfileDir(dir string) error {
	base := strings.TrimSpace(dir)
	if base == "" {
		return nil
	}
	if _, err := os.Stat(base); err != nil {
		if os.IsNotExist(err) {
			return os.MkdirAll(base, 0o700)
		}
		return err
	}
	backup := fmt.Sprintf("%s.reset-%d", base, time.Now().UnixNano())
	if err := os.Rename(base, backup); err != nil {
		return fmt.Errorf("reset browser profile: %w", err)
	}
	fmt.Printf("[harvest] reset browser profile dir=%s backup=%s\n", base, backup)
	if old, err := filepath.Glob(base + ".reset-*"); err == nil && len(old) > 2 {
		sort.Strings(old)
		for _, victim := range old[:len(old)-2] {
			_ = os.RemoveAll(victim)
		}
	}
	return os.MkdirAll(base, 0o700)
}

// openBrowser opens the shared persistent profile in a visible Chromium and
// keeps that process alive: the signed-in browser is the credential, not the
// jar it leaves behind. google.com honours a session only inside the process
// that created it, and a replayed jar reads as anonymous.
//
// The launch goes through webdriver.Launch so the harvest window and the window
// that later serves requests are started with one set of flags. Two flag sets
// that disagree on anything Chromium reports about itself — automation flag, UA,
// client hints — are a second fingerprint, and a site that compares them drops
// the session as a stolen cookie.
func openBrowser(ctx context.Context, spec LoginSpec) (context.Context, func(), error) {
	dir, err := profileDir()
	if err != nil {
		return nil, nil, err
	}
	if spec.ResetProfile {
		// A browser that is still serving on this profile is the credential:
		// the sign-in lives in that process. Renaming the directory under it
		// destroys a session that already worked, and the next launch then
		// attaches to a profile that no longer exists. Keep it, attach to it,
		// and let the operator sign in there.
		//
		// The exception is a headless browser. It holds the profile lock but
		// has no window, so there is nothing to sign in to: it has to go, or
		// the operator waits in front of a screen that will never appear.
		running, headless := webdriver.LiveBrowserInfo(dir)
		if running && headless {
			fmt.Printf("[harvest] replacing the headless browser on the shared profile provider=%s\n", spec.Provider)
			_ = webdriver.ClosePersistentBrowsers(dir)
			running = false
		}
		if running {
			fmt.Printf("[harvest] keeping the live browser on the shared profile provider=%s\n", spec.Provider)
		} else {
			// A browser left running on this profile would keep writing to the
			// old directory after it is renamed, and would hold
			// DevToolsActivePort, so the next launch attaches to a profile that
			// no longer exists.
			_ = webdriver.ClosePersistentBrowsers(dir)
			if err := resetProfileDir(dir); err != nil {
				return nil, nil, err
			}
		}
	}
	// Nested: the sign-in happens in one window of a nested desktop, so the
	// browser can be taken off the screen afterwards without closing it. The
	// window itself stays visible here, because a person has to type in it.
	sess, err := webdriver.LaunchDetached(ctx, webdriver.Options{
		ProfileDir: dir,
		Visible:    true,
		Nested:     true,
		Timeout:    60 * time.Second,
	})
	if err != nil {
		return nil, nil, err
	}
	return sess.BrowserContext(), sess.Close, nil
}

// cookieRank scores how specific a cookie is for one host: a host-only cookie
// beats a parent-domain one, and a deeper path beats "/".
func cookieRank(c *network.Cookie) int {
	r := len(c.Path)
	if !strings.HasPrefix(strings.TrimSpace(c.Domain), ".") {
		r += 1 << 20 // host-only scope is the most specific
	}
	return r
}

// pickCookie returns the most specific copy of one cookie name for a domain.
// The jar holds every host, so the same name can appear on .google.com,
// .youtube.com and accounts.google.com at once; taking whichever copy the jar
// listed first would send a sibling's value.
func pickCookie(cookies []*network.Cookie, name, domain string) (*network.Cookie, bool) {
	var best *network.Cookie
	for _, c := range cookies {
		if c == nil || c.Name != name || !domainMatches(c.Domain, domain) {
			continue
		}
		if best == nil || cookieRank(c) > cookieRank(best) {
			best = c
		}
	}
	return best, best != nil
}

// cookieHeader renders a jar into a request Cookie header, keeping only the
// names the credential actually needs for one registrable domain.
func cookieHeader(cookies []*network.Cookie, want map[string]bool, domain string) string {
	parts := make([]string, 0, len(want))
	seen := make(map[string]bool, len(want))
	for _, c := range cookies {
		if c == nil || seen[c.Name] || !want[c.Name] {
			continue
		}
		best, ok := pickCookie(cookies, c.Name, domain)
		if !ok {
			continue
		}
		seen[c.Name] = true
		parts = append(parts, c.Name+"="+best.Value)
	}
	return strings.Join(parts, "; ")
}

// persistSessionCookies rewrites the session cookies of the provider's
// registrable domain with a real expiry. Chromium drops session cookies when the
// window closes, so the profile that just signed in would reopen anonymous and
// the stored jar alone cannot revive it: Google checks device-bound cookies that
// never left the profile. Rewriting the same values with an expiry keeps the
// profile signed in with no change to the credential itself.
//
// It returns the number of cookies it made durable and the first error, because
// a silent failure here looks exactly like a healthy harvest followed by a
// session that dies on the next request.
func persistSessionCookies(ctx context.Context, spec LoginSpec, cookies []*network.Cookie) (int, error) {
	base := strings.TrimPrefix(spec.CookieName, ".")
	if base == "" {
		return 0, nil
	}
	expires := cdp.TimeSinceEpoch(float64(time.Now().Add(30 * 24 * time.Hour).Unix()))
	params := make([]*network.CookieParam, 0, len(cookies))
	for _, c := range cookies {
		if c == nil {
			continue
		}
		// CDP reports a session cookie as expires=-1, and older protocol
		// revisions used 0. Only a positive value is already durable, so the
		// test has to be "> 0"; treating everything but 0 as durable skipped
		// every cookie that needed the rewrite.
		//
		// Every session cookie is rewritten, not just the ones in the login
		// domain. The sign-in spreads its state over sibling hosts
		// (gemini.google.com OSID, accounts.google.com __Host-GAPS) and a
		// filter that keeps only one scope leaves the profile unable to
		// authenticate on the other. Rewriting a cookie is value-preserving,
		// so widening the filter costs nothing.
		if c.Expires > 0 {
			continue
		}
		path := c.Path
		if path == "" {
			path = "/"
		}
		param := &network.CookieParam{
			Name:     c.Name,
			Value:    c.Value,
			Path:     path,
			Secure:   c.Secure,
			HTTPOnly: c.HTTPOnly,
			Expires:  expires,
		}
		// An empty SameSite is not a valid enum value, and one bad entry
		// rejects the whole batch.
		if c.SameSite != "" {
			param.SameSite = c.SameSite
		}
		if strings.HasPrefix(c.Name, "__Host-") {
			// __Host- cookies must not carry a Domain attribute at all, so the
			// scope is expressed through the URL instead. Sending a Domain
			// makes the browser reject the cookie.
			host := strings.TrimPrefix(c.Domain, ".")
			param.URL = "https://" + host + path
		} else {
			param.Domain = c.Domain
		}
		params = append(params, param)
	}
	if len(params) == 0 {
		return 0, nil
	}
	persistCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := chromedp.Call(persistCtx, network.SetCookies, network.SetCookiesParams{Cookies: params}); err != nil {
		return 0, err
	}
	return len(params), nil
}

// sessionScope reports whether a cookie domain belongs to the sign-in the
// provider depends on. Google signs the operator in on the country domain
// (google.co.id), and the profile also needs its .google.com copies, so the
// whole google family counts as one scope.
func sessionScope(domain, base string) bool {
	d := strings.TrimPrefix(strings.TrimSpace(domain), ".")
	if d == "" {
		return false
	}
	if d == base || strings.HasSuffix(d, "."+base) {
		return true
	}
	if base == "google.com" {
		return strings.HasPrefix(d, "google.") || strings.Contains(d, ".google.")
	}
	return false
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
			if best, ok := pickCookie(cookies, src.Name, spec.CookieName); ok {
				jar[best.Name] = best.Value
				if _, exists := values[src.Name]; !exists {
					values[src.Name] = best.Value
				}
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

	// Cookie presence alone is not a finished sign-in: Google writes its
	// session cookie before it decides the account still needs verification.
	// So the page is asked directly, and a hard block ends the wait now
	// instead of surfacing later as an unexplained verification failure.
	if rule, found := loginBlocker(ctx, spec); found {
		return "", values, false, fmt.Errorf("%w: %s: %s", errHarvestFatal, spec.Provider, rule.Message)
	}
	if !signedIn(ctx, spec) {
		return "", values, false, nil
	}

	// The sign-in is finished; give the site its parent-domain round trip so
	// the durable session cookie is minted before the jar is read.
	if strings.TrimSpace(spec.AfterLoginURL) != "" {
		warmCtx, cancelWarm := context.WithTimeout(ctx, 25*time.Second)
		_, navigateErr := chromedp.Run(warmCtx, chromedp.Navigate(spec.AfterLoginURL))
		cancelWarm()
		if navigateErr == nil {
			time.Sleep(2 * time.Second)
			if again, jerr := chromedp.Call(ctx, storage.GetCookies, storage.GetCookiesParams{}); jerr == nil {
				cookies = again.Cookies
			}
		}
	}

	// A complete jar is not a lasting one. Some accounts get a session that the
	// site revokes a few seconds later; storing it produces a credential that
	// fails on the first request with a message about the wrong thing. The page
	// the credential will be used on is still open, so it is asked once more
	// after a pause: if the gate closes again, the harvest ends here with the
	// real reason instead of saving a dead session.
	if spec.SettleDelay > 0 {
		settleCtx, cancelSettle := context.WithTimeout(ctx, 45*time.Second)
		_, navErr := chromedp.Run(settleCtx, chromedp.Navigate(spec.LoginURL))
		cancelSettle()
		if navErr == nil {
			select {
			case <-ctx.Done():
				return "", values, false, ctx.Err()
			case <-time.After(spec.SettleDelay):
			}
			if !signedIn(ctx, spec) {
				return "", values, false, fmt.Errorf("%w: %s: the site signed this account out again %s after the sign-in passed — the session is released on Google's side, so the account is under a security hold. Finish the check Google asks for at accounts.google.com, then run the browser login once more", errHarvestFatal, spec.Provider, spec.SettleDelay)
			}
			if again, jerr := chromedp.Call(ctx, storage.GetCookies, storage.GetCookiesParams{}); jerr == nil {
				cookies = again.Cookies
			}
			fmt.Printf("[harvest] settle check passed provider=%s wait=%s\n", spec.Provider, spec.SettleDelay)
		}
	}

	// Chromium throws session cookies away when the window closes. The profile
	// is the browser that signed in, so keep its jar alive instead of relying on
	// a replay of the header.
	//
	// A provider whose request path drives this same browser skips the rewrite:
	// the lease below keeps the window alive, and rewriting a rotating cookie
	// with the value read here is what invalidates the session on the next load.
	if !spec.KeepBrowser {
		durable, persistErr := persistSessionCookies(ctx, spec, cookies)
		if persistErr != nil {
			fmt.Printf("[harvest] persist session cookies failed provider=%s err=%v\n", spec.Provider, persistErr)
		} else {
			fmt.Printf("[harvest] persisted session cookies provider=%s cookies=%d\n", spec.Provider, durable)
		}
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
		header := cookieHeader(cookies, want, spec.CookieName)
		if header == "" {
			return "", values, false, nil
		}
		return header, values, true, nil
	}
}

// pageText returns a bounded slice of the visible text of the current page.
// A read that fails mid-navigation yields "" — the caller polls again.
func pageText(ctx context.Context) string {
	text, err := chromedp.Run(ctx, chromedp.Evaluate[string](
		`(() => { try { return (document.body && document.body.innerText || '').slice(0, 4000); } catch (e) { return ''; } })()`))
	if err != nil {
		return ""
	}
	return strings.ToLower(text)
}

// loginBlocker reports the page text that says the sign-in cannot finish, and
// the message the operator should read instead.
func loginBlocker(ctx context.Context, spec LoginSpec) (PageIssue, bool) {
	if len(spec.LoginIssues) == 0 {
		return PageIssue{}, false
	}
	text := pageText(ctx)
	if text == "" {
		return PageIssue{}, false
	}
	for _, rule := range spec.LoginIssues {
		needle := strings.ToLower(strings.TrimSpace(rule.Contains))
		if needle != "" && strings.Contains(text, needle) {
			return rule, true
		}
	}
	return PageIssue{}, false
}

// signedIn evaluates the spec's gate. An unreadable page counts as "not yet":
// the harvest keeps polling rather than returning a credential it cannot vouch
// for.
func signedIn(ctx context.Context, spec LoginSpec) bool {
	expr := strings.TrimSpace(spec.SignedInJS)
	if expr == "" {
		return true
	}
	ok, err := chromedp.Run(ctx, chromedp.Evaluate[bool](expr))
	if err != nil {
		return false
	}
	return ok
}

// CookieNames lists the cookie names carried by a credential header, sorted.
// Values are dropped on purpose: a name list is enough to tell a complete
// session from a partial one, and it is safe to write to the log.
func CookieNames(header string) []string {
	names := make([]string, 0, 12)
	for _, part := range strings.Split(header, ";") {
		name, _, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		if name = strings.TrimSpace(name); name != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// closeBrowser asks Chromium to exit cleanly so the persistent profile flushes
// its cookie jar to disk, then releases the allocator. Errors are ignored: the
// process is gone either way.
func closeBrowser(browserCtx context.Context, cleanup func()) {
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(browserCtx), 20*time.Second)
	defer cancel()
	_, _ = chromedp.Call(closeCtx, browser.Close, cdp.Empty{})

	// Browser.close only asks Chromium to exit; the cookie jar reaches disk once
	// the process is really gone. Cancelling the context right away kills it
	// with a SIGKILL, which leaves a hot journal behind and rolls the new
	// session cookies back — every harvest would then demand a fresh sign-in and
	// the profile would look empty to the next run. So wait until the DevTools
	// endpoint stops answering before releasing the browser.
	for i := 0; i < 40; i++ {
		if _, err := chromedp.Call(closeCtx, browser.GetVersion, cdp.Empty{}); err != nil {
			break
		}
		select {
		case <-closeCtx.Done():
			i = 40
		case <-time.After(150 * time.Millisecond):
		}
	}
	cleanup()
}

// HarvestCookie opens the provider's login page and polls until every required
// source is present, then returns the credential in the spec's mode.
func HarvestCookie(ctx context.Context, spec LoginSpec, timeout time.Duration) (string, error) {
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	// A leased browser may be holding the shared profile. Chromium allows one
	// process per profile directory, so the harvest closes the lease first.
	webdriver.CloseShared()
	if spec.LoginURL == "" {
		return "", fmt.Errorf("%s: login spec has no URL", spec.Provider)
	}
	if _, err := url.Parse(spec.LoginURL); err != nil {
		return "", fmt.Errorf("%s: invalid login URL: %w", spec.Provider, err)
	}

	browserCtx, cleanup, err := openBrowser(ctx, spec)
	if err != nil {
		return "", err
	}
	// Shut the window down politely: a cancelled context kills Chromium and
	// drops the cookies it wrote during the sign-in, which would force a fresh
	// login on every attempt.
	//
	// A provider that drives the same browser for its requests keeps the
	// window instead. Handing it to the lease means the first request runs in
	// the process that signed in, so nothing has to be replayed.
	adopted := false
	defer func() {
		if !adopted {
			closeBrowser(browserCtx, cleanup)
		}
	}()

	// First Run binds the browser lifetime to browserCtx; a per-call timeout
	// there would kill the window while the operator is still typing. The
	// deadline therefore comes from a child context: cancelling it drops this
	// tab only, and the browser keeps serving so a later poll can still read
	// the session. Without it a page that never fires its load event blocks
	// here forever, and the job that owns the window stays "running" with no
	// way to retry.
	navCtx, cancelNav := context.WithTimeout(browserCtx, 90*time.Second)
	_, navErr := chromedp.Run(navCtx, chromedp.Navigate(spec.LoginURL))
	cancelNav()
	if navErr != nil {
		return "", fmt.Errorf("%s: open the sign-in page: %w", spec.Provider, navErr)
	}

	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		// The settle check reopens the login page and waits, so one poll can
		// take far longer than a plain read. The budget covers the wait plus a
		// slow page; a short one would cut the check in half.
		pollCtx, cancelPoll := context.WithTimeout(browserCtx, 120*time.Second)
		credential, _, ok, herr := harvestOnce(pollCtx, spec)
		cancelPoll()
		switch {
		case herr != nil && errors.Is(herr, errHarvestFatal):
			return "", herr
		case herr != nil:
			lastErr = herr
		case ok:
			if spec.KeepBrowser {
				if dir, derr := profileDir(); derr == nil {
					webdriver.AdoptShared(webdriver.Options{ProfileDir: dir, Visible: true, Offscreen: true}, browserCtx, cleanup)
					adopted = true
					fmt.Printf("[harvest] browser handed to the request lease provider=%s\n", spec.Provider)
					// The sign-in is finished, so the window that carries it can
					// leave the desktop. The browser keeps running inside it.
					if herr := webdriver.HideNestedHost(); herr != nil {
						fmt.Printf("[harvest] nested window stays on screen: %v\n", herr)
					}
				}
			}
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
