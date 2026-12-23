#!/usr/bin/env bash
set -euo pipefail

# Nexora latest installer/updater
#
# Default behavior:
#   - Detect current OS/ARCH.
#   - Download latest GitHub Release archive.
#   - Install to ./nexora-install unless --dir is specified.
#   - Preserve existing .env, config.json and data/ when updating.
#   - If Release asset is unavailable, use --from-source to build from source.
#
# Examples:
#   bash scripts/install_latest.sh
#   bash scripts/install_latest.sh --dir /opt/nexora
#   bash scripts/install_latest.sh --from-source --web
#   bash scripts/install_latest.sh --repo zoreAI/nexora --dir ./app

REPO="${CHATGPT2API_INSTALL_REPO:-zoreAI/nexora}"
INSTALL_DIR="${CHATGPT2API_INSTALL_DIR:-$PWD/nexora-install}"
PORT="${CHATGPT2API_INSTALL_PORT:-}"
FROM_SOURCE=0
BUILD_WEB=0
SKIP_TESTS=0
START_AFTER_INSTALL=0
FORCE=0

usage() {
  cat <<'EOF'
Usage: scripts/install_latest.sh [options]

Options:
  --repo OWNER/REPO      GitHub repository. Default: zoreAI/nexora
  --dir PATH            Install directory. Default: ./nexora-install
  --port PORT           Explicitly override the deployment listening port.
  --from-source         Clone latest source and build locally if no release archive is used.
  --web                 Build frontend when using --from-source.
  --skip-tests          Skip go test ./... when using --from-source.
  --start               Start service after install by exec'ing start.sh.
  --force               Continue even if install dir has unknown files.
  -h, --help            Show this help.

Environment:
  CHATGPT2API_INSTALL_REPO   Same as --repo.
  CHATGPT2API_INSTALL_DIR    Same as --dir.
  CHATGPT2API_INSTALL_PORT   Same as --port.

Notes:
  - Existing .env, config.json and data/ are preserved during update.
  - Release mode reads VERSION from the latest release tag.
  - Release assets are named like nexora-v1.3.3-linux-amd64.tar.gz.
  - Source mode requires git, go, and optionally npm/node for --web.
EOF
}

log() { printf '==> %s\n' "$*"; }
warn() { printf '!! %s\n' "$*" >&2; }
fatal() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }

while [[ $# -gt 0 ]]; do
  case "$1" in
    --repo)
      REPO="${2:-}"; shift 2 ;;
    --dir)
      INSTALL_DIR="${2:-}"; shift 2 ;;
    --port)
      PORT="${2:-}"; shift 2 ;;
    --from-source)
      FROM_SOURCE=1; shift ;;
    --web)
      BUILD_WEB=1; shift ;;
    --skip-tests)
      SKIP_TESTS=1; shift ;;
    --start)
      START_AFTER_INSTALL=1; shift ;;
    --force)
      FORCE=1; shift ;;
    -h|--help)
      usage; exit 0 ;;
    *)
      fatal "Unknown option: $1" ;;
  esac
done

[[ -n "$REPO" ]] || fatal "--repo cannot be empty"
[[ "$REPO" == */* ]] || fatal "--repo must be OWNER/REPO"
INSTALL_DIR="$(mkdir -p "$(dirname "$INSTALL_DIR")" && cd "$(dirname "$INSTALL_DIR")" && pwd)/$(basename "$INSTALL_DIR")"

need_cmd() {
  command -v "$1" >/dev/null 2>&1 || fatal "Missing required command: $1"
}

os_arch() {
  local os arch
  case "$(uname -s)" in
    Linux) os="linux" ;;
    Darwin) os="darwin" ;;
    *) fatal "Unsupported OS: $(uname -s)" ;;
  esac
  case "$(uname -m)" in
    x86_64|amd64) arch="amd64" ;;
    aarch64|arm64) arch="arm64" ;;
    *) fatal "Unsupported architecture: $(uname -m)" ;;
  esac
  printf '%s %s\n' "$os" "$arch"
}

backup_existing_state() {
  local backup_dir="$1"
  mkdir -p "$backup_dir"
  if [[ -f "$INSTALL_DIR/config.json" ]]; then
    cp "$INSTALL_DIR/config.json" "$backup_dir/config.json"
  fi
  if [[ -f "$INSTALL_DIR/.env" ]]; then
    cp -p "$INSTALL_DIR/.env" "$backup_dir/.env"
  fi
  if [[ -d "$INSTALL_DIR/data" ]]; then
    cp -a "$INSTALL_DIR/data" "$backup_dir/data"
  fi
}

restore_existing_state() {
  local backup_dir="$1"
  if [[ -f "$backup_dir/config.json" ]]; then
    cp "$backup_dir/config.json" "$INSTALL_DIR/config.json"
  elif [[ ! -f "$INSTALL_DIR/config.json" && -f "$INSTALL_DIR/config.example.json" ]]; then
    cp "$INSTALL_DIR/config.example.json" "$INSTALL_DIR/config.json"
  fi
  if [[ -f "$backup_dir/.env" ]]; then
    cp -p "$backup_dir/.env" "$INSTALL_DIR/.env"
  fi
  if [[ -d "$backup_dir/data" ]]; then
    rm -rf "$INSTALL_DIR/data"
    cp -a "$backup_dir/data" "$INSTALL_DIR/data"
  else
    mkdir -p "$INSTALL_DIR/data"
  fi
}

check_install_dir() {
  if [[ ! -e "$INSTALL_DIR" ]]; then
    return
  fi
  [[ -d "$INSTALL_DIR" ]] || fatal "$INSTALL_DIR exists but is not a directory"
  if [[ "$FORCE" -eq 0 && ! -f "$INSTALL_DIR/start.sh" && ! -f "$INSTALL_DIR/bin/nexora" && ! -f "$INSTALL_DIR/nexora" && ! -f "$INSTALL_DIR/chatgpt2api-go" && ! -f "$INSTALL_DIR/chatgpt2api" ]]; then
    local count
    count="$(find "$INSTALL_DIR" -mindepth 1 -maxdepth 1 | wc -l | tr -d ' ')"
    if [[ "$count" != "0" ]]; then
      fatal "$INSTALL_DIR is not empty and does not look like a Nexora install dir. Use --force to continue."
    fi
  fi
}

install_from_release() {
  need_cmd curl
  need_cmd tar

  read -r os arch < <(os_arch)
  local latest_url release_tag version asset url
  log "Resolving latest release"
  if ! latest_url="$(curl -fsSL --retry 3 --retry-delay 2 -o /dev/null -w '%{url_effective}' "https://github.com/${REPO}/releases/latest")"; then
    warn "Could not resolve the latest release"
    return 1
  fi
  release_tag="${latest_url##*/}"
  if [[ "$latest_url" != "https://github.com/${REPO}/releases/tag/"* || -z "$release_tag" ]]; then
    warn "Latest release did not resolve to a release tag"
    return 1
  fi
  if ! version="$(curl -fsSL --retry 3 --retry-delay 2 "https://raw.githubusercontent.com/${REPO}/${release_tag}/VERSION")"; then
    warn "Could not read VERSION for release: $release_tag"
    return 1
  fi
  version="$(printf '%s' "$version" | tr -d '\r\n')"
  version="${version#v}"
  if [[ ! "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+([+-][0-9A-Za-z.+-]+)?$ ]]; then
    warn "Invalid VERSION for release: $release_tag"
    return 1
  fi
  asset="nexora-v${version}-${os}-${arch}.tar.gz"
  url="https://github.com/${REPO}/releases/download/${release_tag}/${asset}"
  local tmp archive extract_dir payload_dir backup_dir
  tmp="$(mktemp -d)"
  archive="$tmp/$asset"
  extract_dir="$tmp/extract"
  backup_dir="$tmp/backup"
  mkdir -p "$extract_dir"
  trap 'rm -rf "$tmp"; trap - RETURN' RETURN

  log "Downloading latest release asset: $url"
  if ! curl -fL --retry 3 --retry-delay 2 -o "$archive" "$url"; then
    warn "Release asset download failed: $asset"
    return 1
  fi

  log "Extracting archive"
  tar -xzf "$archive" -C "$extract_dir"
  payload_dir="$(find "$extract_dir" -mindepth 1 -maxdepth 1 -type d | head -n 1)"
  [[ -n "$payload_dir" ]] || fatal "Archive did not contain an install directory"

  check_install_dir
  backup_existing_state "$backup_dir"
  rm -rf "$INSTALL_DIR"
  mkdir -p "$INSTALL_DIR"
  cp -a "$payload_dir"/. "$INSTALL_DIR"/
  restore_existing_state "$backup_dir"
  chmod +x "$INSTALL_DIR/start.sh" 2>/dev/null || true
  chmod +x "$INSTALL_DIR/bin/nexora" 2>/dev/null || true
  find "$INSTALL_DIR/data/bin/curl-impersonate" -type f -exec chmod +x {} + 2>/dev/null || true
  return 0
}

install_from_source() {
  need_cmd git
  need_cmd go

  local tmp src backup_dir bin_name
  tmp="$(mktemp -d)"
  src="$tmp/src"
  backup_dir="$tmp/backup"
  trap 'rm -rf "$tmp"; trap - RETURN' RETURN

  log "Cloning latest source: https://github.com/${REPO}.git"
  git clone --depth 1 "https://github.com/${REPO}.git" "$src"
  cd "$src"

  if [[ "$SKIP_TESTS" -eq 0 ]]; then
    log "Running Go tests"
    go test ./...
  fi

  if [[ "$BUILD_WEB" -eq 1 ]]; then
    need_cmd npm
    log "Building frontend"
    make web
  elif [[ ! -d web_dist ]]; then
    warn "web_dist not found in source checkout; install will be API-only unless you use --web"
  fi

  log "Building backend"
  mkdir -p bin
  CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o bin/nexora ./cmd/server

  check_install_dir
  backup_existing_state "$backup_dir"
  rm -rf "$INSTALL_DIR"
  mkdir -p "$INSTALL_DIR/bin"
  cp bin/nexora "$INSTALL_DIR/bin/nexora"
  cp start.sh .env.example LICENSE VERSION GO_MIGRATION.md "$INSTALL_DIR"/ 2>/dev/null || true
  [[ -d web_dist ]] && cp -a web_dist "$INSTALL_DIR/web_dist"
  cat > "$INSTALL_DIR/config.example.json" <<'JSON'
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
  restore_existing_state "$backup_dir"
  chmod +x "$INSTALL_DIR/start.sh" "$INSTALL_DIR/bin/nexora" 2>/dev/null || true
}

main() {
  log "Repository: $REPO"
  log "Install dir: $INSTALL_DIR"

  if [[ "$FROM_SOURCE" -eq 1 ]]; then
    install_from_source
  else
    if ! install_from_release; then
      fatal "Could not install from latest release. Re-run with --from-source to build locally."
    fi
  fi

  log "Install/update complete"
  if [[ -f "$INSTALL_DIR/config.json" ]]; then
    log "Application settings: $INSTALL_DIR/config.json"
  else
    log "Application settings use defaults and will be saved by the management UI"
  fi
  log "Deployment: configure CHATGPT2API_AUTH_KEY and database settings in '$INSTALL_DIR/.env' or the process environment"
  log "Data dir: $INSTALL_DIR/data"
  if [[ -n "$PORT" ]]; then
    log "Run: cd '$INSTALL_DIR' && ./start.sh --port '$PORT'"
  else
    log "Run: cd '$INSTALL_DIR' && ./start.sh"
  fi

  if [[ "$START_AFTER_INSTALL" -eq 1 ]]; then
    cd "$INSTALL_DIR"
    if [[ -n "$PORT" ]]; then
      exec ./start.sh --port "$PORT"
    fi
    exec ./start.sh
  fi
}

main
