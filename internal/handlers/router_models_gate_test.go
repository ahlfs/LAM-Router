package handlers

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"lamrouter/internal/db"
)

// newModelTestRouter mounts the routes the server uses for model discovery: the
// bare root paths and the /v1 mount, both of which serve the same handler.
func newModelTestRouter(t *testing.T, repo *db.Repo) http.Handler {
	t.Helper()
	r := chi.NewRouter()
	SetupRoutes(r, repo, nil)
	v1 := chi.NewRouter()
	SetupV1ProxyRoutes(v1, repo, nil)
	r.Mount("/v1", v1)
	return r
}

// ensureAuthTables creates the tables the auth middleware reads. The router test
// DB opens the real database but not every table the middleware touches.
func ensureAuthTables(t *testing.T, database *sql.DB) {
	t.Helper()
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS api_keys (
			id TEXT PRIMARY KEY,
			key TEXT NOT NULL,
			name TEXT,
			enabled INTEGER DEFAULT 1,
			rate_limit INTEGER,
			quota_limit INTEGER,
			usage_tokens INTEGER DEFAULT 0,
			credit_limit REAL,
			usage_cost REAL DEFAULT 0,
			allowed_models TEXT,
			created_at INTEGER
		)`,
		`CREATE TABLE IF NOT EXISTS admin_sessions (
			token_hash TEXT PRIMARY KEY,
			created_at INTEGER,
			expires_at INTEGER
		)`,
		`CREATE TABLE IF NOT EXISTS system_settings (
			key TEXT PRIMARY KEY,
			value TEXT
		)`,
	} {
		if _, err := database.Exec(stmt); err != nil {
			t.Fatalf("create auth table: %v", err)
		}
	}
}

func modelPaths() []string {
	return []string{
		"/models",
		"/models/info?id=kiro/claude-sonnet-4.6",
		"/models/image",
		"/v1/models",
		"/v1/models/info?id=kiro/claude-sonnet-4.6",
		"/v1/models/image",
	}
}

// The catalog is a provider surface, not a public directory: a keyless caller
// must not reach it while the gateway enforces API keys, on either mount.
func TestModelRoutesRefuseKeylessCallers(t *testing.T) {
	database, cleanup := setupTestDB(t)
	defer cleanup()
	repo := db.NewRepo(database)
	r := newModelTestRouter(t, repo)

	for _, path := range modelPaths() {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s without a key: expected 401, got %d (%s)", path, rec.Code, rec.Body.String())
		}
	}
}

// The dashboard lists models from the browser, authenticated by its admin
// session cookie rather than an API key. Gating the route must not lock it out.
func TestModelRoutesAdmitDashboardSession(t *testing.T) {
	database, cleanup := setupTestDB(t)
	defer cleanup()
	repo := db.NewRepo(database)
	ensureAuthTables(t, database)

	const token = "dashboard-session-token"
	sum := sha256.Sum256([]byte(token))
	expires := time.Now().Add(time.Hour).UnixMilli()
	if _, err := database.Exec(
		`INSERT INTO admin_sessions (token_hash, created_at, expires_at) VALUES (?, ?, ?)`,
		hex.EncodeToString(sum[:]), time.Now().UnixMilli(), expires,
	); err != nil {
		t.Fatalf("seed admin session: %v", err)
	}

	r := newModelTestRouter(t, repo)

	for _, path := range []string{"/v1/models", "/models"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(&http.Cookie{Name: "lamrouter_admin_session", Value: token})
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Errorf("%s with an admin session: expected 200, got %d (%s)", path, rec.Code, rec.Body.String())
		}
	}
}

// An operator who turns API key enforcement off keeps a keyless catalog: open
// access mode is a deliberate setting, not something the model routes may
// override.
func TestModelRoutesStayOpenInOpenAccessMode(t *testing.T) {
	database, cleanup := setupTestDB(t)
	defer cleanup()
	repo := db.NewRepo(database)
	ensureAuthTables(t, database)

	if _, err := database.Exec(`INSERT INTO system_settings (key, value) VALUES ('require_api_key', 'false')`); err != nil {
		t.Fatalf("seed setting: %v", err)
	}

	r := newModelTestRouter(t, repo)
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("/v1/models in open access mode: expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
}
