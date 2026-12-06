# 发电报 (FaDianBao) LiveKit SFU 千人语音/视频房扩容套件

发电报 `v3.4.0` 默认内置 **零额外服务器 WebRTC Mesh 多人音视频引擎**，开箱即支持 **2~8 人** 群语音、高清视频与桌面共享，无需额外安装任何媒体服务器。

当业务发展到 **20~1000 人大型语音频道 / 直播连麦** 时，可随时使用本目录的一键 Docker 套件接入 LiveKit SFU。

## 快速部署步骤

1. **修改密钥**：编辑 [`livekit.yaml`](./livekit.yaml)，将 `keys` 替换为随机生成的 API Key 与 32 位以上 Secret。
2. **放行防火墙端口**：
   - `TCP 7880`（信令 HTTP/WebSocket，可经 Nginx 反代开启 WSS）
   - `TCP 7881`（WebRTC TCP Fallback，穿透大陆严格企业 NAT）
   - `UDP 50000-50200`（音视频 RTP/RTCP 媒体流）
3. **一键启动**：
   ```bash
   export LIVEKIT_NODE_IP=<你的服务器公网IP>
   docker compose up -d
   ```
4. **对接发电报后端**：
   在发电报服务端环境变量中注入：
   ```bash
   LIVEKIT_URL=wss://livekit.your-domain.com
   LIVEKIT_API_KEY=<你的API_KEY>
   LIVEKIT_API_SECRET=<你的API_SECRET>
   ```
   重启 `fadianbao-server` 后，单房人数超过 8 人时自动无缝切换至 SFU 轨道。
