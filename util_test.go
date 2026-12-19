package main

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// 日志/错误文本的截断必须按字符走：直接 s[:n] 会把中文砍成半个字节序列，
// 日志文件里就出现非法 UTF-8，导出后用严格编码的编辑器打开会报乱码。
func TestTruncateKeepsUTF8Valid(t *testing.T) {
	s := strings.Repeat("电影", 40) // 240 字节，全是 3 字节汉字
	for _, n := range []int{1, 2, 3, 4, 5, 7, 10, 50, 239} {
		got := truncate(s, n)
		if !utf8.ValidString(got) {
			t.Fatalf("truncate(n=%d) 产生了非法 UTF-8", n)
		}
		if !strings.HasSuffix(got, "…") {
			t.Fatalf("truncate(n=%d) 应该带省略号: %q", n, got)
		}
	}
	if got := truncate("短", 10); got != "短" {
		t.Fatalf("短字符串不该被截断: %q", got)
	}
}

// 302 日志里的路径、客户端 UA 截断同理
func TestLogFieldTruncateKeepsUTF8Valid(t *testing.T) {
	path := "/api/strm/Cookie_2/" + strings.Repeat("动画电影/", 20)
	if len(path) > 90 {
		got := truncateUTF8(path, 90) + "…"
		if !utf8.ValidString(got) {
			t.Fatalf("路径截断产生非法 UTF-8: %q", got)
		}
	}
	ua := strings.Repeat("电影客户端", 20)
	if len(ua) > 60 {
		got := truncateUTF8(ua, 60) + "…"
		if !utf8.ValidString(got) {
			t.Fatalf("UA 截断产生非法 UTF-8: %q", got)
		}
	}
}
