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

// HandleProviderWebLogin opens a browser, harvests a session credential, verifies
// it upstream, and stores it as an active connection.
func (h *RouterAPIHandler) HandleProviderWebLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Provider       string `json:"provider"`
		TimeoutSeconds int    `json:"timeoutSeconds"`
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

	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	log.Info("weblogin", "harvest started", "provider", provider, "timeout", timeout)
	token, err := spec.Harvest(ctx, timeout)
	if err != nil {
		log.Warn("weblogin", "harvest failed", "provider", provider, "error", err)
		handlerutil.WriteJSONError(w, http.StatusRequestTimeout, err.Error())
		return
	}

	// Verify before storing: a token that cannot buy an access token is useless.
	probeCtx, cancelProbe := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
	defer cancelProbe()
	if spec.Verify != nil {
		if err := spec.Verify(probeCtx, token); err != nil {
			log.Warn("weblogin", "harvested credential rejected upstream", "provider", provider, "error", err)
			handlerutil.WriteJSONError(w, http.StatusBadGateway,
				fmt.Sprintf("Harvested a credential but the upstream rejected it: %v", err))
			return
		}
	}

	connID := "conn-" + provider + "-weblogin"
	payload, _ := json.Marshal(map[string]any{"apiKey": token})
	_, err = h.db.Exec(`
INSERT INTO providerConnections (id, provider, authType, name, isActive, data, createdAt, updatedAt)
VALUES (?, ?, 'cookie', ?, 1, ?, datetime('now'), datetime('now'))
ON CONFLICT(id) DO UPDATE SET
    data = excluded.data,
    authType = excluded.authType,
    isActive = 1,
    updatedAt = datetime('now')`,
		connID, provider, spec.Name, string(payload))
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to store the connection: %v", err))
		return
	}

	preview := token
	if len(preview) > 8 {
		preview = preview[:8]
	}
	log.Info("weblogin", "connection stored", "provider", provider, "connection", connID)

	handlerutil.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":                true,
		"provider":          provider,
		"connection":        connID,
		"stored":            true,
		"verified":          true,
		"credentialPreview": preview + "...",
		"credentialLength":  len(token),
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
