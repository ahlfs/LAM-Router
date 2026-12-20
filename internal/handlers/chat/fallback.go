package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"lamrouter/internal/log"
	"net/http"
	"slices"
	"strings"
	"time"

	"lamrouter/internal/cache"
	"lamrouter/internal/providers"
	"lamrouter/internal/proxy/executor"
	"lamrouter/internal/tokensaver"
	"lamrouter/internal/tracing"
	"lamrouter/internal/translator"
	"lamrouter/internal/usagetracker"
)

// handleAccountFallback attempts to forward a request with automatic account fallback.
func (h *ChatHandler) handleAccountFallback(
	ctx context.Context,
	w http.ResponseWriter,
	provider string,
	model string,
	pinnedConnectionID string,
	body []byte,
	isStream bool,
	translateResponse bool,
	endpoint string,
) error {
	if pinnedConnectionID != "" {
		connObj, connData, err := h.getBestConnection(provider, pinnedConnectionID, nil, model)
		if err != nil {
			pinnedErr := fmt.Errorf("pinned connection %s: %w", pinnedConnectionID, err)
			h.LogError(&UsageLogInfo{
				Provider:     provider,
				Model:        model,
				ConnectionID: pinnedConnectionID,
				ClientAPIKey: extractClientKeyFromContext(ctx),
				Endpoint:     endpoint,
			}, http.StatusBadRequest, 0, body, pinnedErr.Error())
			return pinnedErr
		}
		log.Debug("fallback", "pinned", "pinnedConn", pinnedConnectionID, "connObj", connObj.ID)
		return h.tryForwardWithConnection(ctx, w, provider, model, connObj.ID, connData, body, isStream, translateResponse, endpoint)
	}

	if !h.Repo.IsProviderAvailable(provider, model) {
		log.Warn("fallback", "skip unhealthy", "provider", provider, "model", model)
		unhealthyErr := fmt.Errorf("provider %s/%s is unhealthy", provider, model)
		h.LogError(&UsageLogInfo{
			Provider:     provider,
			Model:        model,
			ClientAPIKey: extractClientKeyFromContext(ctx),
			Endpoint:     endpoint,
		}, http.StatusServiceUnavailable, 0, body, unhealthyErr.Error())
		return unhealthyErr
	}

	allConns, err := h.Repo.GetProviderConnections(provider, true)
	if err != nil || len(allConns) == 0 {
		if cfg, ok := providers.KnownProviders[provider]; ok && (cfg.NoAuth || cfg.DefaultAPIKey != "") {
			apiKey := cfg.DefaultAPIKey
			if apiKey == "" {
				apiKey = "public"
			}
			return h.tryForwardWithConnection(ctx, w, provider, model, "default", &ConnectionData{APIKey: apiKey}, body, isStream, translateResponse, endpoint)
		}
		noConnErr := fmt.Errorf("no active connections for provider: %s", provider)
		h.LogError(&UsageLogInfo{
			Provider:     provider,
			Model:        model,
			ClientAPIKey: extractClientKeyFromContext(ctx),
			Endpoint:     endpoint,
		}, http.StatusBadGateway, 0, body, noConnErr.Error())
		return noConnErr
	}

	var excludeIDs []string
	var lastErr error
	for _, c := range allConns {
		if slices.Contains(excludeIDs, c.ID) {
			continue
		}
		connObj, connData, err := h.getBestConnection(provider, c.ID, nil, model)
		if err != nil || connObj == nil {
			continue
		}
		apiKey := extractAPIKey(connData)
		if apiKey == "" {
			providerCfg, pErr := h.getProviderConfig(provider, connData)
			if pErr == nil && providerCfg.DefaultAPIKey != "" {
				apiKey = providerCfg.DefaultAPIKey
			} else if !executor.ProfileIsCredential(provider) {
				continue
			}
		}
		log.Debug("fallback", "connection", "conn", c.ID, "connObj", connObj.ID)
		if err := h.tryForwardWithConnection(ctx, w, provider, model, c.ID, connData, body, isStream, translateResponse, endpoint); err == nil {
			return nil
		} else {
			lastErr = err
		}
		var ue *upstreamError
		if errors.As(lastErr, &ue) {
			// Demote the failed connection to the end of the priority queue, but only
			// when the status actually says something about the account. A 400/404/
			// 413/422 is about the request or the model, and 499 is the client hanging
			// up: demoting for those sends healthy accounts to the back of the queue
			// for a failure they did not cause.
			if connectionFaultStatus(ue.StatusCode) {
				_ = h.Repo.DemoteConnectionToLowest(c.ID, provider)
				log.Warn("fallback", "demoted failed connection to lowest priority", "conn", c.ID, "provider", provider, "status", ue.StatusCode)
			} else {
				log.Info("fallback", "not demoting connection: request-level error", "conn", c.ID, "provider", provider, "status", ue.StatusCode)
			}

			if providers.RetryableStatusCodes[ue.StatusCode] {
				// Extract error text from upstream body for classification
				errorText := extractErrorText(ue.Body)
				// Get current backoff level from this connection
				currentBackoffLevel := h.Repo.GetConnectionBackoffLevel(connObj.ID)
				// Classify error to get dynamic cooldown
				classification := providers.ClassifyError(ue.StatusCode, errorText, currentBackoffLevel)
				cooldownSec := int((classification.CooldownMs + 999) / 1000) // ceil to seconds
				errMsg := errorText
				if errMsg == "" {
					errMsg = fmt.Sprintf("%d upstream error", ue.StatusCode)
				}
				h.Repo.LockConnectionModel(connObj.ID, model, cooldownSec, classification.NewBackoffLevel)
				log.Warn("fallback", "connection locked", "conn", connObj.ID, "provider", provider, "model", model, "status", ue.StatusCode, "cooldown_s", cooldownSec)
				excludeIDs = append(excludeIDs, c.ID)
				continue
			}
		} else if lastErr != nil {
			// Non-upstream network/timeout failure: also demote connection
			_ = h.Repo.DemoteConnectionToLowest(c.ID, provider)
			log.Warn("fallback", "demoted connection due to error", "conn", c.ID, "provider", provider, "error", lastErr)
		}
		return lastErr
	}
	if lastErr != nil {
		return lastErr
	}
	return fmt.Errorf("no available connections for provider: %s", provider)
}

// tryForwardWithConnection attempts a single upstream request using the given connection data.
func (h *ChatHandler) tryForwardWithConnection(
	ctx context.Context,
	w http.ResponseWriter,
	provider string,
	model string,
	connectionID string,
	connData *ConnectionData,
	body []byte,
	isStream bool,
	translateResponse bool,
	endpoint string,
) error {
	ctx = translator.WithUsageCapture(ctx)

	providerCfg, err := h.getProviderConfig(provider, connData)
	if err != nil {
		return fmt.Errorf("get config for %s/%s: %w", provider, model, err)
	}

	apiKey := extractAPIKey(connData)
	if apiKey == "" {
		if providerCfg.DefaultAPIKey != "" {
			apiKey = providerCfg.DefaultAPIKey
		} else if !executor.ProfileIsCredential(provider) {
			return &upstreamError{StatusCode: http.StatusUnauthorized, Body: []byte(`{"error":{"message":"no API key found","type":"auth_error","code":401}}`)}
		}
	}

	if connectionID != "" {
		rekey, _, err := h.refreshOAuthTokenIfExpired(connectionID, apiKey)
		if err == nil {
			apiKey = rekey
		} else {
			log.Warn("fallback", "OAuth token refresh error", "conn", connectionID, "error", err)
		}
	}

	bodyForUpstream := body
	if (provider == "claude" || provider == "anthropic") && isAnthropicOAuthToken(apiKey) {
		// Anthropic's newest models are gated on the Claude Code identity block
		// for OAuth tokens; without it the API answers 429 "Error".
		if withIdentity, idErr := translator.EnsureClaudeCodeIdentity(bodyForUpstream); idErr != nil {
			log.Warn("chat", "claude identity block not applied", "error", idErr)
		} else {
			bodyForUpstream = withIdentity
		}
	}
	pipedBody, compressionSaved := h.applyTokenSavers(bodyForUpstream)

	if translateResponse && (provider == "claude" || provider == "anthropic") && isAnthropicOAuthToken(apiKey) {
		// Claude Code cloaking: rename client tools with the _ide suffix, append
		// Claude Code's native tool names as decoys and inject the billing
		// header + metadata.user_id, so Anthropic classifies the translated
		// request as Claude Code instead of a third-party harness (which would
		// be refused with 400 extra-usage when usage credits are off).
		sidSeed := connectionID
		if sidSeed == "" {
			sidSeed = apiKey
		}
		sessionID := translator.ClaudeSessionID(sidSeed)
		if cloaked, cloakErr := translator.ApplyClaudeOAuthCloak(pipedBody, apiKey, sessionID); cloakErr != nil {
			log.Warn("chat", "claude cloak not applied", "error", cloakErr)
		} else {
			pipedBody = cloaked
			// Copy: the provider config may share its header map with the
			// global registry.
			hdr := make(map[string]string, len(providerCfg.StaticHeaders)+1)
			for k, v := range providerCfg.StaticHeaders {
				hdr[k] = v
			}
			hdr["X-Claude-Code-Session-Id"] = sessionID
			providerCfg.StaticHeaders = hdr
		}
	}
	start := time.Now()
	metrics := &streamMetrics{}
	var fwdErr error

	usagetracker.GetTracker().TrackPending(model, provider, connectionID, true, false)
	defer func() {
		hasErr := fwdErr != nil
		usagetracker.GetTracker().TrackPending(model, provider, connectionID, false, hasErr)
	}()

	httpClient := h.getClientForConnection(connData)

	var projectID string
	if connData != nil && connData.ProjectID != "" {
		projectID = connData.ProjectID
	}

	if exec := executor.Get(provider); exec != nil {
		fwdErr = exec(w, &executor.Request{
			Ctx:           ctx,
			Client:        httpClient,
			Config:        providerCfg,
			APIKey:        apiKey,
			Body:          pipedBody,
			IsStream:      isStream,
			TranslateResp: translateResponse,
			ProjectID:     projectID,
			ResponseBuf:   &metrics.ResponseBuf,
			StartTime:     start,
			TTFT:          &metrics.TTFT,
		})
	} else if providerCfg.IsGeminiNative() {
		fwdErr = h.forwardGeminiNativeRequest(ctx, w, provider, providerCfg, apiKey, connectionID, pipedBody, isStream, translateResponse, metrics, httpClient)
	} else {
		fwdErr = h.forwardRequest(ctx, w, providerCfg, apiKey, pipedBody, isStream, translateResponse, metrics, httpClient)
	}

	var ue *upstreamError
	if errors.As(fwdErr, &ue) && ue.StatusCode == http.StatusUnauthorized && connectionID != "" {
		refreshedKey, _, rErr := h.forceRefreshOAuthToken(connectionID)
		if rErr == nil && refreshedKey != "" && refreshedKey != apiKey {
			log.Info("fallback", "reactive 401 token refresh success, retrying request", "conn", connectionID)
			apiKey = refreshedKey
			if exec := executor.Get(provider); exec != nil {
				fwdErr = exec(w, &executor.Request{
					Ctx:           ctx,
					Client:        httpClient,
					Config:        providerCfg,
					APIKey:        apiKey,
					Body:          pipedBody,
					IsStream:      isStream,
					TranslateResp: translateResponse,
					ResponseBuf:   &metrics.ResponseBuf,
					StartTime:     start,
					TTFT:          &metrics.TTFT,
				})
			} else if providerCfg.IsGeminiNative() {
				fwdErr = h.forwardGeminiNativeRequest(ctx, w, provider, providerCfg, apiKey, connectionID, pipedBody, isStream, translateResponse, metrics, httpClient)
			} else {
				fwdErr = h.forwardRequest(ctx, w, providerCfg, apiKey, pipedBody, isStream, translateResponse, metrics, httpClient)
			}
		}
	}

	latencyMs := time.Since(start).Milliseconds()

	// Lightweight request trace for /debug/traces (provider/model latency).
	status := "error"
	if fwdErr == nil {
		status = "200"
	} else if ue, ok := fwdErr.(*upstreamError); ok && ue.StatusCode > 0 {
		status = fmt.Sprintf("%d", ue.StatusCode)
	}
	tracing.Record(tracing.Span{
		Provider:   provider,
		Model:      model,
		Status:     status,
		DurationMs: latencyMs,
		TTFTMs:     metrics.TTFT,
	})

	if fwdErr == nil {
		// Clear any existing model lock on success (matching Next.js clearAccountError)
		if unlockErr := h.Repo.UnlockConnectionModel(connectionID, model); unlockErr != nil {
			log.Warn("fallback", "unlock failed", "provider", provider, "model", model, "error", unlockErr)
		}
		usage := translator.GetAndClearUsage(ctx)
		if usage == nil {
			usage = &translator.OpenAIUsage{}
		}
		clientKeyStr := extractClientKeyFromContext(ctx)

		logInfo := &UsageLogInfo{
			Provider:          provider,
			Model:             model,
			ConnectionID:      connectionID,
			APIKey:            apiKey,
			ClientAPIKey:      clientKeyStr,
			Endpoint:          endpoint,
			CompressionTokens: compressionSaved,
		}
		h.logUsage(logInfo, usage, latencyMs, body, metrics)

		// Cache valid response
		cacheInstance := cache.GetGlobalCache()
		if cacheInstance.IsEnabled() && metrics.ResponseBuf.Len() > 0 {
			if cacheKey, err := cacheInstance.GenerateKey(model, body); err == nil && cacheKey != "" {
				respBytes := metrics.ResponseBuf.Bytes()
				cacheInstance.Set(cacheKey, model, respBytes, "application/json", isStream, [][]byte{respBytes}, (usage.PromptTokens + usage.CompletionTokens))
			}
		}
	} else {
		var ue *upstreamError
		statusCode := 0
		if errors.As(fwdErr, &ue) {
			statusCode = ue.StatusCode
		}
		// antigravity with a cached "no project" verdict already logged its
		// one-time onboarding hint — don't re-WARN on every retried request.
		if projectProbeCached(connectionID) {
			log.Debug("fallback", "upstream skipped (cached no-project)", "provider", provider, "model", model, "conn", connectionID, "error", fwdErr)
		} else {
			log.Warn("fallback", "upstream failed", "provider", provider, "model", model, "conn", connectionID, "status", statusCode, "error", fwdErr)
		}

		if statusCode == 0 {
			if ctx.Err() != nil {
				statusCode = 499
			} else {
				statusCode = http.StatusBadGateway
			}
		}

		errMsg := fwdErr.Error()
		if ue != nil && len(ue.Body) > 0 {
			if txt := extractErrorText(ue.Body); txt != "" {
				errMsg = txt
			}
		}

		clientKeyStr := extractClientKeyFromContext(ctx)

		logInfo := &UsageLogInfo{
			Provider:          provider,
			Model:             model,
			ConnectionID:      connectionID,
			APIKey:            extractAPIKey(connData),
			ClientAPIKey:      clientKeyStr,
			Endpoint:          endpoint,
			CompressionTokens: compressionSaved,
		}
		h.LogError(logInfo, statusCode, latencyMs, body, errMsg)
	}
	return fwdErr
}

// applyTokenSavers runs RTK compression and prompt injection on the request body.
// Returns the processed body and the estimated tokens saved from compression.
// false from compress/inject means nothing changed (or unparseable) — keep original, not a failure.
func (h *ChatHandler) applyTokenSavers(body []byte) ([]byte, int) {
	// Prompt-injection guard: tag (never block) flagged user content. Early
	// detection here means operators can see abuse before it reaches upstream.
	// Toggle via settings.injectionGuardEnabled (off bypasses the scan).
	if h.TokenSaver.InjectionGuardEnabled() {
		if inj := tokensaver.DetectInjection(body); inj.Flagged {
			log.Warn("guard", "prompt injection flagged", "reasons", inj.Reasons, "messageId", inj.MessageID)
		}
	}
	out := body
	compressionTokensSaved := 0
	if h.TokenSaver.RTKEnabled() {
		origLen := len(out)
		if next, did := tokensaver.CompressMessages(out); did {
			if len(next) < origLen {
				compressionTokensSaved = (origLen - len(next)) / 4
			}
			out = next
		}
	}
	if h.TokenSaver.CavemanEnabled() {
		prompt := tokensaver.GetCavemanPrompt(h.TokenSaver.CavemanLevel())
		if next, did := tokensaver.InjectSystemPrompt(out, prompt); did {
			out = next
		}
	}
	if h.TokenSaver.PonytailEnabled() {
		prompt := tokensaver.GetPonytailPrompt(h.TokenSaver.PonytailLevel())
		if next, did := tokensaver.InjectSystemPrompt(out, prompt); did {
			out = next
		}
	}
	return out, compressionTokensSaved
}

// extractErrorText attempts to extract a human-readable error message from an upstream error JSON body.
// Returns "" when the body isn't parseable or has no message field.
func extractErrorText(body []byte) string {
	var parsed struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &parsed); err == nil && parsed.Error.Message != "" {
		return parsed.Error.Message
	}
	return ""
}

// extractRetryAfter extracts a retryAfter ISO timestamp from an upstream error JSON body.
// Checks common field names: retryAfter, retry_after, resetsAt, resets_at.
// Returns "" when not found or not parseable.
func extractRetryAfter(body []byte) string {
	var parsed struct {
		RetryAfter string `json:"retryAfter"`
		RetryAlt   string `json:"retry_after"`
		ResetsAt   string `json:"resetsAt"`
		ResetsAlt  string `json:"resets_at"`
		Error      struct {
			RetryAfter string `json:"retryAfter"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return ""
	}
	if parsed.RetryAfter != "" {
		return parsed.RetryAfter
	}
	if parsed.RetryAlt != "" {
		return parsed.RetryAlt
	}
	if parsed.ResetsAt != "" {
		return parsed.ResetsAt
	}
	if parsed.ResetsAlt != "" {
		return parsed.ResetsAlt
	}
	if parsed.Error.RetryAfter != "" {
		return parsed.Error.RetryAfter
	}
	return ""
}

// formatRetryAfter formats an ISO timestamp into a human-readable "reset after Xm Ys" string.
// Returns "" when the timestamp is empty, unparseable, or in the past.
func formatRetryAfter(isoTimestamp string) string {
	if isoTimestamp == "" {
		return ""
	}
	parsed, err := time.Parse(time.RFC3339, isoTimestamp)
	if err != nil {
		return ""
	}
	diffMs := time.Until(parsed)
	if diffMs <= 0 {
		return "reset after 0s"
	}
	totalSec := int((diffMs + 999) / 1000) // ceil
	h := totalSec / 3600
	m := (totalSec % 3600) / 60
	s := totalSec % 60
	var parts []string
	if h > 0 {
		parts = append(parts, fmt.Sprintf("%dh", h))
	}
	if m > 0 {
		parts = append(parts, fmt.Sprintf("%dm", m))
	}
	if s > 0 || len(parts) == 0 {
		parts = append(parts, fmt.Sprintf("%ds", s))
	}
	return "reset after " + strings.Join(parts, " ")
}

// connectionFaultStatus reports whether an upstream status is evidence that the
// account behind the connection is in trouble (auth, quota, rate limit or an
// upstream failure) rather than the request or the requested model being wrong.
func connectionFaultStatus(code int) bool {
	switch code {
	case http.StatusBadRequest,
		http.StatusNotFound,
		http.StatusRequestEntityTooLarge,
		http.StatusUnprocessableEntity,
		499: // client closed request
		return false
	}
	return true
}
