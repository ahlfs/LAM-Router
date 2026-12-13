package chat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"lamrouter/internal/db"
	"lamrouter/internal/middleware"
	"lamrouter/internal/models"
)

// scopedRequest builds a model-surface request carrying an authenticated key, the
// way the auth middleware delivers it.
func scopedRequest(path string, key *models.APIKey) *http.Request {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if key == nil {
		return req
	}
	return req.WithContext(context.WithValue(req.Context(), middleware.ApiKeyContextKey, key))
}

// A restricted key must see only the models it may call, so the list cannot be
// used to discover providers the operator never granted.
func TestHandleModelsRestrictedKeyFiltersList(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	defer cleanup()

	repo := db.NewRepo(database)
	for _, alias := range []struct{ name, target string }{
		{"deepseek-x", `"river/deepseek-x"`},
		{"antigravity/gemini-x", `"antigravity/gemini-x"`},
	} {
		if _, err := database.Exec(`INSERT INTO kv (scope, key, value) VALUES ('modelAliases', ?, ?)`, alias.name, alias.target); err != nil {
			t.Fatalf("insert alias %s: %v", alias.name, err)
		}
	}

	h := NewChatHandler(repo)
	key := &models.APIKey{AllowedModels: []string{"river/deepseek-x"}}
	rec := httptest.NewRecorder()
	h.HandleModels(rec, scopedRequest("/v1/models", key))

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	var resp struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Data) != 1 || resp.Data[0].ID != "deepseek-x" {
		t.Fatalf("expected only the allowed alias, got %+v", resp.Data)
	}
}

// The kind listing advertises provider capability, so a restricted key must not
// learn which other providers exist.
func TestHandleModelsByKindRestrictedKeyFiltersProviders(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	defer cleanup()

	h := NewChatHandler(db.NewRepo(database))
	key := &models.APIKey{AllowedModels: []string{"kiro/claude-sonnet-4.6"}}

	req := scopedRequest("/v1/models/image-to-text", key)
	req.SetPathValue("kind", "image-to-text")
	rec := httptest.NewRecorder()
	h.HandleModelsByKind(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	var resp struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Data) != 1 || resp.Data[0].ID != "kiro" {
		t.Fatalf("expected only kiro, got %+v", resp.Data)
	}
}

// Describing a model follows the same rule as calling it: outside the scope is a
// refusal, inside is a normal description.
func TestHandleModelsInfoEnforcesScope(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	defer cleanup()

	h := NewChatHandler(db.NewRepo(database))

	denied := scopedRequest("/v1/models/info?id=kiro/claude-sonnet-4.6", &models.APIKey{AllowedModels: []string{"river/deepseek-x"}})
	rec := httptest.NewRecorder()
	h.HandleModelsInfo(rec, denied)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for an out-of-scope model, got %d (%s)", rec.Code, rec.Body.String())
	}

	allowed := scopedRequest("/v1/models/info?id=kiro/claude-sonnet-4.6", &models.APIKey{AllowedModels: []string{"kiro/claude-sonnet-4.6"}})
	rec = httptest.NewRecorder()
	h.HandleModelsInfo(rec, allowed)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for an in-scope model, got %d (%s)", rec.Code, rec.Body.String())
	}
}
