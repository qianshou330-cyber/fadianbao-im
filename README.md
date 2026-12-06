# 发电报 (FaDianBao) v3.2 — 商业化私有安全即时通讯系统

**发电报 (FaDianBao)** 是一套完全自主可控、支持万人大群 60fps 流畅运行与万人并发音视频秒开的全平台私有即时通讯解决方案：

- **商业桌面端 & 网页端 (`web-client/`)**：采用全新曜石黑立体纸飞机品牌视觉与极简纯净登录界面，完整支持 **原生已读双对钩 (`✓ → ✓✓`) 实时翻勾与刷新持久化**、**HTTP 206 视频直连分片秒播与首帧封面瞬显**、桌面拖拽多图「压缩发送 / 无损原图文件发送 / 合并相册」、30 枚 60fps `.tgs` 动态贴纸、语音倍速播放、云端草稿多端同步、会话置顶/归档/静音/标未读、定时消息、按日期跳转、群已读名单、消息编辑/转发/多条置顶、投票与话题分区，并通过 **Tauri v2** 打包为原生 **Windows x64 `.exe` 安装包**。
- **独立企业级 Web 管理后台 (`admin-web/`)**：React 19 + TypeScript + Tailwind v4 独立管理控制台（内嵌于后端 `/admin/`），内置 **26 项全功能总控开关**（WebSocket 毫秒级热下发至全端界面 + 服务端 `403` 硬拦截 + 管理员特权豁免），并涵盖实时在线监控、一键生成互加好友测试账号、用户封禁/踢线/改密、群组与频道治理、防撤回审计库导出、邀请码策略与审计日志追踪。
- **万人大群高并发与音视频秒开后端 (`server/`)**：Go 1.24 + **内置 16 分片零拷贝全双工 WebSocket Hub (`/ws`)** + PostgreSQL 16 / 原子快照双存储引擎，内置 **6 层万人并发媒体加速管线**（SHA-256 内容寻址去重、纯 Go 三档图片金字塔 `32px/480px/1280px/原图`、纯 Go MP4 `moov` FastStart 前置重排、HMAC 稳定签名链接、`50,000` 条零 DB 命中 LRU 元数据缓存、HTTP `206` 分片流与可插拔 `MEDIA_CDN_BASE_URL`），全面支持 **50,000+ 好友 / 50,000+ 群成员 / 百万消息** 与万人大群首读防风暴推送。
- **Android 手机端 (`client/`)**：Flutter 独立打包 `com.fadianbao.im`（`.apk`），支持多线路容灾优选、高清层级图片加速与离线幂等队列。

## 安装包下载

- **Windows x64 桌面安装包（`.exe`）& Android APK**：https://github.com/qianshou330-cyber/fadianbao-im/releases/latest

## 开箱预置账号（默认可由环境变量覆盖）

| 角色 | 用户名 | 默认密码 | 说明 |
| --- | --- | --- | --- |
| 普通测试号 A | `test01` | `Test123456!` | 与 `test02` 已互加好友，同在「发电报测试群」 |
| 普通测试号 B | `test02` | `Test123456!` | 与 `test01` 可立即体验实时私聊、群聊、贴纸与音视频通话 |
| 超级管理员 | `admin` | `Admin123456!` | 登录独立管理后台 `/admin/`，支持 26 项功能总控与测试账号生成 |

## 私有化部署方式

### 方式 1：自有 VPS Docker 一键部署
```bash
chmod +x deploy/one_click_deploy.sh
./deploy/one_click_deploy.sh
```
完整高并发与反 DDoS 隐身源站运维手册请参见 [`deploy/ANTI_DDOS_RUNBOOK.md`](deploy/ANTI_DDOS_RUNBOOK.md)。

### 方式 2：Render / Hugging Face Spaces 单容器托管
仓库内置 [`render.yaml`](render.yaml) 与 [`deploy/hf-space/Dockerfile`](deploy/hf-space/Dockerfile)，导入即可启动单容器后端（内置 WebSocket 与 `/admin/` 后台）。

## 开源许可说明
- `web-client/` 基于开源项目 [`Ajaxy/telegram-tt`](https://github.com/Ajaxy/telegram-tt) 修改，完整保留 GPL-3.0-or-later 许可协议与原作者版权声明（详见 `web-client/LICENSE`）。
