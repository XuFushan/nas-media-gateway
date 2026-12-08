package main

import (
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// 关掉 log 包自带的时间戳：我们自己已经在行首拼了完整时间，
// 否则每条日志会出现两个时间（2026/12/07 20:21:14 2026-12-07 20:21:14 …）。
func init() { log.SetFlags(0) }

// 日志文件写入失败时，用 stderr 提醒，但每分钟最多一条，避免递归刷屏
var (
	logErrMu   sync.Mutex
	logErrLast time.Time
)

func reportLogWriteErr(err error) {
	logErrMu.Lock()
	if time.Since(logErrLast) < time.Minute {
		logErrMu.Unlock()
		return
	}
	logErrLast = time.Now()
	logErrMu.Unlock()
	fmt.Fprintf(os.Stderr, "日志写入失败: %v\n", err)
}

// reLogURL 匹配日志里的完整 URL（含 query），用于脱敏
var reLogURL = regexp.MustCompile(`https?://[^\s"'()（），,]+`)

// redactLogText 把日志里的 URL 裁成 scheme://host/path。
// 115 CDN 直链的签名参数、token 一律不落盘。
func redactLogText(s string) string {
	return reLogURL.ReplaceAllStringFunc(s, func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return "<url>"
		}
		return u.Scheme + "://" + u.Host + u.Path
	})
}

// setRedirectHeaders 给 302 加上禁止缓存的响应头。
// 115 直链有时效，播放器一旦缓存了旧的 Location 就会播不动。
func setRedirectHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
	h.Set("Pragma", "no-cache")
	h.Set("Expires", "0")
	h.Set("Referrer-Policy", "no-referrer")
}

func (a *App) logf(format string, args ...any) {
	now := time.Now()
	line := now.Format("2006-01-02 15:04:05") + " " + fmt.Sprintf(format, args...)
	line = redactLogText(line)
	log.Print(line)

	// 同时按天写入磁盘，供「导出日志」使用
	if !a.noFileLog {
		go a.appendLogFile(now, line)
	}

	a.mu.Lock()
	a.logs = append(a.logs, line)
	if len(a.logs) > 500 {
		a.logs = a.logs[len(a.logs)-500:]
	}
	a.mu.Unlock()
}

// noticeOnce 同一状态只记一次日志：*last 保存上次已经写过的内容，
// 内容没变就直接返回。用于「同步已关闭」这类长期不变的状态，避免刷屏。
func (a *App) noticeOnce(last *string, msg string) {
	if *last == msg {
		return
	}
	*last = msg
	a.logf("%s", msg)
}

// logDir 日志目录：配置目录下的 logs/
func (a *App) logDir() string {
	return filepath.Join(filepath.Dir(a.cfgPath), "logs")
}

// appendLogFile 按天追加写日志文件
func (a *App) appendLogFile(t time.Time, line string) {
	dir := a.logDir()
	_ = os.MkdirAll(dir, 0o755)
	// 每隔一段时间（按天）清理一次过期日志，避免无限增长
	a.logCleanMu.Lock()
	if a.lastLogClean.IsZero() || time.Since(a.lastLogClean) > 6*time.Hour {
		a.lastLogClean = time.Now()
		a.logCleanMu.Unlock()
		if c := a.snapshot(); c != nil {
			a.cleanOldLogs(c.Log.RetainDays)
		}
	} else {
		a.logCleanMu.Unlock()
	}
	f, err := os.OpenFile(filepath.Join(dir, t.Format("2006-01-02")+".log"),
		os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		reportLogWriteErr(err)
		return
	}
	defer f.Close()
	if _, err := f.WriteString(line + "\n"); err != nil {
		reportLogWriteErr(err)
	}
}

// cleanOldLogs 删除超过保留天数的日志文件。
// 只处理 YYYY-MM-DD.log 这种按天命名的文件，其他文件一律不动。
func (a *App) cleanOldLogs(keep int) {
	if keep <= 0 {
		return
	}
	dir := a.logDir()
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().AddDate(0, 0, -keep)
	removed := 0
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if len(name) != len("2006-01-02.log") || !strings.HasSuffix(name, ".log") {
			continue
		}
		d, err := time.ParseInLocation("2006-01-02.log", name, time.Local)
		if err != nil || !d.Before(cutoff) {
			continue
		}
		if os.Remove(filepath.Join(dir, name)) == nil {
			removed++
		}
	}
	if removed > 0 {
		a.logf("[SVC] 清理过期日志 %d 个（保留 %d 天）", removed, keep)
	}
}
