package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/urfave/cli/v2"

	"lamrouter/internal/mitm"
)

func resolveDataDir() string {
	d := os.Getenv("DATA_DIR")
	if d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".lam-router"
	}
	return home + "/.lam-router"
}

func mitmEnable(_ *cli.Context) error {
	dataDir := resolveDataDir()
	mgr := mitm.NewManager(dataDir)
	if err := mgr.Enable(); err != nil {
		return fmt.Errorf("MITM enable failed: %w", err)
	}
	fmt.Println("MITM proxy enabled. Intercepted traffic on :443 → lamrouter proxy.")
	return nil
}

func mitmDisable(_ *cli.Context) error {
	dataDir := resolveDataDir()
	mgr := mitm.NewManager(dataDir)
	if err := mgr.Disable(); err != nil {
		return fmt.Errorf("MITM disable failed: %w", err)
	}
	fmt.Println("MITM proxy disabled.")
	return nil
}

// cmdWebLogin asks a running router to open a browser, harvest a web-cookie
// session, and store it as a connection. The router owns the browser and the
// database, so the CLI only needs the local admin token.
func cmdWebLogin(c *cli.Context) error {
	// urfave/cli only parses flags that come before the positional argument. A
	// trailing "--timeout" is silently ignored, which sends someone hunting for a
	// bug in the login flow instead of in their command line.
	for _, arg := range c.Args().Slice() {
		if strings.HasPrefix(arg, "-") {
			return fmt.Errorf("put flags before the provider name, for example: lam-router web-login --timeout 5m %s", c.Args().First())
		}
	}

	provider := c.Args().First()
	if provider == "" {
		provider = "deepseek-web"
	}

	baseURL := strings.TrimRight(c.String("base-url"), "/")
	if baseURL == "" {
		baseURL = "http://127.0.0.1:9898"
	}

	token := strings.TrimSpace(os.Getenv("LAMROUTER_ADMIN_TOKEN"))
	if token == "" {
		raw, err := os.ReadFile(resolveDataDir() + "/jwt-secret")
		if err != nil {
			return fmt.Errorf("no admin token: set LAMROUTER_ADMIN_TOKEN or make sure the router has created %s/jwt-secret", resolveDataDir())
		}
		token = strings.TrimSpace(string(raw))
	}

	payload, _ := json.Marshal(map[string]any{
		"provider":       provider,
		"timeoutSeconds": int(c.Duration("timeout").Seconds()),
	})

	req, err := http.NewRequest(http.MethodPost, baseURL+"/v1/providers/web-login", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Admin-Token", token)

	fmt.Printf("Opening a browser to sign in to %s. Finish the sign-in there; this waits up to %s.\n", provider, c.Duration("timeout"))
	client := &http.Client{Timeout: c.Duration("timeout") + 60*time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("call the local router at %s: %w", baseURL, err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("login failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var out struct {
		Connection        string `json:"connection"`
		CredentialPreview string `json:"credentialPreview"`
		CredentialLength  int    `json:"credentialLength"`
		Warning           string `json:"warning"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		fmt.Println(string(body))
		return nil
	}
	fmt.Printf("Stored connection %s (credential %s, %d chars).\n", out.Connection, out.CredentialPreview, out.CredentialLength)
	if out.Warning != "" {
		fmt.Println("Note:", out.Warning)
	}
	return nil
}

func mitmStatus(_ *cli.Context) error {
	dataDir := resolveDataDir()
	mgr := mitm.NewManager(dataDir)
	status := mgr.Status()
	fmt.Printf("Running: %v\n", status["running"])
	fmt.Printf("CA installed: %v\n", status["ca_installed"])
	fmt.Printf("MITM dir: %v\n", status["mitm_dir"])
	return nil
}
