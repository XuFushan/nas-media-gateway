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
	if removed != 2 {
		t.Errorf("应当删除 2 个（mine + orphan），实际 %d", removed)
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
