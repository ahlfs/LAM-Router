package oauth

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Anthropic rotates the refresh token on use. The old one stops working, so a
// refresh that drops the new value leaves the connection unrecoverable.
func TestRefreshClaudeReturnsRotatedRefreshToken(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"sk-ant-oat01-new","refresh_token":"rt-new","expires_in":28800,"scope":"user:inference"}`))
	}))
	defer srv.Close()

	oldURL := claudeTokenURL
	claudeTokenURL = srv.URL
	defer func() { claudeTokenURL = oldURL }()

	res, err := refreshClaude(context.Background(), &Params{Client: srv.Client(), RefreshToken: "rt-old"})
	if err != nil {
		t.Fatalf("refreshClaude: %v", err)
	}
	if res.AccessToken != "sk-ant-oat01-new" {
		t.Errorf("expected the new access token, got %q", res.AccessToken)
	}
	if res.RefreshToken != "rt-new" {
		t.Errorf("expected the rotated refresh token to be kept, got %q", res.RefreshToken)
	}
	if res.ExpiresIn != 28800 {
		t.Errorf("expected expires_in 28800, got %d", res.ExpiresIn)
	}
	if gotBody["grant_type"] != "refresh_token" || gotBody["client_id"] != claudeClientID {
		t.Errorf("refresh body must stay JSON with grant_type and client_id, got %v", gotBody)
	}

	update := BuildConnectionUpdate(res)
	if update["refreshToken"] != "rt-new" || update["accessToken"] != "sk-ant-oat01-new" {
		t.Errorf("connection update must persist both tokens, got %v", update)
	}
	if update["expiresAt"] == "" || update["expiresAt"] == nil {
		t.Errorf("connection update must persist expiresAt, got %v", update)
	}
}

// A refresh response without a new refresh token must not erase the stored one.
func TestBuildConnectionUpdate_KeepsAbsentRefreshTokenOutOfPayload(t *testing.T) {
	update := BuildConnectionUpdate(&TokenResult{AccessToken: "sk-ant-oat01-new", ExpiresIn: 60})
	if _, ok := update["refreshToken"]; ok {
		t.Errorf("refreshToken must only be written when the provider returned one, got %v", update)
	}
}
