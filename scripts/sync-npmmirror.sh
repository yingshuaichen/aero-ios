#!/usr/bin/env sh
# Trigger hot upstream sync on npmmirror (CN mirror) for `aero-ios` and its platform packages.

set -eu

REGISTRY_DIRECT="${NPMMIRROR_SYNC_BASE:-https://registry-direct.npmmirror.com}"
DRY_RUN=0
TMP_BODY=""

cleanup() {
  if [ -n "${TMP_BODY}" ] && [ -f "${TMP_BODY}" ]; then
    rm -f "${TMP_BODY}"
  fi
}
trap cleanup EXIT INT TERM HUP

for arg in "$@"; do
  case "$arg" in
    --dry-run) DRY_RUN=1 ;;
    -h|--help) echo "Usage: $0 [--dry-run]"; exit 0 ;;
    *) echo "Unknown argument: $1" >&2; exit 2 ;;
  esac
done

PACKAGES="
aero-ios-darwin-arm64
aero-ios-darwin-x64
aero-ios-linux-x64
aero-ios-linux-arm64
aero-ios
"

FAILED=0
for pkg in $PACKAGES; do
  url="${REGISTRY_DIRECT}/${pkg}/sync?sync_upstream=true"
  if [ "$DRY_RUN" -eq 1 ]; then
    echo "[dry-run] PUT ${url}"
    continue
  fi
  echo "[sync] Requesting npmmirror sync for ${pkg}..."
  TMP_BODY=$(mktemp)
  if ! http_code=$(curl -sS --connect-timeout 10 --max-time 30 -o "$TMP_BODY" -w "%{http_code}" -X PUT "$url"); then
    http_code="000"
  fi
  body=$(cat "$TMP_BODY" 2>/dev/null || true)
  rm -f "$TMP_BODY"
  TMP_BODY=""
  case "$http_code" in
    200|201|202) echo "[sync] OK (${http_code}) ${pkg}: ${body}" ;;
    *) echo "[sync] FAILED (${http_code}) ${pkg}: ${body}" >&2; FAILED=$((FAILED + 1)) ;;
  esac
done

[ "$FAILED" -eq 0 ]
