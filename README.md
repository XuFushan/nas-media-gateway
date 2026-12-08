# 影视管理平台

一套跑在个人 NAS 上的轻量管理面板：系统状态监控 + 「115 网盘 → Emby」流媒体网关。

- 单个 Go 静态二进制，零第三方依赖（仅 `rsc.io/qr` 用于扫码登录二维码）
- 容器镜像约 11 MB，常驻内存约 9 MB（实测 8.5 MiB）
- 同一个端口同时提供 Web 界面、API 和 strm 播放跳转
- 支持 **Linux（Docker / 飞牛 fnOS / 群晖 DSM）** 和 **Windows（免安装 exe）**
- 公网部署内置**独立登录页 + 连续 5 次失败封禁 IP 30 天**

---

## 文档索引

| 文档 | 内容 |
|---|---|
| `web/manual.html`（在线 `/manual.html`） | 功能说明、字段解释、常见问题、**安全（4.6 章）**、主机维护（第 7 章） |
| `deploy/README.md` | Docker / 飞牛 / 群晖 / Windows 部署，目录、排错 |
| `deploy/windows/README-Windows.md` | Windows 版专用说明 |
| `docs/验收标准.md` / `docs/迭代方案-v2.md` | 验收清单、迭代与实施记录 |

---

## 版本

当前 **`2.0.0-alpha.46`**，以 `consts.go` 的 `appVersion` 为准（`/api/status` 的 `version` 与页面左下角一致）。

### 最近更新

**2.0.0-alpha.58**

- **重要修复**：取消保存时对开放平台 Token 的“刷新校验”——该校验会轮换 refresh_token，但旧实现没有保存新值，导致刚填的 token 立刻失效
- refresh 失败时不再把 refresh_token 当 access_token 使用，避免误导性 401
- 刷新成功后仍会保存 115 轮换后的新 refresh_token

**2.0.0-alpha.57**

- 播放/凭据检测遇到 `access_token 校验失败` 时自动强刷一次并重试
- 强刷被 115 限流或 refresh_token 无效时清空失效缓存，避免一直拿旧 token 请求
- 凭据检测对「限流」和「refresh_token 无效」给出不同提示

**2.0.0-alpha.56**

- 保存 115 开放平台 Token 时先校验：确定不是 refresh_token 会直接拒绝并提示，避免 access_token 过期后才出问题
- 掩码值（前缀…****）识别修正，避免把界面掩码当真值写回
- 频控/网络类错误不阻断保存

**2.0.0-alpha.55**

- 「开始播放」日志改为只有真正下发 302 直链时才记录，打开详情页不再误报
- 封面生成每个媒体库完成后立即写一条日志，不再等全部生成完才统一输出

**2.0.0-alpha.54**

- 移除 Emby 服务器卡上的「strm 前缀」输入框：路径由程序按 Emby 实际路径自动识别，适配 yml 里任意挂载点
- 自动识别失败时才回退到旧配置值，播放路径解析更稳
- 开放平台 Token 输入框明确提示要填 refresh_token（access_token 约 2 小时过期）

**2.0.0-alpha.53**

- Emby 服务器卡的 API Key 保存后显示密文，端口显示实际值（明文），不再显示“留空/默认”提示
- 「strm 前缀」标签注明是 Emby 容器内路径，并在 Emby 页提示修改后需点底部保存
- 修复封面/配置页读取时对已删除 DOM 的引用（读取配置失败）

**2.0.0-alpha.52**

- 修复「读取配置失败：Cannot set properties of null」：移除已删除元素的遗留引用
- 多台 Emby 服务器允许共用同一反代端口，不再报错；同一端口由第一台启用的服务器提供服务
- 封面生成弹窗切换服务器时会丢弃未保存修改，恢复该服务器已保存的配置
- 关闭/离开封面弹窗不再触发全局「未保存的修改」提示

**2.0.0-alpha.51**

- 封面图生成按 Emby 服务器独立配置：每台服务器单独设置媒体库/样式/排序/定时，互不影响
- 每台 Emby 服务器可单独设置反代端口；端口必须唯一，重复会记录错误并跳过
- 移除页面上写死的「反代端口 18096」提示，端口改为在服务器卡片上配置
- 「对外地址」占位符按当前访问端口动态显示
- 「生成时使用」为空时显示空选项，不再出现占位文字

**2.0.0-alpha.50**

- 允许删除全部网盘凭据（全新状态），不再强制保留一条
- 「生成时使用」只列 115 网页 Cookie，开放平台令牌不再出现在下拉里
- 没有网页 Cookie 时，生成 / 实时监控会给出明确提示并拒绝执行
- 保存空凭据列表可正常清空，不会被旧配置回填

**2.0.0-alpha.49**

- 修复目录选择器把所选路径错误映射成 hostPath 的问题：现在直接保存容器内原始路径
- 目录不存在时自动跳到上一级，不再卡在无效路径上
- 保存路径的输入框、提示与实际保存值三者保持一致

**2.0.0-alpha.48**

- 面板左下角版本号改为读取 `/api/status` 动态显示，不再硬编码
- 说明书页面的版本号同步动态显示

**2.0.0-alpha.47**

- **部署规则调整**：compose 只挂载宿主机数据根目录（如 `/data`、`/vol1/1000`），不再预设 strm 子目录
- 面板「本地保存路径」选容器内对应目录即可，换目录不用改 compose
- 同步更新 `docker-compose.yml`、`fnos-compose.yml`、`ghcr-compose.yml`、`.env.example` 与部署文档

**2.0.0-alpha.46**

- 修复本地目录选择器无法返回根目录 `/` 的问题：「上一级」现在可以一路退到 `/`

**2.0.0-alpha.45**

- **保存目录默认留空**：不再预设 `/strm`，首次使用由用户自己选择任意绝对路径
- **目录选择器从根目录 `/` 开始**，可浏览整个文件系统；写入仍受容器实际挂载限制
- **未设置保存目录时**：生成和实时监控会直接给出明确提示并拒绝执行，避免写到意外位置
- 保存目录可以随时清空/更换，指向的目录会自动创建并校验可写

**2.0.0-alpha.44**

- **Emby 封面图生成工具**：侧边栏「工具」→「Emby 封面图生成」，支持海报墙 / 文字主导两种样式，可多选媒体库、选择排序与数量，并支持定时生成
- 封面采用矢量抗锯齿 + 局部 2× 超采样，海报圆角、描边、阴影平滑无直角
- 封面生成约 1–2 秒 / 50MB 内存；容器内存上限调整为 1024MB
- **初始账号 admin / admin**：首次部署自动创建，登录后可自行修改；主动关闭登录后重启不会被重置
- **保存目录默认留空**：首次使用需自行选择任意绝对路径（自动创建 + 可写校验），不再预设 /strm
- **strm 固定使用路径索引模式**：`/api/strm/<凭据>/<路径>`，不再使用 pickcode
- **定时生成默认关闭**：由用户自行开启；修复修改定时配置后调度器不立即生效的问题
- 封面弹窗固定高度、切换「定时」选项时布局不跳动；生成明细只写入日志
- 修复封面阴影在图片边界被裁成直角、文字风格背景块边界明显等问题

**2.0.0-alpha.43**

- **生成方式换成目录树**：在网盘路径上导出 115 的「目录树 txt」→ 下载到本地 → 删除云端那份 → 按树生成 strm。整库只需 **4–6 次调用、8–20 秒**（旧的逐目录扫描是 1,700 次调用、十几分钟）
- **增量同步**：实时监控改为拉 115「最近操作」接口（每轮 1 次调用）。新增视频秒级生成；删除事件因 115 不给原目录，自动转一次全量树校准
- **清理以新树为准**：换网盘路径、结构完全变化时，旧结构的 strm 全部清理（进 `trash/` 回收站，保留最近 3 轮，可手工恢复）
- **日志**：`本次完成｜生成 N｜更新 N｜跳过 N｜删除 N｜耗时 X 秒`
- 修正：导出文件未写完就下载（会拿到半截树）、树的第一层其实是导出目录自身、同名不同扩展名互相覆盖、回收站跨挂载点失效
- 旧的全量扫描仍保留，作为 `play_mode=id` 时的兜底

**2.0.0-alpha.42**

- 路径型地址改成 `/api/strm/<凭据名>/<完整路径>.mkv`（URL 编码），和 emby-nginx 的形态一致：路径与文件名直接写在 URL 里，不再依赖 hash 查表
- URL 里带凭据名 → **多账号可混用一个库**：播放时用对应 Cookie 解析路径，找不到该凭据名才退回活动凭据
- 解析结果按「凭据+路径」缓存进 `path-index.json`，重复播放不再请求 API
- `/p/<hash>` 路由保留（老 strm 继续能播）；`/play/<pickcode>` 不变

**2.0.0-alpha.41**

- 新增**路径型播放地址**：`strm.play_mode = "path"` 时，strm 里写 `http://<网关>/p/<hash>.mkv` 而不是 `/play/<pickcode>`。hash 由网盘路径算出，生成 strm 不需要预先知道文件 ID；播放时才把路径解析成 pickcode（结果落盘 `path-index.json`，命中后零 API 调用）
- `/p/` 与 `/play/` 并存：老地址继续可用，可随时用 `play_mode` 切回
- 路径解析失败会返回明确的「路径已变更，请重新生成目录树/strm」提示

**2.0.0-alpha.40**

- 修掉日志刷屏：「实时监控和定时生成都已关闭」原来每 10 分钟写一条，现在**只在状态变化时记一次**，重启或重新关闭会再提示
- 同类提示（定时关闭、只留实时监控）同样只记一次

**2.0.0-alpha.39**

- 面板里的规则性提示（封禁规则、信任代理头取舍、改密码影响）全部移进说明书 4.6 章，界面只留表单
- **电源卡片**区分三种来源：有电池→电量/充放电/功率；只有市电→市电状态；虚拟机或内核未暴露电源设备→「无电源设备」
- 说明书版本号、端口说明同步

**2.0.0-alpha.37 – alpha.38**

- 新增**独立登录页**（方案 B）与**连续 5 次登录失败封禁该 IP 30 天**
- 密码只存 PBKDF2-SHA256 哈希（60 万次迭代、随机盐）；会话为 HttpOnly Cookie，默认 7 天
- 封禁记录落盘 `bans.json`，重启不清零；**局域网 IP 永不封禁**
- 放行 `/play/*`、`/localplayer.js`、`/health`、`/favicon.svg`，播放链路不受登录/封禁影响
- 登录页不显示任何策略提示（避免把防护规则暴露给公网访客）

---

## 功能

### 设备状态

- CPU 使用率 + 最近 2 分钟曲线、内存 / swap、网络实时速率、运行时长
- 存储：按文件系统统计用量
- **电源**：笔记本显示电量 / 充放电状态 / 功率 / 容量 / 电压；无电池台式机显示市电是否接通；虚拟机显示「无电源设备」
- **网口**：每块物理网卡的连接状态、协商速率、IPv4、MAC、累计收发

### 影视网关

- 多凭据管理（`Cookie_1`、`Cookie_2`…），支持 115 网页版 / iOS / Android / 开放平台
- 扫码登录，自动绑定设备类型，界面永不显示明文
- 115 目录树浏览，可视化选择 strm 生成起点
- 定时生成 / 手动生成 / 清理失效 strm（按归属指纹，不删其它任务的产物）
- 生成完成后触发 Emby 媒体库刷新
- `/play/<pickcode>` 实时换取 115 直链并 **302 跳转**，NAS 不中转流量（`/stream` 中转模式已下线，返回 404）
- 可选：播放地址签名（`auth.sign_strm`）、播放限流（`play.max_qps`）、直链缓存（`play.cache_sec`）
- Emby 播放反代（默认关闭，见说明书 4.4）：客户端连网关端口，strm 播放直接 302

### 安全

- 独立登录页 `/login`；启用后除放行名单外，所有页面与 `/api/*` 都需要登录
- 连续 **5 次**失败封禁 **30 天**；记录落盘 `bans.json`；局域网 IP 永不封禁
- 被封禁的 IP 访问面板与 API 一律 403（放行名单仍可用，播放不受影响）
- `security.trust_proxy` 控制是否采信 `CF-Connecting-IP` / `X-Real-IP` / `X-Forwarded-For`：**默认关闭**，直连部署时打开等于允许伪造来源绕开封禁
- 完整规则与救援方式见说明书 **4.6 安全（登录与封禁）**

### 日志

内存保留最近 500 条，界面展示 200 条；按天落盘，可在线导出。

---

## 测试

| 层 | 位置 | 现状 |
|---|---|---|
| 单元测试 | `main_test.go` | 25 个用例 |
| 冒烟 | `scripts/smoke.sh` | B01–B13（B12 登录、B13 封禁；未启用登录时 11/11 + 2 项跳过） |
| 行为基线 | `scripts/baseline.sh` | 版本间 diff，只应有版本号等预期差异 |

```bash
CGO_ENABLED=0 go vet ./... && CGO_ENABLED=0 go test ./...
SMOKE_USER=admin SMOKE_PASS='***' bash scripts/smoke.sh   # 登录已启用时
```

---

## 构建

### GitHub Actions（推荐）

打 tag 即触发构建（`.github/workflows/build.yml`，也支持 Actions 页面手动 Run workflow）：

```bash
git tag v2.0.0-alpha.39 && git push origin v2.0.0-alpha.39
```

产物：`ghcr.io/<owner>/<repo>:latest` 和 `ghcr.io/<owner>/<repo>:v2.0.0-alpha.39`。

### 本地构建

仓库**没有 `src/` 目录**，Go 源码就在根目录。三种方式任选：

```bash
# 1) 多阶段构建：宿主机不需要装 Go，依赖 goproxy.cn 拉模块
docker build -f deploy/Dockerfile -t nasmanager:latest .

# 2) 源码构建（与 CI 完全一致）
docker build -f Dockerfile.ci -t nasmanager:latest .

# 3) 已有二进制时（根目录 Dockerfile，需要 gateway + CA + 时区文件）
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o gateway .
cp /etc/ssl/certs/ca-certificates.crt .
mkdir -p zoneinfo/Asia && cp /usr/share/zoneinfo/Asia/Shanghai zoneinfo/Asia/
docker build -t nasmanager:latest .
```

## 部署

> **挂载规则**：compose 里只挂载宿主机上允许写入的数据根目录（如 `/data`、`/vol1/1000`），
> 不要把 strm 子目录写死在 compose 里。面板里的「本地保存路径」填容器内对应目录即可，
> 例如挂载 `- /data:/data` 后填 `/data/strm`；以后换目录不需要改 compose。

```bash
# 方式一：直接用已发布的镜像
cp deploy/ghcr-compose.yml /data/app/
cd /data/app && docker compose up -d
```

浏览器打开 `http://<NAS-IP>:9527`，**先去「安全」页设置账号密码**。
需要在本机构建镜像的，见 `deploy/README.md`。

## 端口

| 默认端口 | 用途 | 怎么改 |
|---|---|---|
| `9527` | 面板 + API + `/play` 播放入口 | 环境变量 `PORT`，或 `config.json` 的 `http.port` |
| `18096` | Emby 播放反代（`emby_proxy.enabled=false` 时不监听） | `config.json` 的 `emby_proxy.port` |

改端口后记得同步界面里的「对外地址」，并重新生成 strm。

## 目录结构

```
gateway-go/
├── *.go                  Go 源码（main / auth / ban / httpapi / emby / strm / sysinfo …）
├── web/                  内嵌前端（index.html、login.html、manual.html、localplayer.js）
├── scripts/              冒烟与行为基线脚本
├── docs/                 验收标准、迭代方案
├── deploy/               部署文件（compose / Dockerfile / Windows）
├── Dockerfile            预编译产物镜像
├── Dockerfile.ci         源码构建镜像（CI 使用）
├── go.mod / go.sum
└── VERSION.txt           版本提示（正式版本以 consts.go 为准）
```

## 凭据分工（重要）

系统把凭据分成两个角色，对应两个下拉框：

| 角色 | 推荐凭据 | 说明 |
|---|---|---|
| **生成时使用** | 115 网页版 / iOS / Android cookie | 只需列目录，扫码即可获得 |
| **播放（自动）** | **115 开放平台 access_token** | 系统自动取第一条 open 凭据；`/open/ufile/downurl` 无大小限制，且不依赖浏览器会话 |

原因：115 的 CDN（`cdnfhnfile.115cdn.net`）会校验浏览器会话 cookie，扫码得到的 4 键 cookie 缺少 JS 签名项（如 `__puus`），
请求会返回 `403 {"message":"no cookie value"}`。因此播放必须走开放平台接口。

## 已知限制

1. **115 网页接口对大文件有限制**。实测 18 GB 文件返回 `msg_code 50028`（"请使用115电脑端下载"）。这是 115 侧限制，与 cookie、代理无关。解法：换 1080p 资源，或改用开放平台 `access_token`。
2. **开放平台需要手动填 token**。115 的 `qrcodeapi` 只对 web/ios/android 签发二维码，`/api/1.0/open/1.0/token` 返回 404。
3. **115 单设备限制**。扫码绑定 iOS 会把手机上已登录的 iOS 端踢下线，这是 115 的策略。

## 安全说明

- 凭据只存在 `config.json`（权限 `600`）；所有 API 只返回 `set: true/false` 与掩码，不返回明文
- **默认不认证**：公网部署前必须先到「安全」页设置账号密码，否则等于公开管理接口
- 只对外映射必要端口（面板 + 需要时的 Emby 反代）；SMB / FTP / DLNA / SSH 不要暴露到公网
- 面板前面挂了 Cloudflare / Nginx 时，把 `security.trust_proxy` 打开，否则封禁记录到的是代理 IP
- 容器只读挂载宿主根 `/:/host:ro`，仅用于统计磁盘用量
