package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gstark/agent-cli-proxy/internal/config"
	"github.com/gstark/agent-cli-proxy/internal/lease"
)

type codexAuthDoc struct {
	AuthMode     string `json:"auth_mode,omitempty"`
	OpenAIAPIKey any    `json:"OPENAI_API_KEY,omitempty"`
	Tokens       *struct {
		IDToken      string `json:"id_token,omitempty"`
		AccessToken  string `json:"access_token,omitempty"`
		RefreshToken string `json:"refresh_token,omitempty"`
		AccountID    string `json:"account_id,omitempty"`
	} `json:"tokens,omitempty"`
	LastRefresh string `json:"last_refresh,omitempty"`
}

// CodexProvider leases sanitized Codex credentials (always stripping refresh_token).
type CodexProvider struct {
	name           string
	mode           string // "auth_json" or "api_key"
	authPath       string
	token          string
	tokenEnv       string
	tokenFile      string
	refreshCmd     []string
	refreshMargin  time.Duration
	refreshTimeout time.Duration

	mu  sync.Mutex
	now func() time.Time
}

func NewCodex(name string, cfg config.ProviderConfig) (*CodexProvider, error) {
	mode := cfg.Mode
	if mode == "" {
		if cfg.Token != "" || cfg.TokenEnv != "" || cfg.TokenFile != "" {
			mode = "api_key"
		} else {
			mode = "auth_json"
		}
	}
	authPath := cfg.AuthPath
	if authPath == "" {
		if codexHome := os.Getenv("CODEX_HOME"); codexHome != "" {
			authPath = codexHome + "/auth.json"
		} else {
			authPath = "~/.codex/auth.json"
		}
	}
	margin := cfg.RefreshMargin.Duration
	if margin <= 0 {
		margin = 1 * time.Hour
	}
	p := &CodexProvider{
		name:           name,
		mode:           mode,
		authPath:       config.ExpandPath(authPath),
		token:          cfg.Token,
		tokenEnv:       cfg.TokenEnv,
		tokenFile:      cfg.TokenFile,
		refreshCmd:     cfg.RefreshCmd,
		refreshMargin:  margin,
		refreshTimeout: cfg.RefreshTimeout.Duration,
		now:            time.Now,
	}
	switch p.mode {
	case "auth_json", "api_key":
	default:
		return nil, fmt.Errorf("unsupported codex mode %q (expected auth_json or api_key)", p.mode)
	}
	return p, nil
}

func (p *CodexProvider) Name() string { return p.name }

func (p *CodexProvider) Lease(ctx context.Context, forceRefresh bool) (lease.Lease, error) {
	now := p.now().UTC()

	if p.mode == "api_key" {
		tok, err := resolveSecret(p.token, p.tokenEnv, p.tokenFile)
		if err != nil {
			return lease.Lease{}, err
		}
		return lease.Lease{
			Provider: p.name,
			Env: map[string]string{
				"OPENAI_API_KEY": tok,
			},
			IssuedAt:     now,
			Source:       "codex:api_key",
			AuthMethod:   "api_key",
			StatusReason: lease.StatusOK,
		}, nil
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	doc, exp, err := p.readAuth()
	needRefresh := forceRefresh || err != nil || (exp != nil && now.Add(p.refreshMargin).After(*exp))

	if needRefresh && len(p.refreshCmd) > 0 {
		if rerr := runRefreshCommand(ctx, p.refreshCmd, p.refreshTimeout); rerr != nil {
			if err != nil || (exp != nil && now.After(*exp)) {
				return lease.Lease{}, rerr
			}
		} else {
			doc, exp, err = p.readAuth()
		}
	}
	if err != nil {
		return lease.Lease{}, err
	}
	if exp != nil && now.After(*exp) {
		return lease.Lease{}, fmt.Errorf("codex access_token expired at %s (re-authenticate on central server or configure refresh_cmd)", exp.Format(time.RFC3339))
	}

	sanitized, err := sanitizeCodexAuth(doc, now)
	if err != nil {
		return lease.Lease{}, err
	}

	authMode := doc.AuthMode
	if authMode == "" {
		authMode = "chatgpt"
	}
	email, planType := extractCodexAccountMeta(doc)

	return lease.Lease{
		Provider: p.name,
		Files: []lease.File{
			{
				Target:  lease.TargetCodexAuth,
				Name:    "auth.json",
				Content: sanitized,
			},
		},
		IssuedAt:     now,
		ExpiresAt:    exp,
		Source:       "codex:auth_json",
		AuthMethod:   authMode,
		AccountEmail: email,
		PlanType:     planType,
		StatusReason: lease.StatusOK,
	}, nil
}

func (p *CodexProvider) Status(ctx context.Context) lease.ProviderStatus {
	st := lease.ProviderStatus{
		Provider: p.name,
		Type:     "codex",
		Mode:     p.mode,
	}
	if p.mode == "api_key" {
		st.AuthMethod = "api_key"
		if _, err := resolveSecret(p.token, p.tokenEnv, p.tokenFile); err != nil {
			st.Error = err.Error()
			st.StatusReason = lease.StatusMisconfigured
			return st
		}
		st.Healthy = true
		st.StatusReason = lease.StatusOK
		return st
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	doc, exp, err := p.readAuth()
	if err != nil {
		st.Error = err.Error()
		if errors.Is(err, os.ErrNotExist) {
			st.StatusReason = lease.StatusLoginRequired
		} else {
			st.StatusReason = lease.StatusMisconfigured
		}
		return st
	}
	authMode := doc.AuthMode
	if authMode == "" {
		authMode = "chatgpt"
	}
	st.AuthMethod = authMode
	st.AccountEmail, st.PlanType = extractCodexAccountMeta(doc)
	st.ExpiresAt = exp
	if exp != nil && p.now().UTC().After(*exp) {
		st.Error = "access_token expired"
		if len(p.refreshCmd) > 0 {
			st.StatusReason = lease.StatusExpiredRefreshable
		} else {
			st.StatusReason = lease.StatusLoginRequired
		}
		return st
	}
	st.Healthy = true
	st.StatusReason = lease.StatusOK
	return st
}

func extractCodexAccountMeta(doc codexAuthDoc) (email, planType string) {
	if doc.Tokens == nil {
		return "", ""
	}
	for _, tok := range []string{doc.Tokens.IDToken, doc.Tokens.AccessToken} {
		claims, ok := ParseJWTClaims(tok)
		if !ok {
			continue
		}
		if email == "" {
			email = strings.TrimSpace(stringField(claims, "email"))
		}
		if planType == "" {
			if authObj, ok := claims["https://api.openai.com/auth"].(map[string]any); ok {
				planType = strings.TrimSpace(stringField(authObj, "chatgpt_plan_type"))
			}
		}
	}
	return email, planType
}

func (p *CodexProvider) readAuth() (codexAuthDoc, *time.Time, error) {
	b, err := os.ReadFile(p.authPath)
	if err != nil {
		return codexAuthDoc{}, nil, fmt.Errorf("read codex auth %s: %w", p.authPath, err)
	}
	var doc codexAuthDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		return codexAuthDoc{}, nil, fmt.Errorf("parse codex auth %s: %w", p.authPath, err)
	}
	if doc.Tokens == nil || strings.TrimSpace(doc.Tokens.AccessToken) == "" {
		return codexAuthDoc{}, nil, errors.New("codex auth.json missing tokens.access_token")
	}
	var exp *time.Time
	if parsed, ok := ParseJWTExpiry(doc.Tokens.AccessToken); ok {
		exp = &parsed
	}
	return doc, exp, nil
}

func sanitizeCodexAuth(doc codexAuthDoc, now time.Time) (string, error) {
	authMode := doc.AuthMode
	if authMode == "" {
		authMode = "chatgpt"
	}
	out := map[string]any{
		"auth_mode":      authMode,
		"OPENAI_API_KEY": nil,
		"tokens": map[string]any{
			"id_token":     doc.Tokens.IDToken,
			"access_token": doc.Tokens.AccessToken,
			"account_id":   doc.Tokens.AccountID,
			// Codex requires the refresh_token key, so send it empty. The real
			// token never leaves the central server: a client that refreshed it
			// would invalidate the server's single-use rotating refresh token.
			"refresh_token": "",
		},
		"last_refresh": now.Format(time.RFC3339),
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return "", err
	}
	return string(b) + "\n", nil
}
