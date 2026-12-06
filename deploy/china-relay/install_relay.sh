#!/usr/bin/env bash
set -euo pipefail

# 发电报 (FaDianBao) v3.3.0 中国大陆加速中继一键部署脚本
# 适用系统: Ubuntu 22.04/24.04 或 Debian 12 (内核 >= 5.15，支持 TCP BBR + Nginx HTTP/3)

: "${RELAY_DOMAIN:?请设置 RELAY_DOMAIN，例如 export RELAY_DOMAIN=im.yourdomain.com}"
: "${ORIGIN_UPSTREAM:?请设置 ORIGIN_UPSTREAM，例如 export ORIGIN_UPSTREAM=http://1.2.3.4:18800}"
LETSENCRYPT_EMAIL="${LETSENCRYPT_EMAIL:-admin@${RELAY_DOMAIN}}"

ORIGIN_SCHEME="http"
ORIGIN_HOSTPORT="${ORIGIN_UPSTREAM#http://}"
if [[ "${ORIGIN_UPSTREAM}" == https://* ]]; then
  ORIGIN_SCHEME="https"
  ORIGIN_HOSTPORT="${ORIGIN_UPSTREAM#https://}"
fi
ORIGIN_HOSTPORT="${ORIGIN_HOSTPORT%%/*}"

echo "==> [1/4] 开启 Linux 内核 TCP BBR + fq 拥塞控制与大并发 Socket 参数..."
cat >/etc/sysctl.d/99-fadianbao-china-bbr.conf <<'SYSCTL'
net.core.default_qdisc = fq
net.ipv4.tcp_congestion_control = bbr
net.core.rmem_max = 16777216
net.core.wmem_max = 16777216
net.ipv4.tcp_rmem = 4096 87380 16777216
net.ipv4.tcp_wmem = 4096 65536 16777216
net.ipv4.tcp_fastopen = 3
net.ipv4.tcp_mtu_probing = 1
net.ipv4.tcp_slow_start_after_idle = 0
net.core.somaxconn = 32768
SYSCTL
sysctl --system >/dev/null
echo "    当前拥塞算法: $(sysctl -n net.ipv4.tcp_congestion_control)"

echo "==> [2/4] 安装 Nginx (支持 HTTP/3 QUIC) 与 Certbot..."
apt-get update -qq
apt-get install -y -qq nginx certbot python3-certbot-nginx curl ca-certificates

echo "==> [3/4] 申请 Let's Encrypt TLS 证书 (${RELAY_DOMAIN})..."
systemctl stop nginx || true
certbot certonly --standalone --non-interactive --agree-tos \
  -m "${LETSENCRYPT_EMAIL}" -d "${RELAY_DOMAIN}"

echo "==> [4/4] 渲染加速中继配置并启动 Nginx..."
mkdir -p /var/cache/nginx/fdb_relay_media
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
sed \
  -e "s|__RELAY_DOMAIN__|${RELAY_DOMAIN}|g" \
  -e "s|__ORIGIN_SCHEME__|${ORIGIN_SCHEME}|g" \
  -e "s|__ORIGIN_HOSTPORT__|${ORIGIN_HOSTPORT}|g" \
  "${SCRIPT_DIR}/nginx-relay-bbr-http3.conf" \
  >/etc/nginx/conf.d/fadianbao-china-relay.conf

nginx -t
systemctl enable --now nginx
systemctl reload nginx

echo ""
echo "================================================================="
echo "  发电报中国大陆加速中继已上线!"
echo "  访问地址: https://${RELAY_DOMAIN}/"
echo "  回源节点: ${ORIGIN_UPSTREAM}"
echo "  防火墙请放行: TCP 80/443, UDP 443 (HTTP/3 QUIC), UDP/TCP 3478 (coturn)"
echo "================================================================="
