package routerapi

import (
	"sort"

	"lamrouter/internal/proxy/executor"
)

// Catalog cards for the browser-cookie providers.
//
// The model list of every card is derived from the executor that actually
// serves the ids, never written by hand here: a hand-kept list is exactly how
// the dashboard came to advertise ids the transport could not answer (media ids
// with no implementation, and Gemini model names that are not in the site's
// picker). Deriving keeps the card and the capability in one place, so the list
// the operator reads is the list that runs.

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
		Models:            chatModels("perplexity-web", executor.PerplexityModelIDs()),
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
		Models: unionModels(
			kindedModels("uc-web", executor.UCImageModelIDs(), "image"),
			kindedModels("uc-web", executor.UCVideoModelIDs(), "video"),
		),
	},
	{
		ID:                "grok-web",
		Name:              "Grok Web (Subscription)",
		Category:          "web_cookie",
		Protocol:          "openai",
		DefaultBaseURL:    strPtr("https://grok.com/rest/app-chat/conversations/new"),
		WebURL:            strPtr("https://grok.com"),
		SupportsCustomURL: false,
		Status:            map[string]any{"state": "no_connections", "connectedCount": 0},
		Models:            chatModels("grok-web", executor.GrokWebCatalogIDs()),
	},
	{
		ID:                "gemini-web",
		Name:              "Gemini Web (Google Account)",
		Category:          "web_cookie",
		Protocol:          "openai",
		DefaultBaseURL:    strPtr("https://gemini.google.com/app"),
		WebURL:            strPtr("https://gemini.google.com/app"),
		SupportsCustomURL: false,
		Status:            map[string]any{"state": "no_connections", "connectedCount": 0},
		Models:            geminiWebModels(),
	},
	{
		ID:                "muse-web",
		Name:              "Muse Web (muse.ai Hatch)",
		Category:          "web_cookie",
		Protocol:          "openai",
		DefaultBaseURL:    strPtr("https://muse.ai/thread/new"),
		WebURL:            strPtr("https://muse.ai"),
		SupportsCustomURL: false,
		Status:            map[string]any{"state": "no_connections", "connectedCount": 0},
		Models:            museWebModels(),
	},
}

// chatModels prefixes each id with the provider and marks it as a chat model.
func chatModels(provider string, ids []string) []map[string]any {
	out := make([]map[string]any, 0, len(ids))
	for _, id := range sortedCopy(ids) {
		out = append(out, map[string]any{"id": provider + "/" + id, "object": "model"})
	}
	return out
}

// kindedModels is chatModels for one media kind, so the dashboard can group
// image and video entries apart.
func kindedModels(provider string, ids []string, kind string) []map[string]any {
	out := make([]map[string]any, 0, len(ids))
	for _, id := range sortedCopy(ids) {
		out = append(out, map[string]any{"id": provider + "/" + id, "object": "model", "kind": kind})
	}
	return out
}

func unionModels(groups ...[]map[string]any) []map[string]any {
	var out []map[string]any
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

// geminiWebModels splits the served ids into chat modes and the image id. The
// ids come from the executor, so the picker entries and the card cannot drift.
func geminiWebModels() []map[string]any {
	var chat, image []string
	for _, id := range executor.GeminiWebModelIDs() {
		if id == "gemini-image" {
			image = append(image, id)
			continue
		}
		chat = append(chat, id)
	}
	return unionModels(
		chatModels("gemini-web", chat),
		kindedModels("gemini-web", image, "image"),
	)
}

// museWebModels marks the two media ids the muse transport also serves.
func museWebModels() []map[string]any {
	var chat, image, video []string
	for _, id := range executor.MuseModelIDs() {
		switch id {
		case "muse-image":
			image = append(image, id)
		case "muse-video":
			video = append(video, id)
		default:
			chat = append(chat, id)
		}
	}
	return unionModels(
		chatModels("muse-web", chat),
		kindedModels("muse-web", image, "image"),
		kindedModels("muse-web", video, "video"),
	)
}

func sortedCopy(ids []string) []string {
	out := append([]string(nil), ids...)
	sort.Strings(out)
	return out
}
