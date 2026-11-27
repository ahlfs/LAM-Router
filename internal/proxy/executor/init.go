package executor

// RegisterAll registers all known executor factories.
// Called once at init or server startup.
func RegisterAll() {
	Register("openai", func() Executor { return ForwardOpenAI })
	Register("anthropic", func() Executor { return ForwardOpenAI })
	Register("deepseek", func() Executor { return ForwardOpenAI })
	Register("groq", func() Executor { return ForwardOpenAI })
	Register("nvidia", func() Executor { return ForwardOpenAI })
	Register("openrouter", func() Executor { return ForwardOpenAI })
	Register("cerebras", func() Executor { return ForwardOpenAI })
	Register("together", func() Executor { return ForwardOpenAI })
	Register("fireworks", func() Executor { return ForwardOpenAI })
	Register("opencode", func() Executor { return ForwardOpencode })
	Register("gemini", func() Executor { return ForwardOpenAI })
	Register("github", func() Executor { return ForwardOpenAI })
	Register("mistral", func() Executor { return ForwardOpenAI })
	Register("perplexity", func() Executor { return ForwardOpenAI })
	Register("xai", func() Executor { return ForwardOpenAI })
	Register("cohere", func() Executor { return ForwardOpenAI })
	Register("ollama", func() Executor { return ForwardOpenAI })
	Register("siliconflow", func() Executor { return ForwardOpenAI })
	Register("cloudflare-ai", func() Executor { return ForwardOpenAI })
	Register("blackbox", func() Executor { return ForwardOpenAI })
	Register("featherless", func() Executor { return ForwardOpenAI })
	Register("hyperbolic", func() Executor { return ForwardOpenAI })
	Register("kilocode", func() Executor { return ForwardOpenAI })
	Register("nanobanana", func() Executor { return ForwardOpenAI })
	Register("opencode-go", func() Executor { return ForwardOpencodeGo })
	Register("venice", func() Executor { return ForwardOpenAI })
	Register("vercel-ai-gateway", func() Executor { return ForwardOpenAI })
	Register("volcengine-ark", func() Executor { return ForwardOpenAI })
	Register("xiaomi-mimo", func() Executor { return ForwardOpenAI })
	Register("xiaomi-tokenplan", func() Executor { return ForwardOpenAI })
	Register("chutes", func() Executor { return ForwardOpenAI })
	Register("cline", func() Executor { return ForwardOpenAI })
	Register("alicode", func() Executor { return ForwardOpenAI })
	Register("alicode-intl", func() Executor { return ForwardOpenAI })
	Register("byteplus", func() Executor { return ForwardOpenAI })
	Register("codebuddy-cn", func() Executor { return ForwardCodebuddyCN })
	Register("codebuddy-intl", func() Executor { return ForwardCodebuddyCN })
	Register("gitlab", func() Executor { return ForwardOpenAI })
	Register("glm-cn", func() Executor { return ForwardOpenAI })
	Register("glm", func() Executor { return ForwardOpenAI })
	Register("nebius", func() Executor { return ForwardOpenAI })
	Register("minimax", func() Executor { return ForwardOpenAI })
	Register("kimi", func() Executor { return ForwardOpenAI })
	Register("clinepass", func() Executor { return ForwardOpenAI })
	Register("ollama-local", func() Executor { return ForwardOpenAI })
	Register("minimax-cn", func() Executor { return ForwardOpenAI })
	Register("kimi-coding", func() Executor { return ForwardOpenAI })
	Register("claude", func() Executor { return ForwardOpenAI })
	Register("perplexity-agent", func() Executor { return ForwardCodex })
	Register("codex", func() Executor { return ForwardCodex })
	Register("grok-cli", func() Executor { return ForwardGrokCLI })
	Register("iflow", func() Executor { return ForwardIflow })
	Register("kimchi", func() Executor { return ForwardKimchi })
	Register("kiro", func() Executor { return ForwardKiro })
	Register("azure", func() Executor { return ForwardAzure })
	Register("commandcode", func() Executor { return ForwardCommandcode })
	Register("qoder", func() Executor { return ForwardQoder })
	Register("alims-intl", func() Executor { return ForwardOpenAI })
	Register("api-airforce", func() Executor { return ForwardOpenAI })
	Register("baidu", func() Executor { return ForwardOpenAI })
	Register("bazaarlink", func() Executor { return ForwardOpenAI })
	Register("bluesminds", func() Executor { return ForwardOpenAI })
	Register("devin-cli", func() Executor { return ForwardOpenAI })
	Register("kilo-gateway", func() Executor { return ForwardOpenAI })
	Register("llm7", func() Executor { return ForwardOpenAI })
	Register("morph", func() Executor { return ForwardOpenAI })
	Register("poolside", func() Executor { return ForwardOpenAI })
	Register("sambanova", func() Executor { return ForwardOpenAI })
	Register("tencent", func() Executor { return ForwardOpenAI })
	Register("tokenrouter", func() Executor { return ForwardOpenAI })
	Register("trae", func() Executor { return ForwardTrae })
	Register("windsurf", func() Executor { return ForwardWindsurf })
	Register("zed", func() Executor { return ForwardOpenAI })
	// Browser-cookie transport: chat.deepseek.com's private web API. Auth is the
	// account userToken, completion is PoW-gated, and the response is DeepSeek's
	// own SSE dialect rather than OpenAI chunks.
	Register("deepseek-web", func() Executor { return ForwardDeepSeekWeb })
	// Browser-cookie transport: perplexity.ai's internal SSE endpoint. Auth is
	// the session cookie; tool calls are prompt-emulated only.
	Register("perplexity-web", func() Executor { return ForwardPerplexityWeb })
	// Browser-cookie transport: uncensored.com. Generation only, so chat
	// requests are redirected to the media endpoints instead of forwarded.
	Register("uc-web", func() Executor { return ForwardUCWeb })
	// Browser-cookie transport: grok.com's private web API. Auth is the `sso`
	// session cookie, replies are NDJSON events, and Imagine shares the same
	// endpoint with a different payload.
	Register("grok-web", func() Executor { return ForwardGrokWeb })
	// Browser-cookie transport: gemini.google.com has no postable endpoint at
	// all, so this one drives a real headless browser.
	Register("gemini-web", func() Executor { return ForwardGeminiWeb })
	// Browser-cookie transport: muse.ai's Hatch agent. Session cookies rotate
	// over plain HTTP, then the turn is typed into a real page.
	Register("muse-web", func() Executor { return ForwardMuseWeb })
}
