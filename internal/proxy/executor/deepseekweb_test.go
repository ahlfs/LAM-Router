package executor

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"lamrouter/internal/providers"
)

// fakeDeepSeek stands in for chat.deepseek.com. It verifies the PoW answer the
// client submits by recomputing the digest, so a wrong solver fails the test
// rather than passing on a canned response.
type fakeDeepSeek struct {
	userToken   string
	accessToken string
	// challenge state
	salt       string
	expireAt   int64
	nonce      int
	challenge  string
	difficulty int
	// captured request
	completionBody map[string]any
	authorization  string
	sawAnswer      bool
	answerValid    bool
	deleted        bool
	streamEvent    []string
}

func newFakeDeepSeek(t *testing.T) (*fakeDeepSeek, *httptest.Server) {
	t.Helper()
	f := &fakeDeepSeek{
		userToken:   "user-token-abc",
		accessToken: "access-xyz",
		salt:        "testsalt",
		expireAt:    1800000000,
		nonce:       271,
		difficulty:  4000,
	}
	f.challenge = hex.EncodeToString(dsDigest(fmt.Sprintf("%s_%d_", f.salt, f.expireAt), strconv.Itoa(f.nonce)))

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v0/users/current", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+f.userToken {
			fmt.Fprint(w, `{"code":40003,"msg":"Authorization Failed (invalid token)","data":null}`)
			return
		}
		fmt.Fprint(w, `{"code":0,"msg":"","data":{"biz_data":{"token":"`+f.accessToken+`"}}}`)
	})
	mux.HandleFunc("/api/v0/chat_session/create", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"code":0,"data":{"biz_data":{"chat_session":{"id":"sess-1"}}}}`)
	})
	mux.HandleFunc("/api/v0/chat_session/delete", func(w http.ResponseWriter, r *http.Request) {
		f.deleted = true
		fmt.Fprint(w, `{"code":0,"data":{"biz_data":{}}}`)
	})
	mux.HandleFunc("/api/v0/chat/create_pow_challenge", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			TargetPath string `json:"target_path"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		out := map[string]any{
			"code": 0,
			"data": map[string]any{"biz_data": map[string]any{"challenge": map[string]any{
				"algorithm":   "DeepSeekHashV1",
				"challenge":   f.challenge,
				"salt":        f.salt,
				"signature":   "sig-1",
				"difficulty":  f.difficulty,
				"expire_at":   f.expireAt,
				"target_path": req.TargetPath,
			}}},
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("/api/v0/chat/completion", func(w http.ResponseWriter, r *http.Request) {
		f.authorization = r.Header.Get("Authorization")

		encoded := r.Header.Get("X-Ds-Pow-Response")
		if encoded != "" {
			f.sawAnswer = true
			if raw, err := base64.StdEncoding.DecodeString(encoded); err == nil {
				var ans struct {
					Algorithm string `json:"algorithm"`
					Challenge string `json:"challenge"`
					Salt      string `json:"salt"`
					Answer    int    `json:"answer"`
					Signature string `json:"signature"`
					Target    string `json:"target_path"`
				}
				if err := json.Unmarshal(raw, &ans); err == nil {
					prefix := fmt.Sprintf("%s_%d_", ans.Salt, f.expireAt)
					got := hex.EncodeToString(dsDigest(prefix, strconv.Itoa(ans.Answer)))
					f.answerValid = got == ans.Challenge && ans.Target == "/api/v0/chat/completion"
				}
			}
		}

		body, _ := io.ReadAll(r.Body)
		f.completionBody = map[string]any{}
		_ = json.Unmarshal(body, &f.completionBody)

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		for _, e := range f.streamEvent {
			fmt.Fprintf(w, "data: %s\n\n", e)
		}
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
	})

	srv := httptest.NewServer(mux)
	t.Setenv("DEEPSEEK_WEB_BASE_URL", srv.URL)
	return f, srv
}

func defaultStreamEvents() []string {
	return []string{
		`{"p":"response/fragments","o":"APPEND","v":[{"type":"ANSWER","content":"Hello"}]}`,
		`{"p":"response/fragments","o":"APPEND","v":[{"type":"ANSWER","content":" world"}]}`,
		`{"p":"response/status","o":"SET","v":"FINISHED"}`,
	}
}

func webRequestBody(stream bool) []byte {
	body := map[string]any{
		"model":    "deepseek-v4-pro",
		"stream":   stream,
		"messages": []map[string]any{{"role": "user", "content": "hi there"}},
	}
	raw, _ := json.Marshal(body)
	return raw
}

func TestForwardDeepSeekWebStream(t *testing.T) {
	fake, srv := newFakeDeepSeek(t)
	defer srv.Close()
	fake.streamEvent = defaultStreamEvents()

	rec := httptest.NewRecorder()
	req := &Request{
		Ctx:       context.Background(),
		Client:    srv.Client(),
		APIKey:    fake.userToken,
		Body:      webRequestBody(true),
		IsStream:  true,
		ModelName: "deepseek-v4-pro",
	}
	if err := ForwardDeepSeekWeb(rec, req); err != nil {
		t.Fatalf("ForwardDeepSeekWeb: %v", err)
	}

	if !fake.sawAnswer || !fake.answerValid {
		t.Fatalf("PoW answer missing or invalid (saw=%v valid=%v)", fake.sawAnswer, fake.answerValid)
	}
	if fake.authorization != "Bearer "+fake.accessToken {
		t.Errorf("completion used %q, want the exchanged access token", fake.authorization)
	}

	out := rec.Body.String()
	if !strings.Contains(out, `"content":"Hello"`) || !strings.Contains(out, `"content":" world"`) {
		t.Errorf("stream missing content deltas:\n%s", out)
	}
	if !strings.Contains(out, `"finish_reason":"stop"`) {
		t.Errorf("stream missing stop finish_reason:\n%s", out)
	}
	if !strings.HasSuffix(strings.TrimSpace(out), "data: [DONE]") {
		t.Errorf("stream does not end with [DONE]:\n%s", out)
	}
	if fake.completionBody["chat_session_id"] != "sess-1" {
		t.Errorf("completion used session %v", fake.completionBody["chat_session_id"])
	}
	if fake.completionBody["prompt"] != "hi there" {
		t.Errorf("prompt = %v, want the user message", fake.completionBody["prompt"])
	}
	if fake.completionBody["model_type"] != "expert" {
		t.Errorf("model_type = %v, want expert for a pro model", fake.completionBody["model_type"])
	}
}

func TestForwardDeepSeekWebNonStream(t *testing.T) {
	fake, srv := newFakeDeepSeek(t)
	defer srv.Close()
	fake.streamEvent = defaultStreamEvents()

	rec := httptest.NewRecorder()
	req := &Request{
		Ctx:       context.Background(),
		Client:    srv.Client(),
		APIKey:    fake.userToken,
		Body:      webRequestBody(false),
		IsStream:  false,
		ModelName: "deepseek-v4-pro",
	}
	if err := ForwardDeepSeekWeb(rec, req); err != nil {
		t.Fatalf("ForwardDeepSeekWeb: %v", err)
	}

	var parsed struct {
		Object  string `json:"object"`
		Choices []struct {
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("response is not JSON: %v\n%s", err, rec.Body.String())
	}
	if parsed.Object != "chat.completion" {
		t.Errorf("object = %q", parsed.Object)
	}
	if len(parsed.Choices) != 1 || parsed.Choices[0].Message.Content != "Hello world" {
		t.Errorf("message content = %+v, want Hello world", parsed.Choices)
	}
}

func TestForwardDeepSeekWebRejectsMissingToken(t *testing.T) {
	fake, srv := newFakeDeepSeek(t)
	defer srv.Close()
	_ = fake

	rec := httptest.NewRecorder()
	req := &Request{Ctx: context.Background(), Client: srv.Client(), APIKey: "", Body: webRequestBody(true), IsStream: true}
	err := ForwardDeepSeekWeb(rec, req)
	if err == nil {
		t.Fatal("expected an error for a missing token")
	}
	if !strings.Contains(err.Error(), "missing userToken") {
		t.Errorf("error = %v, want a missing-token message", err)
	}
}

func TestForwardDeepSeekWebRejectsTools(t *testing.T) {
	fake, srv := newFakeDeepSeek(t)
	defer srv.Close()
	_ = fake

	body, _ := json.Marshal(map[string]any{
		"model":    "deepseek-chat",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
		"tools":    []map[string]any{{"type": "function", "function": map[string]any{"name": "f"}}},
	})
	rec := httptest.NewRecorder()
	req := &Request{Ctx: context.Background(), Client: srv.Client(), APIKey: "user-token-abc", Body: body, IsStream: true}
	err := ForwardDeepSeekWeb(rec, req)
	if err == nil {
		t.Fatal("expected tool requests to be rejected")
	}
	if !strings.Contains(err.Error(), "tool calling") {
		t.Errorf("error = %v, want a tool-calling rejection", err)
	}
}

func TestForwardDeepSeekWebInvalidTokenMapsTo401(t *testing.T) {
	fake, srv := newFakeDeepSeek(t)
	defer srv.Close()
	_ = fake

	rec := httptest.NewRecorder()
	req := &Request{
		Ctx:      context.Background(),
		Client:   srv.Client(),
		APIKey:   "definitely-not-valid",
		Body:     webRequestBody(true),
		IsStream: true,
	}
	err := ForwardDeepSeekWeb(rec, req)
	if err == nil {
		t.Fatal("expected an error for an invalid token")
	}
	if !strings.Contains(err.Error(), "rejected the userToken") {
		t.Errorf("error = %v, want a rejected-token message", err)
	}
}

func TestDsExtractUserToken(t *testing.T) {
	cases := map[string]string{
		`{"value":"tok-123","__version":"0"}`: "tok-123",
		`"tok-456"`:                           "tok-456",
		`tok-789`:                             "tok-789",
		``:                                    "",
		`{"other":1}`:                         `{"other":1}`,
		// Guest sessions store a null value; that is not a credential.
		`{"value":null,"__version":"0"}`: "",
		`{"value":123}`:                  "",
	}
	for in, want := range cases {
		if got := dsExtractUserToken(in); got != want {
			t.Errorf("dsExtractUserToken(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDsMessagesToPromptSingleTurn(t *testing.T) {
	msgs := []any{
		map[string]any{"role": "system", "content": "be brief"},
		map[string]any{"role": "user", "content": "hello"},
	}
	if got := dsMessagesToPrompt(msgs, 0); got != "be brief\n\nhello" {
		t.Errorf("prompt = %q", got)
	}
}

func TestDsMessagesToPromptMultiTurnTranscript(t *testing.T) {
	msgs := []any{
		map[string]any{"role": "system", "content": "sys"},
		map[string]any{"role": "user", "content": "first"},
		map[string]any{"role": "assistant", "content": "reply"},
		map[string]any{"role": "user", "content": "second"},
	}
	got := dsMessagesToPrompt(msgs, 0)
	want := "sys\n\nUser: first\n\nAssistant: reply\n\nUser: second"
	if got != want {
		t.Errorf("prompt = %q, want %q", got, want)
	}
}

func TestDsMessagesToPromptFoldsToolResults(t *testing.T) {
	msgs := []any{
		map[string]any{"role": "user", "content": "run it"},
		map[string]any{"role": "assistant", "content": "", "tool_calls": []any{
			map[string]any{"id": "c1", "function": map[string]any{"name": "shell"}},
		}},
		map[string]any{"role": "tool", "tool_call_id": "c1", "content": "ok"},
		map[string]any{"role": "user", "content": "thanks"},
	}
	got := dsMessagesToPrompt(msgs, 0)
	if !strings.Contains(got, "(shell) ok") {
		t.Errorf("prompt missing folded tool result: %q", got)
	}
}

func TestDsMessagesToPromptStripsImages(t *testing.T) {
	msgs := []any{
		map[string]any{"role": "user", "content": "look ![alt](https://x/y.png) here"},
	}
	got := dsMessagesToPrompt(msgs, 0)
	if strings.Contains(got, "![") {
		t.Errorf("prompt kept a markdown image: %q", got)
	}
	if !strings.Contains(got, "look  here") {
		t.Errorf("prompt mangled the surrounding text: %q", got)
	}
}

func TestDsProviderRegistered(t *testing.T) {
	RegisterAll()
	if _, ok := providers.GetKnownProviderConfig("deepseek-web"); !ok {
		t.Fatal("deepseek-web is not registered in KnownProviders")
	}
	if Get("deepseek-web") == nil {
		t.Fatal("deepseek-web has no registered executor")
	}
}

func TestDsSearchCitationsAppended(t *testing.T) {
	st := &dsStreamState{model: "deepseek-v4-pro-search"}
	st.searchHits = []dsSearchResult{
		{Title: "B", URL: "https://b", CiteIndex: 2},
		{Title: "A", URL: "https://a", CiteIndex: 1},
	}
	got := st.citations()
	want := "[1]: [A](https://a)\n[2]: [B](https://b)"
	if got != want {
		t.Errorf("citations = %q, want %q", got, want)
	}
}
