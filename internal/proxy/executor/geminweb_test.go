package executor

// Tests for the gemini.google.com browser transport.
//
// The browser is driven for real: a local page reproduces the parts of the
// Gemini app the executor depends on (a contenteditable composer, a thinking
// overlay, `model-response` bubbles), so the typing, submitting, and DOM
// capture are all exercised without a Google account.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"lamrouter/internal/proxy"
	"lamrouter/internal/webdriver"
)

// geminiFixture answers with a fixed reply after a short "thinking" phase, and
// streams the text one character at a time so delta handling is covered.
func geminiFixture(t *testing.T, reply string) *httptest.Server {
	t.Helper()
	page := fmt.Sprintf(`<!doctype html><html><body>
<div id="composer-host"><div class="ql-editor" id="composer" contenteditable="true"></div></div>
<div id="answers"></div>
<script>
const reply = %q;
const composer = document.getElementById('composer');
composer.addEventListener('keydown', async (e) => {
  if (e.key !== 'Enter') return;
  e.preventDefault();
  const prompt = composer.textContent || '';
  composer.innerText = '';
  // The real page records the turn as a user-query element before the answer
  // bubble. The executor ties a reply to the turn this request created, so the
  // fixture has to publish the same structure.
  const turn = document.createElement('user-query');
  turn.innerText = prompt;
  document.getElementById('answers').appendChild(turn);
  const overlay = document.createElement('div');
  overlay.setAttribute('data-test-id', 'thinking-overlay-content');
  document.body.appendChild(overlay);
  const bubble = document.createElement('model-response');
  bubble.innerText = 'Thinking about it';
  document.getElementById('answers').appendChild(bubble);
  await new Promise((r) => setTimeout(r, 250));
  overlay.remove();
  // textContent, not innerText: the innerText setter collapses the trailing
  // space of every chunk, which silently joins words across the stream.
  const full = reply + '|prompt=' + prompt;
  for (let i = 0; i < full.length; i++) {
    bubble.textContent = full.slice(0, i + 1);
    await new Promise((r) => setTimeout(r, 60));
  }
});
</script></body></html>`, reply)

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, page)
	}))
}

func geminiFixtureImage(t *testing.T) *httptest.Server {
	t.Helper()
	page := `<!doctype html><html><body>
<div id="composer-host"><div class="ql-editor" id="composer" contenteditable="true"></div></div>
<div id="answers"></div>
<script>
const composer = document.getElementById('composer');
composer.addEventListener('keydown', async (e) => {
  if (e.key !== 'Enter') return;
  e.preventDefault();
  const prompt = composer.textContent || '';
  composer.innerText = '';
  const turn = document.createElement('user-query');
  turn.innerText = prompt;
  document.getElementById('answers').appendChild(turn);
  const overlay = document.createElement('div');
  overlay.setAttribute('data-test-id', 'thinking-overlay-content');
  document.body.appendChild(overlay);
  const bubble = document.createElement('model-response');
  document.getElementById('answers').appendChild(bubble);
  await new Promise((r) => setTimeout(r, 200));
  const c = document.createElement('canvas');
  c.width = 120; c.height = 120;
  const ctx = c.getContext('2d');
  ctx.fillStyle = '#00aa66'; ctx.fillRect(0, 0, 120, 120);
  const img = document.createElement('img');
  img.src = c.toDataURL('image/png');
  bubble.appendChild(img);
  overlay.remove();
});
</script></body></html>`
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, page)
	}))
}

func geminiNoComposer(t *testing.T) *httptest.Server {
	t.Helper()
	page := `<!doctype html><html><body><h1>Sign in to continue</h1></body></html>`
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, page)
	}))
}

func requireBrowser(t *testing.T) {
	t.Helper()
	if os.Getenv("LAMROUTER_BROWSER_TESTS") == "0" {
		t.Skip("LAMROUTER_BROWSER_TESTS=0")
	}
	if webdriver.BrowserPath() == "" {
		t.Skip("no Chromium binary found")
	}
}

func TestGeminiBuildPrompt(t *testing.T) {
	single := []any{map[string]any{"role": "user", "content": "hello"}}
	if got := geminiBuildPrompt(single); got != "hello" {
		t.Errorf("single turn: %q", got)
	}

	withSystem := []any{
		map[string]any{"role": "system", "content": "be brief"},
		map[string]any{"role": "user", "content": "hello"},
	}
	want := "System:\nbe brief\n\nhello"
	if got := geminiBuildPrompt(withSystem); got != want {
		t.Errorf("system turn: %q want %q", got, want)
	}

	multi := []any{
		map[string]any{"role": "system", "content": "be brief"},
		map[string]any{"role": "user", "content": "first"},
		map[string]any{"role": "assistant", "content": "reply"},
		map[string]any{"role": "user", "content": "second"},
	}
	got := geminiBuildPrompt(multi)
	for _, wantPart := range []string{"System:\nbe brief", "Previous conversation:", "User: first", "Assistant: reply", "Current user message:\nsecond"} {
		if !strings.Contains(got, wantPart) {
			t.Errorf("prompt is missing %q:\n%s", wantPart, got)
		}
	}

	// A system-only request has no ask to send.
	onlySystem := []any{map[string]any{"role": "system", "content": "be brief"}}
	if got := geminiBuildPrompt(onlySystem); got != "" {
		t.Errorf("system-only prompt = %q", got)
	}
}

func TestGeminiCookieNormalization(t *testing.T) {
	if got := geminiWebCookie("bare-value"); got != "__Secure-1PSID=bare-value" {
		t.Errorf("bare value: %q", got)
	}
	if got := geminiWebCookie("Cookie: __Secure-1PSID=abc; __Secure-1PSIDTS=def"); got != "__Secure-1PSID=abc; __Secure-1PSIDTS=def" {
		t.Errorf("header: %q", got)
	}
	if geminiWebHasSession("__Secure-1PSIDTS=def") {
		t.Error("a header without __Secure-1PSID must not count as a session")
	}
	if geminiWebHasSession("__Secure-1PSID=") {
		t.Error("an empty __Secure-1PSID must not count as a session")
	}
	if !geminiWebHasSession("__Secure-1PSID=abc") {
		t.Error("a populated __Secure-1PSID must count as a session")
	}
}

func TestGeminiWebRejections(t *testing.T) {
	post := func(body map[string]any) error {
		encoded, _ := json.Marshal(body)
		return ForwardGeminiWeb(httptest.NewRecorder(), &Request{
			Ctx:    context.Background(),
			APIKey: "__Secure-1PSID=abc",
			Body:   encoded,
		})
	}
	base := func() map[string]any {
		return map[string]any{
			"model":    "gemini-3.1-pro",
			"messages": []map[string]any{{"role": "user", "content": "hi"}},
		}
	}

	tools := base()
	tools["tools"] = []map[string]any{{"type": "function", "function": map[string]any{"name": "f"}}}
	if err := post(tools); err == nil || !strings.Contains(err.Error(), "tool") {
		t.Errorf("tools must be rejected, got %v", err)
	}

	effort := base()
	effort["reasoning_effort"] = "high"
	if err := post(effort); err == nil || !strings.Contains(err.Error(), "reasoning_effort") {
		t.Errorf("reasoning_effort must be rejected, got %v", err)
	}

	forced := base()
	forced["tool_choice"] = "required"
	if err := post(forced); err == nil || !strings.Contains(err.Error(), "tool_choice") {
		t.Errorf("a forcing tool_choice must be rejected, got %v", err)
	}

	other := base()
	other["model"] = "gemini-3.7-flash"
	if err := post(other); err == nil || !strings.Contains(err.Error(), "not one of the modes this transport serves") {
		t.Errorf("an unserved model id must be rejected, got %v", err)
	}

	// "minimal" effort is a no-op for a non-thinking transport, so it passes
	// the guard and only fails later for lack of a browser-visible page.
	minimal := base()
	minimal["reasoning_effort"] = "minimal"
	err := post(minimal)
	if err != nil && strings.Contains(err.Error(), "reasoning_effort") {
		t.Errorf("minimal effort must not be rejected: %v", err)
	}
}

func TestGeminiWebRequiresSessionCookie(t *testing.T) {
	encoded, _ := json.Marshal(map[string]any{
		"model":    "gemini-3.1-pro",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	err := ForwardGeminiWeb(httptest.NewRecorder(), &Request{
		Ctx:    context.Background(),
		APIKey: "__Secure-1PSIDTS=only-ts",
		Body:   encoded,
	})
	if err == nil || !strings.Contains(err.Error(), "__Secure-1PSID") {
		t.Errorf("a cookie without __Secure-1PSID must be rejected, got %v", err)
	}
}

func TestGeminiWebChatEndToEnd(t *testing.T) {
	requireBrowser(t)
	srv := geminiFixture(t, "ARBITRARY")
	defer srv.Close()
	t.Setenv("LAMROUTER_GEMINI_WEB_URL", srv.URL)

	encoded, _ := json.Marshal(map[string]any{
		"model":    "gemini-3.1-pro",
		"messages": []map[string]any{{"role": "user", "content": "say hi"}},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	rec := httptest.NewRecorder()
	if err := ForwardGeminiWeb(rec, &Request{
		Ctx:    ctx,
		APIKey: "__Secure-1PSID=fixture-session",
		Body:   encoded,
	}); err != nil {
		t.Fatalf("chat failed: %v", err)
	}

	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v (body %s)", err, rec.Body.String())
	}
	if len(out.Choices) == 0 {
		t.Fatalf("no choices in %s", rec.Body.String())
	}
	content := out.Choices[0].Message.Content
	if !strings.HasPrefix(content, "ARBITRARY") {
		t.Errorf("reply does not start with the fixture answer: %q", content)
	}
	// The prompt reached the composer, so the fixture echoed it back.
	if !strings.Contains(content, "prompt=say hi") {
		t.Errorf("prompt did not reach the composer: %q", content)
	}
	// The interim "Thinking about it" bubble must never be emitted as content.
	if strings.Contains(content, "Thinking about it") {
		t.Errorf("interim status leaked into the reply: %q", content)
	}
}

func TestGeminiWebStreamEndToEnd(t *testing.T) {
	requireBrowser(t)
	srv := geminiFixture(t, "STREAMED")
	defer srv.Close()
	t.Setenv("LAMROUTER_GEMINI_WEB_URL", srv.URL)

	encoded, _ := json.Marshal(map[string]any{
		"model":    "gemini-3.1-pro",
		"messages": []map[string]any{{"role": "user", "content": "go"}},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	rec := httptest.NewRecorder()
	if err := ForwardGeminiWeb(rec, &Request{
		Ctx:      ctx,
		APIKey:   "__Secure-1PSID=fixture-session",
		Body:     encoded,
		IsStream: true,
	}); err != nil {
		t.Fatalf("stream failed: %v", err)
	}

	var assembled strings.Builder
	chunks := 0
	done := false
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		if payload == "[DONE]" {
			done = true
			break
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(payload), &chunk) != nil {
			continue
		}
		for _, c := range chunk.Choices {
			if c.Delta.Content != "" {
				assembled.WriteString(c.Delta.Content)
				chunks++
			}
		}
	}
	if !done {
		t.Error("stream did not end with [DONE]")
	}
	if chunks < 2 {
		t.Errorf("expected incremental chunks, got %d", chunks)
	}
	if !strings.HasPrefix(assembled.String(), "STREAMED") {
		t.Errorf("assembled = %q", assembled.String())
	}
}

func TestGeminiWebNoComposerIsNamed(t *testing.T) {
	requireBrowser(t)
	srv := geminiNoComposer(t)
	defer srv.Close()
	t.Setenv("LAMROUTER_GEMINI_WEB_URL", srv.URL)

	encoded, _ := json.Marshal(map[string]any{
		"model":    "gemini-3.1-pro",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	err := ForwardGeminiWeb(httptest.NewRecorder(), &Request{
		Ctx:    ctx,
		APIKey: "__Secure-1PSID=fixture-session",
		Body:   encoded,
	})
	if err == nil {
		t.Fatal("a page without a composer must fail")
	}
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "sign in again") {
		t.Errorf("the failure is not actionable: %v", err)
	}
}

func TestGeminiWebImageEndToEnd(t *testing.T) {
	requireBrowser(t)
	srv := geminiFixtureImage(t)
	defer srv.Close()
	t.Setenv("LAMROUTER_GEMINI_WEB_URL", srv.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	res, err := GenerateGeminiWebImage(ctx, "__Secure-1PSID=fixture-session", "a green square", "1:1")
	if err != nil {
		t.Fatalf("image generation failed: %v", err)
	}
	if len(res.Bytes) == 0 {
		t.Fatal("no image bytes")
	}
	// PNG magic: the canvas re-encode always produces PNG.
	if len(res.Bytes) < 8 || res.Bytes[1] != 'P' || res.Bytes[2] != 'N' || res.Bytes[3] != 'G' {
		t.Errorf("bytes are not a PNG: % x", res.Bytes[:min(8, len(res.Bytes))])
	}
	if res.Mime != "image/png" {
		t.Errorf("mime = %q", res.Mime)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// TestLiveGeminiWebBlocked opens the real gemini.google.com with a placeholder
// session and reports what Google answers. It spends no generation: without a
// valid cookie there is no account to charge.
//
//	LAMROUTER_LIVE_GEMINI=1 go test ./internal/proxy/executor -run LiveGemini -v
func TestLiveGeminiWebBlocked(t *testing.T) {
	if os.Getenv("LAMROUTER_LIVE_GEMINI") == "" {
		t.Skip("set LAMROUTER_LIVE_GEMINI=1 to open gemini.google.com for real")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	err := ProbeGeminiWeb(ctx, "__Secure-1PSID=placeholder-value-for-live-probe-000000")
	if err == nil {
		t.Fatal("a placeholder cookie opened a chat session")
	}
	t.Logf("probe result: %v", err)
}

// TestGeminiWebAnonymousSessionIsRejected covers the case a Google account that
// was never signed in produces: gemini.google.com serves a working anonymous
// chat, so a page with a composer is not proof of anything.
func TestGeminiWebAnonymousSessionIsRejected(t *testing.T) {
	requireBrowser(t)
	page := `<!doctype html><html><body>
<a href="https://accounts.google.com/ServiceLogin?continue=gemini">Sign in</a>
<div>Sign in to save activity</div>
<div class="ql-editor" contenteditable="true"></div>
</body></html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, page)
	}))
	defer srv.Close()
	t.Setenv("LAMROUTER_GEMINI_WEB_URL", srv.URL)

	encoded, _ := json.Marshal(map[string]any{
		"model":    "gemini-3.1-pro",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	err := ForwardGeminiWeb(httptest.NewRecorder(), &Request{
		Ctx:    ctx,
		APIKey: "__Secure-1PSID=stale",
		Body:   encoded,
	})
	if err == nil {
		t.Fatal("an anonymous session must be rejected")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "signed-out gemini page") {
		t.Errorf("error does not name the anonymous session: %v", err)
	}

	if perr := ProbeGeminiWeb(ctx, "__Secure-1PSID=stale"); perr == nil {
		t.Error("the probe must also reject an anonymous session")
	}
}

// geminiModeFixture reproduces the live model picker: a button whose label shows
// the active mode, and option elements whose data-test-id is build-hashed for
// every entry except Auto. With unlocked=false the page behaves like a signed-out
// visitor: the options render, a click is accepted, and nothing changes.
func geminiModeFixture(t *testing.T, unlocked bool) *httptest.Server {
	t.Helper()
	page := fmt.Sprintf(`<!doctype html><html><body>
<div id="composer-host"><div class="ql-editor" contenteditable="true"></div></div>
<button data-test-id="bard-mode-menu-button">Auto</button>
<div id="menu" hidden></div>
<script>
const unlocked = %t;
const modes = [
  ['h0', 'auto', 'Auto', 'Adapts to your needs'],
  ['', 'hydrogen', 'Everyday help', '4 Hydrogen'],
  ['', 'neon', 'Deeper analysis', '4 Neon'],
  ['', 'carbon', 'Code & complex work', '4 Carbon'],
];
let active = 'auto';
const button = document.querySelector('[data-test-id="bard-mode-menu-button"]');
const menu = document.getElementById('menu');
function render() {
  menu.innerHTML = '';
  for (const [suffix, marker, title, sub] of modes) {
    const el = document.createElement('div');
    el.setAttribute('data-test-id', 'bard-mode-option-' + suffix);
    el.setAttribute('role', 'menuitemradio');
    el.setAttribute('aria-checked', marker === active ? 'true' : 'false');
    el.textContent = title + ' ' + sub;
    el.addEventListener('click', () => {
      if (!unlocked) return;
      active = marker;
      button.textContent = title;
      render();
      menu.hidden = true;
    });
    menu.appendChild(el);
  }
}
button.addEventListener('click', () => { render(); menu.hidden = false; });
</script></body></html>`, unlocked)

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, page)
	}))
}

// TestGeminiSelectModeConfirms proves the switch is verified, not assumed: the
// option has to report itself checked after the click.
func TestGeminiSelectModeConfirms(t *testing.T) {
	requireBrowser(t)
	srv := geminiModeFixture(t, true)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	sess, err := webdriver.Launch(ctx, webdriver.Options{})
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	defer sess.Close()
	if err := sess.Navigate(ctx, srv.URL, 30*time.Second); err != nil {
		t.Fatalf("navigate: %v", err)
	}

	mode, ok := geminiWebResolveMode("gemini-4-hydrogen")
	if !ok {
		t.Fatal("gemini-4-hydrogen must resolve")
	}
	if err := geminiSelectMode(sess, ctx, mode); err != nil {
		t.Fatalf("a selectable mode must confirm: %v", err)
	}

	// Auto is the mode the page already opens to, so it needs no interaction.
	auto, _ := geminiWebResolveMode("auto")
	if err := geminiSelectMode(sess, ctx, auto); err != nil {
		t.Fatalf("auto must be a no-op: %v", err)
	}
}

// TestGeminiSelectModeFailsClosed covers the signed-out page: the option exists
// but never becomes active, so the request must fail with an explanation instead
// of answering under a mode that did not run.
func TestGeminiSelectModeFailsClosed(t *testing.T) {
	requireBrowser(t)
	srv := geminiModeFixture(t, false)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	sess, err := webdriver.Launch(ctx, webdriver.Options{})
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	defer sess.Close()
	if err := sess.Navigate(ctx, srv.URL, 30*time.Second); err != nil {
		t.Fatalf("navigate: %v", err)
	}

	mode, _ := geminiWebResolveMode("gemini-4-neon")
	err = geminiSelectMode(sess, ctx, mode)
	if err == nil {
		t.Fatal("a mode that never became active must fail closed")
	}
	if !strings.Contains(err.Error(), "plan-gated") {
		t.Errorf("failure must name the reason, got %v", err)
	}
	if !strings.Contains(err.Error(), "gemini-4-hydrogen") {
		t.Errorf("failure must name a mode that works instead, got %v", err)
	}
}

// TestGeminiModelIDsMatchPicker locks the catalog ids to the picker entries, so
// a per-version name can never creep back in.
func TestGeminiModelIDsMatchPicker(t *testing.T) {
	got := GeminiWebModelIDs()
	want := []string{"auto", "gemini-4-hydrogen", "gemini-4-neon", "gemini-4-carbon", "gemini-image"}
	if len(got) != len(want) {
		t.Fatalf("ids = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ids = %v, want %v", got, want)
		}
	}
	// The id the previous build advertised still has to resolve, to the mode it
	// always actually used.
	if m, ok := geminiWebResolveMode("gemini-3.1-pro"); !ok || m.ID != "auto" {
		t.Errorf("gemini-3.1-pro must alias auto, got %v ok=%v", m.ID, ok)
	}
}

// The persistent browser profile is the credential, so a connection with no
// stored cookie must still work. Demanding __Secure-1PSID in the connection
// blocked a profile that was signed in, and the only "fix" left was pasting a
// jar, which Google rejects when it is replayed into another profile.
func TestGeminiWebRunsOnProfileWithoutStoredCookie(t *testing.T) {
	requireBrowser(t)
	srv := geminiFixture(t, "PROFILEONLY")
	defer srv.Close()
	t.Setenv("LAMROUTER_GEMINI_WEB_URL", srv.URL)

	encoded, _ := json.Marshal(map[string]any{
		"model":    "gemini-3.1-pro",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	rec := httptest.NewRecorder()
	if err := ForwardGeminiWeb(rec, &Request{Ctx: ctx, APIKey: "", Body: encoded}); err != nil {
		t.Fatalf("a connection with no stored cookie must run on the profile: %v", err)
	}
	if !strings.Contains(rec.Body.String(), "PROFILEONLY") {
		t.Errorf("reply = %q", rec.Body.String())
	}
}

// gemini-image is listed next to the chat modes, so a chat request can name it.
// It used to be rejected against the mode list, which printed a list that
// itself contained "gemini-image" — a self-contradicting message. It has to
// point at the endpoint that serves it instead, before any browser is opened.
func TestGeminiImageOverChatPointsAtImageEndpoint(t *testing.T) {
	encoded, _ := json.Marshal(map[string]any{
		"model":    "gemini-image",
		"messages": []map[string]any{{"role": "user", "content": "draw a cat"}},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	rec := httptest.NewRecorder()
	err := ForwardGeminiWeb(rec, &Request{Ctx: ctx, APIKey: "", Body: encoded})
	if err == nil {
		t.Fatal("gemini-image over chat must be refused")
	}
	var up *proxy.UpstreamError
	if !errors.As(err, &up) {
		t.Fatalf("err = %T %v", err, err)
	}
	if up.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", up.StatusCode)
	}
	body := string(up.Body)
	if !strings.Contains(body, "/v1/images/generations") {
		t.Errorf("the message must name the endpoint that serves it: %s", body)
	}
	if strings.Contains(body, "is not one of the modes") {
		t.Errorf("gemini-image is in the mode id list, so it must not be rejected against it: %s", body)
	}
}

// A cookie connection can legitimately carry no stored credential once the
// browser profile is the sign-in. The connection selector used to skip such a
// connection, which turned "profile is the credential" into "no available
// connections". The selector asks this predicate before it skips.
func TestProfileIsCredentialOnlyForBrowserProfileTransports(t *testing.T) {
	if !ProfileIsCredential("gemini-web") {
		t.Error("gemini-web signs in through the browser profile, so an empty credential must not skip it")
	}
	for _, p := range []string{"deepseek-web", "grok-web", "perplexity-web", "uc-web", "muse-web", "river", ""} {
		if ProfileIsCredential(p) {
			t.Errorf("%q does not run on the shared profile, so it still needs a credential", p)
		}
	}
}

// geminiFixturePrefilledComposer starts with text already in the editor, which
// is what a page that dropped an Enter key leaves behind.
func geminiFixturePrefilledComposer(t *testing.T, reply, leftover string) *httptest.Server {
	t.Helper()
	page := fmt.Sprintf(`<!doctype html><html><body>
<div id="composer-host"><div class="ql-editor" id="composer" contenteditable="true">%s</div></div>
<div id="answers"></div>
<script>
const reply = %q;
const composer = document.getElementById('composer');
composer.addEventListener('keydown', async (e) => {
  if (e.key !== 'Enter') return;
  e.preventDefault();
  const prompt = composer.textContent || '';
  composer.innerText = '';
  const turn = document.createElement('user-query');
  turn.innerText = prompt;
  document.getElementById('answers').appendChild(turn);
  const bubble = document.createElement('model-response');
  document.getElementById('answers').appendChild(bubble);
  bubble.textContent = reply + '|prompt=' + prompt;
});
</script></body></html>`, leftover, reply)

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, page)
	}))
}

// geminiFixtureDropsFirstEnter ignores the first Enter, which real pages do
// while the SPA is still booting.
func geminiFixtureDropsFirstEnter(t *testing.T, reply string) *httptest.Server {
	t.Helper()
	page := fmt.Sprintf(`<!doctype html><html><body>
<div id="composer-host"><div class="ql-editor" id="composer" contenteditable="true"></div></div>
<div id="answers"></div>
<script>
const reply = %q;
let enters = 0;
const composer = document.getElementById('composer');
composer.addEventListener('keydown', (e) => {
  if (e.key !== 'Enter') return;
  e.preventDefault();
  enters += 1;
  if (enters === 1) return;
  const prompt = composer.textContent || '';
  composer.innerText = '';
  const turn = document.createElement('user-query');
  turn.innerText = prompt;
  document.getElementById('answers').appendChild(turn);
  const bubble = document.createElement('model-response');
  document.getElementById('answers').appendChild(bubble);
  bubble.textContent = reply + '|prompt=' + prompt;
});
</script></body></html>`, reply)

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, page)
	}))
}

// A prompt left in the editor by an earlier page must never be sent together
// with the new one: two prompts in one turn makes the site answer the older
// instruction, which returns a plausible but wrong answer instead of an error.
func TestGeminiWebClearsLeftoverComposerText(t *testing.T) {
	requireBrowser(t)
	srv := geminiFixturePrefilledComposer(t, "FRESH", "Reply with exactly: OLD")
	defer srv.Close()
	t.Setenv("LAMROUTER_GEMINI_WEB_URL", srv.URL)

	encoded, _ := json.Marshal(map[string]any{
		"model":    "gemini-3.1-pro",
		"messages": []map[string]any{{"role": "user", "content": "new prompt"}},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	rec := httptest.NewRecorder()
	if err := ForwardGeminiWeb(rec, &Request{Ctx: ctx, APIKey: "__Sec...on", Body: encoded}); err != nil {
		t.Fatalf("chat failed: %v", err)
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Choices) == 0 {
		t.Fatalf("decode: %v (body %s)", err, rec.Body.String())
	}
	content := out.Choices[0].Message.Content
	if strings.Contains(content, "OLD") {
		t.Errorf("the leftover prompt was sent with the new one: %q", content)
	}
	if !strings.Contains(content, "prompt=new prompt") {
		t.Errorf("the new prompt did not arrive alone: %q", content)
	}
}

// A dropped Enter has to be retried. Without the retry the request waits for a
// reply that was never asked for.
func TestGeminiWebRetriesDroppedSubmit(t *testing.T) {
	requireBrowser(t)
	srv := geminiFixtureDropsFirstEnter(t, "RETRIED")
	defer srv.Close()
	t.Setenv("LAMROUTER_GEMINI_WEB_URL", srv.URL)

	encoded, _ := json.Marshal(map[string]any{
		"model":    "gemini-3.1-pro",
		"messages": []map[string]any{{"role": "user", "content": "submit me"}},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	rec := httptest.NewRecorder()
	if err := ForwardGeminiWeb(rec, &Request{Ctx: ctx, APIKey: "__Sec...on", Body: encoded}); err != nil {
		t.Fatalf("chat failed: %v", err)
	}
	if !strings.Contains(rec.Body.String(), "RETRIED") {
		t.Errorf("the second Enter did not submit the prompt: %s", rec.Body.String())
	}
}
