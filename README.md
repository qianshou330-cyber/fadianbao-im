# 发电报 (FaDianBao) v3.4 — 商业旗舰版私有安全即时通讯系统

**发电报 (FaDianBao)** 是一套完全自主可控、100% 简体中文商业纯净、面向中国大陆网络全栈加速、支持万人大群 60fps 流畅运行与多人实时音视频的全平台私有即时通讯解决方案：

- **商业桌面端 & 网页端 (`web-client/`)**：采用全新曜石黑立体纸飞机品牌视觉与 **100% 简体中文商业纯净界面**（彻底清理所有外部生态付费墙、TON/Stars/广告等冗余入口）；全面落地 **服务端真全文与共享媒体历史检索**、**输入框实时网页链接预览**、**9 维度隐私/通知/壁纸/好友头像云端持久化**、**免二次门槛的一键直登与账号改密/本地锁屏 PIN**、**群内协作待办清单 (TodoList)**、**多人语音/视频群通话（内置 2~8 人零额外服务器 WebRTC Mesh + 桌面共享）**、**24 小时动态 Stories**、**频道/大群真实数据统计看板 (`LovelyChart`)**、**客服快捷回复与共享文件夹一键进多群**，以及 **VAPID Web Push + 桌面原生系统通知**；继续保留中国大陆网络全栈加速（单 RTT `/channels/bootstrap` + IndexedDB `<10ms` 秒开 + Windows Tauri Rust 原生网络兜底）与原生已读双对钩 (`✓ → ✓✓`)。
- **独立企业级 Web 管理后台 (`admin-web/`)**：React 19 + TypeScript + Tailwind v4 独立管理控制台（内嵌于后端 `/admin/`），升级至 **37 项全功能实时总控开关**（新增群通话、Stories、待办清单、快捷回复、共享文件夹与数据统计，WebSocket 毫秒级热下发 + 服务端 `403` 硬拦截 + 管理员特权豁免）、**用户举报审核中心**、**消息翻译引擎配置**，并涵盖实时在线监控、一键生成测试账号、用户/群组治理与防撤回审计。
- **万人大群高并发后端 (`server/`)**：Go 1.24 + **内置 16 分片零拷贝全双工 WebSocket Hub (`/ws`，RFC 7692 帧压缩 + 15s 心跳/假死补齐)** + PostgreSQL 16 双存储引擎，内置 **6 层万人并发媒体加速管线**、国内直连 STUN、纯 Go 零墙动态 GIF 与 ECDSA P-256 VAPID 推送密钥对，全面支持 **50,000+ 好友 / 50,000+ 群成员 / 百万消息**。
- **Android 手机端 (`client/`)**：Flutter 独立打包 `com.fadianbao.im`（`.apk`，`v3.4.0+9`），同步接入服务端真全文历史检索、云端隐私设置同步、公开群 `@短链` 直达与账号登录密码修改，支持多线路容灾优选与高清层级图片加速。

## 安装包下载

- **Windows x64 桌面安装包（`.exe`）& Android APK**：https://github.com/qianshou330-cyber/fadianbao-im/releases/latest

## 开箱预置账号（默认可由环境变量覆盖）

| 角色 | 用户名 | 默认密码 | 说明 |
| --- | --- | --- | --- |
| 普通测试号 A | `test01` | `Test123456!` | 与 `test02` 已互加好友，同在「发电报在线测试群」 |
| 普通测试号 B | `test02` | `Test123456!` | 与 `test01` 可立即体验私聊、群聊、待办清单、Stories 与多人语音群通话 |
| 超级管理员 | `admin` | `Admin123456!` | 登录独立管理后台 `/admin/`，支持 37 项功能总控、举报审核与账号生成 |

## 私有化部署方式

### 方式 1：自有 VPS Docker 一键部署
```bash
chmod +x deploy/one_click_deploy.sh
./deploy/one_click_deploy.sh
```
完整高并发与反 DDoS 隐身源站运维手册请参见 [`deploy/ANTI_DDOS_RUNBOOK.md`](deploy/ANTI_DDOS_RUNBOOK.md)。

### 方式 2：中国大陆专线级加速中继 & LiveKit SFU 千人语音扩容
- **中国大陆中继（CN2 GIA / HTTP3 QUIC / BBR + 自建 `coturn`）**：见 [`deploy/china-relay/`](deploy/china-relay/README.md)，1 分钟部署零迁移源站数据库。
- **千人大型语音频道 LiveKit SFU 扩容套件**：开箱内置 2~8 人 WebRTC Mesh 零额外服务器；当单房超 8 人时可按 [`deploy/livekit-sfu/`](deploy/livekit-sfu/README.md) 一键拉起 LiveKit SFU。

### 方式 3：Render / Hugging Face Spaces 单容器托管
仓库内置 [`render.yaml`](render.yaml) 与 [`deploy/hf-space/Dockerfile`](deploy/hf-space/Dockerfile)，导入即可启动单容器后端（内置 WebSocket 与 `/admin/` 后台）。

## 开源许可说明
- `web-client/` 基于开源项目 [`Ajaxy/telegram-tt`](https://github.com/Ajaxy/telegram-tt) 修改，完整保留 GPL-3.0-or-later 许可协议与原作者版权声明（详见 `web-client/LICENSE`）。
