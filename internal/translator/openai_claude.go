package translator

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
)

// openAIChatRequest is the subset of an OpenAI chat completion request the
// Claude translation needs. Everything else (stream_options, user, penalties,
// logit_bias, ...) is dropped on purpose: Anthropic rejects unknown fields.
type openAIChatRequest struct {
	Model               string          `json:"model"`
	Messages            []OpenAIMessage `json:"messages"`
	Temperature         *float64        `json:"temperature"`
	TopP                *float64        `json:"top_p"`
	MaxTokens           *int            `json:"max_tokens"`
	MaxCompletionTokens *int            `json:"max_completion_tokens"`
	Stop                json.RawMessage `json:"stop"`
	Stream              bool            `json:"stream"`
	Tools               []OpenAITool    `json:"tools"`
	ToolChoice          json.RawMessage `json:"tool_choice"`
}

const defaultClaudeMaxTokens = 4096

// TranslateOpenAIToClaudeRequest builds a Claude /v1/messages body from an
// OpenAI-compatible /v1/chat/completions body. It exists so an OpenAI client
// (the playground, OpenCode, the OpenAI SDK) can call a Claude model without
// hitting Anthropic with OpenAI-only fields like stream_options.
func TranslateOpenAIToClaudeRequest(openaiBody []byte) ([]byte, error) {
	var req openAIChatRequest
	if err := json.Unmarshal(openaiBody, &req); err != nil {
		return nil, fmt.Errorf("parse openai request: %w", err)
	}
	if len(req.Messages) == 0 {
		return nil, fmt.Errorf("messages is required")
	}

	var systemParts []string
	claudeMsgs := make([]ClaudeMessage, 0, len(req.Messages))

	appendBlocks := func(role string, blocks []map[string]any) {
		if len(blocks) == 0 {
			return
		}
		if n := len(claudeMsgs); n > 0 && claudeMsgs[n-1].Role == role {
			var existing []any
			if err := json.Unmarshal(claudeMsgs[n-1].Content, &existing); err == nil {
				for _, b := range blocks {
					existing = append(existing, b)
				}
				if raw, err := json.Marshal(existing); err == nil {
					claudeMsgs[n-1].Content = raw
					return
				}
			}
		}
		raw, err := json.Marshal(blocks)
		if err != nil {
			return
		}
		claudeMsgs = append(claudeMsgs, ClaudeMessage{Role: role, Content: raw})
	}

	for _, m := range req.Messages {
		switch strings.ToLower(m.Role) {
		case "system", "developer":
			systemParts = append(systemParts, messageTextParts(m.Content)...)
		case "user":
			appendBlocks("user", claudeBlocksFromContent(m.Content))
		case "assistant":
			blocks := make([]map[string]any, 0, 2)
			for _, text := range messageTextParts(m.Content) {
				if text != "" {
					blocks = append(blocks, map[string]any{"type": "text", "text": text})
				}
			}
			for _, tc := range m.ToolCalls {
				input := json.RawMessage("{}")
				args := strings.TrimSpace(tc.Function.Arguments)
				if args != "" && json.Valid([]byte(args)) {
					input = json.RawMessage(args)
				}
				blocks = append(blocks, map[string]any{
					"type":  "tool_use",
					"id":    tc.ID,
					"name":  tc.Function.Name,
					"input": input,
				})
			}
			appendBlocks("assistant", blocks)
		case "tool":
			appendBlocks("user", []map[string]any{{
				"type":        "tool_result",
				"tool_use_id": m.ToolCallID,
				"content":     toolResultContent(m.Content),
			}})
		}
	}

	if len(claudeMsgs) == 0 {
		return nil, fmt.Errorf("no usable messages after translation")
	}

	maxTokens := defaultClaudeMaxTokens
	if req.MaxCompletionTokens != nil && *req.MaxCompletionTokens > 0 {
		maxTokens = *req.MaxCompletionTokens
	}
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		maxTokens = *req.MaxTokens
	}

	out := map[string]any{
		"model":      req.Model,
		"messages":   claudeMsgs,
		"max_tokens": maxTokens,
	}
	if len(systemParts) > 0 {
		joined := make([]string, 0, len(systemParts))
		for _, p := range systemParts {
			if strings.TrimSpace(p) != "" {
				joined = append(joined, p)
			}
		}
		if len(joined) > 0 {
			out["system"] = strings.Join(joined, "\n\n")
		}
	}
	if req.Temperature != nil {
		out["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		out["top_p"] = *req.TopP
	}
	if seq := stopSequences(req.Stop); len(seq) > 0 {
		out["stop_sequences"] = seq
	}
	if req.Stream {
		out["stream"] = true
	}
	if tools := claudeTools(req.Tools); len(tools) > 0 {
		out["tools"] = tools
		if tc := claudeToolChoice(req.ToolChoice); tc != nil {
			out["tool_choice"] = tc
		}
	}

	raw, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("marshal claude request: %w", err)
	}
	return raw, nil
}

func messageTextParts(content any) []string {
	switch c := content.(type) {
	case string:
		return []string{c}
	case []any:
		out := make([]string, 0, len(c))
		for _, part := range c {
			m, ok := part.(map[string]any)
			if !ok {
				continue
			}
			switch m["type"] {
			case "text", "input_text", "output_text":
				if t, ok := m["text"].(string); ok {
					out = append(out, t)
				}
			}
		}
		return out
	case nil:
		return nil
	default:
		raw, err := json.Marshal(c)
		if err != nil {
			return nil
		}
		return []string{string(raw)}
	}
}

func claudeBlocksFromContent(content any) []map[string]any {
	switch c := content.(type) {
	case string:
		return []map[string]any{{"type": "text", "text": c}}
	case []any:
		blocks := make([]map[string]any, 0, len(c))
		for _, part := range c {
			m, ok := part.(map[string]any)
			if !ok {
				continue
			}
			switch m["type"] {
			case "text", "input_text", "output_text":
				if t, ok := m["text"].(string); ok {
					blocks = append(blocks, map[string]any{"type": "text", "text": t})
				}
			case "image_url":
				if img, ok := m["image_url"].(map[string]any); ok {
					if u, ok := img["url"].(string); ok {
						if block := claudeImageBlock(u); block != nil {
							blocks = append(blocks, block)
						}
					}
				}
			}
		}
		return blocks
	case nil:
		return nil
	default:
		raw, err := json.Marshal(c)
		if err != nil {
			return nil
		}
		return []map[string]any{{"type": "text", "text": string(raw)}}
	}
}

// claudeImageBlock turns a data URL into an Anthropic base64 image block.
// Remote URLs are skipped: Anthropic does not fetch them.
func claudeImageBlock(url string) map[string]any {
	if !strings.HasPrefix(url, "data:") {
		return nil
	}
	rest := strings.TrimPrefix(url, "data:")
	comma := strings.Index(rest, ",")
	if comma <= 0 {
		return nil
	}
	meta := rest[:comma]
	data := rest[comma+1:]
	if !strings.HasSuffix(meta, ";base64") {
		return nil
	}
	mediaType := strings.TrimSuffix(meta, ";base64")
	if mediaType == "" {
		return nil
	}
	return map[string]any{
		"type": "image",
		"source": map[string]any{
			"type":       "base64",
			"media_type": mediaType,
			"data":       data,
		},
	}
}

func toolResultContent(content any) any {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		parts := messageTextParts(c)
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	raw, err := json.Marshal(content)
	if err != nil {
		return ""
	}
	return string(raw)
}

func stopSequences(raw json.RawMessage) []string {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		if single != "" {
			return []string{single}
		}
		return nil
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err == nil {
		out := make([]string, 0, len(many))
		for _, s := range many {
			if s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func claudeTools(tools []OpenAITool) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		if t.Function.Name == "" {
			continue
		}
		schema := t.Function.Parameters
		if len(bytes.TrimSpace(schema)) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		entry := map[string]any{
			"name":         t.Function.Name,
			"input_schema": schema,
		}
		if t.Function.Description != "" {
			entry["description"] = t.Function.Description
		}
		out = append(out, entry)
	}
	return out
}

func claudeToolChoice(raw json.RawMessage) any {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil
	}
	var mode string
	if err := json.Unmarshal(trimmed, &mode); err == nil {
		switch mode {
		case "auto":
			return map[string]any{"type": "auto"}
		case "required", "any":
			return map[string]any{"type": "any"}
		case "none":
			return map[string]any{"type": "none"}
		}
		return nil
	}
	var obj struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(trimmed, &obj); err == nil && obj.Function.Name != "" {
		return map[string]any{"type": "tool", "name": obj.Function.Name}
	}
	return nil
}

// ── Claude response → OpenAI response ──────────────────────────────────────

type claudeResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Content []struct {
		Type     string          `json:"type"`
		Text     string          `json:"text"`
		ID       string          `json:"id"`
		Name     string          `json:"name"`
		Input    json.RawMessage `json:"input"`
		Thinking string          `json:"thinking"`
	} `json:"content"`
	StopReason string `json:"stop_reason"`
	Usage      struct {
		InputTokens              int `json:"input_tokens"`
		OutputTokens             int `json:"output_tokens"`
		CacheReadInputTokens     int `json:"cache_read_input_tokens"`
		CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	} `json:"usage"`
}

func claudeFinishReason(stopReason string) string {
	switch stopReason {
	case "end_turn", "stop_sequence", "pause_turn":
		return "stop"
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "refusal":
		return "content_filter"
	default:
		return "stop"
	}
}

const claudeIdentityMarker = "You are a Claude agent, built on Anthropic's Claude Agent SDK."

func containsClaudeIdentity(text string) bool {
	return strings.Contains(text, "You are a Claude agent") || strings.Contains(text, "You are Claude Code")
}

// EnsureClaudeCodeIdentity prepends the Claude Code system identity block when
// the body does not carry one. Anthropic gates the newest Claude models on that
// identity for OAuth tokens: without it /v1/messages answers
// 429 rate_limit_error "Error", as if the model were unavailable.
func EnsureClaudeCodeIdentity(body []byte) ([]byte, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}

	identity := map[string]any{"type": "text", "text": claudeIdentityMarker}

	if sys, ok := raw["system"]; ok {
		var text string
		if json.Unmarshal(sys, &text) == nil {
			if containsClaudeIdentity(text) {
				return body, nil
			}
			blocks := []map[string]any{identity}
			if strings.TrimSpace(text) != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": text})
			}
			encoded, err := json.Marshal(blocks)
			if err != nil {
				return nil, err
			}
			raw["system"] = encoded
		} else {
			var blocks []map[string]any
			if json.Unmarshal(sys, &blocks) != nil {
				return nil, fmt.Errorf("unsupported system field shape")
			}
			for _, blk := range blocks {
				if t, ok := blk["text"].(string); ok && containsClaudeIdentity(t) {
					return body, nil
				}
			}
			blocks = append([]map[string]any{identity}, blocks...)
			encoded, err := json.Marshal(blocks)
			if err != nil {
				return nil, err
			}
			raw["system"] = encoded
		}
	} else {
		encoded, err := json.Marshal([]map[string]any{identity})
		if err != nil {
			return nil, err
		}
		raw["system"] = encoded
	}

	return json.Marshal(raw)
}

// TranslateClaudeResponseToOpenAI turns a non-streaming Anthropic message into
// an OpenAI chat.completion body.
func TranslateClaudeResponseToOpenAI(claudeBody []byte) ([]byte, *OpenAIUsage, error) {
	var msg claudeResponse
	if err := json.Unmarshal(claudeBody, &msg); err != nil {
		return nil, nil, fmt.Errorf("parse claude response: %w", err)
	}

	var text strings.Builder
	toolCalls := make([]map[string]any, 0)
	for _, block := range msg.Content {
		switch block.Type {
		case "text":
			text.WriteString(block.Text)
		case "tool_use":
			args := "{}"
			if len(bytes.TrimSpace(block.Input)) > 0 {
				args = string(block.Input)
			}
			toolCalls = append(toolCalls, map[string]any{
				"id":   block.ID,
				"type": "function",
				"function": map[string]any{
					"name":      DecloakClaudeToolName(block.Name),
					"arguments": args,
				},
			})
		}
	}

	message := map[string]any{
		"role":    "assistant",
		"content": text.String(),
	}
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
	}

	usage := &OpenAIUsage{
		PromptTokens:             msg.Usage.InputTokens,
		CompletionTokens:         msg.Usage.OutputTokens,
		TotalTokens:              msg.Usage.InputTokens + msg.Usage.OutputTokens,
		CachedTokens:             msg.Usage.CacheReadInputTokens,
		CacheCreationInputTokens: msg.Usage.CacheCreationInputTokens,
	}

	out := map[string]any{
		"id":      openAIIDFromClaude(msg.ID),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   msg.Model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       message,
			"finish_reason": claudeFinishReason(msg.StopReason),
		}},
		"usage": usage,
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal openai response: %w", err)
	}
	return raw, usage, nil
}

func openAIIDFromClaude(id string) string {
	if id == "" {
		id = fmt.Sprintf("msg_%d", time.Now().UnixNano())
	}
	return "chatcmpl-" + strings.TrimPrefix(id, "msg_")
}

// claudeToOpenAIState tracks one Claude SSE stream while it is rewritten into
// OpenAI chat.completion.chunk events.
type claudeToOpenAIState struct {
	ID             string
	Model          string
	Created        int64
	StartSent      bool
	NextToolIndex  int
	ToolIndexByBlk map[int]int
	FinishReason   string
	Usage          *OpenAIUsage
}

var (
	claudeOutMu     sync.Mutex
	claudeOutStates = map[string]*claudeToOpenAIState{}
)

// ClearClaudeToOpenAIStreamState drops per-stream state. Call it with defer when
// the stream ends.
func ClearClaudeToOpenAIStreamState(sessionKey string) {
	claudeOutMu.Lock()
	delete(claudeOutStates, sessionKey)
	claudeOutMu.Unlock()
}

// GetClaudeToOpenAIUsage returns the usage collected so far for the stream.
func GetClaudeToOpenAIUsage(sessionKey string) *OpenAIUsage {
	claudeOutMu.Lock()
	defer claudeOutMu.Unlock()
	if st, ok := claudeOutStates[sessionKey]; ok && st.Usage != nil {
		u := *st.Usage
		return &u
	}
	return nil
}

// TranslateClaudeStreamToOpenAI rewrites one Anthropic SSE event (the data
// payload as delivered by proxy.ScanStream) into zero or more OpenAI SSE
// chunks. It returns bytes ready to write to the client, or nil when the event
// produces no client-visible output.
func TranslateClaudeStreamToOpenAI(sessionKey string, payload []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if bytes.HasPrefix(trimmed, []byte("data:")) {
		trimmed = bytes.TrimSpace(bytes.TrimPrefix(trimmed, []byte("data:")))
	}
	if string(trimmed) == "[DONE]" {
		return []byte("data: [DONE]\n\n"), nil
	}

	var ev struct {
		Type    string `json:"type"`
		Index   int    `json:"index"`
		Message *struct {
			ID    string `json:"id"`
			Model string `json:"model"`
			Usage struct {
				InputTokens          int `json:"input_tokens"`
				CacheReadInputTokens int `json:"cache_read_input_tokens"`
			} `json:"usage"`
		} `json:"message"`
		ContentBlock *struct {
			Type string `json:"type"`
			Text string `json:"text"`
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"content_block"`
		Delta *struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			PartialJSON string `json:"partial_json"`
			StopReason  string `json:"stop_reason"`
		} `json:"delta"`
		Usage *struct {
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(trimmed, &ev); err != nil {
		return nil, fmt.Errorf("unmarshal claude stream event: %w", err)
	}

	claudeOutMu.Lock()
	defer claudeOutMu.Unlock()
	if sessionKey == "" {
		sessionKey = "default"
	}
	st, ok := claudeOutStates[sessionKey]
	if !ok {
		st = &claudeToOpenAIState{
			Created:        time.Now().Unix(),
			ToolIndexByBlk: map[int]int{},
			Usage:          &OpenAIUsage{},
		}
		claudeOutStates[sessionKey] = st
	}

	chunk := func(delta map[string]any, finish any, usage *OpenAIUsage) []byte {
		entry := map[string]any{
			"id":      st.ID,
			"object":  "chat.completion.chunk",
			"created": st.Created,
			"model":   st.Model,
			"choices": []map[string]any{{
				"index":         0,
				"delta":         delta,
				"finish_reason": finish,
			}},
		}
		if usage != nil {
			entry["usage"] = usage
		}
		raw, err := json.Marshal(entry)
		if err != nil {
			return nil
		}
		return []byte("data: " + string(raw) + "\n\n")
	}

	switch ev.Type {
	case "message_start":
		if ev.Message != nil {
			st.ID = openAIIDFromClaude(ev.Message.ID)
			st.Model = ev.Message.Model
			st.Usage.PromptTokens = ev.Message.Usage.InputTokens
			st.Usage.CachedTokens = ev.Message.Usage.CacheReadInputTokens
		}
		if !st.StartSent {
			st.StartSent = true
			return chunk(map[string]any{"role": "assistant", "content": ""}, nil, nil), nil
		}
		return nil, nil

	case "content_block_start":
		if ev.ContentBlock == nil {
			return nil, nil
		}
		switch ev.ContentBlock.Type {
		case "text":
			if ev.ContentBlock.Text != "" {
				return chunk(map[string]any{"content": ev.ContentBlock.Text}, nil, nil), nil
			}
			return nil, nil
		case "tool_use":
			idx := st.NextToolIndex
			st.NextToolIndex++
			st.ToolIndexByBlk[ev.Index] = idx
			return chunk(map[string]any{
				"tool_calls": []map[string]any{{
					"index": idx,
					"id":    ev.ContentBlock.ID,
					"type":  "function",
					"function": map[string]any{
						"name":      DecloakClaudeToolName(ev.ContentBlock.Name),
						"arguments": "",
					},
				}},
			}, nil, nil), nil
		default:
			return nil, nil
		}

	case "content_block_delta":
		if ev.Delta == nil {
			return nil, nil
		}
		switch ev.Delta.Type {
		case "text_delta":
			if ev.Delta.Text == "" {
				return nil, nil
			}
			return chunk(map[string]any{"content": ev.Delta.Text}, nil, nil), nil
		case "input_json_delta":
			idx, ok := st.ToolIndexByBlk[ev.Index]
			if !ok {
				return nil, nil
			}
			return chunk(map[string]any{
				"tool_calls": []map[string]any{{
					"index":    idx,
					"function": map[string]any{"arguments": ev.Delta.PartialJSON},
				}},
			}, nil, nil), nil
		default:
			return nil, nil
		}

	case "message_delta":
		if ev.Delta != nil && ev.Delta.StopReason != "" {
			st.FinishReason = claudeFinishReason(ev.Delta.StopReason)
		}
		if ev.Usage != nil {
			st.Usage.CompletionTokens = ev.Usage.OutputTokens
		}
		st.Usage.TotalTokens = st.Usage.PromptTokens + st.Usage.CompletionTokens
		finish := st.FinishReason
		if finish == "" {
			finish = "stop"
		}
		return chunk(map[string]any{}, finish, st.Usage), nil

	case "message_stop":
		return []byte("data: [DONE]\n\n"), nil

	default:
		return nil, nil
	}
}

// TranslateStreamResponse rewrites one translated upstream SSE payload without
// the caller knowing which direction it runs: Claude events carry a "type"
// field, OpenAI chunks carry "choices".
func TranslateStreamResponse(sessionKey string, chunk []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(chunk)
	if bytes.HasPrefix(trimmed, []byte("data:")) {
		trimmed = bytes.TrimSpace(bytes.TrimPrefix(trimmed, []byte("data:")))
	}
	if len(trimmed) > 0 {
		var probe struct {
			Type    string          `json:"type"`
			Choices json.RawMessage `json:"choices"`
		}
		if json.Unmarshal(trimmed, &probe) == nil && probe.Type != "" && len(probe.Choices) == 0 {
			return TranslateClaudeStreamToOpenAI(sessionKey, chunk)
		}
	}
	return TranslateOpenAIToClaudeStreamSession(sessionKey, chunk)
}

// TranslateJSONResponse rewrites one translated non-streaming response body,
// detecting the upstream format the same way as TranslateStreamResponse.
func TranslateJSONResponse(body []byte) ([]byte, *OpenAIUsage, error) {
	var probe struct {
		Type    string          `json:"type"`
		Choices json.RawMessage `json:"choices"`
	}
	if json.Unmarshal(body, &probe) == nil && probe.Type == "message" && len(probe.Choices) == 0 {
		return TranslateClaudeResponseToOpenAI(body)
	}
	return TranslateOpenAIToClaude(body)
}
