package executor

// DeepSeek Web transport: chat.deepseek.com's private web API, authenticated by
// the account `userToken` instead of an API key.
//
// Three upstream facts shape this file:
//   - Auth is a two-step exchange: the long-lived userToken buys a short-lived
//     access token via /api/v0/users/current.
//   - Completion is gated by a DeepSeekHashV1 proof-of-work header, freshly
//     solved per attempt.
//   - The endpoint takes one flat `prompt` string, not a messages array, and
//     answers with its own SSE dialect (`{p,o,v}` events), not OpenAI chunks.
//
// Ported from 9router open-sse/executors/deepseek-web.js. Tool calling is not
// ported; requests carrying `tools` are rejected explicitly instead of being
// silently downgraded.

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
	"strconv"
	"strings"
	"sync"
	"time"

	"lamrouter/internal/log"
	"lamrouter/internal/proxy"
)

const (
	dsWebHost          = "https://chat.deepseek.com"
	dsWebPowTargetPath = "/api/v0/chat/completion"
	dsWebUserAgent     = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/149.0.0.0 Safari/537.36"
	dsWebClientVersion = "2.0.0"
	dsTokenTTL         = time.Hour
	dsAutoHistoryWin   = 20
)

// dsWebBase resolves the DeepSeek web origin. The env override exists so an
// operator can route through a relay and so tests can point at a local server.
func dsWebBase() string {
	if v := strings.TrimSpace(os.Getenv("DEEPSEEK_WEB_BASE_URL")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return dsWebHost
}

func dsWebAPI() string           { return dsWebBase() + "/api" }
func dsWebCompletionURL() string { return dsWebAPI() + "/v0/chat/completion" }

// dsWebHeaders mirrors the fingerprint chat.deepseek.com's own client sends.
func dsWebHeaders() map[string]string {
	base := dsWebBase()
	return map[string]string{
		"Accept":             "*/*",
		"Accept-Language":    "en-US,en;q=0.9",
		"Origin":             base,
		"Referer":            base + "/",
		"User-Agent":         dsWebUserAgent,
		"X-Client-Bundle-Id": "com.deepseek.chat",
		"X-Client-Locale":    "en-US",
		"X-Client-Platform":  "web",
		"X-Client-Version":   dsWebClientVersion,
	}
}

// ---- credentials ----

// dsExtractUserToken accepts either the raw token or DeepSeek's JSON-wrapped
// form ({"value":"..."}). A wrapper with a null value is a guest session, not a
// credential, so it resolves to empty.
func dsExtractUserToken(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "{") {
		var wrapped struct {
			Value json.RawMessage `json:"value"`
		}
		if err := json.Unmarshal([]byte(s), &wrapped); err == nil && len(wrapped.Value) > 0 {
			var value string
			if err := json.Unmarshal(wrapped.Value, &value); err != nil {
				return ""
			}
			return value
		}
	}
	return strings.Trim(s, `"`)
}

type dsCachedToken struct {
	accessToken string
	expiresAt   time.Time
}

var dsTokenCache = struct {
	mu sync.Mutex
	m  map[string]dsCachedToken
}{m: map[string]dsCachedToken{}}

// dsAPIError carries DeepSeek's application-level code from a 200 response body.
type dsAPIError struct {
	Code int
	Msg  string
}

func (e *dsAPIError) Error() string {
	return fmt.Sprintf("deepseek code %d: %s", e.Code, e.Msg)
}

// dsStatusForCode maps DeepSeek application codes to the status a client expects.
func dsStatusForCode(code int) int {
	switch code {
	case 40003:
		return http.StatusUnauthorized
	case 40002:
		return http.StatusTooManyRequests
	default:
		if code >= 40000 && code < 50000 {
			return http.StatusBadGateway
		}
		return http.StatusBadGateway
	}
}

// dsEnvelope is the shared {code,msg,data:{biz_data:{...}}} shape.
type dsEnvelope struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

func dsBizData(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var outer struct {
		BizData json.RawMessage `json:"biz_data"`
	}
	if err := json.Unmarshal(raw, &outer); err != nil {
		return raw
	}
	if len(outer.BizData) > 0 {
		return outer.BizData
	}
	return raw
}

func dsDoJSON(ctx context.Context, client *http.Client, method, url, bearer string, payload any, extra map[string]string) (json.RawMessage, error) {
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("marshal payload: %w", err)
		}
		body = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	for k, v := range dsWebHeaders() {
		req.Header.Set(k, v)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request %s: %w", url, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("read %s response: %w", url, err)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, &proxy.UpstreamError{StatusCode: resp.StatusCode, Body: raw}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &proxy.UpstreamError{StatusCode: resp.StatusCode, Body: raw}
	}

	var env dsEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("decode %s response: %w", url, err)
	}
	if env.Code != 0 {
		msg := env.Msg
		if msg == "" {
			msg = "unknown DeepSeek error"
		}
		return nil, &dsAPIError{Code: env.Code, Msg: msg}
	}
	return dsBizData(env.Data), nil
}

// dsAcquireAccessToken exchanges the account userToken for a short-lived access
// token, cached for the token's advertised hour.
func dsAcquireAccessToken(ctx context.Context, client *http.Client, userToken string) (string, error) {
	dsTokenCache.mu.Lock()
	cached, ok := dsTokenCache.m[userToken]
	dsTokenCache.mu.Unlock()
	if ok && cached.expiresAt.After(time.Now()) {
		return cached.accessToken, nil
	}

	biz, err := dsDoJSON(ctx, client, http.MethodGet, dsWebAPI()+"/v0/users/current", userToken, nil, nil)
	if err != nil {
		if ae, isAPI := err.(*dsAPIError); isAPI && ae.Code == 40003 {
			dsTokenCache.mu.Lock()
			delete(dsTokenCache.m, userToken)
			dsTokenCache.mu.Unlock()
			return "", fmt.Errorf("DeepSeek rejected the userToken (%s) — copy a fresh userToken from chat.deepseek.com localStorage", ae.Msg)
		}
		return "", err
	}

	var cur struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(biz, &cur); err != nil || cur.Token == "" {
		return "", fmt.Errorf("DeepSeek returned no access token")
	}

	dsTokenCache.mu.Lock()
	if len(dsTokenCache.m) > 100 {
		dsTokenCache.m = map[string]dsCachedToken{}
	}
	dsTokenCache.m[userToken] = dsCachedToken{accessToken: cur.Token, expiresAt: time.Now().Add(dsTokenTTL)}
	dsTokenCache.mu.Unlock()
	return cur.Token, nil
}

// ---- fake browser cookie ----

func dsRandomHex(n int) string {
	buf := make([]byte, (n+1)/2)
	if _, err := rand.Read(buf); err != nil {
		return strings.Repeat("0", n)
	}
	return hex.EncodeToString(buf)[:n]
}

func dsFakeUUID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "00000000-0000-4000-8000-000000000000"
	}
	buf[6] = (buf[6] & 0x0f) | 0x40
	buf[8] = (buf[8] & 0x3f) | 0x80
	h := hex.EncodeToString(buf)
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}

// dsFakeCookie matches the third-party cookies the DeepSeek web client carries.
func dsFakeCookie() string {
	ts := time.Now().UnixMilli()
	return fmt.Sprintf("intercom-HWWAFSESTIME=%d; HWWAFSESID=%s; Hm_lvt_%s=%d; _frid=%s",
		ts, dsRandomHex(18), dsFakeUUID(), ts/1000, dsFakeUUID())
}

// ---- sessions ----

func dsCreateSession(ctx context.Context, client *http.Client, accessToken string) (string, error) {
	biz, err := dsDoJSON(ctx, client, http.MethodPost, dsWebAPI()+"/v0/chat_session/create",
		accessToken, struct{}{}, map[string]string{"Cookie": dsFakeCookie()})
	if err != nil {
		return "", err
	}
	var payload struct {
		ChatSession struct {
			ID string `json:"id"`
		} `json:"chat_session"`
	}
	if err := json.Unmarshal(biz, &payload); err != nil || payload.ChatSession.ID == "" {
		return "", fmt.Errorf("DeepSeek returned no chat session id")
	}
	return payload.ChatSession.ID, nil
}

func dsDeleteSession(ctx context.Context, client *http.Client, accessToken, sessionID string) {
	if sessionID == "" {
		return
	}
	delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, _ = dsDoJSON(delCtx, client, http.MethodPost, dsWebAPI()+"/v0/chat_session/delete",
		accessToken, map[string]any{"chat_session_id": sessionID}, nil)
}

// ---- proof of work ----

type dsPowChallenge struct {
	Algorithm  string `json:"algorithm"`
	Challenge  string `json:"challenge"`
	Salt       string `json:"salt"`
	Signature  string `json:"signature"`
	Difficulty int    `json:"difficulty"`
	ExpireAt   int64  `json:"expire_at"`
	TargetPath string `json:"target_path"`
}

func dsFetchPowChallenge(ctx context.Context, client *http.Client, accessToken, targetPath string) (*dsPowChallenge, error) {
	biz, err := dsDoJSON(ctx, client, http.MethodPost, dsWebAPI()+"/v0/chat/create_pow_challenge",
		accessToken, map[string]any{"target_path": targetPath}, nil)
	if err != nil {
		return nil, err
	}
	var wrapper struct {
		Challenge dsPowChallenge `json:"challenge"`
	}
	if err := json.Unmarshal(biz, &wrapper); err != nil {
		return nil, fmt.Errorf("decode pow challenge: %w", err)
	}
	ch := wrapper.Challenge
	if ch.Algorithm != "DeepSeekHashV1" {
		return nil, fmt.Errorf("unsupported DeepSeek PoW algorithm %q", ch.Algorithm)
	}
	if ch.TargetPath == "" {
		ch.TargetPath = targetPath
	}
	return &ch, nil
}

// dsPowAnswer solves the challenge and returns the base64 header value.
func dsPowAnswer(ch *dsPowChallenge) (string, error) {
	prefix := fmt.Sprintf("%s_%d_", ch.Salt, ch.ExpireAt)
	if ch.Difficulty < 1 || ch.Difficulty > dsMaxDifficulty {
		return "", fmt.Errorf("pow difficulty %d out of range", ch.Difficulty)
	}
	nonce, err := dsSolvePow(prefix, ch.Challenge, ch.Difficulty)
	if err != nil {
		return "", err
	}
	if nonce < 0 {
		return "", fmt.Errorf("pow solution not found within difficulty %d", ch.Difficulty)
	}
	answer, err := json.Marshal(map[string]any{
		"algorithm":   ch.Algorithm,
		"challenge":   ch.Challenge,
		"salt":        ch.Salt,
		"answer":      nonce,
		"signature":   ch.Signature,
		"target_path": ch.TargetPath,
	})
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(answer), nil
}

// ---- prompt building ----

// dsMessageText flattens OpenAI message content (string or parts array) to text.
func dsMessageText(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		var parts []string
		for _, part := range v {
			m, ok := part.(map[string]any)
			if !ok {
				continue
			}
			if text, ok := m["text"].(string); ok && text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

// dsMessagesToPrompt builds the single prompt string the web API accepts.
func dsMessagesToPrompt(messages []any, historyWindow int) string {
	if len(messages) == 0 {
		return ""
	}

	type turn struct {
		role string
		text string
	}
	var systemParts []string
	var conversation []turn
	toolNames := map[string]string{}
	lastUser := ""

	for _, raw := range messages {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		text := strings.TrimSpace(dsMessageText(m["content"]))

		switch role {
		case "system":
			if text != "" {
				systemParts = append(systemParts, text)
			}
		case "user", "assistant":
			if text != "" {
				conversation = append(conversation, turn{role: role, text: text})
			}
			if role == "user" {
				lastUser = text
			}
			if calls, ok := m["tool_calls"].([]any); ok {
				for _, c := range calls {
					cm, ok := c.(map[string]any)
					if !ok {
						continue
					}
					id, _ := cm["id"].(string)
					fn, _ := cm["function"].(map[string]any)
					name, _ := fn["name"].(string)
					if id != "" && name != "" {
						toolNames[id] = name
					}
				}
			}
		case "tool":
			if text != "" {
				name := ""
				if id, ok := m["tool_call_id"].(string); ok {
					name = toolNames[id]
				}
				if name == "" {
					if n, ok := m["name"].(string); ok {
						name = n
					}
				}
				if name == "" {
					name = "tool"
				}
				conversation = append(conversation, turn{role: "tool", text: fmt.Sprintf("(%s) %s", name, text)})
			}
		}
	}

	var parts []string
	if len(systemParts) > 0 {
		parts = append(parts, strings.Join(systemParts, "\n\n"))
	}

	window := historyWindow
	if window <= 0 && len(conversation) > 1 {
		window = dsAutoHistoryWin
	}
	if window > 0 && len(conversation) > 1 {
		recent := conversation
		if len(recent) > window {
			recent = recent[len(recent)-window:]
		}
		var lines []string
		for _, t := range recent {
			switch t.role {
			case "assistant":
				lines = append(lines, "Assistant: "+t.text)
			case "tool":
				lines = append(lines, "Tool result "+t.text)
			default:
				lines = append(lines, "User: "+t.text)
			}
		}
		parts = append(parts, strings.Join(lines, "\n\n"))
	} else if lastUser != "" {
		parts = append(parts, lastUser)
	}

	return dsStripImages(strings.Join(parts, "\n\n"))
}

// dsStripImages drops markdown image embeds the text-only endpoint cannot use.
func dsStripImages(s string) string {
	for {
		start := strings.Index(s, "![")
		if start < 0 {
			return s
		}
		close := strings.Index(s[start:], "](")
		if close < 0 {
			return s
		}
		end := strings.Index(s[start+close:], ")")
		if end < 0 {
			return s
		}
		s = s[:start] + s[start+close+end+1:]
	}
}

// ---- stream shaping ----

func dsIsThinkingModel(model string) bool {
	m := strings.ToLower(model)
	return strings.Contains(m, "think") || strings.Contains(m, "r1") || strings.Contains(m, "reason")
}

func dsIsSearchModel(model string) bool {
	m := strings.ToLower(model)
	return strings.Contains(m, "search") || strings.Contains(m, "fold")
}

// dsCleanToken strips DeepSeek's inline status markers from content fragments.
func dsCleanToken(text string) string {
	text = strings.ReplaceAll(text, "FINISHED", "")
	for _, marker := range []string{"SEARCHING", "WEB_SEARCH", "SEARCH"} {
		if strings.HasPrefix(text, marker) {
			text = strings.TrimLeft(text[len(marker):], " ")
			break
		}
	}
	return text
}

func dsFormatContent(raw, model string) string {
	text := dsCleanToken(raw)
	if !dsIsSearchModel(model) {
		return text
	}
	return strings.ReplaceAll(text, "[citation:", "[")
}

type dsSearchResult struct {
	Title     string `json:"title"`
	URL       string `json:"url"`
	CiteIndex int    `json:"cite_index"`
}

// dsStreamState accumulates per-request stream bookkeeping.
type dsStreamState struct {
	model       string
	path        string
	roleSent    bool
	finished    bool
	searchHits  []dsSearchResult
	contentBuf  strings.Builder
	thinkingBuf strings.Builder
}

func (st *dsStreamState) chunk(delta map[string]any, finish any, created int64, id string) string {
	payload := map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   st.model,
		"choices": []map[string]any{{
			"index":         0,
			"delta":         delta,
			"finish_reason": finish,
			"logprobs":      nil,
		}},
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	return "data: " + string(encoded) + "\n\n"
}

func (st *dsStreamState) ensureRole(created int64, id string) string {
	if st.roleSent {
		return ""
	}
	st.roleSent = true
	return st.chunk(map[string]any{"role": "assistant", "content": ""}, nil, created, id)
}

// send emits one content or reasoning delta according to the current path.
func (st *dsStreamState) send(raw string, created int64, id string) string {
	text := dsFormatContent(raw, st.model)
	if text == "" {
		return ""
	}
	path := st.path
	if path == "" {
		if dsIsThinkingModel(st.model) {
			path = "thinking"
		} else {
			path = "content"
		}
	}
	out := st.ensureRole(created, id)
	if path == "thinking" {
		st.thinkingBuf.WriteString(text)
		return out + st.chunk(map[string]any{"reasoning_content": text}, nil, created, id)
	}
	st.contentBuf.WriteString(text)
	return out + st.chunk(map[string]any{"content": text}, nil, created, id)
}

func (st *dsStreamState) applyFragment(frag map[string]any, setPath bool) string {
	if setPath {
		switch strings.ToUpper(fmt.Sprint(frag["type"])) {
		case "THINK":
			st.path = "thinking"
		case "ANSWER", "RESPONSE":
			st.path = "content"
		}
	}
	content, _ := frag["content"].(string)
	if content == "" {
		return ""
	}
	if !setPath {
		switch strings.ToUpper(fmt.Sprint(frag["type"])) {
		case "THINK":
			st.path = "thinking"
		case "ANSWER", "RESPONSE":
			st.path = "content"
		}
	}
	return st.send(content, 0, "")
}

// dsHandleEvent converts one {p,o,v} event into OpenAI SSE text.
func (st *dsStreamState) handleEvent(payload string, created int64, id string) string {
	if payload == "[DONE]" {
		st.finished = true
		return ""
	}
	var event struct {
		P string          `json:"p"`
		O string          `json:"o"`
		V json.RawMessage `json:"v"`
	}
	if err := json.Unmarshal([]byte(payload), &event); err != nil {
		return ""
	}

	var out strings.Builder

	// Full response snapshots carry both the fragment list and thinking state.
	var snapshot struct {
		Response struct {
			ThinkingEnabled *bool            `json:"thinking_enabled"`
			Fragments       []map[string]any `json:"fragments"`
		} `json:"response"`
	}
	if len(event.V) > 0 && bytes.Contains(event.V, []byte(`"response"`)) {
		if err := json.Unmarshal(event.V, &snapshot); err == nil && snapshot.Response.ThinkingEnabled != nil {
			if *snapshot.Response.ThinkingEnabled {
				st.path = "thinking"
			} else {
				st.path = "content"
			}
			for _, frag := range snapshot.Response.Fragments {
				out.WriteString(st.applyFragment(frag, false))
			}
		}
	}

	switch event.P {
	case "response/fragments":
		var frags []map[string]any
		if err := json.Unmarshal(event.V, &frags); err == nil {
			for _, frag := range frags {
				out.WriteString(st.applyFragment(frag, true))
			}
		} else {
			var one map[string]any
			if err := json.Unmarshal(event.V, &one); err == nil {
				out.WriteString(st.applyFragment(one, true))
			}
		}
		return out.String()

	case "response/search_status":
		return out.String()

	case "response/search_results":
		var results []dsSearchResult
		if err := json.Unmarshal(event.V, &results); err == nil {
			if event.O != "BATCH" {
				st.searchHits = results
			} else {
				var ops []struct {
					P string `json:"p"`
					V int    `json:"v"`
				}
				if err := json.Unmarshal(event.V, &ops); err == nil {
					for _, op := range ops {
						parts := strings.Split(op.P, "/")
						if len(parts) != 2 || parts[1] != "cite_index" {
							continue
						}
						idx, err := strconv.Atoi(parts[0])
						if err != nil || idx < 0 || idx >= len(st.searchHits) {
							continue
						}
						st.searchHits[idx].CiteIndex = op.V
					}
				}
			}
		}
		return out.String()

	case "response/status":
		var status string
		if err := json.Unmarshal(event.V, &status); err == nil && status == "FINISHED" {
			st.finished = true
		}
		return out.String()
	}

	// Plain string deltas and the older array-of-entries shape.
	var asString string
	if err := json.Unmarshal(event.V, &asString); err == nil && asString != "" {
		out.WriteString(st.send(asString, created, id))
		return out.String()
	}
	var asEntries []struct {
		V []map[string]any `json:"v"`
	}
	if event.P == "response" && json.Unmarshal(event.V, &asEntries) == nil {
		for _, entry := range asEntries {
			var joined strings.Builder
			for _, item := range entry.V {
				if c, ok := item["content"].(string); ok {
					joined.WriteString(c)
				}
			}
			if joined.Len() > 0 {
				out.WriteString(st.send(joined.String(), created, id))
			}
		}
	}
	return out.String()
}

func (st *dsStreamState) citations() string {
	if len(st.searchHits) == 0 || strings.Contains(strings.ToLower(st.model), "search-silent") {
		return ""
	}
	ordered := make([]dsSearchResult, 0, len(st.searchHits))
	for _, r := range st.searchHits {
		if r.CiteIndex > 0 {
			ordered = append(ordered, r)
		}
	}
	for i := 0; i < len(ordered); i++ {
		for j := i + 1; j < len(ordered); j++ {
			if ordered[j].CiteIndex < ordered[i].CiteIndex {
				ordered[i], ordered[j] = ordered[j], ordered[i]
			}
		}
	}
	var lines []string
	for _, r := range ordered {
		lines = append(lines, fmt.Sprintf("[%d]: [%s](%s)", r.CiteIndex, r.Title, r.URL))
	}
	return strings.Join(lines, "\n")
}

// finalize emits the closing content/citation/stop chunks exactly once.
func (st *dsStreamState) finalize(created int64, id string) string {
	if st.roleSent {
		// nothing to reset; finalize is guarded by the caller
	}
	var out strings.Builder
	if cites := st.citations(); cites != "" {
		out.WriteString(st.ensureRole(created, id))
		out.WriteString(st.chunk(map[string]any{"content": "\n\n" + cites}, nil, created, id))
	}
	out.WriteString(st.ensureRole(created, id))
	out.WriteString(st.chunk(map[string]any{}, "stop", created, id))
	out.WriteString("data: [DONE]\n\n")
	return out.String()
}

// ---- request parsing ----

type dsWebRequest struct {
	Model           string `json:"model"`
	Stream          *bool  `json:"stream"`
	ThinkingEnabled bool   `json:"thinking_enabled"`
	Thinking        bool   `json:"thinking"`
	SearchEnabled   bool   `json:"search_enabled"`
	Search          bool   `json:"search"`
	WebSearch       bool   `json:"web_search"`
	ReasoningEffort string `json:"reasoning_effort"`
}

// DeepSeekWebModelIDs returns the ids this transport serves. The web endpoint
// takes one model class plus a thinking flag and a search flag, so each id names
// a combination of those three rather than a separate upstream model.
func DeepSeekWebModelIDs() []string {
	return []string{
		"deepseek-v4-pro",
		"deepseek-v4-pro-think",
		"deepseek-v4-pro-search",
		"deepseek-v4-pro-think-search",
		"deepseek-v4-flash",
		"deepseek-v4-flash-think",
		"deepseek-v4-flash-search",
		"deepseek-v4-flash-think-search",
		"deepseek-chat",
		"deepseek-reasoner",
		"DeepSeek-R1",
		"DeepSeek-R1-Search",
		"DeepSeek-V3.2",
		"DeepSeek-Search",
	}
}

func dsModelOptions(model string, r *dsWebRequest) (modelType string, thinking, search bool) {
	m := strings.ToLower(model)
	modelType = "default"
	if strings.Contains(m, "pro") || strings.Contains(m, "expert") {
		modelType = "expert"
	}
	thinking = strings.Contains(m, "r1") || strings.Contains(m, "think") ||
		strings.Contains(m, "reason") || r.ThinkingEnabled || r.Thinking || r.ReasoningEffort != ""
	search = strings.Contains(m, "search") || r.SearchEnabled || r.Search || r.WebSearch
	return modelType, thinking, search
}

// ForwardDeepSeekWeb routes a chat completion through the DeepSeek web transport.
func ForwardDeepSeekWeb(w http.ResponseWriter, req *Request) error {
	ctx := req.Ctx
	if ctx == nil {
		ctx = context.Background()
	}

	var parsed dsWebRequest
	if err := json.Unmarshal(req.Body, &parsed); err != nil {
		return &proxy.UpstreamError{StatusCode: http.StatusBadRequest, Body: []byte(`{"error":{"message":"deepseek-web: invalid JSON body"}}`)}
	}

	var body struct {
		Messages []any `json:"messages"`
		Tools    []any `json:"tools"`
	}
	if err := json.Unmarshal(req.Body, &body); err != nil {
		return &proxy.UpstreamError{StatusCode: http.StatusBadRequest, Body: []byte(`{"error":{"message":"deepseek-web: invalid JSON body"}}`)}
	}
	if len(body.Tools) > 0 {
		msg := `{"error":{"message":"deepseek-web: tool calling is not ported yet; use a provider with native tool support","type":"upstream_error"}}`
		return &proxy.UpstreamError{StatusCode: http.StatusBadRequest, Body: []byte(msg)}
	}

	userToken := dsExtractUserToken(req.APIKey)
	if userToken == "" {
		msg := `{"error":{"message":"deepseek-web: missing userToken — paste it from chat.deepseek.com localStorage (DevTools > Application > Local Storage > userToken)","type":"upstream_error"}}`
		return &proxy.UpstreamError{StatusCode: http.StatusBadRequest, Body: []byte(msg)}
	}

	model := strings.TrimSpace(parsed.Model)
	if model == "" {
		model = req.ModelName
	}
	if model == "" {
		model = "deepseek-web"
	}
	modelType, thinking, search := dsModelOptions(model, &parsed)

	historyWindow := 0
	if req.SessionID != "" {
		if n, err := strconv.Atoi(req.SessionID); err == nil && n > 0 {
			historyWindow = n
		}
	}
	prompt := dsMessagesToPrompt(body.Messages, historyWindow)

	client := req.Client
	if client == nil {
		client = http.DefaultClient
	}

	accessToken, err := dsAcquireAccessToken(ctx, client, userToken)
	if err != nil {
		return err
	}

	sessionID, err := dsCreateSession(ctx, client, accessToken)
	if err != nil {
		return err
	}
	// Fresh session per request mirrors the upstream default and avoids stale
	// chats that the account owner deleted from the web UI.
	keepSession := false
	defer func() {
		if !keepSession {
			dsDeleteSession(ctx, client, accessToken, sessionID)
		}
	}()

	challenge, err := dsFetchPowChallenge(ctx, client, accessToken, dsWebPowTargetPath)
	if err != nil {
		return err
	}
	answer, err := dsPowAnswer(challenge)
	if err != nil {
		return err
	}

	payload := map[string]any{
		"chat_session_id":   sessionID,
		"parent_message_id": nil,
		"model_type":        modelType,
		"prompt":            prompt,
		"ref_file_ids":      []string{},
		"thinking_enabled":  thinking,
		"search_enabled":    search,
		"preempt":           false,
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("deepseek-web: marshal completion payload: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, dsWebCompletionURL(), bytes.NewReader(encoded))
	if err != nil {
		return fmt.Errorf("deepseek-web: build completion request: %w", err)
	}
	for k, v := range dsWebHeaders() {
		httpReq.Header.Set(k, v)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+accessToken)
	httpReq.Header.Set("X-Ds-Pow-Response", answer)
	httpReq.Header.Set("X-Client-Timezone-Offset", strconv.Itoa(dsTimezoneOffsetSeconds()))
	httpReq.Header.Set("Cookie", dsFakeCookie())
	if parsed.Stream == nil || *parsed.Stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("deepseek-web: completion request failed: %w", err)
	}
	defer resp.Body.Close()

	log.Info("executor", "deepseek-web completion",
		"model", model, "model_type", modelType, "thinking", thinking, "search", search,
		"status", resp.StatusCode, "prompt_bytes", len(prompt))

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return &proxy.UpstreamError{StatusCode: resp.StatusCode, Body: errBody}
	}

	contentType := resp.Header.Get("Content-Type")
	if strings.Contains(contentType, "application/json") {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if err != nil {
			return fmt.Errorf("deepseek-web: read response: %w", err)
		}
		var env dsEnvelope
		if err := json.Unmarshal(raw, &env); err == nil && env.Code != 0 {
			msg, _ := json.Marshal(map[string]any{"error": map[string]any{
				"message": fmt.Sprintf("DeepSeek error %d: %s", env.Code, env.Msg),
				"type":    "upstream_error",
				"code":    env.Code,
			}})
			return &proxy.UpstreamError{StatusCode: dsStatusForCode(env.Code), Body: msg}
		}
		return jsonResponse(ctx, w, bytes.NewReader(raw), req.TranslateResp, req.ResponseBuf)
	}

	stream := parsed.Stream == nil || *parsed.Stream
	created := time.Now().Unix()
	chunkID := fmt.Sprintf("chatcmpl-dsweb-%d", time.Now().UnixNano())

	if !stream {
		st := &dsStreamState{model: model}
		if err := dsCollectAll(resp.Body, st, created, chunkID); err != nil {
			return fmt.Errorf("deepseek-web: read stream: %w", err)
		}
		out := map[string]any{
			"id":      chunkID,
			"object":  "chat.completion",
			"created": created,
			"model":   model,
			"choices": []map[string]any{{
				"index": 0,
				"message": map[string]any{
					"role":              "assistant",
					"content":           st.contentBuf.String(),
					"reasoning_content": st.thinkingBuf.String(),
				},
				"finish_reason": "stop",
				"logprobs":      nil,
			}},
			"usage": map[string]any{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0},
		}
		encodedOut, err := json.Marshal(out)
		if err != nil {
			return fmt.Errorf("deepseek-web: marshal response: %w", err)
		}
		return jsonResponse(ctx, w, bytes.NewReader(encodedOut), req.TranslateResp, req.ResponseBuf)
	}

	pr, pw := io.Pipe()
	go func() {
		defer resp.Body.Close()
		err := dsPumpStream(resp.Body, pw, model, created, chunkID)
		if err != nil {
			pw.CloseWithError(err)
			return
		}
		pw.Close()
	}()

	keepSession = false
	return execSSEStream(w, pr, req)
}

// ProbeDeepSeekWeb validates a userToken by trading it for an access token.
// The login flow calls this before storing a harvested credential, so a token
// that was copied mid-login or already revoked is never saved.
func ProbeDeepSeekWeb(ctx context.Context, client *http.Client, userToken string) error {
	if strings.TrimSpace(dsExtractUserToken(userToken)) == "" {
		return fmt.Errorf("deepseek-web: empty userToken")
	}
	if client == nil {
		client = http.DefaultClient
	}
	_, err := dsAcquireAccessToken(ctx, client, dsExtractUserToken(userToken))
	return err
}

// dsTimezoneOffsetSeconds reports the local UTC offset in seconds, matching the
// JavaScript client's `getTimezoneOffset() * -60`.
func dsTimezoneOffsetSeconds() int {
	_, offset := time.Now().Zone()
	return offset
}

// dsCollectAll drains the upstream stream while accumulating content.
func dsCollectAll(r io.Reader, st *dsStreamState, created int64, chunkID string) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		st.handleEvent(payload, created, chunkID)
	}
	return scanner.Err()
}

// dsPumpStream converts the upstream DeepSeek SSE dialect into OpenAI SSE.
func dsPumpStream(r io.Reader, w io.Writer, model string, created int64, chunkID string) error {
	st := &dsStreamState{model: model}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)

	finished := false
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		if out := st.handleEvent(payload, created, chunkID); out != "" {
			if _, err := io.WriteString(w, out); err != nil {
				return err
			}
		}
		if st.finished {
			finished = true
			break
		}
	}
	if err := scanner.Err(); err != nil && !finished {
		return err
	}
	if _, err := io.WriteString(w, st.finalize(created, chunkID)); err != nil {
		return err
	}
	return nil
}
