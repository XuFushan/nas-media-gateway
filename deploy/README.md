# 影视管理平台 · 部署手册

适用：Debian / Ubuntu / 群晖 DSM / **飞牛 fnOS** / 其它能跑 Docker 的 Linux NAS。
目标：一次装好，之后全部在网页里操作。

> 仓库里**没有 `src/` 目录**，Go 源码就在根目录。下面所有路径都按仓库根目录说明。

---

## 0. 准备

| 项目 | 要求 |
|---|---|
| 系统 | 64 位 Linux（x86_64 或 arm64） |
| Docker | 20.10+，含 `docker compose` v2 |
| 端口 | 默认 `9527`（管理界面 + strm 播放）、`18096`（Emby 播放反代）；**都可改**，见第 7 节 |
| 磁盘 | 放 config 的目录可写；strm 目录和 Emby 媒体库共用 |
| 网络 | NAS 能访问 115（`webapi.115.com`、`proapi.115.com`、`cdnfhnfile.115cdn.net`） |

检查环境：

```bash
docker -v
docker compose version
```

---

## 1. 放置文件

把仓库放到 NAS 上，例如：

| 系统 | 建议位置 |
|---|---|
| Debian | `/data/app/gateway-go` |
| 群晖 | `/volume1/docker/nasmanager` |
| **飞牛** | `/vol1/1000/docker/nasmanager` |

目录结构应该是：

```
gateway-go/
├── *.go                   源码（main.go / auth.go / httpapi.go …）
├── web/                   前端（index.html / login.html / manual.html）
├── deploy/
│   ├── Dockerfile         多阶段构建，宿主机不需要装 Go
│   ├── docker-compose.yml 本地构建镜像的编排
│   ├── ghcr-compose.yml   直接用 GHCR 已发布镜像
│   ├── fnos-compose.yml   飞牛专用（GHCR 镜像）
│   ├── .env.example       目录/版本配置
│   └── build.sh           Debian 本地编译方式（可选）
├── Dockerfile             预编译产物镜像
├── Dockerfile.ci          CI 用源码构建镜像
└── VERSION.txt
```

> 只想要「拉现成镜像运行」的话，其实只需要 `deploy/ghcr-compose.yml` 一个文件，不需要整份源码。

---

## 1.5 不想用 Docker？Windows 直接运行

**发布包**里带有编译好的 Windows 版（仓库不含编译产物），不需要装 Go、不需要 Docker：

```
deploy\windows\
  ├── gateway.exe            单文件
  ├── start.bat              双击启动
  └── README-Windows.md      详细说明
```

用法：双击 `start.bat` → 浏览器打开 <http://127.0.0.1:9527>。

首次运行会自动生成 `config.json`，端口、目录都在里面改。CPU / 内存 / 磁盘 / 网卡 / 电源
这些设备状态在 Windows 上走 Win32 API（见 `deploy\windows\README-Windows.md`）。

---

## 2. 构建镜像

### 方式 A：直接用已发布的镜像（推荐）

```bash
cd /data/app
cp /path/to/gateway-go/deploy/ghcr-compose.yml .
docker compose pull
docker compose up -d
```

镜像来自 `ghcr.io/xufushan/nas-media-gateway:latest`（公开，免登录拉取），每次 CI 构建成功后自动更新。

### 方式 B：本机构建（多阶段，宿主机不需要装 Go）

```bash
cd /path/to/gateway-go          # 仓库根目录
docker build -f deploy/Dockerfile -t nasmanager:latest .
```

首次会拉 `golang:1.24-alpine` 和 `alpine:3.20`，约 300 MB 下载量；构建完的镜像约 **35 MB**（scratch + 静态二进制 + CA 证书/时区）。
拉取慢时可在构建时加 `--build-arg GOPROXY=https://goproxy.cn,direct`（Dockerfile 已默认用 goproxy.cn）。

### 方式 C：与 CI 完全一致

```bash
docker build -f Dockerfile.ci -t nasmanager:latest .
```

---

## 3. 启动

### 通用 / Debian

```bash
cd /path/to/gateway-go
cp deploy/.env.example deploy/.env
vi deploy/.env                  # 改 DATA_DIR、MEDIA_ROOT、VERSION
docker compose -f deploy/docker-compose.yml up -d
```

### 群晖 DSM

1. Container Manager → 项目 → 新增，路径选到 `gateway-go` 目录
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

> 需要本机构建时，飞牛的 Docker 面板不能 build 本地目录：在飞牛设置里**临时开启 SSH**（设置 → 远程访问 → SSH），
> `cd /vol1/1000/docker/nasmanager && docker build -f deploy/Dockerfile -t nasmanager:latest .`，完成后可以把 SSH 关掉。

> 飞牛 Docker 页面里本容器**不显示「端口跳转」图标是正常的**：容器用 `network_mode: host`（要连宿主机 `127.0.0.1` 的 Emby），
> 没有 Docker 端口映射，飞牛界面只对「宿主端口:容器端口」映射的容器显示跳转图标。直接访问 `http://<NAS-IP>:9537`
> （或你配置的端口）即可。**不要为了这个图标改成 bridge + ports**——那样容器里的 `127.0.0.1` 就连不到宿主机上的 Emby 了。

---

## 4. 验证

```bash
docker ps | grep nas-manager
curl -s http://127.0.0.1:9527/health      # 应返回 ok
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:9527/login   # 未启用登录时 302
```

浏览器打开 **`http://<NAS-IP>:9527`**，能看到「设备状态」页就说明通了。

> 端口改过的话，把上面的 `9527` 换成你设的端口。

---

## 5. 首次配置（全在网页里）

0. **安全**（公网部署必做）→ 设管理员账号 + 密码 → 保存后会跳到登录页
   - 连续 5 次失败封禁该 IP 30 天；局域网永不封；规则详见说明书 4.6
   - 未设置账号密码时面板**不认证**，等于把管理接口公开
1. **网盘凭据** → 「获取二维码」→ 选登录端 → 手机 115 App 扫码
   - 扫码成功后自动新建一条 `Cookie_N`
   - 已有开放平台令牌时手动添加一条，客户端选「115 开放平台（Token）」，填 **refresh_token**
2. **生成 strm** → 选网盘目录、选本地保存路径（容器内挂载的数据目录，如 `/data/strm`）→ 填对外地址 `http://<NAS-IP>:9527` → 保存
3. 点「测试连接」确认凭据有效，再点「立即生成 strm」
4. **Emby 服务器** → 填 Emby 地址和 API Key（Emby → 设置 → API 密钥 → 新建）
   - 反代端口默认 `18096`，所有服务器共用（不需要就关掉 `emby_proxy.enabled`）
   - strm 前缀填 **Emby 那边**看到的 strm 目录，例如 Emby 容器把 `/vol1/1000/media/strm` 挂到 `/mnt/strm`，这里填 `/mnt/strm`

---

## 6. 接到 Emby

1. Emby → 媒体库 → 新增媒体库 → 类型「电影 / 电视节目」→ 文件夹选 **strm 输出目录**
2. 播放方式：**302 直连**（唯一方式）。strm 里写的是 `/play/<pickcode>`，播放器直接去 115 CDN 取流，NAS 只回一个跳转
   - 中转模式已下线：`/stream` 路径返回 404，不存在「流量经 NAS 转发」的播放方式
3. 想用「本地播放器」按钮：客户端地址改用 `http://<NAS-IP>:18096`（Emby 反代端口，不需要登录，播放器不带 Cookie）

---

## 7. 目录与端口

容器内路径：

| 容器内 | 宿主机（示例） | 说明 |
|---|---|---|
| `/app` | `/data/app/gateway` | `config.json`、`strm-index.json`、`bans.json` |
| `/data` | `/data` | 数据盘根目录（示例，按实际修改） |
| `/data/strm` | `/data/strm` | 生成的 `.strm` 文件（在面板里选） |
| `/host` | `/`（只读） | 读磁盘容量、CPU、电源信息 |

端口默认值与修改方式：

| 默认 | 用途 | 怎么改 |
|---|---|---|
| `9527` | 管理界面、API、`/play` 播放入口 | 环境变量 `PORT`，或 `config.json` 的 `http.port` |
| `18096` | Emby 播放反代（302 + 页面注入） | `config.json` 的 `emby_proxy.port`；`emby_proxy.enabled=false` 则不监听 |

改端口后：界面里的「对外地址」要同步改，并**重新生成全部 strm**，否则播放地址还指向旧端口。

---

## 8. 常见问题

**Q：构建时卡在拉取 golang 镜像**
换镜像源，或先 `docker pull golang:1.24-alpine` 再构建。

**Q：`docker compose` 报 `unknown flag --build`**
是老版本 `docker-compose`（v1）。升级到 v2，或改用 `docker-compose -f ... up -d --build`。

**Q：启动后打不开面板端口**
- `network_mode: host` 时 `ports` 无效，直接访问宿主机 IP
- 确认没有别的程序占用：`ss -lntp | grep 9527`
- 面板端口被环境变量 `PORT` 覆盖时，以 `docker inspect nas-manager | grep PORT` 为准

**Q：设备状态页磁盘容量是 0**
说明 `/:/host:ro` 没挂上，检查 compose 里的这一行。

**Q：电源卡片显示「无电源设备」**
宿主机没暴露 ACPI 电源设备（虚拟机、部分迷你主机就是这样），`/sys/class/power_supply` 为空。这是环境限制，不是程序问题。

**Q：登录后又被踢回登录页**
会话默认 7 天，改密码会让其它设备的会话失效；重启容器也会让所有会话失效（会话只存内存）。

**Q：忘记面板密码**
在宿主机上清空账号后重启容器（不需要重建镜像）：

```bash
cd <compose 所在目录>
sudo sed -i 's/"login_user": "[^"]*"/"login_user": ""/' config.json
sudo docker compose up -d --force-recreate gateway
```

**Q：飞牛里路径不存在**
先在飞牛「文件管理」里建好对应目录，再启动。

**Q：升级**
- 用发布镜像：`docker compose pull && docker compose up -d --force-recreate gateway`
- 本机构建：替换源码后 `docker build` 再 `docker compose up -d --force-recreate gateway`
- `config.json` 在 `/app` 里，不会丢

**Q：备份**
只需备份 `DATA_DIR`（`config.json`、`bans.json`）。strm 文件可重新生成，可不备。

---

## 9. 卸载

```bash
docker compose -f deploy/fnos-compose.yml down     # 换你用哪个文件
docker rmi ghcr.io/xufushan/nas-media-gateway:latest   # 或 nasmanager:latest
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
| 网络唤醒 | `ethtool -s <网卡> wol g`（网卡名用 `ip link` 查） |

### 如果装在飞牛 / 群晖上

容器部署不受影响，但**合盖关屏、TTY 面板、看门狗这些只对 Debian 宿主机有效**——
它们直接操作宿主机的 `/sys`、`systemd`。飞牛/群晖的宿主机是封闭系统，不建议改。

只有 **WOL** 可以在飞牛/群晖上照做（在它们的系统里配 `ethtool` 或网卡设置）。

### BIOS 两项建议（笔记本当 NAS 才有）

```
Config → Power    → Power On with AC Attach = Enabled   来电自动开机
Config → Network  → Wake On LAN             = Enabled   允许远程唤醒
```
