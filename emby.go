package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------- Emby 播放反代
//
// 每台服务器可以在卡片上单独配一个反代端口。反代做两件事：
//   1. 播放类请求（/Videos/{id}/stream 等）→ 查条目是不是 strm，是就 302
//   2. 其余请求 → 原样转发给 Emby
// 同时往 Emby 的网页里注入 localplayer.js，给详情页加「本地播放器」按钮。

// embyItemID 从 Emby 的播放路径里取出 item id
func embyItemID(p string) string {
	p = strings.ToLower(strings.TrimPrefix(p, "/emby"))
	seg := make([]string, 0, 6)
	for _, s := range strings.Split(p, "/") {
		if s != "" {
			seg = append(seg, s)
		}
	}
	if len(seg) < 3 {
		return ""
	}
	switch seg[0] {
	case "videos", "audio":
		if seg[2] == "stream" || strings.HasPrefix(seg[2], "stream.") || seg[2] == "original" {
			return seg[1]
		}
	case "items":
		if seg[2] == "download" || seg[2] == "file" {
			return seg[1]
		}
	}
	return ""
}

// requestToken 从客户端请求里取出 Emby 令牌
func requestToken(r *http.Request) string {
	if v := r.URL.Query().Get("api_key"); v != "" {
		return v
	}
	if v := r.Header.Get("X-Emby-Token"); v != "" {
		return v
	}
	return r.Header.Get("X-MediaBrowser-Token")
}

// embyUpstreamBase 选择网关访问 Emby 的上游地址。
// 同机部署时优先使用 127.0.0.1，避开公网 IP 回环；探测失败则继续使用配置地址。
var embyUpstreamCache sync.Map

type embyUpstreamChoice struct {
	base  string
	local bool
	until time.Time
}

func embyLocalBase(srv EmbyServer) (string, bool) {
	raw := strings.TrimRight(strings.TrimSpace(srv.URL), "/")
	if raw == "" {
		return raw, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return raw, false
	}
	host := strings.ToLower(u.Hostname())
	if host == "127.0.0.1" || host == "localhost" || host == "::1" {
		return raw, true
	}
	if u.Scheme != "http" {
		return raw, false
	}
	port := u.Port()
	if port == "" {
		port = "80"
	}
	key := srv.Name + "|" + raw
	now := time.Now()
	if v, ok := embyUpstreamCache.Load(key); ok {
		if c, ok := v.(embyUpstreamChoice); ok && now.Before(c.until) {
			if c.local {
				return c.base, true
			}
			return raw, false
		}
	}
	cand := *u
	cand.Scheme = "http"
	cand.Host = net.JoinHostPort("127.0.0.1", port)
	base := strings.TrimRight(cand.String(), "/")
	conn, derr := net.DialTimeout("tcp", cand.Host, 250*time.Millisecond)
	if derr == nil {
		_ = conn.Close()
		embyUpstreamCache.Store(key, embyUpstreamChoice{base: base, local: true, until: now.Add(10 * time.Minute)})
		return base, true
	}
	embyUpstreamCache.Store(key, embyUpstreamChoice{base: raw, local: false, until: now.Add(2 * time.Minute)})
	return raw, false
}

// embyUpstreamBase 用于内部 API 请求：同机时走回环，否则保留配置地址。
// 注意：播放反代只支持同机 Emby，跨服务器不会启动反代端口。
func embyUpstreamBase(srv EmbyServer) string {
	base, _ := embyLocalBase(srv)
	return base
}

// itemPath 查某个媒体条目在 Emby 里的文件路径（带 5 分钟缓存）
func (a *App) itemPath(srv EmbyServer, token, id string) string {
	cacheKey := srv.URL + "|" + id
	a.proxyMu.Lock()
	if it, ok := a.proxyCache[cacheKey]; ok && time.Now().Before(it.until) {
		a.proxyMu.Unlock()
		return it.path
	}
	a.proxyMu.Unlock()

	if token == "" {
		token = srv.APIKey
	}
	if token == "" {
		return ""
	}

	base := embyUpstreamBase(srv)
	// Emby 4.x 没有 /Items/{id} 这个路由（那是 Jellyfin 的），要用 Ids 查询
	u := fmt.Sprintf("%s/Items?Ids=%s&Fields=Path&api_key=%s",
		base, url.QueryEscape(id), url.QueryEscape(token))
	req, _ := http.NewRequest("GET", u, nil)
	hc := &http.Client{Timeout: 8 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var out struct {
		Items []struct {
			Path string `json:"Path"`
		} `json:"Items"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out) != nil ||
		len(out.Items) == 0 || out.Items[0].Path == "" {
		return ""
	}
	found := out.Items[0].Path
	a.proxyMu.Lock()
	if a.proxyCache == nil {
		a.proxyCache = map[string]proxyItem{}
	}
	a.proxyCache[cacheKey] = proxyItem{path: found, until: time.Now().Add(5 * time.Minute)}
	a.proxyMu.Unlock()
	return found
}

// strmLocalPath 把 Emby 里的 strm 路径换算成容器内可读的本地路径。
// 服务器配置了 strm 前缀就先用它；对不上时按路径层级自动探测（兼容 Emby 挂载点变化）。
func (a *App) strmLocalPath(cfg *Config, srv EmbyServer, p string) string {
	p = filepath.ToSlash(strings.TrimSpace(p))
	tryPrefix := func(prefix string) string {
		prefix = strings.TrimSuffix(strings.TrimSpace(prefix), "/")
		if prefix == "" {
			return ""
		}
		if p != prefix && !strings.HasPrefix(p, prefix+"/") {
			return ""
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(p, prefix), "/")
		if rel == "" {
			return ""
		}
		q := filepath.Join(cfg.Strm.OutDir, filepath.FromSlash(rel))
		if st, err := os.Stat(q); err == nil && !st.IsDir() {
			return q
		}
		return ""
	}

	if srv.StrmPrefix != "" {
		if q := tryPrefix(srv.StrmPrefix); q != "" {
			return q
		}
	}
	// 自动探测：从根到各层目录依次当前缀试，命中真实存在的文件即采用
	for i := 1; i < len(p); i++ {
		if p[i] != '/' {
			continue
		}
		if q := tryPrefix(p[:i]); q != "" {
			return q
		}
	}
	// 兜底：按配置前缀拼接（即使文件暂时不存在也返回，便于日志排查）
	prefix := strings.TrimSuffix(strings.TrimSpace(srv.StrmPrefix), "/")
	rel := strings.TrimPrefix(strings.TrimPrefix(p, prefix), "/")
	if rel == "" {
		return ""
	}
	return filepath.Join(cfg.Strm.OutDir, filepath.FromSlash(rel))
}

// proxyHandler 反代入口：播放请求尝试 302，其余原样转发给 Emby
func (a *App) proxyHandler(cfg *Config, srv EmbyServer) http.Handler {
	target, err := url.Parse(embyUpstreamBase(srv))
	if err != nil || target.Host == "" {
		target, _ = url.Parse("http://127.0.0.1:8096")
	}
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.FlushInterval = -1
	orig := rp.Director
	rp.Director = func(r *http.Request) {
		orig(r)
		r.Host = target.Host
		r.Header.Set("Accept-Encoding", "identity") // 不压缩，才能注入脚本
	}
	// 往 Emby 的网页里注入本地播放器脚本
	rp.ModifyResponse = func(resp *http.Response) error {
		// 上游 4xx/5xx 也记一笔，否则只能看到客户端报错、不知道是 Emby 返回的。
		// 封面/背景图（/Images/）在库刷新时会成批 500，逐条记太吵 → 按分钟汇总。
		if resp.StatusCode >= 400 {
			p := resp.Request.URL.Path
			if strings.Contains(p, "/Images/") {
				a.noteImageUpstreamErr(resp.StatusCode)
			} else if strings.Contains(strings.ToLower(p), "/api/danmu/") {
				// 客户端带弹幕请求，但 Emby 未装弹幕插件时固定 404，属预期，不记错误
			} else if a.shouldLogPlay("upstream", p, "", 30*time.Second) {
				a.logf("[ERR] 反代上游 %d｜%s %s", resp.StatusCode, resp.Request.Method, p)
			}
		}
		if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
			return nil
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		if err != nil {
			return nil
		}
		resp.Body.Close()
		s := string(body)
		const tag = `<script src="/localplayer.js" defer></script>`
		if !strings.Contains(s, "/localplayer.js") {
			if i := strings.LastIndex(strings.ToLower(s), "</body>"); i >= 0 {
				s = s[:i] + tag + s[i:]
			} else {
				s += tag
			}
		}
		resp.Body = io.NopCloser(strings.NewReader(s))
		resp.ContentLength = int64(len(s))
		resp.Header.Set("Content-Length", strconv.Itoa(len(s)))
		resp.Header.Del("Content-Encoding")
		return nil
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/localplayer.js":
			b, _ := webFS.ReadFile("web/localplayer.js")
			w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			w.Write(b)
			return
		case "/media/resolve":
			a.handleMediaResolve(w, r, cfg, srv)
			return
		}
		if id := embyItemID(r.URL.Path); id != "" {
			if a.serveStrm302(w, r, cfg, srv, id) {
				return
			}
		}
		if cfg.Log.Requests {
			a.logf("[DBG] REQ %s %s｜%s", r.Method, r.URL.Path, clientIP(r))
		}
		// 顺手记住这个客户端是谁（登录请求通常带设备头，会话请求不一定带）
		a.rememberDevice(r)
		// Emby 会话事件：客户端开始/停止播放时会打这几个接口，
		// 这是 302 模式下唯一能知道「播放结束」的信号。
		// 注意真实路径带 /emby 前缀：/emby/Sessions/Playing[/Stopped]
		if r.Method == http.MethodPost {
			p := strings.ToLower(r.URL.Path)
			if strings.HasSuffix(p, "/sessions/playing") ||
				strings.HasSuffix(p, "/sessions/playing/stopped") {
				a.observeSessionEvent(r, srv)
			}
		}
		// F8：强制 DirectPlay（默认关闭）。Emby 对远程源可能启用 HLS 转码，
		// 一旦转码 302 就失效了，所以把 PlaybackInfo 的转码能力关掉。
		if !cfg.Emby.AllowTranscode && r.Method == http.MethodPost &&
			strings.HasSuffix(strings.ToLower(r.URL.Path), "/playbackinfo") {
			if a.forceDirectPlaybackInfo(w, r, cfg, srv, target) {
				return
			}
		}
		rp.ServeHTTP(w, r)
	})
}

// noteImageUpstreamErr 封面/背景图请求的上游错误：只累计，每 60 秒汇总输出一行。
// Emby 对"已删除条目"取封面会返回 5xx（内部空指针），属已知行为，不需要逐条看。
func (a *App) noteImageUpstreamErr(code int) {
	a.upMu.Lock()
	a.upImgCount++
	a.upImgCode = code
	if !a.upImgTimer {
		a.upImgTimer = true
		go func() {
			time.Sleep(time.Minute)
			a.flushImageUpstreamErr()
		}()
	}
	a.upMu.Unlock()
}

// flushImageUpstreamErr 输出这一分钟的汇总并复位
func (a *App) flushImageUpstreamErr() {
	a.upMu.Lock()
	n, c := a.upImgCount, a.upImgCode
	a.upImgCount = 0
	a.upImgTimer = false
	a.upMu.Unlock()
	if n > 0 {
		a.logf("[WARN] 反代上游 %d｜过去 1 分钟封面/背景图请求 %d 条（Emby 对已删除条目取图会返回 5xx，属正常）", c, n)
	}
}

// applyEmbyProxy 为每台启用的 Emby 服务器启动独立反代端口：
//   - 服务器配置了 proxy_port 就用它，否则回落到全局 emby_proxy.port
//   - 端口必须唯一；重复的只启动第一条，并记录错误
func (a *App) applyEmbyProxy() {
	cfg := a.snapshot()

	type job struct {
		srv  EmbyServer
		port int
	}
	var jobs []job
	var keyParts []string
	used := map[int]string{}
	globalPort := cfg.EmbyProxy.Port
	for _, s := range cfg.Emby.Servers {
		if !s.Enabled || strings.TrimSpace(s.URL) == "" {
			continue
		}
		port := s.ProxyPort
		if port <= 0 {
			port = globalPort
		}
		if port == cfg.HTTP.Port {
			a.logf("[ERR] 反代端口不能和主端口相同（%d，服务器 %s），已跳过", port, s.Name)
			continue
		}
		if prev, ok := used[port]; ok {
			a.logf("[SVC] 端口 %d 已被服务器 %s 使用，%s 跳过（同一端口只服务第一台启用的服务器）", port, prev, s.Name)
			continue
		}
		if _, local := embyLocalBase(s); !local {
			a.logf("[ERR] Emby %s（%s）不在同一服务器，已跳过播放反代｜本软件仅支持同机 Emby", s.Name, s.URL)
			continue
		}
		used[port] = s.Name
		jobs = append(jobs, job{srv: s, port: port})
		keyParts = append(keyParts, fmt.Sprintf("%s|%s|%s|%d", s.Name, s.URL, s.StrmPrefix, port))
	}
	key := strings.Join(keyParts, ";")

	a.proxyMu.Lock()
	sameKey := key == a.proxyKey && ((key == "" && len(a.proxySrvs) == 0) || key != "")
	a.proxyMu.Unlock()
	if sameKey {
		return
	}
	a.proxyMu.Lock()
	a.proxyKey = key
	old := a.proxySrvs
	a.proxySrvs = map[string]*http.Server{}
	a.proxyMu.Unlock()

	for _, srv := range old {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = srv.Shutdown(ctx)
		cancel()
	}

	for _, j := range jobs {
		httpSrv := &http.Server{
			Addr:              fmt.Sprintf("%s:%d", cfg.HTTP.Host, j.port),
			Handler:           a.proxyHandler(cfg, j.srv),
			ReadHeaderTimeout: 10 * time.Second,
		}
		a.proxyMu.Lock()
		a.proxySrvs[j.srv.Name] = httpSrv
		a.proxyMu.Unlock()

		srv, port := j.srv, j.port
		go func() {
			a.logf("[SVC] 播放反代已启动 ::%d → %s（服务器 %s，strm 前缀 %s）", port, embyUpstreamBase(srv), srv.Name, srv.StrmPrefix)
			if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				a.logf("[SVC] 播放反代停止（%s）%v", srv.Name, err)
			}
		}()
	}
}

// ---------------------------------------------------------------- 应用状态

type proxyItem struct {
	path  string
	until time.Time
}

func (a *App) refreshEmby(cfg *Config) {
	ok := 0
	for _, s := range cfg.Emby.Servers {
		if !s.Enabled || strings.TrimSpace(s.APIKey) == "" || embyUpstreamBase(s) == "" {
			continue
		}
		if err := embyFullRefresh(s); err != nil {
			a.logf("[ERR] Emby 刷新失败 %s｜%v", s.Name, err)
			continue
		}
		ok++
	}
	if ok > 0 {
		a.logf("[SVC] 已触发 %d 台 Emby 刷新媒体库", ok)
	}
}

// embyFullRefresh 对一台 Emby 发整库刷新（POST /emby/Library/Refresh）。
// 只要 HTTP 状态码非 2xx 就算失败；旧代码不看状态码，401/500 也会记「已触发」。
func embyFullRefresh(s EmbyServer) error {
	base := embyUpstreamBase(s)
	if base == "" || strings.TrimSpace(s.APIKey) == "" {
		return fmt.Errorf("未配置地址或 API Key")
	}
	req, _ := http.NewRequest("POST", base+"/emby/Library/Refresh", nil)
	req.Header.Set("X-Emby-Token", s.APIKey)
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

// ---------------------------------------------------------------- 变化路径通知（只刷有变化的目录）

type embyLibraryInfo struct {
	Name      string
	ItemID    string
	Locations []string
}

// notifyEmbyChanges 生成/增量同步后通知 Emby：按这次真正新增/删除的 strm 路径
// 找出受影响的媒体库，只对这些库调网页端「扫描库文件」同一个接口
// （POST /Items/{库ItemId}/Refresh?Recursive=true...），其它媒体库不动。
// 读不到媒体库、换算不出 Emby 路径、接口报错 → 自动回退整库刷新，保证不漏。
//
// 说明：先试过 Emby 的 POST /Library/Media/Updated（上报变化路径）——实测 Emby 4.9.3.0
// 只回 204、既不建条目也不移除条目（和官方论坛反馈一致），所以改用按库 Refresh。
func (a *App) notifyEmbyChanges(cfg *Config, created, removed []string) {
	if len(created)+len(removed) == 0 {
		return
	}
	okServers, fallback := 0, 0
	var names []string
	for _, s := range cfg.Emby.Servers {
		if !s.Enabled || strings.TrimSpace(s.APIKey) == "" {
			continue
		}
		base := embyUpstreamBase(s)
		if base == "" {
			continue
		}
		affected, err := a.notifyEmbyServerPath(cfg, s, base, created, removed)
		if err == nil {
			if len(affected) > 0 {
				okServers++
				names = append(names, affected...)
			}
			continue
		}
		a.logf("[WARN] Emby 媒体库刷新失败，回退全库刷新 %s｜%v", s.Name, err)
		if ferr := embyFullRefresh(s); ferr != nil {
			a.logf("[ERR] Emby 刷新失败 %s｜%v", s.Name, ferr)
		} else {
			fallback++
		}
	}
	if okServers > 0 {
		a.logf("[SVC] 已通知 Emby 刷新变化的媒体库（%d 台）：%s｜新增 %d｜移除 %d", okServers, strings.Join(names, "、"), len(created), len(removed))
	}
	if fallback > 0 {
		a.logf("[SVC] 已触发 %d 台 Emby 刷新媒体库（回退全库）", fallback)
	}
}

// notifyEmbyServerPath 计算受影响媒体库并逐个刷新（只刷有变化的库）。
// 返回实际触发了刷新的库名；affected 为空且 err=nil 表示变化路径不在任何媒体库下（无需动作）；
// err!=nil 由调用方回退整库刷新。
func (a *App) notifyEmbyServerPath(cfg *Config, srv EmbyServer, base string, created, removed []string) (affected []string, err error) {
	libs, err := embyFetchLibraries(base, srv.APIKey)
	if err != nil {
		return nil, fmt.Errorf("读取媒体库失败: %w", err)
	}
	if len(libs) == 0 {
		return nil, fmt.Errorf("媒体库列表为空")
	}
	prefix := embyOutDirPrefix(cfg, srv, libs)
	if prefix == "" {
		return nil, fmt.Errorf("无法确定 strm 目录在 Emby 的挂载前缀")
	}
	hits, unmapped := embyAffectedLibraries(cfg, libs, prefix, created, removed)
	if unmapped > 0 {
		return nil, fmt.Errorf("%d 条变化路径无法换算成 Emby 路径", unmapped)
	}
	if len(hits) == 0 {
		return nil, nil
	}
	for _, l := range hits {
		if strings.TrimSpace(l.ItemID) == "" {
			return affected, fmt.Errorf("媒体库 %s 缺少 ItemId", l.Name)
		}
		if err := embyRefreshLibrary(base, srv.APIKey, l.ItemID); err != nil {
			return affected, fmt.Errorf("刷新媒体库 %s 失败: %w", l.Name, err)
		}
		affected = append(affected, l.Name)
	}
	return affected, nil
}

// embyRefreshLibrary 让 Emby 只扫描一个媒体库：与网页端「扫描库文件」同一个调用
// （POST /Items/{库的 ItemId}/Refresh?Recursive=true&MetadataRefreshMode=Default&...）。
// ReplaceAllMetadata/ReplaceAllImages=false：只补齐缺失的元数据，不重刮已有条目。
func embyRefreshLibrary(base, apiKey, libID string) error {
	q := url.Values{}
	q.Set("Recursive", "true")
	q.Set("MetadataRefreshMode", "Default")
	q.Set("ImageRefreshMode", "Default")
	q.Set("ReplaceAllMetadata", "false")
	q.Set("ReplaceAllImages", "false")
	u := strings.TrimRight(base, "/") + "/emby/Items/" + libID + "/Refresh?" + q.Encode()
	req, _ := http.NewRequest("POST", u, nil)
	req.Header.Set("X-Emby-Token", apiKey)
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

// embyFetchLibraries 读 Emby 的媒体库列表（Name / ItemId / Locations）。
// Locations 是 Emby 容器内看到的路径，例如 /mnt/strm/电影/华语电影。
func embyFetchLibraries(base, apiKey string) ([]embyLibraryInfo, error) {
	u := strings.TrimRight(base, "/") + "/emby/Library/VirtualFolders"
	req, _ := http.NewRequest("GET", u, nil)
	req.Header.Set("X-Emby-Token", apiKey)
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var raw []struct {
		Name      string   `json:"Name"`
		ItemID    string   `json:"ItemId"`
		Locations []string `json:"Locations"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&raw); err != nil {
		return nil, err
	}
	out := make([]embyLibraryInfo, 0, len(raw))
	for _, r := range raw {
		out = append(out, embyLibraryInfo{Name: r.Name, ItemID: r.ItemID, Locations: r.Locations})
	}
	return out, nil
}

// embyOutDirPrefix 求「网关本地 OutDir」在 Emby 眼里对应的路径前缀。
// 服务器显式配置了 strm_prefix 就直接用；否则从媒体库 Locations 反推：
// Emby 库路径 /mnt/strm/电影/华语电影、本地 OutDir/电影/华语电影 → 前缀 /mnt/strm。
func embyOutDirPrefix(cfg *Config, srv EmbyServer, libs []embyLibraryInfo) string {
	if p := strings.TrimRight(strings.TrimSpace(srv.StrmPrefix), "/"); p != "" {
		return p
	}
	outDir := strings.TrimRight(strings.TrimSpace(cfg.Strm.OutDir), "/")
	if outDir == "" {
		return ""
	}
	best := ""
	for _, l := range libs {
		for _, raw := range l.Locations {
			loc := strings.TrimRight(strings.TrimSpace(raw), "/")
			if loc == "" {
				continue
			}
			for i := 0; i <= len(loc); i++ {
				if i < len(loc) && loc[i] != '/' {
					continue
				}
				prefix := loc[:i]
				rest := strings.TrimPrefix(strings.TrimPrefix(loc, prefix), "/")
				if rest == "" {
					continue
				}
				local := filepath.Join(outDir, filepath.FromSlash(rest))
				if st, err := os.Stat(local); err == nil && st.IsDir() {
					if best == "" || len(prefix) < len(best) {
						best = prefix
					}
					break
				}
			}
		}
	}
	return best
}

// embyAffectedLibraries 把本地新增/删除的 strm 路径换算成 Emby 侧路径，
// 找出 Locations 覆盖这些路径的媒体库（去重、保持库列表顺序）。
// 不在任何媒体库下的路径忽略；本地路径换算不成 Emby 路径的计入 unmapped
//（调用方应回退整库刷新，免得漏）。
func embyAffectedLibraries(cfg *Config, libs []embyLibraryInfo, prefix string, created, removed []string) (affected []embyLibraryInfo, unmapped int) {
	outDir := strings.TrimRight(strings.TrimSpace(cfg.Strm.OutDir), "/")
	pref := strings.TrimRight(prefix, "/")
	seen := map[string]bool{}
	add := func(local string) {
		rel, err := filepath.Rel(outDir, local)
		rel = filepath.ToSlash(rel)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
			unmapped++
			return
		}
		ep := pref + "/" + rel
		for _, l := range libs {
			id := l.ItemID
			if id == "" {
				id = "name:" + l.Name
			}
			if seen[id] || !embyLibraryCovers(l, ep) {
				continue
			}
			seen[id] = true
			affected = append(affected, l)
		}
	}
	for _, p := range created {
		add(p)
	}
	for _, p := range removed {
		add(p)
	}
	return affected, unmapped
}

// embyLibraryCovers 判断一个 Emby 侧路径是否落在该媒体库的 Locations 之下。
func embyLibraryCovers(l embyLibraryInfo, ep string) bool {
	for _, raw := range l.Locations {
		loc := strings.TrimRight(strings.TrimSpace(raw), "/")
		if loc == "" {
			continue
		}
		if ep == loc || strings.HasPrefix(ep, loc+"/") {
			return true
		}
	}
	return false
}

var rePlaybackInfo = regexp.MustCompile(`(?i)^(?:/emby)?/Items/([0-9A-Za-z]+)/PlaybackInfo$`)

// forceDirectPlaybackInfo 代理 PlaybackInfo 并把「允许转码」改掉。
// 返回 false 表示这道门没处理，调用方继续走普通反代。
func (a *App) forceDirectPlaybackInfo(w http.ResponseWriter, r *http.Request, cfg *Config, srv EmbyServer, target *url.URL) bool {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return false
	}
	// 即便后面代理失败，也要让普通反代还能读到请求体
	r.Body = io.NopCloser(bytes.NewReader(body))
	u := *target
	u.Path = strings.TrimRight(target.Path, "/") + r.URL.Path
	u.RawQuery = r.URL.RawQuery

	req, err := http.NewRequestWithContext(r.Context(), r.Method, u.String(), strings.NewReader(string(body)))
	if err != nil {
		return false
	}
	for k, vs := range r.Header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("Accept-Encoding", "identity")

	client := &http.Client{Timeout: 35 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		a.logf("[ERR] PlaybackInfo 代理失败｜%v", err)
		return false
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))

	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil {
		return false
	}
	itemID := embyItemID(r.URL.Path)
	if itemID == "" {
		if m := rePlaybackInfo.FindStringSubmatch(r.URL.Path); m != nil {
			itemID = m[1]
		}
	}
	strmURL := ""
	if itemID != "" {
		if p := a.itemPath(srv, requestToken(r), itemID); p != "" && strings.HasSuffix(strings.ToLower(p), ".strm") {
			if local := a.strmLocalPath(cfg, srv, p); local != "" {
				if b, err := os.ReadFile(local); err == nil {
					strmURL = strings.TrimSpace(string(b))
				}
			}
		}
	}
	changed := 0
	switch ms := doc["MediaSources"].(type) {
	case []any:
		for _, one := range ms {
			m, ok := one.(map[string]any)
			if !ok {
				continue
			}
			m["SupportsTranscoding"] = false
			// 关键：不能让客户端走 DirectStream。strm 只是一行指针，
			// 客户端若请求 /videos/{id}/original.mkv，Emby 会返回 500 Forbidden。
			// 设成 false 后客户端只能 DirectPlay，即直接请求我们写进 strm 的 302 地址。
			m["SupportsDirectStream"] = false
			m["SupportsDirectPlay"] = true
			// 把服务端给的转码 / 直传地址都清掉，防止客户端绕过标记
			delete(m, "TranscodingUrl")
			delete(m, "TranscodingSubProtocol")
			delete(m, "TranscodingContainer")
			delete(m, "DirectStreamUrl")
			if strmURL != "" {
				m["Path"] = strmURL
			}
			changed++
		}
	}
	if changed == 0 {
		return false // 不是媒体条目，保持原样
	}

	out, err := json.Marshal(doc)
	if err != nil {
		return false
	}
	name := a.nameByItemID(srv, requestToken(r), itemID)
	if name == "" {
		name = itemID
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(out)))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(out)
	return true
}

// observeSessionEvent 读一下 Emby 的播放会话请求（开始 / 停止），
// 记一条人类可读的日志，然后把 body 原样放回去继续转发。
// 解析失败、字段缺失都不影响转发。
func (a *App) observeSessionEvent(r *http.Request, srv EmbyServer) {
	if r.Body == nil {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	r.Body = io.NopCloser(bytes.NewReader(body))
	if err != nil || len(body) == 0 {
		return
	}

	var in struct {
		ItemId        string `json:"ItemId"`
		PositionTicks int64  `json:"PositionTicks"`
		PlaySessionId string `json:"PlaySessionId"`
		DeviceName    string `json:"DeviceName"`
	}
	if json.Unmarshal(body, &in) != nil || in.ItemId == "" {
		return
	}

	name := a.nameByItemID(srv, requestToken(r), in.ItemId)
	if name == "" {
		name = in.ItemId
	}

	hasDev := strings.TrimSpace(r.Header.Get("X-Emby-Client")) != "" ||
		strings.TrimSpace(r.Header.Get("X-Emby-Device-Name")) != "" ||
		strings.TrimSpace(in.DeviceName) != ""
	desc := embyClientDesc(r, in.DeviceName)
	tokForLookup := strings.TrimSpace(requestToken(r))
	ipForLookup := clientIP(r)
	if !hasDev {
		// 客户端没带设备头：先用内存缓存，再问 Emby 自己
		if d := a.lookupDevice(r); d != "" {
			desc = d + " · " + clientIP(r)
		} else if d := a.deviceFromEmby(srv, in.ItemId, clientIP(r)); d != "" {
			a.rememberItemDevice(in.ItemId, d)
			a.rememberIPDevice(clientIP(r), d)        // 按 IP 记
			a.rememberTokenDevice(requestToken(r), d) // 按 token 记
			desc = d + " · " + clientIP(r)
		}
	} else {
		a.rememberItemDevice(in.ItemId, strings.TrimSuffix(desc, " · "+clientIP(r)))
	}
	if d := a.itemDevice(in.ItemId); d != "" && !strings.Contains(desc, d) {
		desc = d + " · " + clientIP(r)
	}
	lowPath := strings.ToLower(r.URL.Path)
	switch {
	case strings.HasSuffix(lowPath, "/stopped"):
		a.logf("[STOP] 停止播放 %s｜看到 %s｜%s", name, formatTicks(in.PositionTicks), desc)
	case strings.HasSuffix(lowPath, "/playing"):
		// PlaybackInfo 已经记过「开始播放」的话，这里只补设备信息，不再重复记一行
		if a.playStartRecent(in.ItemId, clientIP(r), 20*time.Second) {
			return
		}
		if a.shouldLogPlay("sess", in.ItemId, clientIP(r), 30*time.Minute) {
			// 开播那一刻 Emby 可能还没把「正在播什么」写进会话，
			// 稍等 1.2 秒再补一次设备查询，查到了就用更完整的描述。
			go func(name, itemID, tok, ip, fallback string) {
				time.Sleep(1200 * time.Millisecond)
				d := a.lookupDeviceBy(tok, ip)
				if d == "" {
					d = a.deviceFromEmby(srv, itemID, ip)
				}
				if d != "" {
					a.rememberItemDevice(itemID, d)
					a.rememberIPDevice(ip, d)
					a.rememberTokenDevice(tok, d)
					a.logf("[PLAY] 开始播放 %s｜%s｜%s", name, d, ip)
					return
				}
				a.logf("[PLAY] 开始播放 %s｜%s", name, fallback)
			}(name, in.ItemId, tokForLookup, ipForLookup, desc)
		}
	}
}

// nameByItemID 用 Emby 条目 id 反查可读名字（strm 文件名去掉扩展名）。
func (a *App) nameByItemID(srv EmbyServer, token, id string) string {
	p := a.itemPath(srv, token, id)
	if p == "" {
		return ""
	}
	base := filepath.Base(p)
	if strings.HasSuffix(strings.ToLower(base), ".strm") {
		base = strings.TrimSuffix(base, filepath.Ext(base))
	}
	return base
}

// formatTicks 把 Emby 的 ticks（100ns）变成 mm:ss / h:mm:ss。
func formatTicks(t int64) string {
	if t <= 0 {
		return "0:00"
	}
	sec := t / 10000000
	h, m, s := sec/3600, (sec%3600)/60, sec%60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

// embyClientDesc 拼出「客户端 · 设备 · IP」这种可读描述。
// Emby 客户端会带这几个头：X-Emby-Client / X-Emby-Client-Version / X-Emby-Device-Name，
// 有的客户端还会在请求体里塞 DeviceName，都没有就退回 User-Agent。
func embyClientDesc(r *http.Request, bodyDevice string) string {
	client := strings.TrimSpace(r.Header.Get("X-Emby-Client"))
	if client == "" {
		client = strings.TrimSpace(r.Header.Get("X-Emby-Client-Name"))
	}
	ver := strings.TrimSpace(r.Header.Get("X-Emby-Client-Version"))
	dev := strings.TrimSpace(r.Header.Get("X-Emby-Device-Name"))
	if dev == "" {
		dev = strings.TrimSpace(bodyDevice)
	}

	var parts []string
	if client != "" {
		s := client
		if ver != "" {
			s += " " + ver
		}
		parts = append(parts, s)
	} else if ua := strings.TrimSpace(r.UserAgent()); ua != "" {
		parts = append(parts, ua)
	}
	if dev != "" {
		parts = append(parts, dev)
	}
	if ip := clientIP(r); ip != "" {
		parts = append(parts, ip)
	}
	return strings.Join(parts, "｜")
}

// deviceID 设备缓存键：优先用 Emby token，其次用客户端 IP
func deviceID(r *http.Request) string {
	if r == nil {
		return ""
	}
	if tok := strings.TrimSpace(requestToken(r)); tok != "" {
		return "tok:" + tok
	}
	return "ip:" + clientIP(r)
}

// rememberDevice 从任意反代请求里抽取设备信息并缓存。
// 只缓存「客户端 + 版本 + 设备名」，不含任何凭据。
func (a *App) rememberDevice(r *http.Request) {
	client := strings.TrimSpace(r.Header.Get("X-Emby-Client"))
	dev := strings.TrimSpace(r.Header.Get("X-Emby-Device-Name"))
	if client == "" && dev == "" {
		return
	}
	ver := strings.TrimSpace(r.Header.Get("X-Emby-Client-Version"))
	desc := client
	if desc != "" && ver != "" {
		desc += " " + ver
	}
	if dev != "" {
		if desc != "" {
			desc += " · " + dev
		} else {
			desc = dev
		}
	}
	id := deviceID(r)
	if id == "" || desc == "" {
		return
	}
	a.devMu.Lock()
	if a.devByID == nil {
		a.devByID = map[string]string{}
	}
	if len(a.devByID) > 500 {
		a.devByID = map[string]string{}
	}
	a.devByID[id] = desc
	a.devMu.Unlock()
}

func (a *App) lookupDevice(r *http.Request) string {
	a.devMu.Lock()
	defer a.devMu.Unlock()
	// 先按 token 找，再按 IP 找：会话请求通常带 token，
	// 但设备信息可能是从「登录请求」按 IP 学到的，两个键都要试。
	if tok := strings.TrimSpace(requestToken(r)); tok != "" {
		if d := a.devByID["tok:"+tok]; d != "" {
			return d
		}
	}
	if ip := clientIP(r); ip != "" {
		if d := a.devByID["ip:"+ip]; d != "" {
			return d
		}
	}
	return ""
}

type devEntry struct {
	desc string
	at   time.Time
}

func (a *App) rememberItemDevice(itemID, desc string) {
	if itemID == "" || desc == "" {
		return
	}
	a.devMu.Lock()
	if a.devByItem == nil {
		a.devByItem = map[string]devEntry{}
	}
	if len(a.devByItem) > 500 {
		a.devByItem = map[string]devEntry{}
	}
	a.devByItem[itemID] = devEntry{desc: desc, at: time.Now()}
	a.devMu.Unlock()
}

func (a *App) itemDevice(itemID string) string {
	a.devMu.Lock()
	defer a.devMu.Unlock()
	e, ok := a.devByItem[itemID]
	if !ok || time.Since(e.at) > 30*time.Minute {
		return ""
	}
	return e.desc
}

// deviceFromEmby 问 Emby 自己：现在是谁在播这个条目。
// 客户端不一定在请求头里带设备名，但 Emby 的会话里一定有。
func (a *App) deviceFromEmby(srv EmbyServer, itemID, ip string) string {
	if srv.APIKey == "" {
		return ""
	}
	u := embyUpstreamBase(srv) + "/Sessions?api_key=" + url.QueryEscape(srv.APIKey)
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return ""
	}
	resp, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var list []struct {
		DeviceName         string
		Client             string
		ApplicationVersion string
		RemoteEndPoint     string
		NowPlayingItem     *struct{ Id string }
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&list) != nil {
		return ""
	}

	make := func(s struct {
		DeviceName         string
		Client             string
		ApplicationVersion string
		RemoteEndPoint     string
		NowPlayingItem     *struct{ Id string }
	}) string {
		desc := strings.TrimSpace(s.Client)
		if desc != "" && s.ApplicationVersion != "" {
			desc += " " + s.ApplicationVersion
		}
		if dev := strings.TrimSpace(s.DeviceName); dev != "" {
			if desc != "" {
				desc += " · " + dev
			} else {
				desc = dev
			}
		}
		return desc
	}

	// 优先：会话里正在播的正是这个条目
	for _, s := range list {
		if s.NowPlayingItem != nil && s.NowPlayingItem.Id == itemID {
			if d := make(s); d != "" {
				return d
			}
		}
	}
	// 兜底：按来源 IP 认（会话刚建立还没写 NowPlayingItem 时用）
	if ip != "" {
		for _, s := range list {
			if strings.TrimSpace(s.RemoteEndPoint) == ip {
				if d := make(s); d != "" {
					return d
				}
			}
		}
	}
	return ""
}

// rememberIPDevice 按来源 IP 记住设备，开头那次会话还没写全时也能立刻认出来
func (a *App) rememberIPDevice(ip, desc string) {
	if ip == "" || desc == "" {
		return
	}
	a.devMu.Lock()
	if a.devByID == nil {
		a.devByID = map[string]string{}
	}
	a.devByID["ip:"+ip] = desc
	a.devMu.Unlock()
	a.saveDevices()
}

// rememberTokenDevice 按 token 记住设备，下次同一客户端直接命中
func (a *App) rememberTokenDevice(tok, desc string) {
	if tok == "" || desc == "" {
		return
	}
	a.devMu.Lock()
	if a.devByID == nil {
		a.devByID = map[string]string{}
	}
	a.devByID["tok:"+tok] = desc
	a.devMu.Unlock()
	a.saveDevices()
}

// lookupDeviceBy 按 token / IP 查设备缓存（给异步补全用）
func (a *App) lookupDeviceBy(tok, ip string) string {
	a.devMu.Lock()
	defer a.devMu.Unlock()
	if tok != "" {
		if d := a.devByID["tok:"+tok]; d != "" {
			return d
		}
	}
	if ip != "" {
		if d := a.devByID["ip:"+ip]; d != "" {
			return d
		}
	}
	return ""
}

// markPlayStart 记录一次开播；短时间内重复调用返回 false（避免连点重复记）
func (a *App) markPlayStart(itemID, ip string, win time.Duration) bool {
	key := itemID + "|" + ip
	now := time.Now()
	a.startMu.Lock()
	defer a.startMu.Unlock()
	if a.startSeen == nil {
		a.startSeen = map[string]time.Time{}
	}
	if t, ok := a.startSeen[key]; ok && now.Sub(t) < win {
		return false
	}
	if len(a.startSeen) > 500 {
		a.startSeen = map[string]time.Time{}
	}
	a.startSeen[key] = now
	return true
}

// playStartRecent 最近是否已经为这个条目记过开播
func (a *App) playStartRecent(itemID, ip string, win time.Duration) bool {
	key := itemID + "|" + ip
	a.startMu.Lock()
	defer a.startMu.Unlock()
	t, ok := a.startSeen[key]
	return ok && time.Since(t) < win
}

// devicesPath 设备缓存文件，和配置放一起
func (a *App) devicesPath() string {
	return filepath.Join(filepath.Dir(a.cfgPath), "device-cache.json")
}

// loadDevices 启动时读回设备缓存，保证重启后第一场播放也能显示设备
func (a *App) loadDevices() {
	m := map[string]string{}
	if b, err := os.ReadFile(a.devicesPath()); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	a.devMu.Lock()
	if a.devByID == nil {
		a.devByID = map[string]string{}
	}
	for k, v := range m {
		if _, exists := a.devByID[k]; !exists {
			a.devByID[k] = v
		}
	}
	a.devMu.Unlock()
}

// saveDevices 把缓存落盘（量很小，直接覆盖写）
func (a *App) saveDevices() {
	a.devMu.Lock()
	m := make(map[string]string, len(a.devByID))
	for k, v := range a.devByID {
		m[k] = v
	}
	a.devMu.Unlock()
	if b, err := json.Marshal(m); err == nil {
		_ = os.WriteFile(a.devicesPath(), b, 0o644)
	}
}
