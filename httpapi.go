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
	// 鉴权放在最外层：登录页 / BasicAuth / 封禁统一在这里判定
	return a.authGuard(mux)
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
