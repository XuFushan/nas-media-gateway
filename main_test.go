package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 日志脱敏：URL 的 query 一律不落盘
func TestRedactLogText(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{
			"302 直连 https://cdnfhnfile.115cdn.net/abc/x.mkv?t=123&sign=deadbeef（1.2.3.4）",
			"302 直连 https://cdnfhnfile.115cdn.net/abc/x.mkv（1.2.3.4）",
		},
		{
			"失败 http://proapi.115.com/open/ufile/downurl?pick_code=abc",
			"失败 http://proapi.115.com/open/ufile/downurl",
		},
		{
			"没有链接的日志保持不变",
			"没有链接的日志保持不变",
		},
	}
	for _, c := range cases {
		got := redactLogText(c.in)
		if got != c.want {
			t.Errorf("redactLogText(%q) = %q, want %q", c.in, got, c.want)
		}
		if strings.Contains(got, "sign=") || strings.Contains(got, "pick_code=") {
			t.Errorf("脱敏后仍含敏感参数: %q", got)
		}
	}
}

// 令牌错误码分级：致命码必须暂停重试
func TestTokenErrorClassify(t *testing.T) {
	fatal := []int64{40140114, 40140115, 40140116, 40140119, 40140120}
	retryable := []int64{40140117, 40140121, 0, 40140124, 40140123, 406}
	for _, code := range fatal {
		e := &tokenRefreshError{Code: code, Fatal: fatalRefreshCodes[code]}
		if !e.Fatal {
			t.Errorf("code %d 应为致命", code)
		}
	}
	for _, code := range retryable {
		e := &tokenRefreshError{Code: code, Fatal: fatalRefreshCodes[code]}
		if e.Fatal {
			t.Errorf("code %d 不应为致命", code)
		}
	}
}

// 限流：全局 QPS 用满后必须排队超时
func TestPlayLimiterGlobalQPS(t *testing.T) {
	l := newPlayLimiter()
	if !l.acquire("pc1", 1, 0) {
		t.Fatal("第一次应当放行")
	}
	l.release("pc1")
	start := time.Now()
	if l.acquire("pc2", 1, 80*time.Millisecond) {
		t.Fatal("同一秒内第二个请求应当被挡住")
	}
	if time.Since(start) < 60*time.Millisecond {
		t.Errorf("应当等待到超时，实际只等了 %v", time.Since(start))
	}
	// 过了 1 秒窗口后应恢复
	time.Sleep(1050 * time.Millisecond)
	if !l.acquire("pc3", 1, 100*time.Millisecond) {
		t.Error("窗口过后应当放行")
	}
}

// 限流：同一 pickcode 并发只允许 1 个在途
func TestPlayLimiterPerFile(t *testing.T) {
	l := newPlayLimiter()
	if !l.acquire("same", 10, 0) {
		t.Fatal("第一个应当放行")
	}
	if l.acquire("same", 10, 60*time.Millisecond) {
		t.Fatal("同一文件第二个在途请求应当被挡住")
	}
	l.release("same")
	if !l.acquire("same", 10, 100*time.Millisecond) {
		t.Error("释放后应当放行")
	}
}

// qps < 0 表示不限流
func TestPlayLimiterDisabled(t *testing.T) {
	l := newPlayLimiter()
	for i := 0; i < 5; i++ {
		if !l.acquire("same", -1, 0) {
			t.Fatal("qps<0 时不应限流")
		}
	}
}

// 归属指纹：参数一样就一样，变一个就不一样
func TestOwnerIDFor(t *testing.T) {
	base := &Config{}
	base.Strm.RootCID = "123"
	base.Strm.OutDir = "/strm"
	base.Strm.PublicBase = "http://x"

	a := ownerIDFor(base)
	if a != ownerIDFor(base) {
		t.Error("同样参数应当得到同样的指纹")
	}

	other := &Config{}
	other.Strm = base.Strm
	other.Strm.RootCID = "456"
	if ownerIDFor(other) == a {
		t.Error("不同根目录应当是不同指纹")
	}
}

// prune 必须尊重归属：别的任务的产物不能删
func TestPruneRespectsOwnership(t *testing.T) {
	dir := t.TempDir()
	mk := func(name string) string {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("http://x"), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	mine := mk("a/mine.strm")       // 本任务，已失效 → 删
	theirs := mk("b/theirs.strm")   // 别的任务 → 保留
	_ = mk("c/orphan.strm")         // 无归属（历史遗留）→ 删
	aliveFile := mk("d/alive.strm") // 仍在清单里 → 保留

	alive := map[string]bool{aliveFile: true}
	owners := map[string]string{
		mine:   "taskA",
		theirs: "taskB",
	}

	removed, err := pruneStrm(dir, alive, owners, "taskA")
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 2 {
		t.Errorf("应当删除 2 个（mine + orphan），实际 %d", len(removed))
	}
	if _, err := os.Stat(theirs); err != nil {
		t.Error("别的任务的文件被误删了")
	}
	if _, err := os.Stat(aliveFile); err != nil {
		t.Error("清单内的文件被误删了")
	}
	if _, err := os.Stat(mine); err == nil {
		t.Error("本任务的失效文件没被删")
	}
}

// 302 响应头必须齐全
func TestSetRedirectHeaders(t *testing.T) {
	rec := httptest.NewRecorder()
	setRedirectHeaders(rec)
	h := rec.Header()
	if got := h.Get("Cache-Control"); got != "no-store, no-cache, must-revalidate, max-age=0" {
		t.Errorf("Cache-Control = %q", got)
	}
	if h.Get("Pragma") != "no-cache" {
		t.Errorf("Pragma = %q", h.Get("Pragma"))
	}
	if h.Get("Expires") != "0" {
		t.Errorf("Expires = %q", h.Get("Expires"))
	}
	if h.Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("Referrer-Policy = %q", h.Get("Referrer-Policy"))
	}
}

// 文件名清洗：非法字符替换、空名兜底、超长截断
func TestSafeSeg(t *testing.T) {
	cases := map[string]string{
		"正常文件名.mkv":  "正常文件名.mkv",
		"a:b*c?.mkv": "a_b_c_.mkv",
		`a/b\c.mkv`:  "a_b_c.mkv",
		"  ":         "_",
		"..":         "_",
	}
	for in, want := range cases {
		if got := safeSeg(in); got != want {
			t.Errorf("safeSeg(%q) = %q, want %q", in, got, want)
		}
	}
	long := strings.Repeat("字", 300) + ".mkv"
	if n := len(safeSeg(long)); n > 180 {
		t.Errorf("超长文件名未截断: %d", n)
	}
}

// 直链缓存：同 key 命中、TTL 过期、UA 分桶
func TestLinkCache(t *testing.T) {
	a := &App{}
	a.cachePut("pc1", "UA-A", "https://cdn/x", 50*time.Millisecond)
	if u, ok := a.cacheGet("pc1", "UA-A"); !ok || u != "https://cdn/x" {
		t.Fatal("同 UA 应当命中")
	}
	if _, ok := a.cacheGet("pc1", "UA-B"); ok {
		t.Error("不同 UA 不应命中（必须分桶）")
	}
	time.Sleep(60 * time.Millisecond)
	if _, ok := a.cacheGet("pc1", "UA-A"); ok {
		t.Error("过期后不应命中")
	}
	// ttl <= 0 表示不缓存
	a.cachePut("pc2", "UA-A", "https://cdn/y", 0)
	if _, ok := a.cacheGet("pc2", "UA-A"); ok {
		t.Error("ttl<=0 不应写入缓存")
	}
}

// 目录索引：saveIndex 时按目录归组，供预取使用
func TestSaveIndexBuildsDirIndex(t *testing.T) {
	dir := t.TempDir()
	a := &App{cfgPath: filepath.Join(dir, "config.json")}
	a.saveIndex(map[string]string{
		"pc1": "/电视剧/某剧/第一集.mkv",
		"pc2": "/电视剧/某剧/第二集.mkv",
		"pc3": "/电影/某电影.mkv",
	})
	a.dirMu.RLock()
	defer a.dirMu.RUnlock()
	if got := len(a.dirIdx["/电视剧/某剧"]); got != 2 {
		t.Errorf("同目录应聚合 2 个，实际 %d", got)
	}
	if got := len(a.dirIdx["/电影"]); got != 1 {
		t.Errorf("另一个目录应有 1 个，实际 %d", got)
	}
}

// 掩码判定：*** / ••• / 空 都算「不修改」
func TestIsMaskValue(t *testing.T) {
	yes := []string{"", "***", "•••", "…", "*", " *** "}
	no := []string{"a", "123456", "*abc", "abc*"}
	for _, v := range yes {
		if !isMaskValue(v) {
			t.Errorf("isMaskValue(%q) 应为 true", v)
		}
	}
	for _, v := range no {
		if isMaskValue(v) {
			t.Errorf("isMaskValue(%q) 应为 false", v)
		}
	}
}

// F8：PlaybackInfo 改写 —— 用假 Emby 验证 SupportsTranscoding 被关掉
func TestForceDirectPlaybackInfo(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"MediaSources":[{"Id":"1","SupportsTranscoding":true,"SupportsDirectPlay":false,"Path":"http://old/x.mkv"}]}`)
	}))
	defer fake.Close()

	dir := t.TempDir()
	strm := filepath.Join(dir, "a.strm")
	os.WriteFile(strm, []byte("http://nas:9527/play/pc1.mkv"), 0o644)

	app := &App{cfgPath: filepath.Join(dir, "config.json"), noFileLog: true}
	cfg := &Config{}
	cfg.Emby.AllowTranscode = false // 默认禁止转码
	cfg.Strm.OutDir = dir
	srv := EmbyServer{Name: "t", URL: fake.URL, StrmPrefix: "/mnt/strm"}

	target, _ := url.Parse(fake.URL)
	req := httptest.NewRequest("POST", "/Items/1/PlaybackInfo", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	// 直接把 strm 目录当 Emby 的 prefix，让 itemPath 能命中
	app.proxyCache = map[string]proxyItem{fake.URL + "|1": {path: "/mnt/strm/a.strm", until: time.Now().Add(time.Hour)}}

	if !app.forceDirectPlaybackInfo(rec, req, cfg, srv, target) {
		t.Fatal("应当接管这个请求")
	}
	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("返回不是 JSON: %v", err)
	}
	ms := doc["MediaSources"].([]any)
	m := ms[0].(map[string]any)
	if m["SupportsTranscoding"] != false {
		t.Errorf("SupportsTranscoding 应为 false，实际 %v", m["SupportsTranscoding"])
	}
	if m["SupportsDirectPlay"] != true {
		t.Errorf("SupportsDirectPlay 应为 true")
	}
	if p, _ := m["Path"].(string); !strings.Contains(p, "/play/") {
		t.Errorf("Path 应被改写成播放地址，实际 %q", p)
	}
}

// ticks 转时间
func TestFormatTicks(t *testing.T) {
	cases := map[int64]string{
		0:           "0:00",
		10000000:    "0:01",
		15300000000: "25:30", // 1530 秒
		36610000000: "1:01:01",
	}
	for in, want := range cases {
		if got := formatTicks(in); got != want {
			t.Errorf("formatTicks(%d) = %q, want %q", in, got, want)
		}
	}
}

// 探测请求识别：ffprobe / 容器 IP 不算播放
func TestIsProbeRequest(t *testing.T) {
	mk := func(ua, ip string) *http.Request {
		r := httptest.NewRequest("GET", "/play/x.mkv", nil)
		r.Header.Set("User-Agent", ua)
		r.RemoteAddr = ip + ":12345"
		return r
	}
	if !isProbeRequest(mk("Lavf/59.27.100", "192.168.5.4")) {
		t.Error("Lavf 应识别为探测")
	}
	if !isProbeRequest(mk("Go-http-client/1.1", "192.168.5.10")) {
		t.Error("Go-http-client 应识别为探测")
	}
	if !isProbeRequest(mk("Filmly/2.12.3-423", "172.18.0.2")) {
		t.Error("容器内网 IP 应识别为探测")
	}
	if isProbeRequest(mk("Filmly/2.12.3-423", "192.168.5.4")) {
		t.Error("真实播放不应被当成探测")
	}
}

// 会话事件：停止播放要能记出「看到 mm:ss」
func TestObserveSessionEventStop(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "The.Mosquito.Bowl.mkv"), nil, 0o644)
	os.WriteFile(filepath.Join(dir, "The.Mosquito.Bowl.strm"), []byte("x"), 0o644)

	app := &App{cfgPath: filepath.Join(dir, "config.json"), noFileLog: true}
	srv := EmbyServer{Name: "t", URL: "http://127.0.0.1:8096", StrmPrefix: "/mnt/strm"}
	app.proxyCache = map[string]proxyItem{
		srv.URL + "|5": {path: "/mnt/strm/The.Mosquito.Bowl.strm", until: time.Now().Add(time.Hour)},
	}

	body := `{"ItemId":"5","PositionTicks":15300000000,"PlaySessionId":"abc"}`
	req := httptest.NewRequest("POST", "/emby/Sessions/Playing/Stopped", strings.NewReader(body))
	req.RemoteAddr = "192.168.5.4:5555"
	req.Header.Set("User-Agent", "Filmly/2.12.3-423")
	req.Header.Set("X-Emby-Client", "网易爆米花 Android")
	req.Header.Set("X-Emby-Client-Version", "2.12.3")
	req.Header.Set("X-Emby-Device-Name", "25102RKBEC")

	app.observeSessionEvent(req, srv)

	if len(app.logs) == 0 {
		t.Fatal("应当写一条日志")
	}
	line := app.logs[len(app.logs)-1]
	if !strings.Contains(line, "停止播放") || !strings.Contains(line, "25:30") {
		t.Errorf("日志内容不对: %q", line)
	}
	if !strings.Contains(line, "25102RKBEC") {
		t.Errorf("日志里应带设备名: %q", line)
	}
	// body 必须被还原，否则会破坏转发
	got, _ := io.ReadAll(req.Body)
	if string(got) != body {
		t.Errorf("请求体未被还原: %q", string(got))
	}
}

// ---------------------------------------------------------------- 登录与封禁

// 密码哈希：正确密码通过、错误密码不通过、两次哈希盐不同、格式被篡改一律失败
func TestLoginPasswordHash(t *testing.T) {
	const pw = "correct horse battery"
	h1, err := hashLoginPassword(pw)
	if err != nil {
		t.Fatal(err)
	}
	if !verifyLoginPassword(h1, pw) {
		t.Error("正确密码应当通过")
	}
	if verifyLoginPassword(h1, "wrong") {
		t.Error("错误密码不应通过")
	}
	h2, err := hashLoginPassword(pw)
	if err != nil {
		t.Fatal(err)
	}
	if h1 == h2 {
		t.Error("两次哈希不应相同（盐必须随机）")
	}
	if !verifyLoginPassword(h2, pw) {
		t.Error("第二个哈希也应能校验")
	}
	bad := []string{
		"",
		"bcrypt$12$xxxx",
		"pbkdf2-sha256$abc$c2FsdA$aGFzaA",
		"pbkdf2-sha256$600000$$",
		"pbkdf2-sha256$600000$YQ$YQ", // 盐太短、哈希太短
	}
	for _, s := range bad {
		if verifyLoginPassword(s, pw) {
			t.Errorf("异常格式 %q 不应通过", s)
		}
	}
}

// 会话：有效 → 过期失效 → 注销失效
func TestSessionLifecycle(t *testing.T) {
	s := newSessionStore()
	now := time.Now()
	tok, err := s.create("admin", time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	if u, ok := s.user(tok, now); !ok || u != "admin" {
		t.Fatalf("新会话应当有效，实际 ok=%v user=%q", ok, u)
	}
	if _, ok := s.user(tok, now.Add(2*time.Hour)); ok {
		t.Error("过期后不应有效")
	}
	tok2, _ := s.create("admin", time.Hour, now)
	s.drop(tok2)
	if _, ok := s.user(tok2, now); ok {
		t.Error("注销后不应有效")
	}
	// 清理过期项：只清过期的，未过期的不动
	live, _ := s.create("admin", time.Hour, now)
	_, _ = s.create("x", time.Millisecond, now)
	s.sweep(now.Add(time.Minute))
	if n := s.count(); n != 1 {
		t.Errorf("清理后应只剩 1 个有效会话，实际 %d", n)
	}
	if _, ok := s.user(live, now.Add(time.Minute)); !ok {
		t.Error("未过期的会话不应被清理")
	}
}

// 改密码后其它会话失效，当前会话保留
func TestSessionDropOthers(t *testing.T) {
	s := newSessionStore()
	now := time.Now()
	a, _ := s.create("admin", time.Hour, now)
	b, _ := s.create("admin", time.Hour, now)
	s.dropAllExcept(a)
	if _, ok := s.user(b, now); ok {
		t.Error("其它会话应失效")
	}
	if _, ok := s.user(a, now); !ok {
		t.Error("当前会话应保留")
	}
}

// 封禁阈值：第 5 次触发，剩余时间正确，到期自动解除
func TestBanThresholdAndExpiry(t *testing.T) {
	b := newBanStore(t.TempDir())
	now := time.Now()
	ip := "203.0.113.9"

	for i := 1; i < loginBanThreshold; i++ {
		if b.Fail(ip, loginBanThreshold, loginBanDuration, "登录失败", now) {
			t.Fatalf("第 %d 次不应触发封禁", i)
		}
		if banned, _ := b.Banned(ip, now); banned {
			t.Fatalf("未达阈值不应封禁（第 %d 次）", i)
		}
	}
	if !b.Fail(ip, loginBanThreshold, loginBanDuration, "登录失败", now) {
		t.Fatal("第 5 次应当触发封禁")
	}
	banned, remain := b.Banned(ip, now)
	if !banned || remain <= 0 {
		t.Fatalf("应处于封禁中，banned=%v remain=%d", banned, remain)
	}
	if remain > int64(loginBanDuration.Seconds()) {
		t.Errorf("剩余时间不应超过封禁时长：%d", remain)
	}
	if banned, _ := b.Banned(ip, now.Add(loginBanDuration+time.Minute)); banned {
		t.Error("到期后应自动解除")
	}
}

// 封禁必须落盘：进程重启后仍然生效
func TestBanPersistAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	ip := "198.51.100.7"

	b := newBanStore(dir)
	for i := 0; i < loginBanThreshold; i++ {
		b.Fail(ip, loginBanThreshold, loginBanDuration, "登录失败", now)
	}
	b.save()

	b2 := newBanStore(dir)
	if banned, _ := b2.Banned(ip, now); !banned {
		t.Error("重启后封禁应当仍然生效")
	}
	if !b2.Unban(ip) {
		t.Error("解封应当成功")
	}
	if banned, _ := b2.Banned(ip, now); banned {
		t.Error("解封后不应再封禁")
	}
}

// 真实 IP：默认不信代理头（可伪造），只有 trust_proxy 才取
func TestClientIPTrust(t *testing.T) {
	r := httptest.NewRequest("POST", "/login", nil)
	r.RemoteAddr = "192.168.5.4:5555"
	r.Header.Set("X-Forwarded-For", "203.0.113.9")
	r.Header.Set("CF-Connecting-IP", "203.0.113.10")
	r.Header.Set("X-Real-IP", "203.0.113.11")

	if got := clientIPForBan(r, false); got != "192.168.5.4" {
		t.Errorf("不信任代理头时应取 RemoteAddr，实际 %q", got)
	}
	if got := clientIPForBan(r, true); got != "203.0.113.10" {
		t.Errorf("信任时应优先 CF-Connecting-IP，实际 %q", got)
	}

	// 只有 XFF 时取第一个合法值
	r2 := httptest.NewRequest("POST", "/login", nil)
	r2.RemoteAddr = "10.0.0.2:1234"
	r2.Header.Set("X-Forwarded-For", "garbage, 1.2.3.4, 5.6.7.8")
	if got := clientIPForBan(r2, true); got != "1.2.3.4" {
		t.Errorf("XFF 应取第一个合法 IP，实际 %q", got)
	}
}

// 路由鉴权：放行名单 / 未登录 / 未登录 API / 带会话
func TestAuthGuardRoutes(t *testing.T) {
	app := &App{sess: newSessionStore()}
	cfg := &Config{}
	cfg.Security.LoginUser = "admin"
	cfg.Security.LoginPassHash = "pbkdf2-sha256$600000$c2FsdA$aGFzaA" // 只用于判定启用
	cfg.Security.SessionDays = 7
	app.cfg = cfg

	h := app.authGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	cases := []struct {
		path string
		want int
	}{
		{"/health", 200},
		{"/play/abc.mkv", 200},
		{"/localplayer.js", 200},
		{"/favicon.svg", 200},
		{"/api/config", 401},
		{"/api/status", 401},
		{"/", 302},
		{"/manual.html", 302},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", c.path, nil)
		req.RemoteAddr = "203.0.113.9:5000"
		h.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s 期望 %d，实际 %d", c.path, c.want, rec.Code)
		}
	}

	// API 未登录要有 JSON，别给前端返回一段 HTML
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/config", nil)
	req.RemoteAddr = "203.0.113.9:5000"
	h.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), "unauthorized") {
		t.Errorf("API 未登录应返回 JSON unauthorized，实际 %q", rec.Body.String())
	}

	// 带有效会话放行
	tok, _ := app.sess.create("admin", time.Hour, time.Now())
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/config", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Errorf("带会话应放行，实际 %d", rec.Code)
	}
}

// 被封禁 IP 一律 403；局域网地址不受影响
func TestAuthGuardBlocksBannedIP(t *testing.T) {
	app := &App{sess: newSessionStore(), bans: newBanStore(t.TempDir())}
	app.cfg = &Config{} // 未启用登录：只测封禁这一层

	now := time.Now()
	for i := 0; i < loginBanThreshold; i++ {
		app.bans.Fail("203.0.113.9", loginBanThreshold, loginBanDuration, "登录失败", now)
	}

	h := app.authGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/config", nil)
	req.RemoteAddr = "203.0.113.9:1234"
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("被封禁的 IP 应返回 403，实际 %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/config", nil)
	req.RemoteAddr = "192.168.5.4:1234"
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusForbidden {
		t.Error("局域网 IP 不应被封禁")
	}

	// 放行名单不受封禁影响（播放链路不能被登录/封禁挡住）
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/play/abc.mkv", nil)
	req.RemoteAddr = "203.0.113.9:1234"
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("/play 属于放行名单，实际 %d", rec.Code)
	}
}

// 登录后的回跳地址只能站内，挡开放重定向
func TestSafeNext(t *testing.T) {
	cases := map[string]string{
		"":               "/",
		"/":              "/",
		"/api/config":    "/api/config",
		"//evil.com":     "/",
		"http://x/y":     "/",
		"/login":         "/",
		"/login?next=/a": "/",
		"/logout":        "/",
	}
	for in, want := range cases {
		if got := safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", in, got, want)
		}
	}
}

// 关闭状态的提示只记一次：内容不变不重复写，内容变化才写
func TestNoticeOnce(t *testing.T) {
	app := &App{noFileLog: true}
	var last string

	app.noticeOnce(&last, "A")
	app.noticeOnce(&last, "A")
	app.noticeOnce(&last, "A")
	if n := len(app.logs); n != 1 {
		t.Errorf("同一内容应只记 1 条，实际 %d 条", n)
	}

	app.noticeOnce(&last, "B")
	if n := len(app.logs); n != 2 {
		t.Errorf("内容变化应新增 1 条，实际 %d 条", n)
	}

	// 清空记录（等价于重新开启同步后再关闭）：应能再提示一次
	last = ""
	app.noticeOnce(&last, "A")
	if n := len(app.logs); n != 3 {
		t.Errorf("清空后应能再记 1 条，实际 %d 条", n)
	}
	if app.logs[2] != app.logs[0] {
		t.Logf("日志内容: %q", app.logs[2])
	}
}
