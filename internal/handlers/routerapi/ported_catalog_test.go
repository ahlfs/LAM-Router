package routerapi

import (
	"database/sql"
	"strings"
	"testing"

	"lamrouter/internal/providers"

	_ "modernc.org/sqlite"
)

func newCatalogTestHandler(t *testing.T) *RouterAPIHandler {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	if err := InitSchema(db); err != nil {
		t.Fatalf("InitSchema: %v", err)
	}
	return &RouterAPIHandler{db: db}
}

// A ported provider without a catalog card is invisible in the dashboard and
// unreachable for anyone who does not already know its id, so both halves of
// the port have to land together.
func TestPortedSeedsAppearInCatalog(t *testing.T) {
	h := newCatalogTestHandler(t)

	got := make(map[string]ProviderDefinition, len(KnownCatalogSeeds))
	for _, p := range h.buildCatalog() {
		if _, dup := got[p.ID]; dup {
			t.Fatalf("duplicate catalog card for %q", p.ID)
		}
		got[p.ID] = p
	}

	if len(portedCatalogSeeds) == 0 {
		t.Fatal("ported seed table is empty")
	}
	for _, want := range portedCatalogSeeds {
		card, ok := got[want.ID]
		if !ok {
			t.Errorf("%s: no catalog card (dashboard would not list it)", want.ID)
			continue
		}
		if card.Name == "" {
			t.Errorf("%s: card has no name", want.ID)
		}
		if card.Status["state"] != "no_connections" {
			t.Errorf("%s: fresh provider reported as %v", want.ID, card.Status["state"])
		}
		if _, ok := providers.KnownProviders[want.ID]; !ok {
			t.Errorf("%s: catalog card has no runtime config, so requests would fail", want.ID)
		}
		for _, m := range want.Models {
			id, _ := m["id"].(string)
			if !strings.HasPrefix(id, want.ID+"/") {
				t.Errorf("%s: model %q is not namespaced to its provider", want.ID, id)
			}
		}
	}
}

// The seed table is appended, not replaced: every built-in card must survive.
func TestPortedSeedsKeepBuiltinCards(t *testing.T) {
	for _, id := range []string{"antigravity", "deepseek", "xai"} {
		found := false
		for _, s := range KnownCatalogSeeds {
			if s.ID == id {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("built-in card %q disappeared from KnownCatalogSeeds", id)
		}
	}
}
