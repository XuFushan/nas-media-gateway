package main

import (
	"encoding/binary"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"
)

// 造一棵 UTF-8 的树（与 115 导出格式一致）
func sampleTree() string {
	return strings.Join([]string{
		"|——根目录",
		"| |-电视剧",
		"| | |-某剧 (2020)",
		"| | | |-S01E01.mkv",
		"| | | |-S01E02.mkv",
		"| | | |-说明.txt",
		"| |-电影",
		"| | |-电影A (1997) - 2160p.mkv",
		"| |-空目录",
	}, "\n") + "\n"
}

func TestParseTreeBasic(t *testing.T) {
	got := parseTree([]byte(sampleTree()))
	want := []string{
		"/电视剧/某剧 (2020)/S01E01.mkv",
		"/电视剧/某剧 (2020)/S01E02.mkv",
		"/电视剧/某剧 (2020)/说明.txt",
		"/电影/电影A (1997) - 2160p.mkv",
	}
	if len(got) != len(want) {
		t.Fatalf("文件数 = %d, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestParseTreeUTF16(t *testing.T) {
	var b []byte
	b = append(b, 0xFF, 0xFE) // BOM
	for _, u := range utf16.Encode([]rune(sampleTree())) {
		var pair [2]byte
		binary.LittleEndian.PutUint16(pair[:], u)
		b = append(b, pair[0], pair[1])
	}
	got := parseTree(b)
	if len(got) != 4 {
		t.Fatalf("UTF-16 解析出 %d 个文件, want 4: %v", len(got), got)
	}
	if got[0] != "/电视剧/某剧 (2020)/S01E01.mkv" {
		t.Errorf("首个路径 = %q", got[0])
	}
}

func TestVideoPathsFilter(t *testing.T) {
	in := []string{"/a.mkv", "/b.txt", "/c.MP4", "/d.nfo", "/e.strm", "/f.m2ts"}
	got := videoPaths(in)
	want := []string{"/a.mkv", "/c.MP4", "/f.m2ts"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("videoPaths = %v, want %v", got, want)
	}
}

func TestTargetForAndContentShape(t *testing.T) {
	c := &Config{}
	c.Strm.PublicBase = "http://nas:9527/"
	c.Strm.OutDir = "/data/strm"
	c.Strm.PlayMode = "path"
	c.Auth.NoToken = true
	c.Cookies = []CookieEntry{{Name: "Cookie_2", Type: "115web", Value: "x"}}
	c.ActiveCookie = "Cookie_2"

	p := "/电影/电影A (1997) - 2160p.mkv"
	content := buildTreeContent(c, p)
	if !strings.HasPrefix(content, "http://nas:9527/api/strm/Cookie_2/") {
		t.Fatalf("内容不对: %s", content)
	}
	if !strings.Contains(content, " ") {
		t.Errorf("空格应原样保留: %s", content)
	}
	if !strings.HasSuffix(content, ".mkv") {
		t.Errorf("扩展名丢了: %s", content)
	}
	target := targetFor("/data/strm", p)
	if target != "/data/strm/电影/电影A (1997) - 2160p.strm" {
		t.Errorf("target = %q", target)
	}
}

// 同名不同扩展名不能互相覆盖（见 TestLocalTargetForSiblings / TestGenerateFromTreeSameNameDifferentExt）

// 115 导出的树第一层是"被导出的文件夹自己"，必须剥掉
func TestStripRootLevel(t *testing.T) {
	in := []string{"/云下载/A/1.mkv", "/云下载/B.mkv"}
	got := stripRootLevel(in, "/云下载")
	if len(got) != 2 || got[0] != "/A/1.mkv" || got[1] != "/B.mkv" {
		t.Fatalf("strip 结果 = %v", got)
	}
	// 根目录在网盘里被改名：配置名对不上，但所有路径共享同一个第一层 → 按位置剥
	renamed := stripRootLevel(in, "/Media")
	if len(renamed) != 2 || renamed[0] != "/A/1.mkv" || renamed[1] != "/B.mkv" {
		t.Fatalf("改名后应按位置剥: %v", renamed)
	}
	// 第一层不统一就不剥（宁可保持原样，也不写错地址）
	mixed := stripRootLevel([]string{"/云下载/A.mkv", "/别的/B.mkv"}, "/云下载")
	if mixed[0] != "/云下载/A.mkv" {
		t.Fatalf("混合情况不该剥: %v", mixed)
	}
}

// 开启播放签名后 e=/s= 每次生成都不同，比较必须忽略它们，
// 否则「跳过」永远不成立：每轮全量重写 + 触发 Emby 全库扫描。
func TestSameStrmIgnoresSignature(t *testing.T) {
	a := "http://nas:9527/api/strm/Cookie_2/剧/X.mkv?e=111&s=aaaa"
	b := "http://nas:9527/api/strm/Cookie_2/剧/X.mkv?e=222&s=bbbb"
	if !sameStrm(a, b) {
		t.Fatal("签名参数不同但目标相同，应视为同一条")
	}
	c := "http://nas:9527/api/strm/Cookie_2/剧/Y.mkv?e=111&s=aaaa"
	if sameStrm(a, c) {
		t.Fatal("不同目标不能视为同一条")
	}
	d := "http://nas:9527/api/strm/Cookie_2/剧/X.mkv?k=tok&e=111&s=aaaa"
	if sameStrm(a, d) {
		t.Fatal("业务参数 k 不同应视为不同")
	}
	if !sameStrm("http://nas:9527/api/strm/Cookie_2/剧/X.mkv", a) {
		t.Fatal("未签名的旧文件与签名版应视为同一条")
	}
}

// 生成端（带前导 /）与播放端（无前导 /）必须算出同一个索引键，
// 否则生成时预置的 pickcode 永远命中不了，每次播放都白跑几次列目录。
func TestPathRefKeyNormalizes(t *testing.T) {
	if pathRefKey("Cookie_2", "/剧/X.mkv") != pathRefKey("Cookie_2", "剧/X.mkv") {
		t.Fatal("前导 / 不同不应产生不同索引键")
	}
	if pathRefKey("Cookie_2", "/剧/X.mkv") == pathRefKey("Cookie_3", "/剧/X.mkv") {
		t.Fatal("不同凭据必须区分")
	}
}

// 换端口 / 换对外地址 / 换凭据之后的重新生成：必须原地覆盖裸名，
// 不能因为 URL 变了就另起一份 X.mkv.strm（线上出现过 6000+ 重复）。
func TestGenerateOverwritesAfterBaseChange(t *testing.T) {
	dir, _ := os.MkdirTemp("", "treegen")
	defer os.RemoveAll(dir)
	out := filepath.Join(dir, "strm")
	cfg := &Config{}
	cfg.Strm.PublicBase = "http://nas:9537"
	cfg.Strm.OutDir = out
	cfg.Strm.PlayMode = "path"
	cfg.Strm.Prune = true
	cfg.Auth.NoToken = true
	cfg.Cookies = []CookieEntry{{Name: "Cookie_2", Type: "115ios", Value: "x"}}
	cfg.ActiveCookie = "Cookie_2"
	app := &App{cfgPath: filepath.Join(dir, "config.json"), cfg: cfg}
	app.phIndex = map[string]pathRef{}

	// 模拟旧产物：旧端口 9527 + 旧路径前缀 /Media
	_ = os.MkdirAll(filepath.Join(out, "剧"), 0o755)
	_ = os.WriteFile(filepath.Join(out, "剧", "X.strm"),
		[]byte("http://nas:9527/api/strm/Cookie_1/Media/剧/X.mkv\n"), 0o644)

	tree := filepath.Join(dir, "t.txt")
	_ = os.WriteFile(tree, []byte("|——根目录\n| |-剧\n| | |-X.mkv\n"), 0o644)
	stat, err := app.generateFromTree(cfg, tree, "")
	if err != nil {
		t.Fatal(err)
	}
	if stat.Created != 0 || stat.Changed != 1 {
		t.Fatalf("应原地覆盖: created=%d changed=%d", stat.Created, stat.Changed)
	}
	if _, err := os.Stat(filepath.Join(out, "剧", "X.mkv.strm")); !os.IsNotExist(err) {
		t.Fatal("不该产生 X.mkv.strm 重复文件")
	}
	b, _ := os.ReadFile(filepath.Join(out, "剧", "X.strm"))
	if !strings.HasSuffix(strings.TrimSpace(string(b)), "/剧/X.mkv") {
		t.Fatalf("覆盖后内容不对: %s", b)
	}
}

func TestGenerateFromTreeAddRemove(t *testing.T) {
	dir, _ := os.MkdirTemp("", "treegen")
	defer os.RemoveAll(dir)
	out := filepath.Join(dir, "strm")
	cfg := &Config{}
	cfg.Strm.PublicBase = "http://nas:9527"
	cfg.Strm.OutDir = out
	cfg.Strm.PlayMode = "path"
	cfg.Strm.Prune = true
	cfg.Auth.NoToken = true
	cfg.Cookies = []CookieEntry{{Name: "Cookie_2", Type: "115web", Value: "x"}}
	cfg.ActiveCookie = "Cookie_2"

	app := &App{cfgPath: filepath.Join(dir, "config.json"), cfg: cfg}
	app.phIndex = map[string]pathRef{}

	writeTree := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	t1 := writeTree("tree-1.txt", strings.Join([]string{
		"|——根目录",
		"| |-剧",
		"| | |-A.mkv",
		"| | |-B.mkv",
	}, "\n"))
	stat, err := app.generateFromTree(cfg, t1, "")
	if err != nil {
		t.Fatal(err)
	}
	if stat.Created != 2 || stat.Removed != 0 {
		t.Fatalf("第一次: created=%d removed=%d, want 2/0", stat.Created, stat.Removed)
	}

	// 第二次：B 没了，换成 C
	t2 := writeTree("tree-2.txt", strings.Join([]string{
		"|——根目录",
		"| |-剧",
		"| | |-A.mkv",
		"| | |-C.mkv",
	}, "\n"))
	stat, err = app.generateFromTree(cfg, t2, t1)
	if err != nil {
		t.Fatal(err)
	}
	if stat.Created != 1 || stat.Removed != 1 {
		t.Fatalf("第二次: created=%d removed=%d, want 1/1", stat.Created, stat.Removed)
	}
	if _, err := os.Stat(filepath.Join(out, "剧", "B.strm")); !os.IsNotExist(err) {
		t.Errorf("B.strm 应该被删掉")
	}
	if _, err := os.Stat(filepath.Join(out, "剧", "C.strm")); err != nil {
		t.Errorf("C.strm 应该存在: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "剧", "A.strm")); err != nil {
		t.Errorf("A.strm 应该还在: %v", err)
	}
}

// 结构变化：以新树为准，旧结构全部清掉（移入回收站）
func TestGenerateFromTreeStructureChange(t *testing.T) {
	dir, _ := os.MkdirTemp("", "treegen")
	defer os.RemoveAll(dir)
	out := filepath.Join(dir, "strm")
	cfg := &Config{}
	cfg.Strm.PublicBase = "http://nas:9527"
	cfg.Strm.OutDir = out
	cfg.Strm.PlayMode = "path"
	cfg.Strm.Prune = true
	cfg.Strm.RootName = "/云下载"
	cfg.Auth.NoToken = true
	cfg.Cookies = []CookieEntry{{Name: "Cookie_2", Type: "115web", Value: "x"}}
	cfg.ActiveCookie = "Cookie_2"
	app := &App{cfgPath: filepath.Join(dir, "config.json"), cfg: cfg}
	app.phIndex = map[string]pathRef{}

	var old []string
	old = append(old, "|——根目录", "| |-云下载", "| | |-旧剧")
	for i := 0; i < 10; i++ {
		old = append(old, "| | | |-E"+string(rune('A'+i))+".mkv")
	}
	t1 := filepath.Join(dir, "tree-1.txt")
	_ = os.WriteFile(t1, []byte(strings.Join(old, "\n")), 0o644)
	if _, err := app.generateFromTree(cfg, t1, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(out, "旧剧", "EA.strm")); err != nil {
		t.Fatalf("应该剥掉第一层后生成 /旧剧/EA.strm: %v", err)
	}

	// 结构完全不同：换成另一棵目录
	t2 := filepath.Join(dir, "tree-2.txt")
	_ = os.WriteFile(t2, []byte(strings.Join([]string{
		"|——根目录", "| |-云下载", "| | |-新剧", "| | | |-X.mkv", "| | | |-Y.mkv",
	}, "\n")), 0o644)
	stat, err := app.generateFromTree(cfg, t2, t1)
	if err != nil {
		t.Fatal(err)
	}
	if stat.Created != 2 || stat.Removed != 10 {
		t.Fatalf("created=%d removed=%d, want 2/10", stat.Created, stat.Removed)
	}
	// 旧结构必须清掉
	if _, err := os.Stat(filepath.Join(out, "旧剧", "EA.strm")); !os.IsNotExist(err) {
		t.Errorf("旧结构的 strm 应该被清掉")
	}
	// 但必须能在回收站里找回
	trashRoot := filepath.Join(dir, "trash")
	found := false
	_ = filepath.WalkDir(trashRoot, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, "EA.strm") {
			found = true
		}
		return nil
	})
	if !found {
		t.Errorf("被清理的 strm 应该能在回收站找到")
	}
	if _, err := os.Stat(filepath.Join(out, "新剧", "X.strm")); err != nil {
		t.Errorf("新结构的 strm 应该生成: %v", err)
	}
}

// 清理旧 strm：只删我们自己写的，不动用户文件
func TestPruneStaleOnlyOurs(t *testing.T) {
	dir, _ := os.MkdirTemp("", "treegen")
	defer os.RemoveAll(dir)
	out := filepath.Join(dir, "strm")
	_ = os.MkdirAll(filepath.Join(out, "旧目录"), 0o755)
	cfg := &Config{}
	cfg.Strm.PublicBase = "http://nas:9527"
	cfg.Strm.OutDir = out
	cfg.Strm.PlayMode = "path"
	cfg.Strm.Prune = true
	cfg.Auth.NoToken = true
	cfg.Cookies = []CookieEntry{{Name: "Cookie_2", Type: "115web", Value: "x"}}
	cfg.ActiveCookie = "Cookie_2"
	app := &App{cfgPath: filepath.Join(dir, "config.json"), cfg: cfg}
	app.phIndex = map[string]pathRef{}

	ours := filepath.Join(out, "旧目录", "old.strm")
	_ = os.WriteFile(ours, []byte("http://nas:9527/api/strm/Cookie_2/%E6%97%A7.mkv\n"), 0o644)
	foreign := filepath.Join(out, "旧目录", "user.strm")
	_ = os.WriteFile(foreign, []byte("http://别人的地址/x.mkv\n"), 0o644)

	n := app.pruneStale(cfg, map[string]bool{}, "")
	if len(n) != 1 {
		t.Fatalf("应该清掉 1 个旧 strm，实际 %d", len(n))
	}
	if _, err := os.Stat(ours); !os.IsNotExist(err) {
		t.Errorf("我们生成的旧 strm 应该被删")
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Errorf("用户自己的 strm 不能被删: %v", err)
	}
}

// 二次编码的路径要能解回来（Go 已解一层，这里处理剩下的 %XX）
func TestDecodeExtraEncoded(t *testing.T) {
	in := "%E7%94%B5%E5%BD%B1/Dog%20Day.mkv"
	dec, ok := decodeExtraEncoded(in)
	if !ok {
		t.Fatalf("应识别为多余编码")
	}
	if dec != "电影/Dog Day.mkv" {
		t.Fatalf("解码结果 = %q", dec)
	}
	if _, ok := decodeExtraEncoded("/电影/普通.mkv"); ok {
		t.Errorf("普通路径不应被解码")
	}
}

// 目录 cid 缓存：写入/读取/失效
func TestDirIndexCache(t *testing.T) {
	dir, _ := os.MkdirTemp("", "diridx")
	defer os.RemoveAll(dir)
	a := &App{cfgPath: filepath.Join(dir, "config.json")}

	if !a.putDirRef("/电视剧", "111") {
		t.Fatal("首次写入应返回 true")
	}
	if a.putDirRef("/电视剧", "111") {
		t.Error("重复写入同一值不应返回 true")
	}
	if c, ok := a.getDirRef("/电视剧"); !ok || c != "111" {
		t.Fatalf("getDirRef = %q,%v", c, ok)
	}
	a.putDirRef("/电视剧/国产剧", "222")

	// 清掉 /电视剧/国产剧/某剧/文件.mkv 的目录前缀
	removed := a.dropDirPrefixes("/电视剧/国产剧/某剧（2025）/片.mkv")
	if !removed {
		t.Fatal("应清掉已缓存的目录前缀")
	}
	if _, ok := a.getDirRef("/电视剧/国产剧"); ok {
		t.Error("/电视剧/国产剧 应被清除")
	}
	if _, ok := a.getDirRef("/电视剧"); ok {
		t.Error("失败重试时整条路径的目录缓存都应清除")
	}
}

// 配置根变化时，旧的目录缓存必须整份丢弃
func TestDirIndexRootMismatch(t *testing.T) {
	dir, _ := os.MkdirTemp("", "diridx")
	defer os.RemoveAll(dir)
	cfgPath := filepath.Join(dir, "config.json")
	a := &App{cfgPath: cfgPath}
	a.putDirRef("/旧目录", "999")
	a.dirCidRoot = "root-A"
	a.saveDirIndex()

	cfg := &Config{}
	cfg.Strm.RootCID = "root-B"
	b := &App{cfgPath: cfgPath}
	b.loadDirIndex(cfg)
	if _, ok := b.getDirRef("/旧目录"); ok {
		t.Error("根变化后不应再命中旧缓存")
	}
}

// 空目录清理：只删空的，有文件的不动，根目录不动
func TestPruneEmptyDirs(t *testing.T) {
	root, _ := os.MkdirTemp("", "emptydir")
	defer os.RemoveAll(root)

	must := func(p string) {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	must(filepath.Join(root, "a", "b", "c"))  // 全空，应被删
	must(filepath.Join(root, "keep"))         // 有文件，保留
	must(filepath.Join(root, "keep2", "sub")) // 子目录空，但父目录有文件
	_ = os.WriteFile(filepath.Join(root, "keep", "x.strm"), []byte("x"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "keep2", "y.strm"), []byte("y"), 0o644)

	n := pruneEmptyDirs(root)
	if _, err := os.Stat(filepath.Join(root, "a")); !os.IsNotExist(err) {
		t.Errorf("空目录 a 应被删除")
	}
	if _, err := os.Stat(filepath.Join(root, "keep", "x.strm")); err != nil {
		t.Errorf("有文件的目录不能动: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "keep2", "sub")); !os.IsNotExist(err) {
		t.Errorf("keep2/sub 是空目录，应被删除")
	}
	if _, err := os.Stat(root); err != nil {
		t.Errorf("根目录不能删: %v", err)
	}
	if n < 3 {
		t.Errorf("删除数量 = %d, 期望至少 3", n)
	}
}

// Unicode 规范化：NFC/NFD 视为等价，但完全相等优先
func TestFoldName(t *testing.T) {
	cases := [][2]string{
		{"é", "e\u0301"}, // 拉丁重音
		{"が", "か\u3099"}, // 日文浊音
		{"パ", "ハ\u309a"}, // 半浊音
	}
	for _, c := range cases {
		if foldName(c[0]) != foldName(c[1]) {
			t.Errorf("foldName(%q)=%q 与 %q=%q 不等价", c[0], foldName(c[0]), c[1], foldName(c[1]))
		}
		if !namesEquivalent(c[0], c[1]) {
			t.Errorf("%q 与 %q 应等价", c[0], c[1])
		}
	}
	if namesEquivalent("电影", "电视剧") {
		t.Errorf("不同名字不应等价")
	}
}

// 中文保持原样，不做百分号编码
func TestChineseKeptRaw(t *testing.T) {
	c := &Config{}
	c.Strm.PublicBase = "http://nas:9527"
	c.Strm.PlayMode = "path"
	c.Auth.NoToken = true
	c.Cookies = []CookieEntry{{Name: "Cookie_2", Type: "115web", Value: "x"}}
	c.ActiveCookie = "Cookie_2"

	content := buildTreeContent(c, "/电影/动画电影/千与千寻 (2001).mkv")
	if strings.Contains(content, "%E7") || strings.Contains(content, "%E5") {
		t.Fatalf("中文被编码了: %s", content)
	}
	if !strings.Contains(content, "/电影/动画电影/千与千寻") {
		t.Fatalf("中文没有被原样保留: %s", content)
	}
	if !strings.Contains(content, " (2001)") {
		t.Fatalf("空格应原样保留: %s", content)
	}
}

// 特殊字符：? # & 编码后能原样还原
func TestSpecialCharsRoundTrip(t *testing.T) {
	c := &Config{}
	c.Strm.PublicBase = "http://nas:9527"
	c.Strm.PlayMode = "path"
	c.Auth.NoToken = true
	c.Cookies = []CookieEntry{{Name: "Cookie_2", Type: "115web", Value: "x"}}
	c.ActiveCookie = "Cookie_2"

	p := "/电影/A?B#C&D (2024).mkv"
	url := buildTreeContent(c, p)
	if url != "http://nas:9527/api/strm/Cookie_2/电影/A?B#C&D (2024).mkv" {
		t.Fatalf("应完全原样，不做任何编码: %s", url)
	}
}

// 超长路径改用 /p/<hash> 短链
func TestLongPathUsesShortURL(t *testing.T) {
	c := &Config{}
	c.Strm.PublicBase = "http://nas:9527"
	c.Strm.PlayMode = "path"
	c.Auth.NoToken = true
	c.Cookies = []CookieEntry{{Name: "Cookie_2", Type: "115web", Value: "x"}}
	c.ActiveCookie = "Cookie_2"

	long := "/" + strings.Repeat("很长的目录名", 120) + "/片子.mkv"
	url := buildTreeContent(c, long)
	if len(url) > 2000 {
		t.Fatalf("超长路径没有缩短，长度 = %d", len(url))
	}
	if !strings.Contains(url, "/p/") {
		t.Fatalf("应使用 /p/ 短链: %s", url[:120])
	}
}

// 名字里带 "/" 时不能把路径拆成多级
func TestEscSlashInName(t *testing.T) {
	tree := "|——根目录\n| |-剧\n| | |-【破解/增强】x.mkv\n"
	got := parseTree([]byte(tree))
	if len(got) != 1 {
		t.Fatalf("文件数=%d: %v", len(got), got)
	}
	if got[0] != "/剧/【破解∕增强】x.mkv" {
		t.Fatalf("路径 = %q", got[0])
	}
	segs := strings.Split(strings.TrimPrefix(got[0], "/"), "/")
	if len(segs) != 2 {
		t.Fatalf("层级被拆错了: %v", segs)
	}
	if unescName(segs[1]) != "【破解/增强】x.mkv" {
		t.Errorf("还原名 = %q", unescName(segs[1]))
	}
}

// 面包屑 → 相对配置根的路径
func TestRelFromBreadcrumb(t *testing.T) {
	cases := []struct {
		names []string
		root  string
		want  string
		ok    bool
	}{
		{[]string{"根目录", "云下载", "AB"}, "云下载", "/AB", true},
		{[]string{"根目录", "云下载"}, "云下载", "", true},
		{[]string{"根目录", "Media", "电影"}, "云下载", "", false},
		{[]string{"根目录", "云下载", "AB", "剧"}, "云下载", "/AB/剧", true},
	}
	for _, c := range cases {
		got, ok := relFromBreadcrumb(c.names, c.root)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("relFromBreadcrumb(%v,%q) = %q,%v want %q,%v", c.names, c.root, got, ok, c.want, c.ok)
		}
	}
}

// 内容没变时记 skipped
func TestGenerateFromTreeSkipsUnchanged(t *testing.T) {
	dir, _ := os.MkdirTemp("", "treegen")
	defer os.RemoveAll(dir)
	out := filepath.Join(dir, "strm")
	cfg := &Config{}
	cfg.Strm.PublicBase = "http://nas:9527"
	cfg.Strm.OutDir = out
	cfg.Strm.PlayMode = "path"
	cfg.Strm.Prune = true
	cfg.Strm.RootName = "/云下载"
	cfg.Auth.NoToken = true
	cfg.Cookies = []CookieEntry{{Name: "Cookie_2", Type: "115web", Value: "x"}}
	cfg.ActiveCookie = "Cookie_2"
	app := &App{cfgPath: filepath.Join(dir, "config.json"), cfg: cfg}
	app.phIndex = map[string]pathRef{}

	tree := filepath.Join(dir, "tree-1.txt")
	_ = os.WriteFile(tree, []byte("|——根目录\n| |-云下载\n| | |-A.mkv\n| | |-B.mkv\n"), 0o644)
	if _, err := app.generateFromTree(cfg, tree, ""); err != nil {
		t.Fatal(err)
	}
	stat, err := app.generateFromTree(cfg, tree, "")
	if err != nil {
		t.Fatal(err)
	}
	if stat.Skipped != 2 || stat.Created != 0 || stat.Changed != 0 {
		t.Fatalf("第二次应全部跳过: skipped=%d created=%d changed=%d", stat.Skipped, stat.Created, stat.Changed)
	}
}

// 同名不同扩展名：删掉 X.mp4 不能把还在树里的 X.mkv 的 strm 一起清掉。
// 两个文件分别落在 X.strm 和 X.mp4.strm，旧的清理逻辑只按文件名推算，
// 会把 X.strm（属于 mkv）当成 mp4 的产物移进回收站。
func TestGenerateFromTreeSameNameDifferentExt(t *testing.T) {
	dir, _ := os.MkdirTemp("", "treegen")
	defer os.RemoveAll(dir)
	out := filepath.Join(dir, "strm")
	cfg := &Config{}
	cfg.Strm.PublicBase = "http://nas:9527"
	cfg.Strm.OutDir = out
	cfg.Strm.PlayMode = "path"
	cfg.Strm.Prune = true
	cfg.Auth.NoToken = true
	cfg.Cookies = []CookieEntry{{Name: "Cookie_2", Type: "115web", Value: "x"}}
	cfg.ActiveCookie = "Cookie_2"
	app := &App{cfgPath: filepath.Join(dir, "config.json"), cfg: cfg}
	app.phIndex = map[string]pathRef{}

	t1 := filepath.Join(dir, "tree-1.txt")
	_ = os.WriteFile(t1, []byte("|——根目录\n| |-剧\n| | |-X.mkv\n| | |-X.mp4\n"), 0o644)
	if _, err := app.generateFromTree(cfg, t1, ""); err != nil {
		t.Fatal(err)
	}
	mkvFile := filepath.Join(out, "剧", "X.strm")
	mp4File := filepath.Join(out, "剧", "X.mp4.strm")
	if b, err := os.ReadFile(mkvFile); err != nil || !strings.HasSuffix(strings.TrimSpace(string(b)), "/剧/X.mkv") {
		t.Fatalf("X.strm 应该属于 mkv: err=%v content=%q", err, b)
	}
	if b, err := os.ReadFile(mp4File); err != nil || !strings.HasSuffix(strings.TrimSpace(string(b)), "/剧/X.mp4") {
		t.Fatalf("X.mp4.strm 应该属于 mp4: err=%v content=%q", err, b)
	}

	// 第二次：mp4 从网盘消失，只剩 mkv
	t2 := filepath.Join(dir, "tree-2.txt")
	_ = os.WriteFile(t2, []byte("|——根目录\n| |-剧\n| | |-X.mkv\n"), 0o644)
	stat, err := app.generateFromTree(cfg, t2, t1)
	if err != nil {
		t.Fatal(err)
	}
	if stat.Removed != 1 {
		t.Fatalf("应当只清理 1 个（mp4），实际 removed=%d", stat.Removed)
	}
	if _, err := os.Stat(mp4File); !os.IsNotExist(err) {
		t.Errorf("X.mp4.strm 应该被清理")
	}
	if b, err := os.ReadFile(mkvFile); err != nil || !strings.HasSuffix(strings.TrimSpace(string(b)), "/剧/X.mkv") {
		t.Errorf("X.strm（mkv）不该被动过: err=%v content=%q", err, b)
	}
}

// localTargetFor / findLocalStrm 必须按内容判断归属，不能只看文件名
func TestLocalTargetForSiblings(t *testing.T) {
	dir, _ := os.MkdirTemp("", "target")
	defer os.RemoveAll(dir)
	cfg := &Config{}
	cfg.Strm.PublicBase = "http://nas:9527"
	cfg.Strm.OutDir = dir
	cfg.Strm.PlayMode = "path"
	cfg.Cookies = []CookieEntry{{Name: "Cookie_2", Type: "115web", Value: "x"}}
	cfg.ActiveCookie = "Cookie_2"

	_ = os.MkdirAll(filepath.Join(dir, "剧"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "剧", "X.strm"), []byte(buildTreeContent(cfg, "/剧/X.mkv")+"\n"), 0o644)

	if got := localTargetFor(cfg, "/剧/X.mp4"); got != filepath.Join(dir, "剧", "X.mp4.strm") {
		t.Fatalf("mp4 应落到 X.mp4.strm，实际 %s", got)
	}
	if got := localTargetFor(cfg, "/剧/X.mkv"); got != filepath.Join(dir, "剧", "X.strm") {
		t.Fatalf("mkv 应沿用自己的 X.strm，实际 %s", got)
	}
	if got := findLocalStrm(cfg, "/剧/X.mkv"); got != filepath.Join(dir, "剧", "X.strm") {
		t.Fatalf("findLocalStrm(mkv) = %q", got)
	}
	if got := findLocalStrm(cfg, "/剧/X.mp4"); got != "" {
		t.Fatalf("findLocalStrm(mp4) 应为空，实际 %q", got)
	}
}
