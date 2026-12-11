package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/agent-cli-proxy/agent-cli-proxy/internal/config"
	"github.com/agent-cli-proxy/agent-cli-proxy/internal/lease"
)

// AntigravityProvider leases credentials for Antigravity (agy) via documented
// non-interactive mechanisms:
//   - "adc": GCP Application Default Credentials (AGY_ADC_AUTH=true + GOOGLE_APPLICATION_CREDENTIALS)
//   - "api_key": GEMINI_API_KEY (+ optional GOOGLE_GEMINI_BASE_URL)
//   - "command": pluggable command returning a Lease JSON payload (for custom/future OAuth hooks)
type AntigravityProvider struct {
	name          string
	mode          string
	adcPath       string
	token         string
	tokenEnv      string
	tokenFile     string
	baseURL       string
	cloudProject  string
	cloudLocation string
	cmdProvider   *CommandProvider
	now           func() time.Time
}

func NewAntigravity(name string, cfg config.ProviderConfig) (*AntigravityProvider, error) {
	mode := cfg.Mode
	if mode == "" {
		switch {
		case len(cfg.Command) > 0:
			mode = "command"
		case cfg.Token != "" || cfg.TokenEnv != "" || cfg.TokenFile != "":
			mode = "api_key"
		default:
			mode = "adc"
		}
	}
	adcPath := cfg.ADCPath
	if adcPath == "" {
		adcPath = "~/.config/gcloud/application_default_credentials.json"
	}
	p := &AntigravityProvider{
		name:          name,
		mode:          mode,
		adcPath:       config.ExpandPath(adcPath),
		token:         cfg.Token,
		tokenEnv:      cfg.TokenEnv,
		tokenFile:     cfg.TokenFile,
		baseURL:       strings.TrimSpace(cfg.BaseURL),
		cloudProject:  strings.TrimSpace(cfg.CloudProject),
		cloudLocation: strings.TrimSpace(cfg.CloudLocation),
		now:           time.Now,
	}
	switch mode {
	case "adc", "api_key":
		return p, nil
	case "command":
		cp, err := NewCommand(name, cfg)
		if err != nil {
			return nil, err
		}
		p.cmdProvider = cp
		return p, nil
	default:
		return nil, fmt.Errorf("unsupported antigravity mode %q (expected adc, api_key, or command)", mode)
	}
}

func (p *AntigravityProvider) Name() string { return p.name }

func (p *AntigravityProvider) Lease(ctx context.Context, forceRefresh bool) (lease.Lease, error) {
	now := p.now().UTC()

	switch p.mode {
	case "command":
		return p.cmdProvider.Lease(ctx, forceRefresh)

	case "api_key":
		tok, err := resolveSecret(p.token, p.tokenEnv, p.tokenFile)
		if err != nil {
			return lease.Lease{}, err
		}
		env := map[string]string{
			"GEMINI_API_KEY": tok,
		}
		if p.baseURL != "" {
			env["GOOGLE_GEMINI_BASE_URL"] = p.baseURL
		}
		return lease.Lease{
			Provider: p.name,
			Env:      env,
			IssuedAt: now,
			Source:   "antigravity:api_key",
		}, nil

	case "adc":
		b, err := os.ReadFile(p.adcPath)
		if err != nil {
			return lease.Lease{}, fmt.Errorf("read antigravity ADC file %s: %w", p.adcPath, err)
		}
		var raw map[string]any
		if err := json.Unmarshal(b, &raw); err != nil {
			return lease.Lease{}, fmt.Errorf("parse antigravity ADC file %s: %w", p.adcPath, err)
		}
		if len(raw) == 0 {
			return lease.Lease{}, errors.New("antigravity ADC file is empty")
		}
		env := map[string]string{
			"AGY_ADC_AUTH":                   "true",
			"GOOGLE_APPLICATION_CREDENTIALS": "{{file:antigravity-adc.json}}",
		}
		if p.cloudProject != "" {
			env["GOOGLE_CLOUD_PROJECT"] = p.cloudProject
		}
		if p.cloudLocation != "" {
			env["GOOGLE_CLOUD_LOCATION"] = p.cloudLocation
		}
		return lease.Lease{
			Provider: p.name,
			Env:      env,
			Files: []lease.File{
				{
					Target:  lease.TargetEphemeral,
					Name:    "antigravity-adc.json",
					Content: string(b),
				},
			},
			IssuedAt: now,
			Source:   "antigravity:adc",
		}, nil
	default:
		return lease.Lease{}, fmt.Errorf("unsupported antigravity mode %q", p.mode)
	}
}

func (p *AntigravityProvider) Status(ctx context.Context) lease.ProviderStatus {
	st := lease.ProviderStatus{
		Provider: p.name,
		Type:     "antigravity",
		Mode:     p.mode,
	}
	switch p.mode {
	case "command":
		cst := p.cmdProvider.Status(ctx)
		cst.Type = "antigravity"
		cst.Mode = "command"
		return cst
	case "api_key":
		if _, err := resolveSecret(p.token, p.tokenEnv, p.tokenFile); err != nil {
			st.Error = err.Error()
			return st
		}
		st.Healthy = true
		return st
	case "adc":
		if _, err := os.Stat(p.adcPath); err != nil {
			st.Error = err.Error()
			return st
		}
		st.Healthy = true
		return st
	default:
		st.Error = "unsupported mode"
		return st
	}
}
