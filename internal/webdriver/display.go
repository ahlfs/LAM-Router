package webdriver

// Browser liveness.

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// waitForBrowserExit blocks until the browser serving dir stops answering, or
// the timeout expires. A SIGTERM is asynchronous, and starting a visible launch
// while the old process still holds the profile lock fails the same way as
// never stopping it.
func waitForBrowserExit(dir string, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !PersistentBrowserRunning(dir) {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// LiveBrowserInfo reports whether a browser serves the profile, and whether it
// is headless.
//
// The distinction matters twice. A headless browser that holds the profile can
// never show a sign-in window, so a harvest has to replace it; and attaching a
// chat to it replays the session as HeadlessChrome, which sites treat as a
// stolen cookie.
func LiveBrowserInfo(profileDir string) (running bool, headless bool) {
	dir := strings.TrimSpace(profileDir)
	if dir == "" {
		return false, false
	}
	wsURL, ok := devToolsAddr(dir)
	if !ok {
		return false, false
	}
	rest := strings.TrimPrefix(wsURL, "ws://")
	host, _, ok := strings.Cut(rest, "/")
	if !ok {
		return false, false
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + host + "/json/version")
	if err != nil {
		return false, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, false
	}
	var info struct {
		UserAgent string `json:"User-Agent"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		// It answers, so it is running; the UA is simply unknown.
		return true, false
	}
	return true, strings.Contains(info.UserAgent, "HeadlessChrome")
}
