package executor

// Muse Web (muse.ai Hatch) browser-cookie transport.
//
// Two halves, in this order:
//   - Session renewal is plain HTTP. /api/session rotates the short-lived
//     cookies via Set-Cookie and tells the router which cloud workspace the
//     account owns, which is woken so the first turn is not spent waiting.
//   - The turn itself is a browser. The Hatch agent runs inside a VM and streams
//     into its own bubble, so the reply and any generated asset are read out of
//     the DOM.
//
// Ported from 9router open-sse/executors/muse-web.js (v0.5.123). Tool calling is
// not ported: the agent ignores prompt-level tool contracts outright, so those
// requests are rejected instead of answered around.

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"lamrouter/internal/proxy"
	"lamrouter/internal/webdriver"
)

const (
	museHostDefault = "https://muse.ai"
	museUserAgent   = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36"

	// hatch_sess is the only long-lived cookie; the rest rotate.
	museSessionCookie = "hatch_sess"

	musePageReadyTimeout = 45 * time.Second
	museChatTimeout      = 300 * time.Second
	museFirstToken       = 45 * time.Second
	museStallAfter       = 15 * time.Second
	musePollInterval     = 500 * time.Millisecond
	museStablePolls      = 4
	museStableForce      = 12

	museImageTimeout  = 240 * time.Second
	museVideoTimeout  = 600 * time.Second
	museMaxChatImages = 8
)

var museSessionCookies = []string{"hatch_sess", "hatch_gw", "hatch_vml", "hatch_native_auth_device"}

func museBase() string {
	if v := strings.TrimSpace(os.Getenv("LAMROUTER_MUSE_BASE_URL")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return museHostDefault
}

func museThreadURL() string  { return museBase() + "/thread/new" }
func museSessionURL() string { return museBase() + "/api/session" }
func museWakeURL() string    { return museBase() + "/api/hatch/vm/wake" }

// ---- cookies ----

func museParseJar(header string) map[string]string {
	jar := map[string]string{}
	for _, part := range strings.Split(header, ";") {
		eq := strings.Index(part, "=")
		if eq <= 0 {
			continue
		}
		name := strings.TrimSpace(part[:eq])
		value := strings.TrimSpace(part[eq+1:])
		if name == "" || value == "" {
			continue
		}
		switch strings.ToLower(name) {
		case "path", "domain", "expires", "max-age", "secure", "httponly", "samesite":
			continue
		}
		jar[name] = value
	}
	return jar
}

func museJarHeader(jar map[string]string) string {
	parts := make([]string, 0, len(jar))
	for name, value := range jar {
		if value != "" {
			parts = append(parts, name+"="+value)
		}
	}
	return strings.Join(parts, "; ")
}

// museMissingCookies lists the session cookies the blob does not carry.
func museMissingCookies(jar map[string]string) []string {
	missing := make([]string, 0, len(museSessionCookies))
	for _, name := range museSessionCookies {
		if _, ok := jar[name]; !ok {
			missing = append(missing, name)
		}
	}
	return missing
}

// museRenewSession rotates the short-lived cookies and wakes the workspace.
// muse.ai hands back a fresh jar on every call, so the header returned here — not
// the one in the connection — is what the browser must be seeded with.
func museRenewSession(ctx context.Context, client *http.Client, raw string) (string, map[string]any, error) {
	if client == nil {
		client = http.DefaultClient
	}
	jar := museParseJar(raw)
	if jar[museSessionCookie] == "" {
		return "", nil, fmt.Errorf("muse-web: the connection has no %s cookie — sign in through browser login", museSessionCookie)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, museSessionURL(), nil)
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("User-Agent", museUserAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Origin", museBase())
	req.Header.Set("Referer", museThreadURL())
	req.Header.Set("Cookie", museJarHeader(jar))

	resp, err := client.Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("muse-web: the session endpoint is unreachable: %w", err)
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return "", nil, fmt.Errorf("muse-web: muse.ai rejected the session (HTTP %d) — the cookies are no longer valid, sign in again", resp.StatusCode)
	case resp.StatusCode >= 400:
		return "", nil, fmt.Errorf("muse-web: the session endpoint returned HTTP %d", resp.StatusCode)
	}

	// Rotation: every Set-Cookie line replaces the value in the jar.
	for _, line := range resp.Header.Values("Set-Cookie") {
		pair := strings.SplitN(line, ";", 2)[0]
		eq := strings.Index(pair, "=")
		if eq <= 0 {
			continue
		}
		name := strings.TrimSpace(pair[:eq])
		value := strings.TrimSpace(pair[eq+1:])
		if name != "" && value != "" {
			jar[name] = value
		}
	}

	meta := map[string]any{}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		var body struct {
			Status  string `json:"status"`
			VMID    string `json:"vm_id"`
			VMState string `json:"vm_state"`
		}
		if raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20)); len(raw) > 0 {
			if json.Unmarshal(raw, &body) == nil {
				meta["session_status"] = body.Status
				meta["vm_id"] = body.VMID
				meta["vm_state"] = body.VMState
			}
		}
	}

	// Wake the workspace so the first turn does not spend its budget on a cold
	// start. A failure here is not fatal: the page can still open.
	if vmid, _ := meta["vm_id"].(string); vmid != "" && meta["vm_state"] != "DISABLED" {
		wakeBody, _ := json.Marshal(map[string]any{
			"vm_id":              vmid,
			"retry_count":        0,
			"connect_attempt_id": museUUID(),
		})
		wakeReq, werr := http.NewRequestWithContext(ctx, http.MethodPost, museWakeURL(), strings.NewReader(string(wakeBody)))
		if werr == nil {
			wakeReq.Header.Set("User-Agent", museUserAgent)
			wakeReq.Header.Set("Content-Type", "application/json")
			wakeReq.Header.Set("Origin", museBase())
			wakeReq.Header.Set("Referer", museThreadURL())
			wakeReq.Header.Set("Cookie", museJarHeader(jar))
			if wakeResp, werr := client.Do(wakeReq); werr == nil {
				meta["vm_wake_ok"] = wakeResp.StatusCode == http.StatusOK
				_ = wakeResp.Body.Close()
			}
		}
	}

	return museJarHeader(jar), meta, nil
}

func museUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hex.EncodeToString(b[0:4]), hex.EncodeToString(b[4:6]), hex.EncodeToString(b[6:8]),
		hex.EncodeToString(b[8:10]), hex.EncodeToString(b[10:16]))
}

// ---- prompt flattening ----

// museFlattenMessages renders the message list into the single prompt the page
// accepts, and collects image parts separately so they can be attached as files.
func museFlattenMessages(messages []any) (string, []string) {
	labels := map[string]string{
		"system": "System", "developer": "System", "user": "User",
		"assistant": "Assistant", "tool": "Tool",
	}
	type turn struct {
		Role string
		Text string
	}
	turns := make([]turn, 0, len(messages))
	images := make([]string, 0, 2)

	for _, raw := range messages {
		msg, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role := fmt.Sprint(msg["role"])
		if role == "" {
			role = "user"
		}
		var text string
		switch content := msg["content"].(type) {
		case string:
			text = content
		case []any:
			parts := make([]string, 0, len(content))
			for _, item := range content {
				part, ok := item.(map[string]any)
				if !ok {
					continue
				}
				switch fmt.Sprint(part["type"]) {
				case "text", "input_text", "output_text":
					if s, ok := part["text"].(string); ok && s != "" {
						parts = append(parts, s)
					}
				case "image_url", "input_image":
					ref := ""
					switch v := part["image_url"].(type) {
					case string:
						ref = v
					case map[string]any:
						ref, _ = v["url"].(string)
					}
					if ref != "" {
						images = append(images, ref)
					}
				}
			}
			text = strings.Join(parts, "\n")
		}
		text = strings.TrimSpace(text)
		if text != "" {
			turns = append(turns, turn{Role: role, Text: text})
		}
	}

	if len(turns) == 0 {
		return "", images
	}
	if len(turns) == 1 && turns[0].Role == "user" {
		return turns[0].Text, images
	}
	blocks := make([]string, 0, len(turns)+1)
	for _, t := range turns {
		label := labels[t.Role]
		if label == "" {
			label = t.Role
		}
		blocks = append(blocks, "["+label+"]\n"+t.Text)
	}
	blocks = append(blocks, "[Instruction]\nContinue the conversation above and reply as the Assistant to the last User message. Output only the reply.")
	return strings.Join(blocks, "\n\n"), images
}

// ---- page scripts ----

const (
	museInputSelector      = "textarea"
	museAgentBubble        = `div[class*="hatch-agent-bubble-bg"]`
	museAttachmentSelector = `[data-testid^="hatch-chat-attachment-presentation-"]`
	museStopButton         = `button[aria-label*="Stop" i]`
	museApprovalCard       = `[data-testid="hatch-inline-approval-card"]`
	museFileInput          = `input[type="file"]`
)

var (
	museLoginHints = []string{"log in", "sign in", "create an account", "use another account"}
	museQuotaHints = []string{"out of credits", "usage limit", "limit reached", "token limit"}
	museStallHints = []string{"Still sending", "Connecting..."}
)

var musePageStateScript = fmt.Sprintf(`(() => {
  const body = document.body ? document.body.innerText : '';
  const hydration = document.querySelector('[data-hatch-shell-hydration-state]');
  return {
    ready: document.readyState === 'complete' && !!document.querySelector(%q)
           && (!hydration || hydration.getAttribute('data-hatch-shell-hydration-state') === 'hydrated')
           && !body.includes('Connecting...'),
    hasInput: !!document.querySelector(%q),
    path: location.pathname,
    head: body.slice(0, 800),
  };
})()`, museInputSelector, museInputSelector)

var museChatStateScript = fmt.Sprintf(`(() => {
  const bubbles = [...document.querySelectorAll(%q)];
  const last = bubbles.length ? (bubbles[bubbles.length - 1].innerText || '').trim() : '';
  const atts = [...document.querySelectorAll(%q)].map((a) => {
    const v = a.querySelector('video'), i = a.querySelector('img');
    const m = v || i;
    return {
      tid: a.getAttribute('data-testid') || '',
      kind: v ? 'video' : (i ? 'image' : 'unknown'),
      src: m ? (m.currentSrc || m.src || '') : '',
      w: m ? (m.videoWidth || m.naturalWidth || 0) : 0,
      h: m ? (m.videoHeight || m.naturalHeight || 0) : 0,
    };
  });
  return {
    agentCount: bubbles.length,
    lastText: last,
    generating: !!document.querySelector(%q),
    approval: !!document.querySelector(%q),
    attachments: atts,
    tail: document.body ? document.body.innerText.slice(-600) : '',
  };
})()`, museAgentBubble, museAttachmentSelector, museStopButton, museApprovalCard)

var museDenyApprovalsScript = fmt.Sprintf(`(() => {
  const denied = [];
  for (const card of document.querySelectorAll(%q)) {
    const btn = [...card.querySelectorAll('button,[role=button]')]
      .find((b) => /^(deny|decline|reject|don.t allow)$/i.test((b.innerText || '').trim()));
    if (btn && !btn.disabled) { btn.click(); denied.push('denied'); }
  }
  return denied;
})()`, museApprovalCard)

var museLastBubbleMediaScript = fmt.Sprintf(`(() => {
  const bubbles = [...document.querySelectorAll(%q)];
  const b = bubbles.length ? bubbles[bubbles.length - 1] : null;
  if (!b) return { links: [] };
  const urls = [];
  const push = (u) => { if (u && !urls.includes(u)) urls.push(u); };
  b.querySelectorAll('video, source').forEach((m) => push(m.currentSrc || m.src || ''));
  b.querySelectorAll('a[href]').forEach((a) => push(a.href || ''));
  b.querySelectorAll('img').forEach((m) => push(m.currentSrc || m.src || ''));
  const re = /https?:\/\/[^\s)<>"']+/g;
  let mm; while ((mm = re.exec(b.innerText || ''))) push(mm[0]);
  return { links: urls };
})()`, museAgentBubble)

var museClickSendScript = fmt.Sprintf(`(() => {
  const btn = [...document.querySelectorAll('button,[role=button]')]
    .filter((b) => b.offsetParent !== null)
    .find((b) => /send|发送/i.test((b.getAttribute('aria-label') || '') + ' ' + (b.getAttribute('data-testid') || '')));
  if (!btn) return 'missing';
  if (btn.disabled) return 'disabled';
  btn.click();
  return 'clicked';
})()`)

var museInputEmptyScript = fmt.Sprintf(`!(document.querySelector(%q) || { value: '' }).value`, museInputSelector)

// museFillInputScript sets the textarea value through the native setter so the
// framework's own onChange runs; assigning `.value` directly would be ignored.
func museFillInputScript(text string) string {
	return fmt.Sprintf(`(() => {
  const ta = document.querySelector(%q);
  if (!ta) return { ok: false, err: 'no-input' };
  ta.focus();
  const setter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set;
  setter.call(ta, %s);
  ta.dispatchEvent(new Event('input', { bubbles: true }));
  return { ok: true, len: ta.value.length };
})()`, museInputSelector, jsStringLiteral(text))
}

func museAttachFileScript(b64, mime, filename string) string {
	return fmt.Sprintf(`(() => {
  try {
    const input = document.querySelector(%q);
    if (!input) return { ok: false, err: 'no-file-input' };
    const bin = atob(%s);
    const bytes = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
    const dt = new DataTransfer();
    dt.items.add(new File([bytes], %s, { type: %s }));
    input.files = dt.files;
    input.dispatchEvent(new Event('change', { bubbles: true }));
    return { ok: true };
  } catch (e) { return { ok: false, err: String(e) }; }
})()`, museFileInput, jsStringLiteral(b64), jsStringLiteral(filename), jsStringLiteral(mime))
}

func jsStringLiteral(s string) string {
	encoded, _ := json.Marshal(s)
	return string(encoded)
}

// ---- page state ----

type museAttachment struct {
	Tid  string `json:"tid"`
	Kind string `json:"kind"`
	Src  string `json:"src"`
	W    int    `json:"w"`
	H    int    `json:"h"`
}

type museChatState struct {
	AgentCount  int              `json:"agentCount"`
	LastText    string           `json:"lastText"`
	Generating  bool             `json:"generating"`
	Approval    bool             `json:"approval"`
	Attachments []museAttachment `json:"attachments"`
	Tail        string           `json:"tail"`
}

type museThread struct {
	sess  *webdriver.Session
	state museChatState
}

// museOpenThread renews the session, opens a fresh thread in a browser, and
// returns once the page can accept a prompt.
func museOpenThread(ctx context.Context, client *http.Client, credential string) (*museThread, error) {
	renewed, _, err := museRenewSession(ctx, client, credential)
	if err != nil {
		return nil, err
	}

	sess, err := webdriver.Launch(ctx, webdriver.Options{UserAgent: museUserAgent})
	if err != nil {
		return nil, err
	}
	cookies := webdriver.ParseCookieHeader(renewed, ".muse.ai")
	for i := range cookies {
		cookies[i].Secure = true
	}
	if err := sess.SeedCookies(cookies); err != nil {
		sess.Close()
		return nil, err
	}
	if err := sess.Navigate(ctx, museThreadURL(), musePageReadyTimeout); err != nil {
		sess.Close()
		return nil, err
	}

	deadline := time.Now().Add(musePageReadyTimeout)
	var lastState struct {
		Ready    bool   `json:"ready"`
		Head     string `json:"head"`
		HasInput bool   `json:"hasInput"`
	}
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			sess.Close()
			return nil, fmt.Errorf("muse-web: request cancelled")
		}
		sess.Sleep(ctx, 250*time.Millisecond)
		if err := sess.EvalInto(ctx, musePageStateScript, &lastState); err != nil {
			continue
		}
		if lastState.Ready {
			state := museReadState(sess, ctx)
			return &museThread{sess: sess, state: state}, nil
		}
	}
	sess.Close()
	low := strings.ToLower(lastState.Head)
	for _, hint := range museLoginHints {
		if strings.Contains(low, hint) {
			return nil, fmt.Errorf("muse-web: muse.ai redirected to sign-in — the cookies are no longer valid, sign in again through browser login")
		}
	}
	return nil, fmt.Errorf("muse-web: the thread page did not become ready within %s", musePageReadyTimeout)
}

func museReadState(sess *webdriver.Session, ctx context.Context) museChatState {
	var state museChatState
	if err := sess.EvalInto(ctx, museChatStateScript, &state); err != nil {
		return museChatState{}
	}
	// A pending approval card stalls the agent for minutes; nobody is there to
	// answer it, so it is denied and the agent continues without the action.
	if state.Approval {
		_, _ = sess.EvalRaw(ctx, museDenyApprovalsScript, 10*time.Second)
	}
	return state
}

// museCheckQuota turns a finished refusal into a quota error.
func museCheckQuota(state museChatState) error {
	if state.Generating {
		return nil
	}
	low := strings.ToLower(state.LastText)
	for _, hint := range museQuotaHints {
		if strings.Contains(low, hint) {
			return fmt.Errorf("muse-web: muse.ai reports the account is out of quota (\"%s\")", hint)
		}
	}
	return nil
}

func museSendPrompt(sess *webdriver.Session, ctx context.Context, prompt string) error {
	var fill struct {
		OK  bool   `json:"ok"`
		Err string `json:"err"`
	}
	if err := sess.EvalInto(ctx, museFillInputScript(prompt), &fill); err != nil {
		return fmt.Errorf("muse-web: could not fill the chat input: %w", err)
	}
	if !fill.OK {
		return fmt.Errorf("muse-web: could not fill the chat input: %s", fill.Err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var result string
		if err := sess.EvalInto(ctx, museClickSendScript, &result); err == nil && result == "clicked" {
			return nil
		}
		sess.Sleep(ctx, 100*time.Millisecond)
	}
	// No usable send button: fall back to Enter, then verify the box cleared.
	if err := sess.PressEnter(); err != nil {
		return fmt.Errorf("muse-web: could not submit the prompt: %w", err)
	}
	sess.Sleep(ctx, 500*time.Millisecond)
	var empty bool
	if err := sess.EvalInto(ctx, museInputEmptyScript, &empty); err == nil && !empty {
		return fmt.Errorf("muse-web: the send button was not found and Enter did not submit")
	}
	return nil
}

// musePollChat polls the agent bubble and emits text deltas until the reply
// stops growing.
func musePollChat(sess *webdriver.Session, ctx context.Context, base museChatState, onDelta func(string)) (string, error) {
	started := time.Now()
	emitted := ""
	last := ""
	stable := 0
	gotFirst := false

	for {
		if ctx.Err() != nil {
			return emitted, fmt.Errorf("muse-web: request cancelled")
		}
		elapsed := time.Since(started)
		if elapsed > museChatTimeout {
			return emitted, fmt.Errorf("muse-web: the assistant reply timed out")
		}
		if !gotFirst && elapsed > museFirstToken {
			return emitted, fmt.Errorf("muse-web: no reply text appeared within %s — the account may be out of quota, or the workspace is stuck", museFirstToken)
		}
		sess.Sleep(ctx, musePollInterval)

		state := museReadState(sess, ctx)
		if err := museCheckQuota(state); err != nil {
			return emitted, err
		}
		text := state.LastText
		isNew := state.AgentCount > base.AgentCount || (text != "" && text != base.LastText)
		if !isNew || text == "" {
			if elapsed > museStallAfter {
				for _, hint := range museStallHints {
					if strings.Contains(state.Tail, hint) {
						return emitted, fmt.Errorf("muse-web: the workspace is stuck connecting")
					}
				}
			}
			continue
		}
		gotFirst = true
		if text != last {
			if strings.HasPrefix(text, emitted) {
				if delta := text[len(emitted):]; delta != "" {
					emitted = text
					if onDelta != nil {
						onDelta(delta)
					}
				}
			} else if onDelta != nil {
				emitted = text
				onDelta(text)
			} else {
				emitted = text
			}
			last = text
			stable = 0
		} else {
			stable++
			if (!state.Generating && stable >= museStablePolls) || stable >= museStableForce {
				return emitted, nil
			}
		}
	}
}

// ---- media ----

var (
	museVideoExt   = []string{".mp4", ".webm", ".mov", ".m4v"}
	museImageExt   = []string{".png", ".jpg", ".jpeg", ".webp", ".gif", ".avif"}
	museMediaHosts = []string{
		"videodelivery.net", "cloudflarestream.com", "cloudflarestorage.com",
		"amazonaws.com", "storage.googleapis.com", "blob.core.windows.net",
		"musecdn", "cdn.muse", "muse-cdn",
	}
	museMediaPaths = []string{"/media/", "/download", "/dl/", "/video", "/attachment", "/files/"}
)

func musePickMediaURL(links []string, kind string) string {
	exts := museImageExt
	if kind == "video" {
		exts = museVideoExt
	}
	score := func(u string) int {
		low := strings.ToLower(u)
		path := strings.SplitN(strings.SplitN(low, "?", 2)[0], "#", 2)[0]
		if strings.HasPrefix(low, "blob:") {
			return 3
		}
		for _, e := range exts {
			if strings.HasSuffix(path, e) {
				return 3
			}
		}
		for _, h := range museMediaHosts {
			if strings.Contains(low, h) {
				return 2
			}
		}
		for _, p := range museMediaPaths {
			if strings.Contains(low, p) {
				return 1
			}
		}
		return 0
	}
	best, bestScore := "", 0
	for _, link := range links {
		if link == "" || strings.HasPrefix(link, "mailto:") || strings.HasPrefix(link, "javascript:") {
			continue
		}
		if s := score(link); s > bestScore {
			best, bestScore = link, s
		}
	}
	return best
}

// museWaitMedia waits for the generated asset to land as an inline attachment,
// falling back to asking the agent to attach it, then to a link in the bubble.
func museWaitMedia(sess *webdriver.Session, ctx context.Context, base museChatState, kind string, timeout time.Duration) (museAttachment, error) {
	grace := 8 * time.Second
	if kind == "video" {
		grace = 90 * time.Second
	}
	started := time.Now()
	var textDoneAt time.Time
	busy := false
	askedToAttach := false

	for {
		elapsed := time.Since(started)
		if elapsed >= timeout && !(busy && elapsed < timeout*5/2) {
			break
		}
		if ctx.Err() != nil {
			return museAttachment{}, fmt.Errorf("muse-web: request cancelled")
		}
		sess.Sleep(ctx, 600*time.Millisecond)

		state := museReadState(sess, ctx)
		if err := museCheckQuota(state); err != nil {
			return museAttachment{}, err
		}

		var fresh []museAttachment
		if len(state.Attachments) > len(base.Attachments) {
			fresh = state.Attachments[len(base.Attachments):]
		}
		for i := len(fresh) - 1; i >= 0; i-- {
			if fresh[i].Src != "" && fresh[i].Kind == kind {
				return fresh[i], nil
			}
		}
		busy = state.Generating
		pending := false
		for _, a := range fresh {
			if strings.Contains(a.Tid, kind) {
				pending = true
			}
		}
		if pending {
			textDoneAt = time.Time{}
			continue
		}
		if state.AgentCount > base.AgentCount && state.LastText != "" && !state.Generating {
			if textDoneAt.IsZero() {
				textDoneAt = time.Now()
			} else if time.Since(textDoneAt) >= grace {
				if !askedToAttach {
					nudge := "Please attach the final " + kind + " file here in the chat, as a single attachment."
					if err := museSendPrompt(sess, ctx, nudge); err != nil {
						return museAttachment{}, err
					}
					askedToAttach = true
					textDoneAt = time.Time{}
					base = state
					continue
				}
				var probe struct {
					Links []string `json:"links"`
				}
				_ = sess.EvalInto(ctx, museLastBubbleMediaScript, &probe)
				if url := musePickMediaURL(probe.Links, kind); url != "" {
					return museAttachment{Src: url, Kind: kind}, nil
				}
				return museAttachment{}, fmt.Errorf("muse-web: the agent replied with text only: %s", firstLine(state.LastText, 200))
			}
		} else {
			textDoneAt = time.Time{}
		}
	}
	return museAttachment{}, fmt.Errorf("muse-web: %s generation timed out after %s", kind, timeout)
}

func firstLine(s string, limit int) string {
	s = strings.TrimSpace(strings.SplitN(s, "\n", 2)[0])
	if len(s) > limit {
		return s[:limit]
	}
	return s
}

// ---- chat ----

func museChunk(id, model string, created int64, delta map[string]any, finish any) string {
	chunk := map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"delta":         delta,
			"finish_reason": finish,
			"logprobs":      nil,
		}},
	}
	encoded, err := json.Marshal(chunk)
	if err != nil {
		return ""
	}
	return "data: " + string(encoded) + "\n\n"
}

// ForwardMuseWeb serves /v1/chat/completions for muse-web.
func ForwardMuseWeb(w http.ResponseWriter, req *Request) error {
	ctx := req.Ctx
	if ctx == nil {
		ctx = context.Background()
	}

	var body struct {
		Model     string `json:"model"`
		Messages  []any  `json:"messages"`
		Tools     []any  `json:"tools"`
		Functions []any  `json:"functions"`
	}
	if err := json.Unmarshal(req.Body, &body); err != nil {
		return museBadRequest("muse-web: invalid JSON body")
	}
	if len(body.Tools) > 0 {
		return museBadRequest("muse-web: OpenAI function tools are not supported — the muse.ai agent uses only its own built-in tools")
	}
	if len(body.Functions) > 0 {
		return museBadRequest("muse-web: legacy function tools are not supported by this transport")
	}

	// A system-only request renders a prompt, but there is no ask in it. Sending
	// it would spend a multi-minute agent turn on nothing, so it is rejected.
	hasUserMessage := false
	for _, raw := range body.Messages {
		msg, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if fmt.Sprint(msg["role"]) != "user" {
			continue
		}
		if strings.TrimSpace(grokContentText(msg["content"])) != "" {
			hasUserMessage = true
			break
		}
	}
	if !hasUserMessage {
		return museBadRequest("muse-web: no user message to send")
	}

	prompt, images := museFlattenMessages(body.Messages)
	if strings.TrimSpace(prompt) == "" {
		return museBadRequest("muse-web: no user message to send")
	}

	model := strings.TrimSpace(body.Model)
	if model == "" {
		model = strings.TrimSpace(req.ModelName)
	}
	if model == "" {
		model = "muse-chat"
	}

	client := req.Client
	if client == nil {
		client = http.DefaultClient
	}

	thread, err := museOpenThread(ctx, client, req.APIKey)
	if err != nil {
		return museUpstreamFailure(err)
	}
	defer thread.sess.Close()

	if len(images) > 0 {
		if err := museAttachImages(ctx, thread.sess, client, images); err != nil {
			return museUpstreamFailure(err)
		}
	}
	if err := museSendPrompt(thread.sess, ctx, prompt); err != nil {
		return museUpstreamFailure(err)
	}

	created := time.Now().Unix()
	chunkID := "chatcmpl-muw-" + dsRandomHex(6)

	if !req.IsStream {
		text, werr := musePollChat(thread.sess, ctx, thread.state, nil)
		if werr != nil {
			return museUpstreamFailure(werr)
		}
		if strings.TrimSpace(text) == "" {
			return &proxy.UpstreamError{StatusCode: http.StatusBadGateway, Body: []byte(`{"error":{"message":"muse-web: the agent produced no reply text","type":"upstream_error"}}`)}
		}
		out := map[string]any{
			"id":      chunkID,
			"object":  "chat.completion",
			"created": created,
			"model":   model,
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": text},
				"finish_reason": "stop",
				"logprobs":      nil,
			}},
			"usage": map[string]any{
				"prompt_tokens":     len(prompt) / 4,
				"completion_tokens": len(text) / 4,
				"total_tokens":      (len(prompt) + len(text)) / 4,
			},
		}
		encoded, _ := json.Marshal(out)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(encoded)
		return nil
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	_, _ = io.WriteString(w, museChunk(chunkID, model, created, map[string]any{"role": "assistant"}, nil))
	if flusher != nil {
		flusher.Flush()
	}

	_, werr := musePollChat(thread.sess, ctx, thread.state, func(delta string) {
		_, _ = io.WriteString(w, museChunk(chunkID, model, created, map[string]any{"content": delta}, nil))
		if flusher != nil {
			flusher.Flush()
		}
	})
	if werr != nil {
		encodedErr, _ := json.Marshal(map[string]any{"error": map[string]any{"message": werr.Error(), "type": "upstream_error"}})
		_, _ = io.WriteString(w, "data: "+string(encodedErr)+"\n\n")
	}
	_, _ = io.WriteString(w, museChunk(chunkID, model, created, map[string]any{}, "stop"))
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
	return nil
}

// museAttachImages loads the caller's image references and attaches them as
// files. A reference that resolves to nothing is a hard error: sending a
// text-only prompt would burn a multi-minute generation on "which image?".
func museAttachImages(ctx context.Context, sess *webdriver.Session, client *http.Client, refs []string) error {
	attached, failed := 0, 0
	for i, ref := range refs {
		if i >= museMaxChatImages {
			break
		}
		b64, mime, err := museResolveImage(ctx, client, ref)
		if err != nil {
			failed++
			continue
		}
		ext := "png"
		if parts := strings.SplitN(mime, "/", 2); len(parts) == 2 && parts[1] != "" {
			ext = strings.ReplaceAll(parts[1], "jpeg", "jpg")
		}
		var res struct {
			OK  bool   `json:"ok"`
			Err string `json:"err"`
		}
		if err := sess.EvalInto(ctx, museAttachFileScript(b64, mime, fmt.Sprintf("input_%d.%s", i, ext)), &res); err != nil || !res.OK {
			return fmt.Errorf("muse-web: failed to attach an image: %s", res.Err)
		}
		attached++
	}
	if attached == 0 && failed > 0 {
		return fmt.Errorf("muse-web: could not download any input image (%d failed — check the URLs)", failed)
	}
	if attached > 0 {
		sess.Sleep(ctx, time.Second)
	}
	return nil
}

// museResolveImage turns a data: URL or an http(s) URL into base64 bytes.
func museResolveImage(ctx context.Context, client *http.Client, ref string) (string, string, error) {
	if strings.HasPrefix(ref, "data:") {
		comma := strings.Index(ref, ",")
		if comma < 0 {
			return "", "", fmt.Errorf("malformed data URL")
		}
		header := ref[:comma]
		mime := "image/png"
		if i := strings.Index(header, ":"); i >= 0 {
			if j := strings.Index(header[i+1:], ";"); j >= 0 {
				mime = header[i+1 : i+1+j]
			}
		}
		return ref[comma+1:], mime, nil
	}
	if !strings.HasPrefix(ref, "http") {
		return "", "", fmt.Errorf("unsupported image reference")
	}
	if client == nil {
		client = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ref, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("User-Agent", museUserAgent)
	req.Header.Set("Accept", "image/*")
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", "", fmt.Errorf("image fetch returned HTTP %d", resp.StatusCode)
	}
	mime := strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0]
	if !strings.HasPrefix(mime, "image/") {
		return "", "", fmt.Errorf("reference is not an image")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 20<<20))
	if err != nil {
		return "", "", err
	}
	return base64.StdEncoding.EncodeToString(raw), mime, nil
}

func museBadRequest(msg string) error {
	encoded, _ := json.Marshal(map[string]any{"error": map[string]any{"message": msg, "type": "invalid_request_error"}})
	return &proxy.UpstreamError{StatusCode: http.StatusBadRequest, Body: encoded}
}

// museUpstreamFailure maps a flow error to the status the fallback layer needs.
func museUpstreamFailure(err error) error {
	msg := err.Error()
	low := strings.ToLower(msg)
	status := http.StatusInternalServerError
	switch {
	case strings.Contains(low, "cookies are no longer valid"),
		strings.Contains(low, "no hatch_sess"),
		strings.Contains(low, "redirected to sign-in"):
		status = http.StatusUnauthorized
	case strings.Contains(low, "out of quota"):
		status = http.StatusTooManyRequests
	case strings.Contains(low, "timed out"), strings.Contains(low, "did not become ready"),
		strings.Contains(low, "stuck connecting"), strings.Contains(low, "no reply text appeared"):
		status = http.StatusGatewayTimeout
	case strings.Contains(low, "browser: launch"):
		status = http.StatusServiceUnavailable
	}
	encoded, _ := json.Marshal(map[string]any{"error": map[string]any{"message": msg, "type": "upstream_error"}})
	return &proxy.UpstreamError{StatusCode: status, Body: encoded}
}

// ---- media generation ----

// MuseMediaRequest is one image or video generation call.
type MuseMediaRequest struct {
	Prompt   string
	Kind     string
	Size     string
	Duration int
	Images   []string
}

// MuseMediaResult is the generated asset.
type MuseMediaResult struct {
	Bytes  []byte
	Mime   string
	Width  int
	Height int
}

func museBuildMediaPrompt(prompt, kind, size string, duration int, hasImage bool) string {
	hints := make([]string, 0, 2)
	if size != "" {
		hints = append(hints, "aspect ratio "+size)
	}
	if duration > 0 {
		hints = append(hints, fmt.Sprintf("%d seconds long", duration))
	}
	verb := "Generate an image"
	if kind == "video" {
		if hasImage {
			verb = "Animate the attached image into a video"
		} else {
			verb = "Generate a video"
		}
	}
	if len(hints) > 0 {
		return verb + " (" + strings.Join(hints, ", ") + "): " + prompt
	}
	return verb + ": " + prompt
}

// GenerateMuseWebMedia asks the agent for an image or video and reads the asset
// back out of the page.
func GenerateMuseWebMedia(ctx context.Context, client *http.Client, credential string, in MuseMediaRequest) (*MuseMediaResult, error) {
	prompt := strings.TrimSpace(in.Prompt)
	if prompt == "" {
		return nil, fmt.Errorf("muse-web: prompt is required for media generation")
	}
	if in.Kind != "image" && in.Kind != "video" {
		return nil, fmt.Errorf("muse-web: supports image and video generation only")
	}
	if client == nil {
		client = http.DefaultClient
	}

	thread, err := museOpenThread(ctx, client, credential)
	if err != nil {
		return nil, err
	}
	defer thread.sess.Close()

	if len(in.Images) > 0 {
		if err := museAttachImages(ctx, thread.sess, client, in.Images); err != nil {
			return nil, err
		}
	}
	mediaPrompt := museBuildMediaPrompt(prompt, in.Kind, in.Size, in.Duration, len(in.Images) > 0)
	if err := museSendPrompt(thread.sess, ctx, mediaPrompt); err != nil {
		return nil, err
	}

	timeout := museImageTimeout
	if in.Kind == "video" {
		timeout = museVideoTimeout
	}
	att, err := museWaitMedia(thread.sess, ctx, thread.state, in.Kind, timeout)
	if err != nil {
		return nil, err
	}

	b64, mime, err := thread.sess.PageFetchBase64(ctx, att.Src)
	if err != nil {
		return nil, fmt.Errorf("muse-web: could not download the generated %s: %w", in.Kind, err)
	}
	data, err := webdriver.DecodeBase64(b64)
	if err != nil {
		return nil, fmt.Errorf("muse-web: could not decode the generated %s: %w", in.Kind, err)
	}
	if mime == "" {
		if in.Kind == "video" {
			mime = "video/mp4"
		} else {
			mime = "image/png"
		}
	}
	return &MuseMediaResult{Bytes: data, Mime: mime, Width: att.W, Height: att.H}, nil
}

// MuseModelIDs returns the ids this transport serves.
func MuseModelIDs() []string {
	return []string{"muse-chat", "muse-image", "muse-video"}
}

// ProbeMuseWeb renews the session and wakes the workspace without spending a
// generation, which is what makes it safe to run before storing a connection.
func ProbeMuseWeb(ctx context.Context, client *http.Client, credential string) error {
	_, _, err := museRenewSession(ctx, client, credential)
	return err
}
