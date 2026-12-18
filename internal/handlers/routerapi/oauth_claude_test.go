package routerapi

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// seedClaudeOAuthSession stores the PKCE session the authorize step would have
// written, so the callback handler can find it by state.
func seedClaudeOAuthSession(t *testing.T, dbConn *sql.DB, state string) {
	t.Helper()
	if _, err := dbConn.Exec(
		`INSERT INTO oauth_sessions (state, code_verifier, client_id, redirect_uri, provider, created_at)
		 VALUES (?, 'verifier-1', '9d1c250a-e61b-44d9-88ed-5944d1962f5e', 'https://platform.claude.com/oauth/code/callback', 'claude', ?)`,
		state, time.Now().UnixMilli(),
	); err != nil {
		t.Fatalf("seed oauth session: %v", err)
	}
}

// stubClaudeTokenExchange points the token endpoint at a local server and
// reports what the exchange sent. The model-sync goroutine is disabled so the
// fake token never reaches the network.
func stubClaudeTokenExchange(t *testing.T, accessToken, refreshToken string) *url.Values {
	t.Helper()
	var form url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		form = r.PostForm
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"`+accessToken+`","refresh_token":"`+refreshToken+`","expires_in":28800,"scope":"user:inference"}`)
	}))
	t.Cleanup(srv.Close)

	oldURL := claudeOAuthTokenURL
	claudeOAuthTokenURL = srv.URL
	t.Cleanup(func() { claudeOAuthTokenURL = oldURL })

	oldScan := scanAfterOAuth
	scanAfterOAuth = func(*RouterAPIHandler, string) {}
	t.Cleanup(func() { scanAfterOAuth = oldScan })

	return &form
}

// Claude shows the authorization code as "code#state" because the browser
// cannot reach the localhost callback. The paste must resolve the session and
// the exchange must forward state: Anthropic answers "Invalid request format"
// without it.
func TestHandleOAuthCallback_ClaudePastedCodeWithEmbeddedState(t *testing.T) {
	dbConn, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer dbConn.Close()
	if err := InitSchema(dbConn); err != nil {
		t.Fatalf("InitSchema: %v", err)
	}
	seedClaudeOAuthSession(t, dbConn, "st-claude-1")
	form := stubClaudeTokenExchange(t, "sk-ant-oat01-access", "rt-rotated")

	h := &RouterAPIHandler{db: dbConn}
	req := httptest.NewRequest(http.MethodPost, "/v1/auth/claude/callback", strings.NewReader(`{"code":"auth-code-123#st-claude-1"}`))
	rec := httptest.NewRecorder()
	h.HandleOAuthCallback(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if got := form.Get("code"); got != "auth-code-123" {
		t.Errorf("code must be split before the #, got %q", got)
	}
	if got := form.Get("state"); got != "st-claude-1" {
		t.Errorf("exchange must send state, got %q", got)
	}
	if got := form.Get("grant_type"); got != "authorization_code" {
		t.Errorf("expected authorization_code grant, got %q", got)
	}
	if got := form.Get("redirect_uri"); got != "https://platform.claude.com/oauth/code/callback" {
		t.Errorf("expected the session redirect_uri, got %q", got)
	}

	var provider, authType, data string
	if err := dbConn.QueryRow(`SELECT provider, authType, data FROM providerConnections WHERE provider = 'claude' LIMIT 1`).Scan(&provider, &authType, &data); err != nil {
		t.Fatalf("read saved connection: %v", err)
	}
	if authType != "oauth" {
		t.Errorf("expected authType oauth, got %q", authType)
	}

	var fields map[string]any
	if err := json.Unmarshal([]byte(data), &fields); err != nil {
		t.Fatalf("decode connection data: %v", err)
	}
	if fields["accessToken"] != "sk-ant-oat01-access" {
		t.Errorf("expected accessToken stored, got %v", fields["accessToken"])
	}
	if fields["refreshToken"] != "rt-rotated" {
		t.Errorf("expected refreshToken stored, got %v", fields["refreshToken"])
	}
	if _, ok := fields["expiresAt"]; !ok {
		t.Errorf("expected expiresAt stored so expiry checks work, got %v", fields)
	}
	// apiKey would win in extractAPIKey and mask every refreshed token.
	if _, ok := fields["apiKey"]; ok {
		t.Errorf("a Claude OAuth connection must not carry apiKey, got %v", fields)
	}
}

// A pasted full callback URL carries code and state in its query.
func TestHandleOAuthCallback_ClaudeCallbackURL(t *testing.T) {
	dbConn, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer dbConn.Close()
	if err := InitSchema(dbConn); err != nil {
		t.Fatalf("InitSchema: %v", err)
	}
	seedClaudeOAuthSession(t, dbConn, "st-claude-2")
	form := stubClaudeTokenExchange(t, "sk-ant-oat01-access-2", "rt-2")

	h := &RouterAPIHandler{db: dbConn}
	body := `{"callbackUrl":"http://localhost:1455/auth/claude/callback?code=auth-code-456&state=st-claude-2"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/auth/claude/callback", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.HandleOAuthCallback(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if form.Get("code") != "auth-code-456" || form.Get("state") != "st-claude-2" {
		t.Errorf("expected code and state from the callback URL, got code=%q state=%q", form.Get("code"), form.Get("state"))
	}
}

// The consent page prints the code as "code#state", not a redirect URL. The
// dashboard's single paste box sends it as callbackUrl, so the handler must
// accept that form too.
func TestHandleOAuthCallback_BareCodePastedInCallbackUrl(t *testing.T) {
	dbConn, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer dbConn.Close()
	if err := InitSchema(dbConn); err != nil {
		t.Fatalf("InitSchema: %v", err)
	}
	seedClaudeOAuthSession(t, dbConn, "st-claude-3")
	form := stubClaudeTokenExchange(t, "sk-ant-oat01-access-3", "rt-3")

	h := &RouterAPIHandler{db: dbConn}
	body := `{"callbackUrl":"auth-code-789#st-claude-3"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/auth/claude/callback", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.HandleOAuthCallback(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if form.Get("code") != "auth-code-789" || form.Get("state") != "st-claude-3" {
		t.Errorf("expected the bare code and its state to reach the exchange, got code=%q state=%q", form.Get("code"), form.Get("state"))
	}
}

// The authorize URL must ask for the code flow, like Claude Code does.
func TestGenerateOAuthSession_ClaudeAuthorizeURL(t *testing.T) {
	dbConn, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer dbConn.Close()
	if err := InitSchema(dbConn); err != nil {
		t.Fatalf("InitSchema: %v", err)
	}
	h := &RouterAPIHandler{db: dbConn}

	got, _, err := h.generateOAuthSession("claude")
	if err != nil {
		t.Fatalf("generateOAuthSession: %v", err)
	}
	for _, want := range []string{
		"https://claude.com/cai/oauth/authorize",
		"client_id=9d1c250a-e61b-44d9-88ed-5944d1962f5e",
		"code_challenge_method=S256",
		"redirect_uri=https%3A%2F%2Fplatform.claude.com%2Foauth%2Fcode%2Fcallback",
		"code=true",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("authorize URL missing %q: %s", want, got)
		}
	}
}
