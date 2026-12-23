package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type libRefreshCall struct {
	ID    string
	Query url.Values
}

// fakeEmbyState 一个够用的假 Emby：提供媒体库列表、单库 Refresh、整库 Refresh。
type fakeEmbyState struct {
	mu               sync.Mutex
	libs             []embyLibraryInfo
	libsStatus       int // 0 表示 200
	libRefreshes     []libRefreshCall
	libRefreshStatus int // 0 表示 204
	refreshCount     int
	refreshStatus    int // 0 表示 204
	lastToken        string
}

func newFakeEmby(t *testing.T, st *fakeEmbyState) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		defer st.mu.Unlock()
		st.lastToken = r.Header.Get("X-Emby-Token")
		switch {
		case r.Method == "GET" && r.URL.Path == "/emby/Library/VirtualFolders":
			if st.libsStatus != 0 {
				w.WriteHeader(st.libsStatus)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(st.libs)
		case r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/emby/Items/") && strings.HasSuffix(r.URL.Path, "/Refresh"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/emby/Items/"), "/Refresh")
			st.libRefreshes = append(st.libRefreshes, libRefreshCall{ID: id, Query: r.URL.Query()})
			if st.libRefreshStatus != 0 {
				w.WriteHeader(st.libRefreshStatus)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == "POST" && r.URL.Path == "/emby/Library/Refresh":
			st.refreshCount++
			if st.refreshStatus != 0 {
				w.WriteHeader(st.refreshStatus)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
}

func appLogsContain(a *App, sub string) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	for _, l := range a.logs {
		if strings.Contains(l, sub) {
			return true
		}
	}
	return false
}

// 本地 → Emby 路径/前缀换算 + 受影响媒体库：多库、多挂载、库外路径、越界路径。
func TestEmbyOutDirPrefixAndAffectedLibraries(t *testing.T) {
	out := t.TempDir()
	for _, d := range []string{"电影/华语电影", "电视剧/日番", "综艺"} {
		if err := os.MkdirAll(filepath.Join(out, filepath.FromSlash(d)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	libs := []embyLibraryInfo{
		{Name: "华语电影", ItemID: "3", Locations: []string{"/mnt/strm/电影/华语电影"}},
		{Name: "日番", ItemID: "27288", Locations: []string{"/mnt/strm/电视剧/日番"}},
	}
	cfg := &Config{}
	cfg.Strm.OutDir = out

	if got := embyOutDirPrefix(cfg, EmbyServer{Name: "s"}, libs); got != "/mnt/strm" {
		t.Fatalf("自动探测前缀 = %q, want /mnt/strm", got)
	}
	// 显式 strm_prefix 优先，且容忍尾部斜杠
	if got := embyOutDirPrefix(cfg, EmbyServer{Name: "s", StrmPrefix: "/data/strm/"}, libs); got != "/data/strm" {
		t.Fatalf("显式前缀 = %q, want /data/strm", got)
	}
	// 本地找不到任何对应目录 → 不能瞎猜，返回空让调用方回退全量
	cfgEmpty := &Config{}
	cfgEmpty.Strm.OutDir = t.TempDir()
	if got := embyOutDirPrefix(cfgEmpty, EmbyServer{}, libs); got != "" {
		t.Fatalf("无匹配时应返回空，得到 %q", got)
	}

	created := []string{
		filepath.Join(out, "电影", "华语电影", "某片 (2020)", "x.strm"),
		filepath.Join(out, "电影", "华语电影", "另一部 (2021)", "x2.strm"), // 同一个库，应去重
		filepath.Join(out, "综艺", "不在任何库", "z.strm"),                // 库外：忽略，不算 unmapped
	}
	removed := []string{filepath.Join(out, "电视剧", "日番", "某剧", "y.strm")}
	affected, unmapped := embyAffectedLibraries(cfg, libs, "/mnt/strm", created, removed)
	if unmapped != 0 {
		t.Fatalf("unmapped=%d, want 0", unmapped)
	}
	if len(affected) != 2 {
		t.Fatalf("affected=%v, want 2 个库（华语电影 + 日番）", affected)
	}
	if affected[0].ItemID != "3" || affected[1].ItemID != "27288" {
		t.Fatalf("受影响库不对: %+v", affected)
	}
	// 只有库外路径 → 不受影响
	if got, _ := embyAffectedLibraries(cfg, libs, "/mnt/strm", []string{filepath.Join(out, "综艺", "z.strm")}, nil); len(got) != 0 {
		t.Fatalf("库外路径不该命中任何库: %+v", got)
	}
	// 本地路径不在 OutDir 下 → unmapped，调用方应回退整库刷新
	if _, un := embyAffectedLibraries(cfg, libs, "/mnt/strm", []string{"/elsewhere/x.strm"}, nil); un != 1 {
		t.Fatalf("越界路径应计 unmapped=1，得到 %d", un)
	}
}

func TestNotifyEmbyChangesTargeted(t *testing.T) {
	out := t.TempDir()
	if err := os.MkdirAll(filepath.Join(out, "电影", "华语电影"), 0o755); err != nil {
		t.Fatal(err)
	}
	st := &fakeEmbyState{libs: []embyLibraryInfo{{Name: "华语电影", ItemID: "3", Locations: []string{"/mnt/strm/电影/华语电影"}}}}
	srv := newFakeEmby(t, st)
	defer srv.Close()

	cfg := &Config{}
	cfg.Strm.OutDir = out
	cfg.Emby.Servers = []EmbyServer{{Name: "emby", URL: srv.URL, APIKey: "k", Enabled: true}}
	a := &App{cfgPath: filepath.Join(t.TempDir(), "config.json"), cfg: cfg, noFileLog: true}

	created := filepath.Join(out, "电影", "华语电影", "a", "x.strm")
	removed := filepath.Join(out, "电影", "华语电影", "b", "y.strm")
	a.notifyEmbyChanges(cfg, []string{created}, []string{removed})

	st.mu.Lock()
	calls := append([]libRefreshCall(nil), st.libRefreshes...)
	nRef := st.refreshCount
	tok := st.lastToken
	st.mu.Unlock()

	if len(calls) != 1 {
		t.Fatalf("同一库里的多个变化只应刷 1 次该库，实际 %d 次: %+v", len(calls), calls)
	}
	if calls[0].ID != "3" {
		t.Errorf("刷新的库 ItemId = %q, want 3", calls[0].ID)
	}
	q := calls[0].Query
	for k, want := range map[string]string{
		"Recursive": "true", "MetadataRefreshMode": "Default", "ImageRefreshMode": "Default",
		"ReplaceAllMetadata": "false", "ReplaceAllImages": "false",
	} {
		if q.Get(k) != want {
			t.Errorf("查询参数 %s = %q, want %q", k, q.Get(k), want)
		}
	}
	if nRef != 0 {
		t.Fatalf("单库刷新成功时不应再整库刷新，实际 refresh=%d", nRef)
	}
	if tok != "k" {
		t.Errorf("应带 X-Emby-Token，实际 %q", tok)
	}
	if !appLogsContain(a, "已通知 Emby 刷新变化的媒体库") || !appLogsContain(a, "华语电影") {
		t.Errorf("缺少成功日志: %v", a.logs)
	}

	// 变化路径不在任何媒体库下 → 不刷任何库、也不整库刷新
	a.notifyEmbyChanges(cfg, []string{filepath.Join(out, "其他", "z.strm")}, nil)
	st.mu.Lock()
	nLib, nRef2 := len(st.libRefreshes), st.refreshCount
	st.mu.Unlock()
	if nLib != 1 || nRef2 != 0 {
		t.Fatalf("库外变化应无动作：libRefreshes=%d(原 1) refresh=%d", nLib, nRef2)
	}
}

func TestNotifyEmbyChangesFallbackToFullRefresh(t *testing.T) {
	out := t.TempDir()
	if err := os.MkdirAll(filepath.Join(out, "电影", "华语电影"), 0o755); err != nil {
		t.Fatal(err)
	}
	created := filepath.Join(out, "电影", "华语电影", "a", "x.strm")
	libs := []embyLibraryInfo{{Name: "华语电影", ItemID: "3", Locations: []string{"/mnt/strm/电影/华语电影"}}}

	cases := []struct {
		name            string
		libRefreshState int
		libsStatus      int
		refreshState    int
		wantLibRefresh  int
		wantFullRefresh int
		wantLog         string
		notWantLog      string
	}{
		{"媒体库列表读取失败→整库刷新", 0, 500, 0, 0, 1, "回退全库刷新", ""},
		{"单库刷新返回 500→整库刷新", 500, 0, 0, 1, 1, "回退全库刷新", ""},
		{"回退刷新也失败(401)→记错不记成功", 500, 0, 401, 1, 1, "Emby 刷新失败", "已触发 1 台 Emby 刷新媒体库"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := &fakeEmbyState{
				libs:             libs,
				libRefreshStatus: tc.libRefreshState,
				libsStatus:       tc.libsStatus,
				refreshStatus:    tc.refreshState,
			}
			srv := newFakeEmby(t, st)
			defer srv.Close()
			cfg := &Config{}
			cfg.Strm.OutDir = out
			cfg.Emby.Servers = []EmbyServer{{Name: "emby", URL: srv.URL, APIKey: "k", Enabled: true}}
			a := &App{cfgPath: filepath.Join(t.TempDir(), "config.json"), cfg: cfg, noFileLog: true}
			a.notifyEmbyChanges(cfg, []string{created}, nil)

			st.mu.Lock()
			nLib, nRef := len(st.libRefreshes), st.refreshCount
			st.mu.Unlock()
			if nLib != tc.wantLibRefresh || nRef != tc.wantFullRefresh {
				t.Fatalf("libRefreshes=%d(期望 %d) fullRefresh=%d(期望 %d)", nLib, tc.wantLibRefresh, nRef, tc.wantFullRefresh)
			}
			if !appLogsContain(a, tc.wantLog) {
				t.Errorf("日志里应包含 %q，实际: %v", tc.wantLog, a.logs)
			}
			if tc.notWantLog != "" && appLogsContain(a, tc.notWantLog) {
				t.Errorf("日志里不该出现 %q，实际: %v", tc.notWantLog, a.logs)
			}
		})
	}
}

// 端到端：generateFromTree 只把真正新增/删除涉及的媒体库挑出来刷新（去重、不整库），内容不变不通知。
func TestGenerateFromTreeNotifiesChangedPaths(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "strm")
	cfg := &Config{}
	cfg.Strm.PublicBase = "http://nas:9527"
	cfg.Strm.OutDir = out
	cfg.Strm.PlayMode = "path"
	cfg.Strm.Prune = true
	cfg.Auth.NoToken = true
	cfg.Cookies = []CookieEntry{{Name: "Cookie_2", Type: "115web", Value: "x"}}
	cfg.ActiveCookie = "Cookie_2"

	st := &fakeEmbyState{libs: []embyLibraryInfo{{Name: "剧集", ItemID: "26688", Locations: []string{"/mnt/strm/剧"}}}}
	srv := newFakeEmby(t, st)
	defer srv.Close()
	cfg.Emby.Servers = []EmbyServer{{Name: "emby", URL: srv.URL, APIKey: "k", Enabled: true}}

	app := &App{cfgPath: filepath.Join(dir, "config.json"), cfg: cfg, noFileLog: true}
	app.phIndex = map[string]pathRef{}

	writeTree := func(name string, lines ...string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// 首次：一个库新增 2 条 → 只刷这个库一次
	t1 := writeTree("tree-1.txt", "|——根目录", "| |-剧", "| | |-A.mkv", "| | |-B.mkv")
	if _, err := app.generateFromTree(cfg, t1, ""); err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	nLib1, nRef1 := len(st.libRefreshes), st.refreshCount
	id1 := ""
	if nLib1 > 0 {
		id1 = st.libRefreshes[0].ID
	}
	st.mu.Unlock()
	if nLib1 != 1 || id1 != "26688" {
		t.Fatalf("首次生成应只刷「剧集」库 1 次：calls=%d id=%q", nLib1, id1)
	}
	if nRef1 != 0 {
		t.Fatalf("目标刷新成功时不应整库刷新，实际 %d", nRef1)
	}
	if !appLogsContain(app, "已通知 Emby 刷新变化的媒体库") || !appLogsContain(app, "剧集") {
		t.Errorf("缺少成功日志: %v", app.logs)
	}

	// 第二次内容没变：不应再发任何通知（无论 targeted 还是全量）
	if _, err := app.generateFromTree(cfg, t1, t1); err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	if len(st.libRefreshes) != 1 || st.refreshCount != 0 {
		t.Fatalf("无变化的一轮不该通知：libRefreshes=%d full=%d", len(st.libRefreshes), st.refreshCount)
	}
	st.mu.Unlock()

	// 第三次：B 没了、新增 C（仍在同一个库）→ 再刷该库一次（仍不整库）
	t2 := writeTree("tree-2.txt", "|——根目录", "| |-剧", "| | |-A.mkv", "| | |-C.mkv")
	if _, err := app.generateFromTree(cfg, t2, t1); err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	nLib3, nRef3 := len(st.libRefreshes), st.refreshCount
	st.mu.Unlock()
	if nLib3 != 2 || nRef3 != 0 {
		t.Fatalf("第三轮应再刷同一库一次、不整库刷新：libRefreshes=%d full=%d", nLib3, nRef3)
	}
}

// refreshEmby 必须看 HTTP 状态码：401/500 不能记成「已触发刷新」。
func TestRefreshEmbyChecksHTTPStatus(t *testing.T) {
	st := &fakeEmbyState{refreshStatus: 500}
	srv := newFakeEmby(t, st)
	defer srv.Close()
	cfg := &Config{}
	cfg.Emby.Servers = []EmbyServer{{Name: "emby", URL: srv.URL, APIKey: "k", Enabled: true}}
	a := &App{cfgPath: filepath.Join(t.TempDir(), "config.json"), cfg: cfg, noFileLog: true}

	a.refreshEmby(cfg)
	if !appLogsContain(a, "Emby 刷新失败") || appLogsContain(a, "已触发 1 台 Emby") {
		t.Fatalf("500 应记失败且不记成功，日志: %v", a.logs)
	}
	st.mu.Lock()
	st.refreshStatus = 0
	st.mu.Unlock()
	a.refreshEmby(cfg)
	if !appLogsContain(a, "已触发 1 台 Emby 刷新媒体库") {
		t.Fatalf("204 应记成功，日志: %v", a.logs)
	}
}
