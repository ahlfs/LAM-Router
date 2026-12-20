package routerapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"lamrouter/internal/providers"
)

// Live quota probes for providers whose usage/limit API is documented by the
// JRouter (9Router fork) reference implementation
// (open-sse/services/usage/*.js). Each probe maps the provider's upstream
// response into the same LiveModelQuotaItem rows the Antigravity quota panel
// renders, where PercentageValue is the REMAINING percentage (0-100).
//
// Probes are pure read-only GET/POST calls with their own 10s timeout. A probe
// that cannot fetch (missing credential, wrong token kind, upstream error)
// returns an error or no rows and the connection falls back to the logged-usage
// entry, exactly like the Antigravity fallback.

var (
	claudeOAuthUsageURL   = "https://api.anthropic.com/api/oauth/usage"
	deepseekBalanceURL    = "https://api.deepseek.com/user/balance"
	groqModelsURL         = "https://api.groq.com/openai/v1/models"
	glmQuotaURL           = "https://api.z.ai/api/monitor/usage/quota/limit"
	glmCNQuotaURL         = "https://open.bigmodel.cn/api/monitor/usage/quota/limit"
	kimiUsageURL          = "https://api.kimi.com/coding/v1/usages"
	openCodeGoUsageURL    = "https://opencode.ai/inference/go/v1/usage"
	openCodeZenUsageURL   = "https://opencode.ai/zen/v1/usage"
	codexUsageURL         = "https://chatgpt.com/backend-api/wham/usage"
	githubCopilotUsageURL = "https://api.github.com/copilot_internal/user"
	kiroCWUsageURL        = "https://codewhisperer.us-east-1.amazonaws.com/getUsageLimits"
	kiroQUsageURL         = "https://q.us-east-1.amazonaws.com/getUsageLimits"
	ollamaUsageURL        = "https://ollama.com/api/usage"
	vercelCreditsURL      = "https://ai-gateway.vercel.sh/v1/credits"
	commandCodeBaseURL    = "https://api.commandcode.ai"
	codebuddyUsageURL     = map[string]string{
		"codebuddy-cn":   "https://copilot.tencent.com/v2/billing/meter/get-user-resource",
		"codebuddy-intl": "https://www.codebuddy.ai/v2/billing/meter/get-user-resource",
	}
	minimaxUsageURLs = map[string][]string{
		"minimax":    {"https://www.minimax.io/v1/token_plan/remains", "https://api.minimax.io/v1/api/openplatform/coding_plan/remains"},
		"minimax-cn": {"https://www.minimaxi.com/v1/api/openplatform/coding_plan/remains", "https://api.minimaxi.com/v1/api/openplatform/coding_plan/remains"},
	}
)

var quotaFamilyLabels = map[string]string{
	"antigravity":        "Antigravity",
	"claude":             "Claude Code",
	"codex":              "Codex",
	"github":             "GitHub Copilot",
	"deepseek":           "DeepSeek",
	"groq":               "Groq",
	"glm":                "GLM",
	"glm-cn":             "GLM (CN)",
	"kimi":               "Kimi Coding",
	"kimi-coding":        "Kimi Coding",
	"opencode":           "OpenCode Zen",
	"opencode-go":        "OpenCode Go",
	"minimax":            "MiniMax",
	"minimax-cn":         "MiniMax (CN)",
	"kiro":               "Kiro",
	"ollama":             "Ollama Cloud",
	"vercel-ai-gateway":  "Vercel AI Gateway",
	"commandcode":        "Command Code",
	"codebuddy-cn":       "CodeBuddy (CN)",
	"codebuddy-intl":     "CodeBuddy (Intl)",
}

// quotaFamilyForProvider maps a provider id / connection id to its quota
// probe family, or "" when no live quota API is known for that provider.
func quotaFamilyForProvider(providerKey string) string {
	k := strings.ToLower(strings.TrimSpace(providerKey))
	if k == "" {
		return ""
	}
	// Connection ids look like "<provider>-<timestamp>" (antigravity-1795...).
	switch {
	case strings.HasPrefix(k, "antigravity"):
		return "antigravity"
	case strings.HasPrefix(k, "claude"):
		return "claude"
	case strings.HasPrefix(k, "codex"):
		return "codex"
	case strings.HasPrefix(k, "github"):
		return "github"
	case strings.HasPrefix(k, "deepseek"):
		return "deepseek"
	case strings.HasPrefix(k, "groq"):
		return "groq"
	case strings.HasPrefix(k, "glm-cn"):
		return "glm-cn"
	case strings.HasPrefix(k, "glm"):
		return "glm"
	case strings.HasPrefix(k, "kimi-coding"):
		return "kimi-coding"
	case strings.HasPrefix(k, "kimi"):
		return "kimi"
	case strings.HasPrefix(k, "opencode-go"):
		return "opencode-go"
	case strings.HasPrefix(k, "opencode"):
		return "opencode"
	case strings.HasPrefix(k, "minimax-cn"):
		return "minimax-cn"
	case strings.HasPrefix(k, "minimax"):
		return "minimax"
	case strings.HasPrefix(k, "kiro"):
		return "kiro"
	case k == "ollama" || strings.HasPrefix(k, "ollama-"):
		return "ollama"
	case strings.HasPrefix(k, "vercel-ai-gateway"):
		return "vercel-ai-gateway"
	case strings.HasPrefix(k, "commandcode"):
		return "commandcode"
	case strings.HasPrefix(k, "codebuddy-cn"):
		return "codebuddy-cn"
	case strings.HasPrefix(k, "codebuddy-intl"):
		return "codebuddy-intl"
	}
	return ""
}

func hasLiveQuotaProbe(family string) bool {
	return family != "" && family != "antigravity"
}

// ── Shared helpers ───────────────────────────────────────────────────────

type quotaHTTPResult struct {
	status int
	header http.Header
	body   []byte
}

func quotaDo(ctx context.Context, method, rawURL string, headers map[string]string, body string) (*quotaHTTPResult, error) {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return nil, err
	}
	return &quotaHTTPResult{status: resp.StatusCode, header: resp.Header, body: raw}, nil
}

func (r *quotaHTTPResult) json() (map[string]any, error) {
	var out map[string]any
	if len(r.body) == 0 {
		return nil, fmt.Errorf("empty body")
	}
	if err := json.Unmarshal(r.body, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func qMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}

func qArr(v any) []any {
	if a, ok := v.([]any); ok {
		return a
	}
	return nil
}

// qAny returns the first non-nil value among keys (covers snake_case/camelCase).
func qAny(m map[string]any, keys ...string) any {
	if m == nil {
		return nil
	}
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			return v
		}
	}
	return nil
}

func qNum(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case string:
		s := strings.TrimSpace(n)
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		return f, err == nil
	}
	return 0, false
}

func qStr(v any) string {
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

// qTimeRFC converts a provider reset value (RFC3339 string, epoch seconds or
// epoch milliseconds) into an RFC3339 string. Returns "" when unparseable.
func qTimeRFC(v any) string {
	switch t := v.(type) {
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return ""
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
			if parsed, err := time.Parse(layout, s); err == nil {
				return parsed.UTC().Format(time.RFC3339)
			}
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return epochRFC(f)
		}
		return ""
	case float64:
		return epochRFC(t)
	case int64:
		return epochRFC(float64(t))
	case json.Number:
		f, err := t.Float64()
		if err != nil {
			return ""
		}
		return epochRFC(f)
	}
	return ""
}

func epochRFC(v float64) string {
	if v <= 0 {
		return ""
	}
	var t time.Time
	if v < 1e12 {
		t = time.Unix(int64(v), 0)
	} else {
		t = time.UnixMilli(int64(v))
	}
	return t.UTC().Format(time.RFC3339)
}

func quotaStatusForRemaining(rem int) string {
	if rem <= 5 {
		return "exhausted"
	}
	if rem <= 20 {
		return "warning"
	}
	return "ok"
}

// newQuotaItem builds a LiveModelQuotaItem from remaining percentage.
func newQuotaItem(name string, used, limit int, remainingPct float64, resetAt string, unlimited bool) LiveModelQuotaItem {
	rem := int(math.Round(remainingPct))
	if rem < 0 {
		rem = 0
	}
	if rem > 100 {
		rem = 100
	}
	item := LiveModelQuotaItem{
		Name:            name,
		Used:            used,
		Limit:           limit,
		Percentage:      fmt.Sprintf("%d%%", rem),
		PercentageValue: rem,
		Status:          quotaStatusForRemaining(rem),
	}
	if unlimited {
		item.Status = "ok"
		item.PercentageValue = 100
		item.Percentage = "100%"
	}
	if resetAt != "" {
		item.ResetTime = resetAt
		item.ResetIn = quotaResetIn(resetAt)
	}
	return item
}

func quotaResetIn(rfc string) string {
	if rfc == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, rfc)
	if err != nil {
		return ""
	}
	diff := time.Until(t)
	if diff <= 0 {
		return "0m"
	}
	return formatDuration(diff)
}

func quotaFromUsedPct(name string, usedPct float64, resetAt string) LiveModelQuotaItem {
	if usedPct < 0 {
		usedPct = 0
	}
	if usedPct > 100 {
		usedPct = 100
	}
	return newQuotaItem(name, int(math.Round(usedPct)), 100, 100-usedPct, resetAt, false)
}

func quotaFromCounts(name string, used, limit float64, resetAt string) LiveModelQuotaItem {
	remPct := 0.0
	if limit > 0 {
		remPct = (limit - used) / limit * 100
	}
	if remPct < 0 {
		remPct = 0
	}
	return newQuotaItem(name, int(math.Round(used)), int(math.Round(limit)), remPct, resetAt, false)
}

// ── Dispatcher ──────────────────────────────────────────────────────────

// fetchProviderLiveQuotas dispatches the provider-specific quota probe.
func (h *RouterAPIHandler) fetchProviderLiveQuotas(ctx context.Context, family string, conn *ProviderConfig, token string) ([]LiveModelQuotaItem, error) {
	apiKey := ""
	if conn != nil && conn.APIKey != nil {
		apiKey = strings.TrimSpace(*conn.APIKey)
	}
	var psd map[string]any
	if conn != nil {
		psd = conn.ProviderSpecificData
	}

	switch family {
	case "claude":
		return h.probeClaudeQuota(ctx, token, apiKey)
	case "codex":
		return h.probeCodexQuota(ctx, token, psd)
	case "github":
		return h.probeGitHubQuota(ctx, token)
	case "deepseek":
		return h.probeDeepSeekQuota(ctx, firstNonEmpty(apiKey, token))
	case "groq":
		return h.probeGroqQuota(ctx, firstNonEmpty(apiKey, token))
	case "glm", "glm-cn":
		return h.probeGLMQuota(ctx, family, firstNonEmpty(apiKey, token))
	case "kimi", "kimi-coding":
		return h.probeKimiQuota(ctx, firstNonEmpty(apiKey, token), token)
	case "opencode-go":
		return h.probeOpenCodeQuota(ctx, openCodeGoUsageURL, "OpenCode Go", firstNonEmpty(apiKey, token))
	case "opencode":
		return h.probeOpenCodeQuota(ctx, openCodeZenUsageURL, "OpenCode Zen", firstNonEmpty(apiKey, token))
	case "minimax", "minimax-cn":
		return h.probeMiniMaxQuota(ctx, family, firstNonEmpty(apiKey, token))
	case "kiro":
		return h.probeKiroQuota(ctx, token, psd)
	case "ollama":
		return h.probeOllamaQuota(ctx, firstNonEmpty(apiKey, token))
	case "vercel-ai-gateway":
		return h.probeVercelQuota(ctx, firstNonEmpty(apiKey, token))
	case "commandcode":
		return h.probeCommandCodeQuota(ctx, firstNonEmpty(apiKey, token))
	case "codebuddy-cn", "codebuddy-intl":
		return h.probeCodeBuddyQuota(ctx, family, firstNonEmpty(apiKey, token), token)
	}
	return nil, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// ── Claude (OAuth subscription) ─────────────────────────────────────────

func (h *RouterAPIHandler) probeClaudeQuota(ctx context.Context, token, apiKey string) ([]LiveModelQuotaItem, error) {
	tok := firstNonEmpty(apiKey, token)
	if !strings.HasPrefix(tok, "sk-ant-oat") {
		return nil, nil // API-key accounts have no OAuth usage endpoint
	}
	res, err := quotaDo(ctx, "GET", claudeOAuthUsageURL+"?cedar_ember=1", map[string]string{
		"Authorization":   "Bearer " + tok,
		"anthropic-beta":  "oauth-2025-04-20",
		"anthropic-version": "2023-06-01",
		"User-Agent":      "claude-cli/" + providers.ClaudeCLIVersion + " (external, cli)",
	}, "")
	if err != nil {
		return nil, err
	}
	if res.status != http.StatusOK {
		return nil, fmt.Errorf("claude usage HTTP %d", res.status)
	}
	data, err := res.json()
	if err != nil {
		return nil, err
	}

	usedPct := func(window any) (float64, string, bool) {
		w := qMap(window)
		if w == nil {
			return 0, "", false
		}
		u, ok := qNum(qAny(w, "utilization"))
		if !ok {
			return 0, "", false
		}
		return u, qTimeRFC(qAny(w, "resets_at", "resetsAt")), true
	}

	var quotas []LiveModelQuotaItem
	if u, reset, ok := usedPct(data["five_hour"]); ok {
		quotas = append(quotas, quotaFromUsedPct("Session (5h)", u, reset))
	}
	if u, reset, ok := usedPct(data["seven_day"]); ok {
		quotas = append(quotas, quotaFromUsedPct("Weekly (7d)", u, reset))
	}
	for key, val := range data {
		if !strings.HasPrefix(key, "seven_day_") || key == "seven_day" {
			continue
		}
		if u, reset, ok := usedPct(val); ok {
			suffix := strings.TrimPrefix(key, "seven_day_")
			quotas = append(quotas, quotaFromUsedPct("Weekly "+suffix+" (7d)", u, reset))
		}
	}
	for _, raw := range qArr(data["limits"]) {
		limit := qMap(raw)
		if limit == nil || qStr(qAny(limit, "kind")) != "weekly_scoped" {
			continue
		}
		scope := qMap(qAny(limit, "scope"))
		model := ""
		if scope != nil {
			model = strings.ToLower(qStr(qAny(qMap(scope["model"]), "display_name")))
		}
		percent, ok := qNum(qAny(limit, "percent"))
		if model == "" || !ok {
			continue
		}
		quotas = append(quotas, quotaFromUsedPct("Weekly "+model+" (7d)", percent, qTimeRFC(qAny(limit, "resets_at"))))
	}
	return quotas, nil
}

// ── Codex (ChatGPT subscription) ────────────────────────────────────────

func codexRateLimitWindows(quotas []LiveModelQuotaItem, prefix string, snapshot any) []LiveModelQuotaItem {
	snap := qMap(snapshot)
	if snap == nil {
		return quotas
	}
	rl := snap
	if inner := qMap(snap["rate_limit"]); inner != nil {
		rl = inner
	}
	primary := qMap(qAny(rl, "primary_window", "primary"))
	if primary == nil {
		primary = qMap(qAny(snap, "primary_window", "primary"))
	}
	secondary := qMap(qAny(rl, "secondary_window", "secondary"))
	if secondary == nil {
		secondary = qMap(qAny(snap, "secondary_window", "secondary"))
	}
	add := func(name string, w map[string]any) {
		if w == nil {
			return
		}
		used, _ := qNum(qAny(w, "used_percent", "percent_used"))
		reset := qTimeRFC(qAny(w, "reset_at", "resets_at", "resetAt"))
		quotas = append(quotas, quotaFromUsedPct(name, used, reset))
	}
	if primary != nil {
		if prefix == "" {
			add("Session (5h)", primary)
		} else {
			add(prefix+" Session", primary)
		}
	}
	if secondary != nil {
		if prefix == "" {
			add("Weekly (7d)", secondary)
		} else {
			add(prefix+" Weekly", secondary)
		}
	}
	return quotas
}

func (h *RouterAPIHandler) probeCodexQuota(ctx context.Context, token string, psd map[string]any) ([]LiveModelQuotaItem, error) {
	if token == "" {
		return nil, fmt.Errorf("no codex token")
	}
	headers := map[string]string{
		"Authorization": "Bearer " + token,
		"Accept":        "application/json",
	}
	if psd != nil {
		accountID := firstNonEmpty(qStr(psd["workspaceId"]), qStr(psd["accountId"]), qStr(psd["chatgptAccountId"]))
		if accountID != "" {
			headers["ChatGPT-Account-ID"] = accountID
		}
	}
	res, err := quotaDo(ctx, "GET", codexUsageURL, headers, "")
	if err != nil {
		return nil, err
	}
	if res.status != http.StatusOK {
		return nil, fmt.Errorf("codex usage HTTP %d", res.status)
	}
	data, err := res.json()
	if err != nil {
		return nil, err
	}

	normal := qAny(data, "rate_limit", "rate_limits")
	if normal == nil {
		if byID := qMap(data["rate_limits_by_limit_id"]); byID != nil {
			normal = byID["codex"]
		}
	}

	var quotas []LiveModelQuotaItem
	quotas = codexRateLimitWindows(quotas, "", normal)

	findExtra := func(keys ...string) any {
		for _, k := range keys {
			if v := qAny(data, k); v != nil {
				return v
			}
		}
		return nil
	}
	review := findExtra("code_review_rate_limit", "review_rate_limit")
	spark := findExtra("spark_rate_limit", "gpt_5_3_codex_spark_rate_limit")
	if byID := qMap(data["rate_limits_by_limit_id"]); byID != nil {
		if review == nil {
			review = qAny(byID, "code_review", "codex_review", "review")
		}
		if spark == nil {
			spark = qAny(byID, "gpt-5.3-codex-spark", "gpt_5_3_codex_spark", "spark")
		}
	}
	for _, entry := range qArr(data["additional_rate_limits"]) {
		e := qMap(entry)
		if e == nil {
			continue
		}
		id := strings.ToLower(qStr(qAny(e, "limit_name", "metered_feature", "id")))
		if review == nil && (id == "code_review" || id == "codex_review" || id == "review" || strings.Contains(id, "review")) {
			review = e
		}
		if spark == nil && (id == "spark" || strings.Contains(id, "5.3-codex-spark")) {
			spark = e
		}
	}
	quotas = codexRateLimitWindows(quotas, "Review", review)
	quotas = codexRateLimitWindows(quotas, "Spark", spark)
	return quotas, nil
}

// ── GitHub Copilot ──────────────────────────────────────────────────────

func (h *RouterAPIHandler) probeGitHubQuota(ctx context.Context, accessToken string) ([]LiveModelQuotaItem, error) {
	if accessToken == "" {
		return nil, fmt.Errorf("no github token")
	}
	res, err := quotaDo(ctx, "GET", githubCopilotUsageURL, map[string]string{
		"Authorization":            "token " + accessToken,
		"Accept":                   "application/json",
		"X-GitHub-Api-Version":     "2022-11-28",
		"User-Agent":               "GitHubCopilotChat/0.38.0",
		"Editor-Version":           "vscode/1.100.0",
		"Editor-Plugin-Version":    "copilot-chat/0.26.7",
	}, "")
	if err != nil {
		return nil, err
	}
	if res.status != http.StatusOK {
		return nil, fmt.Errorf("github quota HTTP %d", res.status)
	}
	data, err := res.json()
	if err != nil {
		return nil, err
	}

	var quotas []LiveModelQuotaItem
	if snaps := qMap(data["quota_snapshots"]); snaps != nil {
		resetAt := qTimeRFC(qAny(data, "quota_reset_date"))
		addSnapshot := func(name, key string) {
			snap := qMap(snaps[key])
			if snap == nil {
				return
			}
			unlimited := false
			if b, ok := snap["unlimited"].(bool); ok {
				unlimited = b
			}
			entitlement, _ := qNum(qAny(snap, "entitlement"))
			remaining, _ := qNum(qAny(snap, "remaining"))
			used := math.Max(0, entitlement-remaining)
			if unlimited {
				quotas = append(quotas, newQuotaItem(name, 0, 0, 100, resetAt, true))
				return
			}
			quotas = append(quotas, quotaFromCounts(name, used, entitlement, resetAt))
		}
		addSnapshot("Chat", "chat")
		addSnapshot("Completions", "completions")
		addSnapshot("Premium Interactions", "premium_interactions")
		return quotas, nil
	}

	// Free/limited plan shape.
	if monthly := qMap(data["monthly_quotas"]); monthly != nil {
		used := qMap(data["limited_user_quotas"])
		resetAt := qTimeRFC(qAny(data, "limited_user_reset_date"))
		for _, pair := range [][2]string{{"Chat", "chat"}, {"Completions", "completions"}} {
			total, _ := qNum(monthly[pair[1]])
			usedN, _ := qNum(used[pair[1]])
			quotas = append(quotas, quotaFromCounts(pair[0], usedN, total, resetAt))
		}
	}
	return quotas, nil
}

// ── DeepSeek ────────────────────────────────────────────────────────────

func (h *RouterAPIHandler) probeDeepSeekQuota(ctx context.Context, apiKey string) ([]LiveModelQuotaItem, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("no deepseek api key")
	}
	res, err := quotaDo(ctx, "GET", deepseekBalanceURL, map[string]string{
		"Authorization": "Bearer " + apiKey,
		"Accept":        "application/json",
	}, "")
	if err != nil {
		return nil, err
	}
	if res.status != http.StatusOK {
		return nil, fmt.Errorf("deepseek balance HTTP %d", res.status)
	}
	data, err := res.json()
	if err != nil {
		return nil, err
	}
	var quotas []LiveModelQuotaItem
	for _, raw := range qArr(data["balance_infos"]) {
		b := qMap(raw)
		if b == nil {
			continue
		}
		currency := strings.ToUpper(qStr(b["currency"]))
		if currency == "" {
			continue
		}
		total, _ := qNum(qAny(b, "total_balance", "totalBalance"))
		remPct := 0.0
		if total > 0 {
			remPct = 100
		}
		name := fmt.Sprintf("Balance (%s %.2f)", currency, total)
		quotas = append(quotas, newQuotaItem(name, 0, int(math.Round(total*100)), remPct, "", false))
	}
	return quotas, nil
}

// ── Groq (rate-limit headers) ───────────────────────────────────────────

func parseGoDurationMs(value string) (int64, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	// Go-style duration string ("2m59.56s", "7.66s", "1h2m3s", "500ms").
	if d, err := time.ParseDuration(value); err == nil {
		return d.Milliseconds(), true
	}
	return 0, false
}

func (h *RouterAPIHandler) probeGroqQuota(ctx context.Context, apiKey string) ([]LiveModelQuotaItem, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("no groq api key")
	}
	res, err := quotaDo(ctx, "GET", groqModelsURL, map[string]string{
		"Authorization": "Bearer " + apiKey,
		"Accept":        "application/json",
	}, "")
	if err != nil {
		return nil, err
	}
	if res.status != http.StatusOK {
		return nil, fmt.Errorf("groq usage HTTP %d", res.status)
	}
	build := func(name, limitKey, remainingKey, resetKey string) (LiveModelQuotaItem, bool) {
		limitRaw := res.header.Get(limitKey)
		remRaw := res.header.Get(remainingKey)
		if limitRaw == "" || remRaw == "" {
			return LiveModelQuotaItem{}, false
		}
		limit, err1 := strconv.ParseFloat(limitRaw, 64)
		remaining, err2 := strconv.ParseFloat(remRaw, 64)
		if err1 != nil || err2 != nil {
			return LiveModelQuotaItem{}, false
		}
		used := math.Max(0, limit-remaining)
		resetAt := ""
		if ms, ok := parseGoDurationMs(res.header.Get(resetKey)); ok {
			resetAt = time.Now().Add(time.Duration(ms) * time.Millisecond).UTC().Format(time.RFC3339)
		}
		return quotaFromCounts(name, used, limit, resetAt), true
	}
	var quotas []LiveModelQuotaItem
	if q, ok := build("Requests", "x-ratelimit-limit-requests", "x-ratelimit-remaining-requests", "x-ratelimit-reset-requests"); ok {
		quotas = append(quotas, q)
	}
	if q, ok := build("Tokens", "x-ratelimit-limit-tokens", "x-ratelimit-remaining-tokens", "x-ratelimit-reset-tokens"); ok {
		quotas = append(quotas, q)
	}
	return quotas, nil
}

// ── GLM Coding Plan ─────────────────────────────────────────────────────

func (h *RouterAPIHandler) probeGLMQuota(ctx context.Context, family, apiKey string) ([]LiveModelQuotaItem, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("no glm api key")
	}
	endpoint := glmQuotaURL
	if family == "glm-cn" {
		endpoint = glmCNQuotaURL
	}
	res, err := quotaDo(ctx, "GET", endpoint, map[string]string{
		"Authorization": "Bearer " + apiKey,
		"Accept":        "application/json",
	}, "")
	if err != nil {
		return nil, err
	}
	if res.status != http.StatusOK {
		return nil, fmt.Errorf("glm quota HTTP %d", res.status)
	}
	payload, err := res.json()
	if err != nil {
		return nil, err
	}
	data := qMap(payload["data"])
	if data == nil {
		return nil, nil
	}
	var quotas []LiveModelQuotaItem
	for _, raw := range qArr(data["limits"]) {
		limit := qMap(raw)
		if limit == nil {
			continue
		}
		kind := qStr(limit["type"])
		if kind != "TOKENS_LIMIT" && kind != "CREDIT_LIMIT" {
			continue
		}
		usedPct, _ := qNum(limit["percentage"])
		unit, _ := qNum(limit["unit"])
		number, _ := qNum(limit["number"])
		name := "Limit"
		switch {
		case unit == 3:
			name = fmt.Sprintf("Session (%dh)", int(number))
		case unit == 6:
			name = "Weekly (7d)"
		case kind == "TOKENS_LIMIT":
			name = "Tokens"
		default:
			name = fmt.Sprintf("Limit (%d)", int(number))
		}
		resetAt := qTimeRFC(qAny(limit, "nextResetTime"))
		quotas = append(quotas, quotaFromUsedPct(name, usedPct, resetAt))
	}
	return quotas, nil
}

// ── Kimi Coding ─────────────────────────────────────────────────────────

var kimiPlanLevels = map[string]string{
	"LEVEL_BASIC":        "Moderato",
	"LEVEL_INTERMEDIATE": "Allegretto",
	"LEVEL_ADVANCED":     "Allegro",
	"LEVEL_STANDARD":     "Vivace",
}

func (h *RouterAPIHandler) probeKimiQuota(ctx context.Context, apiKey, accessToken string) ([]LiveModelQuotaItem, error) {
	headers := map[string]string{
		"Content-Type": "application/json",
		"Accept":       "application/json",
	}
	token := apiKey
	if token != "" {
		headers["x-api-key"] = token
	} else if accessToken != "" {
		headers["Authorization"] = "Bearer " + accessToken
	} else {
		return nil, fmt.Errorf("no kimi credential")
	}
	res, err := quotaDo(ctx, "GET", kimiUsageURL, headers, "")
	if err != nil {
		return nil, err
	}
	if res.status != http.StatusOK {
		return nil, fmt.Errorf("kimi usage HTTP %d", res.status)
	}
	data, err := res.json()
	if err != nil {
		return nil, err
	}

	var quotas []LiveModelQuotaItem
	if usage := qMap(data["usage"]); usage != nil {
		limit, _ := qNum(qAny(usage, "limit", "Limit"))
		used, _ := qNum(qAny(usage, "used", "Used"))
		remaining, hasRemaining := qNum(qAny(usage, "remaining", "Remaining"))
		resetAt := qTimeRFC(qAny(usage, "resetTime", "ResetTime", "reset_at", "resetAt"))
		if limit > 0 {
			pct := 0.0
			if hasRemaining {
				pct = remaining / limit * 100
			} else {
				pct = (limit - used) / limit * 100
			}
			quotas = append(quotas, newQuotaItem("Weekly", int(math.Round(used)), int(math.Round(limit)), pct, resetAt, false))
		}
	}
	for _, raw := range qArr(data["limits"]) {
		item := qMap(raw)
		if item == nil {
			continue
		}
		detail := qMap(item["detail"])
		if detail == nil {
			continue
		}
		limit, _ := qNum(qAny(detail, "limit", "Limit"))
		remaining, hasRemaining := qNum(qAny(detail, "remaining", "Remaining"))
		if limit <= 0 {
			continue
		}
		rem := limit
		if hasRemaining {
			rem = remaining
		}
		used := math.Max(0, limit-rem)
		resetAt := qTimeRFC(qAny(detail, "resetTime", "reset_at", "resetAt"))
		quotas = append(quotas, newQuotaItem("Ratelimit", int(math.Round(used)), int(math.Round(limit)), rem/limit*100, resetAt, false))
	}
	return quotas, nil
}

// ── OpenCode Go / Zen ───────────────────────────────────────────────────

func (h *RouterAPIHandler) probeOpenCodeQuota(ctx context.Context, endpoint, label, apiKey string) ([]LiveModelQuotaItem, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("no opencode api key")
	}
	res, err := quotaDo(ctx, "GET", endpoint, map[string]string{
		"Authorization": "Bearer " + apiKey,
		"Accept":        "application/json",
	}, "")
	if err != nil {
		return nil, err
	}
	if res.status != http.StatusOK {
		return nil, fmt.Errorf("%s usage HTTP %d", label, res.status)
	}
	data, err := res.json()
	if err != nil {
		return nil, err
	}
	usage := qMap(data["usage"])
	if usage == nil {
		return nil, nil
	}
	periods := []struct{ key, name string }{{"rolling", "Rolling"}, {"weekly", "Weekly"}, {"monthly", "Monthly"}}
	var quotas []LiveModelQuotaItem
	for _, p := range periods {
		bucket := qMap(usage[p.key])
		if bucket == nil {
			continue
		}
		percent, ok := qNum(bucket["percent"])
		if !ok {
			continue
		}
		if percent < 0 {
			percent = 0
		}
		if percent > 100 {
			percent = 100
		}
		quotas = append(quotas, quotaFromUsedPct(p.name, percent, qTimeRFC(qAny(bucket, "resetsAt", "resets_at"))))
	}
	return quotas, nil
}

// ── MiniMax (Token/Coding Plan) ─────────────────────────────────────────

func miniMaxDisplayName(model map[string]any) string {
	raw := qStr(qAny(model, "model_name", "modelName"))
	if raw == "" {
		return "MiniMax"
	}
	if raw == "MiniMax-M*" || raw == "general" {
		return "M-series"
	}
	return raw
}

func (h *RouterAPIHandler) probeMiniMaxQuota(ctx context.Context, family, apiKey string) ([]LiveModelQuotaItem, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("no minimax api key")
	}
	urls := minimaxUsageURLs[family]
	var lastErr error
	for _, endpoint := range urls {
		res, err := quotaDo(ctx, "GET", endpoint, map[string]string{
			"Authorization": "Bearer " + apiKey,
			"Accept":        "application/json",
			"Content-Type":  "application/json",
		}, "")
		if err != nil {
			lastErr = err
			continue
		}
		if res.status != http.StatusOK {
			lastErr = fmt.Errorf("minimax usage HTTP %d", res.status)
			continue
		}
		payload, err := res.json()
		if err != nil {
			lastErr = err
			continue
		}
		countMeansRemaining := strings.Contains(endpoint, "/coding_plan/remains")
		var quotas []LiveModelQuotaItem
		for _, raw := range qArr(qAny(payload, "model_remains", "modelRemains")) {
			model := qMap(raw)
			if model == nil {
				continue
			}
			display := miniMaxDisplayName(model)
			build := func(label string, totalKey, countKey, pctKey string, resetKeys ...string) {
				total, _ := qNum(qAny(model, totalKey))
				count, _ := qNum(qAny(model, countKey))
				pct, hasPct := qNum(qAny(model, pctKey))
				if total <= 0 && !hasPct {
					return
				}
				var used, limit float64
				var remainingPct float64
				if total > 0 {
					limit = total
					if countMeansRemaining {
						used = math.Max(total-count, 0)
					} else {
						used = math.Min(math.Max(count, 0), total)
					}
					if hasPct {
						remainingPct = math.Max(0, math.Min(100, pct))
					} else {
						remainingPct = (limit - used) / limit * 100
					}
				} else {
					limit = 100
					remainingPct = math.Max(0, math.Min(100, pct))
					used = 100 - remainingPct
				}
				resetAt := ""
				if remainsMs, ok := qNum(qAny(model, resetKeys[0])); ok && remainsMs > 0 {
					resetAt = time.Now().Add(time.Duration(remainsMs) * time.Millisecond).UTC().Format(time.RFC3339)
				} else if len(resetKeys) > 1 {
					resetAt = qTimeRFC(qAny(model, resetKeys[1]))
				}
				quotas = append(quotas, newQuotaItem(display+" "+label, int(math.Round(used)), int(math.Round(limit)), remainingPct, resetAt, false))
			}
			build("(5h)", "current_interval_total_count", "current_interval_usage_count", "current_interval_remaining_percent", "remains_time", "end_time")
			build("(7d)", "current_weekly_total_count", "current_weekly_usage_count", "current_weekly_remaining_percent", "weekly_remains_time", "weekly_end_time")
		}
		if len(quotas) > 0 {
			return quotas, nil
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, nil
}

// ── Kiro (AWS CodeWhisperer) ────────────────────────────────────────────

func parseKiroUsage(data map[string]any) []LiveModelQuotaItem {
	resetAt := qTimeRFC(qAny(data, "nextDateReset", "resetDate"))
	var quotas []LiveModelQuotaItem
	for _, raw := range qArr(data["usageBreakdownList"]) {
		b := qMap(raw)
		if b == nil {
			continue
		}
		resource := strings.ToLower(qStr(qAny(b, "resourceType")))
		if resource == "" {
			resource = "unknown"
		}
		used, _ := qNum(qAny(b, "currentUsageWithPrecision"))
		total, _ := qNum(qAny(b, "usageLimitWithPrecision"))
		quotas = append(quotas, quotaFromCounts(resource, used, total, resetAt))
		if ft := qMap(b["freeTrialInfo"]); ft != nil {
			fu, _ := qNum(qAny(ft, "currentUsageWithPrecision"))
			ftotal, _ := qNum(qAny(ft, "usageLimitWithPrecision"))
			ftReset := qTimeRFC(qAny(ft, "freeTrialExpiry", "freeTrialExpiryTime"))
			if ftReset == "" {
				ftReset = resetAt
			}
			quotas = append(quotas, quotaFromCounts(resource+"_freetrial", fu, ftotal, ftReset))
		}
	}
	return quotas
}

func (h *RouterAPIHandler) probeKiroQuota(ctx context.Context, token string, psd map[string]any) ([]LiveModelQuotaItem, error) {
	if token == "" {
		return nil, fmt.Errorf("no kiro token")
	}
	authMethod := "builder-id"
	profileArn := ""
	if psd != nil {
		if v := qStr(psd["authMethod"]); v != "" {
			authMethod = v
		}
		profileArn = qStr(psd["profileArn"])
	}
	baseHeaders := map[string]string{
		"Authorization": "Bearer " + token,
		"Accept":        "application/json",
	}
	if authMethod == "api_key" {
		baseHeaders["tokentype"] = "API_KEY"
	}
	if authMethod == "external_idp" {
		baseHeaders["TokenType"] = "EXTERNAL_IDP"
	}

	// Attempt 1: GET CodeWhisperer getUsageLimits.
	q := url.Values{}
	q.Set("isEmailRequired", "true")
	q.Set("origin", "AI_EDITOR")
	q.Set("resourceType", "AGENTIC_REQUEST")
	if r, err := quotaDo(ctx, "GET", kiroCWUsageURL+"?"+q.Encode(), withHeader(baseHeaders, "x-amz-user-agent", "aws-sdk-js/1.0.0 KiroIDE", "user-agent", "aws-sdk-js/1.0.0 KiroIDE"), ""); err == nil && r.status == http.StatusOK {
		if data, err := r.json(); err == nil {
			if quotas := parseKiroUsage(data); len(quotas) > 0 {
				return quotas, nil
			}
		}
	}
	// Attempt 2: POST GetUsageLimits (AmazonCodeWhispererService).
	body := map[string]any{"origin": "AI_EDITOR", "resourceType": "AGENTIC_REQUEST"}
	if profileArn != "" {
		body["profileArn"] = profileArn
	}
	payload, _ := json.Marshal(body)
	postHeaders := withHeader(baseHeaders, "Content-Type", "application/x-amz-json-1.0", "x-amz-target", "AmazonCodeWhispererService.GetUsageLimits")
	if r, err := quotaDo(ctx, "POST", kiroCWUsageURL, postHeaders, string(payload)); err == nil && r.status == http.StatusOK {
		if data, err := r.json(); err == nil {
			if quotas := parseKiroUsage(data); len(quotas) > 0 {
				return quotas, nil
			}
		}
	}
	// Attempt 3: GET Q host.
	q2 := url.Values{}
	q2.Set("origin", "AI_EDITOR")
	q2.Set("resourceType", "AGENTIC_REQUEST")
	if profileArn != "" {
		q2.Set("profileArn", profileArn)
	}
	if r, err := quotaDo(ctx, "GET", kiroQUsageURL+"?"+q2.Encode(), baseHeaders, ""); err == nil && r.status == http.StatusOK {
		if data, err := r.json(); err == nil {
			if quotas := parseKiroUsage(data); len(quotas) > 0 {
				return quotas, nil
			}
		}
	}
	return nil, fmt.Errorf("kiro quota API unavailable")
}

func withHeader(base map[string]string, kv ...string) map[string]string {
	out := make(map[string]string, len(base)+len(kv)/2)
	for k, v := range base {
		out[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i]] = kv[i+1]
	}
	return out
}

// ── Ollama Cloud ────────────────────────────────────────────────────────

func (h *RouterAPIHandler) probeOllamaQuota(ctx context.Context, apiKey string) ([]LiveModelQuotaItem, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("no ollama api key")
	}
	res, err := quotaDo(ctx, "GET", ollamaUsageURL, map[string]string{
		"Authorization": "Bearer " + apiKey,
		"Accept":        "application/json",
	}, "")
	if err != nil {
		return nil, err
	}
	if res.status != http.StatusOK {
		return nil, fmt.Errorf("ollama usage HTTP %d", res.status)
	}
	data, err := res.json()
	if err != nil {
		return nil, err
	}
	limits := qMap(data["limits"])
	if limits == nil {
		return nil, nil
	}
	windows := []struct{ key, label string }{{"session", "Session (5h)"}, {"weekly", "Weekly (7d)"}, {"monthly", "Monthly"}}
	var quotas []LiveModelQuotaItem
	for _, w := range windows {
		bucket := qMap(limits[w.key])
		if bucket == nil {
			continue
		}
		ratio, ok := qNum(bucket["usage"])
		if !ok {
			continue
		}
		if ratio < 0 {
			ratio = 0
		}
		if ratio > 1 {
			ratio = 1
		}
		quotas = append(quotas, quotaFromUsedPct(w.label, ratio*100, ""))
	}
	return quotas, nil
}

// ── Vercel AI Gateway ───────────────────────────────────────────────────

func (h *RouterAPIHandler) probeVercelQuota(ctx context.Context, apiKey string) ([]LiveModelQuotaItem, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("no vercel api key")
	}
	res, err := quotaDo(ctx, "GET", vercelCreditsURL, map[string]string{
		"Authorization": "Bearer " + apiKey,
		"Accept":        "application/json",
	}, "")
	if err != nil {
		return nil, err
	}
	if res.status != http.StatusOK {
		return nil, fmt.Errorf("vercel credits HTTP %d", res.status)
	}
	data, err := res.json()
	if err != nil {
		return nil, err
	}
	balance, _ := qNum(data["balance"])
	used, _ := qNum(data["total_used"])
	total := balance + used
	if total <= 0 {
		return nil, nil
	}
	return []LiveModelQuotaItem{
		newQuotaItem("Balance (USD)", int(math.Round(used)), int(math.Round(total)), balance/total*100, "", false),
	}, nil
}

// ── Command Code ────────────────────────────────────────────────────────

func (h *RouterAPIHandler) probeCommandCodeQuota(ctx context.Context, apiKey string) ([]LiveModelQuotaItem, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("no commandcode api key")
	}
	headers := map[string]string{
		"Authorization": "Bearer " + apiKey,
		"Accept":        "application/json",
	}
	whoamiRes, err := quotaDo(ctx, "GET", commandCodeBaseURL+"/alpha/whoami?limits=1", headers, "")
	if err != nil {
		return nil, err
	}
	if whoamiRes.status != http.StatusOK {
		return nil, fmt.Errorf("commandcode whoami HTTP %d", whoamiRes.status)
	}
	whoami, _ := whoamiRes.json()
	orgID := ""
	if whoami != nil {
		if org := qMap(whoami["org"]); org != nil {
			orgID = qStr(org["id"])
		}
	}
	creditsURL := commandCodeBaseURL + "/alpha/billing/credits"
	if orgID != "" {
		creditsURL += "?orgId=" + url.QueryEscape(orgID)
	}
	creditsRes, err := quotaDo(ctx, "GET", creditsURL, headers, "")
	if err != nil {
		return nil, err
	}
	if creditsRes.status != http.StatusOK {
		return nil, fmt.Errorf("commandcode credits HTTP %d", creditsRes.status)
	}
	creditsBody, _ := creditsRes.json()
	if creditsBody == nil {
		return nil, nil
	}

	var quotas []LiveModelQuotaItem
	if c := qMap(creditsBody["credits"]); c != nil {
		remaining := 0.0
		for _, k := range []string{"monthlyCredits", "purchasedCredits", "freeCredits"} {
			v, _ := qNum(c[k])
			remaining += v
		}
		quotas = append(quotas, newQuotaItem("Credits", 0, int(math.Round(remaining)), 100, "", remaining <= 0))
	}
	if wl := qMap(creditsBody["windowLimits"]); wl != nil {
		addWindow := func(label, key string) {
			win := qMap(wl[key])
			if win == nil {
				return
			}
			used, _ := qNum(win["used"])
			capTotal, _ := qNum(win["cap"])
			if capTotal <= 0 && used <= 0 {
				return
			}
			quotas = append(quotas, quotaFromCounts(label, used, capTotal, qTimeRFC(win["resetAt"])))
		}
		addWindow("Session (5h)", "fiveHour")
		addWindow("Weekly (7d)", "weekly")
	}
	return quotas, nil
}

// ── CodeBuddy (CN / Intl) ───────────────────────────────────────────────

func (h *RouterAPIHandler) probeCodeBuddyQuota(ctx context.Context, family, apiKey, accessToken string) ([]LiveModelQuotaItem, error) {
	token := firstNonEmpty(accessToken, apiKey)
	if token == "" {
		return nil, fmt.Errorf("no codebuddy token")
	}
	endpoint := codebuddyUsageURL[family]
	if endpoint == "" {
		return nil, fmt.Errorf("no codebuddy endpoint")
	}
	res, err := quotaDo(ctx, "POST", endpoint, map[string]string{
		"Authorization": "Bearer " + token,
		"Content-Type":  "application/json",
		"Accept":        "application/json",
	}, "{}")
	if err != nil {
		return nil, err
	}
	if res.status != http.StatusOK {
		return nil, fmt.Errorf("codebuddy quota HTTP %d", res.status)
	}
	payload, err := res.json()
	if err != nil {
		return nil, err
	}
	data := qMap(qAny(qMap(payload["data"]), "Response"))
	data = qMap(qAny(data, "Data"))
	if data == nil {
		return nil, nil
	}
	numAt := func(m map[string]any, keys ...string) float64 {
		for _, k := range keys {
			if v, ok := qNum(m[k]); ok {
				return v
			}
		}
		return 0
	}
	var quotas []LiveModelQuotaItem
	for i, raw := range qArr(data["Accounts"]) {
		acc := qMap(raw)
		if acc == nil {
			continue
		}
		name := fmt.Sprintf("Pack %d", i+1)
		if pkg := qStr(qAny(acc, "PackageName", "SubProductName")); pkg != "" {
			name = pkg
		}
		used := numAt(acc, "CycleCapacityUsedPrecise", "CycleCapacityUsed", "CapacityUsedPrecise", "CapacityUsed")
		total := numAt(acc, "CycleCapacitySizePrecise", "CycleCapacitySize", "CapacitySizePrecise", "CapacitySize")
		resetAt := qTimeRFC(qAny(acc, "CycleEndTime", "DeductionEndTime"))
		quotas = append(quotas, quotaFromCounts(name, used, total, resetAt))
	}
	return quotas, nil
}
