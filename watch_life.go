package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------- 增量同步
//
// 拉 115「最近操作」事件，只处理配置目录下的视频增删：
//   新增 → 用 parent_id 查面包屑拼出路径 → 写 strm（事件自带 pickcode）
//   删除 → 同样拼路径 → 把本地 strm 移入回收站
//   改名/移动 → 按"新路径新增"处理，旧路径留给下一次全量树清理
// 成本：每次 1 次调用 + 每个新目录 1 次（带缓存）。

type lifeEvent struct {
	ID         string `json:"id"`
	Type       int    `json:"type"`
	FileID     string `json:"file_id"`
	Name       string `json:"file_name"`
	PickCode   string `json:"pick_code"`
	ParentID   string `json:"parent_id"`
	UpdateTime int64  `json:"update_time"`
}

type lifeWatermark struct {
	ID   int64 `json:"id"`
	Time int64 `json:"time"`
}

// 浏览类事件，和文件增删无关
func isBrowseType(t int) bool {
	switch t {
	case 3, 4, 7, 8, 9, 10, 19:
		return true
	}
	return false
}

func isAddType(t int) bool {
	switch t {
	case 1, 2, 14, 17, 18, 23:
		return true
	}
	return false
}

func isMoveType(t int) bool {
	switch t {
	case 5, 6, 20, 24:
		return true
	}
	return false
}

func atoi64(s string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n
}

func (a *App) watermarkPath() string {
	return filepath.Join(filepath.Dir(a.cfgPath), "life-watermark.json")
}

func (a *App) loadWatermark() lifeWatermark {
	var w lifeWatermark
	if b, err := os.ReadFile(a.watermarkPath()); err == nil {
		_ = json.Unmarshal(b, &w)
	}
	return w
}

func (a *App) saveWatermark(w lifeWatermark) {
	b, err := json.Marshal(w)
	if err != nil {
		return
	}
	tmp := a.watermarkPath() + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		_ = os.Rename(tmp, a.watermarkPath())
	}
}

// fetchLifeSince 只拉"比 since 更新"的事件（115 按时间倒序返回）。
// 一旦遇到 <= since 的事件就停止翻页，正常情况只需要 1 次调用。
func fetchLifeSince(cli *C115, since int64, maxPages int) ([]lifeEvent, error) {
	out := make([]lifeEvent, 0, 64)
	for page := 0; page < maxPages; page++ {
		u := fmt.Sprintf("%s/files/life/behavior/detail?limit=100&offset=%d", cli.WebBase, page*100)
		req, _ := http.NewRequest("GET", u, nil)
		raw, err := cli.do(req)
		if err != nil {
			return out, err
		}
		var r struct {
			State bool `json:"state"`
			Data  struct {
				List     []lifeEvent `json:"list"`
				NextPage bool        `json:"next_page"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			return out, fmt.Errorf("解析操作事件失败: %s", truncate(string(raw), 120))
		}
		if !r.State {
			return out, fmt.Errorf("读取操作事件被拒绝: %s", truncate(string(raw), 120))
		}
		stop := false
		for _, ev := range r.Data.List {
			id := atoi64(ev.ID)
			if since > 0 && id <= since {
				stop = true
				break
			}
			out = append(out, ev)
		}
		if stop || !r.Data.NextPage || len(r.Data.List) == 0 {
			break
		}
	}
	return out, nil
}

// relFromBreadcrumb 把「根目录/云下载/AB」换算成相对配置根的路径 /AB。
// 返回 false 表示这条事件不在配置的网盘路径之下。
func relFromBreadcrumb(names []string, rootBase string) (string, bool) {
	if len(names) == 0 {
		return "", false
	}
	segs := names
	if segs[0] == "根目录" {
		segs = segs[1:]
	}
	if rootBase == "" {
		return "/" + escJoined(segs), true
	}
	for i, s := range segs {
		if s != rootBase {
			continue
		}
		rest := segs[i+1:]
		if len(rest) == 0 {
			return "", true
		}
		return "/" + escJoined(rest), true
	}
	return "", false
}

// escJoined 把每一段里的 "/" 转义后拼起来（与目录树解析保持同一套规则）
func escJoined(segs []string) string {
	out := make([]string, len(segs))
	for i, s := range segs {
		out[i] = escName(s)
	}
	return strings.Join(out, "/")
}

// breadcrumbRel 查某个目录相对配置根的路径（带 cid 缓存）
func (a *App) breadcrumbRel(cfg *Config, cli *C115, cid string) (string, bool) {
	if cid == "" || cid == "0" {
		return "", true
	}
	a.lifeMu.Lock()
	if v, ok := a.lifeDirs[cid]; ok {
		a.lifeMu.Unlock()
		return v, true
	}
	a.lifeMu.Unlock()

	u := fmt.Sprintf("%s/files?aid=1&cid=%s&limit=1&show_dir=1", cli.WebBase, url.QueryEscape(cid))
	req, _ := http.NewRequest("GET", u, nil)
	raw, err := cli.do(req)
	if err != nil {
		return "", false
	}
	var r struct {
		State bool `json:"state"`
		Path  []struct {
			Name string `json:"name"`
		} `json:"path"`
	}
	if json.Unmarshal(raw, &r) != nil || !r.State {
		return "", false
	}
	names := make([]string, 0, len(r.Path))
	for _, p := range r.Path {
		names = append(names, p.Name)
	}
	rel, ok := relFromBreadcrumb(names, rootBaseName(cfg))
	if !ok {
		return "", false
	}
	a.lifeMu.Lock()
	if a.lifeDirs == nil {
		a.lifeDirs = map[string]string{}
	}
	a.lifeDirs[cid] = rel
	a.lifeMu.Unlock()
	return rel, true
}

// rootBaseName 配置的网盘路径最后一段（/云下载 → 云下载）
func rootBaseName(cfg *Config) string {
	if cfg == nil {
		return ""
	}
	s := strings.Trim(strings.TrimSpace(cfg.Strm.RootName), "/")
	if i := strings.LastIndex(s, "/"); i >= 0 {
		s = s[i+1:]
	}
	return s
}

// handleWatchRun 手动触发一次增量同步（界面「立即同步」/ 排障用）
func (a *App) handleWatchRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	a.jobMu.Lock()
	if a.running {
		a.jobMu.Unlock()
		writeJSON(w, map[string]any{"ok": false, "error": "任务正在运行"})
		return
	}
	a.running = true
	a.jobMu.Unlock()
	go func() {
		defer func() {
			a.jobMu.Lock()
			a.running = false
			a.progress = ""
			a.progressPct = 0
			a.jobMu.Unlock()
		}()
		a.setProgress("正在同步最近操作…")
		a.setProgressPct(30)
		stat, err := a.incrementalSync(a.snapshot())
		a.jobMu.Lock()
		if err != nil {
			a.lastErr = err.Error()
			a.logf("[WATCH] 手动增量失败｜%v", err)
		} else {
			a.lastStat = stat
			a.lastRun = time.Now()
			a.lastErr = ""
		}
		a.jobMu.Unlock()
	}()
	writeJSON(w, map[string]any{"ok": true})
}

// incrementalSync 拉一次最近操作并应用（返回本次改动统计）
func (a *App) incrementalSync(cfg *Config) (GenStat, error) {
	start := time.Now()
	var stat GenStat
	if strings.TrimSpace(cfg.Strm.OutDir) == "" {
		return stat, fmt.Errorf("还没有设置本地保存路径，跳过实时监控")
	}
	if cfg.genCookieName() == "" {
		return stat, fmt.Errorf("还没有可用的 115 网页 Cookie 凭据，跳过实时监控")
	}
	cli := newC115ByName(cfg, cfg.genCookieName())
	if cli.Cookie == "" {
		return stat, fmt.Errorf("没有网页版 cookie，无法读取操作事件")
	}
	wm := a.loadWatermark()
	// 只取比水位更新的事件；水位为 0 时第一页用于建立水位
	events, err := fetchLifeSince(cli, wm.ID, 10)
	if err != nil {
		return stat, err
	}
	if len(events) == 0 {
		// 没有新事件时也要偶尔留一行，否则排障时无法确认监控还活着（10 分钟最多一条）
		a.jobMu.Lock()
		ok := time.Since(a.lastWatchQuietLog) >= 10*time.Minute
		if ok {
			a.lastWatchQuietLog = time.Now()
		}
		a.jobMu.Unlock()
		if ok {
			a.logf("[WATCH] 无新事件｜水位 %d", wm.ID)
		}
		return stat, nil
	}
	if wm.ID == 0 {
		newest := events[0]
		a.saveWatermark(lifeWatermark{ID: atoi64(newest.ID), Time: newest.UpdateTime})
		a.logf("[WATCH] 首次增量同步：记录水位 %s，之后只处理新事件", newest.ID)
		return stat, nil
	}

	// 事件分类：
	//   新增视频文件          → 快路径（1 次面包屑 + 直接写 strm）
	//   非视频文件（有扩展名） → 直接忽略，不触发任何同步
	//   文件夹/改名/移动/删除  → 路径或旧文件无法确定，转一次全量目录树校准
	needFull := ""
	// 一页 100 条，抓到 1000 条说明积压太多，可能中间有遗漏 → 直接全量
	if len(events) >= 1000 {
		needFull = fmt.Sprintf("事件过多（%d 条）", len(events))
	}
	for _, ev := range events {
		if needFull != "" {
			break
		}
		if isBrowseType(ev.Type) {
			continue
		}
		ext := strings.ToLower(pathExt(ev.Name))
		isVideo := videoExt[ext]
		switch ev.Type {
		case 1: // 上传图片
			continue
		case 22: // 删除
			if isVideo {
				needFull = fmt.Sprintf("删除 %s", ev.Name)
			}
		case 5, 6, 20, 24: // 移动 / 改名（文件或目录）
			if isVideo || ext == "" {
				needFull = fmt.Sprintf("移动/改名 %s", ev.Name)
			}
		case 17, 18: // 新建目录 / 复制目录
			needFull = fmt.Sprintf("目录变更 %s", ev.Name)
		case 2, 14, 23: // 新增文件
			if isVideo {
				continue // 走快路径
			}
			if ext == "" {
				needFull = fmt.Sprintf("可能是文件夹 %s", ev.Name)
			}
		default:
			needFull = fmt.Sprintf("未知事件 type=%d name=%s", ev.Type, ev.Name)
		}
		if needFull != "" {
			break
		}
	}
	if needFull != "" {
		a.logf("[WATCH] 检测到需要全量校准的变更（%s），转全量目录树校准", needFull)
		res, err := a.exportTreeNow(cfg)
		if err != nil {
			return stat, err
		}
		prev := a.prevTreeName(res.Name)
		prevPath := ""
		if prev != "" {
			prevPath = filepath.Join(a.treeDir(), prev)
		}
		stat, err = a.generateFromTree(cfg, filepath.Join(a.treeDir(), res.Name), prevPath)
		if err != nil {
			return stat, err
		}
		a.saveWatermark(lifeWatermark{ID: atoi64(events[0].ID), Time: events[0].UpdateTime})
		a.logf("[WATCH] 全量校准完成｜监控路径：%s｜耗时：%d ms｜成功：%d｜失败：%d｜跳过：%d｜移除：%d",
			nonEmpty(cfg.Strm.RootName, "/"), time.Since(start).Milliseconds(),
			stat.Created+stat.Changed, stat.Failed, stat.Skipped, stat.Removed)
		return stat, nil
	}

	cred := activeCredName(cfg)
	ident := credIdent(cfg, cred)
	trash := a.newTrashDir()
	applied := 0
	// 本次增量里真正新增/移除的本地 strm 路径，用来通知 Emby（只刷这些路径所在的目录）
	var createdLocal, removedLocal []string
	skipBrowse, skipOut, skipNonVideo := 0, 0, 0

	for i := len(events) - 1; i >= 0; i-- { // 从旧到新处理
		ev := events[i]
		if atoi64(ev.ID) <= wm.ID {
			break
		}
		if isBrowseType(ev.Type) {
			skipBrowse++
			continue
		}
		parent, ok := a.breadcrumbRel(cfg, cli, ev.ParentID)
		if !ok {
			skipOut++
			continue // 不在配置目录下
		}
		full := parent + "/" + escName(ev.Name)
		if parent == "" {
			full = "/" + escName(ev.Name)
		}
		isVideo := videoExt[strings.ToLower(pathExt(ev.Name))]
		switch {
		case ev.Type == 22: // 删除
			if !isVideo {
				skipNonVideo++
				continue
			}
			target := findLocalStrm(cfg, full)
			if target == "" {
				continue
			}
			if err := a.trashFile(trash, cfg.Strm.OutDir, target); err != nil {
				a.logf("[ERR] 增量删除失败 %s｜%v", target, err)
				continue
			}
			stat.Removed++
			applied++
			removedLocal = append(removedLocal, target)
		case isAddType(ev.Type) || isMoveType(ev.Type): // 新增 / 改名 / 移动
			if !isVideo {
				skipNonVideo++
				continue
			}
			target := localTargetFor(cfg, full)
			content := buildTreeContent(cfg, full)
			if old, err := os.ReadFile(target); err == nil && sameStrm(string(old), content) {
				stat.Skipped++
				continue
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				continue
			}
			isNew := false
			if _, err := os.Stat(target); err == nil {
				stat.Changed++
			} else {
				stat.Created++
				isNew = true
			}
			if err := os.WriteFile(target, []byte(content+"\n"), 0o644); err != nil {
				a.logf("[ERR] 增量写入失败 %s｜%v", target, err)
				continue
			}
			if isNew {
				createdLocal = append(createdLocal, target)
			}
			stat.Files++
			applied++
			a.putPathRefFull(pathRefKey(ident, full), full, ev.PickCode, cred)
		}
	}

	if applied > 0 {
		a.savePathIndex()
		a.keepRecentTrash()
		a.notifyEmbyChanges(cfg, createdLocal, removedLocal)
	}
	a.saveWatermark(lifeWatermark{ID: atoi64(events[0].ID), Time: events[0].UpdateTime})
	a.logf("[WATCH] 增量完成｜监控路径：%s｜耗时：%d ms｜成功：%d｜失败：%d｜跳过：%d｜移除：%d｜事件：%d｜跳过明细：浏览 %d/非视频 %d/目录外 %d",
		nonEmpty(cfg.Strm.RootName, "/"), time.Since(start).Milliseconds(),
		stat.Created+stat.Changed, stat.Failed, stat.Skipped, stat.Removed, len(events),
		skipBrowse, skipNonVideo, skipOut)
	return stat, nil
}
