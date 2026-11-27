package providers

// Providers ported from 9router upstream (open-sse/providers/registry, v0.5.123).
//
// Each entry maps 1:1 to a registry file of the same id, so the port can be
// re-diffed when upstream moves. Only providers whose wire shape matches a
// transport this repo already speaks are registered here: an OpenAI-compatible
// chat/completions endpoint, the OpenAI media shapes, or a single-shot search
// endpoint. Anything needing a new executor (AWS SigV4, the MiniMax lease
// socket, the System One protocol, image submit+poll) is deliberately absent
// rather than registered half-wired.
//
// deepseek-web is the exception: it is registered here with its own executor in
// internal/proxy/executor/deepseekweb.go, because it is the first browser-cookie
// transport ported from upstream.
//
// The map is merged in init() instead of being inlined into KnownProviders so a
// future upstream diff touches exactly one file.

var portedProviderConfigs = map[string]ProviderConfig{
	"agnes": {
		BaseURL:    "https://apihub.agnes-ai.com/v1/chat/completions",
		AuthHeader: "Authorization",
		AuthScheme: "bearer",
	},
	"atria": {
		BaseURL:    "https://api.atria-asi.ai/v1/chat/completions",
		AuthHeader: "Authorization",
		AuthScheme: "bearer",
	},
	"bai": {
		BaseURL:    "https://api.b.ai/v1/chat/completions",
		AuthHeader: "Authorization",
		AuthScheme: "bearer",
	},
	"dahl": {
		BaseURL:    "https://inference.dahl.global/v1/chat/completions",
		AuthHeader: "Authorization",
		AuthScheme: "bearer",
	},
	// Cookie transport. The BaseURL is the web client's completion endpoint and
	// is not OpenAI-compatible; ForwardDeepSeekWeb ignores it in favour of the
	// host constant, so it exists mainly so the provider resolves a config.
	"deepseek-web": {
		BaseURL:    "https://chat.deepseek.com/api/v0/chat/completion",
		AuthHeader: "Authorization",
		AuthScheme: "bearer",
	},
	"perplexity-web": {
		BaseURL:    "https://www.perplexity.ai/rest/sse/perplexity_ask",
		AuthHeader: "Cookie",
		AuthScheme: "raw",
	},
	"uc-web": {
		BaseURL:    "https://internal.chatuncensored.ai",
		AuthHeader: "Cookie",
		AuthScheme: "raw",
	},
	// Browser-driven transports. The BaseURL is the page the executor opens,
	// not an API endpoint; ForwardGrokWeb/ForwardGeminiWeb do their own
	// navigation, so this value only documents the target for the dashboard.
	"gemini-web": {
		BaseURL:    "https://gemini.google.com/app",
		AuthHeader: "Cookie",
		AuthScheme: "raw",
	},
	"muse-web": {
		BaseURL:    "https://muse.ai/thread/new",
		AuthHeader: "Cookie",
		AuthScheme: "raw",
	},
	"deeprelay": {
		BaseURL:    "https://api.deeprelay.ai/v1/chat/completions",
		AuthHeader: "Authorization",
		AuthScheme: "bearer",
	},
	"muse": {
		BaseURL:    "https://api.meta.ai/v1/chat/completions",
		AuthHeader: "Authorization",
		AuthScheme: "bearer",
	},
	"nous": {
		BaseURL:    "https://inference-api.nousresearch.com/v1/chat/completions",
		AuthHeader: "Authorization",
		AuthScheme: "bearer",
	},
	"opencode-zen": {
		BaseURL:    "https://opencode.ai/zen/v1/chat/completions",
		AuthHeader: "Authorization",
		AuthScheme: "bearer",
	},
	"opendesign-go": {
		BaseURL:    "https://amr-link.open-design.ai/v1/chat/completions",
		AuthHeader: "Authorization",
		AuthScheme: "bearer",
	},
	"qwencloud": {
		BaseURL:    "https://token-plan.maas.qwencloudapi.com/compatible-mode/v1/chat/completions",
		AuthHeader: "Authorization",
		AuthScheme: "bearer",
	},
	"runcrate": {
		BaseURL:    "https://api.runcrate.ai/v1/chat/completions",
		AuthHeader: "Authorization",
		AuthScheme: "bearer",
	},
	"sensenova": {
		BaseURL:    "https://token.sensenova.cn/v1/chat/completions",
		AuthHeader: "Authorization",
		AuthScheme: "bearer",
		ImageURL:   "https://token.sensenova.cn/v1/images/generations",
	},
	"sensenova-intl": {
		BaseURL:    "https://token.sensenova.ai/v1/chat/completions",
		AuthHeader: "Authorization",
		AuthScheme: "bearer",
		ImageURL:   "https://token.sensenova.ai/v1/images/generations",
	},
	"synthetic": {
		BaseURL:    "https://api.synthetic.new/openai/v1/chat/completions",
		AuthHeader: "Authorization",
		AuthScheme: "bearer",
	},
	"tokenharbor": {
		BaseURL:    "https://tokenharbor.ai/v1/chat/completions",
		AuthHeader: "Authorization",
		AuthScheme: "bearer",
	},
	"selfhosted-tts": {
		BaseURL:    "http://localhost:8880",
		AuthHeader: "Authorization",
		AuthScheme: "bearer",
		TTSURL:     "http://localhost:8880/v1/audio/speech",
	},
	"selfhosted-stt": {
		BaseURL:    "http://localhost:8080",
		AuthHeader: "Authorization",
		AuthScheme: "bearer",
		STTURL:     "http://localhost:8080/v1/audio/transcriptions",
	},
	"selfhosted-embedding": {
		BaseURL:    "http://localhost:8080/v1/embeddings",
		AuthHeader: "Authorization",
		AuthScheme: "bearer",
	},
	"ollama-search": {
		BaseURL:    "https://ollama.com/api/web_search",
		AuthHeader: "Authorization",
		AuthScheme: "bearer",
		SearchURL:  "https://ollama.com/api/web_search",
	},
	"tinyfish": {
		BaseURL:    "https://api.search.tinyfish.ai",
		AuthHeader: "x-api-key",
		AuthScheme: "raw",
		SearchURL:  "https://api.search.tinyfish.ai",
		FetchURL:   "https://api.fetch.tinyfish.ai",
	},
	"xquik": {
		BaseURL:    "https://xquik.com/api/v1/x/tweets/search",
		AuthHeader: "x-api-key",
		AuthScheme: "raw",
		SearchURL:  "https://xquik.com/api/v1/x/tweets/search",
	},
}

// portedProviderAliases are the short names upstream also accepts.
var portedProviderAliases = map[string]string{
	"qc":         "qwencloud",
	"qctp":       "qwencloud",
	"qwen-cloud": "qwencloud",
	"ocz":        "opencode-zen",
	"b-ai":       "bai",
	"pw":         "perplexity-web",
	"uc":         "uc-web",
}

func init() {
	for id, cfg := range portedProviderConfigs {
		// A repo-local definition always wins: the port must never shadow a
		// provider whose behaviour was tuned here (base URL overrides, defaults).
		if _, exists := KnownProviders[id]; !exists {
			KnownProviders[id] = cfg
		}
	}
	for alias, id := range portedProviderAliases {
		if _, exists := ProviderAliasMap[alias]; !exists {
			ProviderAliasMap[alias] = id
		}
	}
}
