package main

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ---------------------------------------------------------------- 路径型播放
//
// 传统模式：strm 里写 /play/<pickcode>，生成时必须先知道文件 ID。
// 路径模式：strm 里写 /p/<hash>，hash 由网盘路径算出；
// 播放时才把 hash 还原成路径，再解析出 pickcode 去换直链。
//
// 好处：靠一份目录树就能生成全部 strm（不需要逐个目录列 API），
// 播放时按需解析、结果缓存，命中缓存后零 API。

var errPathNotResolved = errors.New("这个路径在网盘里找不到（可能已改名/移动），请重新生成目录树和 strm")

// pathRef 一条路径记录：网盘路径 + 已知的 pickcode（可能为空，播放时再解析）
type pathRef struct {
	Path string `json:"path"`
	PC   string `json:"pc,omitempty"`
	Cred string `json:"cred,omitempty"` // 写入该条索引时使用的凭据标识（账号稳定标识或凭据名）
}

// activeCredName 当前生成任务使用的凭据名（写进 strm 的 URL 里）。
// 只能用网页 cookie：开放平台 token 没有目录能力，一旦它被设成「生成时使用」，
// 导出接口就会拿 Bearer token 去请求网页接口，115 直接回「登录超时」(990001)。
func activeCredName(cfg *Config) string {
	if cfg == nil {
		return ""
	}
	if e := cfg.cookieByName(cfg.ActiveCookie); e != nil && e.Type != "115open" && strings.TrimSpace(e.Value) != "" {
		return e.Name
	}
	if n := cfg.genCookieName(); n != "" {
		return n
	}
	if cfg.ActiveCookie != "" {
		return cfg.ActiveCookie
	}
	if len(cfg.Cookies) > 0 {
		return cfg.Cookies[0].Name
	}
	return ""
}

// cookieUID 从 115 cookie 里取账号 UID。
// web 模式的 UID 形如 80001607_A1_1797174916，去掉 _ 后面的设备/时间后缀，
// 这样同一账号不同客户端、不同时间登录得到的都是同一个值。
func cookieUID(v string) string {
	for _, part := range strings.Split(v, ";") {
		k, val, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "UID") {
			continue
		}
		val = strings.TrimSpace(val)
		if i := strings.IndexByte(val, '_'); i > 0 {
			val = val[:i]
		}
		if val != "" {
			return val
		}
	}
	return ""
}

// uidIdent 账号 UID → 写进 strm URL 的稳定标识。
// 带 u 前缀，和凭据名区分开；只放哈希，不暴露真实 UID。
func uidIdent(uid string) string {
	if uid == "" {
		return ""
	}
	return "u" + hashOfPath("115uid|"+uid)
}

// credStableKey 凭据名 → 稳定标识。
// 同一 115 账号无论凭据叫什么、重新扫码多少次，这个值都不变，
// 所以 strm 里的 URL 和路径索引键都不需要重写。
// 取不到 UID（开放平台 token、空值、格式异常）时返回空，调用方退回凭据名。
func credStableKey(cfg *Config, name string) string {
	if cfg == nil {
		return ""
	}
	e := cfg.cookieByName(name)
	if e == nil || e.Type == "115open" {
		return ""
	}
	return uidIdent(cookieUID(e.Value))
}

// credIdent 生成与播放共用的凭据标识：能拿到 UID 就用稳定标识，否则退回凭据名。
func credIdent(cfg *Config, name string) string {
	if k := credStableKey(cfg, name); k != "" {
		return k
	}
	return name
}

// credNameByStableKey 按稳定标识找回当前配置里的凭据名；
// 同一账号有多条凭据时优先「生成时使用」的那条。
func credNameByStableKey(cfg *Config, ident string) string {
	if cfg == nil || ident == "" {
		return ""
	}
	if n := activeCredName(cfg); n != "" && credStableKey(cfg, n) == ident {
		return n
	}
	for _, e := range cfg.Cookies {
		if credStableKey(cfg, e.Name) == ident {
			return e.Name
		}
	}
	return ""
}

// escapePathSegments 按用户要求：路径原样保留，不做任何百分号编码。
// 空格、括号、中文都原样写进 strm（与 emby-nginx 一致），
// 由播放器自己在发起请求时编码。
func escapePathSegments(p string) string {
	return strings.TrimPrefix(p, "/")
}

// escapeSegment 单个路径段的 URL 编码（用于凭据名）
func escapeSegment(s string) string { return url.PathEscape(s) }

// hashOfPath 路径 → 固定短 hash：同一路径永远得到同一个值
func hashOfPath(p string) string {
	sum := sha1.Sum([]byte(strings.TrimSpace(p)))
	return hex.EncodeToString(sum[:])[:12]
}

func (a *App) pathIndexPath() string {
	return filepath.Join(filepath.Dir(a.cfgPath), "path-index.json")
}

func (a *App) loadPathIndex() {
	b, err := os.ReadFile(a.pathIndexPath())
	if err != nil {
		return
	}
	var m map[string]pathRef
	if json.Unmarshal(b, &m) != nil || m == nil {
		return
	}
	a.phMu.Lock()
	a.phIndex = m
	a.phMu.Unlock()
}

func (a *App) savePathIndex() {
	a.phMu.RLock()
	m := make(map[string]pathRef, len(a.phIndex))
	for k, v := range a.phIndex {
		m[k] = v
	}
	a.phMu.RUnlock()
	b, err := json.Marshal(m)
	if err != nil {
		return
	}
	tmp := a.pathIndexPath() + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		_ = os.Rename(tmp, a.pathIndexPath())
	}
}

// pathRefKey 路径索引的键：凭据 + 带前导 / 的规范路径。
// 生成端写的是 "/剧/X.mkv"，播放端从 URL 里取到 "剧/X.mkv"，
// 不统一就永远命中不了，每次播放都要白跑几次列目录。
func pathRefKey(cred, p string) string {
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return hashOfPath(cred + "|" + p)
}

// resetPathRefPC 丢掉某条路径已缓存的 pickcode（strm 内容变化后调用）
func (a *App) resetPathRefPC(hash string) {
	a.phMu.Lock()
	defer a.phMu.Unlock()
	ref, ok := a.phIndex[hash]
	if !ok || ref.PC == "" {
		return
	}
	ref.PC = ""
	a.phIndex[hash] = ref
}

// putPathRef 记录 hash → 路径（pc 为空表示还没解析）
func (a *App) putPathRefFull(hash, path, pc, cred string) bool {
	a.phMu.Lock()
	defer a.phMu.Unlock()
	if a.phIndex == nil {
		a.phIndex = map[string]pathRef{}
	}
	old, ok := a.phIndex[hash]
	if ok && old.Path == path && (pc == "" || old.PC == pc) && (cred == "" || old.Cred == cred) {
		return false
	}
	ref := pathRef{Path: path, PC: pc, Cred: cred}
	// 新值没带 pc 时，保留旧的（别把已解析的结果清掉）
	if ok && pc == "" {
		ref.PC = old.PC
	}
	if ok && cred == "" {
		ref.Cred = old.Cred
	}
	a.phIndex[hash] = ref
	return true
}

func (a *App) putPathRef(hash, path, pc string) bool {
	return a.putPathRefFull(hash, path, pc, "")
}

func (a *App) getPathRef(hash string) (pathRef, bool) {
	a.phMu.RLock()
	defer a.phMu.RUnlock()
	ref, ok := a.phIndex[hash]
	return ref, ok
}

// lookupPCByPath 已解析过的路径直接复用（生成时写入的 pc 也走这里）
func (a *App) lookupPCByPath(path string) string {
	h := hashOfPath(path)
	if ref, ok := a.getPathRef(h); ok && ref.PC != "" {
		return ref.PC
	}
	return ""
}

// resolvePathPC 把网盘绝对路径解析成 pickcode。
// 优先用目录 cid 缓存跳过已知层级；缓存失效时清掉这条路径的目录缓存重试一次。
func (a *App) resolvePathPC(cfg *Config, cli *C115, p string) (string, error) {
	pc, err := a.resolvePathPCOnce(cfg, cli, p, true)
	if err == nil {
		return pc, nil
	}
	if !errors.Is(err, errPathNotResolved) {
		return "", err
	}
	if a.dropDirPrefixes(p) {
		a.logf("[DBG] 目录缓存可能过期，已清除并重试：%s", humanPath(p))
		return a.resolvePathPCOnce(cfg, cli, p, false)
	}
	return "", err
}

// resolvePathPCOnce useCache=true 时允许跳过已缓存层级的列目录调用
func (a *App) resolvePathPCOnce(cfg *Config, cli *C115, p string, useCache bool) (string, error) {
	segs := splitRemotePath(p)
	if len(segs) == 0 {
		return "", errPathNotResolved
	}
	cred := activeCredName(cfg)
	// 同目录预热写入的索引键必须和 strm URL 里的凭据标识一致：
	// 用这次解析实际使用的 cookie 的账号标识，而不是固定用活动凭据名。
	ident := credIdent(cfg, cred)
	if uid := cookieUID(cli.Cookie); uid != "" {
		ident = uidIdent(uid)
	}
	// 播放是交互操作，不用扫描那种 300ms 节流；100ms 足够避免突发
	const pace = 100 * time.Millisecond
	cid := cfg.Strm.RootCID
	if cid == "" {
		cid = "0"
	}
	cur := "" // 当前所在目录的路径（空 = 配置根）
	dirty := false
	for i, seg := range segs {
		childPath := cur + "/" + seg
		// 目录层级命中缓存 → 直接跳过去，省一次列目录
		if useCache && i < len(segs)-1 {
			if c, ok := a.getDirRef(childPath); ok {
				cid = c
				cur = childPath
				continue
			}
		}
		list, err := cli.listDir(cid)
		if err != nil {
			if dirty {
				a.saveDirIndex()
			}
			return "", err
		}
		time.Sleep(pace)
		want := unescName(seg)
		exact, alt, altCount := -1, -1, 0
		for j := range list {
			n := list[j].Name()
			if n == want {
				exact = j
				break
			}
			if namesEquivalent(n, want) {
				altCount++
				alt = j
			}
		}
		chosen := exact
		if chosen < 0 && altCount == 1 {
			// 找不到完全相等、但只有一个"规范化后等价"的候选时才采用
			chosen = alt
			a.logf("[DBG] 名称按 Unicode 规范化匹配：%q → %q", want, list[alt].Name())
		}
		if chosen < 0 {
			if altCount > 1 {
				a.logf("[WARN] 名称有 %d 个规范化等价候选，无法确定：%q", altCount, want)
			}
			if dirty {
				a.saveDirIndex()
			}
			return "", errPathNotResolved
		}
		it := list[chosen]
		if i == len(segs)-1 {
			if it.Pc == "" {
				return "", errPathNotResolved
			}
			// 顺便把这个目录里其它视频的 pickcode 一起缓存：
			// 播一集就等于预热整季，后续同目录文件秒开。
			warmed := 0
			for j := range list {
				it2 := list[j]
				if it2.Pc == "" || !videoExt[strings.ToLower(pathExt(it2.Name()))] {
					continue
				}
				p2 := cur + "/" + escName(it2.Name())
				if a.putPathRefFull(pathRefKey(ident, p2), p2, it2.Pc, cred) {
					warmed++
				}
			}
			if warmed > 0 {
				a.savePathIndex()
				a.logf("[PLAY] 已预热同目录 %d 个文件的 pickcode", warmed)
			}
			if dirty {
				a.saveDirIndex()
			}
			return it.Pc, nil
		}
		if it.Cid == "" {
			if dirty {
				a.saveDirIndex()
			}
			return "", errPathNotResolved
		}
		if a.putDirRef(childPath, it.Cid) {
			dirty = true
		}
		cid = it.Cid
		cur = childPath
	}
	if dirty {
		a.saveDirIndex()
	}
	return "", errPathNotResolved
}

// decodeExtraEncoded 处理被"编码了两次"的路径。
// 有些播放器/Emby 会把 strm 里的 URL 再编码一次，
// 进到 r.URL.Path 时 Go 已经解了一层，但里面还是 %E7… 这种串，需要再解一次。
func decodeExtraEncoded(p string) (string, bool) {
	if !strings.Contains(p, "%") {
		return "", false
	}
	// 必须存在至少一个合法的 %XX 转义才尝试
	ok := false
	for i := 0; i+2 < len(p); i++ {
		if p[i] == '%' && isHex(p[i+1]) && isHex(p[i+2]) {
			ok = true
			break
		}
	}
	if !ok {
		return "", false
	}
	dec, err := url.PathUnescape(p)
	if err != nil || dec == p {
		return "", false
	}
	return dec, true
}

func isHex(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

// humanPath 日志里显示可读路径（能解就解，解不了原样返回）
func humanPath(p string) string {
	if dec, err := url.PathUnescape(p); err == nil && dec != p {
		return dec
	}
	return p
}
func splitRemotePath(p string) []string {
	out := make([]string, 0, 8)
	for _, s := range strings.Split(strings.TrimSpace(p), "/") {
		s = strings.TrimSpace(s)
		if s == "" || s == "根目录" {
			continue
		}
		out = append(out, s)
	}
	return out
}

// handleStrmPath emby-nginx 形态的路径播放：/api/strm/<凭据名>/<完整路径>
// 路径里带文件名，播放时按路径解析 pickcode；解析结果按「凭据+路径」缓存。
func (a *App) handleStrmPath(w http.ResponseWriter, r *http.Request) {
	cfg := a.snapshot()
	if !a.checkToken(cfg, r) {
		http.Error(w, "bad token", http.StatusForbidden)
		return
	}
	if err := checkSign(cfg, r); err != nil {
		a.logf("[ERR] 路径播放被拒绝 %s｜%v", r.URL.Path, err)
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/strm/")
	cred, p, ok := strings.Cut(rest, "/")
	if !ok || strings.TrimSpace(cred) == "" || strings.TrimSpace(p) == "" {
		http.Error(w, "bad strm path", http.StatusBadRequest)
		return
	}
	key := pathRefKey(cred, p)
	if ref, hit := a.getPathRef(key); hit && ref.PC != "" {
		a.servePlay(w, r, ref.PC)
		return
	}

	cli := newC115ByName(cfg, cred)
	if cli.Cookie == "" && cli.Token == "" {
		// URL 里可能是凭据名（老 strm）或账号稳定标识（新 strm）：
		// 先按稳定标识找当前配置里的凭据，再退回活动凭据。
		if name := credNameByStableKey(cfg, cred); name != "" {
			cli = newC115ByName(cfg, name)
		} else {
			cli = a.activeClient(cfg)
		}
	}
	t0 := time.Now()
	pc, err := a.resolvePathPC(cfg, cli, p)
	if err != nil {
		// 播放器/Emby 可能把 URL 又编码了一次，补一次解码重试
		if dec, ok := decodeExtraEncoded(p); ok {
			if pc2, err2 := a.resolvePathPC(cfg, cli, dec); err2 == nil {
				pc, err = pc2, nil
				p = dec
			}
		}
	}
	if err != nil {
		a.logf("[ERR] 路径解析失败 %s｜耗时 %dms｜%v", humanPath(p), time.Since(t0).Milliseconds(), err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if a.putPathRefFull(key, p, pc, cred) {
		a.savePathIndex()
	}
	a.logf("[PLAY] 路径解析成功 %s｜耗时 %dms", humanPath(p), time.Since(t0).Milliseconds())
	a.servePlay(w, r, pc)
}

// handlePathPlay 路径型播放入口：/p/<hash>[.ext]（老格式，继续兼容）
func (a *App) handlePathPlay(w http.ResponseWriter, r *http.Request) {
	cfg := a.snapshot()
	if !a.checkToken(cfg, r) {
		http.Error(w, "bad token", http.StatusForbidden)
		return
	}
	if err := checkSign(cfg, r); err != nil {
		a.logf("[ERR] 路径播放被拒绝 %s｜%v", r.URL.Path, err)
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	raw := strings.TrimPrefix(r.URL.Path, "/p/")
	if raw == "" || strings.Contains(raw, "/") {
		http.Error(w, "bad path url", http.StatusBadRequest)
		return
	}
	hash := trimExt(raw)
	ref, ok := a.getPathRef(hash)
	if !ok {
		// 这是正常的 404（旧地址/已被清理），不是故障，用 WARN 即可
		a.logf("[WARN] 播放地址不存在｜%s｜可能已重新生成过 strm", hash)
		http.Error(w, "未知的播放地址（索引里没有这个路径），请重新生成 strm", http.StatusNotFound)
		return
	}
	pc := ref.PC
	if pc == "" {
		cli := a.activeClient(cfg)
		got, err := a.resolvePathPC(cfg, cli, ref.Path)
		if err != nil {
			a.logf("[ERR] 路径解析失败 %s｜%v", ref.Path, err)
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		pc = got
		a.putPathRef(hash, ref.Path, pc)
		a.savePathIndex()
		a.logf("[PLAY] 路径解析成功 %s", ref.Path)
	}
	a.servePlay(w, r, pc)
}
