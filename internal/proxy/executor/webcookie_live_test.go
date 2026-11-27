package executor

// Live probes for the browser-cookie transports.
//
// These hit the real hosts and are skipped unless the operator opts in with an
// environment variable, because a run costs the account a request (or, for
// Perplexity, exercises an anonymous session that may be rate limited).
//
//	LAMROUTER_LIVE_PPLX=1 go test ./internal/proxy/executor -run LivePplx -v

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestLivePplxAnswer(t *testing.T) {
	if os.Getenv("LAMROUTER_LIVE_PPLX") == "" {
		t.Skip("set LAMROUTER_LIVE_PPLX=1 to call perplexity.ai for real")
	}
	token := strings.TrimSpace(os.Getenv("LAMROUTER_PPLX_TOKEN"))
	if token == "" {
		token = "anonymous"
	}

	reqBody, _ := json.Marshal(map[string]any{
		"model":    "pplx-auto",
		"messages": []map[string]any{{"role": "user", "content": "Reply with exactly: PPLX_OK"}},
	})
	rec := httptest.NewRecorder()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	err := ForwardPerplexityWeb(rec, &Request{
		Ctx:    ctx,
		Client: &http.Client{Timeout: 90 * time.Second},
		APIKey: token,
		Body:   reqBody,
	})
	if err != nil {
		t.Fatalf("forward failed: %v", err)
	}
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, truncate(body, 400))
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("response is not JSON: %v (%s)", err, truncate(body, 400))
	}
	answer := ""
	if len(out.Choices) > 0 {
		answer = out.Choices[0].Message.Content
	}
	t.Logf("live answer (%d chars): %s", len(answer), truncate(answer, 200))
	if strings.TrimSpace(answer) == "" {
		t.Fatal("upstream answered with no text")
	}
}

func TestLiveUCRejectsBogusCookie(t *testing.T) {
	if os.Getenv("LAMROUTER_LIVE_UC") == "" {
		t.Skip("set LAMROUTER_LIVE_UC=1 to call clerk.uncensored.com for real")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := ProbeUCWeb(ctx, &http.Client{Timeout: 30 * time.Second}, "__client=bogus")
	if err == nil {
		t.Fatal("a bogus __client cookie must not mint a session")
	}
	t.Logf("live rejection: %v", err)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
