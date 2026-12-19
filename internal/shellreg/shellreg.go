package shellreg

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// Gateway shell-manifest keepalive (issue #26, PRD §5.2): registers the
// fusion-ops manifest (id "fusion-ops", matching the live gateway entry)
// and keeps it alive with periodic heartbeats so the gateway staleness
// sweep never greys the module out of the shell menu.
//
// Key flow mirrors fusion-agent-studio shell_registry.py (#436 K4): the
// first registration authenticates with the gateway admin key
// (FUSION_OPS_SHELL_ADMIN_KEY); the gateway issues an fm- service key in
// the response (raw_key), which is persisted 0600 and used for all later
// heartbeats. A 403/404 heartbeat falls back to re-registration (self-heal
// loop, gateway #369/#493).

const (
	defaultGatewayURL = "http://127.0.0.1:11432"
	defaultUpstream   = "http://127.0.0.1:11400"
	moduleID          = "fusion-ops"
	interval          = 15 * time.Second
	timeout           = 5 * time.Second
)

// Config is resolved from env; both gateway URL and admin key must be set
// for registration to run (missing env = feature disabled, never fatal).
type Config struct {
	GatewayURL string
	AdminKey   string
	Upstream   string
	KeyFile    string
}

// FromEnv builds the config. KeyFile defaults to ~/.fusion-ops/web_module_key
// (VPS: /root/.fusion-ops/web_module_key) unless overridden.
func FromEnv() Config {
	gateway := os.Getenv("FUSION_OPS_SHELL_GATEWAY_URL")
	if gateway == "" {
		gateway = defaultGatewayURL
	}
	upstream := os.Getenv("FUSION_OPS_SHELL_UPSTREAM")
	if upstream == "" {
		upstream = defaultUpstream
	}
	keyFile := os.Getenv("FUSION_OPS_SHELL_KEY_FILE")
	if keyFile == "" {
		home, err := os.UserHomeDir()
		if err == nil {
			keyFile = filepath.Join(home, ".fusion-ops", "web_module_key")
		}
	}
	return Config{
		GatewayURL: gateway,
		AdminKey:   os.Getenv("FUSION_OPS_SHELL_ADMIN_KEY"),
		Upstream:   upstream,
		KeyFile:    keyFile,
	}
}

// Enabled reports whether the keepalive loop should run.
func (c Config) Enabled() bool { return c.AdminKey != "" && c.KeyFile != "" }

func manifestPayload(upstream string) map[string]any {
	return map[string]any{
		"id":       moduleID,
		"title":    "Ops Reports",
		"title_en": "Ops Reports",
		"path":     "/ops",
		"entry":    "/shell/fusion-ops/",
		"health":   "/healthz",
		"upstream": upstream,
		"category": "governance",
		"devices":  []string{"desktop"},
	}
}

// Loop runs until ctx is done: heartbeat every interval, re-register on
// auth failures. Registration is optional infrastructure — every error is
// logged and retried, never crashes the server.
func Loop(ctx context.Context, cfg Config) {
	if !cfg.Enabled() {
		slog.Info("shell keepalive disabled (FUSION_OPS_SHELL_ADMIN_KEY or key file unset)")
		return
	}
	client := &http.Client{Timeout: timeout}
	for {
		tick(ctx, cfg, client)
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

func tick(ctx context.Context, cfg Config, client *http.Client) {
	key := readKeyFile(cfg.KeyFile)
	if key != "" {
		code := post(ctx, client, cfg.GatewayURL+"/api/v1/shell/manifests/"+moduleID+"/heartbeat", nil, key)
		if code == http.StatusOK {
			return
		}
		if code == http.StatusForbidden || code == http.StatusNotFound {
			// Issue #39: a stale fm- key (e.g. gateway-side registry rebuilt)
			// previously looped 403 -> admin re-register -> rotation
			// suppressed (gateway #468) forever. Rotate explicitly instead:
			// the admin-plane rotate endpoint always returns a fresh
			// plaintext, which heals the credential in one pass.
			slog.Warn("shell heartbeat rejected, rotating service key", "status", code)
			rotate(ctx, cfg, client)
			return
		}
		slog.Warn("shell heartbeat failed, re-registering", "status", code)
	}
	register(ctx, cfg, client)
}

// rotate calls the admin-plane key rotation endpoint (gateway #261 K1) and
// persists the returned plaintext. On failure it falls back to a plain
// re-register so a gateway without the rotate route still self-heals via
// the legacy path.
func rotate(ctx context.Context, cfg Config, client *http.Client) {
	resp, err := postBody(ctx, client, cfg.GatewayURL+"/api/v1/shell/manifests/"+moduleID+"/key/rotate", nil, cfg.AdminKey)
	if err != nil {
		slog.Error("shell service key rotation failed", "error", err)
		register(ctx, cfg, client)
		return
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		slog.Error("shell service key rotation rejected, re-registering", "status", resp.StatusCode, "body", truncate(raw))
		register(ctx, cfg, client)
		return
	}
	issued := extractKey(raw)
	if issued == "" {
		slog.Error("shell service key rotation returned no plaintext, re-registering")
		register(ctx, cfg, client)
		return
	}
	if err := writeKeyFile(cfg.KeyFile, issued); err != nil {
		slog.Error("shell module key persist failed", "error", err)
		return
	}
	code := post(ctx, client, cfg.GatewayURL+"/api/v1/shell/manifests/"+moduleID+"/heartbeat", nil, issued)
	slog.Info("shell service key rotated", "id", moduleID, "heartbeat_status", code)
}

func register(ctx context.Context, cfg Config, client *http.Client) {
	body, _ := json.Marshal(manifestPayload(cfg.Upstream))
	resp, err := postBody(ctx, client, cfg.GatewayURL+"/api/v1/shell/manifests", body, cfg.AdminKey)
	if err != nil {
		slog.Error("shell manifest registration failed", "error", err)
		return
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		slog.Error("shell manifest registration rejected", "status", resp.StatusCode, "body", truncate(raw))
		return
	}
	if issued := extractKey(raw); issued != "" {
		if err := writeKeyFile(cfg.KeyFile, issued); err != nil {
			slog.Error("shell module key persist failed", "error", err)
		}
	}
	slog.Info("shell manifest registered", "id", moduleID, "gateway", cfg.GatewayURL)
}

// post sends a JSON heartbeat; only the status code matters.
func post(ctx context.Context, client *http.Client, url string, body []byte, key string) int {
	resp, err := postBody(ctx, client, url, body, key)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	return resp.StatusCode
}

func postBody(ctx context.Context, client *http.Client, url string, body []byte, key string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	return client.Do(req)
}

// extractKey pulls the gateway-issued plaintext (writeShellKeyResponse:
// top-level raw_key, or the same field nested in data).
func extractKey(raw []byte) string {
	var top map[string]any
	if err := json.Unmarshal(raw, &top); err != nil {
		return ""
	}
	if v, ok := top["raw_key"].(string); ok && v != "" {
		return v
	}
	if data, ok := top["data"].(map[string]any); ok {
		if v, ok := data["raw_key"].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

func readKeyFile(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(bytes.TrimSpace(raw))
}

func writeKeyFile(path, key string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(key+"\n"), 0o600); err != nil {
		return fmt.Errorf("write module key: %w", err)
	}
	slog.Info("shell module key persisted", "path", path)
	return nil
}

func truncate(raw []byte) string {
	if len(raw) > 256 {
		return string(raw[:256])
	}
	return string(raw)
}
