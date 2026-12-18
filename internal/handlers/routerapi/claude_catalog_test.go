package routerapi

import (
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"
)

// The dashboard lists providers from the catalog. An OAuth-only Claude entry
// has to be there separately from the API-key "anthropic" card, or the login
// flow (which keys off the provider id "claude") has no entry point in the UI.
func TestClaudeCodeIsAnOAuthCatalogCard(t *testing.T) {
	var found *ProviderDefinition
	for i := range KnownCatalogSeeds {
		if KnownCatalogSeeds[i].ID == "claude" {
			found = &KnownCatalogSeeds[i]
			break
		}
	}
	if found == nil {
		t.Fatal("catalog is missing the claude (Claude Code) OAuth provider")
	}
	if found.Category != "oauth" || !found.RequiresOAuth {
		t.Errorf("claude must sit in the OAuth section, got category=%q requiresOAuth=%v", found.Category, found.RequiresOAuth)
	}
	if found.RequiresAPIKey {
		t.Error("claude OAuth card must not ask for an API key")
	}
	if found.DefaultBaseURL == nil || *found.DefaultBaseURL == "" {
		t.Error("claude card needs a default base URL for model discovery")
	}
	if len(found.Models) == 0 {
		t.Error("claude card must list at least one model")
	}

	// The API-key card stays untouched and separate.
	var anthropic *ProviderDefinition
	for i := range KnownCatalogSeeds {
		if KnownCatalogSeeds[i].ID == "anthropic" {
			anthropic = &KnownCatalogSeeds[i]
			break
		}
	}
	if anthropic == nil || anthropic.Category != "api_key" {
		t.Fatal("anthropic API-key card must remain")
	}
}

// GET /v1/models rejects Claude OAuth tokens (403 scope requirement), so a
// sync must publish the catalog list instead of reporting a failed scan.
func TestScanAndSyncProviderModels_ClaudeUsesCatalog(t *testing.T) {
	dbConn, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer dbConn.Close()
	if err := InitSchema(dbConn); err != nil {
		t.Fatalf("InitSchema: %v", err)
	}
	if _, err := dbConn.Exec(
		`INSERT INTO providerConnections (id, provider, authType, name, priority, isActive, data, createdAt, updatedAt)
		 VALUES ('claude-1', 'claude', 'oauth', 'Claude Test', 0, 1, '{"accessToken":"sk-ant-oat01-x","refreshToken":"rt"}', '2026-12-18T00:00:00Z', '2026-12-18T00:00:00Z')`,
	); err != nil {
		t.Fatalf("seed connection: %v", err)
	}
	// The OAuth login writes a mirror row into providers; getAllProviders reads
	// that table, so the sync test needs it too.
	if _, err := dbConn.Exec(
		`INSERT INTO providers (id, provider_id, name, category, protocol, access_token, refresh_token, enabled, created_at)
		 VALUES ('claude-1', 'claude', 'Claude Test', 'oauth', 'openai', 'sk-ant-oat01-x', 'rt', 1, 1)`,
	); err != nil {
		t.Fatalf("seed providers row: %v", err)
	}

	h := &RouterAPIHandler{db: dbConn}
	models, err := h.ScanAndSyncProviderModels("claude")
	if err != nil {
		t.Fatalf("sync must not fail for claude: %v", err)
	}
	if len(models) == 0 {
		t.Fatal("expected the catalog models to be returned")
	}

	var stored int
	if err := dbConn.QueryRow(`SELECT COUNT(*) FROM provider_models WHERE provider_id = 'claude'`).Scan(&stored); err != nil {
		t.Fatalf("count provider_models: %v", err)
	}
	if stored != len(models) {
		t.Errorf("expected %d stored models, got %d", len(models), stored)
	}

	// A re-sync must prune a stale row that is not in the catalog.
	if _, err := dbConn.Exec(`INSERT INTO provider_models (provider_id, model_id, is_custom, created_at) VALUES ('claude', 'claude/old-model', 0, 0)`); err != nil {
		t.Fatalf("seed stale model: %v", err)
	}
	if _, err := h.ScanAndSyncProviderModels("claude"); err != nil {
		t.Fatalf("second sync: %v", err)
	}
	var stale int
	if err := dbConn.QueryRow(`SELECT COUNT(*) FROM provider_models WHERE provider_id = 'claude' AND model_id = 'claude/old-model'`).Scan(&stale); err != nil {
		t.Fatalf("count stale: %v", err)
	}
	if stale != 0 {
		t.Error("stale non-catalog model must be pruned on sync")
	}
}
