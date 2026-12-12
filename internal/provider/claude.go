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

type claudeCredentialsFile struct {
	ClaudeAiOauth *struct {
		AccessToken string `json:"accessToken"`
		ExpiresAt   int64  `json:"expiresAt"`
	} `json:"claudeAiOauth"`
}

// ClaudeProvider leases Claude Code OAuth tokens via CLAUDE_CODE_OAUTH_TOKEN.
type ClaudeProvider struct {
	name            string
	mode            string // "setup_token" or "credentials_file"
	token           string
	tokenEnv        string
	tokenFile       string
	credentialsPath string
	unsetAPIKey     bool
	refreshCmd      []string
	refreshMargin   time.Duration
	refreshTimeout  time.Duration

	mu  sync.Mutex
	now func() time.Time
}

func NewClaude(name string, cfg config.ProviderConfig) (*ClaudeProvider, error) {
	mode := cfg.Mode
	if mode == "" {
		if cfg.Token != "" || cfg.TokenEnv != "" || cfg.TokenFile != "" {
			mode = "setup_token"
		} else {
			mode = "credentials_file"
		}
	}
	unsetAPIKey := true
	if cfg.UnsetAPIKey != nil {
		unsetAPIKey = *cfg.UnsetAPIKey
	}
	margin := cfg.RefreshMargin.Duration
	if margin <= 0 {
		margin = 10 * time.Minute
	}
	credsPath := cfg.CredentialsPath
	if credsPath == "" {
		credsPath = "~/.claude/.credentials.json"
	}
	p := &ClaudeProvider{
		name:            name,
		mode:            mode,
		token:           cfg.Token,
		tokenEnv:        cfg.TokenEnv,
		tokenFile:       cfg.TokenFile,
		credentialsPath: config.ExpandPath(credsPath),
		unsetAPIKey:     unsetAPIKey,
		refreshCmd:      cfg.RefreshCmd,
		refreshMargin:   margin,
		refreshTimeout:  cfg.RefreshTimeout.Duration,
		now:             time.Now,
	}
	switch p.mode {
	case "setup_token", "credentials_file":
	default:
		return nil, fmt.Errorf("unsupported claude mode %q (expected setup_token or credentials_file)", p.mode)
	}
	return p, nil
}

func (p *ClaudeProvider) Name() string { return p.name }

func (p *ClaudeProvider) Lease(ctx context.Context, forceRefresh bool) (lease.Lease, error) {
	now := p.now().UTC()
	var unset []string
	if p.unsetAPIKey {
		unset = []string{"ANTHROPIC_API_KEY"}
	}

	if p.mode == "setup_token" {
		tok, err := resolveSecret(p.token, p.tokenEnv, p.tokenFile)
		if err != nil {
			return lease.Lease{}, err
		}
		return lease.Lease{
			Provider: p.name,
			Env: map[string]string{
				"CLAUDE_CODE_OAUTH_TOKEN": tok,
			},
			UnsetEnv:     unset,
			IssuedAt:     now,
			Source:       "claude:setup_token",
			AuthMethod:   "setup_token",
			StatusReason: lease.StatusOK,
		}, nil
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	accessToken, expiresAt, err := p.readCredentials()
	needRefresh := forceRefresh || err != nil || (expiresAt != nil && now.Add(p.refreshMargin).After(*expiresAt))

	if needRefresh && len(p.refreshCmd) > 0 {
		if rerr := runRefreshCommand(ctx, p.refreshCmd, p.refreshTimeout); rerr != nil {
			if err != nil || (expiresAt != nil && now.After(*expiresAt)) {
				return lease.Lease{}, rerr
			}
			// Token is still valid though within refresh margin; return it rather than failing hard.
		} else {
			accessToken, expiresAt, err = p.readCredentials()
		}
	}
	if err != nil {
		return lease.Lease{}, err
	}
	if expiresAt != nil && now.After(*expiresAt) {
		return lease.Lease{}, fmt.Errorf("claude access token expired at %s (re-authenticate on central server or configure refresh_cmd)", expiresAt.Format(time.RFC3339))
	}

	return lease.Lease{
		Provider: p.name,
		Env: map[string]string{
			"CLAUDE_CODE_OAUTH_TOKEN": accessToken,
		},
		UnsetEnv:     unset,
		IssuedAt:     now,
		ExpiresAt:    expiresAt,
		Source:       "claude:credentials_file",
		AuthMethod:   "credentials_file",
		StatusReason: lease.StatusOK,
	}, nil
}

func (p *ClaudeProvider) Status(ctx context.Context) lease.ProviderStatus {
	st := lease.ProviderStatus{
		Provider:   p.name,
		Type:       "claude",
		Mode:       p.mode,
		AuthMethod: p.mode,
	}
	if p.mode == "setup_token" {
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
	_, exp, err := p.readCredentials()
	if err != nil {
		st.Error = err.Error()
		if errors.Is(err, os.ErrNotExist) {
			st.StatusReason = lease.StatusLoginRequired
		} else {
			st.StatusReason = lease.StatusMisconfigured
		}
		return st
	}
	st.ExpiresAt = exp
	if exp != nil && p.now().UTC().After(*exp) {
		st.Error = "access token expired"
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

func (p *ClaudeProvider) readCredentials() (string, *time.Time, error) {
	b, err := os.ReadFile(p.credentialsPath)
	if err != nil {
		return "", nil, fmt.Errorf("read claude credentials %s: %w", p.credentialsPath, err)
	}
	var doc claudeCredentialsFile
	if err := json.Unmarshal(b, &doc); err != nil {
		return "", nil, fmt.Errorf("parse claude credentials %s: %w", p.credentialsPath, err)
	}
	if doc.ClaudeAiOauth == nil || strings.TrimSpace(doc.ClaudeAiOauth.AccessToken) == "" {
		return "", nil, errors.New("claude credentials file missing claudeAiOauth.accessToken")
	}
	var exp *time.Time
	if doc.ClaudeAiOauth.ExpiresAt > 0 {
		// Claude Code stores expiresAt in Unix milliseconds; accept seconds too.
		ts := doc.ClaudeAiOauth.ExpiresAt
		var t time.Time
		if ts > 1_000_000_000_000 {
			t = time.UnixMilli(ts).UTC()
		} else {
			t = time.Unix(ts, 0).UTC()
		}
		exp = &t
	}
	return strings.TrimSpace(doc.ClaudeAiOauth.AccessToken), exp, nil
}
