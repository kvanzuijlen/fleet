#!/usr/bin/env sh
# Install the latest verified `fleet` release binary (with embedded tsnet) from GitHub Releases.
# Usage:
#   curl -fsSL https://fleetmcp.dev/install.sh | sh
# Optional env vars:
#   FLEET_VERSION=v0.3.0            Install a specific release tag (defaults to latest)
#   FLEET_INSTALL_DIR=~/.local/bin  Destination directory
#   FLEET_GITHUB_REPO=owner/repo    Override GitHub repository
set -eu

REPO="${FLEET_GITHUB_REPO:-kvanzuijlen/fleet}"
INSTALL_DIR="${FLEET_INSTALL_DIR:-$HOME/.local/bin}"
VERSION="${FLEET_VERSION:-}"

case "$REPO" in
  *[!A-Za-z0-9._/-]*|*/*/*|/*|*/|""|.*|*..*)
    echo "error: invalid FLEET_GITHUB_REPO '$REPO' (expected owner/repo)" >&2
    exit 1
    ;;
  */*) ;;
  *)
    echo "error: invalid FLEET_GITHUB_REPO '$REPO' (expected owner/repo)" >&2
    exit 1
    ;;
esac

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
case "$OS" in
  darwin|linux) ;;
  *)
    echo "error: unsupported OS '$OS' (supported: darwin, linux)" >&2
    exit 1
    ;;
esac

RAW_ARCH="$(uname -m)"
case "$RAW_ARCH" in
  x86_64|amd64) ARCH="amd64" ;;
  arm64|aarch64) ARCH="arm64" ;;
  *)
    echo "error: unsupported architecture '$RAW_ARCH' (supported: amd64, arm64)" >&2
    exit 1
    ;;
esac

ASSET="fleet-${OS}-${ARCH}"

if [ -z "$VERSION" ]; then
  API_URL="https://api.github.com/repos/${REPO}/releases/latest"
  VERSION="$(curl --proto '=https' --tlsv1.2 -fsSL -H "Accept: application/vnd.github+json" "$API_URL" \
    | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' \
    | head -n 1)"
  if [ -z "$VERSION" ]; then
    echo "error: failed to resolve latest release tag from ${API_URL}" >&2
    exit 1
  fi
fi

case "$VERSION" in
  v[0-9]*)
    case "$VERSION" in
      *[!A-Za-z0-9._+-]*|*..*)
        echo "error: invalid FLEET_VERSION '$VERSION'" >&2
        exit 1
        ;;
    esac
    ;;
  *)
    echo "error: invalid FLEET_VERSION '$VERSION' (expected tag starting with v)" >&2
    exit 1
    ;;
esac

BASE_URL="https://github.com/${REPO}/releases/download/${VERSION}"
TMP_DIR="$(mktemp -d)"
STAGE_TMP=""
cleanup() {
  rm -rf -- "$TMP_DIR"
  if [ -n "$STAGE_TMP" ] && [ -e "$STAGE_TMP" ]; then
    rm -f -- "$STAGE_TMP"
  fi
}
trap cleanup EXIT INT TERM HUP

echo "Downloading ${ASSET} (${VERSION}) from ${REPO}..."
curl --proto '=https' --tlsv1.2 -fsSL "${BASE_URL}/${ASSET}" -o "${TMP_DIR}/${ASSET}"
curl --proto '=https' --tlsv1.2 -fsSL "${BASE_URL}/checksums.txt" -o "${TMP_DIR}/checksums.txt"

EXPECTED_SHA="$(awk -v asset="$ASSET" '$2 == asset || $2 == ("*" asset) { print tolower($1); exit }' "${TMP_DIR}/checksums.txt")"
if ! printf '%s\n' "$EXPECTED_SHA" | grep -Eq '^[0-9a-f]{64}$'; then
  echo "error: valid SHA-256 for ${ASSET} not found in checksums.txt for ${VERSION}" >&2
  exit 1
fi

if command -v sha256sum >/dev/null 2>&1; then
  ACTUAL_SHA="$(sha256sum "${TMP_DIR}/${ASSET}" | awk '{ print tolower($1) }')"
elif command -v shasum >/dev/null 2>&1; then
  ACTUAL_SHA="$(shasum -a 256 "${TMP_DIR}/${ASSET}" | awk '{ print tolower($1) }')"
else
  echo "error: neither sha256sum nor shasum found to verify checksum" >&2
  exit 1
fi

if [ "$ACTUAL_SHA" != "$EXPECTED_SHA" ]; then
  echo "error: SHA-256 mismatch for ${ASSET} (expected ${EXPECTED_SHA}, got ${ACTUAL_SHA})" >&2
  exit 1
fi

chmod 0755 -- "${TMP_DIR}/${ASSET}"
FLEET_NO_UPDATE_CHECK=1 "${TMP_DIR}/${ASSET}" version >/dev/null

mkdir -p -- "$INSTALL_DIR"
STAGE_TMP="${INSTALL_DIR}/.fleet.tmp.$$"
cp -- "${TMP_DIR}/${ASSET}" "$STAGE_TMP"
chmod 0755 -- "$STAGE_TMP"
mv -f -- "$STAGE_TMP" "${INSTALL_DIR}/fleet"
STAGE_TMP=""

echo "Installed: ${INSTALL_DIR}/fleet"
FLEET_NO_UPDATE_CHECK=1 "${INSTALL_DIR}/fleet" version

case ":${PATH}:" in
  *":${INSTALL_DIR}:"*) ;;
  *)
    echo ""
    echo "Add ${INSTALL_DIR} to your PATH:"
    echo "  export PATH=\"${INSTALL_DIR}:\$PATH\""
    ;;
esac

echo ""
echo "Next steps:"
echo "  fleet init --name $(hostname -s 2>/dev/null || hostname)"
echo "  fleet bootstrap <ssh-host> --tsnet --tags linux"
echo "  fleet install-mcp --client agy   # or: claude, codex, cursor"
echo "  source <(fleet completion zsh)   # optional dynamic tab-completions"
