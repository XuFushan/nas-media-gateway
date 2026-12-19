package main

import (
	"fmt"
	"net"
	"net/http"
	"strings"
)

// humanBytes 把字节数变成好读的形式
func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// clientDesc 客户端描述：IP + 简化 UA
func clientDesc(r *http.Request) string {
	ua := r.UserAgent()
	if ua == "" {
		ua = "无 UA"
	}
	if len(ua) > 60 {
		ua = truncateUTF8(ua, 60) + "…"
	}
	return ua + "｜" + clientIP(r)
}

func clientIP(r *http.Request) string {
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return h
	}
	return r.RemoteAddr
}

// isClientAbort 判断是不是播放器自己断开（探测/跳转/切换音轨都会这样，属正常）
func isClientAbort(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	for _, k := range []string{"context canceled", "broken pipe", "connection reset by peer", "use of closed network connection"} {
		if strings.Contains(s, k) {
			return true
		}
	}
	return false
}

// activeClient 生成 / 目录浏览 / 测试连接用的客户端（永远是网页 cookie）
func (a *App) activeClient(cfg *Config) *C115 {
	return newC115ByName(cfg, cfg.genCookieName())
}

// truncate 按字节上限截断日志/错误文本，但保证不切断 UTF-8 字符。
// 直接 s[:n] 会把中文砍成半个字节序列，日志文件里就会出现非法 UTF-8，
// 导出后用严格的编辑器/工具打开会报乱码。
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return truncateUTF8(s, n) + "…"
}

// isMaskValue 判断一个值是不是界面上回传的「掩码占位符」。
// 掩码可能由 * / • / … 组成，任何这种情况都必须当作「不修改」，
// 否则保存一次就把真实密钥覆盖成 *** 了。
func isMaskValue(v string) bool {
	s := strings.TrimSpace(v)
	if s == "" {
		return true
	}
	// 界面回传的掩码形如 "b59b36…****"，包含省略号或连续星号
	if strings.Contains(s, "…") || strings.Contains(s, "****") || strings.Contains(s, "••••") {
		return true
	}
	for _, r := range s {
		switch r {
		case '*', '•', '…', '.':
		default:
			return false
		}
	}
	return true
}
