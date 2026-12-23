#!/usr/bin/env sh
# One-line installer for aero-ios (macOS & Linux, arm64 / amd64) with SHA-256 verification.
# On macOS, also installs the bundled universal `aero-ios-cmio` 60fps H.264 + 48kHz audio helper.
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/yingshuaichen/aero-ios/main/scripts/install.sh | sh
#   AERO_IOS_VERSION=v0.3.0 sh install.sh

set -eu

REPO="${AERO_IOS_REPO:-yingshuaichen/aero-ios}"
INSTALL_DIR="${AERO_IOS_INSTALL_DIR:-$HOME/.local/bin}"

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
ARCH="$(uname -m)"

case "${OS}" in
  darwin|linux) ;;
  *)
    echo "[aero-ios] unsupported OS: ${OS}" >&2
    exit 1
    ;;
esac

case "${ARCH}" in
  x86_64|amd64) ARCH="amd64" ;;
  arm64|aarch64) ARCH="arm64" ;;
  *)
    echo "[aero-ios] unsupported architecture: ${ARCH}" >&2
    exit 1
    ;;
esac

if [ -n "${AERO_IOS_VERSION:-}" ]; then
  TAG="${AERO_IOS_VERSION}"
else
  # Prefer GitHub web redirect (no 60 req/hr unauthenticated API rate limit).
  FINAL_URL="$(curl -fsSL -o /dev/null -w '%{url_effective}' "https://github.com/${REPO}/releases/latest" 2>/dev/null || true)"
  case "${FINAL_URL}" in
    */releases/tag/*) TAG="${FINAL_URL##*/tag/}" ;;
    *) TAG="" ;;
  esac
  if [ -z "${TAG}" ]; then
    TAG="$(curl -fsSL "https://api.github.com/repos/${REPO}/releases/latest" \
      | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)"
  fi
fi

if [ -z "${TAG}" ]; then
  echo "[aero-ios] failed to resolve latest release tag from github.com/${REPO}" >&2
  exit 1
fi

ARCHIVE="aero-ios-${TAG}-${OS}-${ARCH}.tar.gz"
BASE_URL="https://github.com/${REPO}/releases/download/${TAG}"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

echo "[aero-ios] downloading ${ARCHIVE}..."
curl -fsSL "${BASE_URL}/${ARCHIVE}" -o "${TMP_DIR}/${ARCHIVE}"
curl -fsSL "${BASE_URL}/SHA256SUMS.txt" -o "${TMP_DIR}/SHA256SUMS.txt"

EXPECTED="$(grep " ${ARCHIVE}\$" "${TMP_DIR}/SHA256SUMS.txt" | awk '{print $1}' | head -n 1 || true)"
if [ -z "${EXPECTED}" ]; then
  echo "[aero-ios] SHA256SUMS.txt missing checksum entry for ${ARCHIVE}" >&2
  exit 1
fi
if command -v sha256sum >/dev/null 2>&1; then
  ACTUAL="$(sha256sum "${TMP_DIR}/${ARCHIVE}" | awk '{print $1}')"
else
  ACTUAL="$(shasum -a 256 "${TMP_DIR}/${ARCHIVE}" | awk '{print $1}')"
fi
if [ "${ACTUAL}" != "${EXPECTED}" ]; then
  echo "[aero-ios] SHA-256 verification failed for ${ARCHIVE}" >&2
  exit 1
fi

tar -C "${TMP_DIR}" -xzf "${TMP_DIR}/${ARCHIVE}"
mkdir -p "${INSTALL_DIR}"
install -m 0755 "${TMP_DIR}/aero-ios" "${INSTALL_DIR}/aero-ios"

if [ "${OS}" = "darwin" ] && [ -f "${TMP_DIR}/aero-ios-cmio" ]; then
  install -m 0755 "${TMP_DIR}/aero-ios-cmio" "${INSTALL_DIR}/aero-ios-cmio"
  mkdir -p "${HOME}/.aero-ios/bin"
  install -m 0755 "${TMP_DIR}/aero-ios-cmio" "${HOME}/.aero-ios/bin/aero-ios-cmio"
  echo "[aero-ios] installed macOS universal 60fps CoreMediaIO helper -> ${HOME}/.aero-ios/bin/aero-ios-cmio"
fi

echo "[aero-ios] installed ${TAG} -> ${INSTALL_DIR}/aero-ios"
case ":${PATH}:" in
  *":${INSTALL_DIR}:"*) ;;
  *)
    echo "[aero-ios] add to your shell profile: export PATH=\"${INSTALL_DIR}:\$PATH\""
    ;;
esac
echo "[aero-ios] next steps:"
echo "  aero-ios doctor"
echo "  aero-ios up"
echo "  aero-ios mcp install --client codex"
