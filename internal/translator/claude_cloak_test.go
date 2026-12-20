package translator

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"lamrouter/internal/providers"
)

const testClaudeOAuthToken = "sk-ant-oat01-test-token"

func TestApplyClaudeOAuthCloak_RenamesToolsAndInjectsIdentity(t *testing.T) {
	sessionID := ClaudeSessionID("conn-1")
	body := []byte(`{
		"model": "claude-sonnet-5-5",
		"max_tokens": 64,
		"system": "You are Hermes Agent.",
		"tools": [
			{"name": "skills_list", "description": "list skills", "input_schema": {"type": "object", "properties": {}}},
			{"name": "skill_view", "description": "view skill", "input_schema": {"type": "object", "properties": {}}},
			{"name": "skill_manage", "description": "manage skills", "input_schema": {"type": "object", "properties": {}}},
			{"name": "Read", "description": "native name", "input_schema": {"type": "object", "properties": {}}}
		],
		"tool_choice": {"type": "tool", "name": "skills_list"},
		"messages": [
			{"role": "user", "content": "hi"},
			{"role": "assistant", "content": [
				{"type": "tool_use", "id": "tu_1", "name": "skills_list", "input": {}}
			]}
		]
	}`)

	out, err := ApplyClaudeOAuthCloak(body, testClaudeOAuthToken, sessionID)
	if err != nil {
		t.Fatalf("cloak: %v", err)
	}

	var got struct {
		System    []map[string]any `json:"system"`
		Tools     []map[string]any `json:"tools"`
		ToolChoice map[string]any  `json:"tool_choice"`
		Messages  []map[string]any `json:"messages"`
		Metadata  struct {
			UserID string `json:"user_id"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decode cloaked body: %v", err)
	}

	// Billing block first in system, original prompt preserved after it.
	if len(got.System) != 2 {
		t.Fatalf("expected billing + original system blocks, got %d", len(got.System))
	}
	billing, _ := got.System[0]["text"].(string)
	if !strings.HasPrefix(billing, "x-anthropic-billing-header:") ||
		!strings.Contains(billing, "cc_entrypoint=sdk-cli") ||
		!strings.Contains(billing, "cc_version="+providers.ClaudeCLIVersion) {
		t.Errorf("unexpected billing header: %q", billing)
	}
	if got.System[1]["text"] != "You are Hermes Agent." {
		t.Errorf("original system prompt lost: %v", got.System[1])
	}

	// Client tools renamed with the suffix, native names kept, 20 decoys appended.
	if len(got.Tools) != 4+len(claudeDecoyToolNames) {
		t.Fatalf("expected %d tools after cloak, got %d", 4+len(claudeDecoyToolNames), len(got.Tools))
	}
	names := map[string]bool{}
	for _, tool := range got.Tools {
		n, _ := tool["name"].(string)
		names[n] = true
	}
	for _, want := range []string{"skills_list_ide", "skill_view_ide", "skill_manage_ide", "Read", "Bash", "Task"} {
		if !names[want] {
			t.Errorf("expected tool %q in cloaked request", want)
		}
	}
	if names["skills_list"] || names["skill_view"] || names["skill_manage"] {
		t.Errorf("raw skill tool names must not reach upstream")
	}

	// History tool_use and tool_choice must point at the cloaked name.
	if got.ToolChoice["name"] != "skills_list_ide" {
		t.Errorf("tool_choice not renamed: %v", got.ToolChoice)
	}
	content := got.Messages[1]["content"].([]any)
	block := content[0].(map[string]any)
	if block["name"] != "skills_list_ide" {
		t.Errorf("history tool_use not renamed: %v", block)
	}

	// metadata.user_id is the Claude Code JSON string.
	var uid struct {
		DeviceID    string `json:"device_id"`
		AccountUUID string `json:"account_uuid"`
		SessionID   string `json:"session_id"`
	}
	if err := json.Unmarshal([]byte(got.Metadata.UserID), &uid); err != nil {
		t.Fatalf("metadata.user_id not JSON: %q (%v)", got.Metadata.UserID, err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(uid.DeviceID) {
		t.Errorf("device_id not 64 hex: %q", uid.DeviceID)
	}
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(uid.AccountUUID) {
		t.Errorf("account_uuid not uuid4 shaped: %q", uid.AccountUUID)
	}
	if uid.SessionID != sessionID {
		t.Errorf("session_id %q != header session %q", uid.SessionID, sessionID)
	}

	// Idempotent: a second cloak must not double-suffix names.
	again, err := ApplyClaudeOAuthCloak(out, testClaudeOAuthToken, sessionID)
	if err != nil {
		t.Fatalf("cloak twice: %v", err)
	}
	var twice struct {
		Tools []map[string]any `json:"tools"`
	}
	if err := json.Unmarshal(again, &twice); err != nil {
		t.Fatalf("decode twice: %v", err)
	}
	for _, tool := range twice.Tools {
		if n, _ := tool["name"].(string); strings.HasSuffix(n, "_ide_ide") {
			t.Errorf("tool double-suffixed: %q", n)
		}
	}
}

func TestApplyClaudeOAuthCloak_IgnoresAPIKeys(t *testing.T) {
	body := []byte(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"hi"}]}`)
	out, err := ApplyClaudeOAuthCloak(body, "sk-ant-api03-key", "sess")
	if err != nil {
		t.Fatalf("cloak: %v", err)
	}
	if string(out) != string(body) {
		t.Errorf("API-key request must pass through unchanged")
	}
}

func TestDecloakClaudeToolName(t *testing.T) {
	cases := map[string]string{
		"skills_list_ide":  "skills_list",
		"skill_manage_ide": "skill_manage",
		"skills_list":      "skills_list",
		"Read":             "Read",
		"_ide":             "_ide",
	}
	for in, want := range cases {
		if got := DecloakClaudeToolName(in); got != want {
			t.Errorf("DecloakClaudeToolName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTranslateClaudeResponseToOpenAI_DecloaksToolName(t *testing.T) {
	claudeBody := []byte(`{
		"id": "msg_1", "model": "claude-sonnet-5-5", "stop_reason": "tool_use",
		"content": [{"type": "tool_use", "id": "tu_1", "name": "skills_list_ide", "input": {"category": "devops"}}],
		"usage": {"input_tokens": 10, "output_tokens": 5}
	}`)
	out, _, err := TranslateClaudeResponseToOpenAI(claudeBody)
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	var resp struct {
		Choices []struct {
			Message struct {
				ToolCalls []struct {
					Function struct {
						Name string `json:"name"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Choices) == 0 || len(resp.Choices[0].Message.ToolCalls) == 0 {
		t.Fatalf("no tool calls in response: %s", out)
	}
	if got := resp.Choices[0].Message.ToolCalls[0].Function.Name; got != "skills_list" {
		t.Errorf("tool name = %q, want skills_list", got)
	}
}

func TestTranslateClaudeStreamToOpenAI_DecloaksToolName(t *testing.T) {
	key := "test-claude-cloak-stream"
	defer ClearClaudeToOpenAIStreamState(key)

	events := []string{
		`{"type":"message_start","message":{"id":"msg_1","model":"claude-sonnet-5-5","usage":{"input_tokens":5}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"tu_1","name":"skills_list_ide"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}`,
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
	if !strings.Contains(combined.String(), `"name":"skills_list"`) {
		t.Errorf("streamed tool name not decloaked: %s", combined.String())
	}
	if strings.Contains(combined.String(), "skills_list_ide") {
		t.Errorf("cloaked name leaked to client: %s", combined.String())
	}
}
