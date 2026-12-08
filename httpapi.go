package main

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"time"
)

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	sub, _ := fs.Sub(webFS, "web")
	// 静态资源加 no-cache：否则浏览器会一直用旧的 index.html，
	// 界面改了也看不到（排查日志刷新慢时踩过）
	mux.Handle("/", noCache(http.FileServer(http.FS(sub))))
	// /health 不经过鉴权：容器 HEALTHCHECK 每 30 秒调一次
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	})
	// 登录 / 退出：放行名单在 authGuard 里，见 auth.go
	mux.HandleFunc("/login", a.handleLogin)
	mux.HandleFunc("/logout", a.handleLogout)
	mux.HandleFunc("/play/", a.handlePlay)
	// 路径型播放：/p/<hash> 与 /api/strm/<凭据>/<路径>，与 /play 同等地位
	mux.HandleFunc("/p/", a.handlePathPlay)
	mux.HandleFunc("/api/strm/", a.handleStrmPath)
	// 安全页：封禁列表与手动解封
	mux.HandleFunc("/api/security/bans", a.handleBanList)
	mux.HandleFunc("/api/security/unban", a.handleUnban)
	mux.HandleFunc("/api/sys", a.handleSys)
	mux.HandleFunc("/api/browse", a.handleBrowse)
	mux.HandleFunc("/api/lsdir", a.handleLsDir)
	mux.HandleFunc("/api/mkdir", a.handleMkDir)
	mux.HandleFunc("/api/status", a.handleStatus)
	mux.HandleFunc("/api/logs", a.handleLogs)
	mux.HandleFunc("/api/logs/days", a.handleLogDays)
	mux.HandleFunc("/api/logs/export", a.handleLogExport)
	mux.HandleFunc("/api/secret", a.handleSecret)
	mux.HandleFunc("/api/login/qr/start", a.handleQRStart)
	mux.HandleFunc("/api/login/qr/poll", a.handleQRPoll)
	mux.HandleFunc("/api/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			a.handleSaveConfig(w, r)
			return
		}
		a.handleGetConfig(w, r)
	})
	mux.HandleFunc("/api/probe", a.handleProbe)
	mux.HandleFunc("/api/selftest/play", a.handlePlaySelfTest)
	mux.HandleFunc("/api/gen", a.handleGen)
	// 目录树导出（规则 1 的入口）与凭据健康检测
	mux.HandleFunc("/api/tree/export", a.handleTreeExport)
	mux.HandleFunc("/api/creds/health", a.handleCredHealth)
	mux.HandleFunc("/api/watch/run", a.handleWatchRun)
	// 工具：Emby 媒体库封面生成
	mux.HandleFunc("/api/tools/cover/options", a.handleCoverOptions)
	mux.HandleFunc("/api/tools/cover/libraries", a.handleCoverLibraries)
	mux.HandleFunc("/api/tools/cover/save", a.handleCoverSave)
	mux.HandleFunc("/api/tools/cover/generate", a.handleCoverGenerate)
	mux.HandleFunc("/api/tools/cover/preview", a.handleCoverPreview)
	// 鉴权放在最外层：登录页 / BasicAuth / 封禁统一在这里判定
	return a.authGuard(a.withAccessLog(mux))
}

// withAccessLog 访问日志：只在「排障模式」（日志-请求）开启时记录。
// 不包装 ResponseWriter，避免破坏反代的流式转发（Flush/Hijack）。
func (a *App) withAccessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := a.snapshot()
		if !cfg.Log.Requests {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		next.ServeHTTP(w, r)
		a.logf("[HTTP] %s %s %dms｜%s", r.Method, r.URL.Path,
			time.Since(start).Milliseconds(), clientIP(r))
	})
}

// ---------------------------------------------------------------- 工具

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(v)
}

// healthcheck 供容器 HEALTHCHECK 调用（scratch 镜像里没有 curl）
func healthcheck() int {
	port := 9527
	if c, err := loadConfig("/app/config.json"); err == nil {
		port = c.HTTP.Port
	}
	cli := &http.Client{Timeout: 4 * time.Second}
	resp, err := cli.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
	if err != nil {
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

// noCache 给静态资源加禁止缓存头，保证界面改动立即生效
func noCache(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache, must-revalidate")
		h.ServeHTTP(w, r)
	})
}
