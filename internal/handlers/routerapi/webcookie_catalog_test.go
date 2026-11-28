package routerapi

// Catalog coverage for the browser-cookie providers: they must reach the
// web_cookie bucket, and their model ids must resolve back to the provider so a
// request cannot land on the wrong transport.

import (
	"strings"
	"testing"

	"lamrouter/internal/proxy/executor"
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

// TestGeminiAdvertisesPickerModes guards that the card lists exactly the modes
// the transport serves: one id per entry of the live gemini.google.com picker,
// plus the image id. A hand-written list is what let the card advertise
// per-version names ("gemini-3.1-pro", "gemini-3.7-flash") that the site does
// not render.
func TestGeminiAdvertisesPickerModes(t *testing.T) {
	card := catalogCardByID(t, "gemini-web")
	var chatIDs, imageIDs []string
	for _, m := range card.Models {
		id, _ := m["id"].(string)
		if m["kind"] == "image" {
			imageIDs = append(imageIDs, strings.TrimPrefix(id, "gemini-web/"))
			continue
		}
		chatIDs = append(chatIDs, strings.TrimPrefix(id, "gemini-web/"))
	}

	wantChat := map[string]bool{"auto": true, "gemini-4-hydrogen": true, "gemini-4-neon": true, "gemini-4-carbon": true}
	if len(chatIDs) != len(wantChat) {
		t.Fatalf("gemini-web advertises %v, want %d picker modes", chatIDs, len(wantChat))
	}
	for _, id := range chatIDs {
		if !wantChat[id] {
			t.Errorf("gemini-web advertises %q, which is not a mode of the live picker", id)
		}
	}
	if len(imageIDs) != 1 || imageIDs[0] != "gemini-image" {
		t.Errorf("gemini-web image ids = %v, want [gemini-image]", imageIDs)
	}
}

// TestWebCookieCardsServeOnlyImplementedIDs is the drift guard for every cookie
// card: an advertised id must be an id its executor accepts. It caught two dead
// grok-web media ids that had no implementation behind them.
func TestWebCookieCardsServeOnlyImplementedIDs(t *testing.T) {
	served := map[string]map[string]bool{
		"deepseek-web":   idSet(executor.DeepSeekWebModelIDs()),
		"perplexity-web": idSet(executor.PerplexityModelIDs()),
		"grok-web":       idSet(executor.GrokWebModelIDs()),
		"gemini-web":     idSet(executor.GeminiWebModelIDs()),
		"muse-web":       idSet(executor.MuseModelIDs()),
		"uc-web":         idSet(append(executor.UCImageModelIDs(), executor.UCVideoModelIDs()...)),
	}

	for _, card := range KnownCatalogSeeds {
		if card.Category != "web_cookie" {
			continue
		}
		allowed, ok := served[card.ID]
		if !ok {
			t.Errorf("%s: no executor id list registered in this test", card.ID)
			continue
		}
		if len(card.Models) == 0 {
			t.Errorf("%s: card advertises no models", card.ID)
		}
		for _, m := range card.Models {
			id, _ := m["id"].(string)
			short := strings.TrimPrefix(id, card.ID+"/")
			if !allowed[short] {
				t.Errorf("%s: card advertises %q, which its executor does not serve", card.ID, short)
			}
		}
	}
}

func idSet(ids []string) map[string]bool {
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out
}
