# 发电报（FaDianBao）服务器无缝迁移操作手册

本手册用于将发电报服务端从测试服务器完整迁移至正式生产服务器（或新 IP / 域名），**无需重新编译 Windows 客户端 `FaDianBao.exe`**，且所有账号、聊天记录、图片文件、MTProto 登录态与自动更新链路无缝延续。

## 必须迁移的 5 项核心资产

| 资产 | 路径 | 说明 |
| --- | --- | --- |
| PostgreSQL 数据库 | `fadianbao.sql` | 包含所有账号、群组、消息、防撤回记录、已读/反应、`mtproto_auth_keys`、`mtproto_msg_ids`、`mtproto_file_ids` |
| 密钥目录 | `/opt/fadianbao/keys/` | **最关键**：保留 `mtproto_rsa_private.pem` 与更新签名密钥，老客户端无需重登即可平滑切线 |
| 媒体文件 | `/opt/fadianbao/media/` | 所有历史图片、头像、语音、文档原始字节 |
| 安装包与热更新目录 | `/opt/fadianbao/downloads/` | `tdesktop/current`、`current6`、安装包与热更新增量包 |
| 运行配置与二进制 | `.env` / `docker-compose.yml` / `im-api` / `web_dist` | 服务编排、Web 前端与 Nginx 配置 |

## 一键迁移步骤（约 3~5 分钟）

### 1. 在旧服务器导出全量迁移包

```bash
chmod +x deploy/migrate_export.sh
sudo ./deploy/migrate_export.sh
```

脚本会生成 `/tmp/fadianbao-migration-<时间戳>.tar.gz` 与 `.sha256` 校验文件。

### 2. 传输至新服务器

```bash
scp /tmp/fadianbao-migration-*.tar.gz* root@<新服务器IP>:/tmp/
```

### 3. 在新服务器一键导入并切换地址

推荐使用固定域名（如 `im.yourdomain.com`），后续换机只需修改 DNS A 记录（TTL 60s）：

```bash
chmod +x deploy/migrate_import.sh
sudo ./migrate_import.sh /tmp/fadianbao-migration-<时间戳>.tar.gz <新域名或新IP> 18800 18802 http
```

### 4. 客户端无重编译切换方式（3 种任选）

1. **域名切换（最推荐）**：将域名 A 记录指向新服务器 IP，客户端 60 秒内自动重连，零人工干预。
2. **本地配置文件 `fdb_server.json`（无需重打包）**：在 `FaDianBao.exe` 同级目录放置 `fdb_server.json`，重启客户端即刻生效：
   ```json
   {
     "mtproto_host": "YOUR_NEW_SERVER_IP_OR_DOMAIN",
     "mtproto_port": 18802,
     "update_url_prefix": "http://YOUR_NEW_SERVER_IP_OR_DOMAIN:18800/downloads/tdesktop"
   }
   ```
3. **Ed25519 签名远程路由清单 `routes.json`**：使用 `server/cmd/route-signer` 签署包含 `mtproto_host` / `mtproto_port` / `update_url_prefix` 的清单并托管至对象存储或 CDN，客户端内置公钥验签后自动热切线路。

### 5. 切流验证清单

- `curl -fsS http://<新地址>:18800/healthz` 返回 `200 OK`
- `curl -fsS http://<新地址>:18800/downloads/tdesktop/current` 返回最新版本号
- 确认防火墙放行 TCP `18800`（HTTP/Web/管理后台）与 TCP `18802`（MTProto 2.0 桌面端）
- 使用测试账号登录桌面端，验证历史聊天记录、图片、动态贴纸与自动更新均正常
