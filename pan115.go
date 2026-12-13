package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------- 115 客户端

// Item 同时兼容网页接口和开放平台接口的字段名：
//
//	网页：n=名称  cid=目录ID  fid=文件ID  pc=pickcode  s=大小
//	开放：fn=文件名 fn=目录名  cid=目录ID  fid=文件ID  pc=pickcode  fs=大小
type Item struct {
	Fid string `json:"fid"`
	Cid string `json:"cid"`
	N   string `json:"n"`
	Fn  string `json:"fn"`
	Pc  string `json:"pc"`
	S   int64  `json:"s"`
	Fs  int64  `json:"fs"`
}

// Name 取条目名称（网页接口用 n，开放平台用 fn）
func (i Item) Name() string {
	if i.N != "" {
		return i.N
	}
	return i.Fn
}

// IsDir 是否目录：网页接口用 cid 判断，开放平台用 cid + 没有 pc 判断
func (i Item) IsDir() bool {
	if i.Cid == "" {
		return false
	}
	// 网页接口里目录有 cid 无 fid；开放平台目录同样有 cid
	return i.Fid == "" || i.Pc == ""
}

type C115 struct {
	Cookie   string
	Token    string
	UA       string // 空则用 defaultUA；取直链时要用播放器的 UA，否则签名不匹配
	WebBase  string
	OpenBase string
	hc       *http.Client
}

func newC115(cfg *Config) *C115 {
	return newC115ByName(cfg, cfg.ActiveCookie)
}

// newC115ByName 用指定凭据构造客户端。播放走独立的凭据（通常是开放平台 token）。
func newC115ByName(cfg *Config, name string) *C115 {
	web := cfg.Cloud115.WebBase
	if web == "" {
		web = "https://webapi.115.com"
	}
	open := cfg.Cloud115.OpenBase
	if open == "" {
		open = "https://proapi.115.com"
	}
	cli := &C115{
		WebBase:  strings.TrimRight(web, "/"),
		OpenBase: strings.TrimRight(open, "/"),
		hc:       &http.Client{Timeout: 25 * time.Second},
	}
	if e := cfg.cookieByName(name); e != nil {
		if e.Type == "115open" {
			cli.Token = strings.TrimSpace(e.Value)
		} else {
			cli.Cookie = strings.TrimRight(strings.TrimSpace(e.Value), ";")
		}
	}
	return cli
}

// tokenRefreshError 携带 115 返回的错误码，用于区分「换凭据」和「稍后重试」
type tokenRefreshError struct {
	Code  int64
	Fatal bool
	Msg   string
}

func (e *tokenRefreshError) Error() string {
	if e.Code != 0 {
		return fmt.Sprintf("%s（code %d）", e.Msg, e.Code)
	}
	return e.Msg
}

// fatalRefreshCodes：这些码说明 refresh_token 本身不可用，重试没有意义
var fatalRefreshCodes = map[int64]bool{
	// 40140114 = refresh_token 格式错误（用户粘贴错/被截断），重试没有意义
	40140114: true,
	40140115: true,
	40140116: true,
	40140119: true,
	40140120: true,
}

// refreshOpenToken 用 refresh_token 换 access_token。
// 返回 新的 access_token / 轮换后的 refresh_token / 有效期秒数。
func refreshOpenToken(refresh string) (string, string, int, error) {
	form := url.Values{}
	form.Set("refresh_token", refresh)
	req, _ := http.NewRequest("POST",
		"https://passportapi.115.com/open/refreshToken", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", defaultUAOpen)

	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return "", "", 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	var out struct {
		State int   `json:"state"`
		Code  int64 `json:"code"`
		Errno int64 `json:"errno"`
		Data  struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
			ExpiresIn    int    `json:"expires_in"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", "", 0, fmt.Errorf("解析失败: %s", truncate(string(raw), 160))
	}
	if out.State != 1 || out.Data.AccessToken == "" {
		code := out.Code
		if code == 0 {
			code = out.Errno
		}
		return "", "", 0, &tokenRefreshError{
			Code:  code,
			Fatal: fatalRefreshCodes[code],
			Msg:   truncate(string(raw), 160),
		}
	}
	exp := out.Data.ExpiresIn
	if exp <= 0 {
		exp = 7200
	}
	return out.Data.AccessToken, out.Data.RefreshToken, exp, nil
}

// isOpenAuthErr 判断是不是 access_token 被 115 判定无效
func isOpenAuthErr(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "40140126") ||
		strings.Contains(s, "40140125") ||
		(strings.Contains(s, "access_token") &&
			(strings.Contains(s, "校验失败") || strings.Contains(s, "无效")))
}

// forceRefreshOpenToken 忽略缓存强制刷新一次，并写回轮换后的 refresh_token
func (a *App) forceRefreshOpenToken(want string) string {
	a.mu.Lock()
	var name, val string
	for _, e := range a.cfg.Cookies {
		if e.Type != "115open" || strings.TrimSpace(e.Value) == "" {
			continue
		}
		if want != "" && e.Name != want {
			continue
		}
		name, val = e.Name, strings.TrimSpace(e.Value)
		break
	}
	a.mu.Unlock()
	if name == "" {
		return ""
	}
	at, rt, exp, err := refreshOpenToken(val)
	if err != nil {
		a.mu.Lock()
		// 缓存的 access_token 已被 115 提前吊销：清掉，避免后续一直拿它去请求
		a.cfg.Open.AccessToken = ""
		a.cfg.Open.ExpireAt = 0
		if te, ok := err.(*tokenRefreshError); ok && te.Fatal {
			a.cfg.Open.Invalid = true
		}
		_ = saveConfig(a.cfgPath, a.cfg)
		a.mu.Unlock()
		a.logf("[AUTH] 强刷失败，已清空失效缓存｜%v", err)
		return ""
	}
	a.mu.Lock()
	a.cfg.Open.AccessToken = at
	a.cfg.Open.ExpireAt = time.Now().Unix() + int64(exp)
	a.cfg.Open.Invalid = false
	if rt != "" {
		if e := a.cfg.cookieByName(name); e != nil {
			e.Value = rt
		}
	}
	_ = saveConfig(a.cfgPath, a.cfg)
	a.lastTokenRefresh = time.Now()
	a.mu.Unlock()
	a.logf("[AUTH] 已强制刷新开放平台 token")
	return at
}

// ensureOpenToken 确保手上有一个可用的 access_token：
// 缓存没过期就用缓存，否则用凭据里的 refresh_token 换一个新的并写回配置。
func (a *App) ensureOpenToken(want string) string {
	a.mu.RLock()
	var name, val string
	for _, e := range a.cfg.Cookies {
		if e.Type != "115open" || strings.TrimSpace(e.Value) == "" {
			continue
		}
		if want != "" && e.Name != want {
			continue
		}
		name, val = e.Name, strings.TrimSpace(e.Value)
		break
	}
	cached, expAt := a.cfg.Open.AccessToken, a.cfg.Open.ExpireAt
	invalid := a.cfg.Open.Invalid
	a.mu.RUnlock()

	// 已经被判定失效：不再自动重试，避免每��请求都去打 115
	if invalid {
		return ""
	}

	if name == "" {
		return ""
	}
	// 没有缓存时也遵守最小刷新间隔，避免把 115 的频控越踩越深
	if cached == "" && time.Since(a.lastTokenRefresh) < tokenRefreshMinGap {
		return ""
	}
	// 剩余有效期 > 15 分钟直接用缓存；否则提前刷新。
	// 但两次刷新至少间隔 5 分钟，防止抖动。
	if cached != "" {
		remain := expAt - time.Now().Unix()
		if remain > tokenRefreshAhead {
			return cached
		}
		if remain > 0 && time.Since(a.lastTokenRefresh) < tokenRefreshMinGap {
			return cached
		}
	}

	at, rt, exp, err := refreshOpenToken(val)
	if err != nil {
		// 失败也记一次时间，避免连环重试把 115 的「刷新过于频繁」越踩越深
		a.mu.Lock()
		a.lastTokenRefresh = time.Now()
		a.mu.Unlock()

		// 致命错误：凭据本身废了，标记失效并停止重试
		if te, ok := err.(*tokenRefreshError); ok && te.Fatal {
			a.mu.Lock()
			a.cfg.Open.Invalid = true
			_ = saveConfig(a.cfgPath, a.cfg)
			a.mu.Unlock()
			a.logf("[AUTH] 凭据已失效 停止自动重试｜%v｜请在「网盘凭据」里更新 refresh_token", err)
			return ""
		}

		// 可重试错误（网络抖动 / 40140117 刷新过于频繁）：
		// 缓存里的 access_token 只要还没过期就继续用，别把 refresh_token 当 access_token 使。
		if cached != "" && time.Now().Unix() < expAt {
			a.logf("[AUTH] 续期失败 继续用当前 token｜剩余 %d 秒｜%v", expAt-time.Now().Unix(), err)
			return cached
		}

		// 连缓存都没有：不要把 refresh_token 当 access_token 用，直接返回空
		a.logf("[AUTH] 续期失败 无可用 access_token｜%v", err)
		return ""
	}

	a.mu.Lock()
	a.cfg.Open.AccessToken = at
	a.cfg.Open.ExpireAt = time.Now().Unix() + int64(exp)
	a.cfg.Open.Invalid = false
	if rt != "" {
		if e := a.cfg.cookieByName(name); e != nil {
			e.Value = rt // refresh_token 会轮换，必须存新的
		}
	}
	_ = saveConfig(a.cfgPath, a.cfg)
	a.mu.Unlock()

	a.mu.Lock()
	a.lastTokenRefresh = time.Now()
	a.mu.Unlock()

	a.logf("[AUTH] token 已续期｜有效期 %d 分钟", exp/60)
	return at
}

// playbackClient 取播放用客户端。
// 播放只能走开放平台接口：网页 cookie 过不了 115 CDN 的会话校验（403 no cookie value）。
// 所以这里固定挑第一条已填写的 115open 凭据，不需要用户选择。
func playbackClient(cfg *Config) *C115 {
	for _, e := range cfg.Cookies {
		if e.Type == "115open" && strings.TrimSpace(e.Value) != "" {
			return newC115ByName(cfg, e.Name)
		}
	}
	return newC115ByName(cfg, "")
}

// userAgent 取本次请求应使用的 UA。
// 直链的签名和 UA 绑定：取链接和取流必须用同一个 UA，否则 403 invalid signature。
func (c *C115) userAgent() string {
	if c.UA != "" {
		return c.UA
	}
	if c.Token != "" {
		return defaultUAOpen
	}
	return defaultUA
}

func (c *C115) do(req *http.Request) ([]byte, error) {
	req.Header.Set("User-Agent", c.userAgent())
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Referer", "https://115.com/")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	} else {
		req.Header.Set("Cookie", c.Cookie)
	}
	return c.doRaw(req)
}

func (c *C115) doRaw(req *http.Request) ([]byte, error) {
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(b), 200))
	}
	return b, nil
}

// ready 检查是否已登录。115 对完全不带 Cookie 头的请求会返回 405，
// 所以在发请求前先拦一下，给用户一句能看懂的话。
func (c *C115) ready() error {
	if c.Token == "" && c.Cookie == "" {
		return errors.New("尚未登录：请先在「登录凭据」里扫码或粘贴 cookie")
	}
	return nil
}

func (c *C115) listDir(cid string) ([]Item, error) {
	if err := c.ready(); err != nil {
		return nil, err
	}
	var out []Item
	offset := 0
	for page := 0; page < 2000; page++ {
		var u string
		if c.Token != "" {
			u = fmt.Sprintf("%s/open/ufile/files?cid=%s&limit=1000&offset=%d", c.OpenBase, cid, offset)
		} else {
			q := url.Values{}
			q.Set("aid", "1")
			q.Set("cid", cid)
			q.Set("o", "user_ptime")
			q.Set("asc", "0")
			q.Set("offset", strconv.Itoa(offset))
			q.Set("show_dir", "1")
			q.Set("limit", "1000")
			q.Set("snap", "0")
			q.Set("natsort", "1")
			q.Set("record_open_time", "1")
			q.Set("format", "json")
			u = c.WebBase + "/files?" + q.Encode()
		}
		req, _ := http.NewRequest("GET", u, nil)
		b, err := c.do(req)
		if err != nil {
			// 带上接口名与 cid，排障时才知道是哪一步、哪个目录失败
			return nil, fmt.Errorf("列目录失败（cid=%s, offset=%d, token=%v）: %w", cid, offset, c.Token != "", err)
		}
		var resp struct {
			State *bool  `json:"state"`
			Count int    `json:"count"`
			Data  []Item `json:"data"`
		}
		if err := json.Unmarshal(b, &resp); err != nil {
			return nil, fmt.Errorf("解析目录失败: %s", truncate(string(b), 200))
		}
		if resp.State != nil && !*resp.State && len(resp.Data) == 0 {
			return nil, fmt.Errorf("115 返回失败: %s", truncate(string(b), 200))
		}
		out = append(out, resp.Data...)
		offset += len(resp.Data)
		if len(resp.Data) == 0 || offset >= resp.Count {
			break
		}
	}
	return out, nil
}

func (c *C115) downloadURL(pc string) (string, error) {
	if err := c.ready(); err != nil {
		return "", err
	}
	var raw []byte
	var err error
	if c.Token != "" {
		// 开放平台这个接口只认表单，JSON 会报「提取码不能为空」
		form := url.Values{}
		form.Set("pick_code", pc)
		req, _ := http.NewRequest("POST", c.OpenBase+"/open/ufile/downurl", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		raw, err = c.do(req)
	} else {
		req, _ := http.NewRequest("GET", c.WebBase+"/files/download?pickcode="+url.QueryEscape(pc), nil)
		raw, err = c.do(req)
	}
	if err != nil {
		return "", err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", fmt.Errorf("解析直链失败: %s", truncate(string(raw), 200))
	}
	if s, ok := m["file_url"].(string); ok && s != "" {
		return s, nil
	}
	// 115 网页接口对大文件有限制，返回的是看不懂的 JSON，这里翻译一下
	if code, ok := m["msg_code"].(float64); ok && int(code) == 50028 {
		return "", errors.New("文件超过 115 网页接口的单文件大小上限，播不了。" +
			"改用开放平台 access_token，或换成体积更小的资源（1080p 通常在限额内）")
	}
	if d, ok := m["data"].(map[string]any); ok {
		if s, ok := d["url"].(string); ok && s != "" {
			return s, nil
		}
		for _, v := range d {
			mm, ok := v.(map[string]any)
			if !ok {
				continue
			}
			// 开放平台返回结构：data.<文件ID>.url = { "url": "https://…" }
			if u, ok := mm["url"].(map[string]any); ok {
				if s, ok := u["url"].(string); ok && s != "" {
					return s, nil
				}
			}
			if s, ok := mm["url"].(string); ok && s != "" {
				return s, nil
			}
		}
	}
	return "", fmt.Errorf("115 未返回直链: %s", truncate(string(raw), 200))
}
