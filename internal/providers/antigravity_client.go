package providers

import (
	"os"
	"runtime"
	"strings"
)

// The CloudCode backend gates requests on the client version embedded in the
// Antigravity User-Agent. A retired version answers every agent request with
// "This version of Antigravity is no longer supported" and serves a trimmed
// model catalog, so this token must track the current desktop/CLI release.
//
// 5.0.4 is the hub identity verified against
// POST /v1internal:fetchAvailableModels: it returns the full catalog including
// the Gemini 4 family. The bare "antigravity/<version>" form stops at 17 models,
// so the "hub/" flavor is part of the identity, not decoration.
const defaultAntigravityClientVersion = "5.0.4"

// AntigravityClientVersion returns the version token sent in the User-Agent.
// ANTIGRAVITY_CLIENT_VERSION overrides it without a rebuild when Google retires
// this version, so an outage does not need a new binary.
func AntigravityClientVersion() string {
	if v := strings.TrimSpace(os.Getenv("ANTIGRAVITY_CLIENT_VERSION")); v != "" {
		return v
	}
	return defaultAntigravityClientVersion
}

// AntigravityUserAgent builds the identity string used for every CloudCode RPC:
// inference (streamGenerateContent), quota, and model discovery. All three must
// present the same identity, otherwise the backend answers each with a
// different catalog.
func AntigravityUserAgent() string {
	return "antigravity/hub/" + AntigravityClientVersion() + " " + runtime.GOOS + "/" + runtime.GOARCH
}

// AntigravityGoogAPIClient is the companion header the backend expects next to
// the User-Agent.
const AntigravityGoogAPIClient = "gl-node/22.0.0 grpc-web/1.0.0"
