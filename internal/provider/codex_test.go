package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gstark/agent-cli-proxy/internal/config"
	"github.com/gstark/agent-cli-proxy/internal/lease"
)

func makeTestJWT(exp time.Time) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payloadBytes, _ := json.Marshal(map[string]any{"sub": "user-123", "exp": exp.Unix()})
	pay := base64.RawURLEncoding.EncodeToString(payloadBytes)
	return hdr + "." + pay + ".sig"
}

func TestCodexStripsRefreshTokenAndParsesJWTExp(t *testing.T) {
	dir := t.TempDir()
	authPath := filepath.Join(dir, "auth.json")
	now := time.Date(2026, 12, 11, 22, 0, 0, 0, time.UTC)
	exp := now.Add(24 * time.Hour)
	jwt := makeTestJWT(exp)

	raw, _ := json.Marshal(map[string]any{
		"auth_mode":      "chatgpt",
		"OPENAI_API_KEY": nil,
		"tokens": map[string]any{
			"id_token":      "id-tok-1",
			"access_token":  jwt,
			"refresh_token": "super-secret-single-use-refresh-token",
			"account_id":    "acct-1",
		},
		"last_refresh": "2026-12-10T00:00:00Z",
	})
	if err := os.WriteFile(authPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	p, err := NewCodex("codex", config.ProviderConfig{
		Mode:     "auth_json",
		AuthPath: authPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	p.now = func() time.Time { return now }

	l, err := p.Lease(context.Background(), false)
	if err != nil {
		t.Fatalf("Lease failed: %v", err)
	}
	if l.ExpiresAt == nil || !l.ExpiresAt.Equal(exp) {
		t.Fatalf("expected ExpiresAt=%v, got %v", exp, l.ExpiresAt)
	}
	if len(l.Files) != 1 {
		t.Fatalf("expected 1 lease file, got %d", len(l.Files))
	}
	f := l.Files[0]
	if f.Target != lease.TargetCodexAuth || f.Name != "auth.json" {
		t.Fatalf("unexpected file target/name: %+v", f)
	}
	if strings.Contains(f.Content, "super-secret-single-use") {
		t.Fatalf("leased auth.json leaked refresh_token:\n%s", f.Content)
	}
	// Codex fails to parse auth.json without tokens.refresh_token, so the key
	// must be present and empty.
	var leased struct {
		Tokens map[string]any `json:"tokens"`
	}
	if err := json.Unmarshal([]byte(f.Content), &leased); err != nil {
		t.Fatalf("leased auth.json is not JSON: %v", err)
	}
	if rt, ok := leased.Tokens["refresh_token"]; !ok || rt != "" {
		t.Fatalf("leased auth.json must have an empty tokens.refresh_token, got %v (present=%v)", rt, ok)
	}
	if !strings.Contains(f.Content, jwt) || !strings.Contains(f.Content, "acct-1") {
		t.Fatalf("leased auth.json missing access_token or account_id:\n%s", f.Content)
	}
}
