package routerapi

// Interactive web-login endpoint for browser-cookie providers.
//
// The flow is deliberately split into three observable steps so a failure says
// which step broke: harvest the credential from a real signed-in browser, prove
// it works against the live upstream, then store it as a connection. A token
// that does not survive step two is never written to the database.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"lamrouter/internal/handlerutil"
	"lamrouter/internal/log"
	"lamrouter/internal/proxy/executor"
	"lamrouter/internal/webcookie"
)

// webLoginProviders lists the providers whose login this endpoint can harvest.
// Each entry carries its own instructions so the response can tell the operator
// what to do in the freshly opened window.
var webLoginProviders = map[string]struct {
	Name         string
	LoginURL     string
	Instructions string
	Harvest      func(ctx context.Context, timeout time.Duration) (string, error)
	Verify       func(ctx context.Context, credential string) error
}{
	"deepseek-web": {
		Name:         "DeepSeek Web",
		LoginURL:     webcookie.DeepSeekLoginURL,
		Instructions: "Sign in to chat.deepseek.com in the browser window that just opened. The window closes by itself once the router reads your session token.",
		Harvest:      webcookie.HarvestDeepSeekToken,
		Verify: func(ctx context.Context, credential string) error {
			return executor.ProbeDeepSeekWeb(ctx, nil, credential)
		},
	},
	"perplexity-web": {
		Name:         webcookie.PerplexityLogin.Name,
		LoginURL:     webcookie.PerplexityLogin.LoginURL,
		Instructions: webcookie.PerplexityLogin.Instructions,
		Harvest: func(ctx context.Context, timeout time.Duration) (string, error) {
			return webcookie.HarvestCookie(ctx, webcookie.PerplexityLogin, timeout)
		},
		Verify: func(ctx context.Context, credential string) error {
			return executor.ProbePerplexityWeb(ctx, nil, credential)
		},
	},
	"uc-web": {
		Name:         webcookie.UCWebLogin.Name,
		LoginURL:     webcookie.UCWebLogin.LoginURL,
		Instructions: webcookie.UCWebLogin.Instructions,
		Harvest: func(ctx context.Context, timeout time.Duration) (string, error) {
			return webcookie.HarvestCookie(ctx, webcookie.UCWebLogin, timeout)
		},
		// Minting a Clerk session costs nothing and spends no generation
		// quota, so the credential is proven before it is stored.
		Verify: func(ctx context.Context, credential string) error {
			return executor.ProbeUCWeb(ctx, nil, credential)
		},
	},
	"grok-web": {
		Name:         webcookie.GrokWebLogin.Name,
		LoginURL:     webcookie.GrokWebLogin.LoginURL,
		Instructions: webcookie.GrokWebLogin.Instructions,
		Harvest: func(ctx context.Context, timeout time.Duration) (string, error) {
			return webcookie.HarvestCookie(ctx, webcookie.GrokWebLogin, timeout)
		},
		// The session endpoint answers without spending a chat turn or an
		// Imagine credit, so a dead cookie is rejected before it is stored.
		Verify: func(ctx context.Context, credential string) error {
			return executor.ProbeGrokWeb(ctx, nil, credential)
		},
	},
	"gemini-web": {
		Name:         webcookie.GeminiWebLogin.Name,
		LoginURL:     webcookie.GeminiWebLogin.LoginURL,
		Instructions: webcookie.GeminiWebLogin.Instructions,
		Harvest: func(ctx context.Context, timeout time.Duration) (string, error) {
			return webcookie.HarvestCookie(ctx, webcookie.GeminiWebLogin, timeout)
		},
		// Verification opens /app in a headless browser and looks for the
		// composer. That costs no generation, and it catches the case where the
		// cookies are present but Google will not let the account chat.
		Verify: func(ctx context.Context, credential string) error {
			return executor.ProbeGeminiWeb(ctx, credential)
		},
	},
	"muse-web": {
		Name:         webcookie.MuseWebLogin.Name,
		LoginURL:     webcookie.MuseWebLogin.LoginURL,
		Instructions: webcookie.MuseWebLogin.Instructions,
		Harvest: func(ctx context.Context, timeout time.Duration) (string, error) {
			return webcookie.HarvestCookie(ctx, webcookie.MuseWebLogin, timeout)
		},
		// Renewing the session rotates the cookies and wakes the workspace. Both
		// are free, and a rejected renewal means the cookie is dead.
		Verify: func(ctx context.Context, credential string) error {
			return executor.ProbeMuseWeb(ctx, nil, credential)
		},
	},
}

// webLoginResult is what a finished login produced, minus the credential itself.
type webLoginResult struct {
	Connection string
	Preview    string
	Length     int
	Message    string
}

// executeWebLogin runs the three observable steps for one provider: harvest,
// verify against the live upstream, then store. The credential value never
// leaves this function.
func (h *RouterAPIHandler) executeWebLogin(ctx context.Context, provider string, timeout time.Duration) (webLoginResult, error) {
	var result webLoginResult

	spec, ok := webLoginProviders[provider]
	if !ok {
		return result, fmt.Errorf("provider %q has no web-login flow", provider)
	}

	log.Info("weblogin", "harvest started", "provider", provider, "timeout", timeout)
	token, err := spec.Harvest(ctx, timeout)
	if err != nil {
		log.Warn("weblogin", "harvest failed", "provider", provider, "error", err)
		return result, err
	}

	// Verify before storing: a token that cannot buy an access token is useless.
	probeCtx, cancelProbe := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
	defer cancelProbe()
	if spec.Verify != nil {
		if err := spec.Verify(probeCtx, token); err != nil {
			log.Warn("weblogin", "harvested credential rejected upstream",
				"provider", provider, "cookies", webcookie.CookieNames(token), "error", err)
			return result, fmt.Errorf("harvested a credential but the upstream rejected it: %w", err)
		}
	}

	connID := "conn-" + provider + "-weblogin"
	if err := h.storeWebLoginConnection(provider, spec.Name, token); err != nil {
		return result, err
	}

	preview := token
	if len(preview) > 8 {
		preview = preview[:8]
	}
	log.Info("weblogin", "connection stored", "provider", provider, "connection", connID)

	result.Connection = connID
	result.Preview = preview + "..."
	result.Length = len(token)
	result.Message = "Signed in and verified. The session is stored as an active connection."
	return result, nil
}

// storeWebLoginConnection writes one harvested session to both tables the
// feature spans: `providers` is what the dashboard lists on the provider detail
// page, `providerConnections` is what the router resolves upstreams from. Add
// Connection writes both, so a harvested session must too — storing only the
// routing table left the card reading "connected" beside an empty list.
func (h *RouterAPIHandler) storeWebLoginConnection(provider, name, token string) error {
	connID := "conn-" + provider + "-weblogin"
	payload, err := json.Marshal(map[string]any{"apiKey": token})
	if err != nil {
		return fmt.Errorf("failed to store the connection: %w", err)
	}

	baseURL, category, protocol := "", "web_cookie", "openai"
	for _, def := range h.buildCatalog() {
		if strings.EqualFold(def.ID, provider) {
			category = def.Category
			protocol = def.Protocol
			if def.DefaultBaseURL != nil {
				baseURL = *def.DefaultBaseURL
			}
			break
		}
	}

	tx, err := h.db.Begin()
	if err != nil {
		return fmt.Errorf("failed to store the connection: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err = tx.Exec(`
INSERT INTO providerConnections (id, provider, authType, name, isActive, data, createdAt, updatedAt)
VALUES (?, ?, 'cookie', ?, 1, ?, datetime('now'), datetime('now'))
ON CONFLICT(id) DO UPDATE SET
    data = excluded.data,
    authType = excluded.authType,
    name = excluded.name,
    isActive = 1,
    updatedAt = datetime('now')`,
		connID, provider, name, string(payload)); err != nil {
		return fmt.Errorf("failed to store the connection: %w", err)
	}

	if _, err = tx.Exec(`
INSERT INTO providers (id, provider_id, name, category, protocol, base_url, api_key, enabled, created_at)
VALUES (?, ?, ?, ?, ?, NULLIF(?, ''), ?, 1, ?)
ON CONFLICT(id) DO UPDATE SET
    provider_id = excluded.provider_id,
    name = excluded.name,
    category = excluded.category,
    protocol = excluded.protocol,
    base_url = excluded.base_url,
    api_key = excluded.api_key,
    enabled = 1`,
		connID, provider, name, category, protocol, baseURL, token,
		time.Now().UnixMilli()); err != nil {
		return fmt.Errorf("failed to store the connection: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to store the connection: %w", err)
	}
	return nil
}

// HandleProviderWebLogin opens a browser, harvests a session credential, verifies
// it upstream, and stores it as an active connection.
//
// With "async": true it returns 202 and a job id immediately; the dashboard
// polls /v1/providers/web-login/job for the outcome. Without it the call blocks
// until the sign-in finishes, which is what the CLI wants.
func (h *RouterAPIHandler) HandleProviderWebLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Provider       string `json:"provider"`
		TimeoutSeconds int    `json:"timeoutSeconds"`
		Async          bool   `json:"async"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}

	provider := strings.ToLower(strings.TrimSpace(body.Provider))
	spec, ok := webLoginProviders[provider]
	if !ok {
		supported := make([]string, 0, len(webLoginProviders))
		for id := range webLoginProviders {
			supported = append(supported, id)
		}
		handlerutil.WriteJSONError(w, http.StatusBadRequest,
			fmt.Sprintf("Provider %q has no web-login flow. Supported: %s", body.Provider, strings.Join(supported, ", ")))
		return
	}

	timeout := time.Duration(body.TimeoutSeconds) * time.Second
	if body.TimeoutSeconds <= 0 {
		timeout = 5 * time.Minute
	}
	if timeout > 15*time.Minute {
		timeout = 15 * time.Minute
	}

	if body.Async {
		if jobID, running := findRunningWebLoginJob(provider); running {
			reused := map[string]any{
				"ok":           true,
				"jobId":        jobID,
				"provider":     provider,
				"state":        "running",
				"name":         spec.Name,
				"instructions": spec.Instructions,
				"pollUrl":      "/v1/providers/web-login/job?id=" + jobID,
				"reused":       true,
				"message":      "A login window for this provider is already open, so the running job was reused. Starting a second harvest would clear the profile the first one is signing into.",
			}
			// The caller needs the original deadline: a reused job inherits the
			// first attempt's clock, so the window can close sooner than the
			// timeout just requested.
			if job, ok := getWebLoginJob(jobID); ok {
				reused["startedAt"] = job.StartedAt
				reused["deadline"] = job.Deadline
			}
			handlerutil.WriteJSON(w, http.StatusAccepted, reused)
			return
		}
		jobID := h.startWebLogin(r.Context(), provider, timeout)
		handlerutil.WriteJSON(w, http.StatusAccepted, map[string]any{
			"ok":           true,
			"jobId":        jobID,
			"provider":     provider,
			"state":        "running",
			"name":         spec.Name,
			"instructions": spec.Instructions,
			"pollUrl":      "/v1/providers/web-login/job?id=" + jobID,
			"warning":      "Browser-session credentials grant full account access. Keep the dashboard bound to loopback.",
		})
		return
	}

	if _, running := findRunningWebLoginJob(provider); running {
		handlerutil.WriteJSONError(w, http.StatusConflict,
			"A login window for this provider is already open. Start the request with async=true to poll that job, or finish the open window.")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	result, err := h.executeWebLogin(ctx, provider, timeout)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadGateway, err.Error())
		return
	}

	handlerutil.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":                true,
		"provider":          provider,
		"connection":        result.Connection,
		"stored":            true,
		"verified":          true,
		"credentialPreview": result.Preview,
		"credentialLength":  result.Length,
		"warning":           "Browser-session credentials grant full account access. Keep the dashboard bound to loopback.",
	})
}

// HandleProviderWebLoginInfo reports which providers support browser login
// without opening a window, so the dashboard can render the action safely.
func (h *RouterAPIHandler) HandleProviderWebLoginInfo(w http.ResponseWriter, r *http.Request) {
	items := make([]map[string]any, 0, len(webLoginProviders))
	for id, spec := range webLoginProviders {
		items = append(items, map[string]any{
			"provider":     id,
			"name":         spec.Name,
			"loginUrl":     spec.LoginURL,
			"instructions": spec.Instructions,
		})
	}
	handlerutil.WriteJSON(w, http.StatusOK, map[string]any{"object": "list", "data": items})
}
