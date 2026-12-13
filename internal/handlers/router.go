package handlers

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"

	"lamrouter/internal/constants"
	"lamrouter/internal/db"
	"lamrouter/internal/gatewayprefs"
	"lamrouter/internal/handlers/chat"
	"lamrouter/internal/handlers/media"
	"lamrouter/internal/handlers/oauth"
	"lamrouter/internal/handlers/shared"
	"lamrouter/internal/handlerutil"
	"lamrouter/internal/log"
	"lamrouter/internal/middleware"
	"lamrouter/internal/webdist"
)

// Re-export TokenSaverConfig for root compatibility
type TokenSaverConfig = shared.TokenSaverConfig

// NewTokenSaverConfig re-exports shared.NewTokenSaverConfig.
func NewTokenSaverConfig(rtk, caveman, ponytail bool) *TokenSaverConfig {
	return shared.NewTokenSaverConfig(rtk, caveman, ponytail)
}

// SetupV1ProxyRoutes mounts OpenAI/Anthropic AI proxy routes under a subrouter (e.g. /v1)
func SetupV1ProxyRoutes(v1 chi.Router, repo *db.Repo, ts *TokenSaverConfig) {
	chatH := chat.NewChatHandler(repo, ts)
	mediaH := media.NewMediaHandler(repo, ts, chatH)

	// Model discovery: gated like every other v1 route. A restricted key only
	// sees the models it may call, so the list cannot be used to enumerate
	// providers a key is not allowed to reach. The dashboard keeps working through
	// its admin session cookie, and open-access mode still admits keyless callers.
	v1.Group(func(r chi.Router) {
		r.Use(middleware.RequireApiKey(repo))

		r.Get("/models", chatH.HandleModels)
		r.Get("/models/info", chatH.HandleModelsInfo)
		r.Get("/models/{kind}", chatH.HandleModelsByKind)
	})

	// Protected inference routes (require API key)
	v1.Group(func(r chi.Router) {
		r.Use(middleware.RequireApiKey(repo))

		r.Post("/chat/completions", chatH.HandleChatCompletions)
		r.Post("/messages", chatH.HandleMessages)
		r.Post("/messages/count_tokens", chatH.HandleCountTokens)
		r.Post("/embeddings", mediaH.HandleEmbeddings)
		r.Post("/images/generations", mediaH.HandleImages)
		r.Post("/audio/speech", mediaH.HandleAudioSpeech)
		r.Post("/audio/transcriptions", mediaH.HandleAudioTranscriptions)
	})
}

// SetupRoutes mounts all domain handlers on the provided router.
func SetupRoutes(r interface {
	Get(pattern string, handlerFn http.HandlerFunc)
	Post(pattern string, handlerFn http.HandlerFunc)
	Delete(pattern string, handlerFn http.HandlerFunc)
	HandleFunc(pattern string, handlerFn http.HandlerFunc)
}, repo *db.Repo, ts *TokenSaverConfig) {
	chatH := chat.NewChatHandler(repo, ts)
	mediaH := media.NewMediaHandler(repo, ts, chatH)
	oauthH := oauth.NewOAuthHandler(repo)

	// Chat, Version & Models Domain. Model listing is gated: the bare paths serve
	// the same surface as /v1/models, so leaving them open would hand a keyless
	// caller the full catalog through the root mount instead.
	r.Get("/version", chatH.HandleVersion)
	r.Get("/api/version", chatH.HandleVersion)
	r.Get("/api/version/check", chatH.HandleCheckUpdate)
	requireModelKey := middleware.RequireApiKey(repo)
	r.Get("/models", requireModelKey(http.HandlerFunc(chatH.HandleModels)).ServeHTTP)
	r.Get("/models/info", requireModelKey(http.HandlerFunc(chatH.HandleModelsInfo)).ServeHTTP)
	r.Get("/models/{kind}", requireModelKey(http.HandlerFunc(chatH.HandleModelsByKind)).ServeHTTP)
	r.Post("/chat/completions", chatH.HandleChatCompletions)
	r.Post("/messages", chatH.HandleMessages)
	r.Post("/messages/count_tokens", chatH.HandleCountTokens)
	r.Post("/api/chat", chatH.HandleOllamaChat)

	// Media, Audio, Video & Web Tools Domain
	r.Post("/embeddings", mediaH.HandleEmbeddings)
	r.Post("/responses", mediaH.HandleResponses)
	r.Post("/responses/compact", mediaH.HandleResponsesCompact)
	r.Post("/images/generations", mediaH.HandleImages)
	r.Post("/audio/speech", mediaH.HandleAudioSpeech)
	r.Get("/audio/voices", mediaH.HandleAudioVoices)
	r.Post("/audio/transcriptions", mediaH.HandleAudioTranscriptions)
	r.Post("/videos/generations", mediaH.HandleVideoGenerations)
	r.Post("/videos/edits", mediaH.HandleVideoEdits)
	r.Post("/videos/extensions", mediaH.HandleVideoExtensions)
	r.Get("/videos/{id}", mediaH.HandleVideoGet)
	r.Post("/search", mediaH.HandleSearch)
	r.Post("/scrape", mediaH.HandleScrape)
	r.Post("/web/fetch", mediaH.HandleWebFetch)

	// Proxy Pool Deploy Domain
	r.Post("/proxy-pools/vercel-deploy", mediaH.HandleVercelDeploy)
	r.Post("/proxy-pools/deno-deploy", mediaH.HandleDenoDeploy)
	r.Post("/proxy-pools/cloudflare-deploy", mediaH.HandleCloudflareDeploy)

	// CLI Tools Status Domain (dashboard batch status for installed CLI tools)
	r.Get("/cli-tools/all-statuses", media.NewCLIToolsHandler().HandleAllStatuses)

	// Headroom Management Domain (token-compression proxy lifecycle + dashboard proxy)
	headroomH := media.NewHeadroomHandler(repo)
	r.Post("/headroom/start", headroomH.HandleHeadroomStart)
	r.Post("/headroom/stop", headroomH.HandleHeadroomStop)
	r.Post("/headroom/restart", headroomH.HandleHeadroomRestart)
	r.Get("/headroom/status", headroomH.HandleHeadroomStatus)
	r.Get("/headroom/extras", headroomH.HandleHeadroomExtras)
	r.Post("/headroom/extras", headroomH.HandleHeadroomExtras)
	r.Delete("/headroom/extras", headroomH.HandleHeadroomExtras)
	r.HandleFunc("/headroom/proxy", headroomH.HandleHeadroomProxy)
	r.HandleFunc("/headroom/proxy/*", headroomH.HandleHeadroomProxy)

	// OAuth & Import Tokens Domain
	r.Post("/api/oauth/{provider}/import", oauthH.HandleOAuthImport)
	r.Get("/api/oauth/kiro/social-authorize", oauthH.HandleOAuthKiroSocialAuthorize)
	r.Post("/api/oauth/kiro/social-exchange", oauthH.HandleOAuthKiroSocialExchange)
	r.Post("/api/oauth/codex/bulk-import", oauthH.HandleOAuthCodexBulkImport)

	// Live Console Logs Domain (dashboard "Monitor Console Log")
	r.Get("/translator/console-logs", HandleConsoleLogsGet)
	r.Delete("/translator/console-logs", HandleConsoleLogsDelete)
	r.Get("/translator/console-logs/stream", HandleConsoleLogsStream)

	// Usage Real-time SSE Stream & Stats Domain (dashboard topology animation + recent requests)
	r.Get("/usage/stream", HandleUsageStream(repo))
	r.Get("/api/usage/stream", HandleUsageStream(repo))
	r.Get("/usage/stats", HandleUsageStats(repo))
	r.Get("/api/usage/stats", HandleUsageStats(repo))

	// Debug Tracing Domain (p50/p95 latency per provider+model)
	r.Get("/debug/traces", HandleDebugTraces)
}

// SetupServerRouter mounts public endpoints (/health, /api/hello) and
// API-key protected routes (all engine + admin routes) on the chi router.
var retentionOnce sync.Once

// startRetention runs the audit-log pruner once per process. Called from route
// setup so every entry point (CLI, tests via main) gets the same behaviour.
func startRetention(repo *db.Repo) {
	if repo == nil {
		return
	}
	retentionOnce.Do(func() {
		if raw := repo.RawDB(); raw != nil {
			gatewayprefs.StartRetention(raw, gatewayprefs.RetentionInterval, func(res gatewayprefs.PruneResult) {
				log.Info("retention", "pruned audit rows", "logs", res.DeletedLogs, "details", res.DeletedDetails, "window_days", res.WindowDays)
			})
		}
	})
}

func SetupServerRouter(r chi.Router, repo *db.Repo, ts *TokenSaverConfig) {
	startRetention(repo)
	// Public (unauthenticated) endpoints
	healthHandler := func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Accept"), "text/html") {
			webdist.ServeIndex(w, r)
			return
		}
		w.Header().Set(constants.HeaderContentType, constants.ContentTypeJSON)
		w.Write([]byte(`{"status":"ok"}`))
	}
	r.HandleFunc("/health", healthHandler)
	r.HandleFunc("/healthz", healthHandler)

	// Prompt-inject admin UI. `/prompt-inject` is intentionally NOT registered: the SPA
	// fallback serves index.html so the dashboard boots with its sidebar, and the patched
	// notFound component frames the page below. Direct hits and sidebar clicks then look
	// identical. `/raw` is the framed document itself.
	r.HandleFunc("/prompt-inject/raw", webdist.ServePromptInject)

	// Browser-cookie login page. Self-contained, outside the React bundle, so a
	// provider can be connected without touching a shell.
	r.HandleFunc("/web-login", webdist.ServeWebLogin)
	r.HandleFunc("/web-login/raw", webdist.ServeWebLogin)

	r.HandleFunc("/api/hello", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(constants.HeaderContentType, constants.ContentTypeJSON)
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			w.Write([]byte(`{"status":"ok","message":"hello"}`))
		}
	})

	// API-key protected domain routes (includes /admin/health/reset so health
	// state cannot be reset by an unauthenticated caller — open-source hardening)
	r.Group(func(r chi.Router) {
		r.Use(middleware.RequireApiKey(repo))

		// Health reset endpoint — dashboard calls this via headroom proxy
		r.Post("/admin/health/reset", func(w http.ResponseWriter, r *http.Request) {
			provider := r.URL.Query().Get("provider")
			model := r.URL.Query().Get("model")
			if err := repo.ResetProviderHealth(provider, model); err != nil {
				handlerutil.WriteJSONError(w, http.StatusInternalServerError, err.Error())
				return
			}
			w.Header().Set(constants.HeaderContentType, constants.ContentTypeJSON)
			json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
		})

		SetupRoutes(r, repo, ts)
	})
}
