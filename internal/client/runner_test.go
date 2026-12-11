package client

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-cli-proxy/agent-cli-proxy/internal/config"
	"github.com/agent-cli-proxy/agent-cli-proxy/internal/provider"
	"github.com/agent-cli-proxy/agent-cli-proxy/internal/server"
)

func makeJWT(exp time.Time) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payBytes, _ := json.Marshal(map[string]any{"exp": exp.Unix()})
	pay := base64.RawURLEncoding.EncodeToString(payBytes)
	return hdr + "." + pay + ".sig"
}

func TestEndToEndPrepareAndExecuteClaudeAndCodex(t *testing.T) {
	tmp := t.TempDir()

	// Set up central server auth sources.
	codexServerAuth := filepath.Join(tmp, "server-codex-auth.json")
	jwt := makeJWT(time.Now().Add(12 * time.Hour))
	codexRaw, _ := json.Marshal(map[string]any{
		"auth_mode": "chatgpt",
		"tokens": map[string]any{
			"id_token":      "id-123",
			"access_token":  jwt,
			"refresh_token": "DO-NOT-COPY",
			"account_id":    "acct-99",
		},
	})
	if err := os.WriteFile(codexServerAuth, codexRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	adcServerFile := filepath.Join(tmp, "server-adc.json")
	if err := os.WriteFile(adcServerFile, []byte(`{"type":"authorized_user","client_id":"cid"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	reg, err := provider.BuildRegistry(config.ServerConfig{
		AuthTokens: []string{"proxy-token-xyz"},
		Providers: map[string]config.ProviderConfig{
			"claude": {
				Type:  "claude",
				Mode:  "setup_token",
				Token: "sk-ant-oat01-live",
			},
			"codex": {
				Type:     "codex",
				Mode:     "auth_json",
				AuthPath: codexServerAuth,
			},
			"antigravity": {
				Type:         "antigravity",
				Mode:         "adc",
				ADCPath:      adcServerFile,
				CloudProject: "demo-proj",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New([]string{"proxy-token-xyz"}, reg, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Fake local CLI binary that prints selected env vars and args.
	fakeBin := filepath.Join(tmp, "fake-cli")
	fakeScript := "#!/bin/sh\n" +
		`echo "OAUTH=$CLAUDE_CODE_OAUTH_TOKEN API=$ANTHROPIC_API_KEY ADC=$AGY_ADC_AUTH GAC=$GOOGLE_APPLICATION_CREDENTIALS ARGS=$*"` + "\n"
	if err := os.WriteFile(fakeBin, []byte(fakeScript), 0o700); err != nil {
		t.Fatal(err)
	}

	clientCodexHome := filepath.Join(tmp, "client-codex-home")
	t.Setenv("CODEX_HOME", clientCodexHome)
	t.Setenv("ANTHROPIC_API_KEY", "should-be-unset")

	runner := NewRunner(config.ClientConfig{
		ServerURL:   ts.URL,
		AuthToken:   "proxy-token-xyz",
		CacheDir:    filepath.Join(tmp, "cache"),
		MaxCacheTTL: config.Duration{Duration: 5 * time.Minute},
		CacheSkew:   config.Duration{Duration: 1 * time.Minute},
		Timeout:     config.Duration{Duration: 5 * time.Second},
	})

	// 1. Claude: sets CLAUDE_CODE_OAUTH_TOKEN and unsets ANTHROPIC_API_KEY.
	prepClaude, err := runner.Prepare(context.Background(), RunOptions{
		Provider: "claude",
		Binary:   fakeBin,
		Args:     []string{"--version"},
	})
	if err != nil {
		t.Fatalf("Prepare claude failed: %v", err)
	}
	cmd := exec.Command(prepClaude.BinaryPath, prepClaude.Argv[1:]...)
	cmd.Env = prepClaude.Env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run fake claude failed: %v (%s)", err, string(out))
	}
	got := strings.TrimSpace(string(out))
	if !strings.Contains(got, "OAUTH=sk-ant-oat01-live") || !strings.Contains(got, "API= ") || !strings.Contains(got, "ARGS=--version") {
		t.Fatalf("unexpected fake claude output: %q", got)
	}

	// 2. Codex: materializes sanitized auth.json into CODEX_HOME without refresh_token.
	_, err = runner.Prepare(context.Background(), RunOptions{
		Provider: "codex",
		Binary:   fakeBin,
	})
	if err != nil {
		t.Fatalf("Prepare codex failed: %v", err)
	}
	clientAuthBytes, err := os.ReadFile(filepath.Join(clientCodexHome, "auth.json"))
	if err != nil {
		t.Fatalf("expected materialized codex auth.json: %v", err)
	}
	if strings.Contains(string(clientAuthBytes), "DO-NOT-COPY") {
		t.Fatalf("client auth.json must not contain refresh_token: %s", string(clientAuthBytes))
	}
	if !strings.Contains(string(clientAuthBytes), jwt) {
		t.Fatalf("client auth.json missing leased access_token: %s", string(clientAuthBytes))
	}

	// 3. Antigravity: expands {{file:antigravity-adc.json}} into GOOGLE_APPLICATION_CREDENTIALS.
	prepAgy, err := runner.Prepare(context.Background(), RunOptions{
		Provider: "agy",
		Binary:   fakeBin,
	})
	if err != nil {
		t.Fatalf("Prepare antigravity failed: %v", err)
	}
	cmdAgy := exec.Command(prepAgy.BinaryPath, prepAgy.Argv[1:]...)
	cmdAgy.Env = prepAgy.Env
	outAgy, err := cmdAgy.CombinedOutput()
	if err != nil {
		t.Fatalf("run fake agy failed: %v (%s)", err, string(outAgy))
	}
	gotAgy := strings.TrimSpace(string(outAgy))
	expectedADCPath := filepath.Join(tmp, "cache", "runtime", "antigravity", "antigravity-adc.json")
	if !strings.Contains(gotAgy, "ADC=true") || !strings.Contains(gotAgy, "GAC="+expectedADCPath) {
		t.Fatalf("unexpected fake agy output: %q", gotAgy)
	}
}
