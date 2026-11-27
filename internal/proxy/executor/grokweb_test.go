package executor

// Tests for the grok.com browser-cookie transport. The mock server reproduces
// the NDJSON event shape conversations/new emits, so the parsing, the request
// body, and the media legs are exercised without an account.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// grokNDJSON renders the event stream conversations/new sends: token deltas,
// then the accumulated modelResponse, then final metadata.
func grokNDJSON(tokens []string, finalMessage string) string {
	var b strings.Builder
	for _, tok := range tokens {
		fmt.Fprintf(&b, "{\"result\":{\"response\":{\"token\":%q,\"responseId\":\"resp-1\"}}}\n", tok)
	}
	if finalMessage != "" {
		fmt.Fprintf(&b, "{\"result\":{\"response\":{\"modelResponse\":{\"message\":%q,\"metadata\":{\"llm_info\":{\"modelHash\":\"hash-9\"}}}}}}\n", finalMessage)
	}
	b.WriteString("{\"result\":{\"response\":{\"isFinal\":true}}}\n")
	return b.String()
}

func TestGrokWCookieHeader(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"bare sso", "abc123def456ghi789jkl", "sso=abc123def456ghi789jkl"},
		{"sso prefixed", "sso=abc123def456ghi789jkl", "sso=abc123def456ghi789jkl"},
		{
			"full header keeps sso-rw",
			"foo=1; sso=abc123def456ghi789jkl; sso-rw=abc123def456ghi789jkl; other=2",
			"sso=abc123def456ghi789jkl; sso-rw=abc123def456ghi789jkl",
		},
		{
			"cf clearance rides along",
			"sso=abc; cf_clearance=xyz; __cf_bm=bm1",
			"sso=abc; cf_clearance=xyz; __cf_bm=bm1",
		},
		{"empty", "", ""},
	}
	for _, c := range cases {
		if got := grokWCookieHeader(c.in); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}

func TestGrokWMessagesToPrompt(t *testing.T) {
	single := []any{map[string]any{"role": "user", "content": "hello there"}}
	if got := grokMessagesToPrompt(single); got != "hello there" {
		t.Errorf("single turn: got %q", got)
	}

	multi := []any{
		map[string]any{"role": "system", "content": "be brief"},
		map[string]any{"role": "user", "content": "first"},
		map[string]any{"role": "assistant", "content": "reply one"},
		map[string]any{"role": "user", "content": "second"},
	}
	got := grokMessagesToPrompt(multi)
	want := "system: be brief\n\nuser: first\n\nassistant: reply one\n\nsecond"
	if got != want {
		t.Errorf("multi turn:\n got %q\nwant %q", got, want)
	}

	// Parts-array content is flattened to its text parts only.
	parts := []any{map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "text", "text": "describe"},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "http://x"}},
	}}}
	if got := grokMessagesToPrompt(parts); got != "describe" {
		t.Errorf("parts: got %q", got)
	}
}

func TestGrokWebNonStreamUsesAccumulatedMessage(t *testing.T) {
	var gotBody map[string]any
	var gotCookie, gotUA string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != grokWChatPath {
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		gotCookie = r.Header.Get("Cookie")
		gotUA = r.Header.Get("User-Agent")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, grokNDJSON([]string{"Hel", "lo"}, "Hello"))
	}))
	defer srv.Close()
	t.Setenv("LAMROUTER_GROK_WEB_BASE_URL", srv.URL)

	reqBody, _ := json.Marshal(map[string]any{
		"model":    "grok-4.1-fast",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})

	rec := httptest.NewRecorder()
	if err := ForwardGrokWeb(rec, &Request{
		Ctx:    context.Background(),
		Client: srv.Client(),
		APIKey: "sso-value-long-enough-to-pass",
		Body:   reqBody,
	}); err != nil {
		t.Fatalf("forward returned error: %v", err)
	}

	if gotCookie != "sso=sso-value-long-enough-to-pass" {
		t.Errorf("cookie header = %q", gotCookie)
	}
	if !strings.Contains(gotUA, "Chrome/155") {
		t.Errorf("user agent = %q", gotUA)
	}
	if gotBody["modelName"] != grokWModelName {
		t.Errorf("modelName = %v", gotBody["modelName"])
	}
	if gotBody["modelMode"] != "MODEL_MODE_FAST" {
		t.Errorf("modelMode = %v", gotBody["modelMode"])
	}
	if gotBody["message"] != "hi" {
		t.Errorf("message = %v", gotBody["message"])
	}

	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response: %v (body %s)", err, rec.Body.String())
	}
	if len(out.Choices) == 0 || out.Choices[0].Message.Content != "Hello" {
		t.Errorf("content = %+v", out.Choices)
	}
}

func TestGrokWebStreamEmitsTokenDeltasOnce(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		// modelResponse repeats the whole reply; it must not be re-emitted.
		fmt.Fprint(w, grokNDJSON([]string{"Hello ", "world"}, "Hello world"))
	}))
	defer srv.Close()
	t.Setenv("LAMROUTER_GROK_WEB_BASE_URL", srv.URL)

	reqBody, _ := json.Marshal(map[string]any{
		"model":    "grok-4",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})

	rec := httptest.NewRecorder()
	if err := ForwardGrokWeb(rec, &Request{
		Ctx:      context.Background(),
		Client:   srv.Client(),
		APIKey:   "sso-value-long-enough-to-pass",
		Body:     reqBody,
		IsStream: true,
	}); err != nil {
		t.Fatalf("forward returned error: %v", err)
	}

	var assembled strings.Builder
	done := false
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		line = strings.TrimPrefix(line, "data: ")
		if line == "" {
			continue
		}
		if line == "[DONE]" {
			done = true
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(line), &chunk) != nil {
			continue
		}
		for _, c := range chunk.Choices {
			assembled.WriteString(c.Delta.Content)
		}
	}
	if !done {
		t.Error("stream did not end with [DONE]")
	}
	if got := assembled.String(); got != "Hello world" {
		t.Errorf("assembled content = %q, want %q", got, "Hello world")
	}
}

func TestGrokWebRejectsTools(t *testing.T) {
	reqBody, _ := json.Marshal(map[string]any{
		"model":    "grok-4",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
		"tools":    []map[string]any{{"type": "function", "function": map[string]any{"name": "f"}}},
	})
	err := ForwardGrokWeb(httptest.NewRecorder(), &Request{
		Ctx:    context.Background(),
		APIKey: "sso-value-long-enough-to-pass",
		Body:   reqBody,
	})
	if err == nil {
		t.Fatal("expected a rejection for tool requests")
	}
	if !strings.Contains(err.Error(), "tool") {
		t.Errorf("error does not mention tools: %v", err)
	}
}

func TestGrokWebRejectsExpiredCookie(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":{"code":16,"message":"No credentials presented. [WKE=unauthenticated:no-credentials]"}}`)
	}))
	defer srv.Close()
	t.Setenv("LAMROUTER_GROK_WEB_BASE_URL", srv.URL)

	reqBody, _ := json.Marshal(map[string]any{
		"model":    "grok-4",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	err := ForwardGrokWeb(httptest.NewRecorder(), &Request{
		Ctx:    context.Background(),
		Client: srv.Client(),
		APIKey: "sso-value-long-enough-to-pass",
		Body:   reqBody,
	})
	if err == nil {
		t.Fatal("expected an upstream error")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "sign in again through browser login") {
		t.Errorf("error is not actionable: %v", err)
	}
}

func TestProbeGrokWeb(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	}))
	defer srv.Close()
	t.Setenv("LAMROUTER_GROK_WEB_BASE_URL", srv.URL)

	body = `{"status":"unauthenticated"}`
	if err := ProbeGrokWeb(context.Background(), srv.Client(), "sso-cookie-long-enough"); err == nil {
		t.Error("an anonymous session must be rejected")
	}

	body = `{"user":{"userId":"u1"}}`
	if err := ProbeGrokWeb(context.Background(), srv.Client(), "sso-cookie-long-enough"); err != nil {
		t.Errorf("a signed-in session was rejected: %v", err)
	}

	if err := ProbeGrokWeb(context.Background(), srv.Client(), ""); err == nil {
		t.Error("an empty cookie must be rejected")
	}
}

func TestGenerateGrokWebImage(t *testing.T) {
	const imageBytes = "\xff\xd8\xff\xe0fake-jpeg"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == grokWChatPath:
			// The completed image arrives inside a stringified JSON payload.
			inner := `{"image_chunk":{"progress":100,"imageUrl":"generated/abc.jpg","mimeType":"image/jpeg"}}`
			outer := map[string]any{"result": map[string]any{"response": map[string]any{
				"cardAttachment": map[string]any{"jsonData": inner},
			}}}
			encoded, _ := json.Marshal(outer)
			fmt.Fprintln(w, string(encoded))
		case strings.HasPrefix(r.URL.Path, "/generated/"):
			w.Header().Set("Content-Type", "image/jpeg")
			fmt.Fprint(w, imageBytes)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("LAMROUTER_GROK_WEB_BASE_URL", srv.URL)
	t.Setenv("LAMROUTER_GROK_ASSETS_BASE_URL", srv.URL)

	res, err := GenerateGrokWebMedia(context.Background(), srv.Client(), "sso-cookie-long-enough", GrokMediaRequest{
		Prompt: "a cat",
		Kind:   "image",
	})
	if err != nil {
		t.Fatalf("image generation failed: %v", err)
	}
	if string(res.Bytes) != imageBytes {
		t.Errorf("bytes = %q", string(res.Bytes))
	}
	if res.Mime != "image/jpeg" {
		t.Errorf("mime = %q", res.Mime)
	}
}

func TestGrokWebVideo(t *testing.T) {
	const videoBytes = "fake-mp4-bytes"
	// Read at request time, so it can be filled in right after NewServer.
	var srvURL string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == grokWChatPath:
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			if payload["modelName"] != "imagine-video-gen" {
				t.Errorf("video payload modelName = %v", payload["modelName"])
			}
			gen, ok := payload["mediaGenInput"].(map[string]any)
			if !ok {
				t.Errorf("missing mediaGenInput")
			} else if t2v, ok := gen["textToVideo"].(map[string]any); !ok {
				t.Errorf("missing textToVideo")
			} else {
				if t2v["resolutionName"] != grokWVideoResolution {
					t.Errorf("resolutionName = %v", t2v["resolutionName"])
				}
				if t2v["aspectRatio"] != "9:16" {
					t.Errorf("aspectRatio = %v", t2v["aspectRatio"])
				}
				if t2v["duration"] != float64(8) {
					t.Errorf("duration = %v", t2v["duration"])
				}
			}
			// The mp4 URL is nested two levels deep in the reply.
			outer := map[string]any{"result": map[string]any{"response": map[string]any{
				"cardAttachment": map[string]any{"jsonData": fmt.Sprintf(`{"asset":"%s/out/clip.mp4"}`, srvURL)},
			}}}
			encoded, _ := json.Marshal(outer)
			fmt.Fprintln(w, string(encoded))
		case r.URL.Path == "/out/clip.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			fmt.Fprint(w, videoBytes)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL
	t.Setenv("LAMROUTER_GROK_WEB_BASE_URL", srv.URL)
	t.Setenv("LAMROUTER_GROK_ASSETS_BASE_URL", srv.URL)

	res, err := GenerateGrokWebMedia(context.Background(), srv.Client(), "sso-cookie-long-enough", GrokMediaRequest{
		Prompt:   "a wave",
		Kind:     "video",
		Size:     "9:16",
		Duration: 8,
	})
	if err != nil {
		t.Fatalf("video generation failed: %v", err)
	}
	if string(res.Bytes) != videoBytes {
		t.Errorf("bytes = %q", string(res.Bytes))
	}
	if res.Mime != "video/mp4" {
		t.Errorf("mime = %q", res.Mime)
	}
}

func TestGrokWebModelMapMatchesCatalog(t *testing.T) {
	// The catalog card and the executor's map must not drift: an id the catalog
	// advertises with no mode entry silently runs the default mode instead.
	// The chat ids are listed here rather than imported, because the catalog
	// package imports this one.
	chatIDs := []string{
		"grok-3", "grok-3-mini", "grok-3-thinking",
		"grok-4", "grok-4-mini", "grok-4-thinking", "grok-4-heavy",
		"grok-4.1-mini", "grok-4.1-fast", "grok-4.1-expert", "grok-4.1-thinking",
		"grok-4.2", "grok-4.20", "grok-4.20-beta",
	}
	for _, id := range chatIDs {
		if _, ok := grokWModelMap[id]; !ok {
			t.Errorf("catalog advertises %q but the model map has no entry", id)
		}
	}
	if len(grokWModelMap) != len(chatIDs) {
		t.Errorf("model map has %d entries, catalog advertises %d chat ids", len(grokWModelMap), len(chatIDs))
	}
	served := map[string]bool{}
	for _, id := range GrokWebModelIDs() {
		served[id] = true
	}
	for _, id := range chatIDs {
		if !served[id] {
			t.Errorf("GrokWebModelIDs omits %q", id)
		}
	}
}

// TestLiveGrokWebRejection hits the real grok.com with a placeholder cookie.
// It proves the host is reachable from this machine and that the rejection path
// maps to an actionable message; it spends no quota because the request never
// authenticates.
//
//	LAMROUTER_LIVE_GROK=1 go test ./internal/proxy/executor -run LiveGrok -v
func TestLiveGrokWebRejection(t *testing.T) {
	if os.Getenv("LAMROUTER_LIVE_GROK") == "" {
		t.Skip("set LAMROUTER_LIVE_GROK=1 to call grok.com for real")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	if err := ProbeGrokWeb(ctx, nil, "placeholder-cookie-value-for-live-probe"); err == nil {
		t.Fatal("a placeholder cookie was accepted as a signed-in session")
	} else {
		t.Logf("probe rejection: %v", err)
	}

	reqBody, _ := json.Marshal(map[string]any{
		"model":    "grok-4.1-fast",
		"messages": []map[string]any{{"role": "user", "content": "Reply with exactly: GROK_OK"}},
	})
	err := ForwardGrokWeb(httptest.NewRecorder(), &Request{
		Ctx:    ctx,
		APIKey: "placeholder-cookie-value-for-live-probe",
		Body:   reqBody,
	})
	if err == nil {
		t.Fatal("expected the placeholder cookie to be rejected upstream")
	}
	t.Logf("chat rejection: %v", err)
	low := strings.ToLower(err.Error())
	if !strings.Contains(low, "401") && !strings.Contains(low, "sign in again") && !strings.Contains(low, "cloudflare") {
		t.Errorf("rejection is not an auth/Cloudflare signal: %v", err)
	}
}
