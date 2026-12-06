package main

import (
	"encoding/json"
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
	running, lastRun, lastStat, lastErr, progress := a.running, a.lastRun, a.lastStat, a.lastErr, a.progress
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

func (a *App) handleGen(w http.ResponseWriter, r *http.Request) {
	a.jobMu.Lock()
	if a.running {
		a.jobMu.Unlock()
		writeJSON(w, map[string]any{"ok": false, "error": "任务正在运行"})
		return
	}
	a.running = true
	a.lastErr = ""
	a.lastRun = time.Now()
	a.jobMu.Unlock()

	go func() {
		defer func() {
			a.jobMu.Lock()
			a.running = false
			a.progress = ""
			a.jobMu.Unlock()
		}()
		stat, err := a.generate()
		a.jobMu.Lock()
		if err != nil {
			a.lastErr = err.Error()
			a.logf("[ERR] 生成失败｜%v", err)
		} else {
			a.lastStat = stat
		}
		a.jobMu.Unlock()
	}()
	writeJSON(w, map[string]any{"ok": true})
}

// handleLsDir 列出本地目录下的子文件夹
func (a *App) handleLsDir(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimSpace(r.URL.Query().Get("path"))
	if p == "" {
		p = localRoot
	}
	p = filepath.Clean(p)
	if p != localRoot && !strings.HasPrefix(p, localRoot+"/") {
		writeJSON(w, map[string]any{"ok": false, "error": "只能浏览 " + localRoot + " 目录"})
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
		"ok": true, "path": p, "root": localRoot, "dirs": dirs,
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
	if parent != localRoot && !strings.HasPrefix(parent, localRoot+"/") {
		writeJSON(w, map[string]any{"ok": false, "error": "路径越界"})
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
