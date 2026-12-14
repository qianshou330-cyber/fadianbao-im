#!/usr/bin/env bash
# 发电报 (FaDianBao) v4.6.5 隐藏源站一键真锁源防火墙脚本（UFW + iptables DOCKER-USER 链）
# 警告：执行前请先确认你的管理 SSH IP 或 WireGuard/Tailscale 隧道已畅通，避免把自己锁在外面！
# 注意：Docker 默认会在 iptables DOCKER 链做 DNAT 并绕过 UFW；必须同时加固 DOCKER-USER 链 + 云厂商安全组！
set -euo pipefail

ADMIN_CIDR="${ADMIN_CIDR:-}"
PRIVATE_MESH_IF="${PRIVATE_MESH_IF:-wg0}" # 如使用 Tailscale 可改为 tailscale0
EDGE_RELAY_CIDRS="${EDGE_RELAY_CIDRS:-}"  # 可选逗号分隔的可信边缘转发/高防回源网段
PUBLIC_IF="${PUBLIC_IF:-$(ip route show default 2>/dev/null | awk '/default/ {print $5; exit}')}"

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

echo "==> 4. 加固 iptables DOCKER-USER 链（彻底封堵 Docker -p 绕过 UFW 暴露公网端口！）"
if command -v iptables >/dev/null 2>&1; then
  # 确保 DOCKER-USER 链存在
  iptables -N DOCKER-USER 2>/dev/null || true
  iptables -F DOCKER-USER

  # 放行已建立连接与本地回环/私网隧道
  iptables -A DOCKER-USER -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN
  iptables -A DOCKER-USER -i lo -j RETURN
  if [[ -n "$PRIVATE_MESH_IF" ]]; then
    iptables -A DOCKER-USER -i "$PRIVATE_MESH_IF" -j RETURN
  fi

  # 放行可信边缘转发/高防回源白名单网段
  if [[ -n "$EDGE_RELAY_CIDRS" ]]; then
    IFS=',' read -ra _docker_cidrs <<< "$EDGE_RELAY_CIDRS"
    for cidr in "${_docker_cidrs[@]}"; do
      cidr="${cidr// /}"
      [[ -z "$cidr" ]] && continue
      iptables -A DOCKER-USER -s "$cidr" -j RETURN
    done
  fi

  # 拒绝公网网卡直连任何容器发布端口（80/443/5100/5200/8080/18080/18802）
  if [[ -n "$PUBLIC_IF" ]]; then
    echo "    -> 锁死公网网卡 ($PUBLIC_IF) 上的 DOCKER-USER 入站转发"
    iptables -A DOCKER-USER -i "$PUBLIC_IF" -p tcp -m multiport --dports 80,443,5100,5200,8080,18080,18802 -j DROP
    iptables -A DOCKER-USER -i "$PUBLIC_IF" -m conntrack --ctstate NEW -j DROP
  else
    echo "    -> [警告] 未检测到默认公网网卡 PUBLIC_IF，请手工传入 PUBLIC_IF=eth0 后重跑以启用 DOCKER-USER 封堵"
  fi
  iptables -A DOCKER-USER -j RETURN
fi

echo "==> 5. 建议同步应用抗 SYN Flood 内核参数：cp deploy/sysctl/99-fdb-antiddos.conf /etc/sysctl.d/ && sysctl --system"
echo "==> 6. 启用 UFW 并打印当前状态（注意：务必在云厂商控制台安全组同步仅放行白名单源！）"
ufw --force enable
ufw status verbose
if command -v iptables >/dev/null 2>&1; then
  iptables -L DOCKER-USER -n -v --line-numbers
fi
