# 发电报 (FaDianBao) 永不断线·抗 DDoS 与防封域名生产运维实战手册

## 一、核心原则：为什么这套架构可以「一劳永逸」？

1. **源站 IP 绝对隐身**：跑 PostgreSQL、WuKongIM、Go API 的核心源站**永远不绑业务域名、防火墙封死全部公网业务端口（80/443/5100/5200/8080）**，只通过 `cloudflared` 出站隧道或 WireGuard 加密私网回源。攻击者永远查不到源站真实 IP。
2. **边缘入口可随时丢弃**：前方挂 **Cloudflare Tunnel（免费无限流）**、**腾讯 EdgeOne / 阿里云 ESA**、或 **30 元/月廉价边缘肉盾转发机**。任一边缘节点或域名被打死/被封，真实业务与数据纹丝不动。
3. **客户端 Ed25519 签名防封自愈**：客户端内置你的 Ed25519 公钥，断线 3 秒自动并发竞速切换备用入口；就算全部老域名失效，客户端会自动从多路信标（公开 GitHub Release + 加速镜像 / R2 / OSS / DoH TXT）拉取你新签发的 `routes.signed.json`，验签通过后 **免重登、不丢聊天记录自动切入新入口**。

---

## 二、首次上线 10 分钟 Checklist

### 第 1 步：在自己离线电脑上生成 Ed25519 签名密钥对（仅需一次）
```bash
cd server
go run ./cmd/route-signer keygen --out ~/fadianbao-route-keys.json
```
- **铁律**：`private_key_b64` 只留在你自己离线电脑或密码管理器里，**绝不上传服务器或 GitHub 仓库**！
- 将输出的 `public_key_b64` 写入 `client/brand/brand.yaml` 的 `route_public_key_b64`（重新发版后生效）。

### 第 2 步：源站零端口隐身部署（零额外成本方案 A）
1. 在 Cloudflare Zero Trust → `Networks → Tunnels` 新建隧道，绑定你的 **2 个不同域名**（例如 `im1.domain-a.com` 与 `im2.domain-b.net`）均指向 `http://caddy-internal:80`。
2. 在源站复制 `.env` 并启动隐身编排：
   ```bash
   cd deploy
   docker compose -f docker-compose.stealth.yml up -d --build
   sudo bash scripts/lockdown_origin_firewall.sh
   ```
3. 可选叠加方案 B（国内极速高防）：在 1~2 台香港/日本/国内高防轻量机部署 `deploy/edge-relay/Caddyfile.edge`，经 WireGuard/Tailscale 加密转发至源站 `18080` 端口。

### 第 3 步：签发并发布签名路由表 `routes.signed.json`
编写 `routes.raw.json`：
```json
{
  "schema_version": 1,
  "cluster_id": "fdb-prod-main",
  "revision": 1,
  "endpoints": [
    { "id": "cf-primary", "name": "主线路 (Cloudflare/EdgeOne)", "api_url": "https://im1.domain-a.com", "ws_url": "wss://im1.domain-a.com/ws", "priority": 10 },
    { "id": "cf-backup", "name": "备用线路 A (独立域名)", "api_url": "https://im2.domain-b.net", "ws_url": "wss://im2.domain-b.net/ws", "priority": 20 },
    { "id": "relay-hk", "name": "备用肉盾节点 (香港)", "api_url": "https://hk.domain-c.org", "ws_url": "wss://hk.domain-c.org/ws", "priority": 30 }
  ],
  "beacon_urls": [
    "https://github.com/qianshou330-cyber/fadianbao-im/releases/latest/download/routes.signed.json"
  ]
}
```
签名并校验：
```bash
go run ./cmd/route-signer sign --key ~/fadianbao-route-keys.json --in routes.raw.json --out routes.signed.json
go run ./cmd/route-signer verify --pub "<你的公钥>" --in routes.signed.json
```
把 `routes.signed.json` 放到三处即可实现全网永不失联：
1. 源站 `deploy/routes.signed.json`（在线客户端立即同步）
2. 公开 GitHub Release 附件（或对象存储 R2/OSS 静态地址）
3. 可选：在备用域名 DNS 上配置一条 TXT 记录（客户端通过 `1.1.1.1` / `223.5.5.5` DoH 查询绕过本地 DNS 污染）

---

## 三、遭遇 DDoS 或域名被封时的 3 分钟应急 SOP

- **场景 1：单个域名被封或单台边缘机被打死**
  - **你什么都不用做！** 客户端 3 秒内自动并发测速切到第 2/3 条备用线路，切线期间发送的消息进入本地 Outbox 队列自动幂等补发，客户零感知。
- **场景 2：所有旧域名同时失效**
  1. 在 Cloudflare/EdgeOne 或新买边缘机挂上新域名 `im-new.domain-d.com`；
  2. 修改 `routes.raw.json`（**务必将 `revision` 加 1**，防止客户端防回滚机制忽略）；
  3. 跑 `route-signer sign` 签发新版 `routes.signed.json` 上传到 GitHub Release / OSS；
  4. 所有存量客户端 5 秒内自动拉取、验签、切入新域名，**客户无需重装、无需重输地址、无需重新登录**！
- **场景 3：极端情况整台源站宕机或被云商清退**
  1. 新开任意一台 Linux VPS 安装 Docker；
  2. 执行 `deploy/backup/backup_and_restore.sh restore <最新加密备份文件名>` 恢复数据库与聊天媒体；
  3. 用相同的 `CLUSTER_ID` 和 `JWT_SECRET` 启动服务，签发新版 `routes.signed.json`，10 分钟满血复活！
