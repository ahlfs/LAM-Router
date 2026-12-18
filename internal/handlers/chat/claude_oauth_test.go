package chat

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"lamrouter/internal/db"
	"lamrouter/internal/providers"
)

// A Claude connection holding an OAuth access token has to speak Bearer + the
// oauth beta flag; only an API key may go in x-api-key.
func TestGetProviderConfig_ClaudeOAuthUsesBearer(t *testing.T) {
	h := &ChatHandler{}

	cfg, err := h.getProviderConfig("claude", &ConnectionData{AccessToken: "sk-ant-oat01-test-token"})
	if err != nil {
		t.Fatalf("getProviderConfig: %v", err)
	}

	if cfg.AuthHeader != "Authorization" || cfg.AuthScheme != "bearer" {
		t.Errorf("OAuth token must use Bearer auth, got header=%q scheme=%q", cfg.AuthHeader, cfg.AuthScheme)
	}
	if !strings.HasSuffix(cfg.BaseURL, "/v1/messages?beta=true") {
		t.Errorf("OAuth request needs the beta suffix, got %q", cfg.BaseURL)
	}
	beta := cfg.StaticHeaders["Anthropic-Beta"]
	if !strings.Contains(beta, providers.ClaudeOAuthBetaFlag) {
		t.Errorf("anthropic-beta must carry %s, got %q", providers.ClaudeOAuthBetaFlag, beta)
	}
	if !strings.Contains(beta, "claude-code-20250219") {
		t.Errorf("existing beta flags must survive the merge, got %q", beta)
	}
	if ua := cfg.StaticHeaders["User-Agent"]; !strings.HasPrefix(ua, "claude-cli/") {
		t.Errorf("OAuth request needs the claude-cli identity, got User-Agent %q", ua)
	}

	// The global registry must stay untouched: the next API-key request reads it.
	registry := providers.KnownProviders["claude"]
	if strings.Contains(registry.StaticHeaders["Anthropic-Beta"], providers.ClaudeOAuthBetaFlag) {
		t.Error("applyClaudeOAuthConfig mutated the shared provider config")
	}
	if registry.StaticHeaders["User-Agent"] != "" {
		t.Errorf("shared provider config gained a User-Agent: %q", registry.StaticHeaders["User-Agent"])
	}
}

func TestGetProviderConfig_ClaudeAPIKeyStaysOnXAPIKey(t *testing.T) {
	h := &ChatHandler{}

	cfg, err := h.getProviderConfig("claude", &ConnectionData{APIKey: "sk-ant-api03-test-key"})
	if err != nil {
		t.Fatalf("getProviderConfig: %v", err)
	}

	if cfg.AuthHeader != "x-api-key" || cfg.AuthScheme != "raw" {
		t.Errorf("API key must stay on x-api-key, got header=%q scheme=%q", cfg.AuthHeader, cfg.AuthScheme)
	}
	if strings.Contains(cfg.BaseURL, "beta=true") {
		t.Errorf("API key request must not gain the beta suffix, got %q", cfg.BaseURL)
	}
	if strings.Contains(cfg.StaticHeaders["Anthropic-Beta"], providers.ClaudeOAuthBetaFlag) {
		t.Errorf("API key request must not carry the oauth beta flag, got %q", cfg.StaticHeaders["Anthropic-Beta"])
	}
}

func TestGetProviderConfig_NonClaudeIgnoresOAuthPrefix(t *testing.T) {
	h := &ChatHandler{}

	cfg, err := h.getProviderConfig("openai", &ConnectionData{AccessToken: "sk-ant-oat01-test-token"})
	if err != nil {
		t.Fatalf("getProviderConfig: %v", err)
	}
	if cfg.AuthHeader == "Authorization" && cfg.AuthScheme == "bearer" && strings.Contains(cfg.StaticHeaders["Anthropic-Beta"], providers.ClaudeOAuthBetaFlag) {
		t.Error("the Claude OAuth switch must not touch other providers")
	}
}

// An OpenAI client (the playground) calling a Claude model: the request must be
// rewritten to /v1/messages shape (no stream_options) and the reply translated
// back to chat.completion.
func TestHandleChatCompletions_ClaudeProviderTranslatesBothWays(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	defer cleanup()

	var upstreamBody map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := make([]byte, 0, 4096)
		buf := make([]byte, 4096)
		for {
			n, err := r.Body.Read(buf)
			body = append(body, buf[:n]...)
			if err != nil {
				break
			}
		}
		_ = json.Unmarshal(body, &upstreamBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":2}}`))
	}))
	defer upstream.Close()

	connData, _ := json.Marshal(map[string]any{
		"accessToken": "sk-ant-oat01-live-token",
		"baseUrl":     upstream.URL + "/v1/messages",
	})
	if _, err := database.Exec(
		`INSERT INTO providerConnections (id, provider, authType, name, priority, isActive, data, createdAt, updatedAt) VALUES
		 ('conn-claude-oauth', 'claude', 'oauth', 'Claude OAuth', 0, 1, ?, '2026-12-18T00:00:00Z', '2026-12-18T00:00:00Z')`,
		string(connData),
	); err != nil {
		t.Fatalf("insert claude connection: %v", err)
	}

	handler := NewChatHandler(db.NewRepo(database))
	reqBody := `{"model":"claude/claude-sonnet-5-5","stream":false,"stream_options":{"include_usage":true},"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hello"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(reqBody))
	rec := httptest.NewRecorder()
	handler.HandleChatCompletions(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if _, leaked := upstreamBody["stream_options"]; leaked {
		t.Errorf("stream_options must not reach Anthropic: %v", upstreamBody)
	}
	// The system prompt is lifted into system and the Claude Code identity block
	// is prepended for OAuth tokens.
	systemText := ""
	if blocks, ok := upstreamBody["system"].([]any); ok {
		for _, b := range blocks {
			if m, ok := b.(map[string]any); ok {
				if t, ok := m["text"].(string); ok {
					systemText += t + "\n"
				}
			}
		}
	} else if s, ok := upstreamBody["system"].(string); ok {
		systemText = s
	}
	if !strings.Contains(systemText, "be brief") {
		t.Errorf("system prompt must be lifted into system field: %v", upstreamBody["system"])
	}
	if !strings.Contains(systemText, "You are a Claude agent") {
		t.Errorf("Claude Code identity block missing: %v", upstreamBody["system"])
	}
	if _, ok := upstreamBody["messages"].([]any); !ok {
		t.Errorf("expected Claude messages array, got %v", upstreamBody["messages"])
	}

	var got struct {
		Object  string `json:"object"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v (%s)", err, rec.Body.String())
	}
	if got.Object != "chat.completion" || len(got.Choices) != 1 || got.Choices[0].Message.Content != "hi" {
		t.Errorf("expected an OpenAI chat.completion with content hi, got %s", rec.Body.String())
	}
}

// End to end on the /v1/messages path: a Claude connection saved in OAuth shape
// must reach the upstream as Bearer + oauth beta + ?beta=true.
func TestHandleMessages_ClaudeOAuthRequestShape(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	defer cleanup()

	var gotURI, gotAuth, gotBeta, gotUA, gotVersion string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotURI = r.URL.RequestURI()
		gotAuth = r.Header.Get("Authorization")
		gotBeta = r.Header.Get("Anthropic-Beta")
		gotUA = r.Header.Get("User-Agent")
		gotVersion = r.Header.Get("Anthropic-Version")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":2}}`))
	}))
	defer upstream.Close()

	connData, _ := json.Marshal(map[string]any{
		"accessToken": "sk-ant-oat01-live-token",
		"baseUrl":     upstream.URL + "/v1/messages",
	})
	if _, err := database.Exec(
		`INSERT INTO providerConnections (id, provider, authType, name, priority, isActive, data, createdAt, updatedAt) VALUES
		 ('conn-claude-oauth', 'claude', 'oauth', 'Claude OAuth', 0, 1, ?, '2026-12-18T00:00:00Z', '2026-12-18T00:00:00Z')`,
		string(connData),
	); err != nil {
		t.Fatalf("insert claude oauth connection: %v", err)
	}

	handler := NewChatHandler(db.NewRepo(database))
	body := `{"model":"claude/claude-sonnet-5-5","max_tokens":16,"stream":false,"messages":[{"role":"user","content":"hello"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	rec := httptest.NewRecorder()
	handler.HandleMessages(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if gotURI != "/v1/messages?beta=true" {
		t.Errorf("expected /v1/messages?beta=true, got %q", gotURI)
	}
	if gotAuth != "Bearer sk-ant-oat01-live-token" {
		t.Errorf("expected Bearer auth, got %q", gotAuth)
	}
	if !strings.Contains(gotBeta, providers.ClaudeOAuthBetaFlag) {
		t.Errorf("expected the oauth beta flag, got %q", gotBeta)
	}
	if !strings.HasPrefix(gotUA, "claude-cli/") {
		t.Errorf("expected the claude-cli identity, got %q", gotUA)
	}
	if gotVersion != "2023-06-01" {
		t.Errorf("expected anthropic-version 2023-06-01, got %q", gotVersion)
	}
}
