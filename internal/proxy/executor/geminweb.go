package executor

// Gemini Web (gemini.google.com) browser-cookie transport.
//
// There is no request to make: the Gemini web client has no public chat
// endpoint a third party can post to. Serving it means driving a real browser —
// seed the account cookies, open /app, type the prompt into the composer,
// press Enter, and read the reply out of the DOM.
//
// Three consequences shape this file:
//   - The reply is captured from `model-response` elements, not from a wire
//     format, so completion is decided by text stability rather than by a
//     terminator event.
//   - "Streaming" is pseudo-streaming: the same DOM poll emits incremental text
//     as the bubble grows.
//   - A page that loads without a composer is a session problem, not a network
//     problem, so those cases are named instead of surfacing as a bare
//     selector timeout.
//
// Ported from 9router open-sse/executors/gemini-web.js (v0.5.123). Only the
// default UI mode is served: upstream's per-model mode switching uses selectors
// its own comments mark as unvalidated, and a wrong click would answer under a
// model label that never ran. Ids whose mode cannot be confirmed are rejected
// with a clear 400 instead.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"lamrouter/internal/proxy"
	"lamrouter/internal/webdriver"
)

const (
	geminiWebURLDefault = "https://gemini.google.com/app"
	// The mode /app already opens to, and the only one this transport serves.
	geminiWebDefaultModel = "gemini-3.1-pro"

	geminiWebCookieDomain = ".google.com"
	geminiWebUserAgent    = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36"

	// The composer is the readiness probe: a page without it cannot answer.
	geminiWebComposerSelector  = ".ql-editor, [contenteditable='true']"
	geminiWebAssistantSelector = "model-response, message-content"
)

func geminiWebURL() string {
	if v := strings.TrimSpace(os.Getenv("LAMROUTER_GEMINI_WEB_URL")); v != "" {
		return v
	}
	return geminiWebURLDefault
}

var (
	// Page text that means the account cannot open a chat, not that the
	// selectors moved.
	geminiAppErrorText = regexp.MustCompile(`(?i)something went wrong|try again later|unusual traffic|verify you are human`)
	geminiQuotaText    = regexp.MustCompile(`(?i)used all of your requests|quota will reset|quota exceeded|reached your limit`)
	geminiSignInText   = regexp.MustCompile(`(?i)sign in|log in|create an account|use another account|chat with gemini`)
)

// ---- credential ----

// geminiWebCookie normalizes whatever the operator pasted into a Cookie header.
// A bare value is treated as __Secure-1PSID, which is the only cookie that
// identifies the session.
func geminiWebCookie(raw string) string {
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.TrimPrefix(trimmed, "Cookie:")
	trimmed = strings.TrimSpace(trimmed)
	if trimmed == "" {
		return ""
	}
	if !strings.Contains(trimmed, "=") {
		return "__Secure-1PSID=" + trimmed
	}
	return trimmed
}

// geminiWebHasSession reports whether the header carries a non-empty
// __Secure-1PSID, which is what makes a Google session "signed in".
func geminiWebHasSession(header string) bool {
	for _, part := range strings.Split(header, ";") {
		eq := strings.Index(part, "=")
		if eq <= 0 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(part[:eq]), "__Secure-1PSID") {
			return strings.TrimSpace(part[eq+1:]) != ""
		}
	}
	return false
}

// ---- prompt flattening ----

func geminiContentText(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		parts := make([]string, 0, len(v))
		for _, item := range v {
			part, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if fmt.Sprint(part["type"]) == "text" {
				if text, ok := part["text"].(string); ok {
					parts = append(parts, text)
				}
			}
		}
		return strings.Join(parts, " ")
	default:
		return ""
	}
}

// geminiBuildPrompt flattens the message list into the single string typed into
// the composer. The page starts a fresh conversation per request, so history is
// rendered into the prompt instead of being threaded through a conversation id.
//
// A lone user turn is sent verbatim. Anything richer becomes a labelled
// transcript so the model can tell the turns apart.
func geminiBuildPrompt(messages []any) string {
	type turn struct {
		Role string
		Text string
	}
	turns := make([]turn, 0, len(messages))
	for _, raw := range messages {
		msg, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role := fmt.Sprint(msg["role"])
		if role == "developer" {
			role = "system"
		}
		text := geminiContentText(msg["content"])
		if strings.TrimSpace(text) == "" {
			continue
		}
		turns = append(turns, turn{Role: role, Text: text})
	}
	if len(turns) == 0 {
		return ""
	}

	lastUser := -1
	for i := len(turns) - 1; i >= 0; i-- {
		if turns[i].Role == "user" {
			lastUser = i
			break
		}
	}
	if lastUser < 0 {
		return ""
	}

	systemParts := make([]string, 0, 2)
	priorTurns := make([]string, 0, len(turns))
	for i, t := range turns {
		switch {
		case i == lastUser:
			// Rendered as the current ask below.
		case t.Role == "system":
			systemParts = append(systemParts, t.Text)
		case t.Role == "user":
			priorTurns = append(priorTurns, "User: "+t.Text)
		case t.Role == "assistant":
			priorTurns = append(priorTurns, "Assistant: "+t.Text)
		}
	}
	system := strings.Join(systemParts, "\n\n")
	current := turns[lastUser].Text

	if len(priorTurns) == 0 && system == "" {
		return current
	}
	if len(priorTurns) == 0 {
		return "System:\n" + system + "\n\n" + current
	}

	parts := make([]string, 0, 3)
	if system != "" {
		parts = append(parts, "System:\n"+system)
	}
	parts = append(parts, "Previous conversation:\n"+strings.Join(priorTurns, "\n\n"))
	parts = append(parts, "Current user message:\n"+current)
	return strings.Join(parts, "\n\n")
}

// ---- page scripts ----

var geminiReplyScript = fmt.Sprintf(`(() => {
  const msgs = [...document.querySelectorAll(%s)];
  const last = msgs.length ? (msgs[msgs.length - 1].innerText || '').trim() : '';
  return {
    count: msgs.length,
    lastText: last,
    generating: !!document.querySelector('[data-test-id="thinking-overlay-content"], button[aria-label*="Stop" i]'),
  };
})()`, webdriverSelectorLiteral(geminiWebAssistantSelector))

var geminiImageScript = fmt.Sprintf(`(() => {
  const msgs = [...document.querySelectorAll(%s)];
  const last = msgs.length ? msgs[msgs.length - 1] : null;
  const imgs = last
    ? [...last.querySelectorAll('img')].map((i) => ({
        src: i.currentSrc || i.src || '',
        w: i.naturalWidth || 0,
        h: i.naturalHeight || 0,
      }))
    : [];
  return {
    count: msgs.length,
    generating: !!document.querySelector('[data-test-id="thinking-overlay-content"], button[aria-label*="Stop" i]'),
    images: imgs.filter((i) => i.src && !i.src.includes('gstatic') && i.w > 0),
  };
})()`, webdriverSelectorLiteral(geminiWebAssistantSelector))

// webdriverSelectorLiteral renders a selector as a JS string literal.
func webdriverSelectorLiteral(selector string) string {
	encoded, _ := json.Marshal(selector)
	return string(encoded)
}

// geminiReplyState is one sample of the assistant bubble.
type geminiReplyState struct {
	Count      int    `json:"count"`
	LastText   string `json:"lastText"`
	Generating bool   `json:"generating"`
}

// geminiAppBlocker explains why a loaded page cannot answer, or returns "".
func geminiAppBlocker(sess *webdriver.Session, ctx context.Context) string {
	if n, err := sess.SelectorCount(ctx, geminiWebComposerSelector); err == nil && n > 0 {
		return ""
	}
	text, _ := sess.BodyText(ctx, 2000)
	switch {
	case geminiQuotaText.MatchString(text):
		return "gemini-web: this account has used all of its Gemini requests — wait for the quota reset, or add another account"
	case geminiAppErrorText.MatchString(text):
		return "gemini-web: Gemini refused to open a chat (\"Something went wrong\"). Sign in again, or check that Gemini Apps Activity is enabled for the account"
	}
	loc, _ := sess.Location()
	if geminiSignInText.MatchString(text) || !strings.Contains(loc, "/app") {
		return "gemini-web: the page did not open a chat session — sign in again through browser login (the account may also need Gemini Apps Activity enabled)"
	}
	return ""
}

// geminiSignedIn reports whether the page belongs to a real account.
//
// gemini.google.com now serves a working anonymous chat: with no valid cookie
// the composer is there and a request would be answered, just not as the
// operator's account. Verification therefore cannot stop at "the composer
// exists" — the signed-out banner and the sign-in link are the difference.
func geminiSignedIn(sess *webdriver.Session, ctx context.Context) bool {
	if n, err := sess.SelectorCount(ctx, `a[href*="ServiceLogin"]`); err == nil && n > 0 {
		return false
	}
	var banner bool
	if err := sess.EvalInto(ctx, `(document.body && document.body.innerText || '').includes('Sign in to save activity')`, &banner); err != nil {
		return false
	}
	return !banner
}

// geminiOpenComposer navigates to the app and returns once the composer is
// usable and belongs to a signed-in account, or with the reason it is not.
func geminiOpenComposer(sess *webdriver.Session, ctx context.Context) error {
	if err := sess.Navigate(ctx, geminiWebURL(), 30*time.Second); err != nil {
		return err
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if n, err := sess.SelectorCount(ctx, geminiWebComposerSelector); err == nil && n > 0 {
			if !geminiSignedIn(sess, ctx) {
				return fmt.Errorf("gemini-web: the cookies are not signed in — Google opened an anonymous Gemini session. Sign in again through browser login")
			}
			return nil
		}
		if blocker := geminiAppBlocker(sess, ctx); blocker != "" {
			return fmt.Errorf("%s", blocker)
		}
		sess.Sleep(ctx, 400*time.Millisecond)
	}
	loc, _ := sess.Location()
	return fmt.Errorf("gemini-web: the composer did not appear within 20s (final URL: %s)", loc)
}

// geminiSendPrompt types the prompt and submits it.
func geminiSendPrompt(sess *webdriver.Session, ctx context.Context, prompt string) error {
	if err := sess.Click(ctx, geminiWebComposerSelector, 10*time.Second); err != nil {
		return fmt.Errorf("gemini-web: could not focus the composer: %w", err)
	}
	// One atomic insertion: a per-key sequence would submit the composer at the
	// first newline inside the prompt.
	if err := sess.InsertText(prompt); err != nil {
		return fmt.Errorf("gemini-web: could not type the prompt: %w", err)
	}
	sess.Sleep(ctx, 300*time.Millisecond)
	if err := sess.PressEnter(); err != nil {
		return fmt.Errorf("gemini-web: could not submit the prompt: %w", err)
	}
	return nil
}

// geminiReadReplyState samples the assistant bubble.
func geminiReadReplyState(sess *webdriver.Session, ctx context.Context) geminiReplyState {
	var st geminiReplyState
	if err := sess.EvalInto(ctx, geminiReplyScript, &st); err != nil {
		// The page is mid-navigation; treat as "nothing yet".
		return geminiReplyState{}
	}
	return st
}

// geminiWaitReply polls until the reply stops growing and reports each new
// chunk through onDelta.
func geminiWaitReply(sess *webdriver.Session, ctx context.Context, base geminiReplyState, onDelta func(string)) (string, error) {
	const (
		pollInterval = 400 * time.Millisecond
		stableDone   = 5
		stableForce  = 20
		firstToken   = 30 * time.Second
		totalTimeout = 120 * time.Second
	)

	started := time.Now()
	emitted := ""
	last := ""
	stable := 0
	gotFirst := false

	for {
		if err := ctx.Err(); err != nil {
			return emitted, fmt.Errorf("gemini-web: request cancelled")
		}
		elapsed := time.Since(started)
		if elapsed > totalTimeout {
			return emitted, fmt.Errorf("gemini-web: the reply did not finish within %s", totalTimeout)
		}
		if !gotFirst && elapsed > firstToken {
			return emitted, fmt.Errorf("gemini-web: no reply text appeared within %s — the account may be out of quota, or the page is not signed in", firstToken)
		}
		sess.Sleep(ctx, pollInterval)

		st := geminiReadReplyState(sess, ctx)
		text := st.LastText
		isNew := st.Count > base.Count || (text != "" && text != base.LastText)
		if !isNew || text == "" {
			continue
		}
		gotFirst = true
		if text != last {
			last = text
			stable = 0
		} else {
			stable++
		}
		// Deltas are only emitted once the thinking overlay is gone: interim
		// bubbles ("Searching the web") are replaced wholesale by the answer,
		// and a client must never receive one as content.
		if !st.Generating && text != emitted {
			delta := text
			if strings.HasPrefix(text, emitted) {
				delta = text[len(emitted):]
			}
			if delta != "" {
				emitted = text
				if onDelta != nil {
					onDelta(delta)
				}
			}
		}
		if stable >= stableForce {
			if emitted == "" {
				emitted = text
			}
			return emitted, nil
		}
		if !st.Generating && stable >= stableDone && text == emitted {
			return emitted, nil
		}
	}
}

// geminiChunk renders one OpenAI streaming chunk.
func geminiChunk(id, model string, created int64, delta map[string]any, finish any) string {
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

func geminiBadRequest(msg string) error {
	encoded, _ := json.Marshal(map[string]any{"error": map[string]any{
		"message": msg, "type": "invalid_request_error", "code": "unsupported_control_for_provider",
	}})
	return &proxy.UpstreamError{StatusCode: http.StatusBadRequest, Body: encoded}
}

// ForwardGeminiWeb serves /v1/chat/completions for gemini-web.
func ForwardGeminiWeb(w http.ResponseWriter, req *Request) error {
	ctx := req.Ctx
	if ctx == nil {
		ctx = context.Background()
	}

	var body struct {
		Model           string `json:"model"`
		Messages        []any  `json:"messages"`
		Tools           []any  `json:"tools"`
		Functions       []any  `json:"functions"`
		ReasoningEffort string `json:"reasoning_effort"`
		ToolChoice      any    `json:"tool_choice"`
	}
	if err := json.Unmarshal(req.Body, &body); err != nil {
		return geminiBadRequest("gemini-web: invalid JSON body")
	}

	// The page has no field for a tool contract and no thinking-budget control,
	// so those requests are refused instead of being answered around.
	if len(body.Tools) > 0 {
		return geminiBadRequest("gemini-web: OpenAI function tools are not supported — this transport types a prompt into the Gemini web UI, which has no tool contract")
	}
	if len(body.Functions) > 0 {
		return geminiBadRequest("gemini-web: legacy function tools are not supported by this transport")
	}
	if effort := strings.ToLower(strings.TrimSpace(body.ReasoningEffort)); effort != "" && effort != "none" && effort != "minimal" {
		return geminiBadRequest("gemini-web: reasoning_effort is not supported — the Gemini web UI has no thinking-budget control to set. Remove it, or route to a reasoning-capable model")
	}
	if forcingToolChoice(body.ToolChoice) {
		return geminiBadRequest("gemini-web: tool_choice cannot force a tool call — this transport has no native tool support")
	}

	cookie := geminiWebCookie(req.APIKey)
	if !geminiWebHasSession(cookie) {
		reqErr, _ := json.Marshal(map[string]any{"error": map[string]any{
			"message": "gemini-web: missing __Secure-1PSID — sign in through browser login, or paste the cookie value",
			"type":    "invalid_request_error",
		}})
		return &proxy.UpstreamError{StatusCode: http.StatusBadRequest, Body: reqErr}
	}

	model := strings.TrimSpace(body.Model)
	if model == "" {
		model = strings.TrimSpace(req.ModelName)
	}
	if model == "" {
		model = geminiWebDefaultModel
	}
	if model != geminiWebDefaultModel {
		return geminiBadRequest(fmt.Sprintf(
			"gemini-web: \"%s\" needs a Gemini UI mode switch that cannot be verified. Only \"%s\" is served, which is the mode the app already opens to",
			model, geminiWebDefaultModel))
	}

	prompt := geminiBuildPrompt(body.Messages)
	if strings.TrimSpace(prompt) == "" {
		return geminiBadRequest("gemini-web: no user message to send")
	}

	sess, err := webdriver.Launch(ctx, webdriver.Options{UserAgent: geminiWebUserAgent})
	if err != nil {
		enc, _ := json.Marshal(map[string]any{"error": map[string]any{"message": err.Error(), "type": "configuration_error"}})
		return &proxy.UpstreamError{StatusCode: http.StatusServiceUnavailable, Body: enc}
	}
	defer sess.Close()

	cookies := webdriver.ParseCookieHeader(cookie, geminiWebCookieDomain)
	for i := range cookies {
		// Only the session cookies matter, and they must be httpOnly+secure.
		cookies[i].Secure = true
		cookies[i].HTTPOnly = true
	}
	if err := sess.SeedCookies(cookies); err != nil {
		return geminiUpstreamFailure(err)
	}
	if err := geminiOpenComposer(sess, ctx); err != nil {
		return geminiUpstreamFailure(err)
	}
	base := geminiReadReplyState(sess, ctx)
	if err := geminiSendPrompt(sess, ctx, prompt); err != nil {
		return geminiUpstreamFailure(err)
	}

	created := time.Now().Unix()
	chunkID := "chatcmpl-gwe-" + dsRandomHex(6)

	if !req.IsStream {
		text, werr := geminiWaitReply(sess, ctx, base, nil)
		if werr != nil {
			return geminiUpstreamFailure(werr)
		}
		if strings.TrimSpace(text) == "" {
			return &proxy.UpstreamError{StatusCode: http.StatusBadGateway, Body: []byte(`{"error":{"message":"gemini-web: the page produced no reply text","type":"upstream_error"}}`)}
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
	_, _ = io.WriteString(w, geminiChunk(chunkID, model, created, map[string]any{"role": "assistant"}, nil))
	if flusher != nil {
		flusher.Flush()
	}

	_, werr := geminiWaitReply(sess, ctx, base, func(delta string) {
		_, _ = io.WriteString(w, geminiChunk(chunkID, model, created, map[string]any{"content": delta}, nil))
		if flusher != nil {
			flusher.Flush()
		}
	})
	if werr != nil {
		encodedErr, _ := json.Marshal(map[string]any{"error": map[string]any{"message": werr.Error(), "type": "upstream_error"}})
		_, _ = io.WriteString(w, "data: "+string(encodedErr)+"\n\n")
	}
	_, _ = io.WriteString(w, geminiChunk(chunkID, model, created, map[string]any{}, "stop"))
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
	return nil
}

// geminiUpstreamFailure classifies a browser-flow error: a page/session problem
// is a 400 so the fallback layer does not retry it as a transient 5xx, while an
// unreachable host stays a 502.
func geminiUpstreamFailure(err error) error {
	msg := err.Error()
	status := http.StatusBadGateway
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "browser: launch"):
		status = http.StatusServiceUnavailable
	case strings.Contains(low, "anonymous gemini session"),
		strings.Contains(low, "not signed in"),
		strings.Contains(low, "did not open a chat session"),
		strings.Contains(low, "composer did not appear"),
		strings.Contains(low, "out of"),
		strings.Contains(low, "refused to open"),
		strings.Contains(low, "could not focus"),
		strings.Contains(low, "could not type"),
		strings.Contains(low, "could not submit"),
		strings.Contains(low, "no reply text appeared"):
		status = http.StatusBadRequest
	}
	encoded, _ := json.Marshal(map[string]any{"error": map[string]any{"message": msg, "type": "upstream_error"}})
	return &proxy.UpstreamError{StatusCode: status, Body: encoded}
}

// geminiBlocked is the "verify your account" wall Google serves when it will not
// let the account use Gemini, kept in one place because the wording is what the
// operator needs to act on.
func geminiBlocked(reason string) string {
	return "gemini-web: Google refused this account — " + reason
}

// GeminiWebModelIDs returns the ids this transport serves.
func GeminiWebModelIDs() []string {
	return []string{geminiWebDefaultModel, "gemini-image"}
}

// ProbeGeminiWeb checks that the cookie opens a chat session without spending a
// generation: it launches the browser, opens /app, and looks for the composer.
func ProbeGeminiWeb(ctx context.Context, cookie string) error {
	header := geminiWebCookie(cookie)
	if !geminiWebHasSession(header) {
		return fmt.Errorf("gemini-web: the cookie does not carry __Secure-1PSID")
	}
	sess, err := webdriver.Launch(ctx, webdriver.Options{UserAgent: geminiWebUserAgent})
	if err != nil {
		return err
	}
	defer sess.Close()

	if err := sess.SeedCookies(webdriver.ParseCookieHeader(header, geminiWebCookieDomain)); err != nil {
		return err
	}
	return geminiOpenComposer(sess, ctx)
}

// ---- image generation ----

// geminiImagePrompt wraps the ask so the web UI generates an image instead of
// describing one.
func geminiImagePrompt(prompt, size string) string {
	if strings.TrimSpace(size) != "" {
		return fmt.Sprintf("Generate an image (aspect ratio %s): %s", size, prompt)
	}
	return "Generate an image: " + prompt
}

type geminiImageCandidate struct {
	Src string `json:"src"`
	W   int    `json:"w"`
	H   int    `json:"h"`
}

type geminiImageState struct {
	Count      int                    `json:"count"`
	Generating bool                   `json:"generating"`
	Images     []geminiImageCandidate `json:"images"`
}

// GeminiWebMediaResult is one generated image.
type GeminiWebMediaResult struct {
	Bytes []byte
	Mime  string
}

// GenerateGeminiWebImage asks the Gemini web UI for an image and reads the
// rendered result back out of the page.
func GenerateGeminiWebImage(ctx context.Context, cookie, prompt, size string) (*GeminiWebMediaResult, error) {
	header := geminiWebCookie(cookie)
	if !geminiWebHasSession(header) {
		return nil, fmt.Errorf("gemini-web: missing __Secure-1PSID — sign in through browser login")
	}
	if strings.TrimSpace(prompt) == "" {
		return nil, fmt.Errorf("gemini-web: prompt is required for image generation")
	}

	sess, err := webdriver.Launch(ctx, webdriver.Options{UserAgent: geminiWebUserAgent})
	if err != nil {
		return nil, err
	}
	defer sess.Close()

	if err := sess.SeedCookies(webdriver.ParseCookieHeader(header, geminiWebCookieDomain)); err != nil {
		return nil, err
	}
	if err := geminiOpenComposer(sess, ctx); err != nil {
		return nil, err
	}
	if err := geminiSendPrompt(sess, ctx, geminiImagePrompt(prompt, size)); err != nil {
		return nil, err
	}

	const (
		pollInterval = time.Second
		totalTimeout = 150 * time.Second
		firstSign    = 30 * time.Second
		minEdge      = 100
	)
	started := time.Now()
	sawActivity := false
	for {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("gemini-web: request cancelled")
		}
		elapsed := time.Since(started)
		if elapsed > totalTimeout {
			return nil, fmt.Errorf("gemini-web: image generation did not finish within %s", totalTimeout)
		}
		sess.Sleep(ctx, pollInterval)

		var st geminiImageState
		if err := sess.EvalInto(ctx, geminiImageScript, &st); err != nil {
			continue
		}
		if st.Count > 0 || st.Generating {
			sawActivity = true
		}
		if !sawActivity && elapsed > firstSign {
			return nil, fmt.Errorf("gemini-web: no sign of activity from the page — the account may be out of quota, or not signed in")
		}
		ready := make([]geminiImageCandidate, 0, len(st.Images))
		for _, img := range st.Images {
			if img.W >= minEdge && img.H >= minEdge {
				ready = append(ready, img)
			}
		}
		if len(ready) > 0 && !st.Generating {
			target := ready[len(ready)-1]
			b64, mime, ferr := sess.PageCanvasBase64(ctx, target.Src)
			if ferr != nil {
				b64, mime, ferr = sess.PageFetchBase64(ctx, target.Src)
			}
			if ferr != nil {
				return nil, fmt.Errorf("gemini-web: could not read the generated image: %w", ferr)
			}
			bytes, derr := webdriver.DecodeBase64(b64)
			if derr != nil {
				return nil, fmt.Errorf("gemini-web: could not decode the generated image: %w", derr)
			}
			if mime == "" {
				mime = "image/png"
			}
			return &GeminiWebMediaResult{Bytes: bytes, Mime: mime}, nil
		}
	}
}

// forcingToolChoice reports a tool_choice that demands a call.
func forcingToolChoice(choice any) bool {
	switch v := choice.(type) {
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "required", "any":
			return true
		}
	case map[string]any:
		switch strings.ToLower(fmt.Sprint(v["type"])) {
		case "function", "tool", "any":
			return true
		}
	}
	return false
}
