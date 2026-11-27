package routerapi

// Catalog cards for the browser-cookie providers added after the first port
// batch. Kept in its own file so the transport work and the catalog work can be
// reviewed apart, and so each new cookie provider adds one block instead of
// editing a shared literal.

func init() {
	known := make(map[string]bool, len(KnownCatalogSeeds))
	for _, s := range KnownCatalogSeeds {
		known[s.ID] = true
	}
	for _, s := range webCookieCatalogSeeds {
		if !known[s.ID] {
			KnownCatalogSeeds = append(KnownCatalogSeeds, s)
		}
	}
}

var webCookieCatalogSeeds = []ProviderDefinition{
	{
		ID:                "perplexity-web",
		Name:              "Perplexity Web (Pro/Max)",
		Category:          "web_cookie",
		Protocol:          "openai",
		DefaultBaseURL:    strPtr("https://www.perplexity.ai/rest/sse/perplexity_ask"),
		WebURL:            strPtr("https://www.perplexity.ai"),
		SupportsCustomURL: false,
		Status:            map[string]any{"state": "no_connections", "connectedCount": 0},
		Models: []map[string]any{
			{"id": "perplexity-web/pplx-auto", "object": "model"},
			{"id": "perplexity-web/pplx-sonar", "object": "model"},
			{"id": "perplexity-web/pplx-gpt", "object": "model"},
			{"id": "perplexity-web/pplx-gemini", "object": "model"},
			{"id": "perplexity-web/pplx-sonnet", "object": "model"},
			{"id": "perplexity-web/pplx-opus", "object": "model"},
			{"id": "perplexity-web/pplx-nemotron", "object": "model"},
		},
	},
	{
		ID:                "uc-web",
		Name:              "UC Web (uncensored.com)",
		Category:          "web_cookie",
		Protocol:          "openai",
		DefaultBaseURL:    strPtr("https://internal.chatuncensored.ai"),
		WebURL:            strPtr("https://uncensored.com"),
		SupportsCustomURL: false,
		Status:            map[string]any{"state": "no_connections", "connectedCount": 0},
		Models:            ucWebCatalogModels(),
	},
}

// ucWebCatalogModels lists the generation ids the uc-web transport serves. The
// image and video ids share one provider, so each entry carries its own kind and
// the dashboard can group them apart.
func ucWebCatalogModels() []map[string]any {
	imageIDs := []string{
		"seedream-v4.5", "seedream-v5", "seedream-v5-flash",
		"nano-banana-pro-ultra", "nano-banana-pro", "nano-banana", "nano-banana-2",
		"gpt-image", "gpt-image-2", "gpt-image-2.5-flare", "gpt-image-2.5-sunburst",
		"wan-2.6-image", "wan-2.7-text-to-image", "wan-2.7-text-to-image-pro",
		"prefect-pony-xl", "1.0", "1.1", "2.0", "flux-2-max",
		"SDXL", "realism", "realism-2", "z-image-turbo",
	}
	videoIDs := []string{
		"default", "turbo",
		"wan-2.2-uncensored", "wan-2.2-uncensored-v2",
		"wan-2.6", "wan-2.6-ultra", "wan-2.7", "wan-2.7-pro",
		"wan-2.7-uncensored", "wan-2.7-uncensored-v2",
		"wan-3.0", "wan-3.0-uncensored", "wan-3.0-uncensored-pro",
		"sora-2", "sora-2-pro", "grok-imagine-video",
		"bytedance-seedance-2.0", "seedance-2.0-fast",
		"seedance-2.0-uncensored", "seedance-2.0-fast-uncensored",
		"seedance-2.0-mini-uncensored", "seedance-2.0-mini-turbo",
		"seedance-v1.5-pro-uncensored", "seedance-2.5", "seedance-2.5-uncensored",
		"vidu-q3-uncensored", "av-gen-v2", "cosmos-predict", "minimax-h3",
		"happyhorse-1.0", "wan/v2.2-a14b",
	}

	models := make([]map[string]any, 0, len(imageIDs)+len(videoIDs))
	for _, id := range imageIDs {
		models = append(models, map[string]any{"id": "uc-web/" + id, "object": "model", "kind": "image"})
	}
	for _, id := range videoIDs {
		models = append(models, map[string]any{"id": "uc-web/" + id, "object": "model", "kind": "video"})
	}
	return models
}
