package chat

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"lamrouter/internal/constants"
	"lamrouter/internal/log"
	"lamrouter/internal/models"
	"lamrouter/internal/providers"
	internalproxy "lamrouter/internal/proxy"
)

// GetBestConnection retrieves the highest-priority active connection for a provider.
// When connectionID is non-empty, it fetches that specific connection directly.
func (h *ChatHandler) GetBestConnection(provider string, connectionID string, excludeIDs []string, model string) (*models.ProviderConnection, *ConnectionData, error) {
	return h.getBestConnection(provider, connectionID, excludeIDs, model)
}

func (h *ChatHandler) getBestConnection(provider string, connectionID string, excludeIDs []string, model string) (*models.ProviderConnection, *ConnectionData, error) {
	if model != "" && !h.Repo.IsProviderAvailable(provider, model) {
		log.Warn("health", "unhealthy provider", "provider", provider, "model", model)
	}

	var conn *models.ProviderConnection
	var err error

	if connectionID != "" {
		conn, err = h.Repo.GetProviderConnectionByID(connectionID)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to fetch connection %s: %w", connectionID, err)
		}
		if conn == nil {
			return nil, nil, fmt.Errorf("connection %s not found", connectionID)
		}
	} else {
		connections, queryErr := h.Repo.GetProviderConnections(provider, true)
		if queryErr != nil {
			return nil, nil, fmt.Errorf("failed to query connections for %s: %w", provider, queryErr)
		}
		if len(connections) == 0 {
			// Fallback: check providers table directly (handles imported or UI-configured providers)
			var provID, provName, provBaseURL, provAPIKey, provAccessToken, provRefreshToken, provHeaders, provSpecificData sql.NullString
			row := h.Repo.RawDB().QueryRow(`SELECT id, name, base_url, api_key, access_token, refresh_token, custom_headers, provider_specific_data 
				FROM providers WHERE (LOWER(provider_id) = LOWER(?) OR LOWER(id) = LOWER(?)) AND enabled = 1 LIMIT 1`, provider, provider)
			if err := row.Scan(&provID, &provName, &provBaseURL, &provAPIKey, &provAccessToken, &provRefreshToken, &provHeaders, &provSpecificData); err == nil {
				nameStr := provName.String
				connDataMap := make(map[string]any)
				if provAPIKey.Valid && provAPIKey.String != "" {
					connDataMap["apiKey"] = provAPIKey.String
				}
				if provAccessToken.Valid && provAccessToken.String != "" {
					connDataMap["accessToken"] = provAccessToken.String
				}
				if provRefreshToken.Valid && provRefreshToken.String != "" {
					connDataMap["refreshToken"] = provRefreshToken.String
				}
				if provBaseURL.Valid && provBaseURL.String != "" {
					connDataMap["baseUrl"] = provBaseURL.String
				}
				if provSpecificData.Valid && provSpecificData.String != "" {
					var psd map[string]any
					if err := json.Unmarshal([]byte(provSpecificData.String), &psd); err == nil {
						for k, v := range psd {
							connDataMap[k] = v
						}
					}
				}
				dataBytes, _ := json.Marshal(connDataMap)
				dynConn := &models.ProviderConnection{
					ID:       provID.String,
					Provider: provider,
					Name:     &nameStr,
					IsActive: 1,
					Data:     string(dataBytes),
				}
				connections = append(connections, dynConn)
			}
		}

		if len(connections) == 0 {
			if cfg, ok := providers.KnownProviders[provider]; ok && cfg.NoAuth {
				// Inject virtual connection for no-auth provider with optional proxy pool strategy from settings
				connData := &ConnectionData{
					AccessToken: "public",
				}
				settings, err := h.Repo.GetSettings()
				if err == nil && settings != nil && settings.ProviderStrategies != nil {
					if strat, ok := settings.ProviderStrategies[provider]; ok {
						if strat.ProxyPoolID != "" && strat.ProxyPoolID != "__none__" {
							connData.ProxyPoolID = strat.ProxyPoolID
						}
					}
				}
				publicName := "Public"
				conn := &models.ProviderConnection{
					ID:       "noauth",
					Provider: provider,
					Name:     &publicName,
					IsActive: 1,
				}
				return conn, connData, nil
			}
			return nil, nil, fmt.Errorf("no active connections for provider: %s", provider)
		}

		excludeSet := make(map[string]bool, len(excludeIDs))
		for _, id := range excludeIDs {
			excludeSet[id] = true
		}

		conn = nil
		for _, c := range connections {
			if excludeSet[c.ID] {
				continue
			}
			// Skip connections that have an active per-connection model lock
			if model != "" {
				if locked, _ := h.Repo.IsConnectionModelLocked(c.ID, model); locked {
					continue
				}
			}
			conn = c
			break
		}
		if conn == nil {
			return nil, nil, fmt.Errorf("no available connections for provider: %s (all excluded)", provider)
		}
	}

	var connData ConnectionData
	if conn.Data != "" {
		if err := json.Unmarshal([]byte(conn.Data), &connData); err != nil {
			return nil, nil, fmt.Errorf("failed to parse connection data: %w", err)
		}
	}

	return conn, &connData, nil
}

// GetProviderConfig returns the upstream configuration for a provider.
func (h *ChatHandler) GetProviderConfig(provider string, connData *ConnectionData) (*providers.ProviderConfig, error) {
	return h.getProviderConfig(provider, connData)
}

func (h *ChatHandler) getProviderConfig(provider string, connData *ConnectionData) (*providers.ProviderConfig, error) {
	var baseCfg *providers.ProviderConfig

	if connData != nil && connData.BaseURL != "" {
		baseURL := connData.BaseURL
		baseCfg = &providers.ProviderConfig{
			BaseURL:    baseURL,
			AuthHeader: constants.HeaderAuthorization,
			AuthScheme: constants.AuthSchemeBearer,
		}
	} else if cfg, ok := providers.GetKnownProviderConfig(provider); ok {
		// Clone config so per-request headers don't mutate global registry
		cloned := cfg
		baseCfg = &cloned
	} else {
		node, nodeData, err := h.Repo.GetProviderNodeByID(provider)
		if err != nil {
			return nil, fmt.Errorf("failed to look up provider node %s: %w", provider, err)
		}
		if node != nil && nodeData != nil && nodeData.BaseURL != "" {
			baseURL := nodeData.BaseURL
			if !strings.HasSuffix(baseURL, "/chat/completions") {
				if strings.HasSuffix(baseURL, "/v1") || strings.HasSuffix(baseURL, "/v1/") {
					baseURL = strings.TrimRight(baseURL, "/") + "/chat/completions"
				} else {
					baseURL = strings.TrimRight(baseURL, "/") + "/v1/chat/completions"
				}
			}
			baseCfg = &providers.ProviderConfig{
				BaseURL:    baseURL,
				AuthHeader: constants.HeaderAuthorization,
				AuthScheme: constants.AuthSchemeBearer,
			}
		}
	}

	if baseCfg == nil {
		return nil, fmt.Errorf("provider %q has no baseUrl in connection data and is not in KnownProviders", provider)
	}

	// A Claude connection holding an OAuth access token speaks a different
	// dialect than one holding an API key. Applied before the relay rewrite so
	// the rewritten URL keeps the beta suffix.
	applyClaudeOAuthConfig(provider, connData, baseCfg)

	// Check if this connection uses an Edge Relay Proxy Pool (Vercel, Cloudflare, Deno)
	if connData != nil {
		var relayURL string
		var noProxy string

		if connData.ProxyPoolID != "" {
			if pool, err := h.Repo.GetProxyPool(connData.ProxyPoolID); err == nil && pool != nil && pool.IsActive {
				if pool.Type == "vercel" || pool.Type == "cloudflare" || pool.Type == "deno" {
					relayURL = pool.NextURL()
					noProxy = pool.NoProxy
				}
			}
		}
		if relayURL == "" && connData.ProviderSpecificData != nil {
			if u, ok := connData.ProviderSpecificData["vercelRelayUrl"].(string); ok && u != "" {
				relayURL = u
				if np, ok := connData.ProviderSpecificData["connectionNoProxy"].(string); ok {
					noProxy = np
				}
			}
		}

		if relayURL != "" && !internalproxy.ShouldBypassNoProxy(baseCfg.BaseURL, noProxy) {
			cloned := *baseCfg
			cloned.StaticHeaders = internalproxy.BuildEdgeRelayHeaders(baseCfg.BaseURL, cloned.StaticHeaders)
			cloned.BaseURL = relayURL
			return &cloned, nil
		}
	}

	return baseCfg, nil
}

// ExtractAPIKey gets the API key from a connection's data.
func ExtractAPIKey(connData *ConnectionData) string {
	return extractAPIKey(connData)
}

func extractAPIKey(connData *ConnectionData) string {
	if connData.APIKey != "" {
		return connData.APIKey
	}
	return connData.AccessToken
}

// isAnthropicOAuthToken reports whether token is a Claude OAuth access token.
// Anthropic issues OAuth tokens with the sk-ant-oat prefix; API keys use
// sk-ant-api, and the two are not interchangeable.
func isAnthropicOAuthToken(token string) bool {
	return strings.HasPrefix(token, "sk-ant-oat")
}

// applyClaudeOAuthConfig rewires the Claude transport when the connection holds
// an OAuth access token. Anthropic accepts those only as Authorization: Bearer
// with the oauth beta flag; API keys keep x-api-key. The claude-cli identity
// and ?beta=true are what the OAuth flow expects to see.
func applyClaudeOAuthConfig(provider string, connData *ConnectionData, cfg *providers.ProviderConfig) {
	if cfg == nil || (provider != "claude" && provider != "anthropic") {
		return
	}

	token := ""
	if connData != nil {
		token = connData.AccessToken
		if isAnthropicOAuthToken(connData.APIKey) {
			token = connData.APIKey
		}
	}
	if !isAnthropicOAuthToken(token) {
		return
	}

	cfg.AuthHeader = constants.HeaderAuthorization
	cfg.AuthScheme = constants.AuthSchemeBearer

	// Copy the map: the cloned provider config still shares StaticHeaders with
	// the global registry and must not mutate it.
	headers := make(map[string]string, len(cfg.StaticHeaders)+3)
	for k, v := range cfg.StaticHeaders {
		headers[k] = v
	}
	headers["Anthropic-Beta"] = providers.MergeAnthropicBeta(headers["Anthropic-Beta"], providers.ClaudeCLIBetaFlags)
	if headers["anthropic-version"] == "" && headers["Anthropic-Version"] == "" {
		headers["anthropic-version"] = "2023-06-01"
	}
	if headers[constants.HeaderUserAgent] == "" {
		headers[constants.HeaderUserAgent] = "claude-cli/" + providers.ClaudeCLIVersion + " (external, sdk-cli)"
	}
	if headers["X-App"] == "" {
		headers["X-App"] = "cli"
	}
	if headers["anthropic-dangerous-direct-browser-access"] == "" {
		headers["anthropic-dangerous-direct-browser-access"] = "true"
	}
	cfg.StaticHeaders = headers

	if !strings.Contains(cfg.BaseURL, "beta=true") {
		sep := "?"
		if strings.Contains(cfg.BaseURL, "?") {
			sep = "&"
		}
		cfg.BaseURL += sep + "beta=true"
	}
}

// GetClientForConnection returns an http.Client configured with ProxyPool transport if set.
func (h *ChatHandler) GetClientForConnection(connData *ConnectionData) *http.Client {
	return h.getClientForConnection(connData)
}

func (h *ChatHandler) getClientForConnection(connData *ConnectionData) *http.Client {
	if connData == nil {
		return h.Client
	}

	var proxyURLStr string
	var proxyType string
	var strictProxy bool

	// 1. Resolve from ProxyPool
	if connData.ProxyPoolID != "" {
		pool, err := h.Repo.GetProxyPool(connData.ProxyPoolID)
		if err == nil && pool != nil && pool.IsActive {
			proxyURLStr = pool.NextURL()
			proxyType = pool.Type
			strictProxy = pool.StrictProxy
		}
	}

	// 2. Fallback to legacy connection proxy
	if proxyURLStr == "" {
		proxyEnabled := connData.ConnectionProxyEnabled
		proxyURL := connData.ConnectionProxyURL
		if !proxyEnabled && connData.ProviderSpecificData != nil {
			if en, ok := connData.ProviderSpecificData["connectionProxyEnabled"].(bool); ok {
				proxyEnabled = en
			}
			if u, ok := connData.ProviderSpecificData["connectionProxyUrl"].(string); ok {
				proxyURL = u
			}
			if sp, ok := connData.ProviderSpecificData["strictProxy"].(bool); ok {
				strictProxy = sp
			}
		}
		if proxyEnabled && proxyURL != "" {
			proxyURLStr = proxyURL
			proxyType = "http"
		}
	}

	// 3. Fallback to global outbound_proxy setting from system_settings
	if proxyURLStr == "" {
		var globalProxy string
		_ = h.Repo.RawDB().QueryRow("SELECT value FROM system_settings WHERE key = 'outbound_proxy'").Scan(&globalProxy)
		if strings.TrimSpace(globalProxy) != "" {
			proxyURLStr = strings.TrimSpace(globalProxy)
			proxyType = "http"
		}
	}

	if proxyURLStr == "" {
		return h.Client
	}

	parsedURL, err := url.Parse(proxyURLStr)
	if err != nil {
		log.Warn("proxy", "invalid proxy pool url", "pool", connData.ProxyPoolID, "url", proxyURLStr, "error", err)
		if strictProxy {
			log.Error("proxy", "strict proxy enabled but proxy url invalid", "url", proxyURLStr)
		}
		return h.Client
	}

	if proxyType == "http" || proxyType == "" {
		transport := &http.Transport{
			Proxy: http.ProxyURL(parsedURL),
		}
		return &http.Client{
			Transport: transport,
			Timeout:   h.Client.Timeout,
		}
	}

	// For Edge Relays (vercel, cloudflare, deno), standard client is used because
	// URL rewriting and x-relay headers are handled at request time.
	return h.Client
}
