# 发电报 (FaDianBao) v3.3.0 中国大陆专线级加速中继部署套件

当现有源站节点在晚高峰出现电信/联通/移动跨境丢包、需要一劳永逸将中国大陆用户的延迟压低至 **25~45ms**、并支持 **HTTPS + HTTP/3 (QUIC 0-RTT)** 与 **WebRTC 语音/视频 100% 穿透** 时，可任意采购一台香港 CN2 GIA / CMIN2 / 9929 或内地合规中继节点（Ubuntu 22.04/24.04 或 Debian 12，推荐内核 ≥ 5.15），1 分钟一键部署本套件。

## 架构优势（零迁移数据库，源站无感接入）

```
中国大陆三网用户 (Web / Windows EXE / Android APK)
   │  TLS 1.3 + HTTP/3 (QUIC 0-RTT) + TCP BBR + Gzip
   ▼
[香港 CN2 GIA / CMIN2 / 9929 加速入口节点] (本套件部署)
   ├── 静态资源 / 1MB 热点媒体分片缓存（就近直出，0 回源）
   ├── WebSocket 长连接复用 + RFC 7692 帧压缩回源
   └── 自建 coturn TURN/STUN 中继（解决对称 NAT 音视频通话）
   │  内网/高速线路长连接池 (keepalive 64)
   ▼
[原有发电报源站节点]（数据库与文件完全不动，零迁移成本）
```

## 快速部署（1 分钟）

1. 准备域名并解析 `A` 记录到中继服务器公网 IP（例如 `im.yourdomain.com`）。
2. 在中继节点执行：

```bash
export RELAY_DOMAIN="im.yourdomain.com"
export ORIGIN_UPSTREAM="http://<你的源站IP>:18800"
export LETSENCRYPT_EMAIL="ops@yourdomain.com"
export TURN_SECRET="替换为32位随机密钥"
sudo -E bash install_relay.sh
```

3. 将新域名配置为客户端多线路容灾入口（GitHub Actions Secrets）：
   - `FDB_DEFAULT_SERVER_URL`: `https://im.yourdomain.com`
   - `FDB_DEFAULT_SERVER_URLS`: `https://im.yourdomain.com,https://backup.yourdomain.com`（逗号分隔，客户端启动自动并发测速并锁定最快节点）

4. 在源站 `.env` 中配置自建 TURN，让中国大陆 4G/5G/企业内网语音视频通话 100% 接通：

```bash
ICE_SERVERS_JSON='[{"urls":["stun:stun.miwifi.com:3478","stun:stun.qq.com:3478","turn:im.yourdomain.com:3478?transport=udp","turn:im.yourdomain.com:3478?transport=tcp"],"username":"fadianbao","credential":"<TURN_SECRET>"}]'
```

## 文件说明

- `install_relay.sh`: 一键开启 Linux 内核 TCP BBR + fq 队列调优、安装支持 HTTP/3 的 Nginx、签发 Let's Encrypt 证书并渲染反向代理配置。
- `nginx-relay-bbr-http3.conf`: 针对中国大陆晚高峰弱网优化的 Nginx HTTP/2 + HTTP/3 (QUIC) + `proxy_cache` 1MB 分片防雪崩缓存模板。
- `docker-compose.coturn.yml`: 独立 `coturn` STUN/TURN 语音视频中继容器编排文件。
