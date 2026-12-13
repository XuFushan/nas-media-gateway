package main

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

func (a *App) handleSys(w http.ResponseWriter, r *http.Request) {
	if a.sys == nil {
		http.Error(w, "sampler not ready", 500)
		return
	}
	writeJSON(w, a.sys.Snapshot())
}

func (a *App) handleLogs(w http.ResponseWriter, r *http.Request) {
	a.mu.RLock()
	logs := append([]string(nil), a.logs...)
	a.mu.RUnlock()
	if len(logs) > 200 {
		logs = logs[len(logs)-200:]
	}
	writeJSON(w, map[string]any{"logs": logs})
}

// handleLogDays 列出磁盘上已有的日志文件（按天）
func (a *App) handleLogDays(w http.ResponseWriter, r *http.Request) {
	type day struct {
		Date  string `json:"date"`
		Size  int64  `json:"size"`
		Lines int    `json:"lines"`
	}
	days := []day{}
	ents, err := os.ReadDir(a.logDir())
	if err == nil {
		for _, e := range ents {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".log") {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			b, _ := os.ReadFile(filepath.Join(a.logDir(), e.Name()))
			days = append(days, day{
				Date:  strings.TrimSuffix(e.Name(), ".log"),
				Size:  info.Size(),
				Lines: strings.Count(string(b), "\n"),
			})
		}
	}
	// 最新的排在前面
	sort.Slice(days, func(i, j int) bool { return days[i].Date > days[j].Date })
	writeJSON(w, map[string]any{"ok": true, "days": days})
}

// handleLogExport 下载某一天的日志
func (a *App) handleLogExport(w http.ResponseWriter, r *http.Request) {
	date := strings.TrimSpace(r.URL.Query().Get("date"))
	if date == "" {
		date = time.Now().Format("2006-01-02")
	}
	// 只允许 YYYY-MM-DD，防止路径穿越
	if !regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`).MatchString(date) {
		http.Error(w, "日期格式错误", http.StatusBadRequest)
		return
	}
	fp := filepath.Join(a.logDir(), date+".log")
	b, err := os.ReadFile(fp)
	if err != nil {
		http.Error(w, "这一天没有日志", http.StatusNotFound)
		return
	}
	name := fmt.Sprintf("%s-%s.log", "影视管理平台", date)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition",
		fmt.Sprintf("attachment; filename=\"nas-manager-%s.log\"; filename*=UTF-8''%s",
			date, url.QueryEscape(name)))
	w.Write(b)
	a.logf("[LOG] 导出日志 %s｜%s", date, clientDesc(r))
}

// handleSecret 返回明文凭据（仅限本机管理面板调用）
func (a *App) handleSecret(w http.ResponseWriter, r *http.Request) {
	cfg := a.snapshot()
	// 没启用登录时，这个接口等于是把 cookie / API Key 原文交给同网段任何设备。
	// 只放行局域网来源；公网访问必须先启用登录（会话由中间件校验）。
	if !loginEnabled(cfg) && !isLAN(a.clientIP(cfg, r)) {
		writeJSON(w, map[string]any{"ok": false, "error": "未启用登录时只能在局域网内查看明文"})
		return
	}
	kind := r.URL.Query().Get("kind")
	name := r.URL.Query().Get("name")
	switch kind {
	case "cookie":
		if e := cfg.cookieByName(name); e != nil {
			writeJSON(w, map[string]any{"ok": true, "value": e.Value})
			return
		}
	case "emby":
		for _, s := range cfg.Emby.Servers {
			if s.Name == name {
				writeJSON(w, map[string]any{"ok": true, "value": s.APIKey})
				return
			}
		}
	}
	writeJSON(w, map[string]any{"ok": false, "error": "找不到这条凭据"})
}

// ---------------------------------------------------------------- 中间件
