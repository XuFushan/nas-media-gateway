package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// maskCookieValue 生成"可辨认但不泄露"的掩码串。
// UID 留前 8 位（足以认出是哪个号），其余键只留前 4 位。
func maskCookieValue(v string) string {
	if v == "" {
		return ""
	}
	keep := func(k, s string) string {
		n := 4
		if k == "UID" {
			n = 8
		}
		if len(s) <= n {
			return strings.Repeat("*", len(s))
		}
		return s[:n] + "…****"
	}
	if strings.Contains(v, "=") && strings.Contains(v, ";") {
		out := make([]string, 0, 8)
		for _, p := range strings.Split(v, ";") {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			k, val, ok := strings.Cut(p, "=")
			if !ok {
				continue
			}
			out = append(out, k+"="+keep(strings.TrimSpace(k), val))
		}
		if len(out) > 0 {
			return strings.Join(out, "; ")
		}
	}
	return keep("", v)
}

func (a *App) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	cfg := a.snapshot()
	type cookieView struct {
		Name   string `json:"name"`
		Type   string `json:"type"`
		Client string `json:"client"`
		Set    bool   `json:"set"`
		Masked string `json:"masked"`
	}
	cs := make([]cookieView, 0, len(cfg.Cookies))
	for _, e := range cfg.Cookies {
		cs = append(cs, cookieView{
			Name: e.Name, Type: e.Type, Client: e.Client,
			Set: e.Value != "", Masked: maskCookieValue(e.Value),
		})
	}

	type embyView struct {
		Name    string `json:"name"`
		URL     string `json:"url"`
		Enabled bool   `json:"enabled"`
		Set     bool   `json:"set"`
		Masked  string `json:"masked"`

		StrmPrefix string `json:"strm_prefix"`
		ProxyPort  int    `json:"proxy_port"`
	}
	es := make([]embyView, 0, len(cfg.Emby.Servers))
	for _, s := range cfg.Emby.Servers {
		es = append(es, embyView{
			Name: s.Name, URL: s.URL, Enabled: s.Enabled,
			Set: s.APIKey != "", Masked: maskKey(s.APIKey),
			StrmPrefix: s.StrmPrefix,
			ProxyPort:  s.ProxyPort,
		})
	}

	writeJSON(w, map[string]any{
		"provider":        cfg.Provider,
		"cookies":         cs,
		"active_cookie":   cfg.ActiveCookie,
		"play_ready":      cfg.HasOpenToken(),
		"proxy_port":      cfg.EmbyProxy.Port,
		"public_base":     cfg.Strm.PublicBase,
		"root_cid":        cfg.Strm.RootCID,
		"root_name":       cfg.Strm.RootName,
		"out_dir":         cfg.Strm.OutDir,
		"host_dir":        cfg.Strm.HostDir,
		"prune":           cfg.Strm.Prune,
		"emby":            es,
		"gen_mode":        cfg.Schedule.Mode,
		"gen_at":          cfg.Schedule.At,
		"gen_weekday":     cfg.Schedule.Weekday,
		"gen_hours":       cfg.Schedule.EveryHours,
		"token_disabled":  cfg.Auth.NoToken,
		"watch_enabled":   cfg.Watch.Enabled,
		"watch_sec":       cfg.Watch.IntervalSec,
		"max_qps":         cfg.Play.MaxQPS,
		"queue_ms":        cfg.Play.QueueMS,
		"cache_sec":       cfg.Play.CacheSec,
		"no_prefetch":     cfg.Play.NoPrefetch,
		"allow_transcode": cfg.Emby.AllowTranscode,
		"sign_strm":       cfg.Auth.SignStrm,
		"local_root":      localRoot,
		// 路径型播放开关
		"play_mode":       cfg.Strm.PlayMode,
		"log_requests":    cfg.Log.Requests,
		"log_probe":       cfg.Log.Probe,
		"log_upstream":    cfg.Log.Upstream,
		"log_retain_days": cfg.Log.RetainDays,
		// 登录设置：只下发账号与开关，哈希永远不出服务端
		"login_user":    cfg.Security.LoginUser,
		"login_enabled": loginEnabled(cfg),
		"session_days":  cfg.Security.SessionDays,
		"trust_proxy":   cfg.Security.TrustProxy,
	})
}

// collectChanges 比较保存前后的配置，返回变更描述。
// 只计算不写日志：调用方此时还持有 a.mu，直接 logf 会重复加锁导致死锁。
func (a *App) collectChanges(cfg *Config, oldSched ScheduleSpec, oldMode string,
	oldWatchEnabled bool, oldWatchSec int, oldPrune bool,
	oldCookies []CookieEntry, oldServers []EmbyServer,
	oldPublicBase, oldOutDir, oldRootName, oldRootCID, oldToken string,
	oldNoToken, oldSignStrm bool, oldSignKey string) []string {

	out := make([]string, 0, 8)
	onoff := func(b bool) string {
		if b {
			return "开"
		}
		return "关"
	}
	show := func(s string) string {
		if strings.TrimSpace(s) == "" {
			return "（空）"
		}
		return s
	}
	if oldPublicBase != cfg.Strm.PublicBase {
		out = append(out, fmt.Sprintf("配置变更 · 对外地址：%s → %s", show(oldPublicBase), show(cfg.Strm.PublicBase)))
	}
	if oldOutDir != cfg.Strm.OutDir {
		out = append(out, fmt.Sprintf("配置变更 · 保存目录：%s → %s", show(oldOutDir), show(cfg.Strm.OutDir)))
	}
	if oldRootName != cfg.Strm.RootName || oldRootCID != cfg.Strm.RootCID {
		out = append(out, fmt.Sprintf("配置变更 · 监控路径：%s（%s） → %s（%s）",
			show(oldRootName), show(oldRootCID), show(cfg.Strm.RootName), show(cfg.Strm.RootCID)))
	}
	if oldToken != cfg.Auth.Token {
		if strings.TrimSpace(cfg.Auth.Token) == "" {
			out = append(out, "配置变更 · 播放 token 已清空")
		} else {
			out = append(out, "配置变更 · 播放 token 已更新")
		}
	}
	if oldNoToken != cfg.Auth.NoToken {
		out = append(out, fmt.Sprintf("配置变更 · 免 token 播放：%s → %s", onoff(oldNoToken), onoff(cfg.Auth.NoToken)))
	}
	if oldSignStrm != cfg.Auth.SignStrm {
		out = append(out, fmt.Sprintf("配置变更 · 播放签名校验：%s → %s", onoff(oldSignStrm), onoff(cfg.Auth.SignStrm)))
	}
	if oldSignKey != cfg.Auth.SignKey {
		out = append(out, "配置变更 · 播放签名密钥已更新")
	}

	if oldSched.Mode != cfg.Schedule.Mode || oldSched.At != cfg.Schedule.At ||
		oldSched.Weekday != cfg.Schedule.Weekday || oldSched.EveryHours != cfg.Schedule.EveryHours {
		out = append(out, fmt.Sprintf("配置变更 · 定时生成：%s → %s",
			describeSchedule(oldSched), describeSchedule(cfg.Schedule)))
	}
	if oldWatchEnabled != cfg.Watch.Enabled {
		out = append(out, fmt.Sprintf("配置变更 · 实时监控：%s → %s", onoff(oldWatchEnabled), onoff(cfg.Watch.Enabled)))
	} else if oldWatchSec != cfg.Watch.IntervalSec {
		out = append(out, fmt.Sprintf("配置变更 · 扫描间隔：%d → %d 秒", oldWatchSec, cfg.Watch.IntervalSec))
	}
	if oldPrune != cfg.Strm.Prune {
		out = append(out, fmt.Sprintf("配置变更 · 清理失效 strm：%s → %s", onoff(oldPrune), onoff(cfg.Strm.Prune)))
	}

	// 凭据：新增 / 删除 / 换值 / 换客户端
	oldMap := map[string]CookieEntry{}
	for _, c := range oldCookies {
		oldMap[c.Name] = c
	}
	nowMap := map[string]CookieEntry{}
	for _, c := range cfg.Cookies {
		nowMap[c.Name] = c
	}
	for _, c := range cfg.Cookies {
		o, ok := oldMap[c.Name]
		if !ok {
			out = append(out, fmt.Sprintf("配置变更 · 新增凭据 %s（%s）", c.Name, clientLabel(c.Client)))
			continue
		}
		what := "Cookie"
		if c.Type == "115open" {
			what = "Token"
		}
		switch {
		case o.Value != c.Value:
			out = append(out, fmt.Sprintf("配置变更 · 更新 %s 的%s", c.Name, what))
		case o.Client != c.Client:
			out = append(out, fmt.Sprintf("配置变更 · %s 客户端：%s → %s", c.Name, clientLabel(o.Client), clientLabel(c.Client)))
		}
	}
	for _, o := range oldCookies {
		if _, ok := nowMap[o.Name]; !ok {
			out = append(out, fmt.Sprintf("配置变更 · 删除凭据 %s", o.Name))
		}
	}

	// Emby 服务器
	oldSrv := map[string]EmbyServer{}
	for _, s := range oldServers {
		oldSrv[s.Name] = s
	}
	nowSrv := map[string]EmbyServer{}
	for _, s := range cfg.Emby.Servers {
		nowSrv[s.Name] = s
	}
	for _, s := range cfg.Emby.Servers {
		o, ok := oldSrv[s.Name]
		if !ok {
			out = append(out, fmt.Sprintf("配置变更 · 新增 Emby 服务器 %s（%s）", s.Name, s.URL))
			continue
		}
		if o.URL != s.URL {
			out = append(out, fmt.Sprintf("配置变更 · %s 地址：%s → %s", s.Name, o.URL, s.URL))
		}
		if o.Enabled != s.Enabled {
			out = append(out, fmt.Sprintf("配置变更 · %s 启用：%s → %s", s.Name, onoff(o.Enabled), onoff(s.Enabled)))
		}
		if o.StrmPrefix != s.StrmPrefix {
			out = append(out, fmt.Sprintf("配置变更 · %s strm 前缀：%s → %s", s.Name, o.StrmPrefix, s.StrmPrefix))
		}
		if o.APIKey != s.APIKey {
			out = append(out, fmt.Sprintf("配置变更 · %s 的 API Key 已更新", s.Name))
		}
	}
	for _, o := range oldServers {
		if _, ok := nowSrv[o.Name]; !ok {
			out = append(out, fmt.Sprintf("配置变更 · 删除 Emby 服务器 %s", o.Name))
		}
	}
	return out
}

func (a *App) handleSaveConfig(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		a.logf("[CFG] 保存被拒绝：请求体不是合法 JSON｜%v", err)
		http.Error(w, "bad json", 400)
		return
	}

	// 保存目录：允许任意绝对路径；传空字符串表示清空，不预设任何默认路径
	var outDirPre string
	outDirSet := false
	if v, ok := in["out_dir"].(string); ok {
		outDirSet = true
		p := strings.TrimSpace(v)
		if p != "" {
			p = filepath.Clean(p)
			if !filepath.IsAbs(p) || p == "/" {
				http.Error(w, "保存目录必须是绝对路径", http.StatusBadRequest)
				return
			}
			if err := os.MkdirAll(p, 0o755); err != nil {
				http.Error(w, "保存目录无法创建："+err.Error(), http.StatusBadRequest)
				return
			}
			probe := filepath.Join(p, ".dsh-write-test")
			if err := os.WriteFile(probe, []byte("ok"), 0o600); err != nil {
				http.Error(w, "保存目录不可写："+err.Error(), http.StatusBadRequest)
				return
			}
			_ = os.Remove(probe)
			outDirPre = p
		}
	}

	// 登录设置（方案 B）：先在锁外完成校验和 PBKDF2（约 0.5 秒，不能占着写锁），
	// 再进锁落值。校验失败直接 400，内存配置一个字都不改。
	// 账号置空 = 关闭登录（保留一条手动回退的路）；密码置空 = 不改密码。
	snap := a.snapshot()
	oldUser, oldHash := snap.Security.LoginUser, snap.Security.LoginPassHash
	newUser, newHash := oldUser, oldHash
	passwordChanged := false
	var validationErr string
	if raw, ok := in["login_user"]; ok {
		user, _ := raw.(string)
		user = strings.TrimSpace(user)
		pass, _ := in["login_pass"].(string)
		var hash string
		if pass != "" {
			if len([]rune(pass)) < minPasswordLen {
				validationErr = fmt.Sprintf("密码至少 %d 位", minPasswordLen)
			} else if h, err := hashLoginPassword(pass); err != nil {
				validationErr = "生成密码哈希失败：" + err.Error()
			} else {
				hash = h
			}
		}
		if validationErr == "" {
			switch {
			case user == "":
				newUser, newHash = "", ""
			case hash == "" && oldHash == "":
				validationErr = fmt.Sprintf("首次启用登录必须设置密码（至少 %d 位）", minPasswordLen)
			default:
				if hash != "" {
					newHash = hash
					passwordChanged = true
				}
				newUser = user
			}
		}
	}
	if validationErr != "" {
		a.logf("[CFG] 保存被拒绝：%s", validationErr)
		http.Error(w, validationErr, http.StatusBadRequest)
		return
	}
	loginChanged := newUser != oldUser || newHash != oldHash
	loginNow := newUser != "" && newHash != ""
	loginName := newUser

	a.mu.Lock()
	cfg := a.cfg
	cfg.Security.LoginUser, cfg.Security.LoginPassHash = newUser, newHash
	if _, ok := in["login_user"]; ok {
		// 用户主动设置过登录（包括关闭），之后不再自动塞回默认 admin/admin
		cfg.Security.LoginInitialized = true
	}

	// 拍一份旧值快照，保存后比对出「改了哪些」，写进日志
	oldSched := cfg.Schedule
	oldPlayMode := ""
	oldWatch := cfg.Watch
	oldPrune := cfg.Strm.Prune
	oldCookies := append([]CookieEntry(nil), cfg.Cookies...)
	oldServers := append([]EmbyServer(nil), cfg.Emby.Servers...)
	oldPublicBase := cfg.Strm.PublicBase
	oldOutDir := cfg.Strm.OutDir
	oldRootName := cfg.Strm.RootName
	oldRootCID := cfg.Strm.RootCID
	oldToken := cfg.Auth.Token
	oldNoToken := cfg.Auth.NoToken
	oldSignStrm := cfg.Auth.SignStrm
	oldSignKey := cfg.Auth.SignKey

	get := func(k string) string {
		if v, ok := in[k].(string); ok {
			return strings.TrimSpace(v)
		}
		return ""
	}
	if v := get("provider"); v != "" {
		cfg.Provider = v
	}
	// 凭据列表：value 为空表示"保持原值不动"；orig 用于识别重命名前的名字
	renames := map[string]string{}
	if raw, ok := in["cookies"].([]any); ok {
		next := make([]CookieEntry, 0, len(raw))
		seen := map[string]bool{}
		for i, v := range raw {
			m, ok := v.(map[string]any)
			if !ok {
				continue
			}
			orig, _ := m["orig"].(string)
			name, _ := m["name"].(string)
			typ, _ := m["type"].(string)
			client, _ := m["client"].(string)
			val, _ := m["value"].(string)

			name = strings.TrimSpace(name)
			if name == "" {
				name = orig
			}
			if name == "" {
				name = fmt.Sprintf("Cookie_%d", i+1)
			}
			// 重名自动加后缀
			if seen[name] {
				for n := 2; ; n++ {
					alt := fmt.Sprintf("%s_%d", name, n)
					if !seen[alt] {
						name = alt
						break
					}
				}
			}
			seen[name] = true

			if typ == "" {
				typ = clientToType(client)
			}
			if client == "" {
				client = typeToClient(typ)
			}
			val = strings.TrimSpace(val)
			if isMaskValue(val) {
				if old := cfg.cookieByName(orig); old != nil {
					val = old.Value
				} else if old := cfg.cookieByName(name); old != nil {
					val = old.Value
				} else {
					val = ""
				}
			}
			// 换了开放平台凭据 → 之前判定的「已失效」作废，允许重新尝试刷新。
			// 新建卡片（orig 为空）也要清，否则新加的 token 永远不会被尝试。
			if typ == "115open" && val != "" {
				old := cfg.cookieByName(orig)
				if old == nil || old.Value != val {
					cfg.Open.Invalid = false
					cfg.Open.AccessToken = ""
					cfg.Open.ExpireAt = 0
				}
			}
			if orig != "" && orig != name {
				renames[orig] = name
			}
			next = append(next, CookieEntry{Name: name, Type: typ, Client: client, Value: val})
		}
		cfg.Cookies = next
		if len(next) == 0 {
			// 允许删光所有凭据（全新状态）
			cfg.ActiveCookie = ""
		}
	}
	if v := get("active_cookie"); v != "" {
		cfg.ActiveCookie = v
	}
	if len(cfg.Cookies) == 0 {
		cfg.ActiveCookie = ""
	}
	if cfg.cookieByName(cfg.ActiveCookie) == nil && len(cfg.Cookies) > 0 {
		cfg.ActiveCookie = cfg.Cookies[0].Name
	}
	// 重命名后把引用里的旧名换成新名（必须在上面赋值之后做）
	if nn, ok := renames[cfg.ActiveCookie]; ok {
		cfg.ActiveCookie = nn
	}
	if cfg.cookieByName(cfg.ActiveCookie) == nil && len(cfg.Cookies) > 0 {
		cfg.ActiveCookie = cfg.Cookies[0].Name
	}
	if v := get("public_base"); v != "" {
		cfg.Strm.PublicBase = strings.TrimRight(v, "/")
	}
	if outDirSet {
		if outDirPre != "" {
			cfg.Strm.OutDir = outDirPre
			localRoot = outDirPre
		} else {
			// 清空保存目录：回到「未设置」状态，浏览根目录回到 /
			cfg.Strm.OutDir = ""
			localRoot = "/"
		}
	}
	if v := get("root_cid"); v != "" {
		cfg.Strm.RootCID = v
	}
	if v, ok := in["root_name"].(string); ok {
		cfg.Strm.RootName = v
	}
	// 媒体服务器列表：value 为空表示保持原 Key
	if raw, ok := in["emby"].([]any); ok {
		next := make([]EmbyServer, 0, len(raw))
		for i, v := range raw {
			m, ok := v.(map[string]any)
			if !ok {
				continue
			}
			name, _ := m["name"].(string)
			orig, _ := m["orig"].(string) // 改名前的名字，用来保住已保存的 API Key
			url, _ := m["url"].(string)
			key, _ := m["api_key"].(string)
			enabled, _ := m["enabled"].(bool)
			name = strings.TrimSpace(name)
			if name == "" {
				name = fmt.Sprintf("Server_%d", i+1)
			}
			// 同一批里名字不能重复，重复的自动加后缀
			base := name
			for n := 2; ; n++ {
				dup := false
				for _, x := range next {
					if x.Name == name {
						dup = true
						break
					}
				}
				if !dup {
					break
				}
				name = fmt.Sprintf("%s_%d", base, n)
			}
			key = strings.TrimSpace(key)
			strmPrefix, _ := m["strm_prefix"].(string)
			strmPrefix = strings.TrimSpace(strmPrefix)
			proxyPort := 0
			if v, ok := m["proxy_port"].(float64); ok && v >= 0 && v <= 65535 {
				proxyPort = int(v)
			}
			if isMaskValue(key) {
				for _, old := range cfg.Emby.Servers {
					// 先按改名前匹配，再按新名字兜底
					if (orig != "" && old.Name == orig) || old.Name == name {
						key = old.APIKey
						break
					}
				}
			}
			next = append(next, EmbyServer{
				Name: name, URL: strings.TrimRight(strings.TrimSpace(url), "/"),
				APIKey: key, Enabled: enabled,
				StrmPrefix: strmPrefix, ProxyPort: proxyPort,
			})
		}
		if len(next) > 0 {
			cfg.Emby.Servers = next
		}
	}
	// 定时生成：模式 + 时间点 / 星期 / 间隔小时
	if v := get("gen_mode"); v == "daily" || v == "weekly" || v == "interval" || v == "off" {
		cfg.Schedule.Mode = v
	}
	if v := get("gen_at"); v != "" {
		if h, m, ok := parseHM(v); ok {
			cfg.Schedule.At = fmt.Sprintf("%02d:%02d", h, m)
		}
	}
	if v, ok := in["gen_weekday"].(float64); ok && v >= 1 && v <= 7 {
		cfg.Schedule.Weekday = int(v)
	}
	if v, ok := in["gen_hours"].(float64); ok && v >= 1 && v <= 168 {
		cfg.Schedule.EveryHours = int(v)
	}
	if v, ok := in["max_qps"].(float64); ok {
		cfg.Play.MaxQPS = int(v)
	}
	if v, ok := in["queue_ms"].(float64); ok {
		cfg.Play.QueueMS = int(v)
	}
	if v, ok := in["cache_sec"].(float64); ok {
		cfg.Play.CacheSec = int(v)
	}
	if v, ok := in["no_prefetch"].(bool); ok {
		cfg.Play.NoPrefetch = v
	}
	if v, ok := in["allow_transcode"].(bool); ok {
		cfg.Emby.AllowTranscode = v
	}
	if v, ok := in["sign_strm"].(bool); ok {
		cfg.Auth.SignStrm = v
	}
	if v, ok := in["log_requests"].(bool); ok {
		cfg.Log.Requests = v
	}
	if v, ok := in["log_probe"].(bool); ok {
		cfg.Log.Probe = v
	}
	if v, ok := in["log_upstream"].(bool); ok {
		cfg.Log.Upstream = v
	}
	if v, ok := in["log_retain_days"].(float64); ok && v >= 1 && v <= 365 {
		cfg.Log.RetainDays = int(v)
	}
	if v, ok := in["watch_enabled"].(bool); ok {
		cfg.Watch.Enabled = v
	}
	if v, ok := in["token_disabled"].(bool); ok {
		cfg.Auth.NoToken = v
	}
	if v, ok := in["watch_sec"].(float64); ok && v >= 60 {
		cfg.Watch.IntervalSec = int(v)
	}
	if v, ok := in["prune"].(bool); ok {
		cfg.Strm.Prune = v
	}
	if v, ok := in["play_mode"].(string); ok {
		_ = v
		// 项目约定：strm 固定使用路径索引模式，不使用 pickcode
		cfg.Strm.PlayMode = "path"
	}
	if v, ok := in["password"].(string); ok {
		cfg.UI.Password = v
	}

	if v, ok := in["session_days"].(float64); ok && v >= 1 && v <= 365 {
		cfg.Security.SessionDays = int(v)
	}
	if v, ok := in["trust_proxy"].(bool); ok {
		cfg.Security.TrustProxy = v
	}

	// 先在锁内收集变更（只算不写），解锁后再落日志，避免 logf 重复加锁死锁
	changes := a.collectChanges(cfg, oldSched, oldPlayMode, oldWatch.Enabled, oldWatch.IntervalSec, oldPrune, oldCookies, oldServers,
		oldPublicBase, oldOutDir, oldRootName, oldRootCID, oldToken, oldNoToken, oldSignStrm, oldSignKey)

	err := saveConfig(a.cfgPath, cfg)
	a.mu.Unlock()
	if err != nil {
		a.logf("[CFG] 配置写入失败｜%s｜%v", a.cfgPath, err)
		http.Error(w, err.Error(), 500)
		return
	}
	// 改密码后让其它设备的登录失效，当前这台保留
	if passwordChanged && a.sess != nil {
		a.sess.dropAllExcept(sessionToken(r))
	}
	if loginChanged {
		if loginNow {
			a.logf("[AUTH] 登录页已启用（账号 %s）", loginName)
		} else {
			a.logf("[AUTH] 登录已关闭")
		}
	}
	a.applyEmbyProxy()
	for _, line := range changes {
		a.logf("[CFG] %s", line)
	}
	a.logf("[CFG] 配置已保存")
	a.wakeScheduler()
	writeJSON(w, map[string]any{"ok": true})
}

// maskKey API Key 的掩码：只留前 6 位
func maskKey(s string) string {
	if s == "" {
		return ""
	}
	if len(s) <= 6 {
		return strings.Repeat("*", len(s))
	}
	return s[:6] + "…****"
}

func mask(s string) string {
	if s == "" {
		return ""
	}
	if len(s) <= 12 {
		return strings.Repeat("•", 8)
	}
	return s[:6] + strings.Repeat("•", 12) + s[len(s)-4:]
}
