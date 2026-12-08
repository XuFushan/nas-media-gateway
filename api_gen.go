package main

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func (a *App) handleStatus(w http.ResponseWriter, r *http.Request) {
	cfg := a.snapshot()
	a.jobMu.Lock()
	running, lastRun, lastStat, lastErr, progress, pct := a.running, a.lastRun, a.lastStat, a.lastErr, a.progress, a.progressPct
	a.jobMu.Unlock()

	count := 0
	filepath.WalkDir(cfg.Strm.OutDir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(strings.ToLower(p), ".strm") {
			count++
		}
		return nil
	})

	lastRunStr := ""
	if !lastRun.IsZero() {
		lastRunStr = lastRun.Format("2006-01-02 15:04:05")
	}

	writeJSON(w, map[string]any{
		"version":       appVersion,
		"uptime":        int(time.Since(a.startAt).Seconds()),
		"strm_count":    count,
		"running":       running,
		"progress":      progress,
		"progress_pct":  pct,
		"last_run":      lastRunStr,
		"last_stat":     lastStat,
		"last_error":    lastErr,
		"has_cookie":    cfg.HasCredential(),
		"has_token":     cfg.HasOpenToken(),
		"active_cookie": cfg.ActiveCookie,
		"public_base":   cfg.Strm.PublicBase,
		"out_dir":       cfg.Strm.OutDir,
		"host_dir":      cfg.Strm.HostDir,
		"root_cid":      cfg.Strm.RootCID,
		"root_name":     cfg.Strm.RootName,
		"interval":      describeSchedule(cfg.Schedule),
	})
}

func (a *App) handleProbe(w http.ResponseWriter, r *http.Request) {
	cfg := a.snapshot()
	cli := a.activeClient(cfg)
	items, err := cli.listDir(cfg.Strm.RootCID)
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	names := []string{}
	for i, it := range items {
		if i >= 8 {
			break
		}
		kind := "文件"
		if it.IsDir() {
			kind = "目录"
		}
		names = append(names, kind+"  "+it.Name())
	}
	a.logf("[GEN] 115 连通性测试成功｜根目录 %d 项", len(items))
	writeJSON(w, map[string]any{"ok": true, "count": len(items), "sample": names})
}

// runGenerate 包一层：统一记录「本次生成了多少条、更新多少条、删了多少条、总共耗时」。
// start 是用户点击按钮（或定时触发）的时刻，耗时按它算到真正结束。
// 路径模式下走目录树流程（导出→下载→删除→解析→生成），不再逐目录扫描。
func (a *App) runGenerate(start time.Time) (GenStat, error) {
	cfg := a.snapshot()
	if strings.TrimSpace(cfg.Strm.OutDir) == "" {
		return GenStat{}, fmt.Errorf("还没有设置本地保存路径，请先在「生成设置」里选择保存目录")
	}
	if cfg.genCookieName() == "" {
		return GenStat{}, fmt.Errorf("还没有可用的 115 网页 Cookie 凭据（开放平台令牌只能用于播放）")
	}
	rootName := nonEmpty(cfg.Strm.RootName, "/")
	mode := "目录树"
	if !strings.EqualFold(cfg.Strm.PlayMode, "path") {
		mode = "逐目录扫描"
	}
	a.logf("[GEN] 开始生成 Strm｜监控路径：%s｜保存目录：%s｜方式：%s", rootName, cfg.Strm.OutDir, mode)

	var stat GenStat
	var err error
	if strings.EqualFold(cfg.Strm.PlayMode, "path") {
		var res treeExportResult
		res, err = a.exportTreeNow(cfg)
		if err == nil {
			a.setProgress("正在按目录树生成 strm…")
			prev := a.prevTreeName(res.Name)
			prevPath := ""
			if prev != "" {
				prevPath = filepath.Join(a.treeDir(), prev)
			}
			stat, err = a.generateFromTree(cfg, filepath.Join(a.treeDir(), res.Name), prevPath)
			if err == nil {
				a.logf("[GEN] 目录树：%s（%d 行）｜上一棵：%s", res.Name, res.Lines, nonEmpty(prev, "无"))
			}
		}
	} else {
		stat, err = a.generate()
	}
	d := time.Since(start)
	if err != nil {
		a.logf("[GEN] 生成失败｜监控路径：%s｜耗时：%.1f 秒｜%v", rootName, d.Seconds(), err)
		return stat, err
	}
	a.logf("[GEN] 生成完成｜监控路径：%s｜耗时：%.1f 秒｜成功：%d｜失败：%d｜跳过：%d｜移除：%d",
		rootName, d.Seconds(), stat.Created+stat.Changed, stat.Failed, stat.Skipped, stat.Removed)
	a.setProgressPct(100)
	return stat, nil
}

// nonEmpty 空串时返回默认值
func nonEmpty(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

func (a *App) handleGen(w http.ResponseWriter, r *http.Request) {
	start := time.Now() // 从点击那一刻开始计时
	a.jobMu.Lock()
	if a.running {
		a.jobMu.Unlock()
		writeJSON(w, map[string]any{"ok": false, "error": "任务正在运行"})
		return
	}
	a.running = true
	a.lastErr = ""
	a.lastRun = start
	a.jobMu.Unlock()

	go func() {
		defer func() {
			a.jobMu.Lock()
			a.running = false
			a.progress = ""
			a.progressPct = 0
			a.jobMu.Unlock()
		}()
		stat, err := a.runGenerate(start)
		a.jobMu.Lock()
		if err != nil {
			a.lastErr = err.Error()
		} else {
			a.lastStat = stat
		}
		a.jobMu.Unlock()
	}()
	writeJSON(w, map[string]any{"ok": true})
}

// handleLsDir 列出本地目录下的子文件夹（允许任意绝对路径）
func (a *App) handleLsDir(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimSpace(r.URL.Query().Get("path"))
	if p == "" {
		p = "/"
	}
	p = filepath.Clean(p)
	if !filepath.IsAbs(p) {
		writeJSON(w, map[string]any{"ok": false, "error": "路径必须是绝对路径"})
		return
	}
	entries, err := os.ReadDir(p)
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	dirs := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			dirs = append(dirs, e.Name())
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i] < dirs[j] })
	writeJSON(w, map[string]any{
		"ok": true, "path": p, "root": "/", "dirs": dirs,
	})
}

// handleMkDir 在本地目录下新建文件夹
func (a *App) handleMkDir(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Parent string `json:"parent"`
		Name   string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil {
		http.Error(w, "bad json", 400)
		return
	}
	parent := filepath.Clean(strings.TrimSpace(in.Parent))
	name := strings.TrimSpace(in.Name)
	if !filepath.IsAbs(parent) {
		writeJSON(w, map[string]any{"ok": false, "error": "路径必须是绝对路径"})
		return
	}
	if name == "" || strings.ContainsAny(name, `/\:*?"<>|`) || name == "." || name == ".." {
		writeJSON(w, map[string]any{"ok": false, "error": "名称非法（不能包含 \\ / : * ? \" < > |）"})
		return
	}
	target := filepath.Join(parent, name)
	if err := os.Mkdir(target, 0755); err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	a.logf("[GEN] 已创建目录 %s", target)
	writeJSON(w, map[string]any{"ok": true, "path": target})
}

// handleBrowse 列出 115 下某个目录的子目录，供"起始目录"选择器使用
func (a *App) handleBrowse(w http.ResponseWriter, r *http.Request) {
	cfg := a.snapshot()
	cid := strings.TrimSpace(r.URL.Query().Get("cid"))
	if cid == "" {
		cid = cfg.Strm.RootCID
	}
	if cid == "" {
		cid = "0"
	}
	cli := a.activeClient(cfg)
	items, err := cli.listDir(cid)
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	type dir struct {
		CID  string `json:"cid"`
		Name string `json:"name"`
	}
	dirs := make([]dir, 0, len(items))
	for _, it := range items {
		if it.IsDir() && it.Name() != "" {
			dirs = append(dirs, dir{CID: it.Cid, Name: it.Name()})
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].Name < dirs[j].Name })
	writeJSON(w, map[string]any{"ok": true, "cid": cid, "dirs": dirs})
}
