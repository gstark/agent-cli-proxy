#!/bin/sh
set -eu

REPO="${AGENT_CLI_PROXY_REPO:-gstark/agent-cli-proxy}"
INSTALL_DIR="${INSTALL_DIR:-$HOME/.local/bin}"
VERSION="${VERSION:-latest}"
INSTALL_SYSTEMD=0

for arg in "$@"; do
  case "$arg" in
    --systemd)
      INSTALL_SYSTEMD=1
      ;;
    --help|-h)
      cat <<EOF
Usage: install.sh [--systemd]

Environment variables:
  VERSION       Release tag to install (default: latest, e.g. v0.1.0)
  INSTALL_DIR   Destination directory for binary (default: \$HOME/.local/bin)
  REPO          GitHub repository (default: gstark/agent-cli-proxy)

Flags:
  --systemd     On Linux, also install the systemd user unit to ~/.config/systemd/user/
EOF
      exit 0
      ;;
    *)
      echo "Unknown option: $arg" >&2
      exit 1
      ;;
  esac
done

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
case "$OS" in
  linux|darwin) ;;
  *)
    echo "Unsupported OS: $OS (expected linux or darwin)" >&2
    exit 1
    ;;
esac

ARCH="$(uname -m)"
case "$ARCH" in
  x86_64|amd64) ARCH="amd64" ;;
  arm64|aarch64) ARCH="arm64" ;;
  *)
    echo "Unsupported architecture: $ARCH (expected amd64 or arm64)" >&2
    exit 1
    ;;
esac

if [ "$VERSION" = "latest" ]; then
  VERSION="$(curl -fsSL "https://api.github.com/repos/${REPO}/releases/latest" \
    | sed -n 's/.*"tag_name":[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)"
  if [ -z "$VERSION" ]; then
    echo "Failed to resolve latest release tag for ${REPO}." >&2
    exit 1
  fi
fi

ARCHIVE="agent-cli-proxy_${VERSION}_${OS}_${ARCH}.tar.gz"
BASE_URL="https://github.com/${REPO}/releases/download/${VERSION}"

TMPDIR="$(mktemp -d)"
trap 'rm -rf "$TMPDIR"' EXIT INT TERM

echo "Downloading ${ARCHIVE} from ${REPO} (${VERSION})..."
curl -fsSL "${BASE_URL}/${ARCHIVE}" -o "${TMPDIR}/${ARCHIVE}"
curl -fsSL "${BASE_URL}/checksums.txt" -o "${TMPDIR}/checksums.txt"

EXPECTED="$(awk -v file="$ARCHIVE" '$2 == file { print $1 }' "${TMPDIR}/checksums.txt")"
if [ -z "$EXPECTED" ]; then
  echo "Checksum entry for ${ARCHIVE} not found in checksums.txt" >&2
  exit 1
fi

if command -v sha256sum >/dev/null 2>&1; then
  ACTUAL="$(sha256sum "${TMPDIR}/${ARCHIVE}" | awk '{ print $1 }')"
elif command -v shasum >/dev/null 2>&1; then
  ACTUAL="$(shasum -a 256 "${TMPDIR}/${ARCHIVE}" | awk '{ print $1 }')"
else
  echo "Neither sha256sum nor shasum found; cannot verify download." >&2
  exit 1
fi

if [ "$ACTUAL" != "$EXPECTED" ]; then
  echo "Checksum mismatch for ${ARCHIVE}: expected ${EXPECTED}, got ${ACTUAL}" >&2
  exit 1
fi

mkdir -p "${TMPDIR}/unpack"
tar -xzf "${TMPDIR}/${ARCHIVE}" -C "${TMPDIR}/unpack"

mkdir -p "${INSTALL_DIR}"
install -m 755 "${TMPDIR}/unpack/agent-cli-proxy" "${INSTALL_DIR}/agent-cli-proxy"
echo "Installed ${INSTALL_DIR}/agent-cli-proxy (${VERSION})"

if [ "$INSTALL_SYSTEMD" -eq 1 ]; then
  if [ "$OS" != "linux" ]; then
    echo "Ignoring --systemd on ${OS}." >&2
  elif [ -f "${TMPDIR}/unpack/deploy/agent-cli-proxy.service" ]; then
    UNIT_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"
    mkdir -p "${UNIT_DIR}"
    install -m 644 "${TMPDIR}/unpack/deploy/agent-cli-proxy.service" "${UNIT_DIR}/agent-cli-proxy.service"
    echo "Installed systemd user unit to ${UNIT_DIR}/agent-cli-proxy.service"
  fi
fi

case ":${PATH}:" in
  *":${INSTALL_DIR}:"*) ;;
  *)
    echo "Note: add ${INSTALL_DIR} to your PATH to invoke agent-cli-proxy directly."
    ;;
esac
