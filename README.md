<img src="assets/icon.svg" width="64" height="64" alt="">

# agent-cli-proxy

Single-binary central auth broker and local CLI wrapper for AI coding CLIs (`claude`, `codex`, `antigravity`).

Instead of reimplementing OAuth flows or translating LLM wire formats (like CLIProxyAPI), you authenticate each native CLI **once** on a central machine. Every other machine running T3 Code invokes `agent-cli-proxy`, which leases short-lived access credentials from your central box, injects them locally, and `exec`s the real local CLI against your local repo and tools.

```
Central box: `agent-cli-proxy server`
  • Native CLIs logged in once (holds refresh tokens; never leaves box)
  • POST /v1/lease/:provider  -> short-lived access credentials
  • GET  /v1/status           -> provider health & expiry
  • GET  /v1/logs             -> live SSE request log stream
          ▲
          │  HTTPS / Tailscale + single Bearer token
          │
Client box: T3 Code -> `agent-cli-proxy run <provider> -- <args...>` (or PATH shims)
  • Caches short-lived lease locally (0600)
  • Injects env vars / sanitized auth files
  • `syscall.Exec`s the real local CLI binary directly against local files
```

## Install

### From GitHub Releases (macOS & Linux, amd64 / arm64)

```bash
# Client or server binary (~/.local/bin/agent-cli-proxy):
curl -fsSL https://raw.githubusercontent.com/gstark/agent-cli-proxy/main/scripts/install.sh | sh

# Linux server (also installs the systemd user unit):
curl -fsSL https://raw.githubusercontent.com/gstark/agent-cli-proxy/main/scripts/install.sh | sh -s -- --systemd

# Pin a specific version or install directory:
VERSION=v0.1.0 INSTALL_DIR=/usr/local/bin \
  curl -fsSL https://raw.githubusercontent.com/gstark/agent-cli-proxy/main/scripts/install.sh | sh
```

### From Source (Go 1.24+, zero external dependencies)

```bash
go install github.com/gstark/agent-cli-proxy/cmd/agent-cli-proxy@latest
# or build locally:
make build
```

### Cutting a Release

Push a `v*` tag to trigger [`.github/workflows/release.yml`](.github/workflows/release.yml), which tests, cross-compiles static binaries for `linux/{amd64,arm64}` and `darwin/{amd64,arm64}`, generates `checksums.txt`, and publishes a GitHub Release:

```bash
git tag v0.1.0
git push origin v0.1.0
```

## 1. Central Server Setup

Authenticate the native CLIs once on your central machine:

- **Claude Code:** Run `claude setup-token` and save the token to `~/.config/agent-cli-proxy/claude.token` (`chmod 600`), **or** log in with `claude auth login` and use `"mode": "credentials_file"` (reads `~/.claude/.credentials.json` and strips `refreshToken`).
- **Codex:** Run `codex login`. The server reads `~/.codex/auth.json`, parses the JWT `exp`, and serves a sanitized `auth.json` **without `refresh_token`** so client machines never race and invalidate Codex's single-use rotating refresh token.
- **Antigravity (`agy`):**
  - Supports documented non-interactive modes out of the box: `"mode": "adc"` (GCP Application Default Credentials via `AGY_ADC_AUTH=true` + `GOOGLE_APPLICATION_CREDENTIALS`), `"mode": "api_key"` (`GEMINI_API_KEY`), and `"mode": "command"` (a pluggable server-side script outputting a Lease JSON object).
  - **Note on personal Google account OAuth:** Consumer Google logins in `agy` are stored in the OS keyring and do not currently expose a documented token-injection env var like `CLAUDE_CODE_OAUTH_TOKEN`. For headless multi-machine brokering of Antigravity, use GCP ADC (`gcloud auth application-default login`), `GEMINI_API_KEY`, or a `"mode": "command"` hook if your environment provides a credential file/env path.

Generate a starter server config (with a random 32-byte bearer token):

```bash
mkdir -p ~/.config/agent-cli-proxy
./agent-cli-proxy init-config --server > ~/.config/agent-cli-proxy/server.json
chmod 600 ~/.config/agent-cli-proxy/server.json
```

Start the broker (put it behind Tailscale Serve / Caddy for TLS, or set `tls_cert_file` and `tls_key_file` in `server.json`):

```bash
./agent-cli-proxy server --config ~/.config/agent-cli-proxy/server.json
```

### Linux Server Deployment (Headless + systemd + Tailscale)

Linux is the cleanest host for the central broker because Claude Code stores `~/.claude/.credentials.json` on disk (instead of macOS Keychain) and Codex supports headless device auth over SSH:

1. **Authenticate CLIs over SSH once:**
   - Claude: `claude setup-token` (recommended; save to `~/.config/agent-cli-proxy/claude.token` with `chmod 600`) or `claude auth login` (writes `~/.claude/.credentials.json`).
   - Codex: `codex login --device-auth` (writes `~/.codex/auth.json`).
   - Antigravity: `gcloud auth application-default login --no-launch-browser` (for `"mode": "adc"`) or configure `GEMINI_API_KEY`.
2. **Install the binary and user service:**
   ```bash
   make dist
   install -Dm755 dist/agent-cli-proxy-linux-amd64 ~/.local/bin/agent-cli-proxy
   install -Dm644 deploy/agent-cli-proxy.service ~/.config/systemd/user/agent-cli-proxy.service
   systemctl --user daemon-reload
   systemctl --user enable --now agent-cli-proxy
   loginctl enable-linger "$USER"
   ```
3. **Expose over HTTPS on your tailnet (keep `listen` as `127.0.0.1:8787`):**
   ```bash
   tailscale serve --bg http://127.0.0.1:8787
   ```
   Clients then use `AGENT_CLI_PROXY_URL="https://<linux-box>.<tailnet>.ts.net"`.

## 2. Client Machine Setup (T3 Code)

Configure each client machine with either env vars:

```bash
export AGENT_CLI_PROXY_URL="https://auth-box.your-tailnet.ts.net"
export AGENT_CLI_PROXY_TOKEN="<token-from-server.json>"
```

or `~/.config/agent-cli-proxy/client.json` (`./agent-cli-proxy init-config --client`).

Verify connectivity:

```bash
./agent-cli-proxy status
```

Live-tail incoming requests (works directly on the central Linux box using `server.json`, or remotely from any client machine):

```bash
# Stream recent + incoming requests live (Ctrl-C to exit)
agent-cli-proxy logs

# Filter to one provider, or print recent requests and exit
agent-cli-proxy logs --provider codex
agent-cli-proxy logs --follow=false -n 50 --json
```

### Option A: Point your T3 Code fork at `agent-cli-proxy` directly

Invoke each provider through `run`:

```bash
agent-cli-proxy run claude -- <claude args...>
agent-cli-proxy run codex -- <codex args...>
agent-cli-proxy run antigravity -- <agy args...>
```

On Linux/macOS, `agent-cli-proxy` uses `syscall.Exec`, so PID, signals (`SIGINT`/`SIGTERM`), stdin/stdout, and TTY handling pass directly to the real CLI with zero lingering wrapper process.

### Option B: Drop-in PATH shims (no T3 Code changes needed)

```bash
./agent-cli-proxy install-shims claude codex agy
```

This creates symlinks (`~/.local/share/agent-cli-proxy/shims/{claude,codex,agy}`) pointing to `agent-cli-proxy`. When invoked via a shim, it resolves the real binary next on `PATH` (skipping itself to prevent loops), injects the lease, and `exec`s it.

## Provider Reference

| Provider | Server Modes | Client Injection | Notes |
| --- | --- | --- | --- |
| `claude` | `setup_token`, `credentials_file` | `CLAUDE_CODE_OAUTH_TOKEN` (unsets `ANTHROPIC_API_KEY` by default) | `setup_token` needs no refresh; `credentials_file` supports `refresh_cmd` |
| `codex` | `auth_json`, `api_key` | Atomic `$CODEX_HOME/auth.json` (no `refresh_token`) or `OPENAI_API_KEY` | Preserves local `config.toml` and `sessions/` |
| `antigravity` | `adc`, `api_key`, `command` | `AGY_ADC_AUTH=true` + ephemeral `GOOGLE_APPLICATION_CREDENTIALS`, or `GEMINI_API_KEY` | `agy` / `antigravity-acp` alias to `antigravity` |
| custom (`static`, `command`) | `env` / `exec` | Arbitrary `env`, `unset_env`, ephemeral files via `{{file:<name>}}` | Extensible to any other CLI |

## Security Notes

- Always serve over **Tailscale** or **HTTPS** (`tls_cert_file`/`tls_key_file` or reverse proxy); bearer tokens and leased access tokens travel in HTTP headers/bodies.
- Long-lived refresh tokens stay strictly on the central server.
- Lease files and client cache files are written atomically with `0600` permissions in `0700` directories; the client rejects any lease file target outside `codex_auth` and its own runtime cache dir.
