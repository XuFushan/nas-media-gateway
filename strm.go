package main

import (
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var videoExt = map[string]bool{
	".mkv": true, ".mp4": true, ".ts": true, ".m2ts": true, ".avi": true,
	".mov": true, ".wmv": true, ".flv": true, ".webm": true, ".rmvb": true,
	".rm": true, ".iso": true, ".m4v": true, ".mpg": true, ".mpeg": true,
}

type GenStat struct {
	Created int `json:"created"`
	Changed int `json:"changed"`
	Removed int `json:"removed"`
	Skipped int `json:"skipped"`
	Failed  int `json:"failed"`
	Files   int `json:"files"`
}

// fileName 用 pickcode 反查文件名，查不到就回退成 pickcode
func (a *App) fileName(pc string) string {
	a.idxMu.RLock()
	defer a.idxMu.RUnlock()
	if n, ok := a.idx[pc]; ok && n != "" {
		return filepath.Base(n)
	}
	return pc
}

// saveIndex 把 pickcode→文件名 映射落盘，重启后播放日志仍能显示名字
func (a *App) saveIndex(idx map[string]string) {
	dirs := make(map[string][]string, len(idx))
	for pc, p := range idx {
		d := filepath.Dir(p)
		dirs[d] = append(dirs[d], pc)
	}
	a.idxMu.Lock()
	a.idx = idx
	a.idxMu.Unlock()
	a.dirMu.Lock()
	a.dirIdx = dirs
	a.dirMu.Unlock()
	if b, err := json.Marshal(idx); err == nil {
		_ = os.WriteFile(filepath.Join(filepath.Dir(a.cfgPath), "strm-index.json"), b, 0o644)
	}
}

// loadIndex 启动时读回映射
func (a *App) loadIndex() {
	b, err := os.ReadFile(filepath.Join(filepath.Dir(a.cfgPath), "strm-index.json"))
	if err != nil {
		a.idx = map[string]string{}
		return
	}
	m := map[string]string{}
	if json.Unmarshal(b, &m) == nil {
		a.idx = m
	} else {
		a.idx = map[string]string{}
	}
	dirs := make(map[string][]string, len(m))
	for pc, p := range m {
		d := filepath.Dir(p)
		dirs[d] = append(dirs[d], pc)
	}
	if a.dirIdx == nil {
		a.dirIdx = map[string][]string{}
	}
	a.dirIdx = dirs
}

// ownersPath 归属文件，和配置放在同一目录
func (a *App) ownersPath() string {
	return filepath.Join(filepath.Dir(a.cfgPath), "strm-owners.json")
}

// loadOwners 启动时读回归属表
func (a *App) loadOwners() {
	m := map[string]string{}
	if b, err := os.ReadFile(a.ownersPath()); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	a.ownersMu.Lock()
	a.owners = m
	a.ownersMu.Unlock()
}

// saveOwners 落盘
func (a *App) saveOwners() {
	a.ownersMu.Lock()
	m := make(map[string]string, len(a.owners))
	for k, v := range a.owners {
		m[k] = v
	}
	a.ownersMu.Unlock()
	if b, err := json.Marshal(m); err == nil {
		_ = os.WriteFile(a.ownersPath(), b, 0o644)
	}
}

// ownerIDFor 当前生成任务的指纹：参数一变就是另一个「任务」
func ownerIDFor(cfg *Config) string {
	h := sha1.Sum([]byte(cfg.Strm.RootCID + "|" + cfg.Strm.OutDir + "|" + cfg.Strm.PublicBase))
	return fmt.Sprintf("%x", h[:6])
}

func (a *App) generate() (GenStat, error) {
	cfg := a.snapshot()
	cli := a.activeClient(cfg)
	stat := GenStat{}
	alive := map[string]bool{}
	idx := map[string]string{} // pickcode -> 文件名

	a.setProgress("正在读取 115 目录…")
	paths, items, err := a.walkAll(cli, cfg.Strm.RootCID)
	if err != nil {
		return stat, err
	}
	a.setProgress(fmt.Sprintf("扫描到 %d 个文件，开始写入…", len(paths)))

	base := strings.TrimRight(cfg.Strm.PublicBase, "/")
	token := cfg.Auth.Token
	// 路径模式：strm 里写 /p/<hash>，不写字面 pickcode（播放时再解析）
	pathMode := strings.EqualFold(cfg.Strm.PlayMode, "path")
	pathIdxChanged := false
	// 本次真正新增/移除的本地 strm 路径，生成完用来通知 Emby（只刷这些路径所在的目录）
	var createdLocal, removedLocal []string
	for i, p := range paths {
		if !videoExt[strings.ToLower(filepath.Ext(p))] {
			continue
		}
		pc := items[i].Pc
		if pc == "" {
			continue
		}
		rel := p
		segs := strings.Split(strings.TrimPrefix(rel, "/"), "/")
		for i := range segs {
			segs[i] = safeSeg(segs[i])
		}
		target := filepath.Join(cfg.Strm.OutDir, filepath.Join(segs...))
		target = strings.TrimSuffix(target, filepath.Ext(target)) + ".strm"
		alive[target] = true
		idx[pc] = p

		// 只走 302 直连
		//   id 模式：/play/<pickcode>.ext
		//   path 模式：/api/strm/<凭据名>/<完整路径>.mkv（路径里的扩展名已是文件名的一部分）
		entry := "/play/"
		id := pc
		if pathMode {
			cred := activeCredName(cfg)
			ident := credIdent(cfg, cred)
			entry = "/api/strm/"
			id = escapeSegment(ident) + "/" + escapePathSegments(p)
			key := pathRefKey(ident, p)
			if a.putPathRefFull(key, p, pc, cred) {
				pathIdxChanged = true
			}
		}
		content := base + entry + id
		// id 模式需要补扩展名：部分播放器（Infuse 等）依赖 URL 后缀判断容器格式
		if !pathMode {
			if ext := strings.ToLower(filepath.Ext(p)); ext != "" {
				content += ext
			}
		}
		if token != "" && !cfg.Auth.NoToken {
			content += "?k=" + token
		}
		// F12：开启签名时给这条地址加时效签名
		if cfg.Auth.SignStrm {
			signPath := entry + id
			if !pathMode {
				if ext := strings.ToLower(filepath.Ext(p)); ext != "" {
					signPath += ext
				}
			}
			content = signPlayURL(cfg, content, signPath)
		}
		if old, err := os.ReadFile(target); err == nil && strings.TrimSpace(string(old)) == content {
			stat.Skipped++
			stat.Files++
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
			a.logf("[ERR] strm 写入失败 %s｜%v", target, err)
		} else if isNew {
			createdLocal = append(createdLocal, target)
		}
		stat.Files++
	}

	oowner := ownerIDFor(cfg)
	a.ownersMu.Lock()
	if a.owners == nil {
		a.owners = map[string]string{}
	}
	for p := range alive {
		a.owners[p] = oowner
	}
	snapshot := make(map[string]string, len(a.owners))
	for k, v := range a.owners {
		snapshot[k] = v
	}
	a.ownersMu.Unlock()
	a.saveOwners()

	if cfg.Strm.Prune {
		a.setProgress("清理失效 strm…")
		removed, _ := pruneStrm(cfg.Strm.OutDir, alive, snapshot, oowner)
		stat.Removed = len(removed)
		removedLocal = append(removedLocal, removed...)
	}
	a.saveIndex(idx)
	if pathIdxChanged {
		a.savePathIndex()
	}

	// 只有新增/删除改变了条目结构才通知媒体服务器；纯内容变化不刷库
	// （扫库不会探测 strm，播放路径由反代按本地 strm 实时改写）。
	// 打开「只通知变化路径」时，只把 createdLocal / removedLocal 报给 Emby（见 emby.go）。
	if len(createdLocal)+len(removedLocal) > 0 {
		a.notifyEmbyChanges(cfg, createdLocal, removedLocal)
	}
	return stat, nil
}

func (a *App) walkAll(cli *C115, root string) ([]string, []Item, error) {
	var paths []string
	var items []Item
	var walk func(cid, prefix string, depth int) error
	// scanPace 每次目录列表之间的间隔，把突发请求摊平成匀速，
	// 降低被 115 WAF 判定为爬虫的概率（列表本身是一次性拉全，不影响结果）。
	// 参考 OpenStrm 的默认限流 2 请求/秒，这里取 300ms≈3.3 请求/秒，略快但仍在安全区。
	const scanPace = 300 * time.Millisecond

	walk = func(cid, prefix string, depth int) error {
		if depth > 12 {
			return nil
		}
		list, err := cli.listDir(cid)
		if err != nil {
			return err
		}
		time.Sleep(scanPace)
		for _, it := range list {
			name := it.Name()
			if name == "" {
				continue
			}
			p := prefix + "/" + name
			if it.IsDir() {
				if err := walk(it.Cid, p, depth+1); err != nil {
					a.logf("[ERR] 跳过目录 %s｜%v", p, err)
				}
				continue
			}
			paths = append(paths, p)
			items = append(items, it)
		}
		return nil
	}
	if err := walk(root, "", 0); err != nil {
		return nil, nil, err
	}
	return paths, items, nil
}

func pruneStrm(root string, alive map[string]bool, owners map[string]string, owner string) ([]string, error) {
	var removed []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(p), ".strm") {
			return nil
		}
		if alive[p] {
			return nil
		}
		// 只删「本任务写的」或「没有任何任务声明过」的文件，
		// 别把另一个生成任务的产物删掉。
		if o, ok := owners[p]; ok && o != owner {
			return nil
		}
		if os.Remove(p) == nil {
			removed = append(removed, p)
		}
		return nil
	})
	return removed, err
}

// safeSeg 把文件名里 Windows/Emby 不接受的字符换掉，并限制长度。
// 只对新建文件生效，已存在的旧文件按原名保留（见 generate 里的存在性判断）。
func safeSeg(name string) string {
	r := strings.NewReplacer("/", "_", "\\", "_", ":", "_", "*", "_", "?", "_",
		"\"", "_", "<", "_", ">", "_", "|", "_")
	out := strings.TrimSpace(r.Replace(name))
	if out == "" || out == "." || out == ".." {
		out = "_"
	}
	if len(out) > 180 {
		ext := filepath.Ext(out)
		keep := 180 - len(ext)
		if keep < 1 {
			keep = 1
		}
		out = out[:keep] + ext
	}
	return out
}
