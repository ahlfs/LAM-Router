package proxy_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"lamrouter/internal/providers"
	"lamrouter/internal/proxy"
)

// Claude OAuth requests carry "?beta=true" on the base URL. Normalising the
// path must keep that query instead of appending a path after it.
func TestForwardOpenAIPreservesQueryStringOnBaseURL(t *testing.T) {
	var gotURI, gotAuth, gotBeta string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotURI = r.URL.RequestURI()
		gotAuth = r.Header.Get("Authorization")
		gotBeta = r.Header.Get("Anthropic-Beta")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	cfg := &providers.ProviderConfig{
		BaseURL:    srv.URL + "/v1/messages?beta=true",
		AuthHeader: "Authorization",
		AuthScheme: "bearer",
		StaticHeaders: map[string]string{
			"Anthropic-Beta": "claude-code-20250219," + providers.ClaudeOAuthBetaFlag,
		},
	}

	resp, err := proxy.ForwardOpenAI(context.Background(), srv.Client(), cfg, "sk-ant-oat01-token", []byte(`{}`), false)
	if err != nil {
		t.Fatalf("ForwardOpenAI: %v", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)

	if gotURI != "/v1/messages?beta=true" {
		t.Errorf("expected /v1/messages?beta=true, got %q", gotURI)
	}
	if gotAuth != "Bearer sk-ant-oat01-token" {
		t.Errorf("expected Bearer auth, got %q", gotAuth)
	}
	if gotBeta == "" {
		t.Error("expected the Anthropic-Beta header to reach the upstream")
	}
}

// The plain path rules still apply: a bare host still becomes
// /v1/chat/completions.
func TestForwardOpenAIAppendsPathWhenBaseURLIsHostOnly(t *testing.T) {
	var gotURI string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotURI = r.URL.RequestURI()
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	cfg := &providers.ProviderConfig{BaseURL: srv.URL, AuthHeader: "Authorization", AuthScheme: "bearer"}
	resp, err := proxy.ForwardOpenAI(context.Background(), srv.Client(), cfg, "key", []byte(`{}`), false)
	if err != nil {
		t.Fatalf("ForwardOpenAI: %v", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)

	if gotURI != "/v1/chat/completions" {
		t.Errorf("expected /v1/chat/completions, got %q", gotURI)
	}
}
