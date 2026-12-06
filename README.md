# 影视管理平台

一套跑在个人 NAS 上的轻量管理面板，包含系统状态监控和「115 网盘 → Emby」流媒体网关。

- 单个 Go 静态二进制，零第三方依赖（仅 `rsc.io/qr` 用于生成二维码）
- 容器镜像约 10 MB，常驻内存 < 10 MB
- 同一个端口同时提供 Web 界面、API 和 strm 播放跳转
- 支持 **Linux（Docker / 飞牛 / 群晖）** 和 **Windows（免安装 exe）**

---

## 文档索引

| 文档 | 内容 |
|---|---|
| `使用说明书.html` / 在线 `/manual.html` | 功能说明、字段解释、常见问题、**主机维护（第 7 章）** |
| `部署说明.md` / `deploy/README.md` | Docker / 飞牛 / 群晖 / Windows 部署，端口、目录、排错 |
| `deploy/windows/README-Windows.md` | Windows 版专用说明 |

---

## 最近更新（v1.58.0）

- **日志**：最新在最上面，从新到旧；内容不变不重绘，轮询 5 秒
- **Emby 服务器**：名称可自定义，重名自动加后缀；反代端口全局唯一（18096）
- **播放**：302 直连实测可用，NAS 流量降到 0；本地播放器强制走直连
- **桌面端**：Emby 页面注入 9 种播放器按钮（PotPlayer/VLC/MPV/IINA/Infuse/MX Player…）
- **Windows 版**：CPU/内存/磁盘/网卡/电池全部走 Win32 API，实测可用
- **主机维护**：合盖只关背光（不再碰 fbcon，修掉一次整机卡死）、tty1 状态面板、硬件看门狗、心跳日志、WOL
- **播放令牌**：功能已下线，strm 地址不再带 `?k=`
## 目录结构

```
影视管理平台/
├── README.md              本文件
├── 使用说明书.html         完整使用文档（浏览器打开，带可跳转目录）
├── VERSION.txt            版本与构建信息
├── src/                   Go 源码
│   ├── main.go            主程序：HTTP 服务、115 客户端、strm 生成、配置管理
│   ├── sysinfo.go         系统指标采集（CPU/内存/磁盘/网络/电池）
│   ├── qrcode.go          115 扫码登录（网页/iOS/Android）
│   ├── go.mod
│   └── web/               内嵌前端
│       ├── index.html     管理界面
│       ├── manual.html    使用说明书（同时内嵌进二进制）
│       └── favicon.svg    站点图标
└── deploy/
    ├── Dockerfile         构建镜像（scratch 基础，约 10MB）
    ├── docker-compose.yml 完整编排（Emby + 网关）
    └── build.sh           一键构建脚本
```

## 功能

### 概览
- CPU 使用率 + 最近 2 分钟曲线
- 内存 / swap 用量
- 磁盘：`/` 和 `/data` 两个文件系统
- 网络：实时上下行速率 + 曲线
- **电池**：电量、充电状态、功率、剩余容量、电压
- **网口**：每块物理网卡的连接状态、协商速率、IPv4、MAC、累计收发

### 影视网关
- 多凭据管理（Cookie_1、Cookie_2…），支持 115 网页版 / iOS / Android / 开放平台
- 扫码登录，自动绑定设备类型，**界面永不显示明文**
- 115 目录树浏览，可视化选择 strm 生成起点
- 定时生成 / 手动生成 / 清理失效 strm
- 生成完成自动通知 Emby 刷新媒体库
- `/play/<pickcode>?k=<token>` 实时换 115 直链并 302 跳转

### 日志
内存保留最近 500 条，界面展示 200 条。

## 构建

在 NAS（Debian 13）上：

```bash
cd deploy
sudo bash build.sh
```

脚本会：编译静态二进制 → 附带 CA 证书和时区数据 → 构建 scratch 镜像。

依赖：`golang-go`（apt 可装）、`docker`。

## 部署

```bash
mkdir -p /data/app/gateway
cp deploy/docker-compose.yml /data/app/
cd /data/app && docker compose up -d
```

访问 `http://<NAS-IP>:9527`。

## 端口

| 端口 | 服务 |
|---|---|
| 9527 | 影视管理平台 + strm 播放网关 |
| 8096 | Emby |
| 7890 | Clash 代理 |
| 22 | SSH |

## 凭据分工（重要）

系统把凭据分成两个角色，对应两个下拉框：

| 角色 | 推荐凭据 | 说明 |
|---|---|---|
| **生成时使用** | 115 网页版 / iOS / Android cookie | 只需列目录，扫码即可获得 |
| **播放（自动）** | **115 开放平台 access_token** | 系统自动取第一条 open 凭据；`/open/ufile/downurl` 无大小限制，且不依赖浏览器会话 |

原因：115 的 CDN（`cdnfhnfile.115.com`）会校验浏览器会话 cookie，扫码得到的 4 键 cookie 缺少 JS 签名项（如 `__puus`），
请求会返回 `403 {"message":"no cookie value"}`。因此播放必须走开放平台接口。

## 已知限制

1. **115 网页接口对大文件有限制**。实测 18 GB 的文件返回 `msg_code 50028`（"请使用115电脑端下载"）。这是 115 侧限制，与 cookie、代理无关。解法：换 1080p 资源，或改用开放平台 `access_token`（`/open/ufile/downurl` 无此限制）。
2. **开放平台需要 AppID**。115 的 `qrcodeapi` 只对 web/ios/android 签发二维码，`/api/1.0/open/1.0/token` 返回 404，所以开放平台只能手动填 token。
3. **115 单设备限制**。扫码绑定 iOS 会把手机上已登录的 iOS 端踢下线，这是 115 的策略。

## 安全说明

- 凭据只存在 `/data/app/gateway/config.json`，权限 600，仅 root 可读
- 所有 API（`/api/config`）只返回 `set: true/false`，不返回任何明文
- 仅监听内网，无对外认证（请勿把 9527 直接映射到公网）
- 容器只读挂载宿主根 `/:/host:ro` 用于统计磁盘用量
