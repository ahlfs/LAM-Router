package webdriver

// Headless browser automation for the providers that have no HTTP surface at
// all: gemini.google.com and muse.ai only accept a typed prompt in their own
// UI, so serving them means driving Chromium.
//
// This package owns the browser lifecycle and the small set of primitives the
// executors need (seed cookies, navigate, poll the DOM, type, press Enter, read
// a rendered asset as bytes). Provider-specific selectors stay in the executor
// files, because those are the part that breaks when a site ships a redesign.
//
// Browser lifetime is deliberately short: a session is launched per request and
// closed when the request ends. Nothing is pooled here, so an idle router holds
// no Chromium process and no RAM. A semaphore caps concurrent sessions, because
// one idle page costs several hundred megabytes.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"
)

// DefaultUserAgent is a desktop Chrome UA. Sites that branch on the UA serve
// the full app to this string. It is only a fallback: prefer RealUserAgent, so
// the string matches the binary that is actually installed.
const DefaultUserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36"

var (
	realUAOnce sync.Once
	realUA     string
)

// RealUserAgent reports the UA string of the installed Chromium.
//
// A hardcoded UA drifts from the binary: this host runs Chromium 156 while the
// constant said 140. Sec-CH-UA client hints and navigator.userAgent then
// disagree with the override, which is a fingerprint mismatch Google reacts to
// by sending a replayed session cookie back to the sign-in page. Deriving the
// string from `--version` keeps the override, the client hints and any HTTP
// header built from it in agreement.
func RealUserAgent() string {
	realUAOnce.Do(func() {
		realUA = detectUserAgent()
	})
	return realUA
}

func detectUserAgent() string {
	path := BrowserPath()
	if path == "" {
		return DefaultUserAgent
	}
	out, err := exec.Command(path, "--version").Output()
	if err != nil {
		return DefaultUserAgent
	}
	major := versionMajor(string(out))
	if major == "" {
		return DefaultUserAgent
	}
	return "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + major + ".0.0.0 Safari/537.36"
}

// versionMajor pulls "156" out of "Chromium 156.0.8078.79 built on ...".
func versionMajor(versionOutput string) string {
	fields := strings.Fields(versionOutput)
	for _, f := range fields {
		first, _, found := strings.Cut(f, ".")
		if !found {
			continue
		}
		if first == "" {
			continue
		}
		digits := true
		for _, r := range first {
			if r < '0' || r > '9' {
				digits = false
				break
			}
		}
		if digits {
			return first
		}
	}
	return ""
}

// defaultMaxSessions caps how many Chromium processes may run at once.
const defaultMaxSessions = 2

var (
	slotsOnce sync.Once
	slots     chan struct{}
)

func sessionSlots() chan struct{} {
	slotsOnce.Do(func() {
		n := defaultMaxSessions
		if v := strings.TrimSpace(os.Getenv("LAMROUTER_BROWSER_SESSIONS")); v != "" {
			if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
				n = parsed
			}
		}
		slots = make(chan struct{}, n)
	})
	return slots
}

// Cookie is one cookie to seed into the browser before navigation.
type Cookie struct {
	Name     string
	Value    string
	Domain   string
	Path     string
	Secure   bool
	HTTPOnly bool
}

// Options configures a session.
type Options struct {
	// UserAgent overrides DefaultUserAgent.
	UserAgent string
	// Timeout bounds the browser launch. Zero means 45s.
	Timeout time.Duration
	// ProfileDir pins the browser to a profile that survives the session. It
	// is what makes a sign-in reusable: sites bind a session to the profile
	// that created it, so a jar copied into a fresh profile is often refused
	// while the very same jar keeps working in its own profile.
	//
	// Empty means a throwaway profile. A shared directory is serialised: two
	// Chromium processes cannot own one profile at the same time.
	ProfileDir string
	// Visible shows a real window instead of headless Chromium. Headless
	// Chromium reports a "HeadlessChrome" token in the user agent and omits the
	// client-hint brands entirely, and a site that signed a session in a real
	// window reads that mismatch as a stolen cookie: Google answers by dropping
	// the session a few seconds later. Use it for any provider whose credential
	// was harvested in a visible window. It is ignored when the machine has no
	// display, because a visible browser cannot start there.
	Visible bool
	// Persist keeps the browser alive after the session ends and re-attaches to
	// it on the next launch. Use it when the site refuses a replayed cookie jar
	// and only honours a session inside the process that created it. A
	// persistent browser needs a ProfileDir: the address it listens on is
	// stored in that directory.
	Persist bool
	// Offscreen keeps the browser off the desktop instead of leaving it in
	// front of the operator. The browser still counts as visible, so a page
	// that renders only when visible keeps working; it simply is not in the
	// way. Login windows ignore this: a person has to see those.
	Offscreen bool
	// Nested runs the browser on a nested desktop, which is one window of the
	// real desktop. Hiding that window takes the browser off the screen while
	// the page still reports itself as visible, which parking a window cannot
	// do on a desktop with several monitors. Ignored when nesting is
	// unavailable; the launch then falls back to the real desktop.
	Nested bool
}

// displayAvailable reports whether a visible Chromium window can start. A
// headless server has no X or Wayland session, and asking for a window there
// makes the launch fail instead of falling back.
func displayAvailable() bool {
	return resolveDisplay()
}

// Session is one live Chromium process with a single page.
type Session struct {
	browserCtx context.Context
	cancel     func()
	held       bool
	// persist marks a browser this router does not own the lifetime of: it was
	// either started detached or attached to, so Close must not close it.
	persist    bool
	profileKey string
	release    func()
	// nested marks a browser that draws into the nested desktop, so hiding
	// the host window is what takes it off the screen.
	nested bool
}

// profileLocks serialises sessions that share a profile directory.
var (
	profileLocksMu sync.Mutex
	profileLocks   = map[string]*sync.Mutex{}
)

func lockProfile(dir string) func() {
	if dir == "" {
		return func() {}
	}
	profileLocksMu.Lock()
	mu, ok := profileLocks[dir]
	if !ok {
		mu = &sync.Mutex{}
		profileLocks[dir] = mu
	}
	profileLocksMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// PersistentProfileDir is the profile shared with the cookie harvester. Using
// one directory for both halves means the browser that verifies a credential
// is the browser that created it.
func PersistentProfileDir() (string, error) {
	if p := strings.TrimSpace(os.Getenv("LAMROUTER_WEBCOOKIE_PROFILE_DIR")); p != "" {
		return p, os.MkdirAll(p, 0o700)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("locate home directory: %w", err)
	}
	return profileDirAt(filepath.Join(home, ".lam-router", "browser-profile"))
}

func profileDirAt(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// Launch starts a headless Chromium with a throwaway profile. The caller must
// Close it.
func Launch(ctx context.Context, opts Options) (*Session, error) {
	launchTimeout := opts.Timeout
	if launchTimeout <= 0 {
		launchTimeout = 45 * time.Second
	}

	select {
	case sessionSlots() <- struct{}{}:
	case <-ctx.Done():
		return nil, fmt.Errorf("browser: no session slot became free: %w", ctx.Err())
	}
	held := true
	release := func() {
		if held {
			held = false
			<-sessionSlots()
		}
	}

	// The allocator context must outlive this call: cancelling it tears the
	// browser down. Only the launch itself is bounded.
	var dir string
	var err error
	if strings.TrimSpace(opts.ProfileDir) != "" {
		dir, err = profileDirAt(strings.TrimSpace(opts.ProfileDir))
	} else {
		dir, err = profileDir()
	}
	if err != nil {
		release()
		return nil, err
	}
	releaseProfile := lockProfile(strings.TrimSpace(opts.ProfileDir))

	// A leftover headless browser owns the profile lock and holds a session the
	// site has already tagged HeadlessChrome. A visible launch cannot coexist
	// with it, so it is stopped first; otherwise Chromium prints "Opening in
	// existing browser session" and no window ever appears.
	visible := opts.Visible && displayAvailable()
	if visible {
		if running, headless := LiveBrowserInfo(dir); running && headless {
			_ = KillDetached(dir)
			waitForBrowserExit(dir, 10*time.Second)
		}
	}

	allocOptsEnv := make([]chromedp.ExecAllocatorOption, 0, 1)

	// The nested desktop has to exist before the allocator starts: the browser
	// inherits DISPLAY at launch and cannot be moved afterwards.
	nested := false
	if opts.Nested && OffscreenEnabled() {
		if env, err := nestedEnviron(); err == nil {
			nested = true
			// A sign-in happens in this window, so it is put back on the
			// desktop for the harvest that needs a person, and left hidden for
			// a request that does not.
			if !opts.Offscreen {
				showNestedHost()
			}
			allocOptsEnv = append(allocOptsEnv, chromedp.Env(env...))
		} else {
			fmt.Printf("[browser] no second screen (%v); the window is parked off the desktop instead\n", err)
		}
	}

	// A persistent browser that is still running is the credential itself:
	// attaching to it reuses the live session, and starting a second Chromium
	// on the same profile would fail on the singleton lock anyway.
	if opts.Persist {
		if sess, ok := attachPersistent(ctx, dir, launchTimeout); ok {
			sess.profileKey = strings.TrimSpace(opts.ProfileDir)
			sess.release = releaseProfile
			sess.held = true
			// An attached browser keeps the display it was started on, so the
			// answer comes from the process that is already running.
			sess.nested = nestedRunning()
			parkOffscreen(sess, opts)
			return sess, nil
		}
	}

	allocOpts := append(chromedp.DefaultExecAllocatorOptions[:],
		// The default set announces itself as automated; the sites this package
		// drives branch on that, so the flags are overridden back to a plain
		// browser.
		chromedp.Flag("enable-automation", false),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.Flag("disable-dev-shm-usage", true),
		// Cookies are encrypted with a key from the OS keyring when one is
		// reachable and with a built-in key when it is not. A harvest launched by
		// the service and a request launched from a shell can land on different
		// keys, and Chromium then silently drops every cookie it cannot decrypt —
		// the profile looks signed in on disk while the page is anonymous. Pinning
		// the store makes the key identical in every process.
		chromedp.Flag("password-store", "basic"),
		chromedp.UserDataDir(dir),
		chromedp.WindowSize(1280, 900),
	)
	allocOpts = append(allocOpts, allocOptsEnv...)
	// DefaultExecAllocatorOptions turns headless on. A headless browser cannot
	// reuse a session that a visible window signed: it announces
	// "HeadlessChrome" and sends no client-hint brands, so the site treats the
	// replay as a stolen cookie and drops the session. Opt in explicitly.
	if visible {
		allocOpts = append(allocOpts, chromedp.Flag("headless", false))
		if opts.Offscreen && OffscreenEnabled() && !nested {
			// Parked from the first paint, so the window never appears on the
			// desktop, not even for one frame. Only used as a fallback: a
			// window manager pulls such a window back onto a monitor.
			parkX, parkY := OffscreenOrigin()
			allocOpts = append(allocOpts, chromedp.Flag("window-position",
				fmt.Sprintf("%d,%d", parkX, parkY)))
		}
	}
	// Only override the UA when the caller asks for one. Chromium's own string
	// already matches its Sec-CH-UA client hints; an override that disagrees
	// with the binary version is itself a bot signal.
	if ua := strings.TrimSpace(opts.UserAgent); ua != "" {
		allocOpts = append(allocOpts, chromedp.UserAgent(ua))
	}
	if path := BrowserPath(); path != "" {
		allocOpts = append(allocOpts, chromedp.ExecPath(path))
	}
	if opts.Persist {
		allocOpts = append(allocOpts, persistentAllocOpts()...)
	}

	// The allocator context is the browser's lifetime. A leased browser must
	// outlive the request that started it: binding it to a request context tore
	// the process down as soon as the response was written, so the next request
	// launched a fresh Chromium. A site that ties its session to one browser
	// instance reads that replay as a stolen cookie and drops the sign-in.
	allocParent := ctx
	if opts.Persist {
		allocParent = context.WithoutCancel(ctx)
	}
	allocCtx, cancelAlloc := chromedp.NewExecAllocator(allocParent, allocOpts...)
	browserCtx, cancelBrowser := chromedp.NewContext(allocCtx)

	// Force the launch now, so a missing binary fails here instead of at the
	// first navigation. The browser's lifetime is bound to the context of this
	// first call, so it must be browserCtx itself — a timeout child would take
	// the browser down with it. The launch is bounded by a watchdog instead.
	launchDone := make(chan error, 1)
	go func() {
		_, err := chromedp.Run(browserCtx, chromedp.Location())
		launchDone <- err
	}()
	select {
	case err = <-launchDone:
	case <-time.After(launchTimeout):
		cancelBrowser()
		cancelAlloc()
		releaseProfile()
		release()
		return nil, fmt.Errorf("browser: Chromium did not start within %s", launchTimeout)
	case <-ctx.Done():
		cancelBrowser()
		cancelAlloc()
		releaseProfile()
		release()
		return nil, fmt.Errorf("browser: launch cancelled: %w", ctx.Err())
	}
	if err != nil {
		cancelBrowser()
		cancelAlloc()
		releaseProfile()
		release()
		return nil, fmt.Errorf("browser: launch Chromium: %w", err)
	}

	sess := &Session{
		browserCtx: browserCtx,
		cancel: func() {
			cancelBrowser()
			cancelAlloc()
		},
		held:       true,
		persist:    opts.Persist,
		profileKey: strings.TrimSpace(opts.ProfileDir),
		release:    releaseProfile,
		nested:     nested,
	}
	// The launch flag parks the window; this repeats the move for the case
	// where the window manager ignored it, and for a browser that was already
	// running before the flag existed.
	parkOffscreen(sess, opts)
	return sess, nil
}

// BrowserContext returns the context that carries the browser. Callers outside
// this package pass it to chromedp.Run to drive the same page.
func (s *Session) BrowserContext() context.Context {
	if s == nil {
		return nil
	}
	return s.browserCtx
}

// Close tears the browser down and releases the session slot. Safe to call
// twice.
//
// The browser is asked to quit before its context is cancelled. A killed
// Chromium leaves its cookie journal unmerged, so every session silently lost
// the cookies written during it: the next launch on the same profile looked
// signed out.
func (s *Session) Close() {
	if s == nil || s.cancel == nil {
		return
	}
	stop := s.cancel
	s.cancel = nil

	if s.persist {
		// The browser is the credential: closing it would throw away the
		// session the next request needs. Only this tab and the websocket go.
		stop()
	} else {
		closeCtx, cancelClose := context.WithTimeout(s.browserCtx, 10*time.Second)
		_ = chromedp.Cancel(closeCtx)
		cancelClose()
		stop()
	}
	if s.release != nil {
		s.release()
		s.release = nil
	}
	if s.held {
		s.held = false
		<-sessionSlots()
	}
}

func profileDir() (string, error) {
	if p := strings.TrimSpace(os.Getenv("LAMROUTER_BROWSER_PROFILE_DIR")); p != "" {
		return p, os.MkdirAll(p, 0o700)
	}
	// A throwaway profile per session: the seeded cookies are the only state
	// this browser is supposed to have.
	return os.MkdirTemp("", "lamrouter-browser-")
}

// BrowserPath returns the Chromium binary to drive, or "" to let chromedp
// resolve its own.
func BrowserPath() string {
	if p := strings.TrimSpace(os.Getenv("LAMROUTER_CHROME_PATH")); p != "" {
		return p
	}
	for _, c := range []string{
		"/usr/bin/chromium",
		"/usr/bin/chromium-browser",
		"/usr/bin/google-chrome",
		"/usr/bin/google-chrome-stable",
		"/snap/bin/chromium",
	} {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	return ""
}

// child derives an action context from the browser context.
//
// Actions have to run on a context that carries the chromedp target, so the
// caller's request context cannot be used directly. It is honoured instead: a
// watcher cancels the action as soon as the request goes away, and the timeout
// bounds the action itself.
func (s *Session) child(request context.Context, timeout time.Duration) (context.Context, func()) {
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	child, cancel := context.WithTimeout(s.browserCtx, timeout)
	stop := make(chan struct{})
	go func() {
		select {
		case <-request.Done():
			cancel()
		case <-stop:
		}
	}()
	return child, func() {
		close(stop)
		cancel()
	}
}

// run executes one action with the child-context rules above.
func (s *Session) run(request context.Context, timeout time.Duration, action chromedp.Action[chromedp.Void]) error {
	child, done := s.child(request, timeout)
	defer done()
	return chromedp.Do(child, action)
}

// SeedCookies installs the session cookies. __Host- cookies are pinned to the
// bare domain, because Chrome refuses a leading dot for that prefix.
func (s *Session) SeedCookies(cookies []Cookie) error {
	if len(cookies) == 0 {
		return nil
	}
	params := make([]*network.CookieParam, 0, len(cookies))
	for _, c := range cookies {
		domain := c.Domain
		if strings.HasPrefix(c.Name, "__Host-") {
			domain = strings.TrimPrefix(domain, ".")
		}
		path := c.Path
		if path == "" {
			path = "/"
		}
		params = append(params, &network.CookieParam{
			Name:     c.Name,
			Value:    c.Value,
			Domain:   domain,
			Path:     path,
			Secure:   c.Secure,
			HTTPOnly: c.HTTPOnly,
		})
	}
	_, err := chromedp.Run(s.browserCtx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		_, cerr := cdp.Call(ctx, t, network.SetCookies, network.SetCookiesParams{Cookies: params})
		return cerr
	}))
	if err != nil {
		return fmt.Errorf("browser: seed cookies: %w", err)
	}
	return nil
}

// ParseCookieHeader turns an "a=1; b=2" header into cookies for one domain.
func ParseCookieHeader(header, domain string) []Cookie {
	out := make([]Cookie, 0, 8)
	for _, part := range strings.Split(header, ";") {
		eq := strings.Index(part, "=")
		if eq <= 0 {
			continue
		}
		name := strings.TrimSpace(part[:eq])
		value := strings.TrimSpace(part[eq+1:])
		if name == "" || value == "" {
			continue
		}
		switch strings.ToLower(name) {
		case "path", "domain", "expires", "max-age", "secure", "httponly", "samesite":
			continue
		}
		out = append(out, Cookie{
			Name: name, Value: value, Domain: domain, Path: "/", Secure: true,
			HTTPOnly: strings.HasPrefix(name, "__Secure-"),
		})
	}
	return out
}

// Navigate opens a URL and waits for the document to load.
func (s *Session) Navigate(ctx context.Context, rawURL string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if err := s.run(ctx, timeout, chromedp.Navigate(rawURL)); err != nil {
		return fmt.Errorf("browser: open %s: %w", rawURL, err)
	}
	return nil
}

// EvalRaw evaluates an expression and returns its JSON result.
func (s *Session) EvalRaw(ctx context.Context, expr string, timeout time.Duration) (json.RawMessage, error) {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	child, done := s.child(ctx, timeout)
	defer done()
	raw, err := chromedp.Run(child, chromedp.Evaluate[json.RawMessage](expr))
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// EvalPromise evaluates an expression whose value is a Promise, and waits for it
// to settle.
//
// The protocol exposes promise awaiting as a separate call, and the value here
// is only ever a small object, so the promise is parked on the page and polled.
// Every script that has to read a blob or run a fetch inside the page is async,
// which is why this exists at all.
func (s *Session) EvalPromise(ctx context.Context, expr string, timeout time.Duration) (json.RawMessage, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	key := fmt.Sprintf("__lamAwait%d", time.Now().UnixNano())
	setup := fmt.Sprintf(
		`(window[%q] = {done:false, err:null, value:null}, (async () => { try { const v = await (%s); window[%q] = {done:true, err:null, value:v}; } catch (e) { window[%q] = {done:true, err:String(e), value:null}; } })(), true)`,
		key, expr, key, key)
	if _, err := s.EvalRaw(ctx, setup, 15*time.Second); err != nil {
		return nil, err
	}

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		raw, err := s.EvalRaw(ctx, fmt.Sprintf("window[%q]", key), 15*time.Second)
		if err != nil {
			return nil, err
		}
		var state struct {
			Done  bool            `json:"done"`
			Err   string          `json:"err"`
			Value json.RawMessage `json:"value"`
		}
		if json.Unmarshal(raw, &state) == nil && state.Done {
			if state.Err != "" {
				return nil, fmt.Errorf("javascript: %s", state.Err)
			}
			return state.Value, nil
		}
		s.Sleep(ctx, 100*time.Millisecond)
	}
	return nil, fmt.Errorf("page script did not finish within %s", timeout)
}

// EvalInto evaluates an expression and decodes its JSON result into out.
func (s *Session) EvalInto(ctx context.Context, expr string, out any) error {
	raw, err := s.EvalRaw(ctx, expr, 15*time.Second)
	if err != nil {
		return err
	}
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// SelectorCount reports how many elements match a CSS selector.
func (s *Session) SelectorCount(ctx context.Context, selector string) (int, error) {
	var n int
	expr := fmt.Sprintf("document.querySelectorAll(%s).length", jsQuote(selector))
	if err := s.EvalInto(ctx, expr, &n); err != nil {
		return 0, err
	}
	return n, nil
}

// FocusElement moves the caret into an element without a synthesized mouse
// click. A click only focuses the element when the renderer treats the page as
// active; a window that never received OS focus drops the mouse event, the caret
// stays on the body, and the text typed afterwards goes nowhere. Focusing the
// element directly works in both a real window and a headless tab.
func (s *Session) FocusElement(ctx context.Context, selector string, timeout time.Duration) error {
	literal, err := json.Marshal(selector)
	if err != nil {
		return fmt.Errorf("focus %q: %w", selector, err)
	}
	expr := fmt.Sprintf(`(() => {
  const el = document.querySelector(%s);
  if (!el) return 'missing';
  if (el.scrollIntoView) el.scrollIntoView({block: 'center'});
  el.focus();
  return document.activeElement === el ? 'ok' : 'unfocused';
})()`, literal)

	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	deadline := time.Now().Add(timeout)
	state := "missing"
	for {
		if err := s.EvalInto(ctx, expr, &state); err == nil && state == "ok" {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("focus %q: %w", selector, err)
		}
		if time.Now().After(deadline) {
			if state == "unfocused" {
				return fmt.Errorf("focus %q: the element is present but refused focus", selector)
			}
			return fmt.Errorf("focus %q: no such element after %s", selector, timeout)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// WaitSelector waits until the selector matches at least one element.
func (s *Session) WaitSelector(ctx context.Context, selector string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	return s.run(ctx, timeout, chromedp.WaitReady(chromedp.CSS(selector)))
}

// Click focuses and clicks the first match.
func (s *Session) Click(ctx context.Context, selector string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return s.run(ctx, timeout, chromedp.Click(chromedp.CSS(selector)))
}

// InsertText dispatches one atomic text insertion, the same primitive
// Playwright's keyboard.insertText uses. Typing rune by rune would fire the
// composer's Enter-submits handler on any newline inside the prompt.
func (s *Session) InsertText(text string) error {
	_, err := chromedp.Run(s.browserCtx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		_, cerr := cdp.Call(ctx, t, input.InsertText, input.InsertTextParams{Text: text})
		return cerr
	}))
	return err
}

// PressEnter submits the composer.
func (s *Session) PressEnter() error {
	return chromedp.Do(s.browserCtx, chromedp.KeyEvent("\r"))
}

// Sleep waits without spinning the CPU.
func (s *Session) Sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// Location returns the current page URL.
func (s *Session) Location() (string, error) {
	loc, err := chromedp.Run(s.browserCtx, chromedp.Location())
	if err != nil {
		return "", err
	}
	return loc, nil
}

// BodyText returns the first n characters of the visible page text, which is
// enough to recognise a sign-in wall or an error card.
func (s *Session) BodyText(ctx context.Context, limit int) (string, error) {
	if limit <= 0 {
		limit = 2000
	}
	expr := fmt.Sprintf("(document.body && document.body.innerText || '').slice(0, %d)", limit)
	var text string
	if err := s.EvalInto(ctx, expr, &text); err != nil {
		return "", err
	}
	return text, nil
}

type pageAsset struct {
	OK   bool   `json:"ok"`
	Mime string `json:"mime"`
	B64  string `json:"b64"`
	Err  string `json:"err"`
}

// PageFetchBase64 downloads a (possibly blob:) URL inside the page and returns
// base64 bytes. Blob URLs are only readable from the document that created
// them, so the fetch has to happen in-page.
func (s *Session) PageFetchBase64(ctx context.Context, rawURL string) (string, string, error) {
	script := fmt.Sprintf(`(async () => {
  try {
    const r = await fetch(%s);
    const b = await r.blob();
    const buf = new Uint8Array(await b.arrayBuffer());
    let s = '';
    for (let i = 0; i < buf.length; i += 0x8000) s += String.fromCharCode.apply(null, buf.subarray(i, i + 0x8000));
    return { ok: true, mime: b.type || '', b64: btoa(s) };
  } catch (e) { return { ok: false, err: String(e) }; }
})()`, jsQuote(rawURL))

	raw, err := s.EvalPromise(ctx, script, 45*time.Second)
	if err != nil {
		return "", "", err
	}
	var res pageAsset
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", "", fmt.Errorf("browser: unreadable asset result: %w", err)
	}
	if !res.OK {
		return "", "", fmt.Errorf("browser: could not read the asset: %s", res.Err)
	}
	return res.B64, res.Mime, nil
}

// PageCanvasBase64 renders an already-loaded same-origin image to PNG through a
// canvas. Blob URLs are often revoked once the turn ends, while the decoded
// pixels stay available for as long as the element is on the page.
func (s *Session) PageCanvasBase64(ctx context.Context, rawURL string) (string, string, error) {
	script := fmt.Sprintf(`(async () => {
  try {
    const img = await new Promise((resolve, reject) => {
      const el = new Image();
      el.onload = () => resolve(el);
      el.onerror = () => reject(new Error('img load failed'));
      el.src = %s;
    });
    const canvas = document.createElement('canvas');
    canvas.width = img.naturalWidth;
    canvas.height = img.naturalHeight;
    canvas.getContext('2d').drawImage(img, 0, 0);
    const dataUrl = canvas.toDataURL('image/png');
    return { ok: true, mime: 'image/png', b64: dataUrl.slice(dataUrl.indexOf(',') + 1) };
  } catch (e) { return { ok: false, err: String(e) }; }
})()`, jsQuote(rawURL))

	raw, err := s.EvalPromise(ctx, script, 45*time.Second)
	if err != nil {
		return "", "", err
	}
	var res pageAsset
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", "", fmt.Errorf("browser: unreadable canvas result: %w", err)
	}
	if !res.OK {
		return "", "", fmt.Errorf("browser: canvas read failed: %s", res.Err)
	}
	return res.B64, res.Mime, nil
}

// DecodeBase64 turns a base64 payload (optionally a data: URL) into bytes.
func DecodeBase64(b64 string) ([]byte, error) {
	if strings.HasPrefix(b64, "data:") {
		if i := strings.Index(b64, ","); i >= 0 {
			b64 = b64[i+1:]
		}
	}
	return base64.StdEncoding.DecodeString(b64)
}

// jsQuote renders a Go string as a JavaScript string literal.
func jsQuote(s string) string {
	encoded, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	return string(encoded)
}

// DomainOf returns the host of a URL, used to scope seeded cookies.
func DomainOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Host
}

// CleanupTempProfiles removes throwaway profile directories left behind by
// crashed runs.
func CleanupTempProfiles() int {
	if strings.TrimSpace(os.Getenv("LAMROUTER_BROWSER_PROFILE_DIR")) != "" {
		return 0
	}
	matches, err := filepath.Glob(filepath.Join(os.TempDir(), "lamrouter-browser-*"))
	if err != nil {
		return 0
	}
	removed := 0
	for _, m := range matches {
		if st, err := os.Stat(m); err == nil && st.IsDir() && time.Since(st.ModTime()) > time.Hour {
			if os.RemoveAll(m) == nil {
				removed++
			}
		}
	}
	return removed
}
