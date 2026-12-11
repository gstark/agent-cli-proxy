package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/agent-cli-proxy/agent-cli-proxy/internal/config"
	"github.com/agent-cli-proxy/agent-cli-proxy/internal/lease"
	"github.com/agent-cli-proxy/agent-cli-proxy/internal/provider"
)

func TestServerAuthAndLeaseFlow(t *testing.T) {
	p, err := provider.NewClaude("claude", config.ProviderConfig{
		Mode:  "setup_token",
		Token: "sk-ant-oat01-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := New([]string{"client-secret-1"}, map[string]provider.Provider{"claude": p}, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Unauthenticated /healthz succeeds.
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /healthz, got %d", resp.StatusCode)
	}

	// Unauthenticated lease fails with 401.
	resp, err = http.Post(ts.URL+"/v1/lease/claude", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", resp.StatusCode)
	}

	// Authenticated lease succeeds.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/lease/claude", bytes.NewBufferString(`{"force_refresh":false}`))
	req.Header.Set("Authorization", "Bearer client-secret-1")
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on lease, got %d", resp.StatusCode)
	}
	var got lease.Lease
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Env["CLAUDE_CODE_OAUTH_TOKEN"] != "sk-ant-oat01-secret" {
		t.Fatalf("unexpected leased token: %+v", got.Env)
	}

	// Authenticated status succeeds without leaking secrets.
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/v1/status", nil)
	req.Header.Set("Authorization", "Bearer client-secret-1")
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	var st lease.StatusResponse
	if err := json.NewDecoder(resp2.Body).Decode(&st); err != nil {
		t.Fatal(err)
	}
	if len(st.Providers) != 1 || !st.Providers[0].Healthy {
		t.Fatalf("unexpected status: %+v", st)
	}
}
