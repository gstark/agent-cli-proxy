package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/gstark/agent-cli-proxy/internal/config"
	"github.com/gstark/agent-cli-proxy/internal/lease"
)

// StaticProvider returns fixed env/unset_env rules configured on the server.
type StaticProvider struct {
	name     string
	env      map[string]string
	unsetEnv []string
	now      func() time.Time
}

func NewStatic(name string, cfg config.ProviderConfig) (*StaticProvider, error) {
	if len(cfg.Env) == 0 && len(cfg.UnsetEnv) == 0 {
		return nil, errors.New("static provider requires env or unset_env")
	}
	envCopy := make(map[string]string, len(cfg.Env))
	for k, v := range cfg.Env {
		envCopy[k] = v
	}
	return &StaticProvider{
		name:     name,
		env:      envCopy,
		unsetEnv: append([]string(nil), cfg.UnsetEnv...),
		now:      time.Now,
	}, nil
}

func (p *StaticProvider) Name() string { return p.name }

func (p *StaticProvider) Lease(_ context.Context, _ bool) (lease.Lease, error) {
	envCopy := make(map[string]string, len(p.env))
	for k, v := range p.env {
		envCopy[k] = v
	}
	return lease.Lease{
		Provider:     p.name,
		Env:          envCopy,
		UnsetEnv:     append([]string(nil), p.unsetEnv...),
		IssuedAt:     p.now().UTC(),
		Source:       "static",
		StatusReason: lease.StatusOK,
	}, nil
}

func (p *StaticProvider) Status(_ context.Context) lease.ProviderStatus {
	return lease.ProviderStatus{
		Provider:     p.name,
		Type:         "static",
		Mode:         "env",
		Healthy:      true,
		StatusReason: lease.StatusOK,
	}
}

// CommandProvider executes an external command on the central server that prints
// a Lease JSON object to stdout, caching it until expiry or cache_ttl.
type CommandProvider struct {
	name          string
	command       []string
	timeout       time.Duration
	cacheTTL      time.Duration
	refreshMargin time.Duration

	mu       sync.Mutex
	cached   *lease.Lease
	cachedAt time.Time
	now      func() time.Time
}

func NewCommand(name string, cfg config.ProviderConfig) (*CommandProvider, error) {
	if len(cfg.Command) == 0 {
		return nil, errors.New("command provider requires a non-empty command array")
	}
	timeout := cfg.RefreshTimeout.Duration
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	margin := cfg.RefreshMargin.Duration
	if margin <= 0 {
		margin = 5 * time.Minute
	}
	ttl := cfg.CacheTTL.Duration
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	return &CommandProvider{
		name:          name,
		command:       append([]string(nil), cfg.Command...),
		timeout:       timeout,
		cacheTTL:      ttl,
		refreshMargin: margin,
		now:           time.Now,
	}, nil
}

func (p *CommandProvider) Name() string { return p.name }

func (p *CommandProvider) Lease(ctx context.Context, forceRefresh bool) (lease.Lease, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now().UTC()
	if !forceRefresh && p.cached != nil && p.isCacheValid(now) {
		return *p.cached, nil
	}

	cctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	cmd := exec.CommandContext(cctx, p.command[0], p.command[1:]...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 256 {
			msg = msg[:256] + "..."
		}
		if msg != "" {
			return lease.Lease{}, fmt.Errorf("command %q failed: %w (%s)", p.command[0], err, msg)
		}
		return lease.Lease{}, fmt.Errorf("command %q failed: %w", p.command[0], err)
	}

	var l lease.Lease
	if err := json.Unmarshal(stdout.Bytes(), &l); err != nil {
		return lease.Lease{}, fmt.Errorf("parse lease JSON from %q: %w", p.command[0], err)
	}
	l.Provider = p.name
	if l.IssuedAt.IsZero() {
		l.IssuedAt = now
	}
	if l.Source == "" {
		l.Source = "command"
	}
	if err := l.Validate(); err != nil {
		return lease.Lease{}, err
	}

	p.cached = &l
	p.cachedAt = now
	return l, nil
}

func (p *CommandProvider) isCacheValid(now time.Time) bool {
	if p.cached == nil {
		return false
	}
	if p.cached.ExpiresAt != nil {
		return now.Add(p.refreshMargin).Before(*p.cached.ExpiresAt)
	}
	return now.Sub(p.cachedAt) < p.cacheTTL
}

func (p *CommandProvider) Status(_ context.Context) lease.ProviderStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := lease.ProviderStatus{
		Provider:     p.name,
		Type:         "command",
		Mode:         "exec",
		Healthy:      true,
		StatusReason: lease.StatusOK,
	}
	if p.cached != nil {
		st.ExpiresAt = p.cached.ExpiresAt
		st.AuthMethod = p.cached.AuthMethod
		st.AccountEmail = p.cached.AccountEmail
		st.PlanType = p.cached.PlanType
		if p.cached.ExpiresAt != nil && p.now().UTC().After(*p.cached.ExpiresAt) {
			st.Healthy = false
			st.Error = "cached lease expired"
			st.StatusReason = lease.StatusExpiredRefreshable
		}
	}
	return st
}
