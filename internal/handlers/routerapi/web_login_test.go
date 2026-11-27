package routerapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWebLoginInfoListsDeepSeekWeb(t *testing.T) {
	h := &RouterAPIHandler{}
	rec := httptest.NewRecorder()
	h.HandleProviderWebLoginInfo(rec, httptest.NewRequest(http.MethodGet, "/v1/providers/web-login", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var body struct {
		Data []struct {
			Provider     string `json:"provider"`
			LoginURL     string `json:"loginUrl"`
			Instructions string `json:"instructions"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("bad JSON: %v\n%s", err, rec.Body.String())
	}
	if len(body.Data) == 0 {
		t.Fatal("no web-login providers reported")
	}
	found := false
	for _, item := range body.Data {
		if item.Provider == "deepseek-web" {
			found = true
			if !strings.Contains(item.LoginURL, "chat.deepseek.com") {
				t.Errorf("loginUrl = %q", item.LoginURL)
			}
			if item.Instructions == "" {
				t.Error("missing instructions for the operator")
			}
		}
	}
	if !found {
		t.Fatalf("deepseek-web missing from web-login providers: %+v", body.Data)
	}
}

func TestWebLoginRejectsUnsupportedProvider(t *testing.T) {
	h := &RouterAPIHandler{}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/providers/web-login",
		strings.NewReader(`{"provider":"definitely-not-supported"}`))
	h.HandleProviderWebLogin(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "deepseek-web") {
		t.Errorf("error should list the supported providers: %s", rec.Body.String())
	}
}

func TestWebLoginRejectsBadJSON(t *testing.T) {
	h := &RouterAPIHandler{}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/providers/web-login", strings.NewReader(`not json`))
	h.HandleProviderWebLogin(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestDeepSeekWebCatalogSeed(t *testing.T) {
	var seed *ProviderDefinition
	for i := range KnownCatalogSeeds {
		if KnownCatalogSeeds[i].ID == "deepseek-web" {
			seed = &KnownCatalogSeeds[i]
			break
		}
	}
	if seed == nil {
		t.Fatal("deepseek-web missing from KnownCatalogSeeds")
	}
	if seed.Category != "web_cookie" {
		t.Errorf("category = %q, want web_cookie", seed.Category)
	}
	if len(seed.Models) != 14 {
		t.Errorf("model count = %d, want 14", len(seed.Models))
	}
	for _, m := range seed.Models {
		id, _ := m["id"].(string)
		if !strings.HasPrefix(id, "deepseek-web/") {
			t.Errorf("model %q is not namespaced to the provider", id)
		}
	}
}
