package main

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------- 登录与封禁
//
// 认证模式三选一，优先级从上到下：
//  1. security.login_user + security.login_pass_hash 都非空 → 独立登录页（方案 B）
//  2. ui.password 非空 → 沿用 BasicAuth
//  3. 都为空 → 不认证（默认值，保证升级后不会把人锁在门外）
//
// 封禁对「需要鉴权的路径」和「POST /login」生效；局域网 IP 永不封禁。
// 参数是产品定义，不做成配置项：5 次失败、封 30 天。

const (
	loginBanThreshold = 5
	loginBanDuration  = 30 * 24 * time.Hour

	// 密码哈希：PBKDF2-HMAC-SHA256，参数取 OWASP 2023 推荐值。
	// 不用 bcrypt 的原因：构建机连不上 Go 模块代理，x/crypto 拉不下来，
	// 而 Go 1.24 标准库自带 crypto/pbkdf2，零依赖就能达到同等强度。
	pbkdf2Iterations = 600000
	pbkdf2SaltLen    = 16
	pbkdf2KeyLen     = 32
	pbkdf2Prefix     = "pbkdf2-sha256"

	sessionCookieName = "ngw_sess"
	sessionSweepEvery = 10 * time.Minute
	minPasswordLen    = 8
)

// ---------------------------------------------------------------- 密码哈希

// hashLoginPassword 生成 "pbkdf2-sha256$迭代次数$盐$哈希" 形式的存储串
func hashLoginPassword(pw string) (string, error) {
	salt := make([]byte, pbkdf2SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, pw, salt, pbkdf2Iterations, pbkdf2KeyLen)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s$%d$%s$%s", pbkdf2Prefix, pbkdf2Iterations,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key)), nil
}

// verifyLoginPassword 校验密码。格式不对一律判失败，不 panic。
func verifyLoginPassword(stored, pw string) bool {
	parts := strings.Split(stored, "$")
	if len(parts) != 4 || parts[0] != pbkdf2Prefix {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter < 1000 || iter > 5000000 {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil || len(salt) < 8 || len(salt) > 64 {
		return false
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil || len(want) < 16 {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, pw, salt, iter, len(want))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

// ---------------------------------------------------------------- 会话

type sessionEntry struct {
	user    string
	expires time.Time
}

type sessionStore struct {
	mu sync.Mutex
	m  map[string]sessionEntry
}

func newSessionStore() *sessionStore {
	return &sessionStore{m: map[string]sessionEntry{}}
}

func (s *sessionStore) create(user string, ttl time.Duration, now time.Time) (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(buf)
	s.mu.Lock()
	s.m[tok] = sessionEntry{user: user, expires: now.Add(ttl)}
	s.mu.Unlock()
	return tok, nil
}

func (s *sessionStore) user(tok string, now time.Time) (string, bool) {
	if tok == "" {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.m[tok]
	if !ok {
		return "", false
	}
	if !now.Before(e.expires) {
		delete(s.m, tok)
		return "", false
	}
	return e.user, true
}

func (s *sessionStore) drop(tok string) {
	if tok == "" {
		return
	}
	s.mu.Lock()
	delete(s.m, tok)
	s.mu.Unlock()
}

// dropAllExcept 改密码后让其它设备的会话失效，当前这台保留
func (s *sessionStore) dropAllExcept(keep string) {
	s.mu.Lock()
	for tok := range s.m {
		if tok != keep {
			delete(s.m, tok)
		}
	}
	s.mu.Unlock()
}

func (s *sessionStore) sweep(now time.Time) {
	s.mu.Lock()
	for tok, e := range s.m {
		if !now.Before(e.expires) {
			delete(s.m, tok)
		}
	}
	s.mu.Unlock()
}

func (s *sessionStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.m)
}

func (s *sessionStore) startSweeper(stop <-chan struct{}) {
	t := time.NewTicker(sessionSweepEvery)
	go func() {
		defer t.Stop()
		for {
			select {
			case <-t.C:
				s.sweep(time.Now())
			case <-stop:
				return
			}
		}
	}()
}

// ---------------------------------------------------------------- 配置判定

// loginEnabled 登录页是否启用：账号与密码哈希必须同时存在
func loginEnabled(cfg *Config) bool {
	return cfg != nil && cfg.Security.LoginUser != "" && cfg.Security.LoginPassHash != ""
}

// sessionTTL 会话有效期（天 → Duration），默认 7 天
func (a *App) sessionTTL(cfg *Config) time.Duration {
	d := 7
	if cfg != nil && cfg.Security.SessionDays > 0 {
		d = cfg.Security.SessionDays
	}
	return time.Duration(d) * 24 * time.Hour
}

func (a *App) sessionUser(tok string, now time.Time) (string, bool) {
	if tok == "" || a.sess == nil {
		return "", false
	}
	return a.sess.user(tok, now)
}

// clientIP 取真实客户端 IP，是否信任代理头由配置决定
func (a *App) clientIP(cfg *Config, r *http.Request) string {
	return clientIPForBan(r, cfg != nil && cfg.Security.TrustProxy)
}

func sessionToken(r *http.Request) string {
	c, err := r.Cookie(sessionCookieName)
	if err != nil {
		return ""
	}
	return c.Value
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, tok string, ttl time.Duration, now time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    tok,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Expires:  now.Add(ttl),
		MaxAge:   int(ttl / time.Second),
		// 公网走 http 时不能加 Secure，否则浏览器根本不会回传 Cookie
		Secure: r.TLS != nil,
	})
}

// safeNext 只允许站内路径，挡掉开放重定向
func safeNext(s string) string {
	if s == "" || !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") {
		return "/"
	}
	if strings.HasPrefix(s, "/login") || strings.HasPrefix(s, "/logout") {
		return "/"
	}
	return s
}

// ---------------------------------------------------------------- 放行名单

// isPublicPath 不需要登录的路径。
// /health 必须放行：容器 HEALTHCHECK 每 30 秒调一次，拦了会导致反复重启。
// /play/ 靠 token / 签名自保护，播放器不带 Cookie；
// /localplayer.js 是播放器脚本，同理。
func isPublicPath(p string) bool {
	switch p {
	case "/health", "/login", "/favicon.svg", "/localplayer.js":
		return true
	}
	if strings.HasPrefix(p, "/play/") || strings.HasPrefix(p, "/p/") ||
		strings.HasPrefix(p, "/api/strm/") {
		return true
	}
	return false
}

// ---------------------------------------------------------------- 中间件

// authGuard 统一鉴权：放行名单 → 封禁 → 会话 / BasicAuth
func (a *App) authGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := a.snapshot()
		if isPublicPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		now := time.Now()
		ip := a.clientIP(cfg, r)
		if a.bans != nil && !isLAN(ip) {
			if banned, remain := a.bans.Banned(ip, now); banned {
				// 封禁期被拒也记一笔（同一 IP 10 分钟最多一条，避免被刷屏）
				if a.shouldLogPlay("ban", r.URL.Path, ip, 10*time.Minute) {
					a.logf("[AUTH] 封禁中拒绝访问｜%s｜剩余 %d 天｜%s", ipLabel(ip), remain/(24*3600), r.URL.Path)
				}
				a.writeBlocked(w, r, remain)
				return
			}
		}
		if loginEnabled(cfg) {
			if _, ok := a.sessionUser(sessionToken(r), now); ok {
				next.ServeHTTP(w, r)
				return
			}
			a.redirectToLogin(w, r)
			return
		}
		// 没有登录页时保留老的 BasicAuth，行为与之前一致
		if cfg.UI.Password != "" {
			_, pw, ok := r.BasicAuth()
			if !ok || subtle.ConstantTimeCompare([]byte(pw), []byte(cfg.UI.Password)) != 1 {
				w.Header().Set("WWW-Authenticate", `Basic realm="nas gateway"`)
				http.Error(w, "auth required", http.StatusUnauthorized)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (a *App) redirectToLogin(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"ok":false,"error":"unauthorized"}`)
		return
	}
	http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
}

func (a *App) writeBlocked(w http.ResponseWriter, r *http.Request, remain int64) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, `{"ok":false,"error":"banned","remain_sec":%d}`, remain)
		return
	}
	until := time.Now().Add(time.Duration(remain) * time.Second).Format("2006-01-02 15:04:05")
	a.writeLoginPage(w, http.StatusForbidden, loginPageData{Banned: true, BanUntil: until, Next: "/"})
}

// ---------------------------------------------------------------- 登录页

type loginPageData struct {
	User     string
	Msg      string
	Next     string
	Banned   bool
	BanUntil string
}

var (
	loginPageOnce sync.Once
	loginPageRaw  string
)

func loginPageTemplate() string {
	loginPageOnce.Do(func() {
		b, err := webFS.ReadFile("web/login.html")
		if err != nil {
			loginPageRaw = "<!doctype html><meta charset=\"utf-8\"><h1>登录页缺失</h1>"
			return
		}
		loginPageRaw = string(b)
	})
	return loginPageRaw
}

func renderLoginPage(d loginPageData) string {
	msg, cls := d.Msg, "msg"
	if d.Banned {
		msg = "你的 IP 已被封禁至 " + d.BanUntil + "，期间无法登录。"
		cls = "msg err"
	}
	if msg != "" && !d.Banned {
		cls = "msg err"
	}
	next := safeNext(d.Next)
	repl := strings.NewReplacer(
		"{{MSG}}", html.EscapeString(msg),
		"{{MSG_CLASS}}", cls,
		"{{USER}}", html.EscapeString(d.User),
		"{{NEXT}}", html.EscapeString(next),
	)
	return repl.Replace(loginPageTemplate())
}

func (a *App) writeLoginPage(w http.ResponseWriter, status int, d loginPageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	fmt.Fprint(w, renderLoginPage(d))
}

// handleLogin 登录页与登录提交
func (a *App) handleLogin(w http.ResponseWriter, r *http.Request) {
	cfg := a.snapshot()
	now := time.Now()

	if !loginEnabled(cfg) {
		// 登录未启用：回首页，保持老行为（不会出现死循环登录页）
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}

	ip := a.clientIP(cfg, r)
	if a.bans != nil && !isLAN(ip) {
		if banned, remain := a.bans.Banned(ip, now); banned {
			a.writeBlocked(w, r, remain)
			return
		}
	}

	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if _, ok := a.sessionUser(sessionToken(r), now); ok {
			http.Redirect(w, r, safeNext(r.URL.Query().Get("next")), http.StatusFound)
			return
		}
		a.writeLoginPage(w, http.StatusOK, loginPageData{
			Next: safeNext(r.URL.Query().Get("next")),
		})
	case http.MethodPost:
		a.handleLoginPost(w, r, cfg, ip, now)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (a *App) handleLoginPost(w http.ResponseWriter, r *http.Request, cfg *Config, ip string, now time.Time) {
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	user := strings.TrimSpace(r.FormValue("user"))
	pass := r.FormValue("pass")
	next := safeNext(r.FormValue("next"))

	// 用户名不存在与密码错误给同一句反馈，避免探测账号是否存在
	ok := user != "" && subtle.ConstantTimeCompare([]byte(user), []byte(cfg.Security.LoginUser)) == 1 &&
		verifyLoginPassword(cfg.Security.LoginPassHash, pass)

	if ok {
		if a.bans != nil {
			a.bans.Succeed(ip)
		}
		if a.sess == nil {
			a.sess = newSessionStore()
		}
		ttl := a.sessionTTL(cfg)
		tok, err := a.sess.create(user, ttl, now)
		if err != nil {
			http.Error(w, "创建会话失败", http.StatusInternalServerError)
			return
		}
		setSessionCookie(w, r, tok, ttl, now)
		a.logf("[AUTH] 登录成功（%s）", ipLabel(ip))
		http.Redirect(w, r, next, http.StatusFound)
		return
	}

	// 失败：计数。局域网地址永不封禁，只提示。
	prev := 0
	justBanned := false
	remainTry := loginBanThreshold
	if a.bans != nil {
		if isLAN(ip) {
			justBanned = false
			a.logf("[AUTH] 登录失败｜账号 %q｜%s｜内网地址，不封禁", user, ipLabel(ip))
		} else {
			prev = a.bans.failures(ip)
			justBanned = a.bans.Fail(ip, loginBanThreshold, loginBanDuration, "登录失败", now)
			if justBanned {
				a.bans.save()
				a.logf("[AUTH] 连续 %d 次登录失败，已封禁 %s 30 天｜账号 %q", loginBanThreshold, ipLabel(ip), user)
			} else {
				remainTry = loginBanThreshold - a.bans.failures(ip)
				if remainTry < 1 {
					remainTry = 1
				}
				a.logf("[AUTH] 登录失败｜账号 %q｜%s｜第 %d 次，剩余 %d 次", user, ipLabel(ip), prev+1, remainTry)
			}
		}
	}

	d := loginPageData{User: user, Next: next}
	status := http.StatusUnauthorized
	switch {
	case justBanned:
		d.Banned = true
		d.BanUntil = now.Add(loginBanDuration).Format("2006-01-02 15:04:05")
		status = http.StatusForbidden
	case isLAN(ip):
		d.Msg = "账号或密码错误（局域网地址不会被封禁）"
	default:
		d.Msg = fmt.Sprintf("账号或密码错误，还可尝试 %d 次", remainTry)
	}
	a.writeLoginPage(w, status, d)
}

// handleLogout 退出登录：只接受 POST，避免跨站 GET 注销
func (a *App) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if a.sess != nil {
		a.sess.drop(sessionToken(r))
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: "", Path: "/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: -1,
	})
	a.logf("[AUTH] 已退出登录")
	http.Redirect(w, r, "/login", http.StatusFound)
}

// ---------------------------------------------------------------- 安全页接口

func (a *App) handleBanList(w http.ResponseWriter, r *http.Request) {
	if a.bans == nil {
		writeJSON(w, map[string]any{"ok": true, "bans": []any{}})
		return
	}
	writeJSON(w, map[string]any{"ok": true, "bans": a.bans.List(time.Now())})
}

func (a *App) handleUnban(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var in struct {
		IP string `json:"ip"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&in); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	ip := strings.TrimSpace(in.IP)
	if net.ParseIP(ip) == nil {
		http.Error(w, "bad ip", http.StatusBadRequest)
		return
	}
	if a.bans == nil || !a.bans.Unban(ip) {
		http.Error(w, "no such ip", http.StatusNotFound)
		return
	}
	a.bans.save()
	a.logf("[AUTH] 手动解封 %s", ip)
	writeJSON(w, map[string]any{"ok": true})
}

// ipLabel 日志里的 IP：取不到时给一句可读的兜底
func ipLabel(ip string) string {
	if ip == "" {
		return "未知来源"
	}
	return ip
}
