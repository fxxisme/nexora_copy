#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

TARGET_OS="${TARGET_OS:-linux}"
TARGET_ARCH="${TARGET_ARCH:-amd64}"
CURL_IMPERSONATE_VERSION="${CURL_IMPERSONATE_VERSION:-v0.6.1}"
CACHE_ROOT="${CURL_IMPERSONATE_CACHE_DIR:-${ROOT_DIR}/public/curl-impersonate}"
ARCHIVE_DIR="${CURL_IMPERSONATE_CACHE_DIR:-${ROOT_DIR}/public}"
DESTINATION="${1:-}"

if [[ "$DESTINATION" == "--help" || "$DESTINATION" == "-h" ]]; then
  cat <<'EOF'
Usage: bash scripts/prepare_curl_impersonate.sh [destination]

Downloads curl-impersonate archives into public/ and extracts them into
public/curl-impersonate/. An existing local archive is reused.
An existing complete cache is reused. An optional destination receives a copy.

Environment:
  TARGET_OS                    linux (default) or darwin.
  TARGET_ARCH                  amd64 (default) or arm64; darwin supports amd64.
  CURL_IMPERSONATE_VERSION     Dependency version. Default: v0.6.1.
  CURL_IMPERSONATE_CACHE_DIR   Override the local cache root.
EOF
  exit 0
fi
if [[ $# -gt 1 ]]; then
  echo "Expected at most one destination directory" >&2
  exit 2
fi

case "${TARGET_OS}/${TARGET_ARCH}" in
  linux/amd64) PLATFORM="x86_64-linux-gnu" ;;
  linux/arm64) PLATFORM="aarch64-linux-gnu" ;;
  darwin/amd64) PLATFORM="x86_64-macos" ;;
  *)
    echo "Unsupported package target: ${TARGET_OS}/${TARGET_ARCH}. Supported targets are linux/amd64, linux/arm64, and darwin/amd64." >&2
    exit 2
    ;;
esac

ASSET="curl-impersonate-${CURL_IMPERSONATE_VERSION}.${PLATFORM}.tar.gz"
ARCHIVE_PATH="${ARCHIVE_DIR}/${ASSET}"
CACHE_DIR="${CACHE_ROOT}/${CURL_IMPERSONATE_VERSION}/${TARGET_OS}-${TARGET_ARCH}"
LOCK_DIR="${CACHE_DIR}.lock"
STAGING_DIR=""
LOCK_OWNED=0

has_binary() {
  [[ -n "$(find "$1" -type f \( -name 'curl_edge101' -o -name 'curl_chrome116' -o -name 'curl-impersonate-chrome' -o -name 'curl-impersonate' \) -size +0c -print -quit)" ]]
}

cache_ready() {
  [[ -f "${CACHE_DIR}/.asset" ]] &&
    [[ "$(< "${CACHE_DIR}/.asset")" == "$ASSET" ]] &&
    has_binary "$CACHE_DIR"
}

cleanup() {
  if [[ -n "$STAGING_DIR" ]]; then
    rm -rf "$STAGING_DIR"
  fi
  if [[ "$LOCK_OWNED" -eq 1 ]]; then
    rmdir "$LOCK_DIR"
  fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

mkdir -p "$(dirname "$CACHE_DIR")"
WAITED=0
while ! cache_ready; do
  if mkdir "$LOCK_DIR" 2>/dev/null; then
    LOCK_OWNED=1
    break
  fi
  if [[ "$WAITED" -ge 300 ]]; then
    echo "Timed out waiting for curl-impersonate cache lock: ${LOCK_DIR}" >&2
    exit 1
  fi
  sleep 1
  WAITED=$((WAITED + 1))
done

if ! cache_ready; then
  STAGING_DIR="$(mktemp -d "${CACHE_DIR}.tmp.XXXXXX")"
  mkdir -p "${STAGING_DIR}/files"
  DOWNLOADED=0
  if [[ -s "$ARCHIVE_PATH" ]] && tar -tzf "$ARCHIVE_PATH" >/dev/null 2>&1; then
    echo "==> Using local curl-impersonate archive: ${ARCHIVE_PATH}"
    cp "$ARCHIVE_PATH" "${STAGING_DIR}/download.tar.gz"
  else
    echo "==> Downloading curl-impersonate: ${ASSET}"
    curl -fsSL --retry 3 --connect-timeout 15 --max-time 300 \
      "https://github.com/lwthiker/curl-impersonate/releases/download/${CURL_IMPERSONATE_VERSION}/${ASSET}" \
      -o "${STAGING_DIR}/download.tar.gz"
    DOWNLOADED=1
  fi
  tar -xzf "${STAGING_DIR}/download.tar.gz" -C "${STAGING_DIR}/files"
  if ! has_binary "${STAGING_DIR}/files"; then
    echo "Missing curl-impersonate executable in downloaded package" >&2
    exit 1
  fi
  find "${STAGING_DIR}/files" -type f -exec chmod +x {} +
  if [[ "$DOWNLOADED" -eq 1 ]]; then
    mv "${STAGING_DIR}/download.tar.gz" "$ARCHIVE_PATH"
  fi
  printf '%s\n' "$ASSET" > "${STAGING_DIR}/files/.asset"
  rm -rf "$CACHE_DIR"
  mv "${STAGING_DIR}/files" "$CACHE_DIR"
fi

echo "==> Using cached curl-impersonate: ${CACHE_DIR}"
if [[ -n "$DESTINATION" ]]; then
  mkdir -p "$DESTINATION"
  cp -R "${CACHE_DIR}/." "${DESTINATION}/"
  rm -f "${DESTINATION}/.asset"
  echo "==> Copied curl-impersonate to ${DESTINATION}"
fi
