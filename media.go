package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// serveStrm302 如果这个条目是 strm，就直接 302 到 strm 里写的地址
func (a *App) serveStrm302(w http.ResponseWriter, r *http.Request, cfg *Config, srv EmbyServer, id string) bool {
	p := a.itemPath(srv, requestToken(r), id)
	if p == "" || !strings.HasSuffix(strings.ToLower(p), ".strm") {
		return false
	}
	local := a.strmLocalPath(cfg, srv, p)
	if local == "" {
		return false
	}
	b, err := os.ReadFile(local)
	if err != nil {
		a.logf("[ERR] 反代读不到 strm %s｜%v", local, err)
		return false
	}
	u := strings.TrimSpace(string(b))
	if !strings.HasPrefix(u, "http") {
		return false
	}
	if cfg.Log.Requests && a.shouldLogPlay("proxy", id, clientIP(r), 2*time.Minute) {
		a.logf("[DBG] 反代 302 %s｜%s", filepath.Base(local), clientDesc(r))
	}
	setRedirectHeaders(w)
	// 只有真正下发 302（播放器拿到直链）才记“开始播放”
	if a.markPlayStart(id, clientIP(r), 30*time.Second) {
		name := a.nameByItemID(srv, requestToken(r), id)
		if name == "" {
			name = id
		}
		desc := a.lookupDeviceBy(strings.TrimSpace(requestToken(r)), clientIP(r))
		if desc == "" {
			desc = clientDesc(r)
		} else {
			desc = desc + " · " + clientIP(r)
		}
		a.logf("[PLAY] 开始播放 %s｜%s｜302 直链", name, desc)
	}
	http.Redirect(w, r, u, http.StatusFound)
	return true
}

// handleMediaResolve 给注入脚本用：传 Emby item id，返回 strm 里的播放地址
func (a *App) handleMediaResolve(w http.ResponseWriter, r *http.Request, cfg *Config, srv EmbyServer) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeJSON(w, map[string]any{"ok": false, "error": "缺少 id"})
		return
	}
	// 开了播放 Token / 签名后，strm 里的地址本身就是凭证。
	// 调用方没带 Emby token 时不能再用服务端 APIKey 兜底，
	// 否则反代端口上谁都能用一个 item id 换到带全局令牌的播放地址。
	reqToken := strings.TrimSpace(r.URL.Query().Get("token"))
	if reqToken == "" && (strings.TrimSpace(cfg.Auth.Token) != "" || cfg.Auth.SignStrm) {
		writeJSON(w, map[string]any{"ok": false, "error": "缺少访问令牌，请在 Emby 客户端内使用"})
		return
	}
	p := a.itemPath(srv, reqToken, id)
	if p == "" {
		writeJSON(w, map[string]any{"ok": false, "error": "查不到这个片子的路径"})
		return
	}
	if !strings.HasSuffix(strings.ToLower(p), ".strm") {
		writeJSON(w, map[string]any{"ok": false, "error": "这不是 strm 条目，本地播放器只能打开网盘片源"})
		return
	}
	local := a.strmLocalPath(cfg, srv, p)
	if local == "" {
		writeJSON(w, map[string]any{"ok": false, "error": "strm 路径前缀对不上"})
		return
	}
	b, err := os.ReadFile(local)
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": "读不到对应的 strm 文件"})
		return
	}
	u := strings.TrimSpace(string(b))
	if !strings.HasPrefix(u, "http") {
		writeJSON(w, map[string]any{"ok": false, "error": "strm 内容不是有效的播放地址"})
		return
	}
	// 本地播放器一律走 302 直连，避免流量经过 NAS
	if strings.Contains(u, "/stream/") {
		u = strings.Replace(u, "/stream/", "/play/", 1)
	}
	a.logf("[DBG] 本地播放器请求 %s｜%s", filepath.Base(local), clientDesc(r))
	writeJSON(w, map[string]any{"ok": true, "url": u})
}

// playLimiter 播放侧限流：
//   - 全局每秒最多 qps 次「取直链」
//   - 同一个 pickcode 同时只允许 1 个在途，避免播放器探测连接风暴
type playLimiter struct {
	mu       sync.Mutex
	hits     []time.Time
	inflight map[string]int
}

func newPlayLimiter() *playLimiter {
	return &playLimiter{inflight: map[string]int{}}
}

// acquire 申请一次取直链许可；qps < 0 表示不限流
func (l *playLimiter) acquire(pc string, qps int, queue time.Duration) bool {
	if l == nil || qps < 0 {
		return true
	}
	if qps == 0 {
		qps = 3
	}
	deadline := time.Now().Add(queue)
	for {
		l.mu.Lock()
		now := time.Now()
		i := 0
		for i < len(l.hits) && now.Sub(l.hits[i]) > time.Second {
			i++
		}
		l.hits = l.hits[i:]
		ok := len(l.hits) < qps && l.inflight[pc] == 0
		if ok {
			l.hits = append(l.hits, now)
			l.inflight[pc]++
		}
		l.mu.Unlock()
		if ok {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (l *playLimiter) release(pc string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	if l.inflight[pc] > 0 {
		l.inflight[pc]--
	}
	l.mu.Unlock()
}

// acquirePlay 是 handler 侧的封装：成功则调用方必须 defer releasePlay
func (a *App) acquirePlay(cfg *Config, pc string, r *http.Request) bool {
	if a.limiter == nil {
		return true
	}
	q := time.Duration(cfg.Play.QueueMS) * time.Millisecond
	if q <= 0 {
		q = 3 * time.Second
	}
	if a.limiter.acquire(pc, cfg.Play.MaxQPS, q) {
		return true
	}
	a.logf("[ERR] 播放限流 %s 排队超时｜%s", pc, clientDesc(r))
	return false
}

func (a *App) releasePlay(pc string) { a.limiter.release(pc) }

// ---------------- 直链缓存（F7） ----------------

type cachedLink struct {
	url    string
	expire time.Time
}

func linkCacheKey(pc, ua string) string { return pc + "|" + ua }

func (a *App) cacheGet(pc, ua string) (string, bool) {
	a.linkMu.Lock()
	defer a.linkMu.Unlock()
	if a.linkCache == nil {
		return "", false
	}
	e, ok := a.linkCache[linkCacheKey(pc, ua)]
	if !ok || time.Now().After(e.expire) {
		if ok {
			delete(a.linkCache, linkCacheKey(pc, ua))
		}
		return "", false
	}
	return e.url, true
}

func (a *App) cachePut(pc, ua, u string, ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	a.linkMu.Lock()
	defer a.linkMu.Unlock()
	if a.linkCache == nil {
		a.linkCache = map[string]cachedLink{}
	}
	if len(a.linkCache) > 2000 { // 简单上限，防长期运行涨内存
		a.linkCache = map[string]cachedLink{}
	}
	a.linkCache[linkCacheKey(pc, ua)] = cachedLink{url: u, expire: time.Now().Add(ttl)}
}

// resolveLink 取直链：先查缓存，未命中才走限流 + 115 接口
func (a *App) resolveLink(cfg *Config, cli *C115, pc string, r *http.Request) (string, bool, error) {
	ua := cli.userAgent()
	ttl := time.Duration(cfg.Play.CacheSec) * time.Second
	if ttl > 0 {
		if u, ok := a.cacheGet(pc, ua); ok {
			return u, true, nil
		}
	}
	if !a.acquirePlay(cfg, pc, r) {
		return "", false, errBusy
	}
	defer a.releasePlay(pc)
	u, err := cli.downloadURL(pc)
	if err != nil {
		return "", false, err
	}
	if ttl > 0 {
		a.cachePut(pc, ua, u, ttl)
	}
	return u, false, nil
}

var errBusy = fmt.Errorf("服务器繁忙，请稍后重试")

// prefetchNeighbors 播放成功后，后台预取同目录最多 5 个其它视频的直链，
// 让连续追剧的下一集起播更快。并发严格串行，且不占用播放的排队名额。
func (a *App) prefetchNeighbors(cfg *Config, cli *C115, pc string) {
	if cfg.Play.CacheSec <= 0 || cfg.Play.NoPrefetch {
		return
	}
	dir := ""
	a.dirMu.RLock()
	for d, pcs := range a.dirIdx {
		for _, p := range pcs {
			if p == pc {
				dir = d
				break
			}
		}
		if dir != "" {
			break
		}
	}
	a.dirMu.RUnlock()
	// 根目录下往往是几十上百个不相关的片子，预取它们既没意义又会打爆接口
	if dir == "" || dir == "/" || dir == "." {
		return
	}
	// 同目录正在预取就别再来一遍（连续点播会重复触发）
	if !a.prefetchBusy(dir) {
		return
	}
	defer a.prefetchDone(dir)
	a.dirMu.RLock()
	cands := append([]string(nil), a.dirIdx[dir]...)
	a.dirMu.RUnlock()

	ua := cli.userAgent()
	ttl := time.Duration(cfg.Play.CacheSec) * time.Second
	n := 0
	for _, p := range cands {
		if p == pc {
			continue
		}
		if n >= 5 {
			break
		}
		if _, ok := a.cacheGet(p, ua); ok {
			continue
		}
		if !a.limiter.acquire(p, cfg.Play.MaxQPS, 200*time.Millisecond) {
			continue
		}
		u, err := cli.downloadURL(p)
		a.limiter.release(p)
		if err != nil {
			continue
		}
		a.cachePut(p, ua, u, ttl)
		n++
		time.Sleep(300 * time.Millisecond)
	}
	if n > 0 && a.shouldLogPlay("prefetch", dir, "", 10*time.Minute) {
		a.logf("[CACHE] 预取 %d 个直链｜%s", n, dir)
	}
}

// trimExt 去掉 strm 地址里为兼容播放器而追加的扩展名
func trimExt(pc string) string {
	e := filepath.Ext(pc)
	if e == "" {
		return pc
	}
	return strings.TrimSuffix(pc, e)
}

func (a *App) handlePlay(w http.ResponseWriter, r *http.Request) {
	cfg := a.snapshot()
	if !a.checkToken(cfg, r) {
		http.Error(w, "bad token", http.StatusForbidden)
		return
	}
	if err := checkSign(cfg, r); err != nil {
		a.logf("[ERR] 播放被拒绝 %s｜%v", r.URL.Path, err)
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	pc := strings.TrimPrefix(r.URL.Path, "/play/")
	if pc == "" || strings.Contains(pc, "/") {
		http.Error(w, "no pickcode", http.StatusBadRequest)
		return
	}
	pc = trimExt(pc)
	a.servePlay(w, r, pc)
}

// servePlay 拿到 pickcode 之后的公共播放逻辑：
// 换直链 → 预取 → 302。ID 型（/play）和路径型（/p）共用这一段。
func (a *App) servePlay(w http.ResponseWriter, r *http.Request, pc string) {
	cfg := a.snapshot()
	cli := playbackClient(cfg)
	if !cfg.HasOpenToken() {
		a.logf("[ERR] 播放被拒绝 未配置开放平台凭据｜%s", pc)
		http.Error(w, noOpenMsg+"\n"+noOpenHint, http.StatusServiceUnavailable)
		return
	}
	cli.Token = a.ensureOpenToken("")
	if cli.Token == "" {
		if cfg.Open.Invalid {
			http.Error(w, invalidTokenMsg, http.StatusServiceUnavailable)
			return
		}
		http.Error(w, noOpenMsg+"\n"+noOpenHint, http.StatusServiceUnavailable)
		return
	}
	// 115 的直链与请求时的 UA 绑定：这里用播放器自己的 UA 去取，
	// 客户端随后用同一个 UA 请求 CDN 才能通过签名校验。
	if ua := strings.TrimSpace(r.UserAgent()); ua != "" {
		cli.UA = ua
	}
	u, hit, err := a.resolveLink(cfg, cli, pc, r)
	if err != nil && isOpenAuthErr(err) {
		// 缓存里的 access_token 可能已被 115 提前吊销：强刷一次再试
		if nt := a.forceRefreshOpenToken(""); nt != "" {
			cli.Token = nt
			u, hit, err = a.resolveLink(cfg, cli, pc, r)
		}
	}
	if err != nil {
		if err == errBusy {
			http.Error(w, errBusy.Error(), http.StatusServiceUnavailable)
			return
		}
		a.logf("[ERR] 取直链失败 %s｜%v", pc, err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if !isProbeRequest(r) {
		go a.prefetchNeighbors(cfg, cli, pc)
	}
	setRedirectHeaders(w)
	// 只在「首次取流」时记一条；缓存命中和重复请求都不再单独记。
	// Emby 自己（ffprobe / 容器内探测）来的请求不算播放，直接跳过。
	if cfg.Log.Probe && isProbeRequest(r) && a.shouldLogPlay("probe", pc, clientIP(r), time.Minute) {
		a.logf("[DBG] 探测 %s｜%s", a.fileName(pc), r.UserAgent())
	}
	if cfg.Log.Requests && !isProbeRequest(r) {
		// 排障模式：不去重，把 UA / Range / 目标 CDN 都记下来
		host := ""
		if uu, e := url.Parse(u); e == nil {
			host = uu.Host
		}
		hitTag := "新签发"
		if hit {
			hitTag = "缓存命中"
		}
		rng := r.Header.Get("Range")
		if len(rng) > 40 {
			rng = truncateUTF8(rng, 40) + "…"
		}
		a.logf("[DBG] 取流 %s｜%s｜%s｜%s｜range=%s", a.fileName(pc), hitTag, host, clientDesc(r), rng)
	}
	// 正常 302 也留一行（同一 pickcode 每分钟最多一条），排障时能看到"到底跳没跳"
	if a.shouldLogPlay("302", pc, clientIP(r), time.Minute) {
		host := ""
		if uu, e := url.Parse(u); e == nil {
			host = uu.Host
		}
		p := r.URL.Path
		if len(p) > 90 {
			p = truncateUTF8(p, 90) + "…"
		}
		a.logf("[PLAY] 302｜%s｜%s｜%s", p, host, clientDesc(r))
	}
	http.Redirect(w, r, u, http.StatusFound)
}

func isProbeRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	ua := strings.ToLower(r.UserAgent())
	for _, k := range []string{"lavf", "go-http-client", "ffprobe", "ffmpeg", "python-requests", "okhttp/"} {
		if strings.Contains(ua, k) {
			return true
		}
	}
	// Docker 内网地址一定是容器之间的探测
	if ip := clientIP(r); strings.HasPrefix(ip, "172.") || strings.HasPrefix(ip, "127.") {
		return true
	}
	return false
}

// prefetchBusy 标记某个目录开始预取；已在预取则返回 false
func (a *App) prefetchBusy(dir string) bool {
	a.prefetchMu.Lock()
	defer a.prefetchMu.Unlock()
	if a.prefetching == nil {
		a.prefetching = map[string]bool{}
	}
	if a.prefetching[dir] {
		return false
	}
	a.prefetching[dir] = true
	return true
}

func (a *App) prefetchDone(dir string) {
	a.prefetchMu.Lock()
	delete(a.prefetching, dir)
	a.prefetchMu.Unlock()
}

// ---------------------------------------------------------------- 播放地址签名
//
// 只对「路径」签名（不含域名），换 IP/域名不用重新生成 strm。
// URL 形如：/play/<pickcode>.mkv?e=<过期时间戳>&s=<HMAC>

const signTTL = 30 * 24 * time.Hour

func signToken(cfg *Config, path string, exp int64) string {
	mac := hmac.New(sha256.New, []byte(cfg.Auth.SignKey))
	mac.Write([]byte(path))
	mac.Write([]byte("|"))
	mac.Write([]byte(strconv.FormatInt(exp, 10)))
	return hex.EncodeToString(mac.Sum(nil))[:32]
}

// signPlayURL 给生成的 strm 内容追加签名参数
func signPlayURL(cfg *Config, content, path string) string {
	if !cfg.Auth.SignStrm || cfg.Auth.SignKey == "" {
		return content
	}
	exp := time.Now().Add(signTTL).Unix()
	sep := "?"
	if strings.Contains(content, "?") {
		sep = "&"
	}
	return content + sep + "e=" + strconv.FormatInt(exp, 10) + "&s=" + signToken(cfg, path, exp)
}

// checkSign 校验签名；未开启时直接放行
func checkSign(cfg *Config, r *http.Request) error {
	if !cfg.Auth.SignStrm {
		return nil
	}
	q := r.URL.Query()
	e, sig := q.Get("e"), q.Get("s")
	if e == "" || sig == "" {
		return fmt.Errorf("播放地址缺少签名，请重新生成 strm")
	}
	exp, err := strconv.ParseInt(e, 10, 64)
	if err != nil {
		return fmt.Errorf("签名时间格式错误")
	}
	if time.Now().Unix() > exp {
		return fmt.Errorf("播放地址已过期，请重新生成 strm")
	}
	if !hmac.Equal([]byte(signToken(cfg, r.URL.Path, exp)), []byte(sig)) {
		return fmt.Errorf("播放地址签名无效")
	}
	return nil
}
