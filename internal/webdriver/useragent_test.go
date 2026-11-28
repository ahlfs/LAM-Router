package webdriver

import (
	"os/exec"
	"strings"
	"testing"
)

func TestVersionMajor(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"Chromium 156.0.8078.79 built on Debian GNU/Linux 13 (trixie)", "156"},
		{"Google Chrome 140.0.7339.80", "140"},
		{"Chromium 156.0.8078.79 ", "156"},
		{"no version here", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := versionMajor(c.in); got != c.want {
			t.Fatalf("versionMajor(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// The UA handed to the browser must describe the binary that is installed.
// A hardcoded major (140) against a 156 binary is what made Google bounce a
// freshly harvested session back to sign-in.
func TestRealUserAgentMatchesInstalledBinary(t *testing.T) {
	ua := RealUserAgent()
	if ua == "" {
		t.Fatal("RealUserAgent returned an empty string")
	}
	if !strings.Contains(ua, "Chrome/") {
		t.Fatalf("RealUserAgent is not a Chrome UA: %q", ua)
	}
	if path := BrowserPath(); path == "" {
		t.Skip("no Chromium binary on this host")
	}
	out, err := exec.Command(BrowserPath(), "--version").Output()
	if err != nil {
		t.Skipf("cannot run the browser: %v", err)
	}
	major := versionMajor(string(out))
	if major == "" {
		t.Skip("cannot parse the browser version")
	}
	want := "Chrome/" + major + ".0.0.0"
	if !strings.Contains(ua, want) {
		t.Fatalf("RealUserAgent = %q, want it to carry %q", ua, want)
	}
}
