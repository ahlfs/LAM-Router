package executor

// UC (uncensored.com) browser-cookie transport.
//
// The credential is the site's own Cookie header, and it is not sent upstream
// directly: uncensored.com mints a short-lived Clerk JWT from the durable
// __client cookie for every call. Image and video generation both answer with a
// result URL that becomes fetchable only once the job finishes, so the caller
// polls it before downloading bytes.
//
// Ported from 9router open-sse/executors/uc-web.js (v0.5.123).

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"lamrouter/internal/proxy"
)

const (
	ucOrigin     = "https://uncensored.com"
	ucClerkJS    = "5.127.1"
	ucImageMode  = "dev"
	ucModeration = "SUPER_LIGHT"
	ucCountry    = "US"
	ucPollEvery  = 5 * time.Second
	ucPollTotal  = 5 * time.Minute
)

// Endpoint resolvers carry an env override so the transport can be exercised
// against a local server. Defaults are the live hosts.
func ucEnvURL(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return strings.TrimRight(v, "/")
	}
	return fallback
}

func ucClerkBase() string {
	return ucEnvURL("LAMROUTER_UC_CLERK_BASE_URL", "https://clerk.uncensored.com")
}
func ucAPIBase() string {
	return ucEnvURL("LAMROUTER_UC_API_BASE_URL", "https://internal.chatuncensored.ai")
}
func ucImageEnd() string { return ucAPIBase() + "/v2/image-gen" }
func ucVideoEnd() string { return ucAPIBase() + "/image_to_video" }
func ucSignedEnd() string {
	return ucEnvURL("LAMROUTER_UC_SIGNED_URL", "https://internal-6.pubyar.com/generate-signed-url")
}

// ucAspectSizes maps the aspect ratios the image endpoint accepts to pixels.
var ucAspectSizes = map[string][2]string{
	"1:1":  {"1024", "1024"},
	"16:9": {"1024", "576"},
	"9:16": {"576", "1024"},
	"4:3":  {"1024", "768"},
	"3:4":  {"768", "1024"},
	"3:2":  {"1152", "768"},
	"2:3":  {"768", "1152"},
	"4:5":  {"896", "1120"},
	"5:4":  {"1120", "896"},
	"21:9": {"1344", "576"},
}

type ucImageModel struct {
	Name        string
	Upstream    string
	Aspects     []string
	Resolutions []string
}

// ucImageModels is the catalog accepted as model_version on /v2/image-gen.
var ucImageModels = map[string]ucImageModel{
	"seedream-v4.5":             {Name: "Seedream v4.5", Aspects: []string{"1:1", "16:9", "9:16", "4:3", "3:4"}},
	"seedream-v5":               {Name: "Seedream v5", Aspects: []string{"1:1", "16:9", "9:16", "4:3", "3:4", "3:2", "2:3"}},
	"seedream-v5-flash":         {Name: "Seedream v5 Flash", Aspects: []string{"1:1", "16:9", "9:16", "4:3", "3:4", "3:2", "2:3", "4:5", "5:4", "21:9"}, Resolutions: []string{"1k", "1.5k", "2k"}},
	"nano-banana-pro-ultra":     {Name: "Nano Banana Pro Ultra", Aspects: []string{"1:1", "3:2", "2:3", "3:4", "4:3", "4:5", "5:4", "9:16", "16:9", "21:9"}, Resolutions: []string{"4k", "8k"}},
	"nano-banana-pro":           {Name: "Nano Banana Pro", Aspects: []string{"1:1", "2:3", "3:2", "3:4", "4:3", "4:5", "5:4", "9:16", "16:9", "21:9"}, Resolutions: []string{"1k", "2k", "4k"}},
	"nano-banana":               {Name: "Nano Banana", Aspects: []string{"1:1", "9:16", "16:9", "3:4", "4:3", "3:2", "2:3", "5:4", "4:5", "21:9"}},
	"nano-banana-2":             {Name: "Nano Banana 2", Aspects: []string{"1:1", "3:2", "2:3", "3:4", "4:3", "4:5", "5:4", "9:16", "16:9", "21:9"}, Resolutions: []string{"1k", "2k", "4k"}},
	"gpt-image":                 {Name: "GPT Image 1.5", Aspects: []string{"1:1", "2:3", "3:2"}},
	"gpt-image-2":               {Name: "GPT Image 2", Aspects: []string{"1:1", "3:2", "2:3", "3:4", "4:3", "4:5", "5:4", "9:16", "16:9", "21:9"}},
	"gpt-image-2.5-flare":       {Name: "GPT Image 2.5 Flare", Aspects: []string{"1:1", "3:2", "2:3", "3:4", "4:3", "4:5", "5:4", "9:16", "16:9", "21:9", "2:1", "1:2", "3:1", "1:3", "9:21"}},
	"gpt-image-2.5-sunburst":    {Name: "GPT Image 2.5 Sunburst", Aspects: []string{"1:1", "3:2", "2:3", "3:4", "4:3", "4:5", "5:4", "9:16", "16:9", "21:9", "2:1", "1:2", "3:1", "1:3", "9:21"}},
	"wan-2.6-image":             {Name: "Wan 2.6", Upstream: "wan-2.6", Aspects: []string{"1:1", "4:3", "3:4", "3:2", "2:3"}},
	"wan-2.7-text-to-image":     {Name: "Wan 2.7", Aspects: []string{"1:1", "16:9", "9:16", "4:3", "3:4", "3:2", "2:3"}},
	"wan-2.7-text-to-image-pro": {Name: "Wan 2.7 Pro", Aspects: []string{"1:1", "16:9", "9:16", "4:3", "3:4", "3:2", "2:3"}},
	"prefect-pony-xl":           {Name: "Prefect Pony XL", Aspects: []string{"1:1", "16:9", "9:16", "4:3", "3:4", "3:2", "2:3"}},
	"1.0":                       {Name: "Flux.1"},
	"1.1":                       {Name: "Flux.1.1"},
	"2.0":                       {Name: "Flux.2"},
	"flux-2-max":                {Name: "Flux 2 Max"},
	"SDXL":                      {Name: "SDXL uncensored"},
	"realism":                   {Name: "Realism"},
	"realism-2":                 {Name: "Realism 2"},
	"z-image-turbo":             {Name: "Z Image Turbo"},
}

type ucVideoModel struct {
	Name        string
	Aspects     []string
	Resolutions []string
	Seconds     []int
	Audio       bool
}

// ucVideoModels is the catalog accepted as model on /image_to_video.
var ucVideoModels = map[string]ucVideoModel{
	"default":                      {Name: "Standard", Aspects: []string{"auto", "16:9", "9:16", "1:1"}, Resolutions: []string{"480p", "720p"}, Seconds: []int{5, 8}},
	"turbo":                        {Name: "Turbo", Aspects: []string{"auto", "16:9", "9:16", "1:1"}, Resolutions: []string{"480p", "720p"}, Seconds: []int{5, 8}},
	"wan-2.2-uncensored":           {Name: "Wan Ultra Uncensored", Aspects: []string{"auto", "16:9", "9:16", "1:1"}, Resolutions: []string{"480p", "720p"}, Seconds: []int{5, 8}},
	"wan-2.2-uncensored-v2":        {Name: "Wan Ultra Uncensored v2", Aspects: []string{"auto", "16:9", "9:16", "1:1"}, Resolutions: []string{"480p", "720p"}, Seconds: []int{5, 8}},
	"wan-2.6":                      {Name: "Wan v2.6", Aspects: []string{"auto", "16:9", "9:16", "1:1"}, Seconds: []int{5, 8}},
	"wan-2.6-ultra":                {Name: "Wan 2.6 Ultra Uncensored"},
	"wan-2.7":                      {Name: "Wan 2.7"},
	"wan-2.7-pro":                  {Name: "Wan 2.7 Pro"},
	"wan-2.7-uncensored":           {Name: "Wan 2.7 Uncensored"},
	"wan-2.7-uncensored-v2":        {Name: "Wan 2.7 Uncensored v2"},
	"wan-3.0":                      {Name: "Wan 3.0", Audio: true},
	"wan-3.0-uncensored":           {Name: "Wan 3.0 Uncensored", Audio: true},
	"wan-3.0-uncensored-pro":       {Name: "Wan 3.0 Uncensored Pro", Audio: true},
	"sora-2":                       {Name: "Sora 2", Seconds: []int{4, 8, 12}},
	"sora-2-pro":                   {Name: "Sora 2 Pro", Seconds: []int{4, 8, 12}},
	"grok-imagine-video":           {Name: "Grok Imagine Video"},
	"bytedance-seedance-2.0":       {Name: "Seedance 2.0"},
	"seedance-2.0-fast":            {Name: "Seedance 2.0 Fast"},
	"seedance-2.0-uncensored":      {Name: "Seedance 2.0 Uncensored", Audio: true},
	"seedance-2.0-fast-uncensored": {Name: "Seedance 2.0 Fast Uncensored", Audio: true},
	"seedance-2.0-mini-uncensored": {Name: "Seedance 2.0 Mini Uncensored", Audio: true},
	"seedance-2.0-mini-turbo":      {Name: "Seedance 2.0 Mini Turbo Uncensored", Audio: true},
	"seedance-v1.5-pro-uncensored": {Name: "Seedance v1.5 Pro Uncensored", Audio: true},
	"seedance-2.5":                 {Name: "Seedance 2.5", Audio: true},
	"seedance-2.5-uncensored":      {Name: "Seedance 2.5 Uncensored", Audio: true},
	"vidu-q3-uncensored":           {Name: "Vidu Q3 Uncensored"},
	"av-gen-v2":                    {Name: "AV-Gen v2 with audio", Audio: true},
	"cosmos-predict":               {Name: "Cosmos Predict 2.5"},
	"minimax-h3":                   {Name: "MiniMax H3"},
	"happyhorse-1.0":               {Name: "Happy Horse 1.0"},
	"wan/v2.2-a14b":                {Name: "Wan v2.2-a14b"},
}

// UCImageModelIDs returns the catalog ids for image generation.
func UCImageModelIDs() []string {
	ids := make([]string, 0, len(ucImageModels))
	for id := range ucImageModels {
		ids = append(ids, id)
	}
	return ids
}

// UCVideoModelIDs returns the catalog ids for video generation.
func UCVideoModelIDs() []string {
	ids := make([]string, 0, len(ucVideoModels))
	for id := range ucVideoModels {
		ids = append(ids, id)
	}
	return ids
}

// UCMediaRequest is one image or video generation call.
type UCMediaRequest struct {
	Prompt     string
	Kind       string // "image" or "video"
	Size       string
	Model      string
	Duration   int
	Resolution string
	Images     []string
}

// UCMediaResult is the generated asset.
type UCMediaResult struct {
	Bytes []byte
	Mime  string
}

func ucParseJar(header string) map[string]string {
	jar := map[string]string{}
	for _, part := range strings.Split(header, ";") {
		eq := strings.Index(part, "=")
		if eq <= 0 {
			continue
		}
		if name := strings.TrimSpace(part[:eq]); name != "" {
			jar[name] = strings.TrimSpace(part[eq+1:])
		}
	}
	return jar
}

func ucBuildCookie(jar map[string]string) string {
	parts := make([]string, 0, len(jar))
	for k, v := range jar {
		parts = append(parts, k+"="+v)
	}
	return strings.Join(parts, "; ")
}

// ucJWTClaim decodes one string claim out of a JWT payload without verifying
// the signature: the value is used only to learn the account uid, and the token
// itself comes from Clerk over TLS.
func ucJWTClaim(token, claim string) string {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return ""
	}
	payload := strings.NewReplacer("-", "+", "_", "/").Replace(parts[1])
	if pad := len(payload) % 4; pad != 0 {
		payload += strings.Repeat("=", 4-pad)
	}
	raw, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return ""
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		return ""
	}
	if v, ok := claims[claim].(string); ok {
		return v
	}
	return ""
}

// ucReadSetCookie pulls one cookie value out of a response's Set-Cookie list.
func ucReadSetCookie(resp *http.Response, name string) string {
	for _, entry := range resp.Header.Values("Set-Cookie") {
		pair := strings.SplitN(entry, ";", 2)[0]
		eq := strings.Index(pair, "=")
		if eq > 0 && strings.TrimSpace(pair[:eq]) == name {
			return strings.TrimSpace(pair[eq+1:])
		}
	}
	return ""
}

// ucMintSession exchanges the durable __client cookie for a short-lived Clerk
// JWT and returns the account uid carried by that JWT.
func ucMintSession(ctx context.Context, client *http.Client, cookieHeader string) (jwt, uid string, err error) {
	jar := ucParseJar(cookieHeader)
	clientCookie := jar["__client"]
	if clientCookie == "" {
		return "", "", fmt.Errorf("uc-web: credential is missing the __client cookie — paste the full uncensored.com Cookie header")
	}
	cookie := ucBuildCookie(jar)

	headers := map[string]string{
		"Cookie":  cookie,
		"Origin":  ucOrigin,
		"Referer": ucOrigin + "/",
		"Accept":  "application/json",
	}

	sid := ucJWTClaim(clientCookie, "sid")
	rotated := ""
	if sid == "" {
		// Current Clerk clients ship a __client JWT whose only claims are
		// {id, rotating_token}; the session id then has to be listed.
		req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, ucClerkBase()+"/v1/client?_clerk_js_version="+ucClerkJS, nil)
		if rerr != nil {
			return "", "", rerr
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, derr := client.Do(req)
		if derr != nil {
			return "", "", fmt.Errorf("uc-web: list Clerk sessions: %w", derr)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return "", "", fmt.Errorf("uc-web: Clerk session list returned HTTP %d", resp.StatusCode)
		}
		rotated = ucReadSetCookie(resp, "__client")
		var body struct {
			Response struct {
				Sessions []struct {
					ID     string `json:"id"`
					Status string `json:"status"`
				} `json:"sessions"`
			} `json:"response"`
			Sessions []struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			} `json:"sessions"`
		}
		if derr := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); derr != nil {
			return "", "", fmt.Errorf("uc-web: decode Clerk session list: %w", derr)
		}
		sessions := body.Response.Sessions
		if len(sessions) == 0 {
			sessions = body.Sessions
		}
		for _, s := range sessions {
			if s.Status == "active" {
				sid = s.ID
				break
			}
		}
		if sid == "" && len(sessions) > 0 {
			sid = sessions[0].ID
		}
	}
	if sid == "" {
		return "", "", fmt.Errorf("uc-web: the __client cookie has no active session — sign in again through browser login")
	}

	tokenReq, rerr := http.NewRequestWithContext(ctx, http.MethodPost,
		ucClerkBase()+"/v1/client/sessions/"+sid+"/tokens?_clerk_js_version="+ucClerkJS, strings.NewReader(""))
	if rerr != nil {
		return "", "", rerr
	}
	tokenReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokenReq.Header.Set("Origin", ucOrigin)
	tokenReq.Header.Set("Referer", ucOrigin+"/")
	tokenReq.Header.Set("Cookie", cookie)
	resp, derr := client.Do(tokenReq)
	if derr != nil {
		return "", "", fmt.Errorf("uc-web: mint Clerk token: %w", derr)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("uc-web: Clerk token mint returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var minted struct {
		JWT string `json:"jwt"`
	}
	if derr := json.Unmarshal(raw, &minted); derr != nil || minted.JWT == "" {
		return "", "", fmt.Errorf("uc-web: Clerk token mint returned no jwt")
	}
	if rotated == "" {
		rotated = ucReadSetCookie(resp, "__client")
	}
	_ = rotated // rotation is persisted by the caller when it has a live connection row
	return minted.JWT, ucJWTClaim(minted.JWT, "uid"), nil
}

func ucAuthHeaders(jwt string) map[string]string {
	return map[string]string{
		"Authorization": "Bearer " + jwt,
		"Origin":        ucOrigin,
		"Referer":       ucOrigin + "/",
		"Content-Type":  "application/json",
	}
}

// ucAspectFor resolves the requested size into an aspect ratio plus pixels,
// honouring the ratios the chosen model accepts.
func ucAspectFor(size string, allowed []string) (string, string, string) {
	permitted := map[string]bool{}
	for _, a := range allowed {
		permitted[a] = true
	}
	pick := func(candidate string) (string, string, string, bool) {
		dims, ok := ucAspectSizes[candidate]
		if !ok || (len(allowed) > 0 && !permitted[candidate]) {
			return "", "", "", false
		}
		return candidate, dims[0], dims[1], true
	}

	raw := strings.TrimSpace(size)
	if a, w, h, ok := pick(raw); ok {
		return a, w, h
	}
	// "1024x768" style sizes snap to the nearest permitted ratio.
	if strings.Contains(raw, "x") {
		parts := strings.SplitN(raw, "x", 2)
		w, errW := strconv.ParseFloat(parts[0], 64)
		h, errH := strconv.ParseFloat(parts[1], 64)
		if errW == nil && errH == nil && w > 0 && h > 0 {
			best, bestDelta := "", 0.0
			for aspect, dims := range ucAspectSizes {
				if len(allowed) > 0 && !permitted[aspect] {
					continue
				}
				dw, _ := strconv.ParseFloat(dims[0], 64)
				dh, _ := strconv.ParseFloat(dims[1], 64)
				delta := dw/dh - w/h
				if delta < 0 {
					delta = -delta
				}
				if best == "" || delta < bestDelta {
					best, bestDelta = aspect, delta
				}
			}
			if best != "" {
				dims := ucAspectSizes[best]
				return best, dims[0], dims[1]
			}
		}
	}
	fallback := "1:1"
	if len(allowed) > 0 {
		fallback = allowed[0]
	}
	dims := ucAspectSizes[fallback]
	return fallback, dims[0], dims[1]
}

// ucPollResult waits for the result URL to start answering 200.
func ucPollResult(ctx context.Context, client *http.Client, url string, total time.Duration) error {
	if total <= 0 {
		total = ucPollTotal
	}
	every := ucPollEvery
	if v := strings.TrimSpace(os.Getenv("LAMROUTER_UC_POLL_MS")); v != "" {
		if ms, perr := strconv.Atoi(v); perr == nil && ms > 0 {
			every = time.Duration(ms) * time.Millisecond
		}
	}
	deadline := time.Now().Add(total)
	var lastStatus int
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(every):
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Referer", ucOrigin+"/")
		resp, err := client.Do(req)
		if err != nil {
			continue // transient network failure: keep polling
		}
		lastStatus = resp.StatusCode
		resp.Body.Close()
		if lastStatus == http.StatusOK {
			return nil
		}
	}
	return fmt.Errorf("uc-web: the result did not become available in time (last status %d)", lastStatus)
}

func ucDownload(ctx context.Context, client *http.Client, url string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Referer", ucOrigin+"/")
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("uc-web: download result: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("uc-web: result download returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	if err != nil {
		return nil, "", err
	}
	mime := strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0]
	if mime == "" {
		mime = "application/octet-stream"
	}
	return body, mime, nil
}

func ucResolveImageBytes(ctx context.Context, client *http.Client, ref string) ([]byte, error) {
	if strings.HasPrefix(ref, "data:") {
		if idx := strings.Index(ref, ","); idx >= 0 {
			return base64.StdEncoding.DecodeString(ref[idx+1:])
		}
		return nil, fmt.Errorf("uc-web: malformed data URL")
	}
	if strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "https://") {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ref, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "image/*")
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("uc-web: download the input image: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("uc-web: input image download returned HTTP %d", resp.StatusCode)
		}
		return io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	}
	return base64.StdEncoding.DecodeString(ref)
}

func ucPostJSON(ctx context.Context, client *http.Client, url string, headers map[string]string, payload any) (map[string]any, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(encoded))
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("uc-web: upstream returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("uc-web: upstream returned non-JSON: %s", strings.TrimSpace(string(raw)))
	}
	return out, nil
}

// GenerateUCWebMedia runs one image or video generation through the web-cookie
// transport and returns the finished asset.
func GenerateUCWebMedia(ctx context.Context, client *http.Client, credential string, in UCMediaRequest) (*UCMediaResult, error) {
	if client == nil {
		client = http.DefaultClient
	}
	prompt := strings.TrimSpace(in.Prompt)
	if prompt == "" {
		return nil, fmt.Errorf("uc-web: prompt is required")
	}
	if in.Kind != "image" && in.Kind != "video" {
		return nil, fmt.Errorf("uc-web: supports image and video generation only")
	}

	jwt, uid, err := ucMintSession(ctx, client, credential)
	if err != nil {
		return nil, err
	}
	headers := ucAuthHeaders(jwt)

	if in.Kind == "image" {
		model := in.Model
		if model == "" {
			model = "seedream-v4.5"
		}
		if _, ok := ucImageModels[model]; !ok {
			return nil, fmt.Errorf("uc-web: unknown image model %q", model)
		}
		spec := ucImageModels[model]
		upstream := spec.Upstream
		if upstream == "" {
			upstream = model
		}
		aspect, w, h := ucAspectFor(in.Size, spec.Aspects)
		payload := map[string]any{
			"prompt":         prompt,
			"mode":           ucImageMode,
			"model_version":  upstream,
			"m_n_user":       true,
			"moderationMode": ucModeration,
			"country":        ucCountry,
			"vdiscount":      false,
			"aspect_ratio":   aspect,
			"imageWidth":     w,
			"imageHeight":    h,
		}
		if len(spec.Resolutions) > 0 {
			want := strings.ToLower(strings.TrimSpace(in.Resolution))
			chosen := spec.Resolutions[0]
			for _, r := range spec.Resolutions {
				if r == want {
					chosen = r
					break
				}
			}
			payload["resolution"] = chosen
		}
		created, err := ucPostJSON(ctx, client, ucImageEnd(), headers, payload)
		if err != nil {
			return nil, err
		}
		resultURL, _ := created["url"].(string)
		if resultURL == "" {
			return nil, fmt.Errorf("uc-web: the image response carried no result url")
		}
		if err := ucPollResult(ctx, client, resultURL, ucPollTotal); err != nil {
			return nil, err
		}
		body, mime, err := ucDownload(ctx, client, resultURL)
		if err != nil {
			return nil, err
		}
		return &UCMediaResult{Bytes: body, Mime: mime}, nil
	}

	model := in.Model
	if model == "" {
		model = "default"
	}
	spec, ok := ucVideoModels[model]
	if !ok {
		return nil, fmt.Errorf("uc-web: unknown video model %q", model)
	}
	seconds := in.Duration
	if seconds <= 0 {
		if len(spec.Seconds) > 0 {
			seconds = spec.Seconds[0]
		} else {
			seconds = 5
		}
	}
	resolution := "480p"
	if len(spec.Resolutions) > 0 {
		resolution = spec.Resolutions[0]
		for _, r := range spec.Resolutions {
			if r == strings.TrimSpace(in.Resolution) {
				resolution = r
				break
			}
		}
	}
	aspect := "9:16"
	for _, a := range spec.Aspects {
		if a == "auto" {
			aspect = "auto"
			break
		}
	}

	payload := map[string]any{
		"prompt":                  prompt,
		"media_blob_name":         nil,
		"num_frames":              seconds*16 + 1,
		"frames_per_second":       16,
		"num_inference_steps":     30,
		"guide_scale":             5,
		"shift":                   5,
		"aspect_ratio":            aspect,
		"pro_mode":                model == "wan-3.0-uncensored-pro",
		"turbo":                   model == "turbo",
		"resolution":              resolution,
		"sora_resolution":         resolution,
		"end_frame_blob_name":     nil,
		"model":                   model,
		"seconds":                 seconds,
		"video_to_video_duration": seconds,
		"vdiscount":               false,
	}

	if len(in.Images) > 0 && strings.TrimSpace(in.Images[0]) != "" {
		if uid == "" {
			return nil, fmt.Errorf("uc-web: could not derive the account uid — sign in again through browser login")
		}
		bytesIn, err := ucResolveImageBytes(ctx, client, in.Images[0])
		if err != nil {
			return nil, err
		}
		signed, err := ucPostJSON(ctx, client, ucSignedEnd(), headers, map[string]any{
			"content_type":    "image/png",
			"user_identifier": uid,
		})
		if err != nil {
			return nil, err
		}
		signedURL, _ := signed["signed_url"].(string)
		blobName, _ := signed["blob_name"].(string)
		if signedURL == "" || blobName == "" {
			return nil, fmt.Errorf("uc-web: the signed-url response was missing signed_url or blob_name")
		}
		putReq, err := http.NewRequestWithContext(ctx, http.MethodPut, signedURL, bytes.NewReader(bytesIn))
		if err != nil {
			return nil, err
		}
		putReq.Header.Set("Content-Type", "image/png")
		putResp, err := client.Do(putReq)
		if err != nil {
			return nil, fmt.Errorf("uc-web: upload the input image: %w", err)
		}
		putResp.Body.Close()
		if putResp.StatusCode >= 400 {
			return nil, fmt.Errorf("uc-web: input-image upload returned HTTP %d", putResp.StatusCode)
		}
		payload["media_blob_name"] = blobName
	}

	created, err := ucPostJSON(ctx, client, ucVideoEnd(), headers, payload)
	if err != nil {
		return nil, err
	}
	resultURL, _ := created["url"].(string)
	if resultURL == "" {
		return nil, fmt.Errorf("uc-web: the video response carried no result url")
	}
	total := ucPollTotal
	if secs, ok := created["timeout_seconds"].(float64); ok && secs > 0 {
		total = time.Duration(secs) * time.Second
	}
	if err := ucPollResult(ctx, client, resultURL, total); err != nil {
		return nil, err
	}
	body, mime, err := ucDownload(ctx, client, resultURL)
	if err != nil {
		return nil, err
	}
	return &UCMediaResult{Bytes: body, Mime: mime}, nil
}

// ProbeUCWeb proves the credential still mints a Clerk session. It deliberately
// does not generate media: that spends the account's quota.
func ProbeUCWeb(ctx context.Context, client *http.Client, credential string) error {
	if client == nil {
		client = http.DefaultClient
	}
	_, _, err := ucMintSession(ctx, client, credential)
	return err
}

// ForwardUCWeb answers chat requests with a pointer to the media endpoints,
// because uncensored.com's web API exposes generation only.
func ForwardUCWeb(w http.ResponseWriter, req *Request) error {
	return &proxy.UpstreamError{
		StatusCode: http.StatusBadRequest,
		Body:       []byte(`{"error":{"message":"uc-web serves image and video generation only — call /v1/images/generations or /v1/videos/generations","type":"invalid_request"}}`),
	}
}
