package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gstark/agent-cli-proxy/internal/config"
	"github.com/gstark/agent-cli-proxy/internal/lease"
	"github.com/gstark/agent-cli-proxy/internal/provider"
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

func TestServerLogsSnapshotAndLiveStream(t *testing.T) {
	p, err := provider.NewClaude("claude", config.ProviderConfig{
		Mode:  "setup_token",
		Token: "sk-ant-oat01-must-not-appear-in-logs",
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := New([]string{"log-secret-token"}, map[string]provider.Provider{"claude": p}, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Trigger one unauthenticated request (401) and one valid lease (200) before subscribing.
	r1, err := http.Post(ts.URL+"/v1/lease/claude", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	r1.Body.Close()

	reqLease, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/lease/claude", bytes.NewBufferString(`{}`))
	reqLease.Header.Set("Authorization", "Bearer log-secret-token")
	reqLease.Header.Set("X-Forwarded-For", "100.64.0.9")
	r2, err := http.DefaultClient.Do(reqLease)
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()

	// Snapshot mode (follow=false) returns recorded events without leaking secrets.
	snapReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/logs?follow=false&tail=10", nil)
	snapReq.Header.Set("Authorization", "Bearer log-secret-token")
	snapResp, err := http.DefaultClient.Do(snapReq)
	if err != nil {
		t.Fatal(err)
	}
	defer snapResp.Body.Close()
	if snapResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on snapshot logs, got %d", snapResp.StatusCode)
	}
	var snapEvents []lease.RequestEvent
	if err := json.NewDecoder(snapResp.Body).Decode(&snapEvents); err != nil {
		t.Fatal(err)
	}
	if len(snapEvents) != 2 {
		t.Fatalf("expected 2 events in snapshot, got %d: %+v", len(snapEvents), snapEvents)
	}
	if snapEvents[0].Status != http.StatusUnauthorized || snapEvents[1].Status != http.StatusOK {
		t.Fatalf("unexpected statuses: %+v", snapEvents)
	}
	if snapEvents[1].RemoteAddr != "100.64.0.9" {
		t.Fatalf("expected X-Forwarded-For remote addr 100.64.0.9, got %q", snapEvents[1].RemoteAddr)
	}
	rawSnap, _ := json.Marshal(snapEvents)
	if strings.Contains(string(rawSnap), "must-not-appear") || strings.Contains(string(rawSnap), "log-secret-token") {
		t.Fatalf("logs leaked secret material: %s", string(rawSnap))
	}

	// Live SSE stream receives backlog + a new incoming request in real time.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sseReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v1/logs?follow=true&tail=1&provider=claude", nil)
	sseReq.Header.Set("Authorization", "Bearer log-secret-token")
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on SSE logs, got %d", sseResp.StatusCode)
	}

	gotCh := make(chan lease.RequestEvent, 4)
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		for sc.Scan() {
			line := sc.Text()
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			var ev lease.RequestEvent
			if err := json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &ev); err == nil {
				gotCh <- ev
			}
		}
	}()

	// First event should be the 1 backlog event.
	select {
	case ev := <-gotCh:
		if ev.Provider != "claude" || ev.Status != http.StatusOK {
			t.Fatalf("unexpected backlog event: %+v", ev)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for backlog SSE event")
	}

	// Fire a live request with force_refresh=true and verify it arrives on the stream.
	liveReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/lease/claude", bytes.NewBufferString(`{"force_refresh":true}`))
	liveReq.Header.Set("Authorization", "Bearer log-secret-token")
	r3, err := http.DefaultClient.Do(liveReq)
	if err != nil {
		t.Fatal(err)
	}
	r3.Body.Close()

	select {
	case ev := <-gotCh:
		if !ev.ForceRefresh || ev.Status != http.StatusOK {
			t.Fatalf("unexpected live event: %+v", ev)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for live SSE event")
	}
}

func TestServerAntigravityNestedOAuthKeepsCredentialsOutOfStatusAndLogs(t *testing.T) {
	dir := t.TempDir()
	tokPath := filepath.Join(dir, "antigravity-oauth-token")
	const (
		synthAccess  = "ya29.server-nested-access-secret"
		synthRefresh = "1//server-nested-refresh-secret"
	)
	future := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	raw, err := json.Marshal(map[string]any{
		"token": map[string]any{
			"access_token":  synthAccess,
			"refresh_token": synthRefresh,
			"token_type":    "Bearer",
			"expiry":        future.Format(time.RFC3339),
			"expires_in":    3599,
		},
		"auth_method":    "oauth-personal",
		"id_token_email": "dev@example.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, allowForwarding := range []bool{false, true} {
		p, err := provider.NewAntigravity("antigravity", config.ProviderConfig{
			Mode:                        "oauth_file",
			AuthMethod:                  "oauth-personal",
			TokenPath:                   tokPath,
			AllowRefreshTokenForwarding: allowForwarding,
		})
		if err != nil {
			t.Fatal(err)
		}

		var slogBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&slogBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		srv := New([]string{"broker-auth-secret"}, map[string]provider.Provider{"antigravity": p}, logger)
		ts := httptest.NewServer(srv.Handler())

		statusReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/status", nil)
		statusReq.Header.Set("Authorization", "Bearer broker-auth-secret")
		statusResp, err := http.DefaultClient.Do(statusReq)
		if err != nil {
			ts.Close()
			t.Fatal(err)
		}
		statusBody, err := io.ReadAll(statusResp.Body)
		statusResp.Body.Close()
		if err != nil {
			ts.Close()
			t.Fatal(err)
		}
		if statusResp.StatusCode != http.StatusOK {
			ts.Close()
			t.Fatalf("allow=%v: expected 200 on /v1/status, got %d", allowForwarding, statusResp.StatusCode)
		}

		leaseReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/lease/antigravity", bytes.NewBufferString(`{}`))
		leaseReq.Header.Set("Authorization", "Bearer broker-auth-secret")
		leaseResp, err := http.DefaultClient.Do(leaseReq)
		if err != nil {
			ts.Close()
			t.Fatal(err)
		}
		leaseResp.Body.Close()
		expectedLeaseCode := http.StatusServiceUnavailable
		if allowForwarding {
			expectedLeaseCode = http.StatusOK
		}
		if leaseResp.StatusCode != expectedLeaseCode {
			ts.Close()
			t.Fatalf("allow=%v: expected %d on /v1/lease/antigravity, got %d", allowForwarding, expectedLeaseCode, leaseResp.StatusCode)
		}

		logsReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/logs?follow=false&tail=10", nil)
		logsReq.Header.Set("Authorization", "Bearer broker-auth-secret")
		logsResp, err := http.DefaultClient.Do(logsReq)
		if err != nil {
			ts.Close()
			t.Fatal(err)
		}
		logsBody, err := io.ReadAll(logsResp.Body)
		logsResp.Body.Close()
		ts.Close()
		if err != nil {
			t.Fatal(err)
		}

		for _, leak := range []string{synthAccess, synthRefresh} {
			if strings.Contains(string(statusBody), leak) {
				t.Fatalf("allow=%v: /v1/status leaked %q: %s", allowForwarding, leak, string(statusBody))
			}
			if strings.Contains(string(logsBody), leak) {
				t.Fatalf("allow=%v: /v1/logs leaked %q: %s", allowForwarding, leak, string(logsBody))
			}
			if strings.Contains(slogBuf.String(), leak) {
				t.Fatalf("allow=%v: server slog leaked %q: %s", allowForwarding, leak, slogBuf.String())
			}
		}
	}
}
