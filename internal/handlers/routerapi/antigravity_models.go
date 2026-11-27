package routerapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"lamrouter/internal/log"
	"lamrouter/internal/providers"
)

// Antigravity publishes its real catalog through v1internal:fetchAvailableModels,
// and the payload is keyed on the client version in the User-Agent: a retired
// identity is served a trimmed list, so the model picker silently froze on
// whatever was hardcoded when this file was written. Every sync now asks
// upstream instead of trusting a literal in the source.

// antigravityCatalogEntry is one model as CloudCode describes it.
type antigravityCatalogEntry struct {
	DisplayName string `json:"displayName"`
	MaxTokens   int    `json:"maxTokens"`
}

type antigravityCatalogResponse struct {
	Models map[string]antigravityCatalogEntry `json:"models"`
}

// antigravityFallbackModels is used only when the live fetch cannot run (no
// connection, expired token without refresh token, upstream failure). It mirrors
// the catalog the current identity serves, so a network hiccup cannot empty the
// picker.
var antigravityFallbackModels = []string{
	"claude-opus-4-6-thinking",
	"claude-sonnet-4-6",
	"gemini-2.5-flash",
	"gemini-2.5-flash-lite",
	"gemini-3-flash",
	"gemini-3.1-flash-image",
	"gemini-3.1-flash-lite",
	"gemini-3.5-flash-lite",
	"gemini-3.8-flash-high",
	"gemini-3.8-flash-low",
	"gemini-3.8-flash-medium",
	"gemini-3.8-flash-tiered",
	"gemini-4-hydrogen-high",
	"gemini-4-hydrogen-low",
	"gemini-4-hydrogen-medium",
	"gemini-4-hydrogen-xhigh",
	"gpt-oss-120b-medium",
}

// antigravityConnectionToken returns an access token for the first active
// Antigravity connection, refreshing it when it is about to expire.
func (h *RouterAPIHandler) antigravityConnectionToken(ctx context.Context) (string, error) {
	rows, err := h.db.Query(`SELECT id, COALESCE(data, '') FROM providerConnections
		WHERE LOWER(provider) = 'antigravity' AND COALESCE(isActive, 1) = 1
		ORDER BY COALESCE(priority, 100) ASC`)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	type candidate struct {
		id   string
		data map[string]any
	}
	var candidates []candidate
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			continue
		}
		var data map[string]any
		if err := json.Unmarshal([]byte(raw), &data); err != nil {
			continue
		}
		candidates = append(candidates, candidate{id: id, data: data})
	}
	if len(candidates) == 0 {
		return "", fmt.Errorf("no active antigravity connection")
	}

	var lastErr error
	for _, c := range candidates {
		token := antigravityStringField(c.data, "accessToken")
		if token == "" {
			token = antigravityStringField(c.data, "apiKey")
		}
		if token == "" {
			continue
		}
		if !antigravityTokenExpiring(c.data) {
			return token, nil
		}
		refreshed, err := h.refreshAntigravityConnection(ctx, c.id, c.data)
		if err != nil {
			lastErr = err
			log.Warn("antigravity", "model sync token refresh failed", "conn", c.id, "error", err)
			continue
		}
		return refreshed, nil
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", fmt.Errorf("no antigravity access token on any active connection")
}

func antigravityStringField(data map[string]any, key string) string {
	if v, ok := data[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

// antigravityTokenExpiring reports whether expiresAt is inside the refresh
// window. A missing or unparseable stamp is treated as valid: a token with no
// expiry recorded is better tried than skipped.
func antigravityTokenExpiring(data map[string]any) bool {
	raw := antigravityStringField(data, "expiresAt")
	if raw == "" {
		return false
	}
	exp, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return false
	}
	return time.Now().After(exp.Add(-2 * time.Minute))
}

// refreshAntigravityConnection trades the stored refresh token for a new access
// token and persists it back, so the next chat request does not repeat the work.
func (h *RouterAPIHandler) refreshAntigravityConnection(ctx context.Context, connID string, data map[string]any) (string, error) {
	refreshToken := antigravityStringField(data, "refreshToken")
	if refreshToken == "" {
		return "", fmt.Errorf("no refresh token")
	}
	cfg, ok := providers.KnownOAuthConfigs["antigravity"]
	if !ok || cfg.ClientID == "" {
		return "", fmt.Errorf("antigravity oauth client not configured")
	}
	resp, err := providers.RefreshToken(cfg, refreshToken)
	if err != nil {
		return "", err
	}
	if resp.AccessToken == "" {
		return "", fmt.Errorf("refresh returned empty access token")
	}
	data["accessToken"] = resp.AccessToken
	data["apiKey"] = resp.AccessToken
	if resp.ExpiresIn > 0 {
		data["expiresAt"] = time.Now().Add(time.Duration(resp.ExpiresIn) * time.Second).Format(time.RFC3339)
	}
	if merged, err := json.Marshal(data); err == nil {
		_, _ = h.db.Exec(`UPDATE providerConnections SET data = ?, updatedAt = ? WHERE id = ?`,
			string(merged), time.Now().UTC().Format(time.RFC3339), connID)
	}
	log.Info("antigravity", "model sync refreshed token", "conn", connID)
	return resp.AccessToken, nil
}

// fetchAntigravityCatalog asks CloudCode for the catalog the current client
// identity is entitled to.
func fetchAntigravityCatalog(ctx context.Context, client *http.Client, token string) (map[string]antigravityCatalogEntry, error) {
	baseURL := ""
	if cfg, ok := providers.GetKnownProviderConfig("antigravity"); ok {
		baseURL = strings.TrimRight(cfg.BaseURL, "/")
	}
	if baseURL == "" {
		baseURL = "https://daily-cloudcode-pa.googleapis.com"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		baseURL+"/v1internal:fetchAvailableModels", bytes.NewReader([]byte("{}")))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", providers.AntigravityUserAgent())
	req.Header.Set("x-goog-api-client", providers.AntigravityGoogAPIClient)

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetchAvailableModels HTTP %d: %s", resp.StatusCode, antigravityErrorMessage(body))
	}
	if bytes.Contains(body, []byte("no longer supported")) {
		return nil, fmt.Errorf("client version %s retired upstream: %s",
			providers.AntigravityClientVersion(), antigravityErrorMessage(body))
	}

	var parsed antigravityCatalogResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode catalog: %w", err)
	}
	if len(parsed.Models) == 0 {
		return nil, fmt.Errorf("catalog response carried no models")
	}
	return parsed.Models, nil
}

// antigravityErrorMessage digs the human message out of a Google error envelope
// so logs never show a sliced JSON fragment.
func antigravityErrorMessage(body []byte) string {
	var envelope struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil && envelope.Error.Message != "" {
		return envelope.Error.Message
	}
	if len(body) > 300 {
		body = body[:300]
	}
	return strings.TrimSpace(string(body))
}

// antigravityCatalogIDs converts the upstream map into sorted model ids.
// tab_* entries are IDE tab-completion helpers, not chat models, and a
// "-disabled" suffix is Google's marker for a model the current plan cannot
// call; both are skipped so the picker only offers usable models.
func antigravityCatalogIDs(models map[string]antigravityCatalogEntry) (usable []string, planGated []string) {
	names := make([]string, 0, len(models))
	for name := range models {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		low := strings.ToLower(name)
		if strings.HasPrefix(low, "tab_") || strings.HasPrefix(low, "chat_") || low == "" {
			continue
		}
		if strings.HasSuffix(low, "-disabled") {
			planGated = append(planGated, name)
			continue
		}
		usable = append(usable, name)
	}
	return usable, planGated
}

// replaceAntigravityModels makes provider_models match the catalog exactly:
// new models appear enabled, vanished ones are dropped together with their
// stale health rows, and operator toggles on surviving models are preserved.
func (h *RouterAPIHandler) replaceAntigravityModels(models []map[string]any) int {
	now := time.Now().UnixMilli()
	tx, err := h.db.Begin()
	if err != nil {
		return 0
	}
	defer tx.Rollback()

	ids := make([]any, 0, len(models)+2)
	ids = append(ids, "antigravity")
	placeholders := make([]string, 0, len(models))
	for _, m := range models {
		mid, _ := m["id"].(string)
		if mid == "" {
			continue
		}
		display, _ := m["displayName"].(string)
		ctxLen, _ := m["contextLength"].(int)
		isActive := 1
		if active, ok := m["isActive"].(bool); ok && !active {
			isActive = 0
		}
		ids = append(ids, mid)
		placeholders = append(placeholders, "?")
		if _, err := tx.Exec(`INSERT INTO provider_models (provider_id, model_id, display_name, context_length, is_custom, is_active, created_at)
			VALUES ('antigravity', ?, ?, ?, 0, ?, ?)
			ON CONFLICT(provider_id, model_id) DO UPDATE SET
				display_name = excluded.display_name,
				context_length = CASE WHEN excluded.context_length > 0 THEN excluded.context_length ELSE provider_models.context_length END,
				created_at = excluded.created_at`,
			mid, display, ctxLen, isActive, now); err != nil {
			log.Warn("antigravity", "model upsert failed", "model", mid, "error", err)
		}
	}

	if len(placeholders) > 0 {
		inList := strings.Join(placeholders, ",")
		if _, err := tx.Exec(`DELETE FROM provider_models WHERE provider_id = 'antigravity'
			AND COALESCE(is_custom, 0) = 0 AND model_id NOT IN (`+inList+`)`, ids[1:]...); err != nil {
			log.Warn("antigravity", "prune provider_models failed", "error", err)
		}
		if _, err := tx.Exec(`DELETE FROM model_health WHERE provider_id = 'antigravity'
			AND model_id NOT IN (`+inList+`)`, ids[1:]...); err != nil {
			log.Warn("antigravity", "prune model_health failed", "error", err)
		}
	}
	if err := tx.Commit(); err != nil {
		log.Warn("antigravity", "model catalog commit failed", "error", err)
		return 0
	}
	return len(placeholders)
}

// syncAntigravityCatalog runs the full refresh and returns the catalog rows in
// the shape the provider API expects.
func (h *RouterAPIHandler) syncAntigravityCatalog(ctx context.Context) ([]map[string]any, error) {
	client := &http.Client{Timeout: 20 * time.Second}
	token, err := h.antigravityConnectionToken(ctx)
	if err != nil {
		return nil, err
	}
	upstream, err := fetchAntigravityCatalog(ctx, client, token)
	if err != nil {
		return nil, err
	}

	usable, planGated := antigravityCatalogIDs(upstream)
	models := make([]map[string]any, 0, len(usable)+len(planGated))
	for _, id := range usable {
		entry := upstream[id]
		models = append(models, map[string]any{
			"id":            "antigravity/" + id,
			"object":        "model",
			"displayName":   entry.DisplayName,
			"contextLength": entry.MaxTokens,
			"isActive":      true,
		})
	}
	// Plan-gated models stay visible in the provider panel so an upgrade is
	// obvious, but arrive disabled so they never sit in the chat picker.
	for _, id := range planGated {
		entry := upstream[id]
		models = append(models, map[string]any{
			"id":            "antigravity/" + id,
			"object":        "model",
			"displayName":   entry.DisplayName,
			"contextLength": entry.MaxTokens,
			"isActive":      false,
		})
	}

	count := h.replaceAntigravityModels(models)
	log.Info("antigravity", "model catalog synced",
		"usable", len(usable), "planGated", len(planGated), "written", count,
		"clientVersion", providers.AntigravityClientVersion())
	return models, nil
}

// fallbackAntigravityModels rebuilds the static safety-net catalog.
func fallbackAntigravityModels() []map[string]any {
	models := make([]map[string]any, 0, len(antigravityFallbackModels))
	for _, id := range antigravityFallbackModels {
		models = append(models, map[string]any{"id": "antigravity/" + id, "object": "model", "isActive": true})
	}
	return models
}

// RefreshAntigravityCatalogOnStartup keeps the picker honest without waiting for
// a manual sync: the catalog changes on Google's schedule, not ours.
func (h *RouterAPIHandler) RefreshAntigravityCatalogOnStartup() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var n int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM providerConnections
		WHERE LOWER(provider) = 'antigravity' AND COALESCE(isActive, 1) = 1`).Scan(&n); err != nil || n == 0 {
		return
	}
	if _, err := h.syncAntigravityCatalog(ctx); err != nil {
		log.Warn("antigravity", "startup model sync failed", "error", err)
	}
}
