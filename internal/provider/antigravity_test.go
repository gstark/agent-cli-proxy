package provider

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gstark/agent-cli-proxy/internal/config"
	"github.com/gstark/agent-cli-proxy/internal/lease"
)

func TestAntigravityADCRejectsLongLivedByDefault(t *testing.T) {
	dir := t.TempDir()
	adcPath := filepath.Join(dir, "adc.json")
	if err := os.WriteFile(adcPath, []byte(`{"type":"authorized_user","client_id":"abc","refresh_token":"1//secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	p, err := NewAntigravity("antigravity", config.ProviderConfig{
		Mode:    "adc",
		ADCPath: adcPath,
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := p.Lease(context.Background(), false); err == nil {
		t.Fatalf("expected error when allow_refresh_token_forwarding is false")
	}
	st := p.Status(context.Background())
	if st.Healthy || st.StatusReason != lease.StatusMisconfigured {
		t.Fatalf("expected unhealthy misconfigured status, got %+v", st)
	}
}

func TestAntigravityADCLeaseWithOptIn(t *testing.T) {
	dir := t.TempDir()
	adcPath := filepath.Join(dir, "adc.json")
	if err := os.WriteFile(adcPath, []byte(`{"type":"authorized_user","client_id":"abc","refresh_token":"1//secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	p, err := NewAntigravity("antigravity", config.ProviderConfig{
		Mode:                        "adc",
		ADCPath:                     adcPath,
		CloudProject:                "my-gcp-project",
		CloudLocation:               "global",
		AllowRefreshTokenForwarding: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	st := p.Status(context.Background())
	if !st.Healthy || st.StatusReason != lease.StatusOK || st.AuthMethod != "adc" {
		t.Fatalf("unexpected ADC status: %+v", st)
	}

	l, err := p.Lease(context.Background(), false)
	if err != nil {
		t.Fatalf("Lease failed: %v", err)
	}
	if l.Env["AGY_ADC_AUTH"] != "true" {
		t.Fatalf("expected AGY_ADC_AUTH=true, got %q", l.Env["AGY_ADC_AUTH"])
	}
	if l.Env["GOOGLE_APPLICATION_CREDENTIALS"] != "{{file:antigravity-adc.json}}" {
		t.Fatalf("unexpected GOOGLE_APPLICATION_CREDENTIALS: %q", l.Env["GOOGLE_APPLICATION_CREDENTIALS"])
	}
	if l.Env["GOOGLE_CLOUD_PROJECT"] != "my-gcp-project" || l.Env["GOOGLE_CLOUD_QUOTA_PROJECT"] != "my-gcp-project" {
		t.Fatalf("unexpected project env vars: %+v", l.Env)
	}
	if l.Env["GOOGLE_CLOUD_LOCATION"] != "global" {
		t.Fatalf("unexpected GOOGLE_CLOUD_LOCATION: %q", l.Env["GOOGLE_CLOUD_LOCATION"])
	}
	if l.AuthMethod != "adc" || l.StatusReason != lease.StatusOK {
		t.Fatalf("unexpected lease metadata: %+v", l)
	}
	if len(l.Files) != 1 || l.Files[0].Target != lease.TargetEphemeral {
		t.Fatalf("unexpected lease files: %+v", l.Files)
	}
}

func TestAntigravityADCStatusValidation(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.json")
	pMissing, err := NewAntigravity("antigravity", config.ProviderConfig{
		Mode:                        "adc",
		ADCPath:                     missing,
		AllowRefreshTokenForwarding: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	st := pMissing.Status(context.Background())
	if st.Healthy || st.StatusReason != lease.StatusLoginRequired {
		t.Fatalf("expected login_required for missing ADC file, got %+v", st)
	}

	badJSON := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badJSON, []byte(`not-json`), 0o600); err != nil {
		t.Fatal(err)
	}
	pBad, err := NewAntigravity("antigravity", config.ProviderConfig{
		Mode:                        "adc",
		ADCPath:                     badJSON,
		AllowRefreshTokenForwarding: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	st = pBad.Status(context.Background())
	if st.Healthy || st.StatusReason != lease.StatusMisconfigured {
		t.Fatalf("expected misconfigured for invalid ADC JSON, got %+v", st)
	}
}

func TestAntigravityOAuthFileRejectsRefreshByDefault(t *testing.T) {
	dir := t.TempDir()
	tokPath := filepath.Join(dir, "antigravity-oauth-token")
	if err := os.WriteFile(tokPath, []byte(`{"access_token":"ya29.abc","refresh_token":"1//long-lived","email":"dev@example.com"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	p, err := NewAntigravity("antigravity", config.ProviderConfig{
		Mode:      "oauth_file",
		TokenPath: tokPath,
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := p.Lease(context.Background(), false); err == nil {
		t.Fatalf("expected error when refresh_token present without allow_refresh_token_forwarding")
	}
	st := p.Status(context.Background())
	if st.Healthy || st.StatusReason != lease.StatusMisconfigured || st.AccountEmail != "dev@example.com" {
		t.Fatalf("unexpected status: %+v", st)
	}
}

func TestAntigravityOAuthFilePersonalAndBusiness(t *testing.T) {
	dir := t.TempDir()
	tokPath := filepath.Join(dir, "acp_token.json")
	raw := `{"client_id":"cid","client_secret":"csec","refresh_token":"1//long-lived","token_uri":"https://oauth2.googleapis.com/token","email":"dev@example.com"}`
	if err := os.WriteFile(tokPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	// Personal OAuth with opt-in forwarding.
	p, err := NewAntigravity("antigravity", config.ProviderConfig{
		Mode:                        "oauth_file",
		AuthMethod:                  "oauth-personal",
		TokenPath:                   tokPath,
		AllowRefreshTokenForwarding: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	l, err := p.Lease(context.Background(), false)
	if err != nil {
		t.Fatalf("Lease failed: %v", err)
	}
	if l.AuthMethod != "oauth-personal" || l.AccountEmail != "dev@example.com" || l.StatusReason != lease.StatusOK {
		t.Fatalf("unexpected lease metadata: %+v", l)
	}
	if l.Env["AGY_ACP_FORCE_FILE_STORAGE"] != "1" {
		t.Fatalf("expected AGY_ACP_FORCE_FILE_STORAGE=1, got %+v", l.Env)
	}
	if len(l.Files) != 2 {
		t.Fatalf("expected 2 antigravity_auth files, got %+v", l.Files)
	}
	if l.Files[0].Target != lease.TargetAntigravityAuth || l.Files[0].Name != "acp_token.json" {
		t.Fatalf("unexpected token file: %+v", l.Files[0])
	}
	if l.Files[1].Target != lease.TargetAntigravityAuth || l.Files[1].Name != "settings.json" {
		t.Fatalf("unexpected settings file: %+v", l.Files[1])
	}
	var settings map[string]any
	if err := json.Unmarshal([]byte(l.Files[1].Content), &settings); err != nil {
		t.Fatalf("invalid settings.json: %v", err)
	}
	authObj, _ := settings["auth"].(map[string]any)
	if authObj["type"] != "oauth-personal" {
		t.Fatalf("expected auth.type=oauth-personal, got %+v", settings)
	}

	// Business OAuth missing GCP project/location -> misconfigured.
	pBizMissing, err := NewAntigravity("antigravity", config.ProviderConfig{
		Mode:                        "oauth_file",
		AuthMethod:                  "oauth-business",
		TokenPath:                   tokPath,
		AllowRefreshTokenForwarding: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if st := pBizMissing.Status(context.Background()); st.Healthy || st.StatusReason != lease.StatusMisconfigured {
		t.Fatalf("expected misconfigured for oauth-business without gcp config, got %+v", st)
	}

	// Business OAuth with GCP project/location -> healthy and includes gcp in settings.json.
	pBiz, err := NewAntigravity("antigravity", config.ProviderConfig{
		Mode:                        "oauth_file",
		AuthMethod:                  "oauth-business",
		TokenPath:                   tokPath,
		CloudProject:                "corp-proj",
		CloudLocation:               "us",
		AllowRefreshTokenForwarding: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	lBiz, err := pBiz.Lease(context.Background(), false)
	if err != nil {
		t.Fatalf("business Lease failed: %v", err)
	}
	if lBiz.Env["GOOGLE_CLOUD_PROJECT"] != "corp-proj" || lBiz.Env["GOOGLE_CLOUD_QUOTA_PROJECT"] != "corp-proj" || lBiz.Env["GOOGLE_CLOUD_LOCATION"] != "us" {
		t.Fatalf("unexpected business env: %+v", lBiz.Env)
	}
	if !strings.Contains(lBiz.Files[1].Content, `"oauth-business"`) || !strings.Contains(lBiz.Files[1].Content, `"corp-proj"`) {
		t.Fatalf("unexpected business settings.json: %s", lBiz.Files[1].Content)
	}
}

func TestAntigravityOAuthFileAccessTokenOnlyExpiry(t *testing.T) {
	dir := t.TempDir()
	tokPath := filepath.Join(dir, "antigravity-oauth-token")
	future := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	raw, _ := json.Marshal(map[string]any{
		"access_token": "ya29.short-lived",
		"token_type":   "Bearer",
		"expiry":       future.Format(time.RFC3339),
	})
	if err := os.WriteFile(tokPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	p, err := NewAntigravity("antigravity", config.ProviderConfig{
		Mode:      "oauth_file",
		TokenPath: tokPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	l, err := p.Lease(context.Background(), false)
	if err != nil {
		t.Fatalf("access-token-only Lease should succeed without allow_refresh_token_forwarding: %v", err)
	}
	if l.ExpiresAt == nil || !l.ExpiresAt.Equal(future) {
		t.Fatalf("expected ExpiresAt=%v, got %v", future, l.ExpiresAt)
	}

	// Expired without refresh_cmd -> login_required.
	p.now = func() time.Time { return future.Add(time.Minute) }
	if st := p.Status(context.Background()); st.Healthy || st.StatusReason != lease.StatusLoginRequired {
		t.Fatalf("expected login_required when expired without refresh_cmd, got %+v", st)
	}

	// Expired with refresh_cmd -> expired_refreshable.
	p.refreshCmd = []string{"true"}
	if st := p.Status(context.Background()); st.Healthy || st.StatusReason != lease.StatusExpiredRefreshable {
		t.Fatalf("expected expired_refreshable when expired with refresh_cmd, got %+v", st)
	}
}

func TestAntigravityAPIKeyAndAgentPlatform(t *testing.T) {
	pKey, err := NewAntigravity("antigravity", config.ProviderConfig{
		Mode:    "api_key",
		Token:   "AIza-test-key",
		BaseURL: "https://gemini.example.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	lKey, err := pKey.Lease(context.Background(), false)
	if err != nil {
		t.Fatalf("api_key Lease failed: %v", err)
	}
	if lKey.Env["GEMINI_API_KEY"] != "AIza-test-key" || lKey.Env["GOOGLE_GEMINI_BASE_URL"] != "https://gemini.example.com" {
		t.Fatalf("unexpected api_key env: %+v", lKey.Env)
	}
	if len(lKey.UnsetEnv) != 1 || lKey.UnsetEnv[0] != "GOOGLE_API_KEY" {
		t.Fatalf("expected GOOGLE_API_KEY in UnsetEnv, got %+v", lKey.UnsetEnv)
	}
	if lKey.AuthMethod != "gemini-api-key" || lKey.StatusReason != lease.StatusOK {
		t.Fatalf("unexpected api_key metadata: %+v", lKey)
	}

	// Agent Platform with GOOGLE_API_KEY.
	pAP, err := NewAntigravity("antigravity", config.ProviderConfig{
		Mode:          "agent_platform",
		Token:         "vertex-api-key",
		CloudProject:  "vertex-proj",
		CloudLocation: "us-central1",
	})
	if err != nil {
		t.Fatal(err)
	}
	lAP, err := pAP.Lease(context.Background(), false)
	if err != nil {
		t.Fatalf("agent_platform Lease failed: %v", err)
	}
	if lAP.Env["GOOGLE_API_KEY"] != "vertex-api-key" || lAP.Env["GOOGLE_CLOUD_PROJECT"] != "vertex-proj" || lAP.Env["GOOGLE_CLOUD_LOCATION"] != "us-central1" {
		t.Fatalf("unexpected agent_platform env: %+v", lAP.Env)
	}
	if lAP.AuthMethod != "agent-platform" {
		t.Fatalf("expected auth_method=agent-platform, got %q", lAP.AuthMethod)
	}
	if len(lAP.Files) != 1 || lAP.Files[0].Target != lease.TargetAntigravityAuth || lAP.Files[0].Name != "settings.json" {
		t.Fatalf("expected settings.json in antigravity_auth, got %+v", lAP.Files)
	}
}

func TestAntigravityCommandLease(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "emit-lease.sh")
	body := "#!/bin/sh\n" +
		`printf '{"env":{"GEMINI_API_KEY":"from-hook"},"source":"custom-hook"}'` + "\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}

	p, err := NewAntigravity("antigravity", config.ProviderConfig{
		Mode:    "command",
		Command: []string{script},
	})
	if err != nil {
		t.Fatal(err)
	}

	l, err := p.Lease(context.Background(), false)
	if err != nil {
		t.Fatalf("Lease failed: %v", err)
	}
	if l.Env["GEMINI_API_KEY"] != "from-hook" || l.StatusReason != lease.StatusOK {
		t.Fatalf("unexpected lease: %+v", l)
	}
}
