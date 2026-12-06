# 发电报 (FaDianBao) v3.3 — 商业化私有安全即时通讯系统

**发电报 (FaDianBao)** 是一套完全自主可控、面向中国大陆网络全栈加速、支持万人大群 60fps 流畅运行与万人并发音视频秒开的全平台私有即时通讯解决方案：

- **商业桌面端 & 网页端 (`web-client/`)**：采用全新曜石黑立体纸飞机品牌视觉与 100% 简体中文极简界面；内置 **中国大陆全栈网络加速与离线秒开缓存**（单 RTT `/channels/bootstrap` + IndexedDB `<10ms` 秒开对话，后台开启全局防泄密自动实时清空）、**Windows Tauri v2 零报错网络自愈**（自动清理历史 `localhost` 缓存 + Rust `reqwest` 原生直连绕过故障系统代理 + 多线路并发测速择优），完整支持 **原生已读双对钩 (`✓ → ✓✓`)**、**HTTP 206 视频直连秒播**、内置零墙动态 GIF、云端贴纸收藏、单条消息翻译、未读 `@提及`/回应跳转、多头像相册、共同群组、多管理员细粒度权限与入群审批队列。
- **独立企业级 Web 管理后台 (`admin-web/`)**：React 19 + TypeScript + Tailwind v4 独立管理控制台（内嵌于后端 `/admin/`），内置 **31 项全功能总控开关**（WebSocket 毫秒级热下发至全端界面 + 服务端 `403` 硬拦截 + 管理员特权豁免）、**用户举报审核中心**（一键全端删违规消息/封禁踢下线/驳回）、**消息翻译引擎配置**（零密钥内置引擎或 DeepSeek/OpenAI/LibreTranslate 上游），并涵盖实时在线监控、一键生成测试账号、用户/群组治理、防撤回审计与审计日志。
- **万人大群高并发与音视频秒开后端 (`server/`)**：Go 1.24 + **内置 16 分片零拷贝全双工 WebSocket Hub (`/ws`，启用 RFC 7692 帧压缩 + 15s 心跳/假死补齐)** + PostgreSQL 16 双存储引擎，内置 **6 层万人并发媒体加速管线**（SHA-256 去重、纯 Go 三档图片金字塔、纯 Go MP4 `moov` FastStart 重排、HMAC 稳定签名、`50,000` 条 LRU 缓存与 HTTP `206` 分片流）、国内直连 STUN 与纯 Go 零墙动态 GIF 渲染，全面支持 **50,000+ 好友 / 50,000+ 群成员 / 百万消息**。
- **Android 手机端 (`client/`)**：Flutter 独立打包 `com.fadianbao.im`（`.apk`，`versionCode=8`），支持多线路容灾优选、高清层级图片加速与离线幂等队列。

## 安装包下载

- **Windows x64 桌面安装包（`.exe`）& Android APK**：https://github.com/qianshou330-cyber/fadianbao-im/releases/latest

## 开箱预置账号（默认可由环境变量覆盖）

| 角色 | 用户名 | 默认密码 | 说明 |
| --- | --- | --- | --- |
| 普通测试号 A | `test01` | `Test123456!` | 与 `test02` 已互加好友，同在「发电报在线测试群」 |
| 普通测试号 B | `test02` | `Test123456!` | 与 `test01` 可立即体验实时私聊、群聊、贴纸与音视频通话 |
| 超级管理员 | `admin` | `Admin123456!` | 登录独立管理后台 `/admin/`，支持 31 项功能总控、举报审核与账号生成 |

## 私有化部署方式

### 方式 1：自有 VPS Docker 一键部署
```bash
chmod +x deploy/one_click_deploy.sh
./deploy/one_click_deploy.sh
```
完整高并发与反 DDoS 隐身源站运维手册请参见 [`deploy/ANTI_DDOS_RUNBOOK.md`](deploy/ANTI_DDOS_RUNBOOK.md)。

### 方式 2：中国大陆专线级加速中继（CN2 GIA / HTTP3 QUIC / BBR + 自建 coturn）
如需将中国大陆三网晚高峰延迟压至 25~45ms 并保障对称 NAT 音视频 100% 穿透，可在香港 CN2 GIA / CMIN2 / 9929 或内地合规中继节点 1 分钟部署 [`deploy/china-relay/`](deploy/china-relay/README.md)（零迁移源站数据库）。

### 方式 3：Render / Hugging Face Spaces 单容器托管
仓库内置 [`render.yaml`](render.yaml) 与 [`deploy/hf-space/Dockerfile`](deploy/hf-space/Dockerfile)，导入即可启动单容器后端（内置 WebSocket 与 `/admin/` 后台）。

## 开源许可说明
- `web-client/` 基于开源项目 [`Ajaxy/telegram-tt`](https://github.com/Ajaxy/telegram-tt) 修改，完整保留 GPL-3.0-or-later 许可协议与原作者版权声明（详见 `web-client/LICENSE`）。
