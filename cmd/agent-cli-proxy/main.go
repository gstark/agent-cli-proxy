package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/gstark/agent-cli-proxy/internal/client"
	"github.com/gstark/agent-cli-proxy/internal/config"
	"github.com/gstark/agent-cli-proxy/internal/lease"
	"github.com/gstark/agent-cli-proxy/internal/provider"
	"github.com/gstark/agent-cli-proxy/internal/server"
)

var version = "0.1.0"

func main() {
	if err := run(os.Args, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "agent-cli-proxy: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("missing argv[0]")
	}

	// Shim mode: if invoked via a symlink named e.g. "claude", "codex", or "agy",
	// automatically fetch the lease and exec the real binary on PATH.
	if shimName, ok := detectShimName(args[0]); ok {
		return execClientRun(shimName, "", "", false, false, args[1:])
	}

	if len(args) < 2 {
		printUsage(stderr)
		return errors.New("expected a subcommand")
	}

	sub := args[1]
	rest := args[2:]

	switch sub {
	case "server":
		return cmdServer(rest, stderr)
	case "run":
		return cmdRun(rest, stderr)
	case "status":
		return cmdStatus(rest, stdout, stderr)
	case "logs":
		return cmdLogs(rest, stdout, stderr)
	case "install-shims":
		return cmdInstallShims(rest, stdout, stderr)
	case "init-config":
		return cmdInitConfig(rest, stdout, stderr)
	case "version", "--version", "-v":
		fmt.Fprintf(stdout, "agent-cli-proxy %s\n", version)
		return nil
	case "help", "--help", "-h":
		printUsage(stdout)
		return nil
	default:
		printUsage(stderr)
		return fmt.Errorf("unknown subcommand %q", sub)
	}
}

func detectShimName(argv0 string) (string, bool) {
	base := strings.TrimSuffix(filepath.Base(argv0), ".exe")
	if base == "" || base == "agent-cli-proxy" || strings.HasPrefix(base, "agent-cli-proxy-") || strings.HasSuffix(base, ".test") {
		return "", false
	}
	return base, true
}

func cmdServer(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("server", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "path to server.json (default ~/.config/agent-cli-proxy/server.json)")
	listenAddr := fs.String("listen", "", "override listen address (e.g. 127.0.0.1:8787)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.LoadServerConfig(*configPath)
	if err != nil {
		return err
	}
	if *listenAddr != "" {
		cfg.Listen = *listenAddr
	}

	reg, err := provider.BuildRegistry(cfg)
	if err != nil {
		return err
	}

	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	srv := server.New(cfg.AuthTokens, reg, logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	return srv.ListenAndServe(ctx, cfg)
}

func cmdRun(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "path to client.json")
	binaryPath := fs.String("binary", "", "explicit path or name of the local CLI binary")
	noCache := fs.Bool("no-cache", false, "bypass local lease cache")
	forceRefresh := fs.Bool("force-refresh", false, "ask central server to force-refresh credentials")
	if err := fs.Parse(args); err != nil {
		return err
	}

	pos := fs.Args()
	if len(pos) == 0 {
		return errors.New("usage: agent-cli-proxy run [flags] <provider> [-- <cli args...>]")
	}
	providerName := pos[0]
	cliArgs := pos[1:]
	if len(cliArgs) > 0 && cliArgs[0] == "--" {
		cliArgs = cliArgs[1:]
	}

	return execClientRun(providerName, *configPath, *binaryPath, *noCache, *forceRefresh, cliArgs)
}

func execClientRun(providerName, configPath, binaryPath string, noCache, forceRefresh bool, cliArgs []string) error {
	cfg, err := config.LoadClientConfig(configPath)
	if err != nil {
		return err
	}
	runner := client.NewRunner(cfg)
	return runner.Run(context.Background(), client.RunOptions{
		Provider:     providerName,
		Binary:       binaryPath,
		Args:         cliArgs,
		NoCache:      noCache,
		ForceRefresh: forceRefresh,
	})
}

func cmdStatus(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "path to client.json")
	serverConfigPath := fs.String("server-config", "", "path to server.json (when running on the server host)")
	asJSON := fs.Bool("json", false, "output raw JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.LoadAdminClientConfig(*configPath, *serverConfigPath)
	if err != nil {
		return err
	}
	c := client.New(cfg)
	st, err := c.Status(context.Background())
	if err != nil {
		return err
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(st)
	}

	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "PROVIDER\tTYPE\tMODE\tHEALTHY\tEXPIRES\tERROR")
	for _, p := range st.Providers {
		exp := "-"
		if p.ExpiresAt != nil {
			rem := time.Until(*p.ExpiresAt).Truncate(time.Second)
			exp = fmt.Sprintf("%s (%s)", p.ExpiresAt.Format(time.RFC3339), rem)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%t\t%s\t%s\n", p.Provider, p.Type, p.Mode, p.Healthy, exp, p.Error)
	}
	return tw.Flush()
}

func cmdLogs(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "path to client.json")
	serverConfigPath := fs.String("server-config", "", "path to server.json (when running on the server host)")
	tail := fs.Int("tail", 25, "number of recent requests to show before following")
	fs.IntVar(tail, "n", 25, "shorthand for --tail")
	follow := fs.Bool("follow", true, "stream new requests live (set --follow=false to print recent logs and exit)")
	fs.BoolVar(follow, "f", true, "shorthand for --follow")
	providerFilter := fs.String("provider", "", "filter events to one provider name")
	asJSON := fs.Bool("json", false, "output events as NDJSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.LoadAdminClientConfig(*configPath, *serverConfigPath)
	if err != nil {
		return err
	}
	c := client.New(cfg)
	opts := client.LogOptions{
		Tail:     *tail,
		Follow:   *follow,
		Provider: *providerFilter,
	}

	writeEv := func(ev lease.RequestEvent) error {
		if *asJSON {
			b, err := json.Marshal(ev)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(stdout, "%s\n", b)
			return err
		}
		_, err := fmt.Fprintln(stdout, formatRequestEvent(ev))
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if !*follow {
		events, err := c.FetchLogs(ctx, opts)
		if err != nil {
			return err
		}
		for _, ev := range events {
			if err := writeEv(ev); err != nil {
				return err
			}
		}
		return nil
	}

	return c.StreamLogs(ctx, opts, writeEv)
}

func formatRequestEvent(ev lease.RequestEvent) string {
	var parts []string
	parts = append(parts,
		ev.Time.UTC().Format(time.RFC3339),
		fmt.Sprintf("%d", ev.Status),
		ev.Method+" "+ev.Path,
	)
	if ev.Provider != "" {
		parts = append(parts, "provider="+ev.Provider)
	}
	if ev.Source != "" {
		parts = append(parts, "source="+ev.Source)
	}
	if ev.ForceRefresh {
		parts = append(parts, "force_refresh=true")
	}
	if ev.RemoteAddr != "" {
		parts = append(parts, "remote="+ev.RemoteAddr)
	}
	parts = append(parts, fmt.Sprintf("%dms", ev.DurationMs))
	if ev.ExpiresAt != nil {
		parts = append(parts, "exp="+ev.ExpiresAt.UTC().Format(time.RFC3339))
	}
	if ev.Error != "" {
		parts = append(parts, fmt.Sprintf("err=%q", ev.Error))
	}
	return strings.Join(parts, "  ")
}

func cmdInstallShims(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("install-shims", flag.ContinueOnError)
	fs.SetOutput(stderr)
	defaultDir := config.ExpandPath("~/.local/share/agent-cli-proxy/shims")
	dir := fs.String("dir", defaultDir, "directory to place shim symlinks")
	if err := fs.Parse(args); err != nil {
		return err
	}

	names := fs.Args()
	if len(names) == 0 {
		names = []string{"claude", "codex", "agy"}
	}

	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate current executable: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil {
		exePath = resolved
	}

	targetDir := config.ExpandPath(*dir)
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return fmt.Errorf("create shim dir %s: %w", targetDir, err)
	}

	for _, name := range names {
		if name == "" || strings.ContainsAny(name, `/\`) {
			return fmt.Errorf("invalid shim name %q", name)
		}
		linkPath := filepath.Join(targetDir, name)
		_ = os.Remove(linkPath)
		if err := os.Symlink(exePath, linkPath); err != nil {
			return fmt.Errorf("create symlink %s -> %s: %w", linkPath, exePath, err)
		}
		fmt.Fprintf(stdout, "linked %s -> %s\n", linkPath, exePath)
	}
	fmt.Fprintf(stdout, "\nPrepend %s to PATH (or point your T3 Code fork at these paths).\n", targetDir)
	return nil
}

func cmdInitConfig(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("init-config", flag.ContinueOnError)
	fs.SetOutput(stderr)
	isServer := fs.Bool("server", false, "print starter server.json")
	isClient := fs.Bool("client", false, "print starter client.json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *isServer == *isClient {
		return errors.New("specify exactly one of --server or --client")
	}

	if *isServer {
		tok, err := randomHexToken(32)
		if err != nil {
			return err
		}
		unsetTrue := true
		cfg := config.ServerConfig{
			Listen:     "127.0.0.1:8787",
			AuthTokens: []string{tok},
			Providers: map[string]config.ProviderConfig{
				"claude": {
					Type:        "claude",
					Mode:        "setup_token",
					TokenFile:   "~/.config/agent-cli-proxy/claude.token",
					UnsetAPIKey: &unsetTrue,
				},
				"codex": {
					Type:          "codex",
					Mode:          "auth_json",
					AuthPath:      "~/.codex/auth.json",
					RefreshMargin: config.Duration{Duration: time.Hour},
				},
				"antigravity": {
					Type:                        "antigravity",
					Mode:                        "oauth_file",
					AuthMethod:                  "oauth-personal",
					TokenPath:                   "~/.gemini/antigravity-acp/antigravity-oauth-token",
					AllowRefreshTokenForwarding: true,
				},
			},
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(cfg)
	}

	cfg := config.ClientConfig{
		ServerURL:   "https://auth-box.tailnet.ts.net",
		AuthToken:   "REPLACE_WITH_SERVER_AUTH_TOKEN",
		MaxCacheTTL: config.Duration{Duration: 10 * time.Minute},
		CacheSkew:   config.Duration{Duration: 2 * time.Minute},
		Timeout:     config.Duration{Duration: 30 * time.Second},
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(cfg)
}

func randomHexToken(numBytes int) (string, error) {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, `agent-cli-proxy — central auth broker and local CLI wrapper for coding agents

Usage:
  agent-cli-proxy server [--config server.json] [--listen 127.0.0.1:8787]
  agent-cli-proxy run [--config client.json] [--binary /path/to/cli] [--no-cache] [--force-refresh] <provider> [-- <args...>]
  agent-cli-proxy status [--config client.json | --server-config server.json] [--json]
  agent-cli-proxy logs [--config client.json | --server-config server.json] [-n 25] [--follow=true] [--provider <name>] [--json]
  agent-cli-proxy install-shims [--dir ~/.local/share/agent-cli-proxy/shims] [claude codex agy]
  agent-cli-proxy init-config --server | --client
  agent-cli-proxy version

Shim mode:
  When invoked via a symlink named <provider> (e.g. claude, codex, agy),
  agent-cli-proxy fetches/caches a credential lease and execs the real CLI on PATH.`)
}
