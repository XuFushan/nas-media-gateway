package main

// 网盘扫码登录
//
// 115 的扫码流程（三步）：
//   GET  https://qrcodeapi.115.com/api/1.0/web/1.0/token
//        -> {uid, time, sign, qrcode:"https://115.com/scan/dg-<uid>"}
//   GET  https://qrcodeapi.115.com/get/status/?uid=&time=&sign=
//        -> 长轮询，扫码后返回 {data:{status:2}}
//   POST https://passportapi.115.com/app/1.0/<app>/1.0/login/qrcode/
//        -> {data:{cookie:{UID,CID,SEID,KID}}}，到这一步才真正绑定设备
//
// 注意：二维码必须从 web 端点取。115 只对少数端口签发二维码内容，
// linux / mac / windows 这些已下架的桌面端连 qrcode 字段都不返回；
// 把空字符串交给编码器会生成一张扫不出任何内容的空码。
// 选中的「登录端」只影响第三步的 app 参数，不影响二维码本身。

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"rsc.io/qr"
)

const qrUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
	"(KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"

// qrTokenURL 二维码签发端点。固定用 web：115 只对少数端口返回 qrcode 字段，
// 桌面端（linux/mac/windows）已下架，连二维码内容都不给。
// 另有一条官方图片接口 api/1.0/{client}/1.0/qrcode?uid= 能给任意客户端出图
// （内容为 https://yun.115.com/scan/dg-<uid>），但本地渲染已实测可扫，
// 少一次请求，所以这里仍用 token 返回的内容自己画。
const qrTokenURL = "https://qrcodeapi.115.com/api/1.0/web/1.0/token"

// 115 支持的设备绑定类型（对应 POST /app/1.0/{app}/1.0/login/qrcode/ 的 app 参数）。
// 实测可绑定：web / ios / qios / 115ios / android / qandroid / ipad / tv / alipaymini。
// qios 绑定后在 115「登录设备」里显示为「115生活_苹果端」，115ios 显示为「115_苹果端」。
var qrApps = map[string]bool{
	"web": true, "ios": true, "qios": true, "115ios": true,
	"android": true, "qandroid": true, "ipad": true,
	"tv": true, "alipaymini": true,
}

// qrDeprecated 115 已下架的桌面客户端。发码接口不返回二维码内容，
// 换 cookie 时 115 直接回「登录失败，系统已下架！」（linux 已实测）。
// 直接给出原因，不静默回退成网页端，免得用户以为自己绑定了目标设备。
var qrDeprecated = map[string]string{
	"linux":   "115 已下架 Linux 客户端，无法绑定该设备",
	"windows": "115 已下架 Windows 客户端，无法绑定该设备",
	"mac":     "115 已下架 macOS 客户端，无法绑定该设备",
}

type qrSession struct {
	UID        string
	Time       string
	Sign       string
	Client     string
	Name       string // 写入哪一条凭据，空则自动新建
	Expire     time.Time
	LastStatus int

	// 115 的 token 接口会下发 acw_tc（阿里 WAF 反爬 cookie），
	// 换 cookie 时如果一点会话 cookie 都不带，容易被判成"IP 登录异常"。
	// 这里按 host 保存整条扫码会话里收到的 Set-Cookie，后续请求原样回传。
	mu      sync.Mutex
	cookies map[string]map[string]string // host -> name -> value
}

// addRespCookies 记录一次响应里下发的 cookie
func (s *qrSession) addRespCookies(u *url.URL, resp *http.Response) {
	if u == nil || resp == nil {
		return
	}
	cs := resp.Cookies()
	if len(cs) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cookies == nil {
		s.cookies = map[string]map[string]string{}
	}
	m := s.cookies[u.Host]
	if m == nil {
		m = map[string]string{}
		s.cookies[u.Host] = m
	}
	for _, c := range cs {
		m[c.Name] = c.Value
	}
}

// cookieHeader 生成发给某个 host 的 Cookie 头
func (s *qrSession) cookieHeader(u *url.URL) string {
	if u == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.cookies[u.Host]
	if len(m) == 0 {
		return ""
	}
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(m))
	for _, k := range names {
		parts = append(parts, k+"="+m[k])
	}
	return strings.Join(parts, "; ")
}

// sessionCookies 把整条会话收到的 cookie（不含凭据本体）拼成 "a=1; b=2"。
// 同名 cookie 可能出现在多个 host 上，这里只取第一个，避免拼出重复键。
func (s *qrSession) sessionCookies(skip map[string]bool) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[string]bool{}
	names := make([]string, 0, len(s.cookies))
	for _, m := range s.cookies {
		for k := range m {
			if skip[k] || seen[k] {
				continue
			}
			seen[k] = true
			names = append(names, k)
		}
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, k := range names {
		for _, m := range s.cookies {
			if v, ok := m[k]; ok && v != "" {
				parts = append(parts, k+"="+v)
				break
			}
		}
	}
	return strings.Join(parts, "; ")
}

var (
	qrMu       sync.Mutex
	qrSessions = map[string]*qrSession{}
)

func validClient(c string) string {
	if qrApps[c] {
		return c
	}
	return "web"
}

// fetchQRResult 扫码确认后，用 uid 换取 cookie，并在这里绑定设备类型
func (a *App) fetchQRResult(sess *qrSession) (string, error) {
	form := url.Values{}
	form.Set("app", sess.Client)
	form.Set("account", sess.UID)

	api := fmt.Sprintf("https://passportapi.115.com/app/1.0/%s/1.0/login/qrcode/", sess.Client)
	apiURL, _ := url.Parse(api)
	req, _ := http.NewRequest("POST", api, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", qrUA)
	req.Header.Set("Referer", "https://115.com/")
	if apiURL != nil {
		if h := sess.cookieHeader(apiURL); h != "" {
			req.Header.Set("Cookie", h)
		}
	}

	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if apiURL != nil {
		sess.addRespCookies(apiURL, resp)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	var out struct {
		State int    `json:"state"`
		Error string `json:"error"`
		Errno int    `json:"errno"`
		Data  struct {
			Cookie json.RawMessage `json:"cookie"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("解析失败: %s", truncate(string(body), 200))
	}
	if cookie := composeCookie(out.Data.Cookie); cookie != "" {
		// 把会话里收到的 acw_tc / USERSESSIONID 等一起存进凭据，
		// 与浏览器、其它工具保存的 cookie 形态保持一致。
		have := map[string]bool{}
		for _, part := range strings.Split(cookie, ";") {
			if k, _, ok := strings.Cut(strings.TrimSpace(part), "="); ok {
				have[k] = true
			}
		}
		if extra := sess.sessionCookies(have); extra != "" {
			cookie += "; " + extra
		}
		return cookie, nil
	}
	// 失败时把「我们发了什么 cookie / 115 回了什么 cookie」记下来，
	// 排查 IP登录异常(errno 40101004) 这类风控时不用猜。
	gotNames := make([]string, 0, 4)
	for _, c := range resp.Cookies() {
		gotNames = append(gotNames, c.Name)
	}
	sentNames := ""
	if apiURL != nil {
		sentNames = cookieNames(sess.cookieHeader(apiURL))
	}
	a.logf("[ERR] 换 cookie 被拒｜app=%s｜errno=%d｜HTTP=%d｜发送cookie=[%s]｜响应SetCookie=[%s]",
		sess.Client, out.Errno, resp.StatusCode, sentNames, strings.Join(gotNames, ","))
	// 115 拒绝时会给出明确原因，例如「登录失败，系统已下架！」，
	// 原样带回前端，不要只说「换取失败」。
	if out.Error != "" {
		return "", fmt.Errorf("%s（errno %d）", out.Error, out.Errno)
	}
	return "", fmt.Errorf("115 未返回 cookie（state=%d）: %s", out.State, truncate(string(body), 220))
}

// cookieNames 只取 "名=值; 名=值" 里的名，用于日志（不打印敏感值）
func cookieNames(header string) string {
	if strings.TrimSpace(header) == "" {
		return ""
	}
	names := make([]string, 0, 4)
	for _, part := range strings.Split(header, ";") {
		if k, _, ok := strings.Cut(strings.TrimSpace(part), "="); ok && k != "" {
			names = append(names, k)
		}
	}
	return strings.Join(names, ",")
}

// qrPNG 把二维码渲染成 PNG：4 格静区 + 整数倍放大。
// rsc.io/qr 自带的 Code.PNG() 没有静区（白边），模块又只放大约 8 倍，
// 面板里显示到 200px 左右时每个模块只有 4 像素，手机不容易扫出来。
func qrPNG(code *qr.Code) []byte {
	const (
		scale  = 10 // 每个模块 10 像素
		border = 4  // 静区格数，QR 规范要求 4
	)
	size := (code.Size + border*2) * scale
	img := image.NewGray(image.Rect(0, 0, size, size))
	for i := range img.Pix {
		img.Pix[i] = 0xff // 默认全白
	}
	for y := 0; y < code.Size; y++ {
		for x := 0; x < code.Size; x++ {
			if !code.Black(x, y) {
				continue
			}
			for dy := 0; dy < scale; dy++ {
				row := img.Pix[((y+border)*scale+dy)*img.Stride:]
				for dx := 0; dx < scale; dx++ {
					row[(x+border)*scale+dx] = 0
				}
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return code.PNG() // 理论上不会走到，兜底用库自带输出
	}
	return buf.Bytes()
}

// handleQRStart 生成二维码
func (a *App) handleQRStart(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.URL.Query().Get("client"))
	if msg, bad := qrDeprecated[raw]; bad {
		writeJSON(w, map[string]any{"ok": false, "error": msg})
		return
	}
	client := validClient(raw)

	// 决定写进哪一条凭据
	targetName := strings.TrimSpace(r.URL.Query().Get("name"))
	if targetName == "" {
		used := map[string]bool{}
		for _, e := range a.snapshot().Cookies {
			used[e.Name] = true
		}
		for i := 1; ; i++ {
			n := fmt.Sprintf("Cookie_%d", i)
			if !used[n] {
				targetName = n
				break
			}
		}
	}
	api := qrTokenURL

	req, _ := http.NewRequest("GET", api, nil)
	req.Header.Set("User-Agent", qrUA)
	req.Header.Set("Referer", "https://115.com/")
	resp, err := (&http.Client{Timeout: 12 * time.Second}).Do(req)
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": "请求 115 失败: " + err.Error()})
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	var out struct {
		State int `json:"state"`
		Data  struct {
			UID    string `json:"uid"`
			Time   int64  `json:"time"`
			Sign   string `json:"sign"`
			QRCode string `json:"qrcode"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Data.UID == "" {
		writeJSON(w, map[string]any{"ok": false, "error": "115 返回异常: " + truncate(string(body), 200)})
		return
	}
	// 没有二维码内容时绝不能继续编码：那会生成一张扫不出任何内容的空码，
	// 用户会一直卡在「等待扫码」。
	if out.Data.QRCode == "" {
		writeJSON(w, map[string]any{"ok": false, "error": "115 未返回二维码内容: " + truncate(string(body), 200)})
		return
	}

	code, err := qr.Encode(out.Data.QRCode, qr.M)
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": "二维码生成失败: " + err.Error()})
		return
	}
	png := qrPNG(code)

	sess := &qrSession{
		UID: out.Data.UID, Time: fmt.Sprint(out.Data.Time), Sign: out.Data.Sign,
		Client: client, Name: targetName, Expire: time.Now().Add(5 * time.Minute),
	}
	if u, perr := url.Parse(api); perr == nil {
		sess.addRespCookies(u, resp)
	}

	qrMu.Lock()
	for k, s := range qrSessions {
		if time.Now().After(s.Expire) {
			delete(qrSessions, k)
		}
	}
	qrSessions[out.Data.UID] = sess
	qrMu.Unlock()

	a.logf("[AUTH] 已生成登录二维码｜绑定 %s｜写入 %s", client, targetName)
	writeJSON(w, map[string]any{
		"ok":     true,
		"sid":    out.Data.UID,
		"client": client,
		"name":   targetName,
		"url":    out.Data.QRCode,
		"qr":     "data:image/png;base64," + base64.StdEncoding.EncodeToString(png),
	})
}

// handleQRPoll 轮询扫码状态
func (a *App) handleQRPoll(w http.ResponseWriter, r *http.Request) {
	sid := r.URL.Query().Get("s")
	qrMu.Lock()
	sess := qrSessions[sid]
	qrMu.Unlock()
	if sess == nil {
		writeJSON(w, map[string]any{"status": -1, "msg": "会话已过期，请重新获取二维码"})
		return
	}

	// 115 这个接口是长轮询：没人扫就会一直挂着，所以给它 4 秒就放弃
	api := fmt.Sprintf("%s/get/status/?uid=%s&time=%s&sign=%s&_=%d",
		"https://qrcodeapi.115.com", url.QueryEscape(sess.UID), url.QueryEscape(sess.Time),
		url.QueryEscape(sess.Sign), time.Now().UnixMilli())

	req, _ := http.NewRequest("GET", api, nil)
	req.Header.Set("User-Agent", qrUA)
	req.Header.Set("Referer", "https://115.com/")
	if u, perr := url.Parse(api); perr == nil {
		if h := sess.cookieHeader(u); h != "" {
			req.Header.Set("Cookie", h)
		}
	}
	resp, err := (&http.Client{Timeout: 4 * time.Second}).Do(req)
	if err != nil {
		writeJSON(w, map[string]any{"status": 0, "msg": "等待扫码"})
		return
	}
	defer resp.Body.Close()
	if u, perr := url.Parse(api); perr == nil {
		sess.addRespCookies(u, resp)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if len(body) == 0 {
		writeJSON(w, map[string]any{"status": 0, "msg": "等待扫码"})
		return
	}

	var out struct {
		State int `json:"state"`
		Data  struct {
			Status int             `json:"status"`
			Msg    string          `json:"msg"`
			Cookie json.RawMessage `json:"cookie"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		writeJSON(w, map[string]any{"status": 0, "msg": "等待扫码"})
		return
	}

	switch out.Data.Status {
	case 0:
		writeJSON(w, map[string]any{"status": 0, "msg": "等待扫码"})
	case 1:
		sess.mu.Lock()
		first := sess.LastStatus != 1
		sess.LastStatus = 1
		sess.mu.Unlock()
		if first {
			a.logf("[AUTH] 扫码已扫描 等待确认｜%s", sess.Client)
		}
		writeJSON(w, map[string]any{"status": 1, "msg": "已扫描，请在手机上确认"})
	case 2:
		cookie, err := a.fetchQRResult(sess)
		if err != nil || cookie == "" {
			msg := "登录已确认，但换取 cookie 失败"
			if err != nil {
				msg += ": " + err.Error()
			}
			a.logf("[ERR] 扫码换 cookie 失败｜%s｜%v", sess.Client, err)
			writeJSON(w, map[string]any{"status": -1, "msg": msg})
			return
		}
		qrMu.Lock()
		delete(qrSessions, sid)
		qrMu.Unlock()
		// 写进配置，接口不返回明文
		a.upsertCookie(sess.Name, "115"+sess.Client, sess.Client, cookie)
		a.logf("[AUTH] 扫码登录成功｜%s｜写入 %s｜绑定 %s", sess.Client, sess.Name, sess.Client)
		writeJSON(w, map[string]any{
			"status": 2, "msg": "登录成功", "name": sess.Name, "app": sess.Client,
		})
	default:
		writeJSON(w, map[string]any{"status": -1, "msg": out.Data.Msg})
	}
}

// composeCookie 把 115 返回的 cookie 结构统一成一行字符串
func composeCookie(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	// 情况一：直接是字符串
	var s string
	if json.Unmarshal(raw, &s) == nil && s != "" {
		return s
	}
	// 情况二：是对象 {UID,CID,SEID,KID}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	order := []string{"UID", "CID", "SEID", "KID", "UID2", "CID2"}
	seen := map[string]bool{}
	parts := make([]string, 0, len(order))
	for _, k := range order {
		if v, ok := m[k].(string); ok && v != "" {
			parts = append(parts, k+"="+v)
			seen[k] = true
		}
	}
	for k, v := range m {
		if seen[k] {
			continue
		}
		if sv, ok := v.(string); ok && sv != "" {
			parts = append(parts, k+"="+sv)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += "; "
		}
		out += p
	}
	return out
}
