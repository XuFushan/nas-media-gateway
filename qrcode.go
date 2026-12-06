package main

// 网盘扫码登录
//
// 115 的扫码流程：
//   GET  https://qrcodeapi.115.com/api/1.0/<client>/1.0/token
//        -> {uid, time, sign, qrcode:"https://115.com/scan/dg-<uid>"}
//   GET  https://qrcodeapi.115.com/get/status/?uid=&time=&sign=
//        -> 长轮询，扫码后返回 {data:{status:2, cookie:{UID,CID,SEID,KID}}}
//
// client 取 web / ios / android，各自签发不同终端的 cookie。

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"rsc.io/qr"
)

const qrUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
	"(KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"

// 115 支持的设备绑定类型（对应 POST /app/1.0/{app}/1.0/login/qrcode/ 的 app 参数）
// 说明：wechatmini / qandroid 也是 115 真实注册的代号，但前者必须在微信小程序内扫码，
// 后者用途未公开，界面上不再提供入口。
var qrApps = map[string]bool{
	"web": true, "ios": true, "android": true, "windows": true, "mac": true,
	"linux": true, "tv": true, "ipad": true, "alipaymini": true,
}

type qrSession struct {
	UID        string
	Time       string
	Sign       string
	Client     string
	Name       string // 写入哪一条凭据，空则自动新建
	Expire     time.Time
	LastStatus int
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
	req, _ := http.NewRequest("POST", api, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", qrUA)
	req.Header.Set("Referer", "https://115.com/")

	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	var out struct {
		State int `json:"state"`
		Data  struct {
			Cookie json.RawMessage `json:"cookie"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("解析失败: %s", truncate(string(body), 200))
	}
	cookie := composeCookie(out.Data.Cookie)
	if cookie == "" {
		return "", fmt.Errorf("115 未返回 cookie: %s", truncate(string(body), 220))
	}
	return cookie, nil
}

// handleQRStart 生成二维码
func (a *App) handleQRStart(w http.ResponseWriter, r *http.Request) {
	client := validClient(r.URL.Query().Get("client"))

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
	api := fmt.Sprintf("https://qrcodeapi.115.com/api/1.0/%s/1.0/token", client)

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

	code, err := qr.Encode(out.Data.QRCode, qr.M)
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": "二维码生成失败: " + err.Error()})
		return
	}
	png := code.PNG()

	qrMu.Lock()
	for k, s := range qrSessions {
		if time.Now().After(s.Expire) {
			delete(qrSessions, k)
		}
	}
	qrSessions[out.Data.UID] = &qrSession{
		UID: out.Data.UID, Time: fmt.Sprint(out.Data.Time), Sign: out.Data.Sign,
		Client: client, Name: targetName, Expire: time.Now().Add(5 * time.Minute),
	}
	qrMu.Unlock()

	a.logf("[AUTH] 已生成 %s 端登录二维码｜写入 %s", client, targetName)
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
	resp, err := (&http.Client{Timeout: 4 * time.Second}).Do(req)
	if err != nil {
		writeJSON(w, map[string]any{"status": 0, "msg": "等待扫码"})
		return
	}
	defer resp.Body.Close()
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
		if sess.LastStatus != 1 {
			sess.LastStatus = 1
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
