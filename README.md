# 发电报 (FaDianBao) — 私有化多端即时通讯系统

**发电报** 是一套完全自主可控、脱离 Telegram 官方生态的私有化即时通讯系统，涵盖：
- **私有化后端**：`WuKongIM v3.0.0`（单 Go 二进制零中间件高并发消息引擎）+ 自有 Go 1.24 业务 API（`server/`）+ `PostgreSQL 16` + Docker Compose 一键部署（`deploy/`）。
- **双端统一客户端**：`Flutter 3.50` 一套代码输出 **Windows 桌面端（`.exe` 安装包 + 绿色版）** 与 **Android 手机端（`.apk`）**。

## 核心定制能力
- **品牌独立化与一键换标**：修改 `client/brand/brand.yaml` 与 `client/brand/logo_source.png`，执行 `python3 scripts/generate_icons.py && dart run scripts/apply_brand.dart`。
- **多账号工作区**：基于 `WuKongEasySDK.createInstance()` 物理隔离本地 SQLite 与长连接；Windows 左侧账号轨并行保活实时显示红点，Android 独立库秒切且支持开关全活。
- **防撤回与本地永久留存**：服务端 PostgreSQL 永久审计留痕；客户端拦截撤回保留原文并标注「已撤回 · 本地留存」，支持后台切换「全员可见 / 仅管理员可见」，支持会话记录导出为 HTML / TXT / JSON。
- **标签分组与快捷群发台**：自定义分组/标签云同步；群发支持同时勾选私聊与群聊、插入 `{nickname}` 变量、套用常用话术模板、附带图文/文件、可调发送节流与进度追踪。
- **独立自更新与本地锁屏**：内置 SHA-256 校验的 Windows `.exe` / Android `.apk` 自更新流程，以及本地 PIN 密码锁屏与闲置自动锁。
- **开箱即用本地体验模式**：安装客户端后即便暂未部署服务器，点击登录页「一键进入本地完整体验工作区」即可体验全部双账号、防撤回、分组与群发功能。

## 一键部署私有后端

```bash
cd deploy
cp .env.example .env
# 按需修改 .env 中的 PUBLIC_API_URL / PUBLIC_WS_URL / JWT_SECRET / 管理员密码
docker compose up -d --build
```

默认服务端口：
- `8080`：`im-api` 业务 REST 接口与媒体/更新下载（健康检查 `/api/v1/health`）
- `5200`：`WuKongIM v3` WebSocket 实时长连接网关
- `5100`：`WuKongIM v3` TCP 网关
- 初始超级管理员：`admin` / `Admin123456!`（可通过 `.env` 覆盖），初始邀请码：`FDB2026`

## 生产 HTTPS/WSS 部署
参考 `deploy/Caddyfile.example` 配置域名自动签发 TLS 证书，客户端填入 `https://your-domain` 与 `wss://your-domain/ws` 即可。
