package webcookie

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A fresh sign-in must not inherit cookies from the previous attempt: Google
// reads the old jar as a replay and revokes the session seconds after it issues
// one. The reset has to leave an empty directory behind, and it must keep the
// old one so a failed run can still be inspected.
func TestResetProfileDirMovesOldJar(t *testing.T) {
	base := filepath.Join(t.TempDir(), "browser-profile")
	if err := os.MkdirAll(filepath.Join(base, "Default"), 0o700); err != nil {
		t.Fatalf("seed profile: %v", err)
	}
	jar := filepath.Join(base, "Default", "Cookies")
	if err := os.WriteFile(jar, []byte("old session"), 0o600); err != nil {
		t.Fatalf("seed jar: %v", err)
	}

	if err := resetProfileDir(base); err != nil {
		t.Fatalf("reset: %v", err)
	}

	if _, err := os.Stat(jar); !os.IsNotExist(err) {
		t.Fatalf("the old jar is still in the profile: err=%v", err)
	}
	if info, err := os.Stat(base); err != nil || !info.IsDir() {
		t.Fatalf("the profile was not recreated: err=%v", err)
	}
	backups, _ := filepath.Glob(base + ".reset-*")
	if len(backups) != 1 {
		t.Fatalf("want 1 backup, got %d", len(backups))
	}
	if _, err := os.Stat(filepath.Join(backups[0], "Default", "Cookies")); err != nil {
		t.Fatalf("the backup lost the old jar: %v", err)
	}
}

// Each reset is a whole browser profile, so only the newest two are kept.
func TestResetProfileDirKeepsTwoBackups(t *testing.T) {
	base := filepath.Join(t.TempDir(), "browser-profile")
	for i := 0; i < 4; i++ {
		if err := os.MkdirAll(base, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(base, "marker"), []byte("x"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		if err := resetProfileDir(base); err != nil {
			t.Fatalf("reset %d: %v", i, err)
		}
	}
	if got := len(mustGlob(t, base+".reset-*")); got > 2 {
		t.Fatalf("want at most 2 backups, got %d", got)
	}
}

func mustGlob(t *testing.T, pattern string) []string {
	t.Helper()
	out, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	return out
}

// GeminiWebLogin drives both new fields. Losing either one silently returns the
// behaviour that made the login report success and the first request fail.
func TestGeminiLoginResetsProfileAndSettles(t *testing.T) {
	if !GeminiWebLogin.ResetProfile {
		t.Fatal("gemini-web must reset the profile before a sign-in")
	}
	if GeminiWebLogin.SettleDelay < 5e9 {
		t.Fatalf("gemini-web settle delay too short: %s", GeminiWebLogin.SettleDelay)
	}
	if !strings.Contains(GeminiWebLogin.AfterLoginURL, "google.com") {
		t.Fatalf("gemini-web lost its parent-domain round trip: %q", GeminiWebLogin.AfterLoginURL)
	}
}
