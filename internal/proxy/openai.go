package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"lamrouter/internal/providers"
)

// ForwardOpenAI sends an OpenAI-format request to the provider endpoint.
func ForwardOpenAI(ctx context.Context, client *http.Client, cfg *providers.ProviderConfig, apiKey string, body []byte, isStream bool) (*http.Response, error) {
	headers := map[string]string{}
	if !cfg.NoAuth {
		switch cfg.AuthScheme {
		case "bearer":
			headers[cfg.AuthHeader] = "Bearer " + apiKey
		case "raw":
			headers[cfg.AuthHeader] = apiKey
		default:
			headers["Authorization"] = "Bearer " + apiKey
		}
	}
	for k, v := range cfg.StaticHeaders {
		headers[k] = v
	}
	if isStream {
		headers["Accept"] = "text/event-stream"
	}
	// Normalise the path without touching a query string such as "?beta=true":
	// Claude OAuth endpoints carry one, and appending a path after it would
	// produce "…/messages?beta=true/v1/chat/completions".
	url := cfg.BaseURL
	path, query := url, ""
	if i := strings.Index(url, "?"); i >= 0 {
		path, query = url[:i], url[i:]
	}
	if !strings.HasSuffix(path, "/chat/completions") && !strings.HasSuffix(path, "/messages") && !strings.HasSuffix(path, "/responses") && !strings.HasSuffix(path, "/embeddings") && !strings.HasSuffix(path, "/images/generations") {
		if strings.HasSuffix(path, "/v1") || strings.HasSuffix(path, "/v1/") {
			path = strings.TrimRight(path, "/") + "/chat/completions"
		} else if !strings.Contains(path, "/chat") {
			path = strings.TrimRight(path, "/") + "/v1/chat/completions"
		}
	}
	url = path + query

	resp, err := DoRequest(ctx, client, "POST", url, headers, body)
	if err != nil {
		return nil, fmt.Errorf("forward to %s: %w", url, err)
	}
	return resp, nil
}

// ReadBody reads and returns the response body (capped to prevent
// unbounded memory use), closing it.
func ReadBody(resp *http.Response) ([]byte, error) {
	defer resp.Body.Close()
	return io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
}

// UpstreamBody reads the body and wraps non-200 as UpstreamError.
func UpstreamBody(resp *http.Response) ([]byte, error) {
	body, err := ReadBody(resp)
	if err != nil {
		return nil, fmt.Errorf("read upstream body: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &UpstreamError{StatusCode: resp.StatusCode, Body: body}
	}
	return body, nil
}

// BuildURL joins a base URL with a path segment.
func BuildURL(base, path string) string {
	if base == "" {
		return path
	}
	if path == "" {
		return base
	}
	return fmt.Sprintf("%s/%s", base, path)
}
