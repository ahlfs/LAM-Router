package webdriver

// A persistent browser outlives the request that started it.
//
// Some sites do not accept a replayed cookie jar: google.com issues a session
// that is only valid in the browser process that created it, so a jar copied to
// a fresh profile — or even the same profile after the window closed — is
// treated as anonymous. For those providers the only working credential is the
// live browser, which means the browser must survive both the request and a
// router restart.
//
// Persist therefore changes the launch twice over:
//   - Chromium starts detached (KeepOpen) on the profile, writes its debugging
//     address to DevToolsActivePort in that profile, and is not killed when the
//     session ends.
//   - The next launch reads that file, checks the browser still answers, and
//     attaches to it instead of starting a second one. Chromium refuses to
//     share a profile anyway, so attaching is also what keeps the singleton
//     lock from failing the launch.

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
)

// devToolsAddr reports the debugging websocket address that a persistent
// Chromium wrote into dir. The file's first line is the port, the second the
// path, and a stale file is normal: the browser may have exited.
func devToolsAddr(dir string) (string, bool) {
	data, err := os.ReadFile(filepath.Join(dir, "DevToolsActivePort"))
	if err != nil {
		return "", false
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) < 2 {
		return "", false
	}
	port := strings.TrimSpace(lines[0])
	path := strings.TrimSpace(lines[1])
	if port == "" || path == "" {
		return "", false
	}
	return "ws://127.0.0.1:" + port + path, true
}

// browserAnswers reports whether a DevTools endpoint still serves.
//
// A Chrome that was killed leaves DevToolsActivePort behind, and dialling it
// would fail with a connection error that reads like a broken profile. Asking
// over HTTP first turns that into a clean "start a new one".
func browserAnswers(wsURL string) bool {
	// ws://127.0.0.1:PORT/devtools/browser/ID -> http://127.0.0.1:PORT/json/version
	rest := strings.TrimPrefix(wsURL, "ws://")
	host, _, ok := strings.Cut(rest, "/")
	if !ok {
		return false
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://" + host + "/json/version")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// existingPageTarget returns the id of an already-open page that carries a real
// site, so a re-attach can use it instead of opening one more tab.
//
// Only http(s) pages qualify: about:blank and chrome:// surfaces cannot be
// navigated to a provider, and the DevTools front end must never be reused as a
// request page.
func existingPageTarget(wsURL string) (string, bool) {
	rest := strings.TrimPrefix(wsURL, "ws://")
	host, _, ok := strings.Cut(rest, "/")
	if !ok {
		return "", false
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://" + host + "/json/list")
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()

	var targets []struct {
		ID   string `json:"id"`
		Type string `json:"type"`
		URL  string `json:"url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&targets); err != nil {
		return "", false
	}
	for _, t := range targets {
		if t.Type != "page" {
			continue
		}
		if strings.HasPrefix(t.URL, "http://") || strings.HasPrefix(t.URL, "https://") {
			return t.ID, true
		}
	}
	return "", false
}

// PersistentBrowserRunning reports whether a browser is still serving on dir.
//
// A harvest asks this before clearing the profile: a browser that is still up
// holds the live sign-in, and renaming the directory under it throws away a
// session that already worked.
func PersistentBrowserRunning(profileDir string) bool {
	dir := strings.TrimSpace(profileDir)
	if dir == "" {
		return false
	}
	wsURL, ok := devToolsAddr(dir)
	if !ok {
		return false
	}
	return browserAnswers(wsURL)
}

// attachPersistent connects to the browser already running on dir. The second
// return value is false when there is nothing to attach to.
//
// The returned cancel pair closes this tab and the websocket, and leaves the
// browser running: a remote allocator owns no process, so there is nothing to
// kill.
func attachPersistent(ctx context.Context, dir string, timeout time.Duration) (*Session, bool) {
	wsURL, ok := devToolsAddr(dir)
	if !ok || !browserAnswers(wsURL) {
		return nil, false
	}

	// The browser is borrowed, not owned: the websocket to it must outlive the
	// caller. Binding the dial to a job context is what broke the lease — the
	// job cancels its context the moment the credential is returned, the
	// connection to a still-running Chromium dies with it, and every later
	// request then tries to launch a second browser on a locked profile
	// ("Opening in existing browser session").
	allocCtx, cancelAlloc := remote.NewAllocator(context.WithoutCancel(ctx), wsURL)

	// Reuse a page that is already open. chromedp opens a fresh tab for every
	// context, and a browser that lives for days would otherwise collect one tab
	// per request until the process runs out of memory.
	opts := []chromedp.ContextOption{}
	if id, found := existingPageTarget(wsURL); found {
		opts = append(opts, chromedp.WithTargetID(target.ID(id)))
	}
	browserCtx, cancelBrowser := chromedp.NewContext(allocCtx, opts...)

	done := make(chan error, 1)
	go func() {
		// Location forces the allocation: chromedp starts the tab on the first
		// Run, and an error here means the browser went away between the probe
		// and the dial.
		_, err := chromedp.Run(browserCtx, chromedp.Location())
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			cancelBrowser()
			cancelAlloc()
			return nil, false
		}
	case <-time.After(timeout):
		cancelBrowser()
		cancelAlloc()
		return nil, false
	case <-ctx.Done():
		cancelBrowser()
		cancelAlloc()
		return nil, false
	}

	return &Session{
		browserCtx: browserCtx,
		cancel: func() {
			cancelBrowser()
			cancelAlloc()
		},
		persist: true,
	}, true
}

// persistentAllocOpts are the allocator options that start a browser the router
// later re-attaches to.
//
// KeepOpen detaches the process and skips the kill on context cancel; the
// websocket dialer is required for it, because the pipe transport dies with the
// router process and takes the browser down with it.
func persistentAllocOpts() []chromedp.ExecAllocatorOption {
	return []chromedp.ExecAllocatorOption{
		chromedp.KeepOpen,
		remote.WebSocket,
	}
}

// ClosePersistentBrowsers shuts down the browser running on a persistent
// profile. It is the reset path: a browser that is signed out has to be
// replaced, and Chromium will not start a second one on the same profile.
func ClosePersistentBrowsers(profileDir string) error {
	dir, err := profileDirAt(profileDir)
	if err != nil {
		return err
	}
	wsURL, ok := devToolsAddr(dir)
	if !ok || !browserAnswers(wsURL) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	allocCtx, cancelAlloc := remote.NewAllocator(ctx, wsURL)
	defer cancelAlloc()
	browserCtx, cancelBrowser := chromedp.NewContext(allocCtx)
	defer cancelBrowser()
	if _, err := chromedp.Run(browserCtx, chromedp.Location()); err != nil {
		return err
	}
	// Browser.close on the browser connection. chromedp.Cancel cannot be used
	// here: the remote allocator only attaches, so its context has no process
	// to stop and Cancel just closes the tab.
	closeAction := chromedp.Action[chromedp.Void](func(ctx context.Context, t *chromedp.Target) (chromedp.Void, error) {
		return chromedp.Void{}, t.Call(ctx, "Browser.close", nil, nil)
	})
	_, err = chromedp.Run(browserCtx, closeAction)
	return err
}
