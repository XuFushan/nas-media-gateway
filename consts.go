package main

import (
	"embed"
	"time"
)

//go:embed web
var webFS embed.FS

const defaultUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
	"(KHTML, like Gecko) 115Browser/36.2.28 Chrome/126.0.0.0 Safari/537.36"

// 开放平台的直链如果带 115Browser 的 UA 去取，CDN 会要求 cookie（403 no cookie）；
// 换成普通 Chrome UA 就能裸取。所以开放平台这条链路统一用这个 UA。
const defaultUAOpen = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
	"(KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"

const appVersion = "2.0.0-alpha.31"

const (
	// tokenRefreshAhead 提前多久刷新 access_token（秒）
	tokenRefreshAhead = 15 * 60
	// tokenRefreshMinGap 两次刷新的最小间隔
	tokenRefreshMinGap = 5 * time.Minute
)

// 没有开放平台凭据时给用户的提示
const noOpenMsg = "尚未配置「115 开放平台」凭据，无法播放。"

const noOpenHint = "网页 cookie 过不了 115 CDN 的会话校验（403 no cookie value），" +
	"只能在「网盘凭据」里新增一条客户端为「115 开放平台」的 Token 凭据。"

// invalidTokenMsg 开放平台 refresh_token 已被判定失效（致命错误码），重试无意义
const invalidTokenMsg = "开放平台凭据已失效，请在「网盘凭据」里更新 refresh_token 后重试"

// 本地保存路径的浏览根（容器内）。容器只挂载了这一个目录，
// 允许选到它下面，但不允许跳出，否则文件会写进容器层、容器重建就丢。
const localRoot = "/strm"
