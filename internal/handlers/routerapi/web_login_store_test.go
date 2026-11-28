package routerapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

// A harvested web session must land in both tables. `providerConnections` alone
// makes the router work while the dashboard shows an empty connection list, so
// the failure only appears in the UI — exactly the shape this test locks down.
func TestWebLoginStoresConnectionInBothTables(t *testing.T) {
	h, _, cleanup := setupTestRouterAPI(t)
	defer cleanup()

	const secret = "SID=fake-session-value"
	if err := h.storeWebLoginConnection("gemini-web", "Gemini Web", secret); err != nil {
		t.Fatalf("storeWebLoginConnection: %v", err)
	}

	var runtimeRows int
	if err := h.db.QueryRow(
		`SELECT COUNT(*) FROM providerConnections WHERE provider = 'gemini-web' AND authType = 'cookie' AND isActive = 1`,
	).Scan(&runtimeRows); err != nil {
		t.Fatalf("count runtime rows: %v", err)
	}
	if runtimeRows != 1 {
		t.Fatalf("providerConnections rows = %d, want 1", runtimeRows)
	}

	var providerID, category, baseURL string
	if err := h.db.QueryRow(
		`SELECT provider_id, category, COALESCE(base_url, '') FROM providers WHERE id = 'conn-gemini-web-weblogin'`,
	).Scan(&providerID, &category, &baseURL); err != nil {
		t.Fatalf("dashboard row missing: %v", err)
	}
	if providerID != "gemini-web" || category != "web_cookie" || baseURL == "" {
		t.Fatalf("dashboard row = provider_id %q category %q base_url %q", providerID, category, baseURL)
	}

	// The detail page reads GET /v1/providers/{id}; that is where the operator
	// looks, so the assertion belongs on the rendered response. chi fills the
	// URL param from the route context, which a bare httptest request lacks.
	req := httptest.NewRequest("GET", "/v1/providers/gemini-web", nil)
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("providerId", "gemini-web")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx))

	rec := httptest.NewRecorder()
	h.HandleProviderGet(rec, req)
	if rec.Code != 200 {
		t.Fatalf("HandleProviderGet status = %d, body %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		ID     string `json:"id"`
		Status struct {
			ConnectedCount int `json:"connectedCount"`
		} `json:"status"`
		Connections []struct {
			ID string `json:"id"`
		} `json:"connections"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if payload.ID != "gemini-web" {
		t.Fatalf("response id = %q, want gemini-web", payload.ID)
	}
	if len(payload.Connections) != 1 || payload.Connections[0].ID != "conn-gemini-web-weblogin" {
		t.Fatalf("connections = %+v, want the stored session", payload.Connections)
	}
	if payload.Status.ConnectedCount != 1 {
		t.Fatalf("status.connectedCount = %d, want 1", payload.Status.ConnectedCount)
	}
}
