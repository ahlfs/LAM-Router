package routerapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"testing"

	_ "modernc.org/sqlite"
)

// Manual end-to-end check against the real Claude OAuth quota endpoint.
// Skipped unless LR_LIVE_QUOTA is set, because it needs the local router
// database and network.
func TestLiveClaudeQuotaProbe(t *testing.T) {
	if os.Getenv("LR_LIVE_QUOTA") == "" {
		t.Skip("set LR_LIVE_QUOTA=1 to hit the real endpoint")
	}
	home, _ := os.UserHomeDir()
	dbConn, err := sql.Open("sqlite", "file:"+home+"/.lam-router/db/data.sqlite?mode=ro")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer dbConn.Close()

	var raw string
	err = dbConn.QueryRow(`SELECT data FROM providerConnections WHERE provider='claude' LIMIT 1`).Scan(&raw)
	if err != nil {
		t.Fatalf("read connection: %v", err)
	}
	var data struct {
		AccessToken string `json:"accessToken"`
	}
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		t.Fatalf("parse connection data: %v", err)
	}

	h := &RouterAPIHandler{}
	items, err := h.probeClaudeQuota(context.Background(), data.AccessToken, "")
	if err != nil {
		t.Fatalf("probe claude quota: %v", err)
	}
	if len(items) == 0 {
		t.Fatal("no quota rows returned")
	}
	for _, q := range items {
		t.Logf("%-30s pct=%3d status=%-9s reset=%q", q.Name, q.PercentageValue, q.Status, q.ResetIn)
	}
}
