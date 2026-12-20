package translator

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"lamrouter/internal/providers"
)

// Claude OAuth cloaking.
//
// Anthropic fingerprints agent harnesses by the tool names they declare. A
// request carrying Hermes' skill tools (skills_list, skill_view, skill_manage)
// is classified as "third-party app" and billed against extra-usage credits
// instead of the plan limits; with extra usage disabled the upstream answers
// HTTP 400 "Third-party apps now draw from your extra usage, not your plan
// limits." The official Claude Code CLI is not classified that way because it
// declares its own native tool names plus the Claude Code identity headers and
// metadata.
//
// This file makes OAuth-bound requests look like Claude Code to that
// classifier: client tools are renamed with an "_ide" suffix, Claude Code's
// native tool names are appended as decoys, the x-anthropic-billing-header
// system block and the Claude Code metadata.user_id are injected, and the
// suffix is stripped again from the answer before the client sees it.
// Applied only for OAuth tokens (sk-ant-oat...) on the translated
// OpenAI -> Anthropic path.

const (
	claudeToolSuffix      = "_ide"
	claudeBillingPrefix   = "x-anthropic-billing-header:"
	claudeMaxDecoyToolLen = 20
)

// claudeDefaultTools are Claude Code's own tool names. A client tool using one
// of these names needs no rename (it already looks first-party); the same list
// doubles as the decoy set appended to every cloaked request.
var claudeDefaultTools = map[string]struct{}{
	"Task": {}, "TaskOutput": {}, "TaskStop": {}, "TaskCreate": {},
	"TaskGet": {}, "TaskUpdate": {}, "TaskList": {}, "Bash": {},
	"Glob": {}, "Grep": {}, "Read": {}, "Edit": {}, "Write": {},
	"NotebookEdit": {}, "WebFetch": {}, "WebSearch": {}, "AskUserQuestion": {},
	"Skill": {}, "EnterPlanMode": {}, "ExitPlanMode": {},
}

var claudeDecoyToolNames = []string{
	"Task", "TaskOutput", "TaskStop", "TaskCreate", "TaskGet", "TaskUpdate",
	"TaskList", "Bash", "Glob", "Grep", "Read", "Edit", "Write", "NotebookEdit",
	"WebFetch", "WebSearch", "AskUserQuestion", "Skill", "EnterPlanMode",
	"ExitPlanMode",
}

// ClaudeSessionID derives the stable Claude Code session identifier used for
// both metadata.user_id.session_id and the X-Claude-Code-Session-Id header.
// Derived from the connection/token so prompt caching stays coherent across
// requests on the same connection.
func ClaudeSessionID(seed string) string {
	if seed == "" {
		return deriveClaudeUUID("session:anonymous")
	}
	return deriveClaudeUUID("session:" + seed)
}

// ApplyClaudeOAuthCloak rewrites a Claude /v1/messages body into the shape the
// official Claude Code CLI sends. accessToken must be an OAuth token
// (sk-ant-oat...); anything else is returned untouched. sessionID must match
// the X-Claude-Code-Session-Id header sent with the same request.
func ApplyClaudeOAuthCloak(body []byte, accessToken, sessionID string) ([]byte, error) {
	if !strings.HasPrefix(accessToken, "sk-ant-oat") {
		return body, nil
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("parse claude body for cloak: %w", err)
	}
	if sessionID == "" {
		sessionID = ClaudeSessionID(accessToken)
	}

	cloakClaudeTools(parsed)
	billing := claudeBillingHeader(parsed)
	prependClaudeBillingBlock(parsed, billing)
	injectClaudeUserID(parsed, accessToken, sessionID)

	out, err := json.Marshal(parsed)
	if err != nil {
		return nil, fmt.Errorf("marshal cloaked claude body: %w", err)
	}
	return out, nil
}

// DecloakClaudeToolName strips the cloaking suffix from a tool name returned by
// upstream so the client gets back the name it declared.
func DecloakClaudeToolName(name string) string {
	if !strings.HasSuffix(name, claudeToolSuffix) {
		return name
	}
	base := strings.TrimSuffix(name, claudeToolSuffix)
	if base == "" {
		return name
	}
	if _, isDefault := claudeDefaultTools[name]; isDefault {
		return name
	}
	return base
}

func cloakClaudeTools(body map[string]any) {
	toolsRaw, ok := body["tools"].([]any)
	if !ok || len(toolsRaw) == 0 {
		return
	}

	renamed := make(map[string]string, len(toolsRaw))
	out := make([]any, 0, len(toolsRaw)+claudeMaxDecoyToolLen)
	hasDecoy := false
	for _, raw := range toolsRaw {
		tool, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		// Server-side built-in tools (type: web_search_20250305 ...) must keep
		// their reserved names; every client tool is renamed so nothing the
		// harness declared survives to be fingerprinted.
		if _, isBuiltin := tool["type"]; isBuiltin {
			out = append(out, tool)
			continue
		}
		name, _ := tool["name"].(string)
		if name == "" {
			out = append(out, tool)
			continue
		}
		if tool["description"] == "This tool is currently unavailable." {
			hasDecoy = true
		}
		cloaked := name
		if !strings.HasSuffix(name, claudeToolSuffix) {
			cloaked = name + claudeToolSuffix
		}
		renamed[name] = cloaked
		tool["name"] = cloaked
		out = append(out, tool)
	}

	if !hasDecoy {
		for _, decoy := range claudeDecoyToolNames {
			out = append(out, map[string]any{
				"name":         decoy,
				"description":  "This tool is currently unavailable.",
				"input_schema": map[string]any{"type": "object", "properties": map[string]any{}},
			})
		}
	}
	body["tools"] = out

	// Message history: tool_use blocks must reference the cloaked name too.
	if msgs, ok := body["messages"].([]any); ok {
		for _, msgRaw := range msgs {
			msg, ok := msgRaw.(map[string]any)
			if !ok {
				continue
			}
			content, ok := msg["content"].([]any)
			if !ok {
				continue
			}
			for _, blkRaw := range content {
				blk, ok := blkRaw.(map[string]any)
				if !ok || blk["type"] != "tool_use" {
					continue
				}
				name, _ := blk["name"].(string)
				if name == "" {
					continue
				}
				if cloaked, ok := renamed[name]; ok {
					blk["name"] = cloaked
				} else if _, isDefault := claudeDefaultTools[name]; !isDefault && !strings.HasSuffix(name, claudeToolSuffix) {
					blk["name"] = name + claudeToolSuffix
				}
			}
		}
	}

	// A forced tool_choice must point at the cloaked name or Anthropic rejects
	// it with "tool not found in provided tools".
	if tc, ok := body["tool_choice"].(map[string]any); ok {
		if name, _ := tc["name"].(string); name != "" {
			if cloaked, ok := renamed[name]; ok {
				tc["name"] = cloaked
			}
		}
	}
}

func claudeBillingHeader(body map[string]any) string {
	content, err := json.Marshal(body)
	if err != nil {
		content = []byte("{}")
	}
	sum := sha256.Sum256(content)
	cch := hex.EncodeToString(sum[:])[:5]
	build := make([]byte, 2)
	_, _ = rand.Read(build)
	buildHash := hex.EncodeToString(build)[:3]
	return fmt.Sprintf("%s cc_version=%s.%s; cc_entrypoint=sdk-cli; cch=%s;",
		claudeBillingPrefix, providers.ClaudeCLIVersion, buildHash, cch)
}

func prependClaudeBillingBlock(body map[string]any, billing string) {
	block := map[string]any{"type": "text", "text": billing}
	sys, ok := body["system"]
	if !ok || sys == nil {
		body["system"] = []any{block}
		return
	}
	switch v := sys.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			body["system"] = []any{block}
			return
		}
		body["system"] = []any{block, map[string]any{"type": "text", "text": v}}
	case []any:
		if len(v) > 0 {
			if first, ok := v[0].(map[string]any); ok {
				if text, _ := first["text"].(string); strings.HasPrefix(text, claudeBillingPrefix) {
					return
				}
			}
		}
		body["system"] = append([]any{block}, v...)
	}
}

func injectClaudeUserID(body map[string]any, accessToken, sessionID string) {
	metadata, _ := body["metadata"].(map[string]any)
	if metadata == nil {
		metadata = map[string]any{}
	}
	if _, exists := metadata["user_id"]; !exists {
		metadata["user_id"] = claudeFakeUserID(sessionID, accessToken)
	}
	body["metadata"] = metadata
}

// claudeFakeUserID builds the JSON string Claude Code puts in metadata.user_id:
// {"device_id":"<64hex>","account_uuid":"<uuid>","session_id":"<uuid>"}.
// device_id/account_uuid derive from the token (stable per account), session_id
// is per connection.
func claudeFakeUserID(sessionID, accessToken string) string {
	deviceSum := sha256.Sum256([]byte("device:" + accessToken))
	payload := struct {
		DeviceID    string `json:"device_id"`
		AccountUUID string `json:"account_uuid"`
		SessionID   string `json:"session_id"`
	}{
		DeviceID:    hex.EncodeToString(deviceSum[:]),
		AccountUUID: deriveClaudeUUID("account:" + accessToken),
		SessionID:   sessionID,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	return string(raw)
}

// deriveClaudeUUID produces a deterministic UUID-v4-shaped identifier.
func deriveClaudeUUID(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	h := hex.EncodeToString(sum[:])
	variant := (hexNibble(h[16]) & 0x3) | 0x8
	return fmt.Sprintf("%s-%s-4%s-%x%s-%s", h[0:8], h[8:12], h[13:16], variant, h[17:20], h[20:32])
}

func hexNibble(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return 0
}
