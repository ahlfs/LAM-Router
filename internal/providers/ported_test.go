package providers

import (
	"strings"
	"testing"
)

// Every provider ported from 9router must be reachable through the relay, so
// each needs a routable endpoint. A config with an empty BaseURL silently falls
// through to provider-node lookup at request time and fails with a confusing
// "look up provider node" error instead of an upstream answer.
func TestPortedProvidersAreRoutable(t *testing.T) {
	if len(portedProviderConfigs) == 0 {
		t.Fatal("ported provider table is empty")
	}
	for id, want := range portedProviderConfigs {
		got, ok := KnownProviders[id]
		if !ok {
			t.Errorf("%s: merged map does not contain it", id)
			continue
		}
		if got.BaseURL == "" {
			t.Errorf("%s: empty BaseURL", id)
		}
		if got.BaseURL != want.BaseURL {
			t.Errorf("%s: base URL = %q, want %q", id, got.BaseURL, want.BaseURL)
		}
		// Media and search providers are addressed by their own field; a chat
		// provider must answer on BaseURL.
		if got.ImageURL == "" && got.TTSURL == "" && got.STTURL == "" &&
			got.SearchURL == "" && !strings.Contains(got.BaseURL, "/") {
			t.Errorf("%s: not addressable on any endpoint", id)
		}
		if !got.NoAuth && (got.AuthHeader == "" || got.AuthScheme == "") {
			t.Errorf("%s: requires a key but has no auth header/scheme", id)
		}
	}
}

// The port must never replace a provider this repo already tuned: an upstream
// base URL would silently undo a local override (for example a regional host).
func TestPortedProvidersDoNotShadowRepoEntries(t *testing.T) {
	for id := range portedProviderConfigs {
		if _, ok := KnownProviders[id]; !ok {
			t.Fatalf("%s missing after init", id)
		}
	}
	// antigravity carries a local client identity and must keep its own config.
	if KnownProviders["antigravity"].Format != "gemini-native" {
		t.Fatal("ported entries overwrote the repo-local antigravity config")
	}
}

func TestPortedAliasesResolve(t *testing.T) {
	for alias, want := range portedProviderAliases {
		if got := ResolveAlias(alias); got != want {
			t.Errorf("alias %q -> %q, want %q", alias, got, want)
		}
	}
	// mmf is deliberately not ported: upstream hides it, and in this repo the
	// alias already points at mimo-free.
	if got := ResolveAlias("mmf"); got != "mimo-free" {
		t.Errorf("mmf alias repointed to %q", got)
	}
}
