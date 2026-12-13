package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ---------------------------------------------------------------- 配置

// ScheduleSpec 定时生成配置
type ScheduleSpec struct {
	// daily：每天 At；weekly：每周 Weekday 的 At；interval：每隔 EveryHours 小时
	Mode       string   `json:"mode"`
	At         string   `json:"at"`
	Weekday    int      `json:"weekday"` // 1=周一 … 7=周日
	EveryHours int      `json:"every_hours"`
	Times      []string `json:"times,omitempty"` // 兼容旧的 times 数组
}

// EmbyServer 一台媒体服务器
type EmbyServer struct {
	Name    string `json:"name"`
	URL     string `json:"url"`
	APIKey  string `json:"api_key"`
	Enabled bool   `json:"enabled"`
	// StrmPrefix 是 Emby 那边看到的 strm 目录前缀，比如 /mnt/strm
	StrmPrefix string `json:"strm_prefix"`
	// ProxyPort 这台服务器专用反代端口；0 = 使用全局 emby_proxy.port
	ProxyPort int `json:"proxy_port,omitempty"`
}

// CookieEntry 一条网盘凭据。Value 只存在于配置文件里，任何 API 都不会返回它。
type CookieEntry struct {
	Name   string `json:"name"`   // Cookie_1 / Cookie_2 …
	Type   string `json:"type"`   // 115web | 115ios | 115android | 115open
	Client string `json:"client"` // web | ios | android | open
	Value  string `json:"value"`  // cookie 串，或开放平台 access_token
}

type Config struct {
	// 网盘类型，目前只实现 115，后续可扩 123 / aliyun
	Provider string `json:"provider"`

	Cookies      []CookieEntry `json:"cookies"`
	ActiveCookie string        `json:"active_cookie"` // 生成 strm 用（列目录）

	Cloud115 struct {
		Cookie      string `json:"cookie"`
		AccessToken string `json:"access_token"`
		WebBase     string `json:"web_base"`
		OpenBase    string `json:"open_base"`
	} `json:"cloud115"`
	// 支持多台 Emby / 媒体服务器
	Emby struct {
		Servers []EmbyServer `json:"servers"`
		// AllowTranscode 是否允许 Emby 转码。默认 false —— 本程序的定位就是
		// 「播放设备直连网盘放原画质」，转码会把 CPU 压力全压在 NAS 上。
		// 只有显式写 true 才放行转码。
		AllowTranscode bool `json:"allow_transcode"`
		// ForceDirect 兼容旧配置：为 true 时等价于禁止转码
		ForceDirect bool `json:"force_direct_play"`
		// 兼容旧配置
		URL    string `json:"url,omitempty"`
		APIKey string `json:"api_key,omitempty"`
	} `json:"emby"`
	// EmbyProxy 播放反代：客户端访问本端口，strm 类播放请求直接 302 到网关地址，
	// 其余请求原样转发给 Emby。
	EmbyProxy struct {
		Enabled    bool   `json:"enabled"`
		Port       int    `json:"port"`
		EmbyURL    string `json:"emby_url"`
		APIKey     string `json:"api_key"`     // 可选；没配就用客户端请求自带的 token
		StrmPrefix string `json:"strm_prefix"` // Emby 侧看到的 strm 根目录，如 /mnt/strm
	} `json:"emby_proxy"`
	Strm struct {
		RootCID    string `json:"root_cid"`
		RootName   string `json:"root_name"` // 仅供界面展示
		OutDir     string `json:"out_dir"`
		HostDir    string `json:"host_dir"` // 仅供界面展示：容器内路径对应的宿主路径
		PublicBase string `json:"public_base"`
		Prune      bool   `json:"prune"`
		// PlayMode strm 里的播放地址形态：
		//   "id"（默认）→ /play/<pickcode>，需要先扫目录拿 ID
		//   "path"      → /p/<hash>，按目录树就能生成，播放时再解析 ID
		PlayMode string `json:"play_mode"`
	} `json:"strm"`
	HTTP struct {
		Host string `json:"host"`
		Port int    `json:"port"`
	} `json:"http"`
	Auth struct {
		Token   string `json:"token"`
		NoToken bool   `json:"token_disabled"` // true = strm 里不带 ?k=，也不校验
		// SignStrm 播放地址签名：开启后 strm 带 ?e=&s=，服务端校验后才放行
		SignStrm bool   `json:"sign_strm"`
		SignKey  string `json:"sign_key"`
	} `json:"auth"`
	Schedule ScheduleSpec `json:"schedule"`
	// 实时监控：115 没有 webhook，只能高频轮询比对
	// 开放平台令牌缓存：凭据里存 refresh_token，运行时换 access_token
	Open struct {
		AccessToken string `json:"access_token"`
		ExpireAt    int64  `json:"expire_at"`
		// Invalid = refresh_token 已被 115 判定失效，停止自动重试，等用户换凭据
		Invalid bool `json:"invalid"`
	} `json:"open"`
	Watch struct {
		Enabled     bool `json:"enabled"`
		IntervalSec int  `json:"interval_sec"`
	} `json:"watch"`
	// Play 播放侧限流：避免高并发把 115 的 downurl 打爆（实测密度过高会 403）
	Play struct {
		MaxQPS     int  `json:"max_qps"`     // 0=默认 3；负数=不限流
		CacheSec   int  `json:"cache_sec"`   // 直链缓存秒数，0=默认 90；负数=不缓存
		NoPrefetch bool `json:"no_prefetch"` // true=关闭播放后预取（默认开）
		QueueMS    int  `json:"queue_ms"`    // 排队等待上限，0=默认 3000ms
	} `json:"play"`
	UI struct {
		Password string `json:"password"`
	} `json:"ui"`
	// Security 安全设置。
	// 登录页（方案 B）：login_user 与 login_pass_hash 同时非空才启用；
	// 启用后 ui.password（BasicAuth）自动失效。
	Security struct {
		Encrypt bool `json:"encrypt"`
		// LoginUser 管理员账号
		LoginUser string `json:"login_user,omitempty"`
		// LoginPassHash 只由服务端写入（pbkdf2-sha256$…），任何 API 都不回传
		LoginPassHash string `json:"login_pass_hash,omitempty"`
		// SessionDays 登录会话有效期（天），默认 7
		SessionDays int `json:"session_days"`
		// LoginInitialized 区分「首次部署」和「用户主动关闭登录」：
		// 首次部署自动创建 admin/admin，之后用户清空账号不会再被重置。
		LoginInitialized bool `json:"login_initialized,omitempty"`
		// TrustProxy 是否信任反代头（CF-Connecting-IP / X-Real-IP / X-Forwarded-For）。
		// 默认 false：直连部署时这些头可被客户端伪造，信任会让封禁被绕过。
		TrustProxy bool `json:"trust_proxy"`
	} `json:"security"`

	// Auth.SignStrm 播放地址签名（见 F12）
	// Log 诊断日志开关（默认全关，只记业务事件）
	Log struct {
		Requests   bool `json:"requests"`    // 取流 / 反代 302 / 本地播放器请求
		Probe      bool `json:"probe"`       // Emby、ffmpeg 等服务端探测请求
		Upstream   bool `json:"upstream"`    // 上游错误的完整响应体
		RetainDays int  `json:"retain_days"` // 日志保留天数，0 表示不清理
	} `json:"log"`
	// LogPlayReq 兼容旧配置，等价于 Log.Requests
	LogPlayReq bool `json:"log_play_requests"`

	// firstBoot 只在「配置文件还不存在」的首启路径上置真，不落盘：
	// 用来区分「首次部署自动建 admin/admin」和「老配置升级」。
	firstBoot bool
}

func (c *Config) applyDefaults() {
	if c.Provider == "" {
		c.Provider = "115"
	}
	// 播放限流默认值：0 表示未配置，取 3 QPS / 排队 3 秒
	if c.Play.MaxQPS == 0 {
		c.Play.MaxQPS = 3
	}
	if c.Play.QueueMS <= 0 {
		c.Play.QueueMS = 3000
	}
	if c.Play.CacheSec == 0 {
		c.Play.CacheSec = 90
	}
	// 开启签名但没密钥时自动生成一把，省得用户手填
	if c.Auth.SignStrm && c.Auth.SignKey == "" {
		buf := make([]byte, 16)
		if _, err := rand.Read(buf); err == nil {
			c.Auth.SignKey = fmt.Sprintf("%x", buf)
		}
	}
	if c.Log.RetainDays <= 0 {
		c.Log.RetainDays = 30
	}
	// 登录会话：默认 7 天，clamp 到 1–365
	c.Security.LoginUser = strings.TrimSpace(c.Security.LoginUser)
	if c.Security.SessionDays <= 0 {
		c.Security.SessionDays = 7
	}
	if c.Security.SessionDays > 365 {
		c.Security.SessionDays = 365
	}
	// 只有账号没有哈希（或反过来）属于半配置状态，按「未启用登录」处理，
	// 免得用户手动改配置留下一个永远登不进去的登录页。
	if c.Security.LoginUser == "" {
		c.Security.LoginPassHash = ""
	}
	if c.Security.LoginPassHash == "" {
		c.Security.LoginUser = ""
	}
	// 只有「首次部署、配置文件还不存在」时才自动创建 admin / admin。
	// 老配置升级（缺 login_* 字段）不能凭空塞一个公开已知口令的公网登录页。
	if c.firstBoot && !c.Security.LoginInitialized && c.Security.LoginUser == "" && c.Security.LoginPassHash == "" {
		if h, err := hashLoginPassword("admin"); err == nil {
			c.Security.LoginUser = "admin"
			c.Security.LoginPassHash = h
			c.Security.LoginInitialized = true
		}
	}
	// 旧开关 log_play_requests 等价于 log.requests
	if c.LogPlayReq {
		c.Log.Requests = true
	}
	// 老配置迁移：单 cookie → 凭据列表
	if len(c.Cookies) == 0 && c.Cloud115.Cookie != "" {
		c.Cookies = []CookieEntry{{
			Name: "Cookie_1", Type: "115web", Client: "web", Value: c.Cloud115.Cookie,
		}}
		c.Cloud115.Cookie = ""
	}
	for i := range c.Cookies {
		if c.Cookies[i].Name == "" {
			c.Cookies[i].Name = fmt.Sprintf("Cookie_%d", i+1)
		}
		if c.Cookies[i].Type == "" {
			c.Cookies[i].Type = "115web"
		}
		if c.Cookies[i].Client == "" {
			c.Cookies[i].Client = typeToClient(c.Cookies[i].Type)
		}
	}
	if c.ActiveCookie == "" && len(c.Cookies) > 0 {
		c.ActiveCookie = c.Cookies[0].Name
	}
	// 旧单服务器配置 → 服务器列表
	for i := range c.Emby.Servers {
		if c.Emby.Servers[i].Name == "" {
			c.Emby.Servers[i].Name = fmt.Sprintf("Server_%d", i+1)
		}
		// 老版本可能把掩码 *** 当成真 Key 存了下来，这里直接清掉，
		// 让「未配置」状态显式暴露出来，而不是带着一个假 Key 一直 401。
		if k := strings.TrimSpace(c.Emby.Servers[i].APIKey); k != "" && isMaskValue(k) {
			c.Emby.Servers[i].APIKey = ""
		}
	}
	if c.HTTP.Host == "" {
		c.HTTP.Host = "0.0.0.0"
	}
	if c.HTTP.Port == 0 {
		c.HTTP.Port = 9527
	}
	// Emby 播放反代默认值
	if c.EmbyProxy.Port == 0 {
		c.EmbyProxy.Port = 18096
	}
	if c.EmbyProxy.EmbyURL == "" {
		c.EmbyProxy.EmbyURL = "http://127.0.0.1:8096"
	}
	if c.EmbyProxy.StrmPrefix == "" {
		c.EmbyProxy.StrmPrefix = "/mnt/strm"
	}
	// strm 前缀默认留空：留空时由程序按 Emby 里的实际路径自动探测
	if c.Strm.RootCID == "" {
		c.Strm.RootCID = "0"
	}
	// 保存目录默认留空，由用户自己选择，不预设任何路径
	if c.Strm.OutDir != "" {
		c.Strm.OutDir = filepath.Clean(c.Strm.OutDir)
		if !filepath.IsAbs(c.Strm.OutDir) || c.Strm.OutDir == "/" {
			c.Strm.OutDir = ""
		}
	}
	if c.Strm.HostDir == "" && c.Strm.OutDir != "" {
		// 默认与保存目录一致（裸机部署）；Docker 映射场景由用户自行填写宿主机路径
		c.Strm.HostDir = c.Strm.OutDir
	}
	// 项目约定：strm 固定使用路径索引模式（/p/<hash>），不使用 pickcode
	c.Strm.PlayMode = "path"
	// 定时生成：三种模式 daily / weekly / interval
	if s := &c.Schedule; true {
		// 旧配置迁移：times 数组取第一个作为「每天 HH:MM」
		if s.Mode == "" && len(s.Times) > 0 {
			if h, m, ok := parseHM(s.Times[0]); ok {
				s.Mode, s.At = "daily", fmt.Sprintf("%02d:%02d", h, m)
			}
		}
		switch s.Mode {
		case "off", "weekly", "interval", "daily":
		default:
			// 默认关闭，由用户自己开启定时生成
			s.Mode = "off"
		}
		if h, m, ok := parseHM(s.At); ok {
			s.At = fmt.Sprintf("%02d:%02d", h, m)
		} else {
			s.At = "03:00"
		}
		if s.Weekday < 1 || s.Weekday > 7 {
			s.Weekday = 1
		}
		if s.EveryHours < 1 {
			s.EveryHours = 3
		}
		if s.EveryHours > 168 {
			s.EveryHours = 168
		}
		s.Times = nil
	}
	if c.Watch.IntervalSec < 60 {
		c.Watch.IntervalSec = 300
	}
}

// parseHM 解析 "H:MM" / "HH:MM"
func parseHM(s string) (int, int, bool) {
	var h, m int
	if _, err := fmt.Sscanf(strings.TrimSpace(s), "%d:%d", &h, &m); err != nil {
		return 0, 0, false
	}
	if h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, false
	}
	return h, m, true
}

// nextScheduledAt 返回下一次定时执行的时间点
func nextScheduledAt(s ScheduleSpec) time.Time {
	now := time.Now()
	h, m, ok := parseHM(s.At)
	if !ok {
		h, m = 3, 0
	}
	switch s.Mode {
	case "interval":
		hrs := s.EveryHours
		if hrs < 1 {
			hrs = 3
		}
		return now.Add(time.Duration(hrs) * time.Hour)

	case "weekly":
		want := s.Weekday % 7 // 我们的 1=周一…7=周日；Go 里 0=周日
		days := (want - int(now.Weekday()) + 7) % 7
		target := time.Date(now.Year(), now.Month(), now.Day()+days, h, m, 0, 0, now.Location())
		if !target.After(now) {
			target = target.AddDate(0, 0, 7)
		}
		return target

	default: // daily
		target := time.Date(now.Year(), now.Month(), now.Day(), h, m, 0, 0, now.Location())
		if !target.After(now) {
			target = target.AddDate(0, 0, 1)
		}
		return target
	}
}

// describeSchedule 给日志用的一句话描述
func describeSchedule(s ScheduleSpec) string {
	switch s.Mode {
	case "off":
		return "已关闭"
	case "interval":
		return fmt.Sprintf("每 %d 小时", s.EveryHours)
	case "weekly":
		names := []string{"周日", "周一", "周二", "周三", "周四", "周五", "周六"}
		return fmt.Sprintf("每%s %s", names[s.Weekday%7], s.At)
	default:
		return fmt.Sprintf("每天 %s", s.At)
	}
}

func loadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, err
		}
		// 首次部署：没有配置文件就用默认值建一个，避免直接启动失败
		var c Config
		c.firstBoot = true
		c.applyDefaults()
		if derr := os.MkdirAll(filepath.Dir(path), 0o755); derr == nil {
			_ = saveConfig(path, &c)
		}
		return &c, nil
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	if err := c.decryptInPlace(path); err != nil {
		return nil, err
	}
	c.applyDefaults()
	return &c, nil
}

func saveConfig(path string, c *Config) error {
	out := c
	if c.Security.Encrypt {
		enc, err := c.encryptForSave(path)
		if err != nil {
			return err
		}
		out = enc
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func typeToClient(t string) string {
	if t == "115open" {
		return "open"
	}
	s := strings.TrimPrefix(t, "115")
	if s == "" {
		return "web"
	}
	return s
}

// clientLabel 客户端代号 -> 中文名（日志用）
func clientLabel(c string) string {
	switch c {
	case "open":
		return "开放平台 Token"
	case "web", "":
		return "网页端"
	case "ios":
		return "115ios端"
	case "android":
		return "115生活安卓端"
	case "ipad":
		return "iPad端"
	case "tv":
		return "安卓电视端"
	case "windows":
		return "Windows 客户端"
	case "mac":
		return "macOS 客户端"
	case "linux":
		return "Linux 客户端"
	case "alipaymini":
		return "支付宝小程序"
	case "qios":
		return "115生活苹果端"
	case "115ios":
		return "115苹果端"
	case "qandroid":
		return "115安卓端"
	}
	return c
}

// clientToType 由客户端反推类型（客户端是真正的取值来源）
func clientToType(c string) string {
	if c == "open" {
		return "115open"
	}
	if c == "" {
		return "115web"
	}
	return "115" + c
}

func (c *Config) cookieByName(name string) *CookieEntry {
	for i := range c.Cookies {
		if c.Cookies[i].Name == name {
			return &c.Cookies[i]
		}
	}
	return nil
}

// HasCredential 是否至少有一条已填写的凭据
func (c *Config) HasCredential() bool {
	for _, e := range c.Cookies {
		if e.Value != "" {
			return true
		}
	}
	return false
}

// HasOpenToken 是否有可用的开放平台 token
func (c *Config) HasOpenToken() bool {
	for _, e := range c.Cookies {
		if e.Type == "115open" && e.Value != "" {
			return true
		}
	}
	return false
}

// upsertCookie 写入/更新一条凭据并落盘（扫码登录成功后调用）
func (a *App) upsertCookie(name, typ, client, value string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if e := a.cfg.cookieByName(name); e != nil {
		e.Value, e.Type, e.Client = value, typ, client
	} else {
		a.cfg.Cookies = append(a.cfg.Cookies, CookieEntry{
			Name: name, Type: typ, Client: client, Value: value,
		})
	}
	// 开放平台凭据不能当「生成时使用」：它没有目录能力，
	// 设成 active 会让生成/路径解析拿 Bearer 去调网页接口。
	if a.cfg.ActiveCookie == "" && typ != "115open" {
		a.cfg.ActiveCookie = name
	}
	_ = saveConfig(a.cfgPath, a.cfg)
}

// ---------------------------------------------------------------- strm 生成

// genCookieName 生成/列目录只能走网页 cookie：
// 开放平台接口的 cid=0 返回的是全盘扁平文件列表（不含目录），没法做目录遍历，
// 它只适合取播放直链。所以这里强制挑一条非 open 的凭据。
func (c *Config) genCookieName() string {
	if e := c.cookieByName(c.ActiveCookie); e != nil && e.Type != "115open" && e.Value != "" {
		return e.Name
	}
	for _, e := range c.Cookies {
		if e.Type != "115open" && e.Value != "" {
			return e.Name
		}
	}
	return ""
}

// ---------------------------------------------------------------- 配置加密
//
// 只加密「敏感值」，文件仍是可读的 JSON：
//   "value": "enc:v1:BASE64..."
// 解密在 Load 时按前缀自动识别，明文老配置无需迁移，打开开关保存一次即可。

const encPrefix = "enc:v1:"

// secretKeyPath 密钥文件，和配置文件放一起
func secretKeyPath(cfgPath string) string {
	return filepath.Join(filepath.Dir(cfgPath), "secret.key")
}

// loadSecretKey 读取密钥；不存在时按需创建（32 字节）
func loadSecretKey(cfgPath string, create bool) ([]byte, error) {
	p := secretKeyPath(cfgPath)
	b, err := os.ReadFile(p)
	if err == nil {
		if len(b) != 32 {
			return nil, fmt.Errorf("密钥文件长度异常（%d 字节），应为 32", len(b))
		}
		return b, nil
	}
	if !os.IsNotExist(err) {
		return nil, err
	}
	if !create {
		return nil, fmt.Errorf("配置已加密，但找不到密钥文件 %s", p)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := os.WriteFile(p, key, 0o600); err != nil {
		return nil, err
	}
	return key, nil
}

func encryptValue(key []byte, plain string) (string, error) {
	if plain == "" || strings.HasPrefix(plain, encPrefix) {
		return plain, nil
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return encPrefix + base64.StdEncoding.EncodeToString(out), nil
}

func decryptValue(key []byte, stored string) (string, error) {
	if !strings.HasPrefix(stored, encPrefix) {
		return stored, nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, encPrefix))
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize() {
		return "", fmt.Errorf("密文长度异常")
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// sensitiveRefs 返回所有需要加密的字段指针
func (c *Config) sensitiveRefs() []*string {
	out := []*string{
		&c.Cloud115.Cookie,
		&c.Cloud115.AccessToken,
		&c.Emby.APIKey,
		&c.EmbyProxy.APIKey,
		&c.Auth.Token,
		// 开放平台 access_token 是运行时续期后落盘的，不加密等于把可直接调 115 的凭据明文写盘
		&c.Open.AccessToken,
		// 签名密钥泄漏可以伪造任意播放地址
		&c.Auth.SignKey,
		// 面板密码哈希（不开登录时为空，开了就不该明文躺在配置里）
		&c.Security.LoginPassHash,
	}
	for i := range c.Cookies {
		out = append(out, &c.Cookies[i].Value)
	}
	for i := range c.Emby.Servers {
		out = append(out, &c.Emby.Servers[i].APIKey)
	}
	return out
}

// encryptForSave 在副本上加密，避免污染内存里的明文
func (c *Config) encryptForSave(cfgPath string) (*Config, error) {
	key, err := loadSecretKey(cfgPath, true)
	if err != nil {
		return nil, err
	}
	cp := *c
	cp.Cookies = append([]CookieEntry(nil), c.Cookies...)
	cp.Emby.Servers = append([]EmbyServer(nil), c.Emby.Servers...)
	for _, p := range cp.sensitiveRefs() {
		v, err := encryptValue(key, *p)
		if err != nil {
			return nil, err
		}
		*p = v
	}
	return &cp, nil
}

// decryptInPlace 读取后解密（无 enc: 前缀的保持原样）
func (c *Config) decryptInPlace(cfgPath string) error {
	need := false
	for _, p := range c.sensitiveRefs() {
		if strings.HasPrefix(*p, encPrefix) {
			need = true
			break
		}
	}
	if !need {
		return nil
	}
	key, err := loadSecretKey(cfgPath, false)
	if err != nil {
		return err
	}
	for _, p := range c.sensitiveRefs() {
		v, err := decryptValue(key, *p)
		if err != nil {
			return fmt.Errorf("解密配置失败（密钥不匹配？）：%w", err)
		}
		*p = v
	}
	return nil
}
