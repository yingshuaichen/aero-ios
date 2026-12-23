#!/usr/bin/env bash
# Build the macOS Universal (arm64 + x86_64) CoreMediaIO 60fps iOS video + 48kHz audio helper
# using 100% public Apple macOS frameworks (zero CGO, zero signing required).
#
# Usage:
#   ./scripts/build-cmio-universal.sh [--output /path/to/aero-ios-cmio] [--install]

set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
SRC="${ROOT_DIR}/tools/ios-cmio-stream/main.swift"
OUT="${ROOT_DIR}/bin/aero-ios-cmio"
INSTALL_HOME=0

while [ $# -gt 0 ]; do
  case "$1" in
    --output)
      OUT="${2:-}"
      shift 2
      ;;
    --install)
      INSTALL_HOME=1
      shift
      ;;
    -h|--help)
      sed -n '2,8p' "$0"
      exit 0
      ;;
    *)
      echo "Unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

if [ "$(uname -s)" != "Darwin" ]; then
  echo "[build-cmio] skipping: macOS (Darwin) is required to build CoreMediaIO helper" >&2
  exit 0
fi

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

FRAMEWORKS=(
  -framework CoreMediaIO
  -framework AVFoundation
  -framework CoreImage
  -framework ImageIO
  -framework CoreMedia
  -framework CoreVideo
  -framework VideoToolbox
)

echo "[build-cmio] compiling arm64 slice..."
swiftc -O -target arm64-apple-macos12.0 "${FRAMEWORKS[@]}" "${SRC}" -o "${TMP_DIR}/aero-ios-cmio-arm64"

echo "[build-cmio] compiling x86_64 slice..."
swiftc -O -target x86_64-apple-macos12.0 "${FRAMEWORKS[@]}" "${SRC}" -o "${TMP_DIR}/aero-ios-cmio-x86_64"

mkdir -p "$(dirname "${OUT}")"
lipo -create -output "${OUT}" \
  "${TMP_DIR}/aero-ios-cmio-arm64" \
  "${TMP_DIR}/aero-ios-cmio-x86_64"
chmod 0755 "${OUT}"

if [ "${INSTALL_HOME}" = "1" ]; then
  mkdir -p "${HOME}/.aero-ios/bin"
  cp "${OUT}" "${HOME}/.aero-ios/bin/aero-ios-cmio"
  chmod 0755 "${HOME}/.aero-ios/bin/aero-ios-cmio"
  echo "[build-cmio] installed -> ${HOME}/.aero-ios/bin/aero-ios-cmio"
fi

echo "[build-cmio] universal binary ready -> ${OUT}"
lipo -info "${OUT}"
