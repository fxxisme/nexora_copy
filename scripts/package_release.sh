#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

TARGET_OS="${TARGET_OS:-linux}"
TARGET_ARCH="${TARGET_ARCH:-amd64}"
APP_NAME="nexora"
BIN_PATH="bin/${APP_NAME}-${TARGET_OS}-${TARGET_ARCH}"
BUILD_WEB=0
SKIP_TESTS=0

usage() {
  cat <<'EOF'
Usage: scripts/package_release.sh [options]

Options:
  --web         Rebuild frontend before packaging.
  --skip-tests  Skip go test ./....
  -h, --help    Show this help.

Environment:
  TARGET_OS     Target OS. Supported: linux, darwin. Default: linux.
  TARGET_ARCH   Target architecture. Supported: linux/amd64, linux/arm64, darwin/amd64. Default: amd64.

Output:
  release/nexora-v<VERSION>-<TARGET_OS>-<TARGET_ARCH>.tar.gz
  The archive directory uses the same name. Version is read from VERSION.
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --web)
      BUILD_WEB=1
      shift
      ;;
    --skip-tests)
      SKIP_TESTS=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "Unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

require_path() {
  local path="$1"
  local label="$2"
  if [[ ! -e "$path" ]]; then
    echo "Missing ${label}: ${path}" >&2
    exit 1
  fi
}

require_path "VERSION" "release version"
APP_VERSION="$(tr -d '\r\n' < VERSION)"
APP_VERSION="${APP_VERSION#v}"
if [[ ! "$APP_VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+([+-][0-9A-Za-z.+-]+)?$ ]]; then
  echo "Invalid release version in VERSION: expected a version such as 1.3.3 or 1.3.3-rc.1" >&2
  exit 1
fi
PACKAGE_NAME="${APP_NAME}-v${APP_VERSION}-${TARGET_OS}-${TARGET_ARCH}"
RELEASE_DIR="release/${PACKAGE_NAME}"
TARBALL="release/${PACKAGE_NAME}.tar.gz"

if [[ "$SKIP_TESTS" -eq 0 ]]; then
  echo "==> Running Go tests"
  go test ./...
fi

if [[ "$BUILD_WEB" -eq 1 ]]; then
  echo "==> Building frontend"
  make web
fi

require_path "web_dist" "frontend build output"
require_path "start.sh" "start script"
require_path ".env.example" "environment configuration template"
require_path "GO_MIGRATION.md" "GO_MIGRATION.md"
require_path "LICENSE" "LICENSE"

mkdir -p bin release

rm -rf "$RELEASE_DIR"
mkdir -p "$RELEASE_DIR/bin" "$RELEASE_DIR/data/bin/curl-impersonate"

TARGET_OS="$TARGET_OS" TARGET_ARCH="$TARGET_ARCH" \
  bash scripts/prepare_curl_impersonate.sh "$RELEASE_DIR/data/bin/curl-impersonate"

echo "==> Building ${TARGET_OS}/${TARGET_ARCH} binary"
GOOS="$TARGET_OS" GOARCH="$TARGET_ARCH" CGO_ENABLED=0 \
  go build -trimpath -ldflags='-s -w' -o "$BIN_PATH" ./cmd/server

cp "$BIN_PATH" "$RELEASE_DIR/bin/${APP_NAME}"
cp -R web_dist "$RELEASE_DIR/web_dist"

cp start.sh "$RELEASE_DIR/start.sh"
for file in .env.example GO_MIGRATION.md LICENSE VERSION; do
  if [[ -f "$file" ]]; then
    cp "$file" "$RELEASE_DIR/"
  fi
done

cat > "$RELEASE_DIR/config.example.json" <<'JSON'
{
  "proxy": "",
  "base_url": "",
  "image_account_remote_preflight": true,
  "image_success_cooldown_secs": 0,
  "image_candidate_limit": 20,
  "image_account_retries": 2,
  "image_result_timeout_secs": 300,
  "image_queue_timeout_secs": 0,
  "image_batch_concurrency": 3,
  "image_account_concurrency": 3
}
JSON

chmod +x "$RELEASE_DIR/start.sh" "$RELEASE_DIR/bin/${APP_NAME}"
find "$RELEASE_DIR/data/bin/curl-impersonate" -type f -exec chmod +x {} +

test -d "$RELEASE_DIR/web_dist"
test -f "$RELEASE_DIR/bin/${APP_NAME}"
test -n "$(find "$RELEASE_DIR/data/bin/curl-impersonate" -type f -print -quit)"

rm -f "$TARBALL"
echo "==> Creating tarball"
(
  cd release
  tar -czf "${PACKAGE_NAME}.tar.gz" "$PACKAGE_NAME"
)

SHA256="$(sha256sum "$TARBALL" | awk '{print $1}')"
BIN_SIZE="$(ls -lh "$BIN_PATH" | awk '{print $5}')"
TARBALL_SIZE="$(ls -lh "$TARBALL" | awk '{print $5}')"
FILE_COUNT="$(tar -tzf "$TARBALL" | wc -l | tr -d ' ')"

cat <<EOF
==> Package complete
Binary:   ${BIN_PATH} (${BIN_SIZE})
Tarball:  ${TARBALL} (${TARBALL_SIZE})
SHA256:   ${SHA256}
Files:    ${FILE_COUNT}
EOF
