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
// the full app to this string.
const DefaultUserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36"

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
}

// Session is one live Chromium process with a single page.
type Session struct {
	browserCtx context.Context
	cancel     func()
	held       bool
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
	dir, err := profileDir()
	if err != nil {
		release()
		return nil, err
	}

	allocOpts := append(chromedp.DefaultExecAllocatorOptions[:],
		// The default set announces itself as automated; the sites this package
		// drives branch on that, so the flags are overridden back to a plain
		// browser.
		chromedp.Flag("enable-automation", false),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.Flag("disable-dev-shm-usage", true),
		chromedp.UserDataDir(dir),
		chromedp.WindowSize(1280, 900),
	)
	ua := strings.TrimSpace(opts.UserAgent)
	if ua == "" {
		ua = DefaultUserAgent
	}
	allocOpts = append(allocOpts, chromedp.UserAgent(ua))
	if path := BrowserPath(); path != "" {
		allocOpts = append(allocOpts, chromedp.ExecPath(path))
	}

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(ctx, allocOpts...)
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
		release()
		return nil, fmt.Errorf("browser: Chromium did not start within %s", launchTimeout)
	case <-ctx.Done():
		cancelBrowser()
		cancelAlloc()
		release()
		return nil, fmt.Errorf("browser: launch cancelled: %w", ctx.Err())
	}
	if err != nil {
		cancelBrowser()
		cancelAlloc()
		release()
		return nil, fmt.Errorf("browser: launch Chromium: %w", err)
	}

	return &Session{
		browserCtx: browserCtx,
		cancel: func() {
			cancelBrowser()
			cancelAlloc()
		},
		held: true,
	}, nil
}

// Close tears the browser down and releases the session slot. Safe to call
// twice.
func (s *Session) Close() {
	if s == nil || s.cancel == nil {
		return
	}
	s.cancel()
	s.cancel = nil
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
