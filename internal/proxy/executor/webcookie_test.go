package executor

// Tests for the browser-cookie transports. Both suites point the executor at a
// local server that reproduces the upstream wire shape, so the parsing and the
// request bodies are exercised without an account or a live session.

import (
	"bytes"
	"context"
	"encoding/base64"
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

// ---------- uc-web ----------

// ucTestJWT builds an unsigned JWT with the given claims, which is all the
// executor reads.
func ucTestJWT(claims map[string]any) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payload, _ := json.Marshal(claims)
	return header + "." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func TestGenerateUCWebImage(t *testing.T) {
	pngBytes := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}
	var gotImageBody map[string]any
	var gotAuth, gotCookie string

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// Clerk: authenticate the durable __client cookie, list one active session,
	// then mint a JWT that carries the account uid.
	mux.HandleFunc("/v1/client", func(w http.ResponseWriter, r *http.Request) {
		gotCookie = r.Header.Get("Cookie")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"response":{"sessions":[{"id":"sess_1","status":"active"}]}}`)
	})
	mux.HandleFunc("/v1/client/sessions/sess_1/tokens", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("token mint method = %s", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jwt":%q}`, ucTestJWT(map[string]any{"uid": "user_1"}))
	})
	// Generation: answer with a result URL that only becomes available later.
	mux.HandleFunc("/v2/image-gen", func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotImageBody)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"url":%q}`, srv.URL+"/result.png")
	})
	mux.HandleFunc("/result.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngBytes)
	})

	t.Setenv("LAMROUTER_UC_CLERK_BASE_URL", srv.URL)
	t.Setenv("LAMROUTER_UC_API_BASE_URL", srv.URL)
	t.Setenv("LAMROUTER_UC_POLL_MS", "10")

	// The mint helper needs a __client value; the sid claim is absent so the
	// session list path is exercised.
	clientCookie := ucTestJWT(map[string]any{"id": "client_1", "rotating_token": "tok"})
	credential := "__client=" + clientCookie

	res, err := GenerateUCWebMedia(context.Background(), srv.Client(), credential, UCMediaRequest{
		Prompt: "a lighthouse at dusk",
		Kind:   "image",
		Model:  "seedream-v4.5",
		Size:   "16:9",
	})
	if err != nil {
		t.Fatalf("generate returned error: %v", err)
	}
	if !bytes.Equal(res.Bytes, pngBytes) {
		t.Fatalf("bytes = %v, want the served PNG", res.Bytes)
	}
	if res.Mime != "image/png" {
		t.Fatalf("mime = %q", res.Mime)
	}
	if !strings.HasPrefix(gotAuth, "Bearer ") {
		t.Fatalf("authorization header = %q", gotAuth)
	}
	if !strings.Contains(gotCookie, "__client=") {
		t.Fatalf("clerk call did not carry the cookie: %q", gotCookie)
	}
	if gotImageBody["model_version"] != "seedream-v4.5" {
		t.Fatalf("model_version = %v", gotImageBody["model_version"])
	}
	if gotImageBody["aspect_ratio"] != "16:9" || gotImageBody["imageWidth"] != "1024" || gotImageBody["imageHeight"] != "576" {
		t.Fatalf("aspect fields = %v / %v / %v", gotImageBody["aspect_ratio"], gotImageBody["imageWidth"], gotImageBody["imageHeight"])
	}
	if gotImageBody["moderationMode"] != ucModeration || gotImageBody["country"] != ucCountry {
		t.Fatalf("moderation/country = %v/%v", gotImageBody["moderationMode"], gotImageBody["country"])
	}
}

func TestGenerateUCWebRejectsUnknownModel(t *testing.T) {
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	mux.HandleFunc("/v1/client", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"response":{"sessions":[{"id":"s","status":"active"}]}}`)
	})
	mux.HandleFunc("/v1/client/sessions/s/tokens", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"jwt":%q}`, ucTestJWT(map[string]any{"uid": "u"}))
	})
	t.Setenv("LAMROUTER_UC_CLERK_BASE_URL", srv.URL)
	t.Setenv("LAMROUTER_UC_API_BASE_URL", srv.URL)
	t.Setenv("LAMROUTER_UC_POLL_MS", "10")

	_, err := GenerateUCWebMedia(context.Background(), srv.Client(), "__client="+ucTestJWT(map[string]any{"id": "c"}), UCMediaRequest{
		Prompt: "x", Kind: "image", Model: "not-a-model",
	})
	if err == nil || !strings.Contains(err.Error(), "unknown image model") {
		t.Fatalf("error = %v", err)
	}
}

func TestGenerateUCWebRequiresClientCookie(t *testing.T) {
	_, err := GenerateUCWebMedia(context.Background(), http.DefaultClient, "other=1", UCMediaRequest{
		Prompt: "x", Kind: "image",
	})
	if err == nil || !strings.Contains(err.Error(), "__client") {
		t.Fatalf("error = %v", err)
	}
}

func TestUCAspectForSnapsPixels(t *testing.T) {
	aspect, w, h := ucAspectFor("1024x768", nil)
	if aspect != "4:3" || w != "1024" || h != "768" {
		t.Fatalf("snap = %s %sx%s, want 4:3 1024x768", aspect, w, h)
	}
	// A ratio the chosen model does not accept must fall back to its first one.
	aspect, _, _ = ucAspectFor("21:9", []string{"1:1", "3:2"})
	if aspect != "1:1" {
		t.Fatalf("restricted fallback = %s, want 1:1", aspect)
	}
}

func TestUCJWTClaim(t *testing.T) {
	token := ucTestJWT(map[string]any{"sid": "sess_x", "uid": "user_y"})
	if got := ucJWTClaim(token, "sid"); got != "sess_x" {
		t.Fatalf("sid = %q", got)
	}
	if got := ucJWTClaim(token, "uid"); got != "user_y" {
		t.Fatalf("uid = %q", got)
	}
	if got := ucJWTClaim("not-a-jwt", "uid"); got != "" {
		t.Fatalf("malformed token must yield an empty claim, got %q", got)
	}
}

func TestUCWebChatIsRedirectedToMedia(t *testing.T) {
	rec := httptest.NewRecorder()
	err := ForwardUCWeb(rec, &Request{})
	if err == nil || !strings.Contains(err.Error(), "generation only") {
		t.Fatalf("uc-web chat must be refused with a pointer to the media endpoints, got %v", err)
	}
}
