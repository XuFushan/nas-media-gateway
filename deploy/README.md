# 影视管理平台 · 部署手册

适用：Debian / Ubuntu / 群晖 DSM / **飞牛 fnOS** / 其它能跑 Docker 的 Linux NAS。
目标：一次装好，之后全部在网页里操作。

---

## 0. 准备

| 项目 | 要求 |
|---|---|
| 系统 | 64 位 Linux（x86_64 或 arm64） |
| Docker | 20.10+，含 `docker compose` v2 |
| 端口 | `9527`（管理界面 + strm 播放）、`18096`（Emby 播放反代） |
| 磁盘 | 放 config 的目录可写；strm 目录和 Emby 媒体库共用 |
| 网络 | NAS 能访问 115（`webapi.115.com`、`proapi.115.com`、`cdnfhnfile.115cdn.net`） |

检查环境：

```bash
docker -v
docker compose version
```

---

## 1. 放置文件

把整个「影视管理平台」文件夹传到 NAS，例如：

| 系统 | 建议位置 |
|---|---|
| Debian | `/data/app/nasmanager` |
| 群晖 | `/volume1/docker/nasmanager` |
| **飞牛** | `/vol1/1000/docker/nasmanager` |

目录结构应该是：

```
影视管理平台/
├── src/                  源码（main.go / web/ …）
├── deploy/               部署文件
│   ├── Dockerfile        多阶段构建，不需要宿主机装 Go
│   ├── docker-compose.yml 通用
│   ├── fnos-compose.yml  飞牛专用
│   ├── .env.example      目录/版本配置
│   └── build.sh          Debian 本地编译方式（可选）
├── 使用说明书.html        功能说明，也可在线看 <http://NAS:9527/manual.html>
└── VERSION.txt
```

---

## 1.5 不想用 Docker？Windows 直接运行

包里自带编译好的 Windows 版，**不需要装 Go、不需要 Docker**：

```
deploy\windows\
  ├── gateway.exe            单文件，约 6.9 MB
  ├── start.bat              双击启动
  └── README-Windows.md      详细说明
```

用法：双击 `start.bat` → 浏览器打开 <http://127.0.0.1:9527>。

首次运行会自动生成 `config.json`，端口、目录都在里面改。CPU / 内存 / 磁盘 / 网卡 / 电池
这些设备状态在 Windows 上走 Win32 API，实测可用（见 `deploy\windows\README-Windows.md`）。

---

## 2. 构建镜像

### 通用（推荐）

```bash
cd /path/to/影视管理平台
docker build -f deploy/Dockerfile -t nasmanager:1.54.0 .
```

首次会拉 `golang:1.24-alpine` 和 `alpine:3.20` 两个基础镜像，约 300 MB 下载量。
构建完的镜像约 **10 MB**（`scratch` 基础镜像 + 静态二进制）。

> 如果拉取慢，可以先配置国内镜像加速，或在构建时加
> `--build-arg GOPROXY=https://goproxy.cn,direct`（Dockerfile 里已默认用 goproxy.cn）。

### 飞牛 fnOS

飞牛自带的 Docker 面板不能直接 build 本地目录，用 SSH 跑一次：

```bash
# 1. 开启飞牛的 SSH（设置 → 远程访问 → SSH）
ssh <你的用户名>@<飞牛IP>
sudo -i

# 2. 进到程序目录并构建
cd /vol1/1000/docker/nasmanager
docker build -f deploy/Dockerfile -t nasmanager:1.54.0 .

# 3. 确认镜像在
docker images | grep nasmanager
```

之后打开飞牛网页「Docker → Compose → 新增」，把 `deploy/fnos-compose.yml` 的内容粘进去即可（不用命令行）。

---

## 3. 启动

### 通用 / Debian

```bash
cd /path/to/影视管理平台
cp deploy/.env.example deploy/.env
vi deploy/.env          # 改 DATA_DIR、STRM_DIR

docker compose -f deploy/docker-compose.yml up -d
```

### 群晖 DSM

1. Container Manager → 项目 → 新增，路径选到 `影视管理平台` 目录
2. 或者 SSH：
   ```bash
   cd /volume1/docker/nasmanager
   docker compose -f deploy/docker-compose.yml up -d --build
   ```

### 飞牛 fnOS

```bash
cd /vol1/1000/docker/nasmanager
docker compose -f deploy/fnos-compose.yml up -d
```

或者在飞牛「Docker → Compose」里粘贴 `fnos-compose.yml` 的内容，点「启动」。

---

## 4. 验证

```bash
docker ps | grep nas-manager
curl -s http://127.0.0.1:9527/health      # 应返回 ok
ss -lntp | grep -E '9527|18096'           # 两个端口都在监听
```

浏览器打开 **`http://<NAS-IP>:9527`**，能看到「设备状态」页就说明通了。

---

## 5. 首次配置（全在网页里）

1. **网盘凭据** → 「获取二维码」→ 选登录端 → 手机 115 App 扫码
   - 扫码成功后会自动新建一条 `Cookie_N`
   - 若已从别处拿到开放平台令牌，手动添加一条，客户端选「115 开放平台（Token）」，填 **refresh_token**
2. **生成 strm** → 选网盘目录、选本地保存路径（容器内 `/strm` 对应的目录）→ 填对外地址 `http://<NAS-IP>:9527` → 保存
3. 点「测试连接」确认凭据有效，再点「立即生成 strm」
4. **Emby 服务器** → 填 Emby 地址和 API Key（Emby → 设置 → API 密钥 → 新建）
   - 反代端口默认 `18096`，所有服务器共用
   - strm 前缀填 **Emby 那边**看到的 strm 目录，例如 Emby 容器把 `/vol1/1000/media/strm` 挂到 `/mnt/strm`，这里就填 `/mnt/strm`

---

## 6. 接到 Emby

1. Emby → 媒体库 → 新增媒体库 → 类型「电影 / 电视节目」→ 文件夹选 **strm 输出目录**
2. 播放方式二选一：
   - **302 直连**（推荐）：strm 里写 `/play/`，播放器直接去 115 CDN 取流，NAS 只回一个跳转
   - **NAS 中转**：strm 里写 `/stream/`，流量经 NAS 转发（115 直连不通时的后备）
3. 想用「本地播放器」按钮：客户端地址改用 `http://<NAS-IP>:18096`（反代端口）

---

## 7. 目录与端口对照

| 容器内 | 宿主机（示例） | 说明 |
|---|---|---|
| `/app` | `/data/app/gateway` | `config.json`、`strm-index.json` |
| `/strm` | `/data/strm` | 生成的 `.strm` 文件 |
| `/host` | `/`（只读） | 读磁盘容量、CPU、电池 |

| 端口 | 用途 |
|---|---|
| 9527 | 管理界面、`/play`、`/stream` |
| 18096 | Emby 播放反代（302 + 页面注入） |

---

## 8. 常见问题

**Q：构建时卡在拉取 golang 镜像**
换镜像源，或在本机先 `docker pull golang:1.24-alpine` 再构建。

**Q：`docker compose` 报 `unknown flag --build`**
是老版本 `docker-compose`（v1）。升级到 v2，或改用 `docker-compose -f ... up -d --build`。

**Q：启动后打不开 9527**
- `network_mode: host` 时 `ports` 无效，直接访问宿主机 IP
- 确认没有别的程序占用 9527：`ss -lntp | grep 9527`

**Q：设备状态页磁盘容量是 0**
说明 `/:/host:ro` 没挂上，检查 compose 里的这一行。

**Q：飞牛里路径不存在**
先在飞牛「文件管理」里建好 `docker/nasmanager/data` 和 `media/strm` 两个目录，再启动。

**Q：升级**
替换 `src/` 后重新 `docker build`，再 `docker compose up -d --force-recreate gateway`。
`config.json` 在 `/app` 里，不会丢。

**Q：备份**
只需备份 `DATA_DIR`（config.json）和 `STRM_DIR`（strm 文件可重新生成，可不备）。

---

## 9. 卸载

```bash
docker compose -f deploy/fnos-compose.yml down     # 换你用哪个文件
docker rmi nasmanager:1.54.0
```

数据在宿主目录，删容器不影响。

---

## 10. 主机维护（合盖 / 屏幕 / 看门狗 / 唤醒）

这些是**宿主机层面**的配置，跟容器无关。完整说明见在线说明书第 7 章
<http://NAS的IP:9527/manual.html#s7>。

| 项目 | 一句话 |
|---|---|
| 合盖关屏 | 只写背光 `bl_power`，不碰显示管线；合盖不休眠 |
| TTY 面板 | tty1 常驻状态面板，`Ctrl+Alt+F2` 切登录终端 |
| 看门狗 | `RuntimeWatchdogSec=30s`，卡死自动重启 |
| 心跳日志 | `/var/log/heartbeat.log` 每分钟一行，用于定位卡死时刻 |
| 网络唤醒 | `ethtool -s enp0s31f6 wol g`，MAC 见说明书 7.5 |

### 如果装在飞牛 / 群晖上

容器部署不受影响，但**合盖关屏、TTY 面板、看门狗这些只对 Debian 宿主机有效**——
它们是直接操作宿主机的 `/sys`、`systemd`。飞牛/群晖的宿主机是封闭系统，不建议改。

只有 **WOL** 可以在飞牛/群晖上照做（在它们的系统里配 `ethtool` 或网卡设置）。

### BIOS 两项建议（笔记本当 NAS 才有）

```
Config → Power    → Power On with AC Attach = Enabled   来电自动开机
Config → Network  → Wake On LAN             = Enabled   允许远程唤醒
```