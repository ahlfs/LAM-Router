package executor

// Perplexity (perplexity.ai) browser-cookie transport.
//
// The credential is the session cookie from a signed-in browser. The web client
// talks to an internal SSE endpoint that streams typed blocks (plan steps, then
// markdown), so this executor translates those blocks into OpenAI chunks.
//
// Ported from 9router open-sse/executors/perplexity-web.js (v0.5.123).

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"lamrouter/internal/proxy"
)

const (
	pplxAskPath    = "/rest/sse/perplexity_ask"
	pplxAPIVersion = "2.18"
	pplxUserAgent  = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36"
)

// pplxBase returns the origin the web client talks to. Tests point it at a local
// server so the transport can be exercised without an account.
func pplxBase() string {
	if v := strings.TrimSpace(os.Getenv("LAMROUTER_PPLX_BASE_URL")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "https://www.perplexity.ai"
}

func pplxEndpoint() string { return pplxBase() + pplxAskPath }

// pplxModelMap maps a catalog id to [mode, model_preference].
var pplxModelMap = map[string][2]string{
	"pplx-auto":     {"concise", "pplx_pro"},
	"pplx-sonar":    {"copilot", "experimental"},
	"pplx-gpt":      {"copilot", "gpt54"},
	"pplx-gemini":   {"copilot", "gemini31pro_high"},
	"pplx-sonnet":   {"copilot", "claude46sonnet"},
	"pplx-opus":     {"copilot", "claude46opus"},
	"pplx-nemotron": {"copilot", "nv_nemotron_3_super"},
}

// pplxThinkingMap is used when the client asks for reasoning.
var pplxThinkingMap = map[string]string{
	"pplx-gpt":    "gpt54_thinking",
	"pplx-sonnet": "claude46sonnetthinking",
	"pplx-opus":   "claude46opusthinking",
}

// PerplexityModelIDs returns the catalog ids this executor serves.
func PerplexityModelIDs() []string {
	ids := make([]string, 0, len(pplxModelMap))
	for id := range pplxModelMap {
		ids = append(ids, id)
	}
	return ids
}

var (
	pplxGrokTag  = regexp.MustCompile(`(?s)<grok:[^>]*>.*?</grok:[^>]*>`)
	pplxGrokSelf = regexp.MustCompile(`<grok:[^>]*/>`)
	pplxXMLDecl  = regexp.MustCompile(`<\?xml[^?]*\?>`)
	pplxRespTag  = regexp.MustCompile(`(?i)</?response\b[^>]*>`)
	pplxMultiNL  = regexp.MustCompile(`\n{3,}`)
)

// pplxSanitize strips the markup Perplexity's own renderer hides.
func pplxSanitize(s string) string {
	if s == "" {
		return s
	}
	s = pplxXMLDecl.ReplaceAllString(s, "")
	s = pplxRespTag.ReplaceAllString(s, "")
	s = pplxGrokTag.ReplaceAllString(s, "")
	s = pplxGrokSelf.ReplaceAllString(s, "")
	return pplxMultiNL.ReplaceAllString(s, "\n\n")
}

type pplxMessagePart struct {
	Role    string
	Content string
}

// pplxParseMessages splits an OpenAI message list into the system preamble, the
// prior turns, and the question being asked now.
func pplxParseMessages(messages []any) (system string, history []pplxMessagePart, current string) {
	var sys strings.Builder
	for _, raw := range messages {
		msg, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role := fmt.Sprint(msg["role"])
		if role == "developer" {
			role = "system"
		}
		text := pplxContentText(msg["content"])
		if strings.TrimSpace(text) == "" {
			continue
		}
		switch role {
		case "system":
			sys.WriteString(text + "\n")
		case "user", "assistant":
			history = append(history, pplxMessagePart{Role: role, Content: text})
		}
	}
	if n := len(history); n > 0 && history[n-1].Role == "user" {
		current = history[n-1].Content
		history = history[:n-1]
	}
	return sys.String(), history, current
}

// pplxContentText flattens string or parts-array content into text.
func pplxContentText(content any) string {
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
			if fmt.Sprint(part["type"]) != "text" {
				continue
			}
			if t, ok := part["text"].(string); ok {
				parts = append(parts, t)
			}
		}
		return strings.Join(parts, " ")
	}
	return ""
}

// pplxSessionCache remembers which backend conversation a follow-up belongs to,
// keyed by the exact prior history. Without it every turn would start a new
// thread and lose Perplexity's context.
var pplxSessionCache = struct {
	sync.Mutex
	entries map[string]pplxSessionEntry
}{entries: map[string]pplxSessionEntry{}}

type pplxSessionEntry struct {
	backendUUID string
	storedAt    time.Time
}

func pplxHistoryKey(history []pplxMessagePart) string {
	if len(history) == 0 {
		return ""
	}
	var b strings.Builder
	for _, h := range history {
		b.WriteString(h.Role + ":" + h.Content + "\n")
	}
	// FNV-1a over the transcript: stable across processes and cheap.
	var hash uint32 = 0x811c9dc5
	for _, c := range []byte(b.String()) {
		hash ^= uint32(c)
		hash *= 0x01000193
	}
	return fmt.Sprintf("%08x", hash)
}

func pplxSessionLookup(history []pplxMessagePart) string {
	key := pplxHistoryKey(history)
	if key == "" {
		return ""
	}
	pplxSessionCache.Lock()
	defer pplxSessionCache.Unlock()
	entry, ok := pplxSessionCache.entries[key]
	if !ok {
		return ""
	}
	if time.Since(entry.storedAt) > time.Hour {
		delete(pplxSessionCache.entries, key)
		return ""
	}
	return entry.backendUUID
}

func pplxSessionStore(history []pplxMessagePart, current, backendUUID string) {
	if backendUUID == "" {
		return
	}
	// The next turn's history is this turn's history plus the question asked
	// and the answer that is being produced now, so key on the prefix that
	// follow-up requests will carry.
	key := pplxHistoryKey(append(append([]pplxMessagePart{}, history...),
		pplxMessagePart{Role: "user", Content: current}))
	if key == "" {
		return
	}
	pplxSessionCache.Lock()
	defer pplxSessionCache.Unlock()
	if len(pplxSessionCache.entries) > 200 {
		for k := range pplxSessionCache.entries {
			delete(pplxSessionCache.entries, k)
			break
		}
	}
	pplxSessionCache.entries[key] = pplxSessionEntry{backendUUID: backendUUID, storedAt: time.Now()}
}

// pplxBuildQuery renders the request's conversation into the single string the
// web endpoint accepts.
func pplxBuildQuery(system string, history []pplxMessagePart, current string, followUpUUID string, tools []any) string {
	if followUpUUID != "" {
		return current
	}
	obj := map[string]any{}
	instructions := make([]string, 0, 3)
	if strings.TrimSpace(system) != "" {
		instructions = append(instructions, strings.TrimSpace(system))
	}
	if hint := pplxToolsHint(tools); hint != "" {
		instructions = append(instructions, hint)
	}
	instructions = append(instructions, "You have built-in web search. Answer questions directly using search results.")
	obj["instructions"] = instructions
	if len(history) > 0 {
		turns := make([]map[string]string, 0, len(history))
		for _, h := range history {
			turns = append(turns, map[string]string{"role": h.Role, "content": h.Content})
		}
		obj["history"] = turns
	}
	obj["query"] = current
	encoded, err := json.Marshal(obj)
	if err != nil {
		return current
	}
	out := string(encoded)
	if len(out) > 96000 {
		out = out[len(out)-96000:]
	}
	return out
}

// pplxToolsHint tells the model which tools exist, because the web endpoint has
// no tool protocol of its own.
func pplxToolsHint(tools []any) string {
	if len(tools) == 0 {
		return ""
	}
	lines := make([]string, 0, len(tools))
	for _, raw := range tools {
		spec, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		fn, ok := spec["function"].(map[string]any)
		if !ok {
			fn = spec
		}
		name := fmt.Sprint(fn["name"])
		desc := fmt.Sprint(fn["description"])
		if idx := strings.Index(desc, "\n"); idx >= 0 {
			desc = desc[:idx]
		}
		if len(desc) > 200 {
			desc = desc[:200]
		}
		lines = append(lines, "- "+name+": "+desc)
	}
	if len(lines) == 0 {
		return ""
	}
	return "Available tools (reference only, cannot invoke):\n" + strings.Join(lines, "\n")
}

// pplxRequestBody builds the wire payload for the SSE endpoint.
func pplxRequestBody(query, mode, modelPref, followUpUUID string) map[string]any {
	now := time.Now()
	zone, offset := now.Zone()
	_ = offset
	return map[string]any{
		"query_str": query,
		"params": map[string]any{
			"query_str":             query,
			"search_focus":          "internet",
			"mode":                  mode,
			"model_preference":      modelPref,
			"sources":               []string{"web"},
			"attachments":           []any{},
			"frontend_uuid":         dsFakeUUID(),
			"frontend_context_uuid": dsFakeUUID(),
			"version":               pplxAPIVersion,
			"language":              "en-US",
			"timezone":              zone,
			"search_recency_filter": nil,
			"is_incognito":          true,
			"use_schematized_api":   true,
			"last_backend_uuid":     nilIfEmpty(followUpUUID),
		},
	}
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// pplxEvent is the subset of the block stream this executor needs.
type pplxEvent struct {
	BackendUUID  string `json:"backend_uuid"`
	ErrorCode    string `json:"error_code"`
	ErrorMessage string `json:"error_message"`
	Status       string `json:"status"`
	Final        bool   `json:"final"`
	Text         string `json:"text"`
	Blocks       []struct {
		IntendedUsage string `json:"intended_usage"`
		MarkdownBlock *struct {
			Progress string   `json:"progress"`
			Chunks   []string `json:"chunks"`
		} `json:"markdown_block"`
		PlanBlock *struct {
			Goals []struct {
				Description string `json:"description"`
			} `json:"goals"`
			Steps []struct {
				StepType         string `json:"step_type"`
				SearchWebContent *struct {
					Queries []struct {
						Query string `json:"query"`
					} `json:"queries"`
				} `json:"search_web_content"`
				ReadResultsContent *struct {
					URLs []string `json:"urls"`
				} `json:"read_results_content"`
			} `json:"steps"`
		} `json:"plan_block"`
	} `json:"blocks"`
}

// pplxStreamState accumulates one answer across SSE events.
type pplxStreamState struct {
	model       string
	full        string
	seenLen     int
	backendUUID string
	thinking    map[string]bool
	roleSent    bool
}

func (st *pplxStreamState) chunk(delta map[string]any, finish any, created int64, id string) string {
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

func (st *pplxStreamState) ensureRole(created int64, id string) string {
	if st.roleSent {
		return ""
	}
	st.roleSent = true
	return st.chunk(map[string]any{"role": "assistant", "content": ""}, nil, created, id)
}

// apply consumes one event and returns the SSE text to emit.
func (st *pplxStreamState) apply(ev pplxEvent, created int64, id string) (string, bool) {
	if ev.BackendUUID != "" {
		st.backendUUID = ev.BackendUUID
	}
	var out strings.Builder

	for _, block := range ev.Blocks {
		usage := block.IntendedUsage
		if block.PlanBlock != nil && (usage == "pro_search_steps" || usage == "plan") {
			for _, goal := range block.PlanBlock.Goals {
				if goal.Description != "" && !st.thinking[goal.Description] {
					st.thinking[goal.Description] = true
					out.WriteString(st.ensureRole(created, id))
					out.WriteString(st.chunk(map[string]any{"reasoning_content": goal.Description}, nil, created, id))
				}
			}
			for _, step := range block.PlanBlock.Steps {
				switch step.StepType {
				case "SEARCH_WEB":
					if step.SearchWebContent == nil {
						continue
					}
					for _, q := range step.SearchWebContent.Queries {
						label := "Searching: " + q.Query
						if q.Query == "" || st.thinking[label] {
							continue
						}
						st.thinking[label] = true
						out.WriteString(st.ensureRole(created, id))
						out.WriteString(st.chunk(map[string]any{"reasoning_content": label}, nil, created, id))
					}
				case "READ_RESULTS":
					if step.ReadResultsContent == nil {
						continue
					}
					for i, u := range step.ReadResultsContent.URLs {
						if i >= 3 {
							break
						}
						label := "Reading: " + u
						if u == "" || st.thinking[label] {
							continue
						}
						st.thinking[label] = true
						out.WriteString(st.ensureRole(created, id))
						out.WriteString(st.chunk(map[string]any{"reasoning_content": label}, nil, created, id))
					}
				}
			}
		}

		// The block that carries the answer is labelled "ask_text" on the live
		// endpoint and "markdown_block" in the client bundle, so the block's own
		// shape decides, not its intended_usage string.
		if block.MarkdownBlock == nil {
			continue
		}
		chunks := block.MarkdownBlock.Chunks
		if len(chunks) == 0 {
			continue
		}
		if block.MarkdownBlock.Progress == "DONE" {
			// The final block carries the whole answer, so the already-emitted
			// prefix must not repeat.
			st.full = pplxSanitize(strings.Join(chunks, ""))
			continue
		}
		cumulative := pplxSanitize(st.full + strings.Join(chunks, ""))
		if len(cumulative) > st.seenLen {
			delta := cumulative[st.seenLen:]
			st.full = cumulative
			st.seenLen = len(cumulative)
			out.WriteString(st.ensureRole(created, id))
			out.WriteString(st.chunk(map[string]any{"content": delta}, nil, created, id))
		}
	}

	if len(ev.Blocks) == 0 && ev.Text != "" {
		text := pplxSanitize(ev.Text)
		if len(text) > st.seenLen {
			delta := text[st.seenLen:]
			st.full = text
			st.seenLen = len(text)
			out.WriteString(st.ensureRole(created, id))
			out.WriteString(st.chunk(map[string]any{"content": delta}, nil, created, id))
		}
	}

	return out.String(), ev.Final || strings.EqualFold(ev.Status, "COMPLETED")
}

// pplxPump reads the SSE body and feeds events to fn until the stream ends.
func pplxPump(ctx context.Context, r io.Reader, fn func(pplxEvent) bool) (string, error) {
	scanner := bufio.NewScanner(r)
	// Perplexity's blocks can be large; the default 64KB token limit is not
	// enough for a long answer arriving in one event.
	scanner.Buffer(make([]byte, 0, 256<<10), 8<<20)

	var data []string
	var backend string
	flush := func() (bool, error) {
		if len(data) == 0 {
			return false, nil
		}
		payload := strings.TrimSpace(strings.Join(data, "\n"))
		data = data[:0]
		if payload == "" || payload == "[DONE]" {
			return payload == "[DONE]", nil
		}
		var ev pplxEvent
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			return false, nil // partial or non-JSON keep-alive
		}
		if ev.BackendUUID != "" {
			backend = ev.BackendUUID
		}
		return fn(ev), nil
	}

	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return backend, ctx.Err()
		default:
		}
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			done, err := flush()
			if err != nil || done {
				return backend, err
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
		if line == "event: end_of_stream" {
			return backend, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return backend, err
	}
	done, err := flush()
	_ = done
	return backend, err
}

// ForwardPerplexityWeb routes a chat completion through the perplexity.ai web
// transport.
func ForwardPerplexityWeb(w http.ResponseWriter, req *Request) error {
	ctx := req.Ctx
	if ctx == nil {
		ctx = context.Background()
	}

	var body struct {
		Model           string  `json:"model"`
		Messages        []any   `json:"messages"`
		Tools           []any   `json:"tools"`
		Thinking        bool    `json:"thinking"`
		ReasoningEffort *string `json:"reasoning_effort"`
	}
	if err := json.Unmarshal(req.Body, &body); err != nil {
		return &proxy.UpstreamError{StatusCode: http.StatusBadRequest, Body: []byte(`{"error":{"message":"perplexity-web: invalid JSON body"}}`)}
	}
	if len(body.Messages) == 0 {
		return &proxy.UpstreamError{StatusCode: http.StatusBadRequest, Body: []byte(`{"error":{"message":"perplexity-web: messages must be a non-empty array"}}`)}
	}

	token := strings.TrimSpace(req.APIKey)
	if token == "" {
		return &proxy.UpstreamError{StatusCode: http.StatusBadRequest, Body: []byte(`{"error":{"message":"perplexity-web: missing __Secure-next-auth.session-token — sign in through browser login"}}`)}
	}
	token = strings.TrimPrefix(token, "__Secure-next-auth.session-token=")

	model := strings.TrimSpace(body.Model)
	if model == "" {
		model = req.ModelName
	}
	if model == "" {
		model = "pplx-auto"
	}

	thinking := body.Thinking || (body.ReasoningEffort != nil && *body.ReasoningEffort != "" && *body.ReasoningEffort != "none")
	mode, pref := "copilot", model
	if thinking {
		if mapped, ok := pplxThinkingMap[model]; ok {
			mode, pref = "copilot", mapped
		}
	}
	if !thinking || pref == model {
		if mapped, ok := pplxModelMap[model]; ok {
			mode, pref = mapped[0], mapped[1]
		}
	}

	system, history, current := pplxParseMessages(body.Messages)
	if strings.TrimSpace(current) == "" {
		return &proxy.UpstreamError{StatusCode: http.StatusBadRequest, Body: []byte(`{"error":{"message":"perplexity-web: no user message to send"}}`)}
	}
	followUp := pplxSessionLookup(history)
	query := pplxBuildQuery(system, history, current, followUp, body.Tools)
	payload := pplxRequestBody(query, mode, pref, followUp)

	encoded, err := json.Marshal(payload)
	if err != nil {
		return &proxy.UpstreamError{StatusCode: http.StatusInternalServerError, Body: []byte(`{"error":{"message":"perplexity-web: could not encode the request"}}`)}
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, pplxEndpoint(), bytes.NewReader(encoded))
	if err != nil {
		return &proxy.UpstreamError{StatusCode: http.StatusInternalServerError, Body: []byte(`{"error":{"message":"perplexity-web: could not build the upstream request"}}`)}
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("Origin", "https://www.perplexity.ai")
	httpReq.Header.Set("Referer", "https://www.perplexity.ai/")
	httpReq.Header.Set("User-Agent", pplxUserAgent)
	httpReq.Header.Set("X-App-ApiClient", "default")
	httpReq.Header.Set("X-App-ApiVersion", pplxAPIVersion)
	httpReq.Header.Set("Cookie", "__Secure-next-auth.session-token="+token)

	client := req.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return &proxy.UpstreamError{StatusCode: http.StatusBadGateway, Body: []byte(`{"error":{"message":"perplexity-web: upstream connection failed"}}`)}
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		msg := fmt.Sprintf("perplexity-web: upstream returned HTTP %d", resp.StatusCode)
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			msg = "perplexity-web: the session cookie was rejected — it may have expired, sign in again through browser login"
		case http.StatusTooManyRequests:
			msg = "perplexity-web: rate limited, wait a moment and retry"
		}
		if trimmed := strings.TrimSpace(string(detail)); trimmed != "" && resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
			msg += ": " + trimmed
		}
		encodedMsg, _ := json.Marshal(map[string]any{"error": map[string]any{"message": msg, "type": "upstream_error"}})
		return &proxy.UpstreamError{StatusCode: resp.StatusCode, Body: encodedMsg}
	}

	created := time.Now().Unix()
	chunkID := "chatcmpl-pplx-" + dsRandomHex(6)
	state := &pplxStreamState{model: model, thinking: map[string]bool{}}

	if !req.IsStream {
		var pumpErr error
		backend, pumpErr := pplxPump(ctx, resp.Body, func(ev pplxEvent) bool {
			if ev.ErrorCode != "" || ev.ErrorMessage != "" {
				return true
			}
			_, done := state.apply(ev, created, chunkID)
			return done
		})
		if pumpErr != nil && state.full == "" {
			return &proxy.UpstreamError{StatusCode: http.StatusBadGateway, Body: []byte(`{"error":{"message":"perplexity-web: the stream ended before any answer arrived"}}`)}
		}
		pplxSessionStore(history, current, backend)
		if state.full == "" {
			return &proxy.UpstreamError{StatusCode: http.StatusBadGateway, Body: []byte(`{"error":{"message":"perplexity-web: upstream returned no answer text"}}`)}
		}
		promptTokens := len(current) / 4
		completionTokens := len(state.full) / 4
		out := map[string]any{
			"id":      chunkID,
			"object":  "chat.completion",
			"created": created,
			"model":   model,
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": state.full},
				"finish_reason": "stop",
				"logprobs":      nil,
			}},
			"usage": map[string]any{
				"prompt_tokens":     promptTokens,
				"completion_tokens": completionTokens,
				"total_tokens":      promptTokens + completionTokens,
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

	backend, pumpErr := pplxPump(ctx, resp.Body, func(ev pplxEvent) bool {
		if ev.ErrorCode != "" || ev.ErrorMessage != "" {
			msg := ev.ErrorMessage
			if msg == "" {
				msg = "Perplexity error: " + ev.ErrorCode
			}
			encodedErr, _ := json.Marshal(map[string]any{"error": map[string]any{"message": msg, "type": "upstream_error"}})
			_, _ = io.WriteString(w, "data: "+string(encodedErr)+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			return true
		}
		text, done := state.apply(ev, created, chunkID)
		if text != "" {
			_, _ = io.WriteString(w, text)
			if flusher != nil {
				flusher.Flush()
			}
		}
		return done
	})
	_ = pumpErr

	_, _ = io.WriteString(w, state.chunk(map[string]any{}, "stop", created, chunkID))
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
	pplxSessionStore(history, current, backend)
	return nil
}

// ProbePerplexityWeb checks that the session cookie is still accepted without
// spending a generation.
func ProbePerplexityWeb(ctx context.Context, client *http.Client, token string) error {
	if client == nil {
		client = http.DefaultClient
	}
	if strings.TrimSpace(token) == "" {
		return fmt.Errorf("perplexity-web: empty session cookie")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pplxBase()+"/api/auth/session", nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", pplxUserAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cookie", "__Secure-next-auth.session-token="+strings.TrimPrefix(strings.TrimSpace(token), "__Secure-next-auth.session-token="))
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("perplexity-web: session probe failed: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("perplexity-web: session probe returned HTTP %d", resp.StatusCode)
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "{}" || trimmed == "null" || trimmed == "" {
		return fmt.Errorf("perplexity-web: the session cookie is not signed in")
	}
	return nil
}
