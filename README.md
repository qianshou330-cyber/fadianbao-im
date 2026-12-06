# 发电报 (FaDianBao) v3.0 — 官方 1:1 前端内核 + 独立管理后台 + 私有高可用即时通讯系统

**发电报 (FaDianBao)** 是一套完全自主可控、零连接 Telegram 官方服务器的私有化多端即时通讯系统：

- **官方 1:1 桌面端 & 网页端 (`web-client/`)**：基于官方开源 **Telegram Web A (`Ajaxy/telegram-tt`, GPLv3)** 打造 1:1 像素与动效复刻（涂鸦壁纸、昼夜切换、桌面拖拽多图原图/压缩/相册发送、30 枚 60fps `.tgs` 动态贴纸、单发大 Emoji 动画、语音倍速、多条置顶、日历跳转、链接富预览），并通过 **Tauri v2** 打包为轻量化原生 **Windows x64 `.exe` 安装包**。
- **独立企业级 Web 管理后台 (`admin-web/`)**：React 19 + TypeScript + Tailwind v4 独立控制台（同时内嵌于后端 `/admin/` 与 GitHub Pages `/admin/`），支持仪表盘实时在线监控、**一键生成互加好友普通测试账号**、用户封禁/踢下线/重置密码、群组与频道公告治理、防撤回审计库导出、邀请码与策略配置、公共贴纸包与热更新发版。
- **全功能单容器私有后端 (`server/`)**：Go 1.24 + **内置全双工 WebSocket Hub (`/ws`)** + 原子 JSON 快照 / PostgreSQL 16 双引擎（可选挂载 WuKongIM v3 集群），开箱预置 `test01` / `test02` 双普通测试账号（已互加好友并加入测试论坛群），支持 1v1 WebRTC 音视频通话与屏幕共享、在线状态/正在输入、多设备会话管理、阅后即焚、广播频道评论与论坛话题。
- **Android 手机端 (`client/`)**：Flutter 3.50 独立打包 `com.fadianbao.im`（`.apk`），内置抗 DDoS Ed25519 多信标自动优选切线与离线幂等补发队列。

## 免费在线入口与安装包下载

- **官方 1:1 网页聊天端（GitHub Pages）**：https://qianshou330-cyber.github.io/fadianbao-im/
- **独立 Web 管理后台（GitHub Pages）**：https://qianshou330-cyber.github.io/fadianbao-im/admin/
- **Windows x64 安装包（`.exe`）& Android APK 下载**：https://github.com/qianshou330-cyber/fadianbao-im/releases/latest

> 支持分享带节点参数的快捷链接给朋友：`https://qianshou330-cyber.github.io/fadianbao-im/?server=https://你的后端地址`，打开自动填入节点地址，零配置登录聊天！

## 开箱预置账号（默认可由环境变量修改）

| 角色 | 用户名 | 默认密码 | 说明 |
| --- | --- | --- | --- |
| 普通测试号 A | `test01` | `Test123456!` | 与 `test02` 已互加好友，同在「发电报在线测试群」 |
| 普通测试号 B | `test02` | `Test123456!` | 与 `test01` 可立即体验实时私聊、群聊、贴纸与音视频通话 |
| 超级管理员 | `admin` | `Admin123456!` | 登录 `/admin/` 独立后台，支持「一键生成测试账号」 |

## 三种部署私有后端方式（含 $0 免费方案）

### 方式 1：Render 免费云托管一键部署（推荐，零成本）
仓库根目录已内置 [`render.yaml`](render.yaml)，在 [Render](https://render.com) 导入本仓库即可自动构建单容器 HTTPS/WSS 后端（内含 `/ws` 与 `/admin/`）。

### 方式 2：Hugging Face Spaces 免费 Docker（2 vCPU / 16 GB RAM）
仓库内置 [`deploy/hf-space/Dockerfile`](deploy/hf-space/Dockerfile)（监听 7860 端口），创建 Docker Space 上传即可免费运行。

### 方式 3：自有 VPS 一键 Docker 启动
```bash
chmod +x deploy/one_click_deploy.sh
./deploy/one_click_deploy.sh
```
完整高并发 WuKongIM + PostgreSQL + 反 DDoS 隐身源站部署请参见 [`deploy/ANTI_DDOS_RUNBOOK.md`](deploy/ANTI_DDOS_RUNBOOK.md)。

## 开源许可说明
- `web-client/` 基于 [`Ajaxy/telegram-tt`](https://github.com/Ajaxy/telegram-tt) 修改，完整保留 GPL-3.0-or-later 许可协议与原作者版权声明（详见 `web-client/LICENSE`）。
