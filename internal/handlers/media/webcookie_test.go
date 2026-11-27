package media

// The web-cookie dispatch must only claim the providers it actually serves; any
// other provider has to fall through to the generic relay.

import (
	"testing"

	"lamrouter/internal/handlers/shared"
)

func TestWebCookieMediaProviderRouting(t *testing.T) {
	cases := []struct {
		provider string
		want     string
	}{
		{"uc-web", "uc-web"},
		{"perplexity-web", ""}, // chat only: media must keep falling through
		{"openai", ""},
		{"deepseek-web", ""},
	}
	for _, c := range cases {
		got := webCookieMediaProvider(&shared.ModelInfo{Provider: c.provider})
		if got != c.want {
			t.Errorf("webCookieMediaProvider(%q) = %q, want %q", c.provider, got, c.want)
		}
	}
	if got := webCookieMediaProvider(nil); got != "" {
		t.Errorf("nil model info must not claim a provider, got %q", got)
	}
}
