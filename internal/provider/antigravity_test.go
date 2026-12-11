package provider

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/agent-cli-proxy/agent-cli-proxy/internal/config"
	"github.com/agent-cli-proxy/agent-cli-proxy/internal/lease"
)

func TestAntigravityADCLease(t *testing.T) {
	dir := t.TempDir()
	adcPath := filepath.Join(dir, "adc.json")
	if err := os.WriteFile(adcPath, []byte(`{"type":"authorized_user","client_id":"abc"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	p, err := NewAntigravity("antigravity", config.ProviderConfig{
		Mode:          "adc",
		ADCPath:       adcPath,
		CloudProject:  "my-gcp-project",
		CloudLocation: "global",
	})
	if err != nil {
		t.Fatal(err)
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
	if l.Env["GOOGLE_CLOUD_PROJECT"] != "my-gcp-project" {
		t.Fatalf("unexpected GOOGLE_CLOUD_PROJECT: %q", l.Env["GOOGLE_CLOUD_PROJECT"])
	}
	if len(l.Files) != 1 || l.Files[0].Target != lease.TargetEphemeral {
		t.Fatalf("unexpected lease files: %+v", l.Files)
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
	if l.Env["GEMINI_API_KEY"] != "from-hook" {
		t.Fatalf("unexpected env: %+v", l.Env)
	}
}
