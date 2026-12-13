package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ---------------------------------------------------------------- 目录树导出
//
// 规则：在「网盘路径」上导出目录树 txt → 下载到本地 tree/ → 删掉云上的 txt。
// 导出、删除用网页 cookie；下载必须走开放平台（扫码 cookie 过不了 CDN 签名）。

const (
	treeDirName    = "tree"
	treeSuffix     = "_目录树.txt"
	treeKeepFiles  = 2
	treeWaitExport = 120 * time.Second
	treePollEvery  = 3 * time.Second
)

// treeDir 本地存放目录树的目录（与 config.json 同级的 tree/）
func (a *App) treeDir() string {
	return filepath.Join(filepath.Dir(a.cfgPath), treeDirName)
}

// exportDir 发起导出任务（115 只允许同时跑一个）
func exportDir(cli *C115, rootCID string) error {
	form := url.Values{}
	form.Set("file_ids", rootCID)
	form.Set("target", "U_1_"+rootCID)
	form.Set("layer_limit", "0")
	req, _ := http.NewRequest("POST", cli.WebBase+"/files/export_dir", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	raw, err := cli.do(req)
	if err != nil {
		return err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("导出接口返回异常: %s", truncate(string(raw), 160))
	}
	if ok, _ := m["state"].(bool); !ok {
		return fmt.Errorf("导出被拒绝: %s", truncate(string(raw), 160))
	}
	return nil
}

// listTreeNames 当前网盘目录下的目录树文件名集合
func listTreeNames(cli *C115, rootCID string) map[string]bool {
	out := map[string]bool{}
	list, err := cli.listDir(rootCID)
	if err != nil {
		return out
	}
	for _, it := range list {
		if strings.HasSuffix(it.Name(), treeSuffix) {
			out[it.Name()] = true
		}
	}
	return out
}

// waitNewTree 轮询等待一个新出现的目录树文件。
// 注意：115 是"边生成边写文件"，文件一出现就能被列到，
// 所以必须等到**大小连续两次不变**才算写完整，否则会拿到半棵树。
func (a *App) waitNewTree(cli *C115, rootCID string, before map[string]bool, timeout time.Duration) (*Item, error) {
	deadline := time.Now().Add(timeout)
	start := time.Now()
	lastLog := start
	lastName, lastSize := "", int64(-1)
	var lastErr error
	for {
		list, err := cli.listDir(rootCID)
		if err == nil {
			var best *Item
			for i := range list {
				it := list[i]
				if !strings.HasSuffix(it.Name(), treeSuffix) || before[it.Name()] {
					continue
				}
				if best == nil || it.Name() > best.Name() {
					best = &it
				}
			}
			if best != nil {
				if best.Name() == lastName && best.S == lastSize && best.S > 0 {
					return best, nil // 连续两次大小一致 → 写完了
				}
				lastName, lastSize = best.Name(), best.S
			}
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			if lastErr != nil {
				return nil, fmt.Errorf("等待导出超时（最后一次错误：%v）", lastErr)
			}
			return nil, errors.New("等待导出超时（120 秒内没看到完整的目录树文件）")
		}
		time.Sleep(treePollEvery)
		if time.Since(lastLog) >= 15*time.Second {
			a.logf("[GEN] 仍在等待 115 生成目录树…已等 %d 秒", int(time.Since(start).Seconds()))
			lastLog = time.Now()
		}
	}
}

// downloadTreeFile 用开放平台换直链再下载（扫码 cookie 过不了 CDN 签名）。
// want > 0 时校验字节数：115 边写边可下载，长度不符说明还没写完，必须重试。
func (a *App) downloadTreeFile(cfg *Config, pc string, want int64) ([]byte, error) {
	name := openCredName(cfg)
	if name == "" {
		return nil, errors.New("没有可用的「115 开放平台」凭据，无法下载目录树")
	}
	cli := newC115ByName(cfg, name)
	cli.Token = a.ensureOpenToken(name)
	if cli.Token == "" {
		return nil, errors.New("开放平台 token 不可用（可能已失效或刷新被限流），请稍后重试")
	}
	u, err := cli.downloadURL(pc)
	if err != nil {
		return nil, err
	}
	req, _ := http.NewRequest("GET", u, nil)
	// CDN 对 115Browser UA 会要求浏览器会话 cookie；普通 Chrome UA 可以直接取
	req.Header.Set("User-Agent", defaultUAOpen)
	hc := &http.Client{Timeout: 60 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("下载目录树失败：HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	if want > 0 && int64(len(raw)) != want {
		return nil, fmt.Errorf("目录树还没写完（已下载 %d 字节，云端 %d 字节）", len(raw), want)
	}
	return raw, nil
}

// deleteCloudFile 删除云上的目录树文件（开放平台；网页 cookie 没有写权限）
func (a *App) deleteCloudFile(cfg *Config, fid string) error {
	name := openCredName(cfg)
	if name == "" {
		return errors.New("没有开放平台凭据，跳过删除")
	}
	cli := newC115ByName(cfg, name)
	cli.Token = a.ensureOpenToken(name)
	if cli.Token == "" {
		return errors.New("开放平台 token 不可用，跳过删除")
	}
	form := url.Values{}
	form.Set("file_ids", fid)
	req, _ := http.NewRequest("POST", cli.OpenBase+"/open/ufile/delete", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	raw, err := cli.do(req)
	if err != nil {
		return err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("删除接口返回异常: %s", truncate(string(raw), 160))
	}
	if ok, _ := m["state"].(bool); !ok {
		return fmt.Errorf("删除被拒绝: %s", truncate(string(raw), 160))
	}
	return nil
}

// openCredName 第一条开放平台凭据的名字
func openCredName(cfg *Config) string {
	for _, e := range cfg.Cookies {
		if e.Type == "115open" && strings.TrimSpace(e.Value) != "" {
			return e.Name
		}
	}
	return ""
}

// keepRecentTrees 只保留最新的 N 份目录树
func (a *App) keepRecentTrees() {
	dir := a.treeDir()
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "tree-") && strings.HasSuffix(e.Name(), ".txt") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for len(names) > treeKeepFiles {
		_ = os.Remove(filepath.Join(dir, names[0]))
		names = names[1:]
	}
}

// treeExportResult 一次「导出→下载→删除」的结果
type treeExportResult struct {
	Name    string
	Bytes   int
	Lines   int
	Deleted bool
}

// exportTreeNow 完整跑一遍：导出 → 等生成 → 下载 → 落盘 → 删云端。返回本地文件名。
func (a *App) exportTreeNow(cfg *Config) (treeExportResult, error) {
	var res treeExportResult
	root := strings.TrimSpace(cfg.Strm.RootCID)
	if root == "" {
		root = "0"
	}
	web := newC115ByName(cfg, activeCredName(cfg))
	if web.Cookie == "" && web.Token == "" {
		return res, errors.New("还没有可用的网盘凭据")
	}

	a.setProgress("正在导出目录树…")
	a.setProgressPct(10)
	before := listTreeNames(web, root)
	if err := exportDir(web, root); err != nil {
		return res, err
	}
	a.logf("[GEN] 已发起目录树导出｜监控路径：%s", nonEmpty(cfg.Strm.RootName, "/"))

	a.setProgress("等待 115 生成目录树…")
	a.setProgressPct(25)
	it, err := a.waitNewTree(web, root, before, treeWaitExport)
	if err != nil {
		return res, err
	}
	a.logf("[GEN] 目录树已生成：%s（%d 字节）", it.Name(), it.S)

	a.setProgress("正在下载目录树…")
	a.setProgressPct(45)
	var raw []byte
	for attempt := 1; attempt <= 5; attempt++ {
		raw, err = a.downloadTreeFile(cfg, it.Pc, it.S)
		if err == nil {
			break
		}
		a.logf("[GEN] 目录树下载重试 %d/5｜%v", attempt, err)
		if attempt < 5 {
			time.Sleep(2 * time.Second)
		}
	}
	if err != nil {
		return res, fmt.Errorf("%w；云上的文件已保留", err)
	}

	// 先落盘再删云文件：下载失败时不会丢
	if err := os.MkdirAll(a.treeDir(), 0o755); err != nil {
		return res, err
	}
	name := "tree-" + time.Now().Format("20060102-150405") + ".txt"
	if err := os.WriteFile(filepath.Join(a.treeDir(), name), raw, 0o644); err != nil {
		return res, err
	}
	a.keepRecentTrees()

	a.setProgress("正在删除云端目录树…")
	a.setProgressPct(60)
	deleted := false
	if err := a.deleteCloudFile(cfg, it.Fid); err != nil {
		a.logf("[ERR] 删除云端目录树失败（不影响本地）｜%v", err)
	} else {
		deleted = true
	}

	lines := 0
	for _, ln := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		if strings.TrimSpace(ln) != "" {
			lines++
		}
	}
	// 完整性兜底：树至少要有根 + 一个节点，UTF-16 不能是奇数长度（说明截断）
	if lines < 3 {
		return res, fmt.Errorf("目录树内容异常（只有 %d 行），已放弃本次生成；云上的文件已保留", lines)
	}
	if len(raw) >= 2 && raw[0] == 0xFF && raw[1] == 0xFE && len(raw)%2 != 0 {
		return res, fmt.Errorf("目录树字节数不是偶数，疑似被截断；已放弃本次生成；云上的文件已保留")
	}
	a.logf("[GEN] 目录树已下载：%s（%d 行），云端文件已删除=%v", name, lines, deleted)
	res = treeExportResult{Name: name, Bytes: len(raw), Lines: lines, Deleted: deleted}
	return res, nil
}

// handleTreeExport 手动触发一次「导出→下载→删除」，供界面与验收使用
func (a *App) handleTreeExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	a.jobMu.Lock()
	busy := a.running
	a.jobMu.Unlock()
	if busy {
		http.Error(w, "任务正在运行，请稍后再试", http.StatusConflict)
		return
	}
	start := time.Now()
	res, err := a.exportTreeNow(a.snapshot())
	if err != nil {
		a.logf("[ERR] 目录树导出失败｜%v", err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]any{
		"ok":      true,
		"file":    res.Name,
		"bytes":   res.Bytes,
		"lines":   res.Lines,
		"deleted": res.Deleted,
		"ms":      time.Since(start).Milliseconds(),
	})
}

// handleCredHealth 逐条检测凭据是否可用（网页 cookie 列一次根目录，开放平台换一次 token）
func (a *App) handleCredHealth(w http.ResponseWriter, r *http.Request) {
	cfg := a.snapshot()
	root := strings.TrimSpace(cfg.Strm.RootCID)
	if root == "" {
		root = "0"
	}
	type item struct {
		Name  string `json:"name"`
		Type  string `json:"type"`
		OK    bool   `json:"ok"`
		Msg   string `json:"msg"`
		MS    int64  `json:"ms"`
		Count int    `json:"count,omitempty"`
	}
	out := make([]item, 0, len(cfg.Cookies))
	want := strings.TrimSpace(r.URL.Query().Get("name"))
	for _, e := range cfg.Cookies {
		if want != "" && e.Name != want {
			continue
		}
		it := item{Name: e.Name, Type: e.Type}
		if strings.TrimSpace(e.Value) == "" {
			it.Msg = "未配置"
			out = append(out, it)
			continue
		}
		t0 := time.Now()
		if e.Type == "115open" {
			// 点「检测」是明确的手动动作：允许清掉上次的「已失效」判定再试一次，
			// 否则换了新 refresh_token 也永远试不到。
			if cfg.Open.Invalid {
				a.mu.Lock()
				a.cfg.Open.Invalid = false
				a.cfg.Open.AccessToken = ""
				a.cfg.Open.ExpireAt = 0
				_ = saveConfig(a.cfgPath, a.cfg)
				a.mu.Unlock()
				a.logf("[AUTH] 手动检测：重置开放平台「已失效」标记，重新尝试刷新")
			}
			cli := newC115ByName(cfg, e.Name)
			cli.Token = a.ensureOpenToken(e.Name)
			if cli.Token == "" {
				it.Msg = "token 不可用（失效、刷新被限流，或 refresh_token 格式不对）"
			} else {
				list, err := cli.listDir(root)
				if err != nil && isOpenAuthErr(err) {
					if nt := a.forceRefreshOpenToken(e.Name); nt != "" {
						cli.Token = nt
						list, err = cli.listDir(root)
					} else {
						it.Msg = "access_token 已失效，115 刷新被限流；请 3–5 分钟后点「检测」重试"
						it.MS = time.Since(t0).Milliseconds()
						out = append(out, it)
						continue
					}
				}
				if err != nil {
					it.Msg = truncate(err.Error(), 120)
				} else {
					it.OK = true
					it.Msg = "正常"
					it.Count = len(list)
				}
			}
		} else {
			cli := newC115ByName(cfg, e.Name)
			if list, err := cli.listDir(root); err != nil {
				it.Msg = truncate(err.Error(), 120)
			} else {
				it.OK = true
				it.Msg = "正常"
				it.Count = len(list)
			}
		}
		it.MS = time.Since(t0).Milliseconds()
		out = append(out, it)
	}
	writeJSON(w, map[string]any{"ok": true, "items": out})
}
