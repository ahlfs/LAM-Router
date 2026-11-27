package webcookie

// Interactive web-login harvesting for cookie/トークン transports.
//
// Browser-cookie providers have no API key to paste in the usual sense: the
// credential is a session artefact the site only issues to a real signed-in
// browser. Rather than asking the operator to hand-copy it out of DevTools, the
// router opens a real Chromium window, lets the human sign in, and reads the
// artefact out of the page's own storage.
//
// Nothing here types credentials or talks to the identity provider: the browser
// session belongs to the operator. This code only reads a value the page has
// already stored after a login the operator performed.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/chromedp/chromedp"
)

// DeepSeekLoginURL is where the operator signs in to chat.deepseek.com.
const DeepSeekLoginURL = "https://chat.deepseek.com/sign_in"

// deepSeekTokenScript reads the userToken the DeepSeek web client keeps in
// localStorage. The client stores either a raw string or {"value": "...",
// "__version": "0"}, so the unwrapping happens here as well as Go-side.
const deepSeekTokenScript = `(() => {
  try {
    const raw = window.localStorage.getItem('userToken');
    if (!raw) return '';
    try {
      const parsed = JSON.parse(raw);
      if (parsed && typeof parsed.value === 'string') return parsed.value;
    } catch (e) { /* raw string */ }
    return raw;
  } catch (e) { return ''; }
})()`

// NormalizeDeepSeekToken unwraps DeepSeek's JSON-wrapped localStorage value.
// A wrapper whose `value` is null (or any non-string) means the visitor is not
// signed in: the client stores {"value":null,...} for guests, and treating that
// 30-character blob as a credential is how a guest session gets misread as a
// real login.
func NormalizeDeepSeekToken(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "{") {
		var wrapped struct {
			Value json.RawMessage `json:"value"`
		}
		if err := json.Unmarshal([]byte(s), &wrapped); err == nil && len(wrapped.Value) > 0 {
			var value string
			if err := json.Unmarshal(wrapped.Value, &value); err != nil {
				return ""
			}
			return value
		}
	}
	return strings.Trim(s, `"`)
}

// browserPath finds a Chromium-family binary to drive.
func browserPath() string {
	if p := strings.TrimSpace(os.Getenv("LAMROUTER_CHROME_PATH")); p != "" {
		return p
	}
	candidates := []string{
		"/usr/bin/chromium",
		"/usr/bin/chromium-browser",
		"/usr/bin/google-chrome",
		"/usr/bin/google-chrome-stable",
		"/snap/bin/chromium",
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	return ""
}

// profileDir returns the persistent browser profile root. Reusing it means the
// second login is usually already authenticated, and Cloudflare clearance
// cookies stay warm between runs.
func profileDir() (string, error) {
	if p := strings.TrimSpace(os.Getenv("LAMROUTER_WEBCOOKIE_PROFILE_DIR")); p != "" {
		return p, os.MkdirAll(p, 0o700)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("locate home directory: %w", err)
	}
	dir := filepath.Join(home, ".lam-router", "browser-profile")
	return dir, os.MkdirAll(dir, 0o700)
}

// HarvestDeepSeekToken opens a visible browser at the DeepSeek sign-in page and
// polls localStorage until a userToken shows up or the timeout expires.
func HarvestDeepSeekToken(ctx context.Context, timeout time.Duration) (string, error) {
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	dir, err := profileDir()
	if err != nil {
		return "", err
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
	defer cancelAlloc()
	browserCtx, cancelBrowser := chromedp.NewContext(allocCtx)
	defer cancelBrowser()

	// The first Run allocates the browser and binds its lifetime to this
	// context, so it deliberately carries no per-call timeout; the caller's
	// context bounds the whole harvest instead.
	if _, err := chromedp.Run(browserCtx, chromedp.Navigate(DeepSeekLoginURL)); err != nil {
		return "", fmt.Errorf("open the DeepSeek sign-in page: %w", err)
	}

	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		pollCtx, cancelPoll := context.WithTimeout(browserCtx, 15*time.Second)
		raw, err := chromedp.Run(pollCtx, chromedp.Evaluate[string](deepSeekTokenScript))
		cancelPoll()
		if err != nil {
			lastErr = err
		} else if token := NormalizeDeepSeekToken(raw); len(token) >= 20 {
			return token, nil
		}

		select {
		case <-ctx.Done():
			return "", fmt.Errorf("no DeepSeek userToken appeared before the timeout — finish signing in inside the browser window that opened")
		case <-time.After(1200 * time.Millisecond):
		}
	}
	if lastErr != nil {
		return "", fmt.Errorf("no DeepSeek userToken appeared before the timeout (last read error: %w)", lastErr)
	}
	return "", fmt.Errorf("no DeepSeek userToken appeared before the timeout — finish signing in inside the browser window")
}
