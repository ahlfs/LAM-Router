package media

// Media dispatch for browser-cookie providers.
//
// These providers do not speak the OpenAI media shapes: uncensored.com takes a
// prompt plus its own options, answers with a result URL, and only serves the
// bytes once the job finishes. Relaying the client's body to BaseURL+path (what
// forwardMediaRequest does for ordinary providers) cannot work, so the handler
// hands the request to the provider's own generator and re-shapes the result
// into the OpenAI envelope the caller expects.

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"lamrouter/internal/handlers/chat"
	"lamrouter/internal/handlers/shared"
	"lamrouter/internal/handlerutil"
	"lamrouter/internal/proxy/executor"
)

// webCookieMediaProvider returns the cookie-provider id for a resolved model, or
// "" when the model belongs to an ordinary HTTP provider.
func webCookieMediaProvider(info *shared.ModelInfo) string {
	if info == nil {
		return ""
	}
	switch info.Provider {
	case "uc-web":
		return "uc-web"
	case "grok-web":
		return "grok-web"
	case "gemini-web":
		return "gemini-web"
	case "muse-web":
		return "muse-web"
	}
	return ""
}

// webCookieMediaResult is the shared shape both generators return, so the
// handler does not need to know which provider answered.
type webCookieMediaResult struct {
	Bytes []byte
	Mime  string
}

// generateWebCookieMedia dispatches to the provider's own generator. The
// providers share the OpenAI media endpoints but not the upstream wire shape:
// each one takes its own options and returns its own asset form.
func (h *MediaHandler) generateWebCookieMedia(provider string, r *http.Request, connData *chat.ConnectionData, credential,
	prompt, kind, size, model string, duration int, resolution string, images []string) (*webCookieMediaResult, error) {
	client := h.ChatH.GetClientForConnection(connData)
	switch provider {
	case "uc-web":
		res, err := executor.GenerateUCWebMedia(r.Context(), client, credential, executor.UCMediaRequest{
			Prompt:     prompt,
			Kind:       kind,
			Size:       size,
			Model:      model,
			Duration:   duration,
			Resolution: resolution,
			Images:     images,
		})
		if err != nil {
			return nil, err
		}
		return &webCookieMediaResult{Bytes: res.Bytes, Mime: res.Mime}, nil
	case "grok-web":
		res, err := executor.GenerateGrokWebMedia(r.Context(), client, credential, executor.GrokMediaRequest{
			Prompt:   prompt,
			Kind:     kind,
			Size:     size,
			Duration: duration,
		})
		if err != nil {
			return nil, err
		}
		return &webCookieMediaResult{Bytes: res.Bytes, Mime: res.Mime}, nil
	case "gemini-web":
		if kind != "image" {
			return nil, fmt.Errorf("gemini-web serves image generation only — use /v1/images/generations")
		}
		res, err := executor.GenerateGeminiWebImage(r.Context(), credential, prompt, size)
		if err != nil {
			return nil, err
		}
		return &webCookieMediaResult{Bytes: res.Bytes, Mime: res.Mime}, nil
	case "muse-web":
		res, err := executor.GenerateMuseWebMedia(r.Context(), client, credential, executor.MuseMediaRequest{
			Prompt:   prompt,
			Kind:     kind,
			Size:     size,
			Duration: duration,
			Images:   images,
		})
		if err != nil {
			return nil, err
		}
		return &webCookieMediaResult{Bytes: res.Bytes, Mime: res.Mime}, nil
	}
	return nil, fmt.Errorf("%s: no media generator for this provider", provider)
}

// tryWebCookieMedia runs the provider-specific generation for a web-cookie
// model. The bool reports whether this handler took the request.
func (h *MediaHandler) tryWebCookieMedia(w http.ResponseWriter, r *http.Request, body []byte, info *shared.ModelInfo, endpoint string) bool {
	provider := webCookieMediaProvider(info)
	if provider == "" {
		return false
	}

	kind := ""
	switch endpoint {
	case "/v1/images/generations":
		kind = "image"
	case "/v1/videos/generations":
		kind = "video"
	default:
		handlerutil.WriteJSONError(w, http.StatusBadRequest,
			fmt.Sprintf("%s serves generation only — use /v1/images/generations or /v1/videos/generations", provider))
		return true
	}

	var req struct {
		Model          string   `json:"model"`
		Prompt         string   `json:"prompt"`
		Size           string   `json:"size"`
		Duration       int      `json:"duration"`
		Seconds        int      `json:"seconds"`
		Resolution     string   `json:"resolution"`
		Image          string   `json:"image"`
		Images         []string `json:"images"`
		ResponseFormat string   `json:"response_format"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return true
	}
	if req.Prompt == "" {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "Missing required field: prompt")
		return true
	}

	conn, connData, err := h.ChatH.GetBestConnection(info.Provider, info.ConnectionID, nil, info.Model)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusNotFound, fmt.Sprintf("no active connections for provider: %s", info.Provider))
		return true
	}
	credential := chat.ExtractAPIKey(connData)
	if credential == "" && !executor.ProfileIsCredential(info.Provider) {
		handlerutil.WriteJSONError(w, http.StatusUnauthorized,
			fmt.Sprintf("%s has no session credential on this connection — sign in through browser login", info.Provider))
		return true
	}

	duration := req.Duration
	if duration == 0 {
		duration = req.Seconds
	}
	images := req.Images
	if req.Image != "" {
		images = append(images, req.Image)
	}

	result, err := h.generateWebCookieMedia(info.Provider, r, connData, credential, req.Prompt, kind, req.Size, info.Model, duration, req.Resolution, images)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadGateway, err.Error())
		return true
	}

	h.Repo.UpdateConnectionLastUsed(conn.ID)

	if req.ResponseFormat == "url" {
		// There is no public URL to hand back: the upstream result link is
		// short-lived and needs the account's cookies. Returning bytes is the
		// only honest option, so say so instead of inventing a URL.
		handlerutil.WriteJSONError(w, http.StatusBadRequest,
			fmt.Sprintf("%s cannot return a public URL — use response_format \"b64_json\"", info.Provider))
		return true
	}

	handlerutil.WriteJSON(w, http.StatusOK, map[string]any{
		"created": time.Now().Unix(),
		"data": []map[string]any{{
			"b64_json":  base64.StdEncoding.EncodeToString(result.Bytes),
			"mime_type": result.Mime,
		}},
	})
	return true
}
