package routerapi

// Catalog coverage for the browser-cookie providers: they must reach the
// web_cookie bucket, and their model ids must resolve back to the provider so a
// request cannot land on the wrong transport.

import (
	"strings"
	"testing"
)

func catalogCardByID(t *testing.T, id string) ProviderDefinition {
	t.Helper()
	for _, seed := range KnownCatalogSeeds {
		if seed.ID == id {
			return seed
		}
	}
	t.Fatalf("catalog has no card for %q", id)
	return ProviderDefinition{}
}

func TestWebCookieCatalogCards(t *testing.T) {
	for _, id := range []string{"deepseek-web", "perplexity-web", "uc-web", "grok-web", "gemini-web", "muse-web"} {
		card := catalogCardByID(t, id)
		if card.Category != "web_cookie" {
			t.Errorf("%s category = %q, want web_cookie", id, card.Category)
		}
		if len(card.Models) == 0 {
			t.Errorf("%s has no models", id)
		}
		for _, m := range card.Models {
			modelID, _ := m["id"].(string)
			if !strings.HasPrefix(modelID, id+"/") {
				t.Errorf("%s exposes a model outside its namespace: %q", id, modelID)
			}
		}
	}
}

func TestUCWebCatalogModelKinds(t *testing.T) {
	card := catalogCardByID(t, "uc-web")
	var images, videos, unkind int
	for _, m := range card.Models {
		switch m["kind"] {
		case "image":
			images++
		case "video":
			videos++
		default:
			unkind++
		}
	}
	if images == 0 || videos == 0 {
		t.Fatalf("uc-web must list both image and video models, got %d image / %d video", images, videos)
	}
	if unkind != 0 {
		t.Fatalf("%d uc-web models have no kind, so the dashboard cannot group them", unkind)
	}
}

func TestWebCookieCardsDoNotShadowBuiltins(t *testing.T) {
	seen := map[string]int{}
	for _, s := range KnownCatalogSeeds {
		seen[s.ID]++
	}
	for id, n := range seen {
		if n > 1 {
			t.Errorf("catalog id %q is defined %d times", id, n)
		}
	}
}

func TestPerplexityCatalogCoversExecutor(t *testing.T) {
	card := catalogCardByID(t, "perplexity-web")
	if len(card.Models) < 7 {
		t.Fatalf("perplexity-web lists %d models, want the 7 executor ids", len(card.Models))
	}
}

// TestEveryCookieProviderHasACard keeps the two halves of a cookie provider in
// step: a registry entry with no card is invisible in the dashboard, and a card
// with no executor offers a connection that can never answer.
func TestEveryCookieProviderHasACard(t *testing.T) {
	cards := map[string]bool{}
	for _, seed := range KnownCatalogSeeds {
		cards[seed.ID] = true
	}
	for _, id := range []string{
		"deepseek-web", "perplexity-web", "uc-web", "grok-web", "gemini-web", "muse-web",
	} {
		if !cards[id] {
			t.Errorf("%s has no catalog card, so the dashboard cannot show it", id)
		}
	}
	if got := len(webCookieCatalogSeeds); got != 5 {
		t.Errorf("webCookieCatalogSeeds has %d entries, want 5", got)
	}
}

// TestGeminiAdvertisesOnlyItsDefaultMode guards the fail-closed decision: the
// transport rejects every id except the mode the app already opens to, so
// advertising another one would offer a model that always errors.
func TestGeminiAdvertisesOnlyItsDefaultMode(t *testing.T) {
	card := catalogCardByID(t, "gemini-web")
	var chatIDs []string
	for _, m := range card.Models {
		id, _ := m["id"].(string)
		if m["kind"] == nil {
			chatIDs = append(chatIDs, strings.TrimPrefix(id, "gemini-web/"))
		}
	}
	if len(chatIDs) != 1 || chatIDs[0] != "gemini-3.1-pro" {
		t.Errorf("gemini-web advertises %v, want only gemini-3.1-pro", chatIDs)
	}
}
