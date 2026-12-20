package routerapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestQuotaFamilyForProvider(t *testing.T) {
	cases := map[string]string{
		"antigravity":           "antigravity",
		"antigravity-1795":      "antigravity",
		"claude":                "claude",
		"claude-1797680412750":  "claude",
		"codex":                 "codex",
		"github":                "github",
		"deepseek":              "deepseek",
		"groq":                  "groq",
		"glm":                   "glm",
		"glm-cn":                "glm-cn",
		"kimi":                  "kimi",
		"kimi-coding":           "kimi-coding",
		"opencode-go":           "opencode-go",
		"opencode":              "opencode",
		"minimax":               "minimax",
		"minimax-cn":            "minimax-cn",
		"kiro":                  "kiro",
		"ollama":                "ollama",
		"vercel-ai-gateway":     "vercel-ai-gateway",
		"commandcode":           "commandcode",
		"codebuddy-cn":          "codebuddy-cn",
		"codebuddy-intl":        "codebuddy-intl",
		"kryzen":                "",
		"river-1797484227877":   "",
	}
	for in, want := range cases {
		if got := quotaFamilyForProvider(in); got != want {
			t.Errorf("quotaFamilyForProvider(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestProbeClaudeQuota(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("anthropic-beta"); got != "oauth-2025-04-20" {
			t.Errorf("missing oauth beta header: %q", got)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-ant-oat01-test" {
			t.Errorf("missing bearer auth: %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"five_hour": {"utilization": 40, "resets_at": "2030-01-01T05:00:00Z"},
			"seven_day": {"utilization": 10, "resets_at": "2030-01-07T00:00:00Z"},
			"seven_day_sonnet": {"utilization": 20, "resets_at": "2030-01-07T00:00:00Z"},
			"limits": [{"kind":"weekly_scoped","percent":30,"resets_at":"2030-01-07T00:00:00Z","scope":{"model":{"display_name":"Fable"}}}]
		}`))
	}))
	defer srv.Close()
	old := claudeOAuthUsageURL
	claudeOAuthUsageURL = srv.URL
	defer func() { claudeOAuthUsageURL = old }()

	h := &RouterAPIHandler{}
	quotas, err := h.probeClaudeQuota(context.Background(), "sk-ant-oat01-test", "")
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	byName := map[string]LiveModelQuotaItem{}
	for _, q := range quotas {
		byName[q.Name] = q
	}
	session, ok := byName["Session (5h)"]
	if !ok {
		t.Fatalf("missing session row: %+v", quotas)
	}
	if session.PercentageValue != 60 || session.Used != 40 || session.Limit != 100 || session.Status != "ok" {
		t.Errorf("session row = %+v", session)
	}
	if _, ok := byName["Weekly (7d)"]; !ok {
		t.Errorf("missing weekly row")
	}
	if _, ok := byName["Weekly sonnet (7d)"]; !ok {
		t.Errorf("missing model-scoped weekly row")
	}
	if _, ok := byName["Weekly fable (7d)"]; !ok {
		t.Errorf("missing limits[] weekly_scoped row")
	}

	// API-key tokens have no OAuth usage endpoint: no rows, no error.
	quotas, err = h.probeClaudeQuota(context.Background(), "sk-ant-api03-key", "")
	if err != nil || len(quotas) != 0 {
		t.Errorf("api key should yield no claude quota rows (got %d, err %v)", len(quotas), err)
	}
}

func TestProbeDeepSeekQuota(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"is_available":true,"balance_infos":[{"currency":"USD","total_balance":"12.34"}]}`))
	}))
	defer srv.Close()
	old := deepseekBalanceURL
	deepseekBalanceURL = srv.URL
	defer func() { deepseekBalanceURL = old }()

	h := &RouterAPIHandler{}
	quotas, err := h.probeDeepSeekQuota(context.Background(), "sk-deepseek")
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if len(quotas) != 1 || quotas[0].PercentageValue != 100 {
		t.Fatalf("unexpected deepseek quota rows: %+v", quotas)
	}
}

func TestProbeGroqQuota(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("x-ratelimit-limit-requests", "100")
		w.Header().Set("x-ratelimit-remaining-requests", "75")
		w.Header().Set("x-ratelimit-reset-requests", "1m30s")
		w.Header().Set("x-ratelimit-limit-tokens", "1000")
		w.Header().Set("x-ratelimit-remaining-tokens", "200")
		w.Header().Set("x-ratelimit-reset-tokens", "500ms")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer srv.Close()
	old := groqModelsURL
	groqModelsURL = srv.URL
	defer func() { groqModelsURL = old }()

	h := &RouterAPIHandler{}
	quotas, err := h.probeGroqQuota(context.Background(), "gsk-test")
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if len(quotas) != 2 {
		t.Fatalf("expected requests+tokens rows, got %+v", quotas)
	}
	if quotas[0].Name != "Requests" || quotas[0].Used != 25 || quotas[0].Limit != 100 || quotas[0].PercentageValue != 75 {
		t.Errorf("requests row = %+v", quotas[0])
	}
	if quotas[1].Name != "Tokens" || quotas[1].PercentageValue != 20 {
		t.Errorf("tokens row = %+v", quotas[1])
	}
}

func TestProbeGLMQuota(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"data":{"level":"pro","limits":[
			{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":25,"nextResetTime":1893456000000},
			{"type":"TOKENS_LIMIT","unit":6,"number":7,"percentage":80,"nextResetTime":1893456000000}
		]}}`))
	}))
	defer srv.Close()
	old := glmQuotaURL
	glmQuotaURL = srv.URL
	defer func() { glmQuotaURL = old }()

	h := &RouterAPIHandler{}
	quotas, err := h.probeGLMQuota(context.Background(), "glm", "glm-key")
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if len(quotas) != 2 {
		t.Fatalf("expected two glm rows, got %+v", quotas)
	}
	if quotas[0].Name != "Session (5h)" || quotas[0].PercentageValue != 75 {
		t.Errorf("session row = %+v", quotas[0])
	}
	if quotas[1].Name != "Weekly (7d)" || quotas[1].PercentageValue != 20 {
		t.Errorf("weekly row = %+v", quotas[1])
	}
}

func TestProbeOpenCodeQuota(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"usage":{
			"rolling":{"percent":10,"resetsAt":"2030-01-01T00:00:00Z"},
			"weekly":{"percent":50,"resetsAt":"2030-01-07T00:00:00Z"}
		}}`))
	}))
	defer srv.Close()
	old := openCodeGoUsageURL
	openCodeGoUsageURL = srv.URL
	defer func() { openCodeGoUsageURL = old }()

	h := &RouterAPIHandler{}
	quotas, err := h.fetchProviderLiveQuotas(context.Background(), "opencode-go", &ProviderConfig{}, "sk-key")
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if len(quotas) != 2 {
		t.Fatalf("expected rolling+weekly rows, got %+v", quotas)
	}
	if quotas[0].Name != "Rolling" || quotas[0].PercentageValue != 90 {
		t.Errorf("rolling row = %+v", quotas[0])
	}
	if quotas[1].Name != "Weekly" || quotas[1].PercentageValue != 50 {
		t.Errorf("weekly row = %+v", quotas[1])
	}
}
