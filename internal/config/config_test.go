package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadClientConfigEnvOnly(t *testing.T) {
	t.Setenv("AGENT_CLI_PROXY_CONFIG", "")
	t.Setenv("AGENT_CLI_PROXY_URL", "https://broker.example.ts.net/")
	t.Setenv("AGENT_CLI_PROXY_TOKEN", "secret-token")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	cfg, err := LoadClientConfig("")
	if err != nil {
		t.Fatalf("LoadClientConfig failed: %v", err)
	}
	if cfg.ServerURL != "https://broker.example.ts.net" {
		t.Fatalf("unexpected ServerURL: %q", cfg.ServerURL)
	}
	if cfg.AuthToken != "secret-token" {
		t.Fatalf("unexpected AuthToken: %q", cfg.AuthToken)
	}
	if cfg.MaxCacheTTL.Duration != 10*time.Minute {
		t.Fatalf("unexpected MaxCacheTTL: %v", cfg.MaxCacheTTL.Duration)
	}
}

func TestLoadServerConfigAndDuration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "server.json")
	content := `{
		"listen": "127.0.0.1:9999",
		"auth_tokens": ["tok1"],
		"providers": {
			"claude": {
				"type": "claude",
				"mode": "setup_token",
				"token": "sk-ant-oat01-test",
				"refresh_margin": "15m"
			}
		}
	}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadServerConfig(path)
	if err != nil {
		t.Fatalf("LoadServerConfig failed: %v", err)
	}
	if cfg.Listen != "127.0.0.1:9999" {
		t.Fatalf("unexpected listen: %q", cfg.Listen)
	}
	p := cfg.Providers["claude"]
	if p.RefreshMargin.Duration != 15*time.Minute {
		t.Fatalf("unexpected refresh_margin: %v", p.RefreshMargin.Duration)
	}
}

func TestLoadAdminClientConfigFallsBackToServerConfig(t *testing.T) {
	dir := t.TempDir()
	srvPath := filepath.Join(dir, "server.json")
	content := `{
		"listen": "0.0.0.0:8787",
		"auth_tokens": ["srv-secret"],
		"providers": {
			"claude": {"type": "claude", "mode": "setup_token", "token": "tok"}
		}
	}`
	if err := os.WriteFile(srvPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("AGENT_CLI_PROXY_URL", "")
	t.Setenv("AGENT_CLI_PROXY_TOKEN", "")
	t.Setenv("AGENT_CLI_PROXY_CONFIG", "")
	t.Setenv("AGENT_CLI_PROXY_SERVER_CONFIG", srvPath)
	t.Setenv("XDG_CONFIG_HOME", dir)

	cfg, err := LoadAdminClientConfig("", "")
	if err != nil {
		t.Fatalf("LoadAdminClientConfig failed: %v", err)
	}
	if cfg.ServerURL != "http://127.0.0.1:8787" {
		t.Fatalf("unexpected ServerURL: %q", cfg.ServerURL)
	}
	if cfg.AuthToken != "srv-secret" {
		t.Fatalf("unexpected AuthToken: %q", cfg.AuthToken)
	}
}
