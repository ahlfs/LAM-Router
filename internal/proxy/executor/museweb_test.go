package executor

// Tests for the muse.ai Hatch transport.
//
// The session half runs against a local server that rotates cookies and reports
// a workspace; the chat and media halves run against a local page that
// reproduces the Hatch shell (textarea, send button that turns into a stop
// button, agent bubbles, attachment presentations).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"lamrouter/internal/webdriver"
)

type museFixture struct {
	server *httptest.Server

	mu           sync.Mutex
	sessionCalls int
	wakeCalls    int
	lastCookie   string
	sessionReply string
	sessionCode  int
	reply        string
	mediaKind    string
}

func newMuseFixture(t *testing.T) *museFixture {
	t.Helper()
	f := &museFixture{sessionReply: `{"status":"assigned","vm_id":"vm-1","vm_state":"READY"}`, sessionCode: http.StatusOK}

	page := `<!doctype html><html><body>
<div data-hatch-shell-hydration-state="hydrated">
  <textarea placeholder="Ask anything"></textarea>
  <button aria-label="Send message" id="send">Send</button>
  <input type="file">
</div>
<div id="chat"></div>
<script>
const ta = document.querySelector('textarea');
const send = document.getElementById('send');
send.addEventListener('click', async () => {
  const text = (ta.value || '').trim();
  if (!text) return;
  ta.value = '';
  send.setAttribute('aria-label', 'Stop generating');
  send.dataset.ticks = '0';
  await new Promise((r) => setTimeout(r, 150));
  const bubble = document.createElement('div');
  bubble.className = 'hatch-agent-bubble-bg';
  document.getElementById('chat').appendChild(bubble);
  const kind = window.__mediaKind || '';
  if (kind) {
    const c = document.createElement('canvas');
    c.width = 140; c.height = 140;
    const ctx = c.getContext('2d');
    ctx.fillStyle = '#1144cc'; ctx.fillRect(0, 0, 140, 140);
    const wrap = document.createElement('div');
    wrap.setAttribute('data-testid', 'hatch-chat-attachment-presentation-' + kind);
    if (kind === 'video') {
      const v = document.createElement('video');
      v.src = c.toDataURL('image/png');
      wrap.appendChild(v);
    } else {
      const img = document.createElement('img');
      img.src = c.toDataURL('image/png');
      img.width = 140; img.height = 140;
      wrap.appendChild(img);
    }
    bubble.innerText = "Here's your " + kind;
    document.getElementById('chat').appendChild(wrap);
    send.setAttribute('aria-label', 'Send message');
    return;
  }
  const full = window.__reply || ('echo:' + text);
  for (let i = 0; i < full.length; i++) {
    bubble.textContent = full.slice(0, i + 1);
    await new Promise((r) => setTimeout(r, 40));
  }
  send.setAttribute('aria-label', 'Send message');
});
</script></body></html>`

	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session":
			f.mu.Lock()
			f.sessionCalls++
			f.lastCookie = r.Header.Get("Cookie")
			code, body := f.sessionCode, f.sessionReply
			f.mu.Unlock()
			if code != http.StatusOK {
				w.WriteHeader(code)
				return
			}
			// Rotation: the browser must be seeded with these, not with the
			// values the connection shipped.
			http.SetCookie(w, &http.Cookie{Name: "hatch_gw", Value: "rotated-gw", Path: "/"})
			http.SetCookie(w, &http.Cookie{Name: "hatch_vml", Value: "rotated-vml", Path: "/"})
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, body)
		case "/api/hatch/vm/wake":
			f.mu.Lock()
			f.wakeCalls++
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"ok":true}`)
		case "/thread/new":
			reply, kind := f.reply, f.mediaKind
			injected := page
			if reply != "" {
				injected = strings.Replace(injected, "<script>", "<script>window.__reply = "+jsStringLiteral(reply)+";", 1)
			}
			if kind != "" {
				injected = strings.Replace(injected, "<script>", "<script>window.__mediaKind = "+jsStringLiteral(kind)+";", 1)
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, injected)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.server.Close)
	t.Setenv("LAMROUTER_MUSE_BASE_URL", f.server.URL)
	return f
}

func TestMuseRenewSessionRotatesCookies(t *testing.T) {
	f := newMuseFixture(t)

	header, meta, err := museRenewSession(context.Background(), f.server.Client(), "hatch_sess=session-value-long-enough; hatch_gw=old")
	if err != nil {
		t.Fatalf("renew failed: %v", err)
	}
	if !strings.Contains(header, "hatch_gw=rotated-gw") || !strings.Contains(header, "hatch_vml=rotated-vml") {
		t.Errorf("rotated cookies are missing from %q", header)
	}
	if !strings.Contains(header, "hatch_sess=session-value-long-enough") {
		t.Errorf("the durable cookie was dropped: %q", header)
	}
	if meta["session_status"] != "assigned" {
		t.Errorf("session status = %v", meta["session_status"])
	}
	if f.wakeCalls != 1 {
		t.Errorf("wake calls = %d, want 1", f.wakeCalls)
	}
	if f.sessionCalls != 1 {
		t.Errorf("session calls = %d, want 1", f.sessionCalls)
	}
}

func TestMuseRenewSessionRejectsExpired(t *testing.T) {
	f := newMuseFixture(t)
	f.sessionCode = http.StatusUnauthorized

	_, _, err := museRenewSession(context.Background(), f.server.Client(), "hatch_sess=session-value-long-enough")
	if err == nil {
		t.Fatal("a 401 must fail")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "no longer valid") {
		t.Errorf("error is not actionable: %v", err)
	}
}

func TestMuseRenewSessionNeedsDurableCookie(t *testing.T) {
	f := newMuseFixture(t)
	_, _, err := museRenewSession(context.Background(), f.server.Client(), "hatch_gw=only-gw")
	if err == nil || !strings.Contains(err.Error(), "hatch_sess") {
		t.Errorf("a missing hatch_sess must be named, got %v", err)
	}
	if f.sessionCalls != 0 {
		t.Errorf("no session call should happen without a durable cookie, got %d", f.sessionCalls)
	}
}

func TestMuseFlattenMessages(t *testing.T) {
	single := []any{map[string]any{"role": "user", "content": "hello there"}}
	text, images := museFlattenMessages(single)
	if text != "hello there" || len(images) != 0 {
		t.Errorf("single turn: text %q images %v", text, images)
	}

	multi := []any{
		map[string]any{"role": "system", "content": "be brief"},
		map[string]any{"role": "user", "content": "first"},
		map[string]any{"role": "assistant", "content": "reply"},
		map[string]any{"role": "user", "content": "second"},
	}
	text, _ = museFlattenMessages(multi)
	for _, want := range []string{"[System]\nbe brief", "[User]\nfirst", "[Assistant]\nreply", "[Instruction]"} {
		if !strings.Contains(text, want) {
			t.Errorf("prompt is missing %q:\n%s", want, text)
		}
	}

	withImage := []any{map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "text", "text": "what is this"},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAA"}},
	}}}
	text, images = museFlattenMessages(withImage)
	if text != "what is this" || len(images) != 1 {
		t.Errorf("image turn: text %q images %v", text, images)
	}
}

func TestMusePickMediaURL(t *testing.T) {
	// A blob URL and an .mp4 both score 3; the earlier one wins, matching
	// upstream's stable sort.
	links := []string{"https://muse.ai/thread/new", "https://cdn.example/clip.mp4?sig=1", "blob:https://muse.ai/abc"}
	if got := musePickMediaURL(links, "video"); !strings.Contains(got, ".mp4") {
		t.Errorf("the mp4 link should win for video, got %q", got)
	}
	if got := musePickMediaURL([]string{"blob:https://muse.ai/abc"}, "video"); !strings.HasPrefix(got, "blob:") {
		t.Errorf("a lone blob must be picked, got %q", got)
	}
	if got := musePickMediaURL([]string{"https://x/y.png", "https://z/media/1"}, "image"); !strings.HasSuffix(got, "y.png") {
		t.Errorf("extension match should win for image, got %q", got)
	}
	if got := musePickMediaURL([]string{"https://x/plain"}, "image"); got != "" {
		t.Errorf("unrelated link must not be picked, got %q", got)
	}
}

func TestMuseWebRejections(t *testing.T) {
	// Point at a dead local port: a rejection must happen before any network
	// call, and nothing here may reach the real muse.ai.
	t.Setenv("LAMROUTER_MUSE_BASE_URL", "http://127.0.0.1:1")

	post := func(body map[string]any) error {
		encoded, _ := json.Marshal(body)
		return ForwardMuseWeb(httptest.NewRecorder(), &Request{
			Ctx:    context.Background(),
			APIKey: "hatch_sess=session-value-long-enough",
			Body:   encoded,
		})
	}
	base := func() map[string]any {
		return map[string]any{
			"model":    "muse-chat",
			"messages": []map[string]any{{"role": "user", "content": "hi"}},
		}
	}

	tools := base()
	tools["tools"] = []map[string]any{{"type": "function", "function": map[string]any{"name": "f"}}}
	if err := post(tools); err == nil || !strings.Contains(err.Error(), "tool") {
		t.Errorf("tools must be rejected, got %v", err)
	}

	noUser := map[string]any{"model": "muse-chat", "messages": []map[string]any{{"role": "system", "content": "x"}}}
	if err := post(noUser); err == nil || !strings.Contains(err.Error(), "no user message") {
		t.Errorf("a system-only request must be rejected, got %v", err)
	}
}

func TestMuseWebChatEndToEnd(t *testing.T) {
	if os.Getenv("LAMROUTER_BROWSER_TESTS") == "0" || webdriver.BrowserPath() == "" {
		t.Skip("no Chromium binary found")
	}
	f := newMuseFixture(t)
	f.reply = "HATCH ANSWER"

	encoded, _ := json.Marshal(map[string]any{
		"model":    "muse-chat",
		"messages": []map[string]any{{"role": "user", "content": "say hi"}},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	rec := httptest.NewRecorder()
	if err := ForwardMuseWeb(rec, &Request{
		Ctx:    ctx,
		Client: f.server.Client(),
		APIKey: "hatch_sess=session-value-long-enough; hatch_gw=old",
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
	if len(out.Choices) == 0 || out.Choices[0].Message.Content != "HATCH ANSWER" {
		t.Fatalf("content = %+v (body %s)", out.Choices, rec.Body.String())
	}
	if f.sessionCalls != 1 || f.wakeCalls != 1 {
		t.Errorf("session calls = %d wake calls = %d", f.sessionCalls, f.wakeCalls)
	}
	// The renewal must happen before the page opens, and the browser must be
	// seeded with the rotated jar, not the connection's stale values.
	if !strings.Contains(f.lastCookie, "hatch_gw=old") {
		t.Errorf("the session call did not carry the connection cookie: %q", f.lastCookie)
	}
}

func TestMuseWebMediaEndToEnd(t *testing.T) {
	if os.Getenv("LAMROUTER_BROWSER_TESTS") == "0" || webdriver.BrowserPath() == "" {
		t.Skip("no Chromium binary found")
	}
	f := newMuseFixture(t)
	f.mediaKind = "image"

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	res, err := GenerateMuseWebMedia(ctx, f.server.Client(), "hatch_sess=session-value-long-enough", MuseMediaRequest{
		Prompt: "a blue square",
		Kind:   "image",
		Size:   "1:1",
	})
	if err != nil {
		t.Fatalf("media generation failed: %v", err)
	}
	if len(res.Bytes) == 0 {
		t.Fatal("no image bytes")
	}
	if res.Width != 140 || res.Height != 140 {
		t.Errorf("dimensions = %dx%d", res.Width, res.Height)
	}
}
