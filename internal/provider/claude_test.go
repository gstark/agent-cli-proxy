package provider

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/agent-cli-proxy/agent-cli-proxy/internal/config"
)

func TestClaudeSetupTokenLease(t *testing.T) {
	dir := t.TempDir()
	tokFile := filepath.Join(dir, "claude.token")
	if err := os.WriteFile(tokFile, []byte("sk-ant-oat01-example\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	p, err := NewClaude("claude", config.ProviderConfig{
		Mode:      "setup_token",
		TokenFile: tokFile,
	})
	if err != nil {
		t.Fatal(err)
	}

	l, err := p.Lease(context.Background(), false)
	if err != nil {
		t.Fatalf("Lease failed: %v", err)
	}
	if l.Env["CLAUDE_CODE_OAUTH_TOKEN"] != "sk-ant-oat01-example" {
		t.Fatalf("unexpected token: %q", l.Env["CLAUDE_CODE_OAUTH_TOKEN"])
	}
	if len(l.UnsetEnv) != 1 || l.UnsetEnv[0] != "ANTHROPIC_API_KEY" {
		t.Fatalf("expected ANTHROPIC_API_KEY in UnsetEnv, got %v", l.UnsetEnv)
	}
}

func TestClaudeCredentialsFileAndRefresh(t *testing.T) {
	dir := t.TempDir()
	credsPath := filepath.Join(dir, ".credentials.json")

	now := time.Date(2026, 12, 11, 22, 0, 0, 0, time.UTC)
	expSoon := now.Add(2 * time.Minute).UnixMilli()
	expLater := now.Add(4 * time.Hour).UnixMilli()

	writeCreds := func(tok string, expMs int64) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{
			"claudeAiOauth": map[string]any{
				"accessToken":  tok,
				"refreshToken": "MUST-NEVER-LEAK",
				"expiresAt":    expMs,
			},
		})
		if err := os.WriteFile(credsPath, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeCreds("old-access-token", expSoon)

	// Fake refresh script updates the credentials file with a fresh accessToken.
	script := filepath.Join(dir, "refresh.sh")
	scriptBody := "#!/bin/sh\n" +
		`printf '{"claudeAiOauth":{"accessToken":"fresh-access-token","refreshToken":"NEW-SECRET","expiresAt":` +
		jsonNumber(expLater) + `}}' > "` + credsPath + "\"\n"
	if err := os.WriteFile(script, []byte(scriptBody), 0o700); err != nil {
		t.Fatal(err)
	}

	p, err := NewClaude("claude", config.ProviderConfig{
		Mode:            "credentials_file",
		CredentialsPath: credsPath,
		RefreshCmd:      []string{script},
		RefreshMargin:   config.Duration{Duration: 10 * time.Minute},
	})
	if err != nil {
		t.Fatal(err)
	}
	p.now = func() time.Time { return now }

	l, err := p.Lease(context.Background(), false)
	if err != nil {
		t.Fatalf("Lease failed: %v", err)
	}
	if l.Env["CLAUDE_CODE_OAUTH_TOKEN"] != "fresh-access-token" {
		t.Fatalf("expected refreshed token, got %q", l.Env["CLAUDE_CODE_OAUTH_TOKEN"])
	}
	if l.ExpiresAt == nil || !l.ExpiresAt.Equal(time.UnixMilli(expLater).UTC()) {
		t.Fatalf("unexpected ExpiresAt: %v", l.ExpiresAt)
	}
}

func jsonNumber(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
