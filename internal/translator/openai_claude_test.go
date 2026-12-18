package translator

import (
	"encoding/json"
	"strings"
	"testing"
)

// The playground sends OpenAI bodies. stream_options is OpenAI-only and Anthropic
// rejects the whole request when it sees it.
func TestTranslateOpenAIToClaudeRequest_DropsOpenAIOnlyFields(t *testing.T) {
	body := []byte(`{
		"model":"claude/claude-sonnet-5-5",
		"stream":true,
		"stream_options":{"include_usage":true},
		"user":"abc",
		"presence_penalty":0.5,
		"messages":[
			{"role":"system","content":"be brief"},
			{"role":"user","content":"hello"}
		]
	}`)

	out, err := TranslateOpenAIToClaudeRequest(body)
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, banned := range []string{"stream_options", "user", "presence_penalty", "messages_extra"} {
		if _, ok := got[banned]; ok {
			t.Errorf("%s must not reach Anthropic", banned)
		}
	}
	if got["system"] != "be brief" {
		t.Errorf("system prompt must be lifted out, got %v", got["system"])
	}
	if mt, _ := got["max_tokens"].(float64); mt != defaultClaudeMaxTokens {
		t.Errorf("max_tokens default expected %d, got %v", defaultClaudeMaxTokens, got["max_tokens"])
	}
	msgs, _ := got["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("expected one user message, got %v", got["messages"])
	}
	first := msgs[0].(map[string]any)
	if first["role"] != "user" {
		t.Errorf("expected user role, got %v", first["role"])
	}
	blocks, _ := first["content"].([]any)
	if len(blocks) != 1 || blocks[0].(map[string]any)["text"] != "hello" {
		t.Errorf("expected text block hello, got %v", first["content"])
	}
}

func TestTranslateOpenAIToClaudeRequest_ToolsAndToolHistory(t *testing.T) {
	body := []byte(`{
		"model":"claude/claude-sonnet-5-5",
		"messages":[
			{"role":"user","content":"weather?"},
			{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Jakarta\"}"}}]},
			{"role":"tool","tool_call_id":"call_1","content":"sunny"}
		],
		"tools":[{"type":"function","function":{"name":"get_weather","description":"weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}],
		"tool_choice":"auto"
	}`)

	out, err := TranslateOpenAIToClaudeRequest(body)
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	var got struct {
		Messages []struct {
			Role    string           `json:"role"`
			Content []map[string]any `json:"content"`
		} `json:"messages"`
		Tools []struct {
			Name        string          `json:"name"`
			InputSchema json.RawMessage `json:"input_schema"`
		} `json:"tools"`
		ToolChoice map[string]any `json:"tool_choice"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got.Tools) != 1 || got.Tools[0].Name != "get_weather" {
		t.Fatalf("tool definition not translated: %v", got.Tools)
	}
	if got.ToolChoice["type"] != "auto" {
		t.Errorf("tool_choice auto expected, got %v", got.ToolChoice)
	}
	// assistant tool_use block
	assistant := got.Messages[1]
	if assistant.Role != "assistant" || assistant.Content[0]["type"] != "tool_use" || assistant.Content[0]["id"] != "call_1" {
		t.Errorf("assistant tool_use block wrong: %v", assistant)
	}
	// tool result must sit in a user message
	last := got.Messages[len(got.Messages)-1]
	if last.Role != "user" || last.Content[0]["type"] != "tool_result" || last.Content[0]["tool_use_id"] != "call_1" {
		t.Errorf("tool_result block wrong: %v", last)
	}
}

func TestTranslateClaudeResponseToOpenAI(t *testing.T) {
	body := []byte(`{
		"id":"msg_01ABC",
		"type":"message",
		"role":"assistant",
		"model":"claude-sonnet-5-5",
		"content":[{"type":"text","text":"hi"},{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"city":"Jakarta"}}],
		"stop_reason":"tool_use",
		"usage":{"input_tokens":10,"output_tokens":4,"cache_read_input_tokens":2}
	}`)

	out, usage, err := TranslateClaudeResponseToOpenAI(body)
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if usage == nil || usage.PromptTokens != 10 || usage.CompletionTokens != 4 {
		t.Fatalf("usage wrong: %+v", usage)
	}
	var got struct {
		Object  string `json:"object"`
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Object != "chat.completion" || len(got.Choices) != 1 {
		t.Fatalf("unexpected shape: %s", out)
	}
	c := got.Choices[0]
	if c.Message.Content != "hi" || c.FinishReason != "tool_calls" {
		t.Errorf("choice wrong: %+v", c)
	}
	if len(c.Message.ToolCalls) != 1 || c.Message.ToolCalls[0].Function.Name != "get_weather" {
		t.Errorf("tool call not translated: %+v", c.Message.ToolCalls)
	}
}

func TestTranslateClaudeStreamToOpenAI(t *testing.T) {
	key := "test-claude-out"
	defer ClearClaudeToOpenAIStreamState(key)

	events := []string{
		`{"type":"message_start","message":{"id":"msg_1","model":"claude-sonnet-5-5","usage":{"input_tokens":7,"output_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"PONG"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`,
		`{"type":"message_stop"}`,
	}
	var combined strings.Builder
	for _, ev := range events {
		out, err := TranslateStreamResponse(key, []byte(ev))
		if err != nil {
			t.Fatalf("translate %s: %v", ev, err)
		}
		combined.Write(out)
	}
	s := combined.String()
	if !strings.Contains(s, `"content":"PONG"`) {
		t.Errorf("text delta missing from output: %s", s)
	}
	if !strings.Contains(s, `"finish_reason":"stop"`) {
		t.Errorf("finish reason missing: %s", s)
	}
	if !strings.Contains(s, "data: [DONE]") {
		t.Errorf("expected DONE terminator: %s", s)
	}
	if u := GetClaudeToOpenAIUsage(key); u == nil || u.PromptTokens != 7 || u.CompletionTokens != 2 {
		t.Errorf("usage not collected: %+v", u)
	}
}
