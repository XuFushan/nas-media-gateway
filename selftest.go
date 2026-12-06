package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// 播放链路自检：把「/play → 302 → CDN 206」整条链跑一遍，
// 让用户在界面上就能定位问题，而不是翻日志猜。
//
// 做法：不读 strm 文件，而是按生成规则重构出同样的地址
// （含签名 / token），所以自检走的就是真实播放的那条路径。

type selfTestStep struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
	MS     int64  `json:"ms"`
}

func (a *App) handlePlaySelfTest(w http.ResponseWriter, r *http.Request) {
	type result struct {
		OK       bool           `json:"ok"`
		Pickcode string         `json:"pickcode"`
		Steps    []selfTestStep `json:"steps"`
	}
	res := result{OK: true}
	add := func(name string, ok bool, detail string, start time.Time) {
		res.Steps = append(res.Steps, selfTestStep{name, ok, detail, time.Since(start).Milliseconds()})
		if !ok {
			res.OK = false
		}
	}
	writeJSON := func() {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		b, _ := json.Marshal(res)
		_, _ = w.Write(b)
	}

	cfg := a.snapshot()

	// ① 选片
	t0 := time.Now()
	pc := strings.TrimSpace(r.URL.Query().Get("pickcode"))
	remotePath := ""
	if pc != "" {
		remotePath = a.remotePathOf(pc)
	} else {
		pc, remotePath = a.firstPickcodePath()
	}
	if pc == "" || remotePath == "" {
		add("选片", false, "strm 索引为空，先生成一次 strm", t0)
		writeJSON()
		return
	}
	res.Pickcode = pc
	add("选片", true, filepath.Base(remotePath), t0)

	// ② 构造播放地址（与生成逻辑一致：路径 + 可选签名 + 可选 token）
	t1 := time.Now()
	path := "/play/" + pc
	if ext := strings.ToLower(filepath.Ext(remotePath)); ext != "" {
		path += ext
	}
	self := "http://" + r.Host + path
	if tok := strings.TrimSpace(cfg.Auth.Token); tok != "" && !cfg.Auth.NoToken {
		self += "?k=" + url.QueryEscape(tok)
	}
	if cfg.Auth.SignStrm {
		self = signPlayURL(cfg, self, path)
	}
	detail := path
	if cfg.Auth.SignStrm {
		detail += "（含签名）"
	}
	add("构造地址", true, detail, t1)

	// ③ 请求 /play，必须 302
	t2 := time.Now()
	cli := &http.Client{
		Timeout:       12 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, self, nil)
	req.Header.Set("User-Agent", "SelfTest/"+appVersion)
	req.Header.Set("Range", "bytes=0-1")
	resp, err := cli.Do(req)
	if err != nil {
		add("请求 /play", false, err.Error(), t2)
		writeJSON()
		return
	}
	loc := resp.Header.Get("Location")
	status := resp.StatusCode
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if status != http.StatusFound && status != http.StatusMovedPermanently && status != http.StatusTemporaryRedirect {
		add("请求 /play", false, "期望 302，实际 "+strconv.Itoa(status)+"（直链签发失败，看日志 [ERR]）", t2)
		writeJSON()
		return
	}
	if loc == "" {
		add("请求 /play", false, "302 但没有 Location", t2)
		writeJSON()
		return
	}
	add("请求 /play", true, "302 → "+hostOf(loc), t2)

	// ④ 跟随到 CDN，拉 1KB 确认真的能读
	t3 := time.Now()
	req2, _ := http.NewRequest(http.MethodGet, loc, nil)
	req2.Header.Set("User-Agent", "SelfTest/"+appVersion)
	req2.Header.Set("Range", "bytes=0-1023")
	resp2, err := (&http.Client{Timeout: 25 * time.Second}).Do(req2)
	if err != nil {
		add("读取 CDN", false, err.Error(), t3)
		writeJSON()
		return
	}
	defer resp2.Body.Close()
	n, _ := io.Copy(io.Discard, io.LimitReader(resp2.Body, 1024))
	if resp2.StatusCode != http.StatusPartialContent && resp2.StatusCode != http.StatusOK {
		add("读取 CDN", false, "HTTP "+resp2.Status+"（直链可能过期或 UA 不匹配）", t3)
		writeJSON()
		return
	}
	detail = "HTTP " + resp2.Status + "，" + strconv.FormatInt(n, 10) + " 字节"
	if cr := resp2.Header.Get("Content-Range"); cr != "" {
		detail += "，Content-Range: " + cr
	}
	if n == 0 {
		add("读取 CDN", false, "返回 0 字节", t3)
		writeJSON()
		return
	}
	add("读取 CDN", true, detail, t3)

	writeJSON()
}

// remotePathOf pickcode → 网盘路径
func (a *App) remotePathOf(pc string) string {
	a.idxMu.RLock()
	defer a.idxMu.RUnlock()
	return a.idx[pc]
}

// firstPickcodePath 随便取一条已生成的记录
func (a *App) firstPickcodePath() (string, string) {
	a.idxMu.RLock()
	defer a.idxMu.RUnlock()
	for pc, p := range a.idx {
		if pc != "" && p != "" {
			return pc, p
		}
	}
	return "", ""
}

func hostOf(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	return raw
}
