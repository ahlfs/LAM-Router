package translator

import (
	"encoding/json"
	"strings"
	"testing"
)

// Anthropic gates the newest Claude models on the Claude Code identity block for
// OAuth tokens: without it /v1/messages answers 429 rate_limit_error "Error".
func TestEnsureClaudeCodeIdentity_PrependsWhenMissing(t *testing.T) {
	body := []byte(`{"model":"claude-sonnet-5-5","max_tokens":8,"system":"be brief","messages":[{"role":"user","content":"hi"}]}`)
	out, err := EnsureClaudeCodeIdentity(body)
	if err != nil {
		t.Fatalf("ensure identity: %v", err)
	}
	var got struct {
		System []struct {
			Text string `json:"text"`
		} `json:"system"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got.System) != 2 || !strings.Contains(got.System[0].Text, "You are a Claude agent") || got.System[1].Text != "be brief" {
		t.Fatalf("expected identity block then the original prompt, got %+v", got.System)
	}

	// A body that already carries the identity must pass through untouched.
	body2 := []byte(`{"model":"claude-sonnet-5-5","system":[{"type":"text","text":"You are a Claude agent, built on Anthropic's Claude Agent SDK."}],"messages":[{"role":"user","content":"hi"}]}`)
	out2, err := EnsureClaudeCodeIdentity(body2)
	if err != nil {
		t.Fatalf("ensure identity second: %v", err)
	}
	if string(out2) != string(body2) {
		t.Errorf("body with identity must not be rewritten")
	}
}
