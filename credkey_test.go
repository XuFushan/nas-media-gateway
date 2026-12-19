package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCookieUID(t *testing.T) {
	cases := []struct {
		v    string
		want string
	}{
		{"UID=80001607_A1_1797174916; CID=111; SEID=222; KID=333", "80001607"},
		{"UID=80001607; CID=1", "80001607"},
		{"uid=80001607_A1_1; cid=1", "80001607"},
		{"CID=1; SEID=2; KID=3", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := cookieUID(c.v); got != c.want {
			t.Errorf("cookieUID(%q) = %q, want %q", c.v, got, c.want)
		}
	}
}

// 同一账号（不管凭据叫 Cookie_1 还是 Cookie_9、UID 带不带 _A1_ 后缀）→ 同一个稳定标识；
// 不同账号 → 不同标识；没有 UID → 回退凭据名。
func TestCredIdentStableAcrossRename(t *testing.T) {
	a := &Config{Cookies: []CookieEntry{
		{Name: "Cookie_1", Type: "115web", Value: "UID=80001607_A1_111; CID=1"},
		{Name: "Cookie_2", Type: "115ios", Value: "UID=80001607; CID=2"},
		{Name: "Cookie_3", Type: "115web", Value: "UID=90000001_A1_222; CID=3"},
		{Name: "Token_1", Type: "115open", Value: "u26kb.abc.def"},
		{Name: "Cookie_4", Type: "115web", Value: "x"},
	}}
	a.ActiveCookie = "Cookie_1"
	id1 := credIdent(a, "Cookie_1")
	if !strings.HasPrefix(id1, "u") || len(id1) != 13 {
		t.Fatalf("稳定标识格式不对: %q", id1)
	}
	if id2 := credIdent(a, "Cookie_2"); id2 != id1 {
		t.Errorf("同账号不同凭据应得到同一标识: %q vs %q", id2, id1)
	}
	if id3 := credIdent(a, "Cookie_3"); id3 == id1 {
		t.Errorf("不同账号不该得到同一标识")
	}
	if got := credIdent(a, "Token_1"); got != "Token_1" {
		t.Errorf("开放平台凭据应回退凭据名: %q", got)
	}
	if got := credIdent(a, "Cookie_4"); got != "Cookie_4" {
		t.Errorf("无 UID 的 cookie 应回退凭据名: %q", got)
	}
}

// 按稳定标识找回凭据：优先「生成时使用」的那条
func TestCredNameByStableKey(t *testing.T) {
	cfg := &Config{Cookies: []CookieEntry{
		{Name: "Cookie_1", Type: "115web", Value: "UID=80001607_A1_111; CID=1"},
		{Name: "Cookie_2", Type: "115ios", Value: "UID=80001607; CID=2"},
		{Name: "Cookie_3", Type: "115web", Value: "UID=90000001_A1_222; CID=3"},
	}}
	cfg.ActiveCookie = "Cookie_2"
	ident := credIdent(cfg, "Cookie_1")
	if got := credNameByStableKey(cfg, ident); got != "Cookie_2" {
		t.Errorf("应优先活动凭据 Cookie_2，实际 %q", got)
	}
	other := credIdent(cfg, "Cookie_3")
	if got := credNameByStableKey(cfg, other); got != "Cookie_3" {
		t.Errorf("应找到 Cookie_3，实际 %q", got)
	}
	if got := credNameByStableKey(cfg, "u000000000000"); got != "" {
		t.Errorf("不存在的标识应返回空，实际 %q", got)
	}
}

// strm 内容写的是账号稳定标识，改凭据名（同账号）内容完全不变；换账号才变
func TestBuildTreeContentUsesStableIdent(t *testing.T) {
	c1 := &Config{Cookies: []CookieEntry{{Name: "Cookie_1", Type: "115web", Value: "UID=80001607_A1_111; CID=1"}}}
	c1.ActiveCookie = "Cookie_1"
	c1.Strm.PublicBase = "http://nas:9527"
	c1.Auth.NoToken = true
	c2 := &Config{Cookies: []CookieEntry{{Name: "Cookie_9", Type: "115ios", Value: "UID=80001607_A1_999; CID=9"}}}
	c2.ActiveCookie = "Cookie_9"
	c2.Strm.PublicBase = "http://nas:9527"
	c2.Auth.NoToken = true
	c3 := &Config{Cookies: []CookieEntry{{Name: "Cookie_1", Type: "115web", Value: "UID=90000001_A1_111; CID=1"}}}
	c3.ActiveCookie = "Cookie_1"
	c3.Strm.PublicBase = "http://nas:9527"
	c3.Auth.NoToken = true

	p := "/电影/电影A (1997) - 2160p.mkv"
	u1 := buildTreeContent(c1, p)
	u2 := buildTreeContent(c2, p)
	u3 := buildTreeContent(c3, p)
	if u1 != u2 {
		t.Fatalf("同账号改名后 strm 内容不应变化:\n%s\n%s", u1, u2)
	}
	if u1 == u3 {
		t.Fatalf("换账号后 strm 内容应变化:\n%s", u1)
	}
	ident := credIdent(c1, "Cookie_1")
	if !strings.HasPrefix(u1, "http://nas:9527/api/strm/"+ident+"/") {
		t.Fatalf("URL 应使用稳定标识 %q: %s", ident, u1)
	}
	if strings.Contains(u1, "Cookie_1") {
		t.Fatalf("URL 里不应再出现凭据名: %s", u1)
	}
}

// 生成后改凭据名（同账号）再生成：内容不变 → 全部跳过，不触碰文件
func TestGenerateFromTreeStableIdentNoRewrite(t *testing.T) {
	dir, _ := os.MkdirTemp("", "stablegen")
	defer os.RemoveAll(dir)
	out := filepath.Join(dir, "strm")
	cfg := &Config{}
	cfg.Strm.PublicBase = "http://nas:9527"
	cfg.Strm.OutDir = out
	cfg.Strm.PlayMode = "path"
	cfg.Strm.Prune = false
	cfg.Auth.NoToken = true
	cfg.Cookies = []CookieEntry{{Name: "Cookie_1", Type: "115web", Value: "UID=80001607_A1_111; CID=1; SEID=2; KID=3"}}
	cfg.ActiveCookie = "Cookie_1"
	app := &App{cfgPath: filepath.Join(dir, "config.json"), cfg: cfg}
	app.phIndex = map[string]pathRef{}

	tree := filepath.Join(dir, "tree-1.txt")
	_ = os.WriteFile(tree, []byte("|——根目录\n| |-剧\n| | |-X.mkv\n| | |-Y.mkv\n"), 0o644)
	if _, err := app.generateFromTree(cfg, tree, ""); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(out, "剧", "X.strm")
	b1, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b1), "/api/strm/"+credIdent(cfg, "Cookie_1")+"/") {
		t.Fatalf("生成的 strm 应使用稳定标识: %q", b1)
	}

	// 模拟：界面里凭据改名 + 换个客户端重新扫码（账号还是同一个）
	cfg.Cookies = []CookieEntry{{Name: "Cookie_7", Type: "115ios", Value: "UID=80001607_A1_777; CID=7"}}
	cfg.ActiveCookie = "Cookie_7"
	stat, err := app.generateFromTree(cfg, tree, "")
	if err != nil {
		t.Fatal(err)
	}
	if stat.Skipped != 2 || stat.Changed != 0 || stat.Created != 0 || stat.Removed != 0 {
		t.Fatalf("同账号改名后再生成应全部跳过: skipped=%d changed=%d created=%d removed=%d",
			stat.Skipped, stat.Changed, stat.Created, stat.Removed)
	}
	b2, _ := os.ReadFile(f)
	if string(b1) != string(b2) {
		t.Fatalf("strm 内容被改写了:\n%s\n%s", b1, b2)
	}
	// 索引键也应是稳定标识，播放端按 URL 里的标识能命中
	key := pathRefKey(credIdent(cfg, "Cookie_7"), "/剧/X.mkv")
	if _, ok := app.getPathRef(key); !ok {
		t.Fatalf("路径索引应按稳定标识写入")
	}
}

// 老 strm 里的凭据名要继续能播放；新 strm 的稳定标识也能命中索引（不触发 115 调用）
func TestHandleStrmPathAcceptsStableAndLegacyIdent(t *testing.T) {
	cfg := &Config{}
	cfg.Auth.NoToken = true
	cfg.Cookies = []CookieEntry{{Name: "Cookie_2", Type: "115web", Value: "UID=80001607_A1_111; CID=1"}}
	cfg.ActiveCookie = "Cookie_2"
	app := &App{noFileLog: true, cfg: cfg}
	app.phIndex = map[string]pathRef{}

	// 新 URL：稳定标识
	ident := credIdent(cfg, "Cookie_2")
	newKey := pathRefKey(ident, "/剧/X.mkv")
	app.phIndex[newKey] = pathRef{Path: "/剧/X.mkv", PC: "pc1"}
	// 老 URL：凭据名
	oldKey := pathRefKey("Cookie_2", "/剧/Y.mkv")
	app.phIndex[oldKey] = pathRef{Path: "/剧/Y.mkv", PC: "pc2"}

	for _, u := range []string{
		"/api/strm/" + ident + "/%E5%89%A7/X.mkv",
		"/api/strm/Cookie_2/%E5%89%A7/Y.mkv",
	} {
		rec := httptest.NewRecorder()
		r := httptest.NewRequest("GET", u, nil)
		r.RemoteAddr = "192.168.5.20:5000"
		app.handleStrmPath(rec, r)
		// 索引命中后走 servePlay；测试里没有开放平台凭据 → 503。
		// 只要不是 400/404/502，就说明凭据标识被接受且索引命中了。
		if rec.Code != 503 {
			t.Errorf("%s 应命中索引进入 servePlay（期望 503），实际 %d: %s", u, rec.Code, rec.Body.String())
		}
	}
}

// 归属/清理解析必须仍能从带稳定标识的 URL 取出网盘路径
func TestStrmRemotePathWithStableIdent(t *testing.T) {
	u := "http://nas:9527/api/strm/u0123456789ab/剧/X.mkv?k=tok&e=1&s=2"
	if got := strmRemotePath(u); got != "/剧/X.mkv" {
		t.Fatalf("strmRemotePath = %q", got)
	}
}
