# 影视管理平台 · Windows 版说明

## 直接运行（免安装）

1. 双击 `start.bat`
2. 浏览器打开 <http://127.0.0.1:9527>
3. 首次运行会自动生成 `config.json`

关闭命令行窗口即停止服务。

## 文件说明

| 文件 | 说明 |
|---|---|
| `gateway.exe` | 主程序，单文件，无依赖 |
| `start.bat` | 启动脚本（含中文编码处理） |
| `config.json` | 首次运行自动生成，所有配置存在这里 |

## 命令行运行

```cmd
gateway.exe                          :: 用当前目录的 config.json
gateway.exe D:\path\myconfig.json    :: 指定配置文件
```

## 端口

| 端口 | 用途 |
|---|---|
| 9527 | 管理界面、`/play`、`/stream` |
| 18096 | Emby 播放反代（在「Emby 服务器」卡片里配置） |

改端口：编辑 `config.json` 里的 `http.port`，保存后重启。

## 设备状态页支持情况

Windows 上通过 Win32 API 取值，实测可用：

| 指标 | 来源 |
|---|---|
| CPU 使用率 | `GetSystemTimes` |
| 内存 / 交换 | `GlobalMemoryStatusEx` |
| 磁盘容量 | `GetDiskFreeSpaceExW` + `GetLogicalDrives` |
| 开机时长 | `GetTickCount64` |
| 电池 | `GetSystemPowerStatus` |
| 网络速率 | `GetIfTable` |
| 网卡列表 | Go `net.Interfaces` |

> 真实机器实测（Windows 11）：CPU 3.5%、内存 18.92/31.22 GB、磁盘 C: 299.3 GB / D: 652.2 GB、下行 1.1 KB/s，进程占用 9.7 MB。

## 开机自启（可选）

把 `start.bat` 的快捷方式放进：

```
C:\Users\<用户名>\AppData\Roaming\Microsoft\Windows\Start Menu\Programs\Startup
```

## 防火墙

首次运行 Windows 会弹「是否允许访问网络」，选**允许**，否则局域网其它设备访问不了 9527。

只想本机用的话，把 `config.json` 里 `http.host` 改成 `127.0.0.1`。

## 和 Linux 版的区别

功能完全一致。唯一差别：

- Linux 用 `/proc`、`/sys` 读系统指标
- Windows 用 Win32 API 读
- 容器里跑 Linux 版时，「设备状态」显示的是**宿主机**数据（因为挂了 `/:/host:ro`）

## 注意

- Windows 版**没有**内置反代端口占用检查，若 18096 被其它程序占用，启动日志里会提示「播放反代停止」
- 网盘 cookie / 开放平台令牌存在 `config.json` 里（明文），注意别把这个文件发给别人
