package executor

// Grok Web (grok.com) browser-cookie transport.
//
// A consumer Grok subscription has no public chat API. The web client posts to
// /rest/app-chat/conversations/new and reads a stream of newline-delimited JSON
// events; auth is the browser session cookie (`sso`, paired with `sso-rw` when
// the paste includes it), not an API key.
//
// Two upstream facts shape this file:
//   - Every advertised model id is routed to one upstream model name
//     (grok-4-1-thinking-1129); the model the caller picked only selects the
//     modelMode flag. Sending an older name is rejected with "Model is not
//     found".
//   - The reply is event-shaped, not token-delta shaped: deltas arrive as
//     `result.response.token`, and `result.response.modelResponse.message`
//     carries the accumulated text. Streaming emits the deltas; non-streaming
//     prefers the accumulated text.
//
// Ported from 9router open-sse/executors/grok-web.js (v0.5.123). Client tool
// calling is not ported — upstream bridges it through a prompt manifest plus
// native tool cards, which is a subsystem of its own — so requests carrying
// `tools` are rejected explicitly rather than silently downgraded.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"lamrouter/internal/proxy"
)

const (
	grokWHost       = "https://grok.com"
	grokWChatPath   = "/rest/app-chat/conversations/new"
	grokWSessionURL = grokWHost + "/api/auth/session"
	grokWConvURL    = grokWHost + "/rest/app-chat/conversations?pageSize=1"
	// Must match the browser that earned the pasted cf_clearance cookie.
	grokWUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/155.0.0.0 Safari/537.36"
	// The only modelName conversations/new still accepts for every id.
	grokWModelName = "grok-4-1-thinking-1129"

	grokWImageTimeout = 170 * time.Second
	grokWVideoTimeout = 300 * time.Second
	// Grok Imagine's free tier renders 480p reliably.
	grokWVideoResolution = "480p"
)

// grokWBase resolves the grok.com origin. The override exists so the transport
// can be exercised against a local server without an account.
func grokWBase() string {
	if v := strings.TrimSpace(os.Getenv("LAMROUTER_GROK_WEB_BASE_URL")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return grokWHost
}

func grokWChatURL() string { return grokWBase() + grokWChatPath }

// grokAssetsBase is the CDN Imagine assets are served from. Tests point it at
// the mock server so the download leg is exercised too.
func grokAssetsBase() string {
	if v := strings.TrimSpace(os.Getenv("LAMROUTER_GROK_ASSETS_BASE_URL")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "https://assets.grok.com"
}

// grokMode is the upstream model + UI mode a catalog id maps to.
type grokMode struct {
	Model    string
	Mode     string
	Thinking bool
}

// grokWModelMap mirrors the upstream table: every id shares one upstream model
// name and differs only in modelMode.
var grokWModelMap = map[string]grokMode{
	"grok-3":            {grokWModelName, "MODEL_MODE_FAST", false},
	"grok-3-mini":       {grokWModelName, "MODEL_MODE_GROK_4_1_MINI_THINKING", true},
	"grok-3-thinking":   {grokWModelName, "MODEL_MODE_GROK_4_1_THINKING", true},
	"grok-4":            {grokWModelName, "MODEL_MODE_FAST", false},
	"grok-4-mini":       {grokWModelName, "MODEL_MODE_GROK_4_1_MINI_THINKING", true},
	"grok-4-thinking":   {grokWModelName, "MODEL_MODE_GROK_4_1_THINKING", true},
	"grok-4-heavy":      {grokWModelName, "MODEL_MODE_EXPERT", true},
	"grok-4.1-mini":     {grokWModelName, "MODEL_MODE_GROK_4_1_MINI_THINKING", true},
	"grok-4.1-fast":     {grokWModelName, "MODEL_MODE_FAST", false},
	"grok-4.1-expert":   {grokWModelName, "MODEL_MODE_EXPERT", true},
	"grok-4.1-thinking": {grokWModelName, "MODEL_MODE_GROK_4_1_THINKING", true},
	"grok-4.2":          {grokWModelName, "MODEL_MODE_GROK_420", false},
	"grok-4.20":         {grokWModelName, "MODEL_MODE_GROK_420", false},
	"grok-4.20-beta":    {grokWModelName, "MODEL_MODE_GROK_420", false},
}

// GrokWebModelIDs returns the chat ids this transport serves.
func GrokWebModelIDs() []string {
	ids := make([]string, 0, len(grokWModelMap))
	for id := range grokWModelMap {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// grokWebCatalogIDs is the advertised subset. The map accepts three ids that all
// select the same 4.20 mode (grok-4.2, grok-4.20, grok-4.20-beta); listing all
// three would show one behaviour as three models, so the card carries the single
// name upstream publishes and the aliases stay reachable for old configs.
var grokWebCatalogIDs = []string{
	"grok-3", "grok-3-mini", "grok-3-thinking",
	"grok-4", "grok-4-mini", "grok-4-thinking", "grok-4-heavy",
	"grok-4.1-mini", "grok-4.1-fast", "grok-4.1-expert", "grok-4.1-thinking",
	"grok-4.2",
}

// GrokWebCatalogIDs returns the ids the catalog card should advertise.
func GrokWebCatalogIDs() []string {
	return append([]string(nil), grokWebCatalogIDs...)
}

// ---- credential ----

// grokWCookieHeader builds the Cookie header from whatever the operator pasted.
// A bare `sso` value is accepted, and so is a full header: the paired cookies
// ride along only when they appear as real pairs. Grok's anti-bot rejects an
// `sso` sent without `sso-rw`, and Cloudflare needs cf_clearance once the
// account has been challenged.
func grokWCookieHeader(raw string) string {
	sso := grokCookieValue(raw, "sso")
	if sso == "" {
		return ""
	}
	parts := []string{"sso=" + sso}
	for _, name := range []string{"sso-rw", "cf_clearance", "__cf_bm"} {
		if !grokHasCookie(raw, name) {
			continue
		}
		if v := grokCookieValue(raw, name); v != "" {
			parts = append(parts, name+"="+v)
		}
	}
	return strings.Join(parts, "; ")
}

// grokHasCookie reports whether the blob carries the named cookie as a pair.
func grokHasCookie(raw, name string) bool {
	for _, part := range strings.Split(raw, ";") {
		eq := strings.Index(part, "=")
		if eq <= 0 {
			continue
		}
		if strings.TrimSpace(part[:eq]) == name {
			return true
		}
	}
	return false
}

// grokCookieValue extracts one cookie's value. A blob with no semicolon is
// treated as the bare value, so a pasted `sso` still works.
func grokCookieValue(raw, name string) string {
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.TrimPrefix(trimmed, "Cookie:")
	trimmed = strings.TrimSpace(trimmed)
	if trimmed == "" {
		return ""
	}
	if !strings.Contains(trimmed, ";") {
		prefix := name + "="
		if strings.HasPrefix(trimmed, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, prefix))
		}
		return trimmed
	}
	for _, part := range strings.Split(trimmed, ";") {
		eq := strings.Index(part, "=")
		if eq <= 0 {
			continue
		}
		if strings.TrimSpace(part[:eq]) == name {
			return strings.TrimSpace(part[eq+1:])
		}
	}
	return ""
}

// ---- request fingerprint ----

func grokRandomString(n int, alphanumeric bool) string {
	alphabet := "abcdefghijklmnopqrstuvwxyz"
	if alphanumeric {
		alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	}
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return strings.Repeat("a", n)
	}
	out := make([]byte, n)
	for i, b := range buf {
		out[i] = alphabet[int(b)%len(alphabet)]
	}
	return string(out)
}

// grokStatsigID is a base64-wrapped fake TypeError, matching what the web
// client's telemetry sends. Grok's edge rejects requests without it.
func grokStatsigID() string {
	var msg string
	one := make([]byte, 1)
	_, _ = rand.Read(one)
	if one[0]%2 == 0 {
		msg = fmt.Sprintf(`x1:TypeError: Cannot read properties of null (reading 'children["%s"]')`, grokRandomString(5, true))
	} else {
		msg = fmt.Sprintf("x1:TypeError: Cannot read properties of undefined (reading '%s')", grokRandomString(10, false))
	}
	return base64.StdEncoding.EncodeToString([]byte(msg))
}

func grokUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hex.EncodeToString(b[0:4]), hex.EncodeToString(b[4:6]), hex.EncodeToString(b[6:8]),
		hex.EncodeToString(b[8:10]), hex.EncodeToString(b[10:16]))
}

// grokWHeaders mirrors the browser fingerprint the web client sends.
func grokWHeaders(cookie string) map[string]string {
	h := map[string]string{
		"Accept":             "*/*",
		"Accept-Language":    "en-US,en;q=0.9",
		"Baggage":            "sentry-environment=production,sentry-release=d6add6fb0460641fd482d767a335ef72b9b6abb8,sentry-public_key=b311e0f2690c81f25e2c4cf6d4f7ce1c",
		"Cache-Control":      "no-cache",
		"Content-Type":       "application/json",
		"Origin":             "https://grok.com",
		"Pragma":             "no-cache",
		"Referer":            "https://grok.com/",
		"Sec-Ch-Ua":          `"Chromium";v="146", "Not(A:Brand";v="24"`,
		"Sec-Ch-Ua-Mobile":   "?0",
		"Sec-Ch-Ua-Platform": `"macOS"`,
		"Sec-Fetch-Dest":     "empty",
		"Sec-Fetch-Mode":     "cors",
		"Sec-Fetch-Site":     "same-origin",
		"User-Agent":         grokWUserAgent,
		"x-statsig-id":       grokStatsigID(),
		"Browser-Id":         grokUUID(),
		"x-xai-request-id":   grokUUID(),
		"traceparent":        "00-" + dsRandomHex(32) + "-" + dsRandomHex(16) + "-00",
	}
	if cookie != "" {
		h["Cookie"] = cookie
	}
	return h
}

// ---- message flattening ----

// grokContentText flattens string or parts-array content into text.
func grokContentText(content any) string {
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

// grokMessagesToPrompt flattens the history into the single message string the
// endpoint accepts. Only the last user turn is sent raw; everything before it is
// labelled with its role so the model can tell the turns apart.
func grokMessagesToPrompt(messages []any) string {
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
		text := grokContentText(msg["content"])
		if strings.TrimSpace(text) == "" {
			continue
		}
		turns = append(turns, turn{Role: role, Text: text})
	}

	lastUser := -1
	for i := len(turns) - 1; i >= 0; i-- {
		if turns[i].Role == "user" {
			lastUser = i
			break
		}
	}

	parts := make([]string, 0, len(turns))
	for i, t := range turns {
		if i == lastUser {
			parts = append(parts, t.Text)
			continue
		}
		parts = append(parts, t.Role+": "+t.Text)
	}
	return strings.Join(parts, "\n\n")
}

// ---- response events ----

// grokEvent is one NDJSON line from conversations/new.
type grokEvent struct {
	Error *struct {
		Code    json.Number `json:"code"`
		Message string      `json:"message"`
	} `json:"error"`
	Result *struct {
		Response *struct {
			Token         *string `json:"token"`
			ResponseID    string  `json:"responseId"`
			ModelResponse *struct {
				Message  string `json:"message"`
				Metadata *struct {
					LLMInfo *struct {
						ModelHash string `json:"modelHash"`
					} `json:"llm_info"`
				} `json:"metadata"`
			} `json:"modelResponse"`
			LLMInfo *struct {
				ModelHash string `json:"modelHash"`
			} `json:"llmInfo"`
			CardAttachment *struct {
				JSONData string `json:"jsonData"`
			} `json:"cardAttachment"`
		} `json:"response"`
	} `json:"result"`
}

// grokReadEvents yields one decoded event per NDJSON line.
func grokReadEvents(body io.Reader, emit func(grokEvent) bool) error {
	reader := bufio.NewReaderSize(body, 1<<20)
	for {
		line, err := reader.ReadString('\n')
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			var ev grokEvent
			if jerr := json.Unmarshal([]byte(trimmed), &ev); jerr == nil {
				if !emit(ev) {
					return nil
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

// ---- request body ----

func grokChatPayload(mode grokMode, message string) map[string]any {
	return map[string]any{
		"temporary":                   true,
		"modelName":                   mode.Model,
		"modelMode":                   mode.Mode,
		"message":                     message,
		"fileAttachments":             []any{},
		"imageAttachments":            []any{},
		"disableSearch":               false,
		"enableImageGeneration":       false,
		"returnImageBytes":            false,
		"returnRawGrokInXaiRequest":   false,
		"enableImageStreaming":        false,
		"imageGenerationCount":        0,
		"forceConcise":                false,
		"toolOverrides":               map[string]any{},
		"enableSideBySide":            true,
		"sendFinalMetadata":           true,
		"isReasoning":                 false,
		"disableTextFollowUps":        false,
		"disableMemory":               true,
		"forceSideBySide":             false,
		"isAsyncChat":                 false,
		"disableSelfHarmShortCircuit": false,
		"deviceEnvInfo": map[string]any{
			"darkModeEnabled":  false,
			"devicePixelRatio": 2,
			"screenWidth":      2056,
			"screenHeight":     1329,
			"viewportWidth":    2056,
			"viewportHeight":   1083,
		},
	}
}

// grokWChunk renders one OpenAI streaming chunk.
func grokWChunk(id, model string, created int64, delta map[string]any, finish any) string {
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

// grokUpstreamError maps a rejected request to an actionable message.
func grokUpstreamError(status int, body string) error {
	msg := fmt.Sprintf("grok-web: upstream returned HTTP %d", status)
	low := strings.ToLower(body)
	switch {
	case strings.Contains(low, "just a moment") || strings.Contains(low, "attention required") || strings.Contains(low, "cf-mitigated"):
		msg = "grok-web: Cloudflare returned a challenge — the cf_clearance cookie no longer matches this machine. Sign in again through browser login so a fresh clearance is harvested."
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		msg = "grok-web: authentication failed — the sso cookie has expired. Sign in again through browser login."
	case status == http.StatusTooManyRequests:
		msg = "grok-web: rate limited by grok.com. Wait a moment and retry, or add another account."
	}
	if trimmed := strings.TrimSpace(body); trimmed != "" && status != http.StatusUnauthorized && status != http.StatusForbidden {
		if len(trimmed) > 300 {
			trimmed = trimmed[:300]
		}
		msg += ": " + trimmed
	}
	encoded, _ := json.Marshal(map[string]any{"error": map[string]any{"message": msg, "type": "upstream_error"}})
	return &proxy.UpstreamError{StatusCode: status, Body: encoded}
}

// ForwardGrokWeb serves /v1/chat/completions for grok-web.
func ForwardGrokWeb(w http.ResponseWriter, req *Request) error {
	ctx := req.Ctx
	if ctx == nil {
		ctx = context.Background()
	}

	var body struct {
		Model    string `json:"model"`
		Messages []any  `json:"messages"`
		Tools    []any  `json:"tools"`
	}
	if err := json.Unmarshal(req.Body, &body); err != nil {
		return &proxy.UpstreamError{StatusCode: http.StatusBadRequest, Body: []byte(`{"error":{"message":"grok-web: invalid JSON body","type":"invalid_request_error"}}`)}
	}
	if len(body.Tools) > 0 {
		return &proxy.UpstreamError{StatusCode: http.StatusBadRequest, Body: []byte(`{"error":{"message":"grok-web: OpenAI function tools are not ported for this transport; use a provider with native tool support","type":"invalid_request_error"}}`)}
	}
	if len(body.Messages) == 0 {
		return &proxy.UpstreamError{StatusCode: http.StatusBadRequest, Body: []byte(`{"error":{"message":"grok-web: messages must be a non-empty array","type":"invalid_request_error"}}`)}
	}

	cookie := grokWCookieHeader(req.APIKey)
	if cookie == "" {
		return &proxy.UpstreamError{StatusCode: http.StatusBadRequest, Body: []byte(`{"error":{"message":"grok-web: missing grok.com session cookie — sign in through browser login, or paste the sso cookie value","type":"invalid_request_error"}}`)}
	}

	model := strings.TrimSpace(body.Model)
	if model == "" {
		model = strings.TrimSpace(req.ModelName)
	}
	if model == "" {
		model = "grok-4.1-fast"
	}
	mode, ok := grokWModelMap[model]
	if !ok {
		mode = grokWModelMap["grok-4.1-fast"]
	}

	message := grokMessagesToPrompt(body.Messages)
	if strings.TrimSpace(message) == "" {
		return &proxy.UpstreamError{StatusCode: http.StatusBadRequest, Body: []byte(`{"error":{"message":"grok-web: no user message to send","type":"invalid_request_error"}}`)}
	}

	encoded, err := json.Marshal(grokChatPayload(mode, message))
	if err != nil {
		return &proxy.UpstreamError{StatusCode: http.StatusInternalServerError, Body: []byte(`{"error":{"message":"grok-web: could not encode the request"}}`)}
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, grokWChatURL(), bytes.NewReader(encoded))
	if err != nil {
		return &proxy.UpstreamError{StatusCode: http.StatusInternalServerError, Body: []byte(`{"error":{"message":"grok-web: could not build the upstream request"}}`)}
	}
	for k, v := range grokWHeaders(cookie) {
		httpReq.Header.Set(k, v)
	}

	client := req.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return &proxy.UpstreamError{StatusCode: http.StatusBadGateway, Body: []byte(`{"error":{"message":"grok-web: upstream connection failed","type":"upstream_error"}}`)}
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return grokUpstreamError(resp.StatusCode, string(detail))
	}

	created := time.Now().Unix()
	chunkID := "chatcmpl-grok-" + dsRandomHex(6)

	if !req.IsStream {
		var full strings.Builder
		var accumulated string
		var upstreamErr string
		_ = grokReadEvents(resp.Body, func(ev grokEvent) bool {
			if ev.Error != nil {
				upstreamErr = ev.Error.Message
				if upstreamErr == "" {
					upstreamErr = "Grok error " + ev.Error.Code.String()
				}
				return false
			}
			if ev.Result == nil || ev.Result.Response == nil {
				return true
			}
			r := ev.Result.Response
			if r.ModelResponse != nil && r.ModelResponse.Message != "" {
				accumulated = r.ModelResponse.Message
			}
			if r.Token != nil {
				full.WriteString(*r.Token)
			}
			return true
		})
		if upstreamErr != "" {
			encodedErr, _ := json.Marshal(map[string]any{"error": map[string]any{"message": upstreamErr, "type": "upstream_error"}})
			return &proxy.UpstreamError{StatusCode: http.StatusBadGateway, Body: encodedErr}
		}
		text := accumulated
		if text == "" {
			text = full.String()
		}
		if text == "" {
			return &proxy.UpstreamError{StatusCode: http.StatusBadGateway, Body: []byte(`{"error":{"message":"grok-web: upstream returned no answer text","type":"upstream_error"}}`)}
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
				"prompt_tokens":     len(message) / 4,
				"completion_tokens": len(text) / 4,
				"total_tokens":      (len(message) + len(text)) / 4,
			},
		}
		encodedOut, _ := json.Marshal(out)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(encodedOut)
		return nil
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)

	_, _ = io.WriteString(w, grokWChunk(chunkID, model, created, map[string]any{"role": "assistant"}, nil))
	if flusher != nil {
		flusher.Flush()
	}

	var streamErr string
	_ = grokReadEvents(resp.Body, func(ev grokEvent) bool {
		if ev.Error != nil {
			streamErr = ev.Error.Message
			if streamErr == "" {
				streamErr = "Grok error " + ev.Error.Code.String()
			}
			return false
		}
		if ev.Result == nil || ev.Result.Response == nil {
			return true
		}
		r := ev.Result.Response
		// modelResponse.message repeats the whole reply, so emitting it would
		// duplicate everything the token deltas already sent.
		if r.Token != nil && *r.Token != "" {
			_, _ = io.WriteString(w, grokWChunk(chunkID, model, created, map[string]any{"content": *r.Token}, nil))
			if flusher != nil {
				flusher.Flush()
			}
		}
		return true
	})

	if streamErr != "" {
		encodedErr, _ := json.Marshal(map[string]any{"error": map[string]any{"message": streamErr, "type": "upstream_error"}})
		_, _ = io.WriteString(w, "data: "+string(encodedErr)+"\n\n")
	}
	_, _ = io.WriteString(w, grokWChunk(chunkID, model, created, map[string]any{}, "stop"))
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
	return nil
}

// ProbeGrokWeb verifies the session cookie without spending a chat turn. The
// session endpoint answers {"status":"unauthenticated"} for anonymous visitors,
// so a signed-in account is the only thing that changes the answer.
func ProbeGrokWeb(ctx context.Context, client *http.Client, credential string) error {
	if client == nil {
		client = http.DefaultClient
	}
	cookie := grokWCookieHeader(credential)
	if cookie == "" {
		return fmt.Errorf("grok-web: empty session cookie")
	}

	base := grokWBase()
	sessionURL := strings.Replace(grokWSessionURL, grokWHost, base, 1)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sessionURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", grokWUserAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cookie", cookie)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("grok-web: session probe failed: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("grok-web: session probe returned HTTP %d", resp.StatusCode)
	}
	if strings.Contains(strings.ToLower(string(raw)), "unauthenticated") {
		return fmt.Errorf("grok-web: the cookie is not signed in to grok.com")
	}
	return nil
}

// ---- media generation ----

// GrokMediaRequest is one image or video generation call.
type GrokMediaRequest struct {
	Prompt   string
	Kind     string // "image" or "video"
	Size     string
	Duration int
}

// GrokMediaResult is the generated asset.
type GrokMediaResult struct {
	Bytes []byte
	Mime  string
}

// grokIsVideoURL reports whether a string ends in an mp4 reference. The check
// deliberately mirrors upstream's `\.mp4(\?|#|$)`: a stringified JSON blob that
// merely mentions ".mp4" inside a quoted field is not itself the asset URL, so
// it must fail here and be recursed into instead.
func grokIsVideoURL(s string) bool {
	low := strings.ToLower(s)
	for offset := 0; ; {
		i := strings.Index(low[offset:], ".mp4")
		if i < 0 {
			return false
		}
		pos := offset + i + len(".mp4")
		if pos == len(low) || low[pos] == '?' || low[pos] == '#' {
			return true
		}
		offset = pos
	}
}

// grokFindVideoURL deep-scans the NDJSON reply for the finished mp4. The exact
// chunk shape is a client-build detail, so every string in every nested object
// is inspected, stringified JSON payloads included.
func grokFindVideoURL(text string) string {
	found := ""
	var visit func(value any, depth int)
	visit = func(value any, depth int) {
		if depth > 12 {
			return
		}
		switch v := value.(type) {
		case string:
			if grokIsVideoURL(v) {
				found = v
				return
			}
			trimmed := strings.TrimSpace(v)
			if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
				var nested any
				if json.Unmarshal([]byte(trimmed), &nested) == nil {
					visit(nested, depth+1)
				}
			}
		case []any:
			for _, item := range v {
				visit(item, depth+1)
			}
		case map[string]any:
			for _, item := range v {
				visit(item, depth+1)
			}
		}
	}
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "{") {
			continue
		}
		var outer any
		if json.Unmarshal([]byte(trimmed), &outer) != nil {
			continue
		}
		visit(outer, 0)
	}
	return found
}

// grokFinalImageURL walks the reply for the finished image chunk.
func grokFinalImageURL(text string) (string, string) {
	imageURL, mime := "", ""
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "{") {
			continue
		}
		var outer struct {
			Result *struct {
				Response *struct {
					CardAttachment *struct {
						JSONData string `json:"jsonData"`
					} `json:"cardAttachment"`
				} `json:"response"`
			} `json:"result"`
		}
		if json.Unmarshal([]byte(trimmed), &outer) != nil {
			continue
		}
		if outer.Result == nil || outer.Result.Response == nil || outer.Result.Response.CardAttachment == nil {
			continue
		}
		var inner struct {
			ImageChunk *struct {
				Progress float64 `json:"progress"`
				ImageURL string  `json:"imageUrl"`
				MimeType string  `json:"mimeType"`
			} `json:"image_chunk"`
		}
		if json.Unmarshal([]byte(outer.Result.Response.CardAttachment.JSONData), &inner) != nil {
			continue
		}
		if inner.ImageChunk != nil && inner.ImageChunk.Progress >= 100 && inner.ImageChunk.ImageURL != "" {
			imageURL = inner.ImageChunk.ImageURL
			mime = inner.ImageChunk.MimeType
		}
	}
	return imageURL, mime
}

// GenerateGrokWebMedia runs one Grok Imagine turn.
func GenerateGrokWebMedia(ctx context.Context, client *http.Client, credential string, in GrokMediaRequest) (*GrokMediaResult, error) {
	if client == nil {
		client = http.DefaultClient
	}
	prompt := strings.TrimSpace(in.Prompt)
	if prompt == "" {
		return nil, fmt.Errorf("grok-web: prompt is required for media generation")
	}
	if in.Kind != "image" && in.Kind != "video" {
		return nil, fmt.Errorf("grok-web: supports image and video generation only")
	}
	cookie := grokWCookieHeader(credential)
	if cookie == "" {
		return nil, fmt.Errorf("grok-web: missing grok.com session cookie — sign in through browser login")
	}

	var payload map[string]any
	if in.Kind == "video" {
		aspect := "16:9"
		if grokIsAspectRatio(in.Size) {
			aspect = in.Size
		}
		duration := in.Duration
		if duration <= 0 {
			duration = 6
		}
		payload = map[string]any{
			"modelName":            "imagine-video-gen",
			"message":              prompt + " --mode=custom",
			"enableImageStreaming": true,
			"enableSideBySide":     true,
			"sendFinalMetadata":    true,
			"responseMetadata": map[string]any{
				"experiments":         []any{},
				"modelConfigOverride": map[string]any{"modelMap": map[string]any{}},
			},
			"mediaGenInput": map[string]any{
				"textToVideo": map[string]any{
					"prompt":         prompt,
					"aspectRatio":    aspect,
					"duration":       duration,
					"resolutionName": grokWVideoResolution,
				},
			},
			"kind": "CONVERSATION_KIND_IMAGINE",
		}
	} else {
		message := "Generate an image: " + prompt
		if in.Size != "" {
			message = fmt.Sprintf("Generate an image (%s): %s", in.Size, prompt)
		}
		payload = grokChatPayload(grokMode{grokWModelName, "MODEL_MODE_FAST", false}, message)
		payload["enableImageGeneration"] = true
		payload["enableImageStreaming"] = true
		payload["imageGenerationCount"] = 1
	}

	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("grok-web: could not encode the media request: %w", err)
	}

	timeout := grokWImageTimeout
	if in.Kind == "video" {
		timeout = grokWVideoTimeout
	}
	requestCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(requestCtx, http.MethodPost, grokWChatURL(), bytes.NewReader(encoded))
	if err != nil {
		return nil, err
	}
	for k, v := range grokWHeaders(cookie) {
		httpReq.Header.Set(k, v)
	}
	httpReq.Header.Set("Accept", "text/event-stream")

	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("grok-web: media request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("grok-web: media request returned HTTP %d: %s", resp.StatusCode, truncateString(string(raw), 200))
	}

	text := string(raw)
	var assetURL, mime string
	if in.Kind == "video" {
		assetURL = grokFindVideoURL(text)
		mime = "video/mp4"
		if assetURL == "" {
			return nil, fmt.Errorf("grok-web: no video asset in the reply — the daily video quota may be exhausted, or the prompt was moderated")
		}
	} else {
		path, chunkMime := grokFinalImageURL(text)
		if path == "" {
			return nil, fmt.Errorf("grok-web: no completed image in the reply — the prompt may have been moderated, or image generation is unavailable for this account")
		}
		assetURL = path
		mime = chunkMime
		if mime == "" {
			mime = "image/jpeg"
		}
	}
	if !strings.HasPrefix(assetURL, "http") {
		assetURL = grokAssetsBase() + "/" + strings.TrimPrefix(assetURL, "/")
	}

	dlCtx, cancelDl := context.WithTimeout(ctx, 120*time.Second)
	defer cancelDl()
	dlReq, err := http.NewRequestWithContext(dlCtx, http.MethodGet, assetURL, nil)
	if err != nil {
		return nil, err
	}
	dlReq.Header.Set("User-Agent", grokWUserAgent)
	dlReq.Header.Set("Referer", "https://grok.com/")
	dlReq.Header.Set("Cookie", cookie)
	dlResp, err := client.Do(dlReq)
	if err != nil {
		return nil, fmt.Errorf("grok-web: asset download failed: %w", err)
	}
	defer dlResp.Body.Close()
	if dlResp.StatusCode >= 400 {
		return nil, fmt.Errorf("grok-web: asset download returned HTTP %d", dlResp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(dlResp.Body, 64<<20))
	if err != nil {
		return nil, fmt.Errorf("grok-web: could not read the asset: %w", err)
	}
	return &GrokMediaResult{Bytes: data, Mime: mime}, nil
}

func grokIsAspectRatio(s string) bool {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 2 {
		return false
	}
	for _, p := range parts {
		if p == "" || len(p) > 2 {
			return false
		}
		for _, r := range p {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}

func truncateString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
