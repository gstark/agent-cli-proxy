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
- **Antigravity (`agy` / `antigravity acp`):**
  - **Personal Google account / Gemini Enterprise (`"mode": "oauth_file"`):** Log in once headlessly on the central server with file-backed token storage:
    ```bash
    SSH_CONNECTION="127.0.0.1 0 127.0.0.1 0" AGY_ACP_FORCE_FILE_STORAGE=1 agy acp --login
    ```
    Point `token_path` at `~/.gemini/antigravity-acp/antigravity-oauth-token` (or legacy `acp_token.json`) and set `"auth_method": "oauth-personal"` (or `"oauth-business"` with `cloud_project` + `cloud_location`).
    - Because Google OAuth2 refresh tokens are multi-use and non-rotating (unlike Codex), forwarding a token file containing a `refresh_token` does not cause rotation races — **however**, it still leaves the central box with broader blast radius, so raw refresh-token forwarding is **gated behind `"allow_refresh_token_forwarding": true`** (rejected by default).
    - Standalone `agent-cli-proxy run antigravity` materializes `antigravity_auth` files into `$GEMINI_HOME/antigravity-acp/` and injects `AGY_ACP_FORCE_FILE_STORAGE=1` + `SSH_CONNECTION` (when unset) to bypass the OS keyring. T3 Code materializes `antigravity_auth` into its own isolated per-instance profile directory.
  - **GCP ADC (`"mode": "adc"`):** Uses `gcloud auth application-default login` (`AGY_ADC_AUTH=true` + `GOOGLE_APPLICATION_CREDENTIALS` + `GOOGLE_CLOUD_QUOTA_PROJECT`/`GOOGLE_CLOUD_PROJECT`/`GOOGLE_CLOUD_LOCATION`). Because `agy` uses Go's standard ADC loader (which requires raw ADC JSON containing long-lived `refresh_token` or `private_key` material), raw forwarding is also gated behind `"allow_refresh_token_forwarding": true`.
  - **Gemini API key (`"mode": "api_key"`):** Emits `GEMINI_API_KEY` (+ optional `GOOGLE_GEMINI_BASE_URL`, unsets `GOOGLE_API_KEY` by default) with `auth_method: "gemini-api-key"`.
  - **Vertex / Agent Platform (`"mode": "agent_platform"`):** Emits `GOOGLE_API_KEY` (Express) or ADC (Standard) plus `GOOGLE_CLOUD_PROJECT`/`GOOGLE_CLOUD_LOCATION` and `settings.json` with `auth.type: "agent-platform"`.
  - **Custom hook (`"mode": "command"`):** Pluggable server-side script outputting a Lease JSON object.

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
   - Antigravity: `SSH_CONNECTION="127.0.0.1 0 127.0.0.1 0" AGY_ACP_FORCE_FILE_STORAGE=1 agy acp --login` (for `"mode": "oauth_file"`), `gcloud auth application-default login --no-launch-browser` (for `"mode": "adc"`), or configure `GEMINI_API_KEY` / `GOOGLE_API_KEY`.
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
| `antigravity` | `oauth_file`, `adc`, `api_key`, `agent_platform`, `command` | `$GEMINI_HOME/antigravity-acp/{token,settings.json}` (`antigravity_auth`), `AGY_ADC_AUTH=true` + ephemeral ADC, `GEMINI_API_KEY`, or `GOOGLE_API_KEY` | `agy` / `antigravity-acp` alias to `antigravity`; raw refresh/ADC forwarding requires `allow_refresh_token_forwarding: true` |
| custom (`static`, `command`) | `env` / `exec` | Arbitrary `env`, `unset_env`, ephemeral files via `{{file:<name>}}` | Extensible to any other CLI |

## Security Notes

- Always serve over **Tailscale** or **HTTPS** (`tls_cert_file`/`tls_key_file` or reverse proxy); bearer tokens and leased access tokens travel in HTTP headers/bodies.
- Long-lived refresh tokens stay strictly on the central server by default (Antigravity `oauth_file` and `adc` reject raw refresh-token / service-account forwarding unless `"allow_refresh_token_forwarding": true` is explicitly configured).
- Lease files and client cache files are written atomically with `0600` permissions in `0700` directories; the client rejects any lease file target outside `codex_auth`, `antigravity_auth`, and its own runtime cache dir.
