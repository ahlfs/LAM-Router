package executor

// Live end-to-end check for the DeepSeek web transport. Opt-in, because it makes
// real upstream calls with a real account/guest session:
//
//	DISPLAY=:1 LAMROUTER_DSWEB_LIVE=1 go test ./internal/proxy/executor/ -run LiveDeepSeek -v -timeout 180s
//
// The token is harvested, used, and discarded inside this process; nothing is
// written to disk or logged beyond its length.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"lamrouter/internal/webcookie"
)

func TestLiveDeepSeekWebCompletion(t *testing.T) {
	if os.Getenv("LAMROUTER_DSWEB_LIVE") != "1" {
		t.Skip("set LAMROUTER_DSWEB_LIVE=1 to call chat.deepseek.com for real")
	}
	if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		t.Skip("no graphical session; cannot harvest a browser session")
	}

	t.Setenv("LAMROUTER_WEBCOOKIE_PROFILE_DIR", t.TempDir())
	t.Setenv("DEEPSEEK_WEB_BASE_URL", "")

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	token, err := webcookie.HarvestDeepSeekToken(ctx, 30*time.Second)
	if err != nil {
		t.Fatalf("harvest: %v", err)
	}
	t.Logf("harvested a session token of %d chars", len(token))

	client := &http.Client{Timeout: 90 * time.Second}
	if err := ProbeDeepSeekWeb(ctx, client, token); err != nil {
		t.Fatalf("probe rejected the harvested token: %v", err)
	}
	t.Log("users/current exchanged the token for an access token")

	body, _ := json.Marshal(map[string]any{
		"model":  "deepseek-v4-flash",
		"stream": false,
		"messages": []map[string]any{
			{"role": "user", "content": "Reply with exactly: DSWEB_OK"},
		},
	})

	rec := httptest.NewRecorder()
	req := &Request{
		Ctx:       ctx,
		Client:    client,
		APIKey:    token,
		Body:      body,
		IsStream:  false,
		ModelName: "deepseek-v4-flash",
	}
	if err := ForwardDeepSeekWeb(rec, req); err != nil {
		t.Fatalf("completion failed: %v", err)
	}

	t.Logf("upstream answered HTTP %d with %d bytes", rec.Code, rec.Body.Len())
	if rec.Code != http.StatusOK {
		t.Fatalf("non-200 completion: %s", rec.Body.String())
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("response not JSON: %v\n%s", err, rec.Body.String())
	}
	if len(parsed.Choices) == 0 {
		t.Fatalf("no choices in response: %s", rec.Body.String())
	}
	content := strings.TrimSpace(parsed.Choices[0].Message.Content)
	t.Logf("content: %q", content)
	if content == "" {
		t.Fatalf("empty completion content")
	}
	if !strings.Contains(content, "DSWEB_OK") {
		t.Logf("warning: content did not contain the requested marker")
	}
}
