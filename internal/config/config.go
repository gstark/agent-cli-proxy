package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Duration wraps time.Duration with JSON string marshaling (e.g., "10m", "1h").
type Duration struct {
	time.Duration
}

func (d *Duration) UnmarshalJSON(b []byte) error {
	var raw any
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	switch v := raw.(type) {
	case string:
		if v == "" {
			d.Duration = 0
			return nil
		}
		parsed, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("invalid duration %q: %w", v, err)
		}
		d.Duration = parsed
		return nil
	case float64:
		d.Duration = time.Duration(v)
		return nil
	default:
		return fmt.Errorf("unsupported duration value %T", raw)
	}
}

func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(d.Duration.String())
}

// ServerConfig configures the central auth broker server.
type ServerConfig struct {
	Listen      string                    `json:"listen"`
	AuthTokens  []string                  `json:"auth_tokens"`
	TLSCertFile string                    `json:"tls_cert_file,omitempty"`
	TLSKeyFile  string                    `json:"tls_key_file,omitempty"`
	Providers   map[string]ProviderConfig `json:"providers"`
}

// ProviderConfig configures one provider adapter on the central server.
type ProviderConfig struct {
	Type                        string            `json:"type"` // "claude", "codex", "antigravity", "static", "command"
	Mode                        string            `json:"mode,omitempty"`
	AuthMethod                  string            `json:"auth_method,omitempty"`
	CredentialsPath             string            `json:"credentials_path,omitempty"`
	AuthPath                    string            `json:"auth_path,omitempty"`
	TokenPath                   string            `json:"token_path,omitempty"`
	ADCPath                     string            `json:"adc_path,omitempty"`
	Token                       string            `json:"token,omitempty"`
	TokenEnv                    string            `json:"token_env,omitempty"`
	TokenFile                   string            `json:"token_file,omitempty"`
	AllowRefreshTokenForwarding bool              `json:"allow_refresh_token_forwarding,omitempty"`
	UnsetAPIKey                 *bool             `json:"unset_api_key,omitempty"`
	BaseURL                     string            `json:"base_url,omitempty"`
	CloudProject                string            `json:"cloud_project,omitempty"`
	CloudLocation               string            `json:"cloud_location,omitempty"`
	RefreshCmd                  []string          `json:"refresh_cmd,omitempty"`
	RefreshMargin               Duration          `json:"refresh_margin,omitempty"`
	RefreshTimeout              Duration          `json:"refresh_timeout,omitempty"`
	Command                     []string          `json:"command,omitempty"`
	Env                         map[string]string `json:"env,omitempty"`
	UnsetEnv                    []string          `json:"unset_env,omitempty"`
	CacheTTL                    Duration          `json:"cache_ttl,omitempty"`
}

// ClientConfig configures the local wrapper running alongside T3 Code.
type ClientConfig struct {
	ServerURL   string            `json:"server_url"`
	AuthToken   string            `json:"auth_token"`
	CacheDir    string            `json:"cache_dir,omitempty"`
	MaxCacheTTL Duration          `json:"max_cache_ttl,omitempty"`
	CacheSkew   Duration          `json:"cache_skew,omitempty"`
	Timeout     Duration          `json:"timeout,omitempty"`
	Binaries    map[string]string `json:"binaries,omitempty"`
	Aliases     map[string]string `json:"aliases,omitempty"`
}

// ExpandPath expands a leading ~/ to the user's home directory.
func ExpandPath(p string) string {
	if p == "" {
		return ""
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return p
		}
		if p == "~" {
			return home
		}
		return filepath.Join(home, p[2:])
	}
	return p
}

// DefaultServerConfigPath returns ~/.config/agent-cli-proxy/server.json.
func DefaultServerConfigPath() string {
	return filepath.Join(defaultConfigDir(), "server.json")
}

// DefaultClientConfigPath returns ~/.config/agent-cli-proxy/client.json.
func DefaultClientConfigPath() string {
	return filepath.Join(defaultConfigDir(), "client.json")
}

// DefaultCacheDir returns ~/.cache/agent-cli-proxy.
func DefaultCacheDir() string {
	if dir, err := os.UserCacheDir(); err == nil && dir != "" {
		return filepath.Join(dir, "agent-cli-proxy")
	}
	return ExpandPath("~/.cache/agent-cli-proxy")
}

func defaultConfigDir() string {
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		return filepath.Join(dir, "agent-cli-proxy")
	}
	return ExpandPath("~/.config/agent-cli-proxy")
}

// LoadServerConfig loads and validates server configuration from disk with env overrides.
func LoadServerConfig(path string) (ServerConfig, error) {
	if path == "" {
		if envPath := os.Getenv("AGENT_CLI_PROXY_SERVER_CONFIG"); envPath != "" {
			path = envPath
		} else {
			path = DefaultServerConfigPath()
		}
	}
	data, err := os.ReadFile(ExpandPath(path))
	if err != nil {
		return ServerConfig{}, fmt.Errorf("read server config %s: %w", path, err)
	}
	var cfg ServerConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return ServerConfig{}, fmt.Errorf("parse server config %s: %w", path, err)
	}
	if cfg.Listen == "" {
		cfg.Listen = "127.0.0.1:8787"
	}
	if envListen := os.Getenv("AGENT_CLI_PROXY_LISTEN"); envListen != "" {
		cfg.Listen = envListen
	}
	if envToken := os.Getenv("AGENT_CLI_PROXY_SERVER_TOKEN"); envToken != "" {
		cfg.AuthTokens = append(cfg.AuthTokens, envToken)
	}
	cfg.AuthTokens = nonEmptyStrings(cfg.AuthTokens)
	if len(cfg.AuthTokens) == 0 {
		return ServerConfig{}, errors.New("server config requires at least one auth_tokens entry (or AGENT_CLI_PROXY_SERVER_TOKEN)")
	}
	if len(cfg.Providers) == 0 {
		return ServerConfig{}, errors.New("server config requires at least one provider")
	}
	return cfg, nil
}

// LoadClientConfig loads client configuration from disk (if present) and applies env overrides.
func LoadClientConfig(path string) (ClientConfig, error) {
	explicit := path != ""
	if !explicit {
		if envPath := os.Getenv("AGENT_CLI_PROXY_CONFIG"); envPath != "" {
			path = envPath
			explicit = true
		} else {
			path = DefaultClientConfigPath()
		}
	}

	var cfg ClientConfig
	data, err := os.ReadFile(ExpandPath(path))
	if err != nil {
		if explicit || !errors.Is(err, os.ErrNotExist) {
			return ClientConfig{}, fmt.Errorf("read client config %s: %w", path, err)
		}
	} else {
		if err := json.Unmarshal(data, &cfg); err != nil {
			return ClientConfig{}, fmt.Errorf("parse client config %s: %w", path, err)
		}
	}

	if v := os.Getenv("AGENT_CLI_PROXY_URL"); v != "" {
		cfg.ServerURL = v
	}
	if v := os.Getenv("AGENT_CLI_PROXY_TOKEN"); v != "" {
		cfg.AuthToken = v
	}
	if v := os.Getenv("AGENT_CLI_PROXY_CACHE_DIR"); v != "" {
		cfg.CacheDir = v
	}

	cfg.ServerURL = strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	cfg.AuthToken = strings.TrimSpace(cfg.AuthToken)
	if cfg.CacheDir == "" {
		cfg.CacheDir = DefaultCacheDir()
	} else {
		cfg.CacheDir = ExpandPath(cfg.CacheDir)
	}
	if cfg.MaxCacheTTL.Duration <= 0 {
		cfg.MaxCacheTTL.Duration = 10 * time.Minute
	}
	if cfg.CacheSkew.Duration <= 0 {
		cfg.CacheSkew.Duration = 2 * time.Minute
	}
	if cfg.Timeout.Duration <= 0 {
		cfg.Timeout.Duration = 30 * time.Second
	}
	if cfg.ServerURL == "" {
		return ClientConfig{}, errors.New("client server_url is required (set AGENT_CLI_PROXY_URL or client.json)")
	}
	if cfg.AuthToken == "" {
		return ClientConfig{}, errors.New("client auth_token is required (set AGENT_CLI_PROXY_TOKEN or client.json)")
	}
	return cfg, nil
}

// ClientConfigFromServer derives a local ClientConfig that targets the broker
// described by a ServerConfig (so commands like `logs` and `status` work right
// on the central server without needing a separate client.json).
func ClientConfigFromServer(sc ServerConfig) ClientConfig {
	scheme := "http"
	if sc.TLSCertFile != "" || sc.TLSKeyFile != "" {
		scheme = "https"
	}
	addr := strings.TrimSpace(sc.Listen)
	if addr == "" {
		addr = "127.0.0.1:8787"
	}
	host, port, err := net.SplitHostPort(addr)
	if err == nil {
		if host == "" || host == "0.0.0.0" || host == "::" {
			host = "127.0.0.1"
		}
		addr = net.JoinHostPort(host, port)
	}
	return ClientConfig{
		ServerURL:   scheme + "://" + addr,
		AuthToken:   sc.AuthTokens[0],
		CacheDir:    DefaultCacheDir(),
		MaxCacheTTL: Duration{Duration: 10 * time.Minute},
		CacheSkew:   Duration{Duration: 2 * time.Minute},
		Timeout:     Duration{Duration: 30 * time.Second},
	}
}

// LoadAdminClientConfig loads a ClientConfig for admin commands (`logs`, `status`).
// If serverConfigPath is provided, it connects directly to that server. Otherwise
// it tries LoadClientConfig first, falling back to server.json on the server host.
func LoadAdminClientConfig(clientConfigPath, serverConfigPath string) (ClientConfig, error) {
	if serverConfigPath != "" {
		sc, err := LoadServerConfig(serverConfigPath)
		if err != nil {
			return ClientConfig{}, err
		}
		return ClientConfigFromServer(sc), nil
	}
	cfg, clientErr := LoadClientConfig(clientConfigPath)
	if clientErr == nil {
		return cfg, nil
	}
	if clientConfigPath != "" {
		return ClientConfig{}, clientErr
	}
	if sc, serverErr := LoadServerConfig(""); serverErr == nil {
		return ClientConfigFromServer(sc), nil
	}
	return ClientConfig{}, clientErr
}

func nonEmptyStrings(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
