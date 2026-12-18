package executor

// Tests for the browser-cookie transports. Both suites point the executor at a
// local server that reproduces the upstream wire shape, so the parsing and the
// request bodies are exercised without an account or a live session.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ---------- perplexity-web ----------

func pplxSSEBody() string {
	events := []string{
		`{"backend_uuid":"b-1","blocks":[{"intended_usage":"markdown_block","markdown_block":{"progress":"PARTIAL","chunks":["Hello "]}}]}`,
		`{"blocks":[{"intended_usage":"markdown_block","markdown_block":{"progress":"PARTIAL","chunks":["world"]}}]}`,
		`{"blocks":[{"intended_usage":"markdown_block","markdown_block":{"progress":"DONE","chunks":["Hello world"]}}]}`,
		`{"final":true}`,
	}
	var b strings.Builder
	for _, e := range events {
		b.WriteString("event: message\n")
		b.WriteString("data: " + e + "\n\n")
	}
	b.WriteString("event: end_of_stream\n\n")
	return b.String()
}

func TestForwardPerplexityWebNonStream(t *testing.T) {
	var gotCookie, gotVersion string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != pplxAskPath {
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		gotCookie = r.Header.Get("Cookie")
		gotVersion = r.Header.Get("X-App-ApiVersion")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, pplxSSEBody())
	}))
	defer srv.Close()
	t.Setenv("LAMROUTER_PPLX_BASE_URL", srv.URL)

	reqBody, _ := json.Marshal(map[string]any{
		"model":    "pplx-auto",
		"messages": []map[string]any{{"role": "user", "content": "what is new in Go"}},
	})

	rec := httptest.NewRecorder()
	err := ForwardPerplexityWeb(rec, &Request{
		Ctx:    context.Background(),
		Client: srv.Client(),
		APIKey: "session-token-abcdefghijklmnop",
		Body:   reqBody,
	})
	if err != nil {
		t.Fatalf("forward returned error: %v", err)
	}

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage map[string]any `json:"usage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("response is not JSON: %v (%s)", err, rec.Body.String())
	}
	if len(out.Choices) == 0 {
		t.Fatalf("no choices in %s", rec.Body.String())
	}
	if got := out.Choices[0].Message.Content; got != "Hello world" {
		t.Fatalf("answer = %q, want %q (the DONE block must not duplicate the streamed prefix)", got, "Hello world")
	}

	if !strings.Contains(gotCookie, "__Secure-next-auth.session-token=session-token-abcdefghijklmnop") {
		t.Fatalf("cookie header = %q", gotCookie)
	}
	if gotVersion != pplxAPIVersion {
		t.Fatalf("X-App-ApiVersion = %q", gotVersion)
	}

	params, _ := gotBody["params"].(map[string]any)
	if params == nil {
		t.Fatalf("request body has no params: %v", gotBody)
	}
	if params["mode"] != "concise" || params["model_preference"] != "pplx_pro" {
		t.Fatalf("pplx-auto must map to concise/pplx_pro, got %v/%v", params["mode"], params["model_preference"])
	}
	if params["is_incognito"] != true {
		t.Fatalf("is_incognito = %v", params["is_incognito"])
	}
	if _, ok := params["frontend_uuid"].(string); !ok {
		t.Fatalf("frontend_uuid missing: %v", params["frontend_uuid"])
	}
}

func TestForwardPerplexityWebStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, pplxSSEBody())
	}))
	defer srv.Close()
	t.Setenv("LAMROUTER_PPLX_BASE_URL", srv.URL)

	reqBody, _ := json.Marshal(map[string]any{
		"model":    "pplx-sonnet",
		"stream":   true,
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	rec := httptest.NewRecorder()
	if err := ForwardPerplexityWeb(rec, &Request{
		Ctx: context.Background(), Client: srv.Client(), APIKey: "tok", Body: reqBody, IsStream: true,
	}); err != nil {
		t.Fatalf("forward returned error: %v", err)
	}

	body := rec.Body.String()
	if !strings.Contains(body, `"content":"Hello "`) && !strings.Contains(body, `"content":"Hello world"`) {
		t.Fatalf("stream did not carry the first delta: %s", body)
	}
	if !strings.Contains(body, "world") {
		t.Fatalf("stream did not carry the continuation: %s", body)
	}
	if !strings.HasSuffix(strings.TrimSpace(body), "data: [DONE]") {
		t.Fatalf("stream must end with [DONE], got tail %q", body[len(body)-40:])
	}
}

func TestForwardPerplexityWebRejectsMissingToken(t *testing.T) {
	reqBody, _ := json.Marshal(map[string]any{
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	rec := httptest.NewRecorder()
	err := ForwardPerplexityWeb(rec, &Request{Ctx: context.Background(), Body: reqBody})
	if err == nil {
		t.Fatal("expected an error when the credential is missing")
	}
	if !strings.Contains(err.Error(), "missing") {
		t.Fatalf("error = %v", err)
	}
}

func TestForwardPerplexityWebMapsAuthFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer srv.Close()
	t.Setenv("LAMROUTER_PPLX_BASE_URL", srv.URL)

	reqBody, _ := json.Marshal(map[string]any{
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	rec := httptest.NewRecorder()
	err := ForwardPerplexityWeb(rec, &Request{Ctx: context.Background(), Client: srv.Client(), APIKey: "tok", Body: reqBody})
	if err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("401 must be reported as an expired session, got %v", err)
	}
}

func TestPplxParseMessagesSplitsCurrentTurn(t *testing.T) {
	system, history, current := pplxParseMessages([]any{
		map[string]any{"role": "system", "content": "be brief"},
		map[string]any{"role": "user", "content": "first"},
		map[string]any{"role": "assistant", "content": "answer"},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "second"}}},
	})
	if !strings.Contains(system, "be brief") {
		t.Fatalf("system = %q", system)
	}
	if len(history) != 2 {
		t.Fatalf("history = %d entries, want 2", len(history))
	}
	if current != "second" {
		t.Fatalf("current = %q", current)
	}
}

func TestPplxSanitizeStripsMarkup(t *testing.T) {
	in := `<?xml version="1.0"?><response>Hello <grok:x>a</grok:x><grok:y/></response>`
	if got := pplxSanitize(in); strings.Contains(got, "<") {
		t.Fatalf("sanitized output still has markup: %q", got)
	}
}
