package main

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// 登录失败封禁：同一 IP 连续失败 N 次 → 封禁 D 天。
//
// 设计要点：
//   - 只统计「认证失败」，成功一次即清零
//   - 局域网地址永不封禁（防止把自己锁在门外）
//   - 封禁记录落盘，重启不清零
//   - 真实 IP 按 Cloudflare → X-Real-IP → X-Forwarded-For → RemoteAddr 依次取

const banFlushInterval = 30 * time.Second

type banEntry struct {
	Failures  int    `json:"failures"`
	BannedTo  int64  `json:"banned_to,omitempty"` // unix 秒，0 表示未封禁
	LastFail  int64  `json:"last_fail"`
	BlockedBy string `json:"blocked_by,omitempty"`
}

type banStore struct {
	mu    sync.Mutex
	m     map[string]*banEntry
	path  string
	dirty bool
}

func newBanStore(cfgDir string) *banStore {
	b := &banStore{m: map[string]*banEntry{}, path: filepath.Join(cfgDir, "bans.json")}
	if raw, err := os.ReadFile(b.path); err == nil {
		_ = json.Unmarshal(raw, &b.m)
		if b.m == nil {
			b.m = map[string]*banEntry{}
		}
	}
	return b
}

func (b *banStore) save() {
	b.mu.Lock()
	if !b.dirty {
		b.mu.Unlock()
		return
	}
	b.dirty = false
	raw, err := json.MarshalIndent(b.m, "", "  ")
	b.mu.Unlock()
	if err != nil {
		return
	}
	tmp := b.path + ".tmp"
	if os.WriteFile(tmp, raw, 0o600) == nil {
		_ = os.Rename(tmp, b.path)
	}
}

// Banned 判断这个 IP 是否在封禁期内
func (b *banStore) Banned(ip string, now time.Time) (bool, int64) {
	if ip == "" {
		return false, 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	e, ok := b.m[ip]
	if !ok || e.BannedTo == 0 {
		return false, 0
	}
	if now.Unix() >= e.BannedTo {
		// 封禁到期，清零但保留记录行，方便界面展示历史
		e.BannedTo = 0
		e.Failures = 0
		b.dirty = true
		return false, 0
	}
	return true, e.BannedTo - now.Unix()
}

// Fail 记一次失败；达到阈值就封禁，返回是否刚刚触发封禁
func (b *banStore) Fail(ip string, threshold int, banFor time.Duration, why string, now time.Time) bool {
	if ip == "" || threshold <= 0 {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	e := b.m[ip]
	if e == nil {
		e = &banEntry{}
		b.m[ip] = e
	}
	e.Failures++
	e.LastFail = now.Unix()
	b.dirty = true
	if e.Failures >= threshold {
		e.BannedTo = now.Add(banFor).Unix()
		e.BlockedBy = why
		e.Failures = 0
		return true
	}
	return false
}

// failures 当前连续失败次数（未封禁时用来提示「还可尝试 N 次」）
func (b *banStore) failures(ip string) int {
	if ip == "" {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if e, ok := b.m[ip]; ok {
		return e.Failures
	}
	return 0
}

// Succeed 认证成功后清零
func (b *banStore) Succeed(ip string) {
	if ip == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if e, ok := b.m[ip]; ok && e.Failures != 0 {
		e.Failures = 0
		b.dirty = true
	}
}

// Unban 手动解封
func (b *banStore) Unban(ip string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	e, ok := b.m[ip]
	if !ok {
		return false
	}
	e.BannedTo = 0
	e.Failures = 0
	b.dirty = true
	return true
}

// List 返回当前封禁中的记录
func (b *banStore) List(now time.Time) []map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]map[string]any, 0, len(b.m))
	for ip, e := range b.m {
		if e.BannedTo <= now.Unix() {
			continue
		}
		out = append(out, map[string]any{
			"ip":           ip,
			"banned_until": time.Unix(e.BannedTo, 0).Format("2006-01-02 15:04:05"),
			"remain_sec":   e.BannedTo - now.Unix(),
			"reason":       e.BlockedBy,
			"failures":     e.Failures,
		})
	}
	return out
}

// startFlusher 定期把内存里的封禁记录写盘
func (b *banStore) startFlusher(stop <-chan struct{}) {
	t := time.NewTicker(banFlushInterval)
	go func() {
		defer t.Stop()
		for {
			select {
			case <-t.C:
				b.save()
			case <-stop:
				b.save()
				return
			}
		}
	}()
}

// ---------------------------------------------------------------- IP 解析

// clientIPForBan 取真实客户端 IP。
//
// trustProxy=false（默认）：只认 TCP 源地址 RemoteAddr。
// 原因是直连部署（路由器直接把端口映射到本机）时，下面那几个头客户端可以随便伪造，
// 信任它们等于让攻击者发一行 "X-Forwarded-For: 192.168.1.9" 就变成「局域网」，永不封禁。
//
// trustProxy=true：前面真的挂了 Cloudflare / Nginx 时才用，
// 按 CF-Connecting-IP → X-Real-IP → X-Forwarded-For（取第一个合法值）依次取。
func clientIPForBan(r *http.Request, trustProxy bool) string {
	if trustProxy {
		// 1) Cloudflare
		if v := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); v != "" {
			if net.ParseIP(v) != nil {
				return v
			}
		}
		// 2) Nginx 常用
		if v := strings.TrimSpace(r.Header.Get("X-Real-IP")); v != "" {
			if net.ParseIP(v) != nil {
				return v
			}
		}
		// 3) 标准链路：取第一个
		if v := r.Header.Get("X-Forwarded-For"); v != "" {
			for _, part := range strings.Split(v, ",") {
				p := strings.TrimSpace(part)
				if p == "" {
					continue
				}
				if ip := net.ParseIP(p); ip != nil {
					return p
				}
			}
		}
	}
	// 4) 直连：TCP 源地址
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return h
	}
	return r.RemoteAddr
}

// isLAN 局域网 / 本机地址：这些永远不封，避免把自己锁死
func isLAN(ip string) bool {
	p := net.ParseIP(ip)
	if p == nil {
		return false
	}
	if p.IsLoopback() || p.IsPrivate() || p.IsLinkLocalUnicast() {
		return true
	}
	// 0.0.0.0/8 与 IPv6 ULA 也视为内网
	if v4 := p.To4(); v4 != nil && v4[0] == 0 {
		return true
	}
	return false
}
