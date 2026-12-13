package main

import "testing"

// 开放平台 token 不能当「生成时使用」：否则导出接口会拿 Bearer 去请求网页接口，
// 115 返回「登录超时」(990001)。回归测试见 alpha.62 的线上故障。
func TestActiveCredNameSkipsOpenCredential(t *testing.T) {
	cfg := &Config{
		Cookies: []CookieEntry{
			{Name: "Cookie_1", Type: "115open", Value: "u26kb.refresh.token"},
			{Name: "Cookie_2", Type: "115ios", Value: "UID=1; CID=2; SEID=3; KID=4"},
		},
		ActiveCookie: "Cookie_1",
	}
	if got := activeCredName(cfg); got != "Cookie_2" {
		t.Fatalf("activeCredName = %q, want Cookie_2", got)
	}
}

func TestActiveCredNameKeepsWebCookie(t *testing.T) {
	cfg := &Config{
		Cookies: []CookieEntry{
			{Name: "Cookie_1", Type: "115open", Value: "u26kb.x.y"},
			{Name: "Cookie_2", Type: "115web", Value: "UID=1; CID=2"},
			{Name: "Cookie_3", Type: "115ios", Value: "UID=9; CID=9"},
		},
		ActiveCookie: "Cookie_2",
	}
	if got := activeCredName(cfg); got != "Cookie_2" {
		t.Fatalf("activeCredName = %q, want Cookie_2", got)
	}
}

func TestActiveCredNameEmptyConfig(t *testing.T) {
	if got := activeCredName(nil); got != "" {
		t.Fatalf("activeCredName(nil) = %q, want empty", got)
	}
}
