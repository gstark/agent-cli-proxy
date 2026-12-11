package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/agent-cli-proxy/agent-cli-proxy/internal/config"
	"github.com/agent-cli-proxy/agent-cli-proxy/internal/lease"
)

// Provider issues short-lived credential leases for one CLI tool.
type Provider interface {
	Name() string
	Lease(ctx context.Context, forceRefresh bool) (lease.Lease, error)
	Status(ctx context.Context) lease.ProviderStatus
}

// BuildRegistry constructs all configured providers from ServerConfig.
func BuildRegistry(cfg config.ServerConfig) (map[string]Provider, error) {
	reg := make(map[string]Provider, len(cfg.Providers))
	for name, pcfg := range cfg.Providers {
		p, err := New(name, pcfg)
		if err != nil {
			return nil, fmt.Errorf("provider %q: %w", name, err)
		}
		reg[name] = p
	}
	return reg, nil
}

// New instantiates a Provider from its config.
func New(name string, cfg config.ProviderConfig) (Provider, error) {
	typ := strings.TrimSpace(cfg.Type)
	if typ == "" {
		typ = name
	}
	switch typ {
	case "claude":
		return NewClaude(name, cfg)
	case "codex":
		return NewCodex(name, cfg)
	case "antigravity", "agy":
		return NewAntigravity(name, cfg)
	case "static":
		return NewStatic(name, cfg)
	case "command":
		return NewCommand(name, cfg)
	default:
		return nil, fmt.Errorf("unsupported provider type %q", typ)
	}
}

func resolveSecret(token, tokenEnv, tokenFile string) (string, error) {
	if tokenFile != "" {
		b, err := os.ReadFile(config.ExpandPath(tokenFile))
		if err != nil {
			return "", fmt.Errorf("read token_file %s: %w", tokenFile, err)
		}
		v := strings.TrimSpace(string(b))
		if v == "" {
			return "", fmt.Errorf("token_file %s is empty", tokenFile)
		}
		return v, nil
	}
	if tokenEnv != "" {
		v := strings.TrimSpace(os.Getenv(tokenEnv))
		if v == "" {
			return "", fmt.Errorf("environment variable %s is empty or unset", tokenEnv)
		}
		return v, nil
	}
	if v := strings.TrimSpace(token); v != "" {
		return v, nil
	}
	return "", errors.New("no token configured (set token_file, token_env, or token)")
}

func runRefreshCommand(ctx context.Context, argv []string, timeout time.Duration) error {
	if len(argv) == 0 {
		return errors.New("no refresh_cmd configured")
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(rctx, argv[0], argv[1:]...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 256 {
			msg = msg[:256] + "..."
		}
		if msg != "" {
			return fmt.Errorf("refresh command %q failed: %w (%s)", argv[0], err, msg)
		}
		return fmt.Errorf("refresh command %q failed: %w", argv[0], err)
	}
	return nil
}
