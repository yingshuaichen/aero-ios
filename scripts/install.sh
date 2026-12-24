#!/usr/bin/env sh
# One-line installer for aero-ios (macOS & Linux, arm64 / amd64) with SHA-256 verification
# and automatic China mirror fallback (gh-proxy.com).
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/yingshuaichen/aero-ios/main/scripts/install.sh | sh
#   AERO_IOS_VERSION=v0.3.2 sh install.sh
#   AERO_IOS_MIRROR=https://gh-proxy.com/https://github.com sh install.sh

set -eu

REPO="${AERO_IOS_REPO:-yingshuaichen/aero-ios}"
INSTALL_DIR="${AERO_IOS_INSTALL_DIR:-$HOME/.local/bin}"
FALLBACK_VERSION="v0.3.2"
CN_MIRROR_HOST="${AERO_IOS_MIRROR:-https://gh-proxy.com/https://github.com}"
CN_MIRROR_HOST="${CN_MIRROR_HOST%/}"

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
ARCH="$(uname -m)"

case "${OS}" in
  darwin|linux) ;;
  *) echo "[aero-ios] unsupported OS: ${OS}" >&2; exit 1 ;;
esac

case "${ARCH}" in
  x86_64|amd64) ARCH="amd64" ;;
  arm64|aarch64) ARCH="arm64" ;;
  *) echo "[aero-ios] unsupported architecture: ${ARCH}" >&2; exit 1 ;;
esac

resolve_tag_from_redirect() {
  url="$1"
  final="$(curl -fsSL --connect-timeout 6 --max-time 15 -o /dev/null -w '%{url_effective}' "${url}" 2>/dev/null || true)"
  case "${final}" in
    */releases/tag/*) printf '%s' "${final##*/tag/}" ;;
    *) printf '' ;;
  esac
}

if [ -n "${AERO_IOS_VERSION:-}" ]; then
  TAG="${AERO_IOS_VERSION}"
else
  TAG="$(resolve_tag_from_redirect "https://github.com/${REPO}/releases/latest")"
  if [ -z "${TAG}" ]; then
    TAG="$(curl -fsSL --connect-timeout 6 --max-time 15 "https://api.github.com/repos/${REPO}/releases/latest" 2>/dev/null \
      | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1 || true)"
  fi
  if [ -z "${TAG}" ]; then
    TAG="$(resolve_tag_from_redirect "${CN_MIRROR_HOST}/${REPO}/releases/latest")"
  fi
  if [ -z "${TAG}" ]; then
    TAG="${FALLBACK_VERSION}"
    echo "[aero-ios] network lookup timed out; falling back to ${TAG}"
  fi
fi

ARCHIVE="aero-ios-${TAG}-${OS}-${ARCH}.tar.gz"
OFFICIAL_BASE="https://github.com/${REPO}/releases/download/${TAG}"
MIRROR_BASE="${CN_MIRROR_HOST}/${REPO}/releases/download/${TAG}"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

download_with_fallback() {
  rel="$1"
  dest="$2"
  if [ -n "${AERO_IOS_MIRROR:-}" ]; then
    curl -fsSL --connect-timeout 10 --max-time 120 "${MIRROR_BASE}/${rel}" -o "${dest}" \
      || curl -fsSL --connect-timeout 10 --max-time 120 "${OFFICIAL_BASE}/${rel}" -o "${dest}"
  else
    curl -fsSL --connect-timeout 10 --max-time 120 "${OFFICIAL_BASE}/${rel}" -o "${dest}" \
      || curl -fsSL --connect-timeout 10 --max-time 120 "${MIRROR_BASE}/${rel}" -o "${dest}"
  fi
}

echo "[aero-ios] downloading ${ARCHIVE}..."
download_with_fallback "${ARCHIVE}" "${TMP_DIR}/${ARCHIVE}"
download_with_fallback "SHA256SUMS.txt" "${TMP_DIR}/SHA256SUMS.txt"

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
BIN_SRC="$(find "${TMP_DIR}" -maxdepth 3 -type f -name "aero-ios" | head -n 1 || true)"
if [ -z "${BIN_SRC}" ]; then
  echo "[aero-ios] archive missing aero-ios binary" >&2
  exit 1
fi
mkdir -p "${INSTALL_DIR}"
install -m 0755 "${BIN_SRC}" "${INSTALL_DIR}/aero-ios"

if [ "${OS}" = "darwin" ] && [ -f "${TMP_DIR}/aero-ios-cmio" ]; then
  install -m 0755 "${TMP_DIR}/aero-ios-cmio" "${INSTALL_DIR}/aero-ios-cmio"
  mkdir -p "${HOME}/.aero-ios/bin"
  install -m 0755 "${TMP_DIR}/aero-ios-cmio" "${HOME}/.aero-ios/bin/aero-ios-cmio"
  echo "[aero-ios] installed macOS universal 60fps CoreMediaIO helper -> ${HOME}/.aero-ios/bin/aero-ios-cmio"
fi

echo "[aero-ios] installed ${TAG} -> ${INSTALL_DIR}/aero-ios"
case ":${PATH}:" in
  *":${INSTALL_DIR}:"*) ;;
  *) echo "[aero-ios] add to your shell profile: export PATH=\"${INSTALL_DIR}:\$PATH\"" ;;
esac
echo "[aero-ios] next steps:"
echo "  aero-ios doctor"
echo "  aero-ios up"
echo "  aero-ios mcp install --client cursor"
