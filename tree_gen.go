package main

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ---------------------------------------------------------------- 按目录树生成
//
// 与扫描模式的区别：路径和文件名来自本地目录树，不需要任何 115 列表接口。
// strm 内容与扫描模式**逐字节一致**（同样是 /api/strm/<凭据>/<编码路径>），
// 所以两种方式可以随时互换。

// treeFilesSorted 本地所有目录树，按文件名升序（文件名带时间戳，即时间顺序）
func (a *App) treeFilesSorted() []string {
	ents, err := os.ReadDir(a.treeDir())
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(ents))
	for _, e := range ents {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "tree-") && strings.HasSuffix(e.Name(), ".txt") {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

// prevTreeName 比 name 早的最近一棵树（用来做"上次 vs 本次"对比）
func (a *App) prevTreeName(name string) string {
	prev := ""
	for _, n := range a.treeFilesSorted() {
		if n >= name {
			continue
		}
		prev = n
	}
	return prev
}

// stripRootLevel 去掉 115 导出树的第一层（它等于被导出文件夹自己的名字）。
// 例：root_name=/云下载，树里是 /云下载/AB/1.mp4 → 变成 /AB/1.mp4。
//
// 两种剥法：
//  1. 配置的 root_name 和树的第一层一致 → 按名字剥；
//  2. 不一致（网盘里把被监控的根目录改过名）→ 只要所有路径共享同一个第一层，
//     就按位置剥掉它。否则生成出来的路径会多一层，播放解析从 root_cid 往下
//     必然找不到 → 整库 502，而且清理会把这些"新路径"之外的旧 strm 全部移走。
//     路径第一层不统一时保持原样（宁可报错，也不写错地址）。
func stripRootLevel(paths []string, rootName string) []string {
	base := strings.TrimSpace(rootName)
	base = strings.Trim(base, "/")
	if i := strings.LastIndex(base, "/"); i >= 0 {
		base = base[i+1:]
	}
	if len(paths) == 0 {
		return paths
	}
	if base == "" {
		// 没配置监控路径名，树的第一层就是内容本身，不能剥
		return paths
	}
	prefix := "/" + base + "/"
	allMatch := true
	for _, p := range paths {
		if !strings.HasPrefix(p, prefix) {
			allMatch = false
			break
		}
	}
	if allMatch {
		out := make([]string, 0, len(paths))
		for _, p := range paths {
			out = append(out, p[len(prefix)-1:])
		}
		return out
	}
	// 按位置兜底：取所有路径共同的第一层
	firstOf := func(p string) string {
		q := strings.TrimPrefix(p, "/")
		if i := strings.Index(q, "/"); i >= 0 {
			return q[:i]
		}
		return ""
	}
	first := firstOf(paths[0])
	if first == "" {
		return paths
	}
	for _, p := range paths {
		if firstOf(p) != first {
			return paths // 顶层不统一，不敢剥
		}
	}
	cutPrefix := "/" + first + "/"
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		out = append(out, p[len(cutPrefix)-1:])
	}
	return out
}

// buildTreeContent 生成一条 strm 的内容。
// 路径里的中文保持原样（只转义会破坏 URL 的少数 ASCII 字符）；
// 签名用"解码后的规范路径"，与服务端 r.URL.Path 一致。
func buildTreeContent(cfg *Config, p string) string {
	base := strings.TrimRight(cfg.Strm.PublicBase, "/")
	cred := activeCredName(cfg)
	// URL 里写「账号稳定标识」而不是凭据名：同一 115 账号改凭据名/重新扫码
	// 都不会改变 strm 内容，也就不会触发 Emby 把它们当成新文件重新扫描。
	ident := credIdent(cfg, cred)
	encPath := "/api/strm/" + escapeSegment(ident) + "/" + escapePathSegments(p)
	canonical := "/api/strm/" + ident + "/" + strings.TrimPrefix(p, "/")
	// 超长路径（>2000 字符的 URL）很多播放器不认，改用 hash 短链；
	// /p/<hash> 会从路径索引里反查回完整路径。
	if len(base)+len(encPath) > 2000 {
		h := pathRefKey(ident, p)
		encPath = "/p/" + h + strings.ToLower(pathExt(p))
		canonical = encPath
	}
	content := base + encPath
	if tok := strings.TrimSpace(cfg.Auth.Token); tok != "" && !cfg.Auth.NoToken {
		content += "?k=" + tok
	}
	if cfg.Auth.SignStrm {
		content = signPlayURL(cfg, content, canonical)
	}
	return content
}

// truncateUTF8 按字节上限截断，但不切坏多字节字符
func truncateUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && (s[cut]&0xC0) == 0x80 { // 落在续字节上就往前退
		cut--
	}
	return s[:cut]
}

// targetFor 网盘路径 → 本地 strm 文件路径（文件名过长时截断，避免 ENAMETOOLONG）
func targetFor(outDir, p string) string {
	segs := strings.Split(strings.TrimPrefix(p, "/"), "/")
	for i := range segs {
		segs[i] = safeSeg(segs[i])
	}
	last := segs[len(segs)-1]
	name := strings.TrimSuffix(last, filepath.Ext(last)) + ".strm"
	if len(name) > 200 {
		name = truncateUTF8(strings.TrimSuffix(name, ".strm"), 190) + ".strm"
	}
	segs[len(segs)-1] = name
	return filepath.Join(outDir, filepath.Join(segs...))
}

// targetChain 一条网盘路径可能落在的本地 strm 候选：先是 X.strm，
// 再是 X.mp4.strm，最后是 X (2).strm…（同名不同扩展名的撞名顺序）。
func targetChain(outDir, p string) []string {
	t := targetFor(outDir, p)
	base := strings.TrimSuffix(t, ".strm")
	out := make([]string, 0, 4)
	out = append(out, t, base+pathExt(p)+".strm")
	for i := 2; i <= 9; i++ {
		out = append(out, fmt.Sprintf("%s (%d).strm", base, i))
	}
	return out
}

// strmTarget 去掉签名参数（e=/s=）后的 strm 目标地址。
// 开启播放签名后 e= 每次生成都不同，逐字节比较会让「跳过」永远不成立，
// 每轮把全库 strm 重写一遍并触发 Emby 全库扫描。
func strmTarget(s string) string {
	s = strings.TrimSpace(s)
	i := strings.Index(s, "?")
	if i < 0 {
		return s
	}
	base, q := s[:i], s[i+1:]
	keep := make([]string, 0, 4)
	for _, kv := range strings.Split(q, "&") {
		if kv == "" {
			continue
		}
		if strings.HasPrefix(kv, "e=") || strings.HasPrefix(kv, "s=") {
			continue
		}
		keep = append(keep, kv)
	}
	if len(keep) == 0 {
		return base
	}
	return base + "?" + strings.Join(keep, "&")
}

// sameStrm 两条 strm 是否指向同一条视频（忽略会变化的签名参数）
func sameStrm(old, want string) bool {
	return strmTarget(old) == strmTarget(want)
}

// strmRemotePath 从 strm 内容里取出网盘路径（/api/strm/<凭据>/<路径>）。
// 短链 /p/<hash> 无法反解，返回空。
func strmRemotePath(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	const marker = "/api/strm/"
	i := strings.Index(s, marker)
	if i < 0 {
		return ""
	}
	rest := s[i+len(marker):]
	j := strings.Index(rest, "/")
	if j < 0 {
		return ""
	}
	return "/" + rest[j+1:]
}

// strmBelongsToPath 本地文件是否就是这条网盘路径的产物。
// 换端口、换对外地址、换凭据名都不影响归属；只有网盘路径变了才算别人的。
// 老版本的路径可能多一层前缀（如 /Media/...），按文件名兜底。
func strmBelongsToPath(file, p string) bool {
	b, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	other := strmRemotePath(string(b))
	if other == "" {
		return false
	}
	return other == p || path.Base(other) == path.Base(p)
}

// strmIsSibling 本地文件是否属于「同目录、同主名、不同扩展名」的另一条视频
func strmIsSibling(file, p string) bool {
	b, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	other := strmRemotePath(string(b))
	if other == "" || other == p {
		return false
	}
	if path.Dir(other) != path.Dir(p) {
		return false
	}
	na, nb := path.Base(other), path.Base(p)
	return strings.TrimSuffix(na, path.Ext(na)) == strings.TrimSuffix(nb, path.Ext(nb))
}

// findLocalStrm 找出内容确实属于 p 的本地 strm，找不到返回空。
func findLocalStrm(cfg *Config, p string) string {
	for _, c := range targetChain(cfg.Strm.OutDir, p) {
		if strmBelongsToPath(c, p) {
			return c
		}
	}
	return ""
}

// localTargetFor 为一条要写入的路径挑本地文件：默认用裸名 X.strm，
// 只有它被「同目录、同主名、不同扩展名」的兄弟占用时才改用 X.mp4.strm。
// 这样换端口/换对外地址/换凭据只会原地覆盖，不会凭空多出一份重复文件。
func localTargetFor(cfg *Config, p string) string {
	plain := targetFor(cfg.Strm.OutDir, p)
	if !strmIsSibling(plain, p) {
		return plain
	}
	for _, c := range targetChain(cfg.Strm.OutDir, p)[1:] {
		if !strmIsSibling(c, p) {
			return c
		}
	}
	return plain
}

// generateFromTree 读本地目录树生成 strm：
//   - 本次树里的每个视频 → 写/更新 strm
//   - 上次树里有、本次树里没有 → 删掉对应 strm（只删这些，绝不碰别的文件）
func (a *App) generateFromTree(cfg *Config, localPath, prevPath string) (GenStat, error) {
	var stat GenStat
	if !strings.EqualFold(cfg.Strm.PlayMode, "path") {
		return stat, fmt.Errorf("目录树生成需要「路径模式」（当前 play_mode=%s）", cfg.Strm.PlayMode)
	}
	if strings.TrimSpace(cfg.Strm.OutDir) == "" {
		return stat, fmt.Errorf("还没有设置本地保存路径")
	}

	all, err := parseTreeFile(localPath)
	if err != nil {
		return stat, fmt.Errorf("读取目录树失败: %w", err)
	}
	totalFiles := len(all)
	// 115 导出的树会把"被导出的文件夹自己"作为第一层（根目录/云下载/...），
	// 而播放时是从配置的 cid 往下找，所以必须把这层剥掉。
	base := strings.Trim(strings.TrimSpace(cfg.Strm.RootName), "/")
	if i := strings.LastIndex(base, "/"); i >= 0 {
		base = base[i+1:]
	}
	if base != "" && totalFiles > 0 {
		n := 0
		for _, p := range all {
			if strings.HasPrefix(p, "/"+base+"/") {
				n++
			}
		}
		if n == 0 {
			a.logf("[WARN] 目录树里没有 /%s 前缀｜可能导出的是别的目录｜示例：%s", base, all[0])
		}
	}
	all = stripRootLevel(all, cfg.Strm.RootName)
	paths := videoPaths(all)
	a.logf("[GEN] 解析目录树：文件 %d 个｜视频 %d 个｜非视频跳过 %d 个", totalFiles, len(paths), totalFiles-len(paths))
	if len(paths) == 0 {
		return stat, fmt.Errorf("目录树里没有视频文件（解析出 %d 个文件）", totalFiles)
	}

	cred := activeCredName(cfg)
	ident := credIdent(cfg, cred)
	// 排序保证处理顺序确定
	sort.Strings(paths)
	perFileLog := 0
	// 本次真正新增/移除的本地 strm 路径，生成完用来通知 Emby（只刷这些路径所在的目录）
	var createdLocal, removedLocal []string
	cur := make(map[string]bool, len(paths))      // 本次树里的视频路径
	expected := make(map[string]bool, len(paths)) // 本次生成的本地 strm 文件
	for i, p := range paths {
		cur[p] = true
		// 按磁盘上的实际内容判断「谁占着 X.strm」，别再让排序决定归属：
		// 否则新增一个排序更靠前的同名文件，会把裸名悄悄换给另一条视频。
		target := localTargetFor(cfg, p)
		expected[target] = true
		content := buildTreeContent(cfg, p)
		// 记录路径索引（pickcode 留空，播放时再解析）
		a.putPathRefFull(pathRefKey(ident, p), p, "", cred)

		if old, err := os.ReadFile(target); err == nil && sameStrm(string(old), content) {
			stat.Skipped++
			stat.Files++
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			stat.Failed++
			a.logf("[ERR] 目录创建失败 %s｜%v", filepath.Dir(target), err)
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
			stat.Failed++
			a.logf("[ERR] strm 写入失败 %s｜%v", target, err)
			continue
		}
		if isNew {
			createdLocal = append(createdLocal, target)
		}
		// strm 内容变了说明网盘里这条可能换过文件，丢掉旧 pickcode 重新解析，
		// 否则会一直 302 到旧文件（换片源后表现为"播错片"）。
		a.resetPathRefPC(pathRefKey(ident, p))
		stat.Files++
		// 逐条成功日志：最多打 200 条，避免首次全量刷爆日志
		if perFileLog < 200 {
			a.logf("[STRM] 已生成 %s", target)
			perFileLog++
			if perFileLog == 200 {
				a.logf("[STRM] 后续条目不再逐条显示（本次共 %d 个变更）", len(paths))
			}
		}

		if i%300 == 0 {
			a.setProgress(fmt.Sprintf("正在按目录树生成 strm %d/%d", i+1, len(paths)))
			a.setProgressPct(i * 100 / len(paths))
		}
	}

	// 规则：以本次目录树为唯一准绳。树里没有的本地 strm 一律清掉
	//（换网盘路径、结构完全变化也照此处理）；但删除是"移入回收站"，
	// 万一树有问题还能人工恢复，不会真正丢文件。
	// 注意：界面「清理失效 strm」关闭时不做任何删除。
	if !cfg.Strm.Prune {
		a.logf("[GEN] 已关闭「清理失效 strm」，本次只增不删")
	} else {
		trash := a.newTrashDir()

		// 对比上一棵树：它里面有、本次没有的
		if prevPath != "" {
			if prevAll, err := parseTreeFile(prevPath); err == nil {
				for _, p := range videoPaths(stripRootLevel(prevAll, cfg.Strm.RootName)) {
					if cur[p] {
						continue
					}
					target := findLocalStrm(cfg, p)
					if target == "" {
						continue
					}
					if err := a.trashFile(trash, cfg.Strm.OutDir, target); err != nil {
						a.logf("[ERR] 清理 strm 失败 %s｜%v", target, err)
						continue
					}
					stat.Removed++
					removedLocal = append(removedLocal, target)
				}
			}
		}

		// 兜底：本地所有"我们生成的"、但不在本次树里的 strm（换路径留下的）
		if list := a.pruneStale(cfg, expected, trash); len(list) > 0 {
			stat.Removed += len(list)
			removedLocal = append(removedLocal, list...)
			a.logf("[GEN] 清理不在本次目录树里的旧 strm %d 条 → %s", len(list), trash)
		}
		a.keepRecentTrash()
		// 清掉清理后留下的空目录（换网盘路径时会残留一大堆空壳文件夹）
		if n := pruneEmptyDirs(cfg.Strm.OutDir); n > 0 {
			a.logf("[GEN] 清理空目录 %d 个", n)
		}
	}

	a.savePathIndex()
	// 只有新增/删除改变了条目结构才需要通知 Emby 刷库。
	// 纯内容变化（换凭据/换对外地址等）不刷：Emby 扫库本来就不会对 strm 跑 ffprobe，
	// 而播放时我们的反代每次都会重读本地 strm 换路径，不依赖 Emby 里存的旧地址。
	// 打开「只通知变化路径」时，只把 createdLocal / removedLocal 报给 Emby（见 emby.go）。
	if len(createdLocal)+len(removedLocal) > 0 {
		a.notifyEmbyChanges(cfg, createdLocal, removedLocal)
	}
	return stat, nil
}

// pruneEmptyDirs 删除 root 下所有空目录（含嵌套空目录），root 自身不删。
// 只删"确实没有内容"的目录，有文件的目录一动不动。返回删除个数。
func pruneEmptyDirs(root string) int {
	if strings.TrimSpace(root) == "" {
		return 0
	}
	dirs := make([]string, 0, 256)
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() || p == root {
			return nil
		}
		dirs = append(dirs, p)
		return nil
	})
	// 先删深的，再删浅的：这样 a/b/c 删掉后 a/b 也会变空
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	removed := 0
	for _, d := range dirs {
		if err := os.Remove(d); err == nil { // 非空会失败，忽略即可
			removed++
		}
	}
	return removed
}

// pruneStale 清理本地「我们生成的」但不在本次树里的 strm（移入回收站）。
// 判定依据：内容以 <对外地址>/api/strm/ 开头（只有本程序会这么写），
// 因此绝不会误动用户自己放进去的文件。
func (a *App) pruneStale(cfg *Config, expected map[string]bool, trash string) []string {
	base := strings.TrimRight(cfg.Strm.PublicBase, "/")
	if base == "" || cfg.Strm.OutDir == "" {
		return nil
	}
	prefix := base + "/api/strm/"
	var removed []string
	_ = filepath.WalkDir(cfg.Strm.OutDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(strings.ToLower(p), ".strm") {
			return nil
		}
		if expected[p] {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil || !strings.HasPrefix(strings.TrimSpace(string(b)), prefix) {
			return nil
		}
		if a.trashFile(trash, cfg.Strm.OutDir, p) == nil {
			removed = append(removed, p)
		}
		return nil
	})
	return removed
}

// newTrashDir 每次生成建一个带时间戳的回收站目录
func (a *App) newTrashDir() string {
	if a.cfgPath == "" {
		return ""
	}
	dir := filepath.Join(filepath.Dir(a.cfgPath), "trash", time.Now().Format("20060102-150405"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ""
	}
	return dir
}

// trashFile 把要清理的 strm 移到回收站（保留相对目录结构）。
// /app 与 /strm 常是两个挂载点，os.Rename 会因跨设备失败，
// 所以失败时退化为「复制 + 删除」，保证一定能进回收站。
func (a *App) trashFile(trash, outDir, target string) error {
	if trash == "" {
		return os.Remove(target)
	}
	rel, err := filepath.Rel(outDir, target)
	if err != nil || strings.HasPrefix(rel, "..") {
		return os.Remove(target)
	}
	dst := filepath.Join(trash, rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return os.Remove(target)
	}
	if err := os.Rename(target, dst); err == nil {
		return nil
	}
	// 跨设备：复制内容过去再删原文件
	if err := copyFile(target, dst); err != nil {
		a.logf("[ERR] 回收站复制失败 %s｜%v", target, err)
		return os.Remove(target)
	}
	return os.Remove(target)
}

// copyFile 复制普通文件
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// keepRecentTrash 回收站只留最近 3 次，避免占盘
func (a *App) keepRecentTrash() {
	if a.cfgPath == "" {
		return
	}
	root := filepath.Join(filepath.Dir(a.cfgPath), "trash")
	ents, err := os.ReadDir(root)
	if err != nil {
		return
	}
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for len(names) > 3 {
		_ = os.RemoveAll(filepath.Join(root, names[0]))
		names = names[1:]
	}
}
