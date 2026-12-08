package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// ---------------------------------------------------------------- 目录 cid 缓存
//
// 播放时把"路径 → 115 目录 id"记下来。下次播同一路径（或同系列第二部）时，
// 前面几层目录可以直接跳过，只列最后一层，从而把 5–6 次调用压到 1–2 次。
//
// 只缓存"目录"，不缓存文件；文件级 pickcode 仍由 path-index.json 负责。
// 换网盘路径（root_cid 变化）时整份缓存作废。

type dirIndexFile struct {
	Root string            `json:"root"`
	Dirs map[string]string `json:"dirs"`
}

func (a *App) dirCidPath() string {
	return filepath.Join(filepath.Dir(a.cfgPath), "dir-index.json")
}

// loadDirIndex 启动时加载；配置根变过就整份丢弃
func (a *App) loadDirIndex(cfg *Config) {
	b, err := os.ReadFile(a.dirCidPath())
	if err != nil {
		return
	}
	var f dirIndexFile
	if json.Unmarshal(b, &f) != nil || f.Dirs == nil {
		return
	}
	root := strings.TrimSpace(cfg.Strm.RootCID)
	if f.Root != root {
		if a.cfg != nil {
			a.logf("[CACHE] 网盘路径已变化，丢弃旧的目录 cid 缓存（%d 条）", len(f.Dirs))
		}
		_ = os.Remove(a.dirCidPath())
		return
	}
	a.dirCidMu.Lock()
	a.dirCid = f.Dirs
	a.dirCidRoot = f.Root
	a.dirCidMu.Unlock()
}

// saveDirIndex 落盘（原子替换）
func (a *App) saveDirIndex() {
	a.dirCidMu.RLock()
	m := make(map[string]string, len(a.dirCid))
	for k, v := range a.dirCid {
		m[k] = v
	}
	root := a.dirCidRoot
	a.dirCidMu.RUnlock()
	if root == "" {
		if cfg := a.snapshot(); cfg != nil {
			root = strings.TrimSpace(cfg.Strm.RootCID)
		}
	}
	b, err := json.Marshal(dirIndexFile{Root: root, Dirs: m})
	if err != nil {
		return
	}
	tmp := a.dirCidPath() + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		_ = os.Rename(tmp, a.dirCidPath())
	}
}

func (a *App) putDirRef(path, cid string) bool {
	if path == "" || cid == "" {
		return false
	}
	a.dirCidMu.Lock()
	defer a.dirCidMu.Unlock()
	if a.dirCid == nil {
		a.dirCid = map[string]string{}
	}
	if a.dirCid[path] == cid {
		return false
	}
	a.dirCid[path] = cid
	return true
}

func (a *App) getDirRef(path string) (string, bool) {
	a.dirCidMu.RLock()
	defer a.dirCidMu.RUnlock()
	c, ok := a.dirCid[path]
	return c, ok && c != ""
}

// dropDirPrefixes 清掉这条路径上所有"目录级"缓存（用于缓存过期时重试）
func (a *App) dropDirPrefixes(p string) bool {
	segs := splitRemotePath(p)
	if len(segs) == 0 {
		return false
	}
	a.dirCidMu.Lock()
	defer a.dirCidMu.Unlock()
	removed := false
	cur := ""
	for i := 0; i < len(segs)-1; i++ { // 只清目录层级，最后一级是文件
		cur += "/" + segs[i]
		if _, ok := a.dirCid[cur]; ok {
			delete(a.dirCid, cur)
			removed = true
		}
	}
	return removed
}
