package main

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-cli-proxy/agent-cli-proxy/internal/config"
	"github.com/agent-cli-proxy/agent-cli-proxy/internal/provider"
	"github.com/agent-cli-proxy/agent-cli-proxy/internal/server"
)

func TestDetectShimName(t *testing.T) {
	cases := []struct {
		argv0 string
		name  string
		ok    bool
	}{
		{"/usr/local/bin/agent-cli-proxy", "", false},
		{"agent-cli-proxy.exe", "", false},
		{"/tmp/agent-cli-proxy-linux-amd64", "", false},
		{"/tmp/main.test", "", false},
		{"/home/dev/.local/share/agent-cli-proxy/shims/claude", "claude", true},
		{"codex", "codex", true},
		{"agy.exe", "agy", true},
	}
	for _, tc := range cases {
		got, ok := detectShimName(tc.argv0)
		if got != tc.name || ok != tc.ok {
			t.Errorf("detectShimName(%q) = (%q, %v), want (%q, %v)", tc.argv0, got, ok, tc.name, tc.ok)
		}
	}
}

func TestInitConfigOutputsValidJSON(t *testing.T) {
	var out, errBuf bytes.Buffer
	if err := run([]string{"agent-cli-proxy", "init-config", "--server"}, &out, &errBuf); err != nil {
		t.Fatalf("init-config --server failed: %v", err)
	}
	var sc config.ServerConfig
	if err := json.Unmarshal(out.Bytes(), &sc); err != nil {
		t.Fatalf("invalid server JSON: %v", err)
	}
	if len(sc.AuthTokens) != 1 || len(sc.AuthTokens[0]) != 64 {
		t.Fatalf("expected generated 64-char hex token, got %v", sc.AuthTokens)
	}

	out.Reset()
	if err := run([]string{"agent-cli-proxy", "init-config", "--client"}, &out, &errBuf); err != nil {
		t.Fatalf("init-config --client failed: %v", err)
	}
	var cc config.ClientConfig
	if err := json.Unmarshal(out.Bytes(), &cc); err != nil {
		t.Fatalf("invalid client JSON: %v", err)
	}
	if cc.ServerURL == "" {
		t.Fatalf("expected non-empty server_url")
	}
}

func TestShimModeEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "agent-cli-proxy")

	build := exec.Command("go", "build", "-o", binPath, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, string(out))
	}

	// Start in-process broker server.
	p, err := provider.NewClaude("claude", config.ProviderConfig{
		Mode:  "setup_token",
		Token: "sk-ant-oat01-shim-ok",
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New([]string{"shim-tok"}, map[string]provider.Provider{"claude": p}, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Create shims/claude -> agent-cli-proxy and realbin/claude (a fake CLI).
	shimDir := filepath.Join(tmp, "shims")
	realDir := filepath.Join(tmp, "realbin")
	if err := os.MkdirAll(shimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	shimLink := filepath.Join(shimDir, "claude")
	if err := os.Symlink(binPath, shimLink); err != nil {
		t.Fatal(err)
	}
	realClaude := filepath.Join(realDir, "claude")
	if err := os.WriteFile(realClaude, []byte("#!/bin/sh\necho \"TOKEN=$CLAUDE_CODE_OAUTH_TOKEN ARGS=$*\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Invoke shim directly with shimDir first on PATH (must skip self and exec realbin/claude).
	cmd := exec.Command(shimLink, "-p", "hello")
	cmd.Env = []string{
		"PATH=" + shimDir + string(os.PathListSeparator) + realDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + tmp,
		"AGENT_CLI_PROXY_URL=" + ts.URL,
		"AGENT_CLI_PROXY_TOKEN=shim-tok",
		"AGENT_CLI_PROXY_CACHE_DIR=" + filepath.Join(tmp, "cache"),
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("shim invocation failed: %v\n%s", err, string(out))
	}
	got := strings.TrimSpace(string(out))
	if got != "TOKEN=sk-ant-oat01-shim-ok ARGS=-p hello" {
		t.Fatalf("unexpected shim output: %q", got)
	}
}
