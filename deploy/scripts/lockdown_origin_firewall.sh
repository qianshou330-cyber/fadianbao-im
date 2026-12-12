#!/usr/bin/env bash
# 发电报 (FaDianBao) 隐藏源站一键锁死公网防火墙脚本
# 警告：执行前请先确认你的管理 SSH IP 或 WireGuard/Tailscale 隧道已畅通，避免把自己锁在外面！
set -euo pipefail

ADMIN_CIDR="${ADMIN_CIDR:-}"
PRIVATE_MESH_IF="${PRIVATE_MESH_IF:-wg0}" # 如使用 Tailscale 可改为 tailscale0
EDGE_RELAY_CIDRS="${EDGE_RELAY_CIDRS:-}"  # 可选逗号分隔的可信边缘转发/高防回源网段

if [[ $EUID -ne 0 ]]; then
  echo "请使用 sudo 运行本脚本"
  exit 1
fi

echo "==> 1. 重置并设置 UFW 默认策略：拒绝一切公网入站，放行出站"
ufw --force reset
ufw default deny incoming
ufw default allow outgoing

if [[ -n "$ADMIN_CIDR" ]]; then
  echo "==> 2. 放行管理员白名单网段 SSH: $ADMIN_CIDR"
  ufw allow from "$ADMIN_CIDR" to any port 22 proto tcp
else
  echo "==> 2. [提醒] 未传 ADMIN_CIDR，暂时保留公网 22 端口（建议配置 Tailscale 后执行 ufw delete allow 22/tcp）"
  ufw allow 22/tcp
fi

echo "==> 3. 放行私网加密隧道网卡 ($PRIVATE_MESH_IF) 访问源站内部网关 18080 与 MTProto 18802"
ufw allow in on "$PRIVATE_MESH_IF" to any port 18080 proto tcp
ufw allow in on "$PRIVATE_MESH_IF" to any port 18802 proto tcp

if [[ -n "$EDGE_RELAY_CIDRS" ]]; then
  IFS=',' read -ra _cidrs <<< "$EDGE_RELAY_CIDRS"
  for cidr in "${_cidrs[@]}"; do
    cidr="${cidr// /}"
    [[ -z "$cidr" ]] && continue
    echo "==> 3b. 放行边缘回源网段 ($cidr) 访问 18080/18802"
    ufw allow from "$cidr" to any port 18080 proto tcp
    ufw allow from "$cidr" to any port 18802 proto tcp
  done
fi

echo "==> 4. 启用防火墙并打印规则（注意：80/443/5100/5200/8080/18802 均未对公网直接开放！）"
ufw --force enable
ufw status verbose
