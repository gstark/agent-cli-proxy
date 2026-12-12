package client

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/gstark/agent-cli-proxy/internal/config"
	"github.com/gstark/agent-cli-proxy/internal/lease"
)

// RunOptions configures a single local CLI invocation wrapped by agent-cli-proxy.
type RunOptions struct {
	Provider     string
	Binary       string // optional explicit path or command name
	Args         []string
	NoCache      bool
	ForceRefresh bool
}

// PreparedExec holds the resolved executable, argv, and environment ready to exec.
type PreparedExec struct {
	BinaryPath string
	Argv       []string
	Env        []string
	Lease      lease.Lease
}

// Runner fetches/caches leases, materializes credential files, and execs the local CLI.
type Runner struct {
	cfg    config.ClientConfig
	client *Client
	cache  *LeaseCache
}

func NewRunner(cfg config.ClientConfig) *Runner {
	return &Runner{
		cfg:    cfg,
		client: New(cfg),
		cache:  NewLeaseCache(cfg.CacheDir, cfg.MaxCacheTTL.Duration, cfg.CacheSkew.Duration),
	}
}

// ResolveProviderAlias maps a CLI/shim name (e.g. "agy") to its central provider name.
func (r *Runner) ResolveProviderAlias(name string) string {
	if r.cfg.Aliases != nil {
		if mapped, ok := r.cfg.Aliases[name]; ok && mapped != "" {
			return mapped
		}
	}
	switch name {
	case "agy", "antigravity-acp":
		return "antigravity"
	default:
		return name
	}
}

// Prepare acquires a lease, materializes any lease files, builds the child env,
// and resolves the target local CLI binary (skipping self to prevent shim loops).
func (r *Runner) Prepare(ctx context.Context, opts RunOptions) (PreparedExec, error) {
	providerName := r.ResolveProviderAlias(opts.Provider)
	if providerName == "" {
		return PreparedExec{}, fmt.Errorf("provider name is required")
	}

	var l lease.Lease
	var ok bool
	if !opts.NoCache && !opts.ForceRefresh {
		l, ok = r.cache.Get(providerName)
	}
	if !ok {
		fetched, err := r.client.FetchLease(ctx, providerName, opts.ForceRefresh)
		if err != nil {
			return PreparedExec{}, err
		}
		l = fetched
		if !opts.NoCache {
			_ = r.cache.Put(providerName, l)
		}
	}

	filePaths, err := r.materializeFiles(providerName, l.Files)
	if err != nil {
		return PreparedExec{}, err
	}

	binSpec := opts.Binary
	if binSpec == "" && r.cfg.Binaries != nil {
		if b, exists := r.cfg.Binaries[providerName]; exists && b != "" {
			binSpec = b
		} else if b, exists := r.cfg.Binaries[opts.Provider]; exists && b != "" {
			binSpec = b
		}
	}
	if binSpec == "" {
		binSpec = defaultBinaryForProvider(opts.Provider, providerName)
	}

	binPath, err := resolveLocalBinary(binSpec, opts.Provider, providerName)
	if err != nil {
		return PreparedExec{}, fmt.Errorf("resolve local CLI binary %q: %w", binSpec, err)
	}

	leaseEnv := make(map[string]string, len(l.Env)+2)
	for k, v := range l.Env {
		leaseEnv[k] = v
	}
	if hasLeaseTarget(l.Files, lease.TargetAntigravityAuth) {
		if _, ok := leaseEnv["AGY_ACP_FORCE_FILE_STORAGE"]; !ok {
			leaseEnv["AGY_ACP_FORCE_FILE_STORAGE"] = "1"
		}
		if _, ok := leaseEnv["SSH_CONNECTION"]; !ok && os.Getenv("SSH_CONNECTION") == "" {
			leaseEnv["SSH_CONNECTION"] = "127.0.0.1 0 127.0.0.1 0"
		}
	}

	env := buildChildEnv(os.Environ(), leaseEnv, l.UnsetEnv, filePaths)
	argv := append([]string{binPath}, opts.Args...)
	return PreparedExec{
		BinaryPath: binPath,
		Argv:       argv,
		Env:        env,
		Lease:      l,
	}, nil
}

// Run prepares the lease and replaces/runs the local CLI process.
func (r *Runner) Run(ctx context.Context, opts RunOptions) error {
	prep, err := r.Prepare(ctx, opts)
	if err != nil {
		return err
	}
	return execProcess(prep.BinaryPath, prep.Argv, prep.Env)
}

func (r *Runner) materializeFiles(providerName string, files []lease.File) (map[string]string, error) {
	out := make(map[string]string, len(files))
	for _, f := range files {
		if err := f.Validate(); err != nil {
			return nil, err
		}
		var dest string
		switch f.Target {
		case lease.TargetCodexAuth:
			codexHome := os.Getenv("CODEX_HOME")
			if codexHome == "" {
				codexHome = config.ExpandPath("~/.codex")
			} else {
				codexHome = config.ExpandPath(codexHome)
			}
			dest = filepath.Join(codexHome, f.Name)
		case lease.TargetAntigravityAuth:
			geminiHome := os.Getenv("GEMINI_HOME")
			if geminiHome == "" {
				geminiHome = config.ExpandPath("~/.gemini")
			} else {
				geminiHome = config.ExpandPath(geminiHome)
			}
			dest = filepath.Join(geminiHome, "antigravity-acp", f.Name)
		case lease.TargetEphemeral:
			dest = filepath.Join(r.cfg.CacheDir, "runtime", providerName, f.Name)
		default:
			return nil, fmt.Errorf("unsupported target %q", f.Target)
		}
		if err := writeFileAtomic(dest, []byte(f.Content), 0o600); err != nil {
			return nil, fmt.Errorf("materialize %s: %w", f.Name, err)
		}
		out[f.Name] = dest
	}
	return out, nil
}

func hasLeaseTarget(files []lease.File, target string) bool {
	for _, f := range files {
		if f.Target == target {
			return true
		}
	}
	return false
}

func resolveLocalBinary(binSpec, requested, resolved string) (string, error) {
	binPath, err := resolveRealBinary(binSpec)
	if err == nil {
		return binPath, nil
	}
	// When no explicit binary path was configured for antigravity, try the alternate
	// executable name ("antigravity" <-> "agy") so both standalone CLI and T3 binaries work.
	if resolved == "antigravity" && !strings.ContainsRune(binSpec, os.PathSeparator) {
		var alt string
		switch binSpec {
		case "agy":
			alt = "antigravity"
		case "antigravity":
			alt = "agy"
		}
		if alt != "" {
			if altPath, altErr := resolveRealBinary(alt); altErr == nil {
				return altPath, nil
			}
		}
	}
	return "", err
}

func defaultBinaryForProvider(requested, resolved string) string {
	if requested != "" && requested != resolved {
		return requested
	}
	switch resolved {
	case "antigravity":
		return "agy"
	default:
		return resolved
	}
}

func buildChildEnv(base []string, setEnv map[string]string, unsetEnv []string, filePaths map[string]string) []string {
	unset := make(map[string]struct{}, len(unsetEnv))
	for _, k := range unsetEnv {
		unset[k] = struct{}{}
	}
	for k := range setEnv {
		unset[k] = struct{}{}
	}

	out := make([]string, 0, len(base)+len(setEnv))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if _, skip := unset[k]; skip {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range setEnv {
		expanded := expandFilePlaceholders(v, filePaths)
		out = append(out, k+"="+expanded)
	}
	return out
}

func expandFilePlaceholders(val string, filePaths map[string]string) string {
	for name, absPath := range filePaths {
		val = strings.ReplaceAll(val, "{{file:"+name+"}}", absPath)
	}
	return val
}

// resolveRealBinary locates binSpec on disk or PATH while skipping the current
// agent-cli-proxy executable (and symlinks pointing to it) to prevent shim loops.
func resolveRealBinary(binSpec string) (string, error) {
	expanded := config.ExpandPath(binSpec)
	if strings.ContainsRune(expanded, os.PathSeparator) || (os.PathSeparator != '/' && strings.ContainsRune(expanded, '/')) {
		info, err := os.Stat(expanded)
		if err != nil {
			return "", err
		}
		if info.IsDir() {
			return "", fmt.Errorf("%s is a directory", expanded)
		}
		return expanded, nil
	}

	selfPath, _ := os.Executable()
	var selfInfo os.FileInfo
	if selfPath != "" {
		if resolved, err := filepath.EvalSymlinks(selfPath); err == nil {
			selfPath = resolved
		}
		selfInfo, _ = os.Stat(selfPath)
	}

	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" {
			dir = "."
		}
		candidate := filepath.Join(dir, expanded)
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() {
			continue
		}
		if info.Mode()&0o111 == 0 {
			continue
		}
		if selfInfo != nil && os.SameFile(selfInfo, info) {
			continue
		}
		return candidate, nil
	}
	return "", fmt.Errorf("%q not found in PATH (excluding agent-cli-proxy itself)", binSpec)
}
