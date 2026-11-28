package webdist

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The browser-login page is shipped outside the React bundle, so it has to stand
// on its own. This pins the parts the dashboard cannot provide for it.
func TestWebLoginPageIsSelfContained(t *testing.T) {
	rec := httptest.NewRecorder()
	ServeWebLogin(rec, httptest.NewRequest(http.MethodGet, "/web-login", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Errorf("content type = %q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("cache control = %q, want no-store", cc)
	}

	page := rec.Body.String()
	for _, want := range []string{
		"/v1/providers/web-login",
		"/v1/providers/web-login/job",
		"/v1/providers/catalog",
		"async: true",
		`credentials: "same-origin"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page does not reference %q", want)
		}
	}

	// The router never accepts a password or a code, so the page must carry no
	// field for one. The warning text may name them; an input may not.
	lower := strings.ToLower(page)
	for _, banned := range []string{`type="password"`, `<input`, "name=\"otp\""} {
		if strings.Contains(lower, banned) {
			t.Errorf("page contains %q", banned)
		}
	}
}

func TestWebLoginPageEmbedded(t *testing.T) {
	data, err := distFS.ReadFile("dist/web-login.html")
	if err != nil {
		t.Fatalf("web-login.html not embedded: %v", err)
	}
	if len(data) < 1000 {
		t.Fatalf("page looks truncated: %d bytes", len(data))
	}
}

// The providers screen shows this page inside its own panel via ?embed=1. That
// contract has to stay: the flag must trim the standalone chrome, and the page
// must report the outcome back so the panel can close.
func TestWebLoginPageSupportsEmbedMode(t *testing.T) {
	data, err := distFS.ReadFile("dist/web-login.html")
	if err != nil {
		t.Fatalf("web-login.html not embedded: %v", err)
	}
	page := string(data)

	for _, want := range []string{
		`get("embed") === "1"`, // opt-in detection
		"html.embed h1",        // chrome trimmed when embedded
		"lr-weblogin",          // message type the panel listens for
		"postMessage",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page is missing %q", want)
		}
	}
}

// The launcher must open a panel, not navigate. Navigating away from /providers
// is exactly what the panel exists to avoid.
func TestWebLoginLauncherDoesNotNavigate(t *testing.T) {
	data, err := distFS.ReadFile("dist/assets/lr-weblogin-launcher.js")
	if err != nil {
		t.Fatalf("launcher not embedded: %v", err)
	}
	script := string(data)

	if strings.Contains(script, `href = "/web-login"`) {
		t.Error("launcher still links to the standalone page instead of opening the panel")
	}
	if !strings.Contains(script, "/web-login?embed=1") {
		t.Error("launcher does not load the embedded page")
	}
	if !strings.Contains(script, `"lr-weblogin"`) {
		t.Error("launcher does not listen for the embedded page outcome")
	}
}

// On a provider screen the action belongs beside "Add connection", where an
// operator looks when a card has no credential. The catalogue keeps the floating
// action because no single card owns it there.
func TestWebLoginLauncherPlacesActionBesideAddConnection(t *testing.T) {
	data, err := distFS.ReadFile("dist/assets/lr-weblogin-launcher.js")
	if err != nil {
		t.Fatalf("launcher not embedded: %v", err)
	}
	script := string(data)

	for _, want := range []string{
		"add connection",          // toolbar label it anchors to
		"toolbarBar",              // the lookup that finds that toolbar
		"lr-weblogin-inline",      // the button it inserts there
		"&provider=",              // tells the panel which flow to open
		"&autostart=1",            // and to start without a second click
		"/v1/providers/web-login", // supported list comes from the router
	} {
		if !strings.Contains(script, want) {
			t.Errorf("launcher is missing %q", want)
		}
	}
}

// The panel has to honour the provider and autostart hints, otherwise the button
// beside "Add connection" would open a list instead of starting the login.
func TestWebLoginPageAcceptsProviderHint(t *testing.T) {
	data, err := distFS.ReadFile("dist/web-login.html")
	if err != nil {
		t.Fatalf("web-login.html not embedded: %v", err)
	}
	page := string(data)

	for _, want := range []string{
		`get("provider")`,
		`get("autostart") === "1"`,
		"focusProvider",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page is missing %q", want)
		}
	}
}
