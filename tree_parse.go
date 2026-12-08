package main

import (
	"bytes"
	"os"
	"strings"
	"unicode/utf16"
)

// ---------------------------------------------------------------- 目录树解析
//
// 115 导出的格式（UTF-16LE + BOM）：
//   |——根目录
//   | |-电视剧
//   | | |-某剧
//   | | | |-S01E01.mkv
// 前缀 "| " 的个数 = 层级；"-" 后面是名字。
// 判断目录：下一行的层级比当前深 → 当前是目录。

// decodeTreeText 支持 UTF-16LE/BE BOM 和 UTF-8（含 BOM）
func decodeTreeText(b []byte) string {
	if len(b) >= 2 && b[0] == 0xFF && b[1] == 0xFE {
		return decodeUTF16(b[2:], true)
	}
	if len(b) >= 2 && b[0] == 0xFE && b[1] == 0xFF {
		return decodeUTF16(b[2:], false)
	}
	return string(bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF}))
}

func decodeUTF16(b []byte, little bool) string {
	u := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		if little {
			u = append(u, uint16(b[i])|uint16(b[i+1])<<8)
		} else {
			u = append(u, uint16(b[i])<<8|uint16(b[i+1]))
		}
	}
	return string(utf16.Decode(u))
}

// treeLineDepth 一行树节点的层级（不是树行返回 -1）
func treeLineDepth(ln string) int {
	if !strings.HasPrefix(ln, "|") || strings.HasPrefix(ln, "|——") {
		return -1
	}
	depth := 0
	rest := ln
	for strings.HasPrefix(rest, "| ") {
		depth++
		rest = rest[2:]
	}
	if !strings.HasPrefix(rest, "|-") {
		return -1
	}
	return depth
}

// treeLineName 取出节点名
func treeLineName(ln string) string {
	i := strings.Index(ln, "|-")
	if i < 0 {
		return ""
	}
	return strings.TrimSpace(ln[i+2:])
}

// ---------------------------------------------------------------- 名称规范化
//
// macOS 上传的文件名常是 NFD（é = e + U+0301），Windows/115 常见 NFC（é）。
// 为了不引入第三方依赖，这里只做"够用"的折叠：
//   · 拉丁字母去重音（Latin-1 / Latin Extended-A 常见字符）
//   · 日文假名把浊音/半浊音折回清音（が→か）
//   · 去掉组合附加符号
// 真正比较时仍然以"完全相等"优先，只有找不到完全相等的候选、
// 且折叠后**唯一**匹配时才采用，避免匹配到错误的文件。

var foldMap = buildFoldMap()

func buildFoldMap() map[rune]string {
	m := map[rune]string{}
	add := func(pairs string) {
		for _, tok := range strings.Fields(pairs) {
			rs := []rune(tok)
			if len(rs) < 2 {
				continue
			}
			m[rs[0]] = string(rs[1:])
		}
	}
	add("ÀA ÁA ÂA ÃA ÄA ÅA ÆAE ÇC ÈE ÉE ÊE ËE ÌI ÍI ÎI ÏI ÐD ÑN ÒO ÓO ÔO ÕO ÖO ØO ÙU ÚU ÛU ÜU ÝY ÞTH ßss")
	add("àa áa âa ãa äa åa æae çc èe ée êe ëe ìi íi îi ïi ðd ñn òo óo ôo õo öo øo ùu úu ûu üu ýy þth ÿy")
	add("ĀA āa ĂA ăa ĄA ąa ĆC ćc ČC čc ĎD ďd ĒE ēe ĖE ėe ĘE ęe ĚE ěe ĞG ğg ĢG ģg ĪI īi ĮI įi İI ıi")
	add("ŁL łl ŃN ńn ŅN ņn ŇN ňn ŌO ōo ŐO őo ŒOE œoe ŔR ŕr ŘR řr ŚS śs ŞS şs ŠS šs ŢT ţt ŤT ťt ŪU ūu ŮU ůu")
	add("ŰU űu ŲU ųu ŴW ŵw ŶY ŷy ŸY ŹZ źz ŻZ żz ŽZ žz")
	// 平假名 / 片假名：浊音、半浊音折回清音
	add("がか ぎき ぐく げけ ごこ ざさ じし ずす ぜせ ぞそ だた ぢち づつ でて どと ばは びひ ぶふ べへ ぼほ ぱは ぴひ ぷふ ぺへ ぽほ")
	add("ガカ ギキ グク ゲケ ゴコ ザサ ジシ ズス ゼセ ゾソ ダタ ヂチ ヅツ デテ ドト バハ ビヒ ブフ ベヘ ボホ パハ ピヒ プフ ペヘ ポホ ヴウ")
	add("ぁあ ぃい ぅう ぇえ ぉお ゃや ゅゆ ょよ っつ ァア ィイ ゥウ ェエ ォオ ャヤ ュユ ョヨ ッツ")
	return m
}

// foldName 把名字折叠成"去重音、去浊点"的形式，用于兜底比较
func foldName(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		// 组合附加符号直接丢掉
		if (r >= 0x0300 && r <= 0x036F) || r == 0x3099 || r == 0x309A {
			continue
		}
		if v, ok := foldMap[r]; ok {
			b.WriteString(v)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// namesEquivalent 折叠后是否等价（调用方需保证"完全相等"优先）
func namesEquivalent(a, b string) bool {
	if a == b {
		return true
	}
	return foldName(a) == foldName(b)
}

// escName 把名字里的 "/" 换成 U+2215（除号斜杠）。
// 115 允许文件名/文件夹名带 "/"，但我们的内部路径用 "/" 分隔，
// 不替换就会被当成多级目录，播放时解析失败。
func escName(s string) string { return strings.ReplaceAll(s, "/", "∕") }

// unescName 还原成 115 上的真实名字，用于和目录列表比对
func unescName(s string) string { return strings.ReplaceAll(s, "∕", "/") }

// parseTree 解析目录树，返回文件（不含目录）的绝对路径，形如 /电视剧/某剧/S01E01.mkv
func parseTree(b []byte) []string {
	text := strings.ReplaceAll(decodeTreeText(b), "\r\n", "\n")
	lines := strings.Split(text, "\n")

	names := map[int]string{}
	seen := map[string]bool{}
	out := make([]string, 0, 256)
	for i, ln := range lines {
		depth := treeLineDepth(ln)
		if depth < 0 {
			continue
		}
		name := treeLineName(ln)
		if name == "" || strings.HasSuffix(name, "/") {
			continue
		}
		names[depth] = name

		// 下一行更深 → 这是目录
		isDir := false
		for j := i + 1; j < len(lines); j++ {
			d2 := treeLineDepth(lines[j])
			if d2 < 0 {
				continue
			}
			isDir = d2 > depth
			break
		}
		if isDir {
			continue
		}
		// 既没有子节点、也没有扩展名 → 当成空目录，跳过（避免把"空目录"记成文件）
		if pathExt(name) == "" {
			continue
		}

		segs := make([]string, 0, depth)
		ok := true
		for d := 1; d <= depth; d++ {
			s, has := names[d]
			if !has {
				ok = false
				break
			}
			segs = append(segs, escName(s))
		}
		if !ok || len(segs) == 0 {
			continue
		}
		p := "/" + strings.Join(segs, "/")
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// parseTreeFile 从本地文件读并解析
func parseTreeFile(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseTree(b), nil
}

// videoPaths 只保留视频后缀
func videoPaths(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if videoExt[strings.ToLower(pathExt(p))] {
			out = append(out, p)
		}
	}
	return out
}

// pathExt 取扩展名（不依赖 filepath，避免把 URL 里的点误判）
func pathExt(p string) string {
	i := strings.LastIndex(p, ".")
	j := strings.LastIndex(p, "/")
	if i < 0 || i < j {
		return ""
	}
	return p[i:]
}
