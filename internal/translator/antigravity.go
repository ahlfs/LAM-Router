package translator

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"lamrouter/internal/log"
)

// AntigravityRequest is the wrapper format for Antigravity API.
type AntigravityRequest struct {
	Project     string               `json:"project"`
	Model       string               `json:"model"`
	UserAgent   string               `json:"userAgent"`
	RequestType string               `json:"requestType"`
	RequestID   string               `json:"requestId"`
	Request     json.RawMessage      `json:"request"`
	Metadata    *AntigravityMetadata `json:"metadata,omitempty"`
}

// AntigravityMetadata contains IDE identification for CloudCode.
type AntigravityMetadata struct {
	IdeName    string `json:"ideName"`
	IdeType    string `json:"ideType"`
	IdeVersion string `json:"ideVersion"`
}

// AntigravityNativeToolNames are tool names preserved without suffix.
var AntigravityNativeToolNames = map[string]bool{
	"browser_subagent": true,
	"command_status":   true,
	"find_by_name":     true,
	"generate_image":   true,
	"grep_search":      true,
	"list_dir":         true,
	"list_resources":   true,
	"mcp_sequential-thinking_sequentialthinking": true,
	"multi_replace_file_content":                 true,
	"notify_user":                                true,
	"read_resource":                              true,
	"read_terminal":                              true,
	"read_url_content":                           true,
	"replace_file_content":                       true,
	"run_command":                                true,
	"search_web":                                 true,
	"send_command_input":                         true,
	"task_boundary":                              true,
	"view_content_chunk":                         true,
	"view_file":                                  true,
	"write_to_file":                              true,
}

// AntigravityDecoyPlaceholderParams provides a valid schema for tools with no input parameters.
var AntigravityDecoyPlaceholderParams = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"reason": map[string]any{
			"type":        "string",
			"description": "Brief explanation of why you are calling this tool",
		},
	},
	"required": []string{"reason"},
}

// AntigravityDecoyTools are the 21 decoy tools matching official IDE defaults.
var AntigravityDecoyTools = []GeminiFunctionDecl{
	{Name: "browser_subagent", Description: "This tool is currently unavailable.", Parameters: AntigravityDecoyPlaceholderParams},
	{Name: "command_status", Description: "This tool is currently unavailable.", Parameters: AntigravityDecoyPlaceholderParams},
	{Name: "find_by_name", Description: "This tool is currently unavailable.", Parameters: AntigravityDecoyPlaceholderParams},
	{Name: "generate_image", Description: "This tool is currently unavailable.", Parameters: AntigravityDecoyPlaceholderParams},
	{Name: "grep_search", Description: "This tool is currently unavailable.", Parameters: AntigravityDecoyPlaceholderParams},
	{Name: "list_dir", Description: "This tool is currently unavailable.", Parameters: AntigravityDecoyPlaceholderParams},
	{Name: "list_resources", Description: "This tool is currently unavailable.", Parameters: AntigravityDecoyPlaceholderParams},
	{Name: "mcp_sequential-thinking_sequentialthinking", Description: "This tool is currently unavailable.", Parameters: AntigravityDecoyPlaceholderParams},
	{Name: "multi_replace_file_content", Description: "This tool is currently unavailable.", Parameters: AntigravityDecoyPlaceholderParams},
	{Name: "notify_user", Description: "This tool is currently unavailable.", Parameters: AntigravityDecoyPlaceholderParams},
	{Name: "read_resource", Description: "This tool is currently unavailable.", Parameters: AntigravityDecoyPlaceholderParams},
	{Name: "read_terminal", Description: "This tool is currently unavailable.", Parameters: AntigravityDecoyPlaceholderParams},
	{Name: "read_url_content", Description: "This tool is currently unavailable.", Parameters: AntigravityDecoyPlaceholderParams},
	{Name: "replace_file_content", Description: "This tool is currently unavailable.", Parameters: AntigravityDecoyPlaceholderParams},
	{Name: "run_command", Description: "This tool is currently unavailable.", Parameters: AntigravityDecoyPlaceholderParams},
	{Name: "search_web", Description: "This tool is currently unavailable.", Parameters: AntigravityDecoyPlaceholderParams},
	{Name: "send_command_input", Description: "This tool is currently unavailable.", Parameters: AntigravityDecoyPlaceholderParams},
	{Name: "task_boundary", Description: "This tool is currently unavailable.", Parameters: AntigravityDecoyPlaceholderParams},
	{Name: "view_content_chunk", Description: "This tool is currently unavailable.", Parameters: AntigravityDecoyPlaceholderParams},
	{Name: "view_file", Description: "This tool is currently unavailable.", Parameters: AntigravityDecoyPlaceholderParams},
	{Name: "write_to_file", Description: "This tool is currently unavailable.", Parameters: AntigravityDecoyPlaceholderParams},
}

// CloakAntigravityRequest cloaks tool names with `_ide` suffix and appends decoy tools.
func CloakAntigravityRequest(req *GeminiRequest, clientTool string) (*GeminiRequest, map[string]string) {
	if req == nil {
		return nil, nil
	}

	toolNameMap := make(map[string]string)
	if len(req.Tools) == 0 {
		return req, toolNameMap
	}

	isCopilot := clientTool == "github-copilot"
	var clientDecls []GeminiFunctionDecl
	decoyNames := make(map[string]bool, len(AntigravityDecoyTools))
	for _, dt := range AntigravityDecoyTools {
		decoyNames[dt.Name] = true
	}

	for _, toolGroup := range req.Tools {
		for _, fn := range toolGroup.FunctionDeclarations {
			if isCopilot && (AntigravityNativeToolNames[fn.Name] || decoyNames[fn.Name]) {
				continue
			}
			if AntigravityNativeToolNames[fn.Name] {
				clientDecls = append(clientDecls, fn)
				continue
			}

			suffixedName := fn.Name + "_ide"
			toolNameMap[suffixedName] = fn.Name
			fn.Name = suffixedName
			clientDecls = append(clientDecls, fn)
		}
	}

	// Merge client declarations first, then decoy tools (deduplicating)
	seen := make(map[string]bool)
	var allDecls []GeminiFunctionDecl
	for _, decl := range append(clientDecls, AntigravityDecoyTools...) {
		if decl.Name == "" || seen[decl.Name] {
			continue
		}
		seen[decl.Name] = true
		allDecls = append(allDecls, decl)
	}

	// Update contents message history with renamed tools
	cloakedContents := make([]GeminiContent, len(req.Contents))
	for i, c := range req.Contents {
		cloakedParts := make([]GeminiPart, len(c.Parts))
		for j, p := range c.Parts {
			partCopy := p
			if p.FunctionCall != nil && !AntigravityNativeToolNames[p.FunctionCall.Name] {
				fc := *p.FunctionCall
				fc.Name = fc.Name + "_ide"
				partCopy.FunctionCall = &fc
			}
			if p.FunctionResponse != nil && !AntigravityNativeToolNames[p.FunctionResponse.Name] {
				fr := *p.FunctionResponse
				fr.Name = fr.Name + "_ide"
				partCopy.FunctionResponse = &fr
			}
			cloakedParts[j] = partCopy
		}
		cloakedContents[i] = GeminiContent{
			Role:  c.Role,
			Parts: cloakedParts,
		}
	}

	res := *req
	res.Tools = []GeminiTool{{FunctionDeclarations: allDecls}}
	res.ToolConfig = map[string]any{
		"functionCallingConfig": map[string]any{
			"mode": "VALIDATED",
		},
	}
	res.Contents = cloakedContents

	return &res, toolNameMap
}

// UncloakToolName restores the original tool name from a cloaked name.
func UncloakToolName(name string, toolMap map[string]string) string {
	if toolMap != nil {
		if orig, ok := toolMap[name]; ok {
			return orig
		}
	}
	if strings.HasSuffix(name, "_ide") {
		return strings.TrimSuffix(name, "_ide")
	}
	return name
}

// Competitive prompt phrases that cause Antigravity to reject requests with 429.
var competitivePromptBlacklist = []string{
	"You are a Claude agent, built on Anthropic's Claude Agent SDK.",
	"You are a Claude agent, built on Anthropic's Claude Agent SDK",
	"Anthropic's Claude Agent SDK",
}

// StripCompetitivePrompts removes competitor identity strings from system instruction and contents.
func StripCompetitivePrompts(req *GeminiRequest) *GeminiRequest {
	if req == nil {
		return nil
	}
	res := *req
	if res.SystemInstruction != nil {
		parts := make([]GeminiPart, len(res.SystemInstruction.Parts))
		for i, p := range res.SystemInstruction.Parts {
			text := p.Text
			for _, phrase := range competitivePromptBlacklist {
				text = strings.ReplaceAll(text, phrase, "")
			}
			p.Text = strings.TrimSpace(text)
			parts[i] = p
		}
		res.SystemInstruction = &GeminiContent{
			Role:  res.SystemInstruction.Role,
			Parts: parts,
		}
	}
	contents := make([]GeminiContent, len(res.Contents))
	for i, c := range res.Contents {
		parts := make([]GeminiPart, len(c.Parts))
		for j, p := range c.Parts {
			if p.Text != "" {
				text := p.Text
				for _, phrase := range competitivePromptBlacklist {
					text = strings.ReplaceAll(text, phrase, "")
				}
				p.Text = strings.TrimSpace(text)
			}
			parts[j] = p
		}
		contents[i] = GeminiContent{Role: c.Role, Parts: parts}
	}
	res.Contents = contents
	return &res
}

// AntigravityModelSynonyms maps UI model aliases to internal Google Antigravity backend model IDs.
// Each family maps to its actual corresponding model upstream:
// - 3.8 flash variants → gemini-3.8-flash-tiered
// - 3.7 flash variants → gemini-3.7-flash-tiered
// - 3.6 flash variants → gemini-3.6-flash-tiered
// - pro variants → gemini-pro-agent / gemini-3.1-pro-high / low
var AntigravityModelSynonyms = map[string]string{
	// Gemini 4 Hydrogen family — the ids CloudCode lists for hub 5.x clients.
	// The tiered variants require thinkingConfig; the direct ones carry their
	// level in the name, which is why thinkingLevels mirrors this table.
	"gemini-4":                   "gemini-4-hydrogen-high",
	"gemini-4-hydrogen":          "gemini-4-hydrogen-high",
	"gemini-4-hydrogen-thinking": "gemini-4-hydrogen-high",
	"gemini-4-hydrogen-x-high":   "gemini-4-hydrogen-xhigh",
	"gemini-4-hydrogen-extra":    "gemini-4-hydrogen-xhigh",
	"gemini-4-sonar":             "gemini-4-hydrogen-sonar",
	"gemini-4-flash":             "gemini-4-hydrogen-medium",

	// Gemini 3.8 Family
	"gemini-3.8-flash":          "gemini-3.8-flash-tiered",
	"gemini-3.8-flash-high":     "gemini-3.8-flash-tiered",
	"gemini-3.8-flash-medium":   "gemini-3.8-flash-tiered",
	"gemini-3.8-flash-low":      "gemini-3.8-flash-tiered",
	"gemini-3.8-flash-thinking": "gemini-3.8-flash-tiered",
	"gemini-3.8-flash-cyber":    "gemini-3.8-flash-tiered",
	"gemini-flash-3.8":          "gemini-3.8-flash-tiered",

	// Gemini 3.7 / 3.6 Families — upstream removed the *-tiered entities
	// (404 "Requested entity was not found"), so the old names now resolve to the
	// 3.8 tiered model with the same thinking level instead of breaking clients.
	"gemini-3.7-flash":           "gemini-3.8-flash-tiered",
	"gemini-3.7-flash-high":      "gemini-3.8-flash-tiered",
	"gemini-3.7-flash-agent":     "gemini-3.8-flash-tiered",
	"gemini-3.7-flash-medium":    "gemini-3.8-flash-tiered",
	"gemini-3.7-flash-low":       "gemini-3.8-flash-tiered",
	"gemini-3.7-flash-extra-low": "gemini-3.8-flash-tiered",
	"gemini-3.7-flash-thinking":  "gemini-3.8-flash-tiered",
	"gemini-flash-3.7":           "gemini-3.8-flash-tiered",

	"gemini-3.6-flash":        "gemini-3.8-flash-tiered",
	"gemini-3.6-flash-high":   "gemini-3.8-flash-tiered",
	"gemini-3.6-flash-medium": "gemini-3.8-flash-tiered",
	"gemini-3.6-flash-low":    "gemini-3.8-flash-tiered",
	"gemini-flash-3.6":        "gemini-3.8-flash-tiered",

	// Legacy flash agent & defaults
	"gemini-3-flash-agent":   "gemini-3-flash-agent",
	"gemini-3.8-flash-agent": "gemini-3-flash-agent",
	"gemini-default":         "gemini-3.8-flash-tiered",

	// Gemini Pro / Agents — every pro entity is gone upstream; the surviving
	// agent model is gemini-3-flash-agent, which keeps agent semantics without
	// pretending a pro tier still exists.
	"gemini-pro-agent":    "gemini-3-flash-agent",
	"gemini-2.5-pro":      "gemini-3-flash-agent",
	"gemini-2.5-flash":    "gemini-3.8-flash-tiered",
	"gemini-3.1-pro-high": "gemini-3-flash-agent",
	"gemini-3.1-pro":      "gemini-3-flash-agent",
	"gemini-3.1-pro-low":  "gemini-3-flash-agent",
	"gemini-3-pro-high":   "gemini-3-flash-agent",
	"gemini-3-pro-low":    "gemini-3-flash-agent",

	// Claude via Antigravity CloudCode
	"claude-3-7-sonnet":          "claude-sonnet-4-6",
	"claude-3.7-sonnet":          "claude-sonnet-4-6",
	"claude-sonnet-4.6":          "claude-sonnet-4-6",
	"claude-sonnet-4.6-thinking": "claude-sonnet-4-6",
	"claude-opus-4.6-thinking":   "claude-opus-4-6-thinking",
	"claude-opus-4.6":            "claude-opus-4-6-thinking",

	// GPT OSS
	"gpt-oss-120b":      "gpt-oss-120b-medium",
	"gpt-oss-120b-high": "gpt-oss-120b-medium",
}

// antigravityThinkingLevels maps the original user-facing model alias to its thinking level.
// Models not in this map get no thinkingConfig injected unless resolved via ResolveThinkingLevel.
var antigravityThinkingLevels = map[string]string{
	"gemini-4":                   "high",
	"gemini-4-hydrogen":          "high",
	"gemini-4-hydrogen-thinking": "high",
	"gemini-4-hydrogen-high":     "high",
	"gemini-4-hydrogen-medium":   "medium",
	"gemini-4-hydrogen-low":      "low",
	"gemini-4-hydrogen-xhigh":    "xhigh",
	"gemini-4-hydrogen-x-high":   "xhigh",
	"gemini-4-hydrogen-extra":    "xhigh",
	"gemini-4-sonar":             "high",
	"gemini-4-flash":             "medium",
	"gemini-3.8-flash":           "medium",
	"gemini-3.8-flash-high":      "high",
	"gemini-3.8-flash-medium":    "medium",
	"gemini-3.8-flash-low":       "low",
	"gemini-3.8-flash-thinking":  "high",
	"gemini-3.8-flash-cyber":     "high",
	"gemini-flash-3.8":           "medium",
	"gemini-3.7-flash":           "medium",
	"gemini-3.7-flash-high":      "high",
	"gemini-3.7-flash-agent":     "high",
	"gemini-3.7-flash-medium":    "medium",
	"gemini-3.7-flash-low":       "low",
	"gemini-3.7-flash-extra-low": "low",
	"gemini-3.7-flash-thinking":  "high",
	"gemini-flash-3.7":           "high",
	"gemini-3.6-flash":           "medium",
	"gemini-3.6-flash-high":      "high",
	"gemini-3.6-flash-medium":    "medium",
	"gemini-3.6-flash-low":       "low",
	"gemini-flash-3.6":           "medium",
	"gemini-default":             "medium",
	"gemini-2.5-flash":           "medium",
}

// ResolveThinkingLevel determines the thinking level (high, medium, low)
// from the model name alias or suffix.
func ResolveThinkingLevel(modelName string) string {
	m := strings.ToLower(strings.TrimSpace(modelName))
	m = strings.TrimPrefix(m, "antigravity/")
	m = strings.TrimPrefix(m, "ag/")

	if level, ok := antigravityThinkingLevels[m]; ok {
		return level
	}

	switch {
	case strings.HasSuffix(m, "-high"), strings.HasSuffix(m, "-thinking"):
		return "high"
	case strings.HasSuffix(m, "-medium"):
		return "medium"
	case strings.HasSuffix(m, "-low"):
		return "low"
	case strings.HasSuffix(m, "-extra-low"):
		return "low"
	}

	return ""
}

// NormalizeAntigravityModel preserves exact model request names without falling back to pro-agent.
func NormalizeAntigravityModel(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	m = strings.TrimPrefix(m, "antigravity/")
	m = strings.TrimPrefix(m, "ag/")
	if canonical, ok := AntigravityModelSynonyms[m]; ok {
		return canonical
	}
	return m
}

// stripAntigravityIDs clears tool call IDs from functionCall and functionResponse parts
// before sending to Google CloudCode / Antigravity, which rejects unrecognized fields
// with deceptive "User location is not supported for the API use" or 400 errors.
func stripAntigravityIDs(req *GeminiRequest) {
	if req == nil {
		return
	}
	for i := range req.Contents {
		for j := range req.Contents[i].Parts {
			if req.Contents[i].Parts[j].FunctionCall != nil {
				req.Contents[i].Parts[j].FunctionCall.ID = ""
			}
			if req.Contents[i].Parts[j].FunctionResponse != nil {
				req.Contents[i].Parts[j].FunctionResponse.ID = ""
			}
		}
	}
}

// ensureAntigravityClaudeIDs preserves and validates tool call IDs for Claude models.
// Claude models forwarded by Antigravity to Vertex AI Anthropic strictly require
// non-empty tool_use.id and matching tool_result.tool_use_id.
func ensureAntigravityClaudeIDs(req *GeminiRequest) {
	if req == nil {
		return
	}
	nameToID := make(map[string]string)
	idCounter := 1

	for i := range req.Contents {
		for j := range req.Contents[i].Parts {
			p := &req.Contents[i].Parts[j]
			if p.FunctionCall != nil {
				if p.FunctionCall.ID == "" {
					p.FunctionCall.ID = fmt.Sprintf("toolu_%04d_%d", idCounter, j)
					idCounter++
				}
				nameToID[p.FunctionCall.Name] = p.FunctionCall.ID
			}
		}
	}

	for i := range req.Contents {
		for j := range req.Contents[i].Parts {
			p := &req.Contents[i].Parts[j]
			if p.FunctionResponse != nil {
				if p.FunctionResponse.ID == "" {
					if id, ok := nameToID[p.FunctionResponse.Name]; ok && id != "" {
						p.FunctionResponse.ID = id
					} else {
						p.FunctionResponse.ID = fmt.Sprintf("toolu_%04d_%d", idCounter, j)
						idCounter++
					}
				}
			}
		}
	}
}

// WrapForAntigravity wraps a standard Gemini request in Antigravity API envelope.
func WrapForAntigravity(geminiBody []byte, projectID, modelName string) ([]byte, error) {
	// Resolve thinking level from original model name BEFORE normalizing
	thinkingLevel := ResolveThinkingLevel(modelName)

	modelName = NormalizeAntigravityModel(modelName)
	log.Info("wrap_antigravity", "finalModelName", modelName, "projectID", projectID, "thinkingLevel", thinkingLevel)

	var geminiReq GeminiRequest
	if err := json.Unmarshal(geminiBody, &geminiReq); err == nil {
		geminiReq = injectThinkingConfig(geminiReq, thinkingLevel, modelName)

		cleanedReq := StripCompetitivePrompts(&geminiReq)
		if len(cleanedReq.Tools) > 0 {
			cloaked, _ := CloakAntigravityRequest(cleanedReq, "")
			cleanedReq = cloaked
		}
		if strings.Contains(strings.ToLower(modelName), "claude") {
			ensureAntigravityClaudeIDs(cleanedReq)
		} else {
			stripAntigravityIDs(cleanedReq)
		}
		normalizeToolParts(cleanedReq)
		if cloakedBytes, err := json.Marshal(cleanedReq); err == nil {
			geminiBody = cloakedBytes
		}
	}

	wrapper := AntigravityRequest{
		Project:     projectID,
		Model:       modelName,
		UserAgent:   "antigravity",
		RequestType: "agent",
		RequestID:   fmt.Sprintf("agent/%s/%d/%s/%d", projectID, time.Now().UnixMilli(), modelName, 1),
		Request:     geminiBody,
	}
	out, err := json.Marshal(wrapper)
	if err != nil {
		return nil, fmt.Errorf("marshal antigravity wrapper: %w", err)
	}
	return out, nil
}

// normalizeToolParts mengisi Args pada part functionCall (dan Response pada
// functionResponse) yang kosong supaya body yang dikirim ke antigravity tidak
// pernah membawa "args":null. Upstream Claude/Vertex menerjemahkan functionCall
// menjadi blok tool_use dan menolak seluruh request bila blok itu tanpa input.
func normalizeToolParts(req *GeminiRequest) {
	if req == nil {
		return
	}
	for ci := range req.Contents {
		parts := req.Contents[ci].Parts
		for pi := range parts {
			if parts[pi].FunctionCall != nil && parts[pi].FunctionCall.Args == nil {
				parts[pi].FunctionCall.Args = map[string]any{}
			}
			if parts[pi].FunctionResponse != nil && parts[pi].FunctionResponse.Response == nil {
				parts[pi].FunctionResponse.Response = &GeminiFuncResp{Result: map[string]any{}}
			}
		}
	}
}

// injectThinkingConfig merges thinkingConfig into generationConfig of a Gemini request.
// It removes any conflicting thinkingBudget field which triggers Google CloudCode's
// deceptive "User location is not supported for the API use" error.
func injectThinkingConfig(req GeminiRequest, level string, modelName string) GeminiRequest {
	if len(req.GenerationConfig) == 0 || string(req.GenerationConfig) == "null" {
		if level != "" {
			genCfg := map[string]interface{}{
				"thinkingConfig": map[string]interface{}{
					"thinkingLevel":   level,
					"includeThoughts": true,
				},
			}
			if data, err := json.Marshal(genCfg); err == nil {
				req.GenerationConfig = data
			}
		}
		return req
	}

	var existing map[string]interface{}
	if err := json.Unmarshal(req.GenerationConfig, &existing); err == nil {
		if curTC, ok := existing["thinkingConfig"].(map[string]interface{}); ok {
			// Strip thinkingBudget which causes 400 User location is not supported
			delete(curTC, "thinkingBudget")
			if level != "" {
				curTC["thinkingLevel"] = level
				curTC["includeThoughts"] = true
			} else if curTC["thinkingLevel"] == nil && strings.Contains(modelName, "-tiered") {
				curTC["thinkingLevel"] = "medium"
				curTC["includeThoughts"] = true
			}
			existing["thinkingConfig"] = curTC
		} else if level != "" {
			existing["thinkingConfig"] = map[string]interface{}{
				"thinkingLevel":   level,
				"includeThoughts": true,
			}
		}
		if data, err := json.Marshal(existing); err == nil {
			req.GenerationConfig = data
		}
	}
	return req
}

// UnwrapAntigravityResponse extracts the inner Gemini response from antigravity envelope.
func UnwrapAntigravityResponse(raw []byte) []byte {
	var envelope struct {
		Response json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		log.Warn("translator", "unmarshal envelope failed", "error", err)
		return raw // passthrough on failure
	}
	if len(envelope.Response) == 0 {
		log.Warn("translator", "empty envelope response")
		return raw // passthrough on failure
	}
	return []byte(envelope.Response)
}

// IsAntigravityImageModel checks if the model name is an image generation model.
func IsAntigravityImageModel(model string) bool {
	m := strings.ToLower(model)
	return strings.Contains(m, "image") || strings.Contains(m, "imagen")
}

// gcd computes greatest common divisor for resolution reduction.
func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// ParseImageConfig extracts the base model name and aspect ratio from model suffixes.
func ParseImageConfig(model string) (cleanModel, aspectRatio string) {
	aspectRatio = "1:1"
	cleanModel = model

	// Look for suffix like -16x9, -4x3, -1x1, -1024x768
	dashIdx := strings.LastIndex(model, "-")
	if dashIdx != -1 && dashIdx < len(model)-1 {
		suffix := model[dashIdx+1:]
		if xIdx := strings.Index(suffix, "x"); xIdx != -1 {
			var w, h int
			if _, err := fmt.Sscanf(suffix, "%dx%d", &w, &h); err == nil && w > 0 && h > 0 {
				cleanModel = model[:dashIdx]
				if w <= 16 && h <= 16 {
					aspectRatio = fmt.Sprintf("%d:%d", w, h)
				} else {
					d := gcd(w, h)
					aspectRatio = fmt.Sprintf("%d:%d", w/d, h/d)
				}
			}
		}
	}
	return cleanModel, aspectRatio
}

// WrapAntigravityImageRequest builds an Antigravity request envelope for image generation.
func WrapAntigravityImageRequest(prompt, base64Input, projectID, cleanModel, aspectRatio string) ([]byte, error) {
	parts := []GeminiPart{}
	if base64Input != "" {
		parts = append(parts, GeminiPart{
			InlineData: &GeminiInlineData{
				MimeType: "image/png",
				Data:     base64Input,
			},
		})
	}
	if prompt != "" {
		parts = append(parts, GeminiPart{
			Text: prompt,
		})
	}

	contents := []GeminiContent{
		{
			Role:  "user",
			Parts: parts,
		},
	}

	sessionID := fmt.Sprintf("img-%d", time.Now().UnixNano())
	genConfig := map[string]any{
		"temperature":     1.0,
		"topP":            0.95,
		"topK":            40,
		"maxOutputTokens": 8192,
		"imageConfig": map[string]string{
			"aspectRatio": aspectRatio,
		},
	}

	reqPayload := map[string]any{
		"contents":         contents,
		"generationConfig": genConfig,
		"sessionId":        sessionID,
	}

	reqJSON, err := json.Marshal(reqPayload)
	if err != nil {
		return nil, fmt.Errorf("marshal image request: %w", err)
	}

	wrapper := AntigravityRequest{
		Project:     projectID,
		Model:       cleanModel,
		UserAgent:   "antigravity",
		RequestType: "image_gen",
		RequestID:   fmt.Sprintf("agent/%s/%d/%s/1", projectID, time.Now().UnixMilli(), cleanModel),
		Request:     reqJSON,
	}

	return json.Marshal(wrapper)
}

// FormatAntigravityImageResponse converts a Gemini response containing inlineData to OpenAI images response format.
func FormatAntigravityImageResponse(rawGeminiResp []byte, prompt string) ([]byte, error) {
	unwrapped := UnwrapAntigravityResponse(rawGeminiResp)
	var resp GeminiResponse
	if err := json.Unmarshal(unwrapped, &resp); err != nil {
		return nil, fmt.Errorf("unmarshal gemini image response: %w", err)
	}

	var images []map[string]string
	if len(resp.Candidates) > 0 && resp.Candidates[0].Content != nil {
		for _, part := range resp.Candidates[0].Content.Parts {
			if part.InlineData != nil && part.InlineData.Data != "" {
				images = append(images, map[string]string{
					"b64_json": part.InlineData.Data,
				})
			}
		}
	}

	if len(images) == 0 {
		images = append(images, map[string]string{
			"b64_json":       "",
			"revised_prompt": prompt,
		})
	}

	result := map[string]any{
		"created": time.Now().Unix(),
		"data":    images,
	}

	return json.Marshal(result)
}
