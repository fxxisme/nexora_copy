#!/bin/bash
set -e

# =============================================================
# Nexora 启动脚本
# =============================================================
# 用法:
#   ./start.sh              启动（自动构建+运行）
#   ./start.sh --build      强制重新构建
#   ./start.sh --curl       强制使用 curl-impersonate 模式
#   ./start.sh --tls        强制使用 tls-client 纯 Go 模式（默认）
#   ./start.sh --port 8080  自定义端口
#   ./start.sh --web        仅构建前端
#   ./start.sh --help       显示帮助
# =============================================================

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
cd "$SCRIPT_DIR"

# ---------- 默认值 ----------
PORT=""
TRANSPORT=""
BUILD_FRONTEND=false
WEB_ONLY=false
FORCE_BUILD=false
SHOW_HELP=false

# ---------- 解析参数 ----------
while [[ $# -gt 0 ]]; do
    case "$1" in
        --build)   FORCE_BUILD=true; shift ;;
        --curl)    TRANSPORT="curl-impersonate"; shift ;;
        --tls)     TRANSPORT="tls-client"; shift ;;
        --port)
            if [[ $# -lt 2 || ! "$2" =~ ^[0-9]+$ ]] || (( 10#$2 < 1 || 10#$2 > 65535 )); then
                echo "--port 需要填写 1–65535 的端口号"
                exit 1
            fi
            PORT="$2"; shift 2 ;;
        --web)     BUILD_FRONTEND=true; WEB_ONLY=true; FORCE_BUILD=true; shift ;;
        --help|-h) SHOW_HELP=true; shift ;;
        *)         echo "未知参数: $1"; exit 1 ;;
    esac
done

if $SHOW_HELP; then
    sed -n '/^# ============/,/^# ============/p' "$0" | grep '^#' | head -n -1
    exit 0
fi

# ---------- 构建 Go ----------
BIN="$SCRIPT_DIR/bin/nexora"
if [ ! -x "$BIN" ] || $FORCE_BUILD; then
    echo ">>> 构建 Go 后端..."
    mkdir -p bin
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "$BIN" ./cmd/server
    echo ">>> 构建完成: $BIN"
fi

# ---------- 构建前端 ----------
if $BUILD_FRONTEND; then
    if [ -d "$SCRIPT_DIR/web" ] && [ -f "$SCRIPT_DIR/web/package.json" ]; then
        echo ">>> 构建前端..."
        cd "$SCRIPT_DIR/web"
        if [ ! -d "node_modules" ]; then
            npm ci 2>/dev/null || npm install
        fi
        npm run build -- --webpack
        rm -rf "$SCRIPT_DIR/web_dist"
        cp -R out "$SCRIPT_DIR/web_dist"
        cd "$SCRIPT_DIR"
        echo ">>> 前端构建完成"
        if $WEB_ONLY; then
            exit 0
        fi
    else
        echo "!!! web/ 目录不存在，跳过前端构建"
        echo "!!! 确保 web_dist/ 已存在，或运行后端后无前端页面"
    fi
fi

# ---------- 环境变量 ----------
if [ -n "$PORT" ]; then
    export CHATGPT2API_ADDR=":$PORT"
fi
if [ -n "$TRANSPORT" ]; then
    export CHATGPT2API_UPSTREAM_TRANSPORT="$TRANSPORT"
fi

# 传输模式提示；下载策略由部署配置决定
if [ "$TRANSPORT" = "curl-impersonate" ]; then
    echo ">>> 传输模式: curl-impersonate"
elif [ "$TRANSPORT" = "tls-client" ]; then
    echo ">>> 传输模式: tls-client（纯 Go）"
else
    echo ">>> 传输模式: 读取启动环境或 .env，默认 tls-client"
fi

# 前端静态目录
if [ -d "$SCRIPT_DIR/web_dist" ]; then
    echo ">>> 前端: web_dist/ 存在"
else
    echo ">>> 前端: web_dist/ 不存在，仅 API 模式"
fi

# ---------- 启动 ----------
echo ">>> 部署配置: .env 或启动环境"
echo ">>> 应用设置: config.json（由管理页面维护）"
echo ">>> 监听地址以程序的 Nexora listening 日志为准"
echo ">>> 停止方式: Ctrl+C"
echo ""

exec "$BIN"
