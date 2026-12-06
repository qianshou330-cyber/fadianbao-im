#!/usr/bin/env bash
set -euo pipefail

# 发电报 (FaDianBao) v3.0 一键部署脚本
# 单容器包含：Go REST API + 原生 WebSocket 实时聊天 Hub (/ws) + 独立管理后台 (/admin/) + 持久化快照 + 默认测试账号 test01/test02

APP_PORT="${APP_PORT:-8080}"
DATA_DIR="${DATA_DIR:-/opt/fadianbao-data}"
ADMIN_PASS="${ADMIN_PASS:-Admin123456!}"
TEST_PASS="${TEST_PASS:-Test123456!}"
JWT_SECRET="${JWT_SECRET:-$(openssl rand -hex 32 2>/dev/null || head -c 32 /dev/urandom | xxd -p -c 64)}"

echo "=== [1/3] 准备持久化数据目录: ${DATA_DIR} ==="
mkdir -p "${DATA_DIR}/media"

echo "=== [2/3] 构建发电报 v3.0 单容器镜像 ==="
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
docker build -t fadianbao-server:v3.0 "${REPO_ROOT}/server"

echo "=== [3/3] 启动容器 fadianbao-server (端口 ${APP_PORT}) ==="
docker rm -f fadianbao-server >/dev/null 2>&1 || true
docker run -d \
  --name fadianbao-server \
  --restart unless-stopped \
  -p "${APP_PORT}:8080" \
  -v "${DATA_DIR}:/data" \
  -e PORT="8080" \
  -e WUKONG_API_URL="" \
  -e DATA_FILE="/data/state.json" \
  -e MEDIA_DIR="/data/media" \
  -e SEED_TEST_ACCOUNTS="true" \
  -e TEST_ACCOUNT_PASSWORD="${TEST_PASS}" \
  -e ADMIN_USERNAME="admin" \
  -e ADMIN_PASSWORD="${ADMIN_PASS}" \
  -e JWT_SECRET="${JWT_SECRET}" \
  fadianbao-server:v3.0

echo ""
echo "✅ 发电报 v3.0 后端部署完成！"
echo "  - 健康检查:     http://127.0.0.1:${APP_PORT}/api/v1/health"
echo "  - 独立管理后台: http://127.0.0.1:${APP_PORT}/admin/"
echo "  - 管理员账号:   admin / ${ADMIN_PASS}"
echo "  - 测试账号 A:   test01 / ${TEST_PASS}"
echo "  - 测试账号 B:   test02 / ${TEST_PASS}"
echo "  - 客户端接入:   在网页端或 Windows EXE 登录页设置服务器地址为您的公网域名或 http://<IP>:${APP_PORT}"
