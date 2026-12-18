package chat

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"lamrouter/internal/cache"
	"lamrouter/internal/handlers/routerapi"
	"lamrouter/internal/handlerutil"
	"lamrouter/internal/log"
	"lamrouter/internal/models"
	"lamrouter/internal/promptinject"
	"lamrouter/internal/providers"
	"lamrouter/internal/translator"
	"lamrouter/internal/updater"
)

// HandleChatCompletions handles POST /v1/chat/completions (OpenAI format requests).
func (h *ChatHandler) HandleChatCompletions(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		h.LogEarlyError(r, http.StatusBadRequest, "failed to read request body", nil, "")
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	defer r.Body.Close()

	var reqBody struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if err := json.Unmarshal(body, &reqBody); err != nil {
		h.LogEarlyError(r, http.StatusBadRequest, "invalid JSON body", body, "")
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	if reqBody.Model == "" {
		h.LogEarlyError(r, http.StatusBadRequest, "missing model", body, "")
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "missing model")
		return
	}

	// Bypass synthetic requests (Claude Code naming, warmup, keepalive)
	if handleBypassRequest(w, body, reqBody.Model, reqBody.Stream) {
		return
	}

	modelInfo, err := h.resolveModel(reqBody.Model)
	if err != nil {
		h.LogEarlyError(r, http.StatusBadRequest, err.Error(), body, reqBody.Model)
		handlerutil.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Per-key model scope ("Restricted" in the dashboard). Checked before the
	// cache lookup and before any upstream call, so a cached response cannot
	// bypass the restriction and a denied model never spends provider quota.
	if msg := h.ModelScopeDenial(r, reqBody.Model, modelInfo); msg != "" {
		h.LogEarlyError(r, http.StatusForbidden, msg, body, reqBody.Model)
		handlerutil.WriteJSONErrorCode(w, http.StatusForbidden, "permission_error", "model_not_allowed", msg)
		return
	}

	// Prompt injection runs before the cache lookup so the cache key covers the
	// composed body: two combos whose prompts differ must never share an entry.
	// Global runs first, then the combo scope (see applyPromptInjection).
	body = h.applyPromptInjection(body, modelInfo, reqBody.Model, promptinject.FormatChat)

	// Exact Response Cache Layer Check
	cacheInstance := cache.GetGlobalCache()
	if cacheInstance.IsEnabled() {
		if cacheKey, err := cacheInstance.GenerateKey(modelInfo.Model, body); err == nil && cacheKey != "" {
			if cached, found := cacheInstance.Get(cacheKey); found {
				w.Header().Set("X-LAM-Cache", "HIT")
				if cached.IsStream {
					w.Header().Set("Content-Type", "text/event-stream")
					w.Header().Set("Cache-Control", "no-cache")
					w.Header().Set("Connection", "keep-alive")
					flusher, isFlusher := w.(http.Flusher)
					for _, chunk := range cached.Chunks {
						w.Write(chunk)
						if isFlusher {
							flusher.Flush()
						}
					}
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				w.Write(cached.ResponseBytes)
				return
			}
		}
	}

	if len(modelInfo.ComboModels) > 0 {
		if modelInfo.Strategy == "fusion" {
			h.handleFusion(r.Context(), w, body, modelInfo.ComboModels, modelInfo.Strategy, reqBody.Stream, false, reqBody.Model, modelInfo.StickyLimit)
			return
		}
		h.handleComboFallback(r.Context(), w, body, modelInfo.ComboModels, modelInfo.Strategy, reqBody.Stream, false, reqBody.Model, modelInfo.StickyLimit)
		return
	}

	// An OpenAI client (playground, SDK) calling a Claude provider: Anthropic
	// rejects OpenAI-only fields such as stream_options, so translate the body
	// to /v1/messages shape and translate the answer back.
	if modelInfo.Provider == "claude" || modelInfo.Provider == "anthropic" {
		claudeBody, convErr := translator.TranslateOpenAIToClaudeRequest(body)
		if convErr != nil {
			h.LogEarlyError(r, http.StatusBadRequest, convErr.Error(), body, reqBody.Model)
			handlerutil.WriteJSONError(w, http.StatusBadRequest, convErr.Error())
			return
		}
		h.handleSingleModel(r.Context(), w, claudeBody, modelInfo, reqBody.Stream, true)
		return
	}

	h.handleSingleModel(r.Context(), w, body, modelInfo, reqBody.Stream, false)
}

// handleSingleModel resolves a single ModelInfo and forwards the request upstream.
func (h *ChatHandler) handleSingleModel(ctx context.Context, w http.ResponseWriter, body []byte, modelInfo *ModelInfo, isStream bool, translateResponse bool) {
	cw := newCommittedResponseWriter(w)
	var upstreamBody map[string]any
	if err := json.Unmarshal(body, &upstreamBody); err != nil {
		h.LogEarlyError(nil, http.StatusBadRequest, "failed to parse request body", body, modelInfo.Model)
		handlerutil.WriteJSONError(cw, http.StatusBadRequest, "failed to parse request body")
		return
	}
	upstreamBody["model"] = modelInfo.Model

	upstreamJSON, err := json.Marshal(upstreamBody)
	if err != nil {
		h.LogEarlyError(nil, http.StatusInternalServerError, "failed to marshal upstream request", body, modelInfo.Model)
		handlerutil.WriteJSONError(w, http.StatusInternalServerError, "failed to marshal upstream request")
		return
	}

	result := h.handleAccountFallback(ctx, cw, modelInfo.Provider, modelInfo.Model, modelInfo.ConnectionID, upstreamJSON, isStream, translateResponse, "/v1/chat/completions")
	if result != nil {
		if cw.IsCommitted() {
			log.Error("chat", "upstream error after headers committed", "error", result)
			return
		}
		var ue *upstreamError
		if errors.As(result, &ue) {
			cw.Header().Set("Content-Type", "application/json")
			cw.WriteHeader(ue.StatusCode)
			cw.Write(ue.Body)
			return
		}
		handlerutil.WriteJSONError(cw, http.StatusBadGateway, fmt.Sprintf("upstream error: %v", result))
		return
	}

	// Cache successful response for identical queries
	cacheInstance := cache.GetGlobalCache()
	if cacheInstance.IsEnabled() && len(cw.recordedBody) > 0 {
		if cacheKey, err := cacheInstance.GenerateKey(modelInfo.Model, body); err == nil && cacheKey != "" {
			cacheInstance.Set(cacheKey, modelInfo.Model, cw.recordedBody, cw.Header().Get("Content-Type"), isStream, cw.recordedChunks, len(cw.recordedBody)/4)
		}
	}
}

// HandleMessages handles POST /v1/messages (Claude format requests).
func (h *ChatHandler) HandleMessages(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		log.Error("chat", "read body failed", "error", err)
		h.LogEarlyError(r, http.StatusBadRequest, "failed to read request body", nil, "")
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	defer r.Body.Close()

	var reqBody struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if err := json.Unmarshal(body, &reqBody); err != nil {
		log.Error("chat", "parse JSON failed", "error", err)
		h.LogEarlyError(r, http.StatusBadRequest, "invalid JSON body", body, "")
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	if reqBody.Model == "" {
		h.LogEarlyError(r, http.StatusBadRequest, "missing model", body, "")
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "missing model")
		return
	}

	modelInfo, err := h.resolveModel(reqBody.Model)
	if err != nil {
		log.Error("chat", "resolve model failed", "error", err, "model", reqBody.Model)
		h.LogEarlyError(r, http.StatusBadRequest, err.Error(), body, reqBody.Model)
		handlerutil.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Per-key model scope, enforced before prompt injection reaches upstream.
	if msg := h.ModelScopeDenial(r, reqBody.Model, modelInfo); msg != "" {
		h.LogEarlyError(r, http.StatusForbidden, msg, body, reqBody.Model)
		handlerutil.WriteJSONErrorCode(w, http.StatusForbidden, "permission_error", "model_not_allowed", msg)
		return
	}

	// Prompt injection applies to the Claude-shaped body the client sent, before
	// translation to the member provider's wire format. The engine's Claude
	// branch keeps block arrays (and their cache_control) intact; the translator
	// folds them into one OpenAI system message.
	body = h.applyPromptInjection(body, modelInfo, reqBody.Model, promptinject.FormatClaude)

	translateResponse := true
	var workingBody map[string]any
	if modelInfo.Provider == "claude" || modelInfo.Provider == "anthropic" {
		translateResponse = false
		if err := json.Unmarshal(body, &workingBody); err != nil {
			h.LogEarlyError(r, http.StatusBadRequest, "invalid JSON body", body, modelInfo.Model)
			handlerutil.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
	} else {
		openaiBody, err := translator.TranslateClaudeToOpenAI(body)
		if err != nil {
			log.Error("chat", "translate failed", "error", err)
			h.LogEarlyError(r, http.StatusBadRequest, fmt.Sprintf("translation error: %v", err), body, modelInfo.Model)
			handlerutil.WriteJSONError(w, http.StatusBadRequest, fmt.Sprintf("translation error: %v", err))
			return
		}
		if err := json.Unmarshal(openaiBody, &workingBody); err != nil {
			log.Error("chat", "parse translated failed", "error", err)
			h.LogEarlyError(r, http.StatusInternalServerError, "failed to parse translated request", body, modelInfo.Model)
			handlerutil.WriteJSONError(w, http.StatusInternalServerError, "failed to parse translated request")
			return
		}
	}
	workingBody["stream"] = reqBody.Stream

	if len(modelInfo.ComboModels) > 0 {
		if modelInfo.Strategy == "fusion" {
			bodyJSON, err := json.Marshal(workingBody)
			if err != nil {
				handlerutil.WriteJSONError(w, http.StatusInternalServerError, "failed to marshal request body")
				return
			}
			h.handleFusion(r.Context(), w, bodyJSON, modelInfo.ComboModels, modelInfo.Strategy, reqBody.Stream, translateResponse, reqBody.Model, modelInfo.StickyLimit)
			return
		}
		h.handleMessagesComboFallback(r.Context(), w, workingBody, modelInfo.ComboModels, modelInfo.Strategy, reqBody.Stream, reqBody.Model, modelInfo.StickyLimit)
		return
	}

	h.handleMessagesSingleModel(r.Context(), w, workingBody, modelInfo, reqBody.Stream, translateResponse)
}

// handleMessagesSingleModel forwards a translated Claude request for a single model.
func (h *ChatHandler) handleMessagesSingleModel(ctx context.Context, w http.ResponseWriter, translatedReq map[string]any, modelInfo *ModelInfo, isStream bool, translateResponse bool) {
	cw := newCommittedResponseWriter(w)
	translatedReq["model"] = modelInfo.Model
	finalBody, err := json.Marshal(translatedReq)
	if err != nil {
		handlerutil.WriteJSONError(cw, http.StatusInternalServerError, "failed to marshal translated request")
		return
	}

	result := h.handleAccountFallback(ctx, cw, modelInfo.Provider, modelInfo.Model, modelInfo.ConnectionID, finalBody, isStream, translateResponse, "/v1/v1/messages")
	if result != nil {
		if cw.IsCommitted() {
			log.Error("chat", "upstream error after headers committed", "error", result)
			return
		}
		var ue *upstreamError
		if errors.As(result, &ue) {
			cw.Header().Set("Content-Type", "application/json")
			cw.WriteHeader(ue.StatusCode)
			cw.Write(ue.Body)
			return
		}
		handlerutil.WriteJSONError(cw, http.StatusBadGateway, fmt.Sprintf("upstream error: %v", result))
	}
}

// HandleHealth responds with a simple health check status.
func (h *ChatHandler) HandleHealth(w http.ResponseWriter, r *http.Request) {
	handlerutil.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// HandleVersion responds with the proxy version details and update status.
func (h *ChatHandler) HandleVersion(w http.ResponseWriter, r *http.Request) {
	info := updater.GetCachedInfo()
	handlerutil.WriteJSON(w, http.StatusOK, info)
}

// HandleCheckUpdate fetches fresh update info from remote release server.
func (h *ChatHandler) HandleCheckUpdate(w http.ResponseWriter, r *http.Request) {
	info, err := updater.CheckUpdate(r.Context())
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadGateway, fmt.Sprintf("check update failed: %v", err))
		return
	}
	handlerutil.WriteJSON(w, http.StatusOK, info)
}

// HandleModels responds with the list of available model identifiers from the DB and active providers.
func (h *ChatHandler) HandleModels(w http.ResponseWriter, r *http.Request) {
	type modelObj struct {
		ID                  string `json:"id"`
		Object              string `json:"object"`
		Created             int64  `json:"created"`
		OwnedBy             string `json:"owned_by"`
		ContextLength       int    `json:"context_length,omitempty"`
		MaxCompletionTokens int    `json:"max_completion_tokens,omitempty"`
	}

	var data []modelObj
	seen := make(map[string]bool)
	now := time.Now().Unix()

	rawDB := h.Repo.RawDB()
	disabledSet := make(map[string]bool)
	if rawDB != nil {
		drows, err := rawDB.Query(`SELECT model_id FROM disabled_models UNION SELECT model_id FROM provider_models WHERE is_active = 0`)
		if err == nil {
			for drows.Next() {
				var mid string
				if err := drows.Scan(&mid); err == nil && mid != "" {
					disabledSet[mid] = true
					disabledSet[strings.ToLower(mid)] = true
				}
			}
			drows.Close()
		}
	}

	addModel := func(id, ownedBy string, ctxLen, maxOut int) {
		if id == "" || seen[id] || disabledSet[id] || disabledSet[strings.ToLower(id)] {
			return
		}
		seen[id] = true
		if ctxLen == 0 || maxOut == 0 {
			familyCtx, familyOut := providers.GetModelTokenLimits(id)
			if ctxLen == 0 {
				ctxLen = familyCtx
			}
			if maxOut == 0 {
				maxOut = familyOut
			}
		}
		data = append(data, modelObj{
			ID:                  id,
			Object:              "model",
			Created:             now,
			OwnedBy:             ownedBy,
			ContextLength:       ctxLen,
			MaxCompletionTokens: maxOut,
		})
	}

	aliases, err := h.Repo.GetModelAliases()
	if err == nil {
		for alias := range aliases {
			addModel(alias, "system", 0, 0)
		}
	}

	// 1. Static Combos from combos table
	combos, err := h.Repo.GetCombos()
	if err == nil {
		for _, c := range combos {
			addModel(c.Name, "combo", 0, 0)
		}
	}

	// 2. Dynamic Combos from fallback_rules table (created via UI Combo tab)
	if rawDB != nil {
		fbRows, err := rawDB.Query(`SELECT DISTINCT source_model FROM fallback_rules WHERE enabled = 1`)
		if err == nil {
			for fbRows.Next() {
				var sourceModel string
				if err := fbRows.Scan(&sourceModel); err == nil && sourceModel != "" {
					addModel(sourceModel, "combo", 0, 0)
				}
			}
			fbRows.Close()
		}
	}
	if rawDB != nil {
		// 1. Get list of active/connected providers (from both providers & providerConnections tables)
		connectedProviders := make(map[string]bool)

		prows, err := rawDB.Query(`SELECT DISTINCT LOWER(provider_id) FROM providers WHERE enabled = 1`)
		if err == nil {
			for prows.Next() {
				var pid string
				if err := prows.Scan(&pid); err == nil && pid != "" {
					connectedProviders[pid] = true
				}
			}
			prows.Close()
		}

		crows, err := rawDB.Query(`SELECT DISTINCT LOWER(provider) FROM providerConnections WHERE isActive = 1 OR isActive IS NULL`)
		if err == nil {
			for crows.Next() {
				var pid string
				if err := crows.Scan(&pid); err == nil && pid != "" {
					connectedProviders[pid] = true
				}
			}
			crows.Close()
		}

		// 2. Models from provider_models table (ONLY for connected providers)
		rows, err := rawDB.Query(`SELECT model_id, provider_id, context_length FROM provider_models WHERE is_active = 1 OR is_active IS NULL ORDER BY model_id ASC`)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var mid, pid string
				var ctxLen int
				if err := rows.Scan(&mid, &pid, &ctxLen); err == nil {
					lowPid := strings.ToLower(pid)
					if connectedProviders[lowPid] {
						addModel(mid, pid, ctxLen, 0)
					}
				}
			}
		}

		// 3. Custom models (ONLY for connected providers)
		custRows, err := rawDB.Query(`SELECT model_id, provider_id FROM custom_models ORDER BY model_id ASC`)
		if err == nil {
			defer custRows.Close()
			for custRows.Next() {
				var mid, pid string
				if err := custRows.Scan(&mid, &pid); err == nil {
					lowPid := strings.ToLower(pid)
					if connectedProviders[lowPid] {
						addModel(mid, pid, 0, 0)
					}
				}
			}
		}

		// 4. Preset Catalog seeds (ONLY for connected providers without dynamic models)
		for _, seed := range routerapi.KnownCatalogSeeds {
			sID := strings.ToLower(seed.ID)
			if connectedProviders[sID] {
				// Only add seed models if this connected provider has no rows in provider_models
				var count int
				_ = rawDB.QueryRow(`SELECT COUNT(*) FROM provider_models WHERE LOWER(provider_id) = ?`, sID).Scan(&count)
				if count == 0 {
					for _, m := range seed.Models {
						if mid, ok := m["id"].(string); ok {
							addModel(mid, sID, 0, 0)
						}
					}
				}
			}
		}
	}

	if data == nil {
		data = []modelObj{}
	}

	// A restricted key only advertises the models it may actually call. The
	// model routes are gated by the auth middleware, and a key can still reach
	// this handler unattributed in open-access mode, so the presented key is
	// resolved here too rather than assumed to be in the context.
	if key := h.requestScopeKey(r); key.Restricted() {
		allowed := make([]modelObj, 0, len(data))
		for _, m := range data {
			if key.ModelAllowed(m.ID) {
				allowed = append(allowed, m)
			}
		}
		data = allowed
	}

	handlerutil.WriteJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   data,
	})
}

// HandleModelsInfo returns metadata for a specific model.
// GET /v1/models/info?id={modelId}
func (h *ChatHandler) HandleModelsInfo(w http.ResponseWriter, r *http.Request) {
	modelID := r.URL.Query().Get("id")
	if modelID == "" {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "missing id query parameter")
		return
	}

	modelInfo, err := h.resolveModel(modelID)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusNotFound, fmt.Sprintf("model not found: %s", modelID))
		return
	}

	// Describing a model is a read of the same model surface /models lists, so a
	// restricted key gets the same answer here as an inference call would: denied
	// unless the model is inside its scope.
	if msg := h.ModelScopeDenial(r, modelID, modelInfo); msg != "" {
		handlerutil.WriteJSONErrorCode(w, http.StatusForbidden, "permission_error", "model_not_allowed", msg)
		return
	}

	ctxLen, maxOut := providers.GetModelTokenLimits(modelID)
	ctxSource := "heuristic"
	// A window discovered from the provider (or repaired at startup) beats the
	// family heuristic; without this the info endpoint kept reporting 128k for a
	// model whose real window is 1M.
	if h.Repo != nil {
		if rawDB := h.Repo.RawDB(); rawDB != nil {
			var dbCtx int
			var dbSrc sql.NullString
			if err := rawDB.QueryRow(`SELECT COALESCE(context_length, 0), context_source FROM provider_models WHERE model_id = ? ORDER BY COALESCE(context_length, 0) DESC LIMIT 1`, modelID).Scan(&dbCtx, &dbSrc); err == nil && dbCtx > 0 {
				ctxLen = dbCtx
				if dbSrc.Valid && dbSrc.String != "" {
					ctxSource = dbSrc.String
				}
			}
		}
	}

	info := map[string]any{
		"id":                    modelID,
		"object":                "model",
		"owned_by":              modelInfo.Provider,
		"endpoint":              "/v1/chat/completions",
		"context_length":        ctxLen,
		"context_source":        ctxSource,
		"max_completion_tokens": maxOut,
		"max_input_tokens":      ctxLen - maxOut,
		"max_output_tokens":     maxOut,
	}
	if len(modelInfo.ComboModels) > 0 {
		info["combo"] = true
		info["strategy"] = modelInfo.Strategy
		info["models"] = modelInfo.ComboModels
	}

	handlerutil.WriteJSON(w, http.StatusOK, info)
}

// HandleModelsByKind returns models filtered by service kind.
// GET /v1/models/{kind}
func (h *ChatHandler) HandleModelsByKind(w http.ResponseWriter, r *http.Request) {
	kind := r.PathValue("kind")
	if kind == "" {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "missing kind")
		return
	}

	var data []map[string]any
	now := time.Now().Unix()

	endpoint := "/v1/chat/completions"

	for id, cfg := range providers.KnownProviders {
		var match bool
		switch kind {
		case "image":
			match = cfg.ImageURL != ""
		case "tts":
			match = cfg.TTSURL != ""
		case "stt":
			match = cfg.STTURL != ""
		case "embedding":
			match = strings.Contains(cfg.BaseURL, "/embeddings")
		case "web":
			// Search/fetch services declare their own endpoint; without one there
			// is no path to advertise, which is why this used to be a flat false.
			match = cfg.SearchURL != ""
		case "image-to-text":
			match = true
		}
		if !match {
			continue
		}
		if kind == "web" {
			endpoint = "/v1/search"
		}
		if kind == "image" {
			endpoint = "/v1/images/generations"
		}
		if kind == "tts" {
			endpoint = "/v1/audio/speech"
		}
		if kind == "stt" {
			endpoint = "/v1/audio/transcriptions"
		}
		if kind == "embedding" {
			endpoint = "/v1/embeddings"
		}
		if kind == "image-to-text" {
			endpoint = "/v1/chat/completions"
		}

		data = append(data, map[string]any{
			"id":       id,
			"object":   "model",
			"kind":     kind,
			"owned_by": id,
			"endpoint": endpoint,
			"created":  now,
		})
	}

	// A kind listing answers "which providers can serve images/tts/stt", which is
	// the same provider surface the model list exposes. A restricted key sees only
	// the providers that host at least one model inside its scope.
	if key := h.requestScopeKey(r); key.Restricted() {
		allowed := h.allowedKindProviders(key)
		filtered := make([]map[string]any, 0, len(data))
		for _, row := range data {
			pid, _ := row["id"].(string)
			if allowed[strings.ToLower(pid)] {
				filtered = append(filtered, row)
			}
		}
		data = filtered
	}

	if data == nil {
		data = []map[string]any{}
	}

	handlerutil.WriteJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   data,
	})
}

// allowedKindProviders returns the provider ids that host at least one model the
// key may call. Synced provider_models rows, operator-added custom models and the
// preset seeds all count, because a seed-only model is still callable before the
// provider has synced its catalog.
func (h *ChatHandler) allowedKindProviders(key *models.APIKey) map[string]bool {
	hosts := make(map[string]map[string]bool)
	add := func(provider, model string) {
		pid := strings.ToLower(strings.TrimSpace(provider))
		mid := strings.TrimSpace(model)
		if pid == "" || mid == "" {
			return
		}
		if hosts[pid] == nil {
			hosts[pid] = make(map[string]bool)
		}
		hosts[pid][mid] = true
	}

	if h.Repo != nil {
		if raw := h.Repo.RawDB(); raw != nil {
			for _, q := range []string{
				`SELECT DISTINCT provider_id, model_id FROM provider_models WHERE is_active = 1 OR is_active IS NULL`,
				`SELECT provider_id, model_id FROM custom_models`,
			} {
				rows, err := raw.Query(q)
				if err != nil {
					continue
				}
				for rows.Next() {
					var pid, mid string
					if err := rows.Scan(&pid, &mid); err == nil {
						add(pid, mid)
					}
				}
				rows.Close()
			}
		}
	}
	for _, seed := range routerapi.KnownCatalogSeeds {
		for _, m := range seed.Models {
			if mid, ok := m["id"].(string); ok {
				add(seed.ID, mid)
			}
		}
	}

	allowed := make(map[string]bool, len(hosts))
	for pid, mids := range hosts {
		for mid := range mids {
			if key.ModelAllowed(mid) || key.ModelAllowed(pid+"/"+mid) {
				allowed[pid] = true
				break
			}
		}
	}
	return allowed
}

// HandleAudioVoices lists available TTS voices for a provider.
// GET /v1/audio/voices?provider={alias}
func (h *ChatHandler) HandleAudioVoices(w http.ResponseWriter, r *http.Request) {
	provider := r.URL.Query().Get("provider")
	if provider == "" {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "missing provider query parameter")
		return
	}

	p := resolveProviderAlias(provider)
	cfg, ok := providers.KnownProviders[p]
	if !ok {
		handlerutil.WriteJSONError(w, http.StatusNotFound, fmt.Sprintf("unknown provider: %s", provider))
		return
	}

	voicesURL := cfg.VoicesURL
	if voicesURL == "" && cfg.TTSURL != "" {
		voicesURL = strings.TrimSuffix(cfg.TTSURL, "/text-to-speech") + "/voices"
	}
	if voicesURL == "" {
		handlerutil.WriteJSONError(w, http.StatusNotFound, fmt.Sprintf("no voices endpoint for provider: %s", provider))
		return
	}

	req, err := http.NewRequestWithContext(r.Context(), "GET", voicesURL, nil)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusInternalServerError, fmt.Sprintf("create request: %v", err))
		return
	}
	if cfg.AuthHeader != "" && cfg.DefaultAPIKey != "" {
		handlerutil.SetAuthHeader(req, cfg.DefaultAPIKey, cfg.AuthHeader, cfg.AuthScheme)
	}

	resp, err := h.Client.Do(req)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadGateway, fmt.Sprintf("upstream error: %v", err))
		return
	}
	defer resp.Body.Close()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

// HandleCountTokens estimates Anthropic-format token count.
// POST /v1/messages/count_tokens
func (h *ChatHandler) HandleCountTokens(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	defer r.Body.Close()

	inputTokens := estimateAnthropicTokens(body)
	handlerutil.WriteJSON(w, http.StatusOK, map[string]any{
		"input_tokens": inputTokens,
	})
}

// EstimateAnthropicTokens estimates input token count from Claude-format body.
func EstimateAnthropicTokens(body []byte) int {
	return estimateAnthropicTokens(body)
}

// estimateAnthropicTokens estimates input token count from Claude-format body.
// Matches JS estimateAnthropicInputTokens in count_tokens/route.js.
func estimateAnthropicTokens(body []byte) int {
	var msg struct {
		System any   `json:"system"`
		Tools  []any `json:"tools"`
	}
	if err := json.Unmarshal(body, &msg); err != nil {
		return 0
	}

	var totalChars int
	if sysStr, ok := msg.System.(string); ok {
		totalChars += len(sysStr)
	} else if sysArr, ok := msg.System.([]any); ok {
		for _, item := range sysArr {
			totalChars += countValueChars(item)
		}
	}

	var req struct {
		Messages []struct {
			Content any `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err == nil {
		for _, m := range req.Messages {
			totalChars += messageContentChars(m.Content)
		}
	}

	var toolsReq struct {
		Tools []any `json:"tools"`
	}
	if err := json.Unmarshal(body, &toolsReq); err == nil {
		for _, t := range toolsReq.Tools {
			totalChars += countValueChars(t)
		}
	}

	if totalChars == 0 {
		totalChars = len(body)
	}
	return (totalChars + 3) / 4
}

// CountValueChars counts text characters in a generic JSON value.
func CountValueChars(v any) int {
	return countValueChars(v)
}

func countValueChars(v any) int {
	if v == nil {
		return 0
	}
	switch val := v.(type) {
	case string:
		return len(val)
	case []byte:
		return len(val)
	case float64:
		return len(fmt.Sprintf("%v", val))
	case bool:
		if val {
			return 4
		}
		return 5
	case []any:
		n := 0
		for _, item := range val {
			n += countValueChars(item)
		}
		return n
	case map[string]any:
		n := 0
		for k, item := range val {
			n += len(k) + countValueChars(item)
		}
		return n
	}
	return 0
}

func messageContentChars(content any) int {
	if content == nil {
		return 0
	}
	switch c := content.(type) {
	case string:
		return len(c)
	case []any:
		n := 0
		for _, block := range c {
			n += contentBlockChars(block)
		}
		return n
	}
	return countValueChars(content)
}

// MessageContentChars counts characters in a message content field.
func MessageContentChars(msg any) int {
	return messageContentChars(msg)
}

// ContentBlockChars counts characters in a single content block.
func ContentBlockChars(block any) int {
	return contentBlockChars(block)
}

func contentBlockChars(block any) int {
	if block == nil {
		return 0
	}
	m, ok := block.(map[string]any)
	if !ok {
		return countValueChars(block)
	}
	switch m["type"] {
	case "text":
		return countValueChars(m["text"])
	case "tool_use":
		return countValueChars(m["name"]) + countValueChars(m["input"])
	case "tool_result":
		return countValueChars(m["content"])
	case "thinking":
		return countValueChars(m["thinking"])
	default:
		return countValueChars(block)
	}
}

// HandleResponsesCompact forwards to chat handler with compact flag.
// POST /v1/responses/compact
func (h *ChatHandler) HandleResponsesCompact(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	defer r.Body.Close()

	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	m["_compact"] = true
	body, err = json.Marshal(m)
	if err != nil {
		log.Error("chat", "marshal compact body failed", "error", err)
		handlerutil.WriteJSONError(w, http.StatusInternalServerError, "failed to process request")
		return
	}

	newReq, _ := http.NewRequestWithContext(r.Context(), "POST", "/v1/chat/completions", bytes.NewReader(body))
	newReq.Header = r.Header
	h.HandleChatCompletions(w, newReq)
}

// HandleOllamaChat handles Ollama-compatible /v1/api/chat endpoint.
// POST /v1/api/chat
func (h *ChatHandler) HandleOllamaChat(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	defer r.Body.Close()

	// Ollama request format is close to OpenAI — forward to chat completions.
	newReq, _ := http.NewRequestWithContext(r.Context(), "POST", "/v1/chat/completions", bytes.NewReader(body))
	newReq.Header = r.Header
	h.HandleChatCompletions(w, newReq)
}
