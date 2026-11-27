package media

import (
	"testing"

	"lamrouter/internal/providers"
)

// Search, scrape and fetch upstreams publish one full endpoint. Appending the
// local path to their root produced URLs like https://xquik.com/.../search/v1/search,
// which no upstream serves.
func TestMediaTargetURLPrefersDeclaredEndpoint(t *testing.T) {
	cases := []struct {
		name     string
		cfg      providers.ProviderConfig
		endpoint string
		want     string
	}{
		{
			name:     "search provider with full endpoint",
			cfg:      providers.ProviderConfig{BaseURL: "https://xquik.com/api/v1/x/tweets/search", SearchURL: "https://xquik.com/api/v1/x/tweets/search"},
			endpoint: "/v1/search",
			want:     "https://xquik.com/api/v1/x/tweets/search",
		},
		{
			name:     "fetch provider with full endpoint",
			cfg:      providers.ProviderConfig{BaseURL: "https://api.search.tinyfish.ai", FetchURL: "https://api.fetch.tinyfish.ai"},
			endpoint: "/v1/web/fetch",
			want:     "https://api.fetch.tinyfish.ai",
		},
		{
			name:     "scrape uses fetch endpoint too",
			cfg:      providers.ProviderConfig{BaseURL: "https://api.firecrawl.com/v1", FetchURL: "https://api.firecrawl.com/v1/scrape"},
			endpoint: "/v1/scrape",
			want:     "https://api.firecrawl.com/v1/scrape",
		},
		{
			name:     "provider without override keeps root plus path",
			cfg:      providers.ProviderConfig{BaseURL: "https://api.example.com"},
			endpoint: "/v1/search",
			want:     "https://api.example.com/v1/search",
		},
		{
			name:     "media endpoint is never rewritten",
			cfg:      providers.ProviderConfig{BaseURL: "https://api.example.com", SearchURL: "https://search.example"},
			endpoint: "/v1/images/generations",
			want:     "https://api.example.com/v1/images/generations",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mediaTargetURL(&tc.cfg, tc.endpoint); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
