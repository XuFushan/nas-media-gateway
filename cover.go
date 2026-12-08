package main

import (
	"bytes"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/jpeg"
	"image/png"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

//go:embed web/fonts/NotoSerifSC-Bold.otf
var coverSerifBoldBytes []byte

// ---------------------------------------------------------------- 配置

type CoverConfig struct {
	Server string `json:"server"`
	// ServerConfigs 每台 Emby 服务器独立一套封面配置（媒体库/样式/排序/定时）
	ServerConfigs map[string]*CoverConfig `json:"server_configs,omitempty"`
	Libraries     []string                `json:"libraries"`
	Sort          string                  `json:"sort"`     // DateCreated | SortName
	Style         string                  `json:"style"`    // wall | text
	Schedule      string                  `json:"schedule"` // 兼容旧字段 off | daily
	SchedMode     string                  `json:"sched_mode"`
	SchedAt       string                  `json:"sched_at"`
	SchedWeekday  int                     `json:"sched_weekday"`
	SchedHours    int                     `json:"sched_every_hours"`
	NextRun       string                  `json:"next_run"`
	Items         int                     `json:"items"`
	LastRun       string                  `json:"last_run"`
}

func (a *App) coverCfgPath() string {
	return filepath.Join(filepath.Dir(a.cfgPath), "cover.json")
}

func (a *App) loadCoverConfig() CoverConfig {
	c := CoverConfig{Sort: "DateCreated", Schedule: "off", Items: 16, Style: "wall",
		SchedMode: "off", SchedAt: "04:00", SchedWeekday: 1, SchedHours: 24}
	b, err := os.ReadFile(a.coverCfgPath())
	if err == nil {
		_ = json.Unmarshal(b, &c)
	}
	if c.Items < 4 || c.Items > 24 {
		c.Items = 16
	}
	if c.Sort == "" {
		c.Sort = "DateCreated"
	}
	if c.Style != "text" {
		c.Style = "wall"
	}
	if c.SchedMode == "" {
		if c.Schedule == "daily" {
			c.SchedMode = "daily"
		} else {
			c.SchedMode = "off"
		}
	}
	if c.SchedMode != "daily" && c.SchedMode != "weekly" && c.SchedMode != "interval" {
		c.SchedMode = "off"
	}
	if c.SchedAt == "" {
		c.SchedAt = "04:00"
	}
	if c.SchedWeekday < 0 || c.SchedWeekday > 7 {
		c.SchedWeekday = 1
	}
	if c.SchedHours < 1 {
		c.SchedHours = 24
	}
	// 多服务器：把旧的单服务器配置迁移成 map，并逐项补默认值
	if c.ServerConfigs == nil {
		c.ServerConfigs = map[string]*CoverConfig{}
	}
	if len(c.ServerConfigs) == 0 && c.Server != "" {
		cp := c
		cp.ServerConfigs = nil
		c.ServerConfigs[c.Server] = &cp
	}
	for name, sc := range c.ServerConfigs {
		if sc == nil {
			sc = &CoverConfig{}
		}
		sc.Server = name
		if sc.Items < 4 || sc.Items > 24 {
			sc.Items = 16
		}
		if sc.Sort == "" {
			sc.Sort = "DateCreated"
		}
		if sc.Style != "text" {
			sc.Style = "wall"
		}
		if sc.SchedMode == "" {
			if sc.Schedule == "daily" {
				sc.SchedMode = "daily"
			} else {
				sc.SchedMode = "off"
			}
		}
		if sc.SchedMode != "daily" && sc.SchedMode != "weekly" && sc.SchedMode != "interval" {
			sc.SchedMode = "off"
		}
		if sc.SchedAt == "" {
			sc.SchedAt = "04:00"
		}
		if sc.SchedWeekday < 0 || sc.SchedWeekday > 7 {
			sc.SchedWeekday = 1
		}
		if sc.SchedHours < 1 {
			sc.SchedHours = 24
		}
		c.ServerConfigs[name] = sc
	}
	return c
}

// forServer 取某台服务器的配置；没有就返回一份默认配置
func (c *CoverConfig) forServer(name string) *CoverConfig {
	if c.ServerConfigs != nil {
		if sc, ok := c.ServerConfigs[name]; ok && sc != nil {
			return sc
		}
	}
	return &CoverConfig{Server: name, Sort: "DateCreated", Style: "wall", Items: 16,
		Schedule: "off", SchedMode: "off", SchedAt: "04:00", SchedWeekday: 1, SchedHours: 24}
}

func (a *App) saveCoverConfig(c CoverConfig) error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := a.coverCfgPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, a.coverCfgPath())
}

// ---------------------------------------------------------------- Emby 访问

type coverLibrary struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Type  string `json:"type"`
	Count int    `json:"count"`
}

type coverItem struct {
	ID   string `json:"Id"`
	Name string `json:"Name"`
	Type string `json:"Type"`
	Tags struct {
		Primary string `json:"Primary"`
	} `json:"ImageTags"`
}

var coverHTTP = &http.Client{Timeout: 40 * time.Second}

func embyCall(srv EmbyServer, path string) ([]byte, int, error) {
	u := strings.TrimRight(srv.URL, "/") + path
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("X-Emby-Token", srv.APIKey)
	resp, err := coverHTTP.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	if resp.StatusCode != 200 {
		return nil, resp.StatusCode, fmt.Errorf("Emby 返回 %d", resp.StatusCode)
	}
	return buf.Bytes(), resp.StatusCode, nil
}

func (a *App) pickEmbyServer(name string) (EmbyServer, bool) {
	cfg := a.snapshot()
	if cfg == nil {
		return EmbyServer{}, false
	}
	for _, s := range cfg.Emby.Servers {
		if !s.Enabled {
			continue
		}
		if name == "" || s.Name == name {
			return s, true
		}
	}
	return EmbyServer{}, false
}

func embyUserID(srv EmbyServer) (string, error) {
	b, _, err := embyCall(srv, "/emby/Users")
	if err != nil {
		return "", err
	}
	var users []struct{ Id, Name string }
	if json.Unmarshal(b, &users) != nil || len(users) == 0 {
		return "", fmt.Errorf("拿不到 Emby 用户")
	}
	return users[0].Id, nil
}

func embyLibraries(srv EmbyServer) ([]coverLibrary, error) {
	uid, err := embyUserID(srv)
	if err != nil {
		return nil, err
	}
	b, _, err := embyCall(srv, "/emby/Users/"+uid+"/Views")
	if err != nil {
		return nil, err
	}
	var resp struct {
		Items []struct {
			Id             string `json:"Id"`
			Name           string `json:"Name"`
			CollectionType string `json:"CollectionType"`
		} `json:"Items"`
	}
	if err := json.Unmarshal(b, &resp); err != nil {
		return nil, err
	}
	out := make([]coverLibrary, 0, len(resp.Items))
	for _, it := range resp.Items {
		out = append(out, coverLibrary{ID: it.Id, Name: it.Name, Type: it.CollectionType})
	}
	return out, nil
}

func embyRecentItems(srv EmbyServer, uid, libID, sortBy string, n int, include string) ([]coverItem, error) {
	if sortBy != "SortName" {
		sortBy = "DateCreated"
	}
	q := url.Values{}
	q.Set("ParentId", libID)
	q.Set("Recursive", "true")
	if include == "" {
		include = "Movie,Series"
	}
	q.Set("IncludeItemTypes", include)
	q.Set("SortBy", sortBy)
	q.Set("SortOrder", "Descending")
	q.Set("Limit", fmt.Sprint(n*3))
	q.Set("Fields", "ImageTags")
	b, _, err := embyCall(srv, "/emby/Users/"+uid+"/Items?"+q.Encode())
	if err != nil {
		return nil, err
	}
	var resp struct {
		Items []coverItem `json:"Items"`
	}
	if err := json.Unmarshal(b, &resp); err != nil {
		return nil, err
	}
	return resp.Items, nil
}

func embyItemImage(srv EmbyServer, id string) (image.Image, error) {
	b, _, err := embyCall(srv, "/emby/Items/"+id+"/Images/Primary?maxWidth=300&quality=88")
	if err != nil {
		return nil, err
	}
	img, _, err := image.Decode(bytes.NewReader(b))
	return img, err
}

// ---------------------------------------------------------------- 绘图

// coverEnglish 媒体库的中文名 → 参考图里那种英文全称
var coverEnglish = map[string]string{
	"华语电影": "CHINESE LANGUAGE FILM",
	"外语电影": "FOREIGN LANGUAGE FILM",
	"动画电影": "ANIMATED FILM",
	"国产剧":  "CHINESE DRAMA",
	"欧美剧":  "WESTERN SERIES",
	"日韩剧":  "JAPANESE & KOREAN DRAMA",
	"国漫":   "CHINESE ANIME",
	"日番":   "JAPANESE ANIME",
	"欧美动画": "WESTERN ANIMATION",
	"纪录片":  "DOCUMENTARIES",
	"综艺":   "VARIETY SHOWS",
	"演唱会":  "CONCERTS",
}

func coverEnglishTitle(s string) string {
	words := strings.Fields(strings.ToLower(s))
	for i, w := range words {
		if w == "" {
			continue
		}
		words[i] = strings.ToUpper(w[:1]) + w[1:]
	}
	return strings.Join(words, " ")
}

func coverEnglishName(name, fallback string) string {
	for k, v := range coverEnglish {
		if strings.Contains(name, k) {
			return v
		}
	}
	if fallback == "TVSHOWS" {
		return "TV SERIES"
	}
	return "MOVIES"
}

var coverPalette = map[string]color.RGBA{
	"华语电影": {0x8E, 0x3A, 0x5F, 0xFF},
	"外语电影": {0x2F, 0x48, 0x58, 0xFF},
	"动画电影": {0x1F, 0x7A, 0x72, 0xFF},
	"国产剧":  {0x33, 0x47, 0x5B, 0xFF},
	"欧美剧":  {0x5E, 0x6A, 0x3A, 0xFF},
	"日韩剧":  {0x4F, 0x7A, 0x52, 0xFF},
	"国漫":   {0x6E, 0x4A, 0x2E, 0xFF},
	"日番":   {0x6A, 0x5A, 0x2A, 0xFF},
	"欧美动画": {0x4A, 0x45, 0x60, 0xFF},
	"纪录片":  {0x3A, 0x5A, 0x6E, 0xFF},
	"综艺":   {0x6A, 0x4A, 0x5A, 0xFF},
	"演唱会":  {0x5A, 0x3A, 0x4A, 0xFF},
}

// rgbToHsl 供取色使用
func rgbToHsl(c color.RGBA) (float64, float64, float64) {
	r, g, b := float64(c.R)/255, float64(c.G)/255, float64(c.B)/255
	mx := math.Max(r, math.Max(g, b))
	mn := math.Min(r, math.Min(g, b))
	l := (mx + mn) / 2
	if mx == mn {
		return 0, 0, l
	}
	d := mx - mn
	var s float64
	if l > 0.5 {
		s = d / (2 - mx - mn)
	} else {
		s = d / (mx + mn)
	}
	var h float64
	switch mx {
	case r:
		h = (g - b) / d
		if g < b {
			h += 6
		}
	case g:
		h = (b-r)/d + 2
	default:
		h = (r-g)/d + 4
	}
	return h / 6, s, l
}

// dominantColor 从海报取平均色，压低饱和度，做出"高级灰"的底色
func dominantColor(posters []image.Image) (color.RGBA, bool) {
	var rs, gs, bs, n float64
	for _, img := range posters {
		b := img.Bounds()
		stepX := (b.Dx() / 24) + 1
		stepY := (b.Dy() / 24) + 1
		for y := b.Min.Y; y < b.Max.Y; y += stepY {
			for x := b.Min.X; x < b.Max.X; x += stepX {
				r, g, bb, a := img.At(x, y).RGBA()
				if a < 0x8000 {
					continue
				}
				rs += float64(r >> 8)
				gs += float64(g >> 8)
				bs += float64(bb >> 8)
				n++
			}
		}
	}
	if n == 0 {
		return color.RGBA{}, false
	}
	base := color.RGBA{uint8(rs / n), uint8(gs / n), uint8(bs / n), 255}
	h, s, l := rgbToHsl(base)
	if s < 0.18 {
		s = 0.18
	}
	if s > 0.46 {
		s = 0.46
	}
	if l < 0.22 {
		l = 0.22
	}
	if l > 0.34 {
		l = 0.34
	}
	return hslToRGBA(h, s, l), true
}

func coverPaletteByPrefix(name string) (color.RGBA, bool) {
	for k, v := range coverPalette {
		if strings.Contains(name, k) {
			return v, true
		}
	}
	return color.RGBA{}, false
}

func coverBaseColor(name string) color.RGBA {
	if c, ok := coverPaletteByPrefix(name); ok {
		return c
	}
	// 兜底：按名字哈希取一个深色
	h := uint32(2166136261)
	for _, r := range name {
		h = (h ^ uint32(r)) * 16777619
	}
	hue := float64(h%360) / 360.0
	return hslToRGBA(hue, 0.45, 0.36)
}

func hslToRGBA(h, s, l float64) color.RGBA {
	var r, g, b float64
	if s == 0 {
		r, g, b = l, l, l
	} else {
		var q float64
		if l < 0.5 {
			q = l * (1 + s)
		} else {
			q = l + s - l*s
		}
		p := 2*l - q
		hue := func(t float64) float64 {
			if t < 0 {
				t++
			}
			if t > 1 {
				t--
			}
			switch {
			case t < 1.0/6:
				return p + (q-p)*6*t
			case t < 0.5:
				return q
			case t < 2.0/3:
				return p + (q-p)*(2.0/3-t)*6
			}
			return p
		}
		r, g, b = hue(h+1.0/3), hue(h), hue(h-1.0/3)
	}
	return color.RGBA{uint8(r * 255), uint8(g * 255), uint8(b * 255), 255}
}

func mixRGBA(a, b color.RGBA, t float64) color.RGBA {
	L := func(x, y uint8) uint8 { return uint8(float64(x)*(1-t) + float64(y)*t) }
	return color.RGBA{L(a.R, b.R), L(a.G, b.G), L(a.B, b.B), 255}
}

func lighten(c color.RGBA, t float64) color.RGBA {
	return mixRGBA(c, color.RGBA{255, 255, 255, 255}, t)
}
func darken(c color.RGBA, t float64) color.RGBA { return mixRGBA(c, color.RGBA{0, 0, 0, 255}, t) }

// resizeBilinear 双线性缩放（中心裁切成目标比例后缩放）
func resizeBilinear(src image.Image, dstW, dstH int) *image.RGBA {
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	if sw == 0 || sh == 0 {
		return image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	}
	// 中心裁切到目标比例
	target := float64(dstW) / float64(dstH)
	sr := float64(sw) / float64(sh)
	cx, cy := float64(sw)/2, float64(sh)/2
	var cw, ch float64
	if sr > target {
		ch = float64(sh)
		cw = ch * target
	} else {
		cw = float64(sw)
		ch = cw / target
	}
	x0 := cx - cw/2
	y0 := cy - ch/2

	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	for y := 0; y < dstH; y++ {
		fy := y0 + ch*(float64(y)+0.5)/float64(dstH)
		for x := 0; x < dstW; x++ {
			fx := x0 + cw*(float64(x)+0.5)/float64(dstW)
			r, g, b, a := sampleBilinear(src, fx, fy)
			dst.SetRGBA(x, y, color.RGBA{r, g, b, a})
		}
	}
	return dst
}

func sampleAlpha(m *image.Alpha, x, y float64) uint8 {
	b := m.Bounds()
	x0, y0 := int(math.Floor(x-0.5)), int(math.Floor(y-0.5))
	fx, fy := x-0.5-float64(x0), y-0.5-float64(y0)
	get := func(px, py int) float64 {
		if px < b.Min.X {
			px = b.Min.X
		}
		if py < b.Min.Y {
			py = b.Min.Y
		}
		if px >= b.Max.X {
			px = b.Max.X - 1
		}
		if py >= b.Max.Y {
			py = b.Max.Y - 1
		}
		return float64(m.AlphaAt(px, py).A)
	}
	a00 := get(x0, y0)
	a10 := get(x0+1, y0)
	a01 := get(x0, y0+1)
	a11 := get(x0+1, y0+1)
	top := a00*(1-fx) + a10*fx
	bot := a01*(1-fx) + a11*fx
	return uint8(top*(1-fy) + bot*fy + 0.5)
}

// averageLayer 把 4x 图层的一个像素足迹做 4x4 区域平均，等价于高质量面积降采样
func averageLayer(layer *image.RGBA, lx, ly float64, ss int) (uint8, uint8, uint8, uint8) {
	b := layer.Bounds()
	var sr, sg, sb, sa float64
	n := float64(ss * ss)
	for j := 0; j < ss; j++ {
		for i := 0; i < ss; i++ {
			px := int(lx*float64(ss) + float64(i) - float64(ss)/2 + 0.5)
			py := int(ly*float64(ss) + float64(j) - float64(ss)/2 + 0.5)
			if px < b.Min.X || py < b.Min.Y || px >= b.Max.X || py >= b.Max.Y {
				continue
			}
			c := layer.RGBAAt(px, py)
			a := float64(c.A) / 255
			sr += float64(c.R) * a
			sg += float64(c.G) * a
			sb += float64(c.B) * a
			sa += a
		}
	}
	if sa <= 0 {
		return 0, 0, 0, 0
	}
	return uint8(sr/sa + 0.5), uint8(sg/sa + 0.5), uint8(sb/sa + 0.5), uint8(sa/n*255 + 0.5)
}

// averageAlpha 对阴影蒙版做同样的区域平均
func averageAlpha(m *image.Alpha, lx, ly float64, ss int) uint8 {
	b := m.Bounds()
	var sum float64
	for j := 0; j < ss; j++ {
		for i := 0; i < ss; i++ {
			px := int(lx*float64(ss) + float64(i) - float64(ss)/2 + 0.5)
			py := int(ly*float64(ss) + float64(j) - float64(ss)/2 + 0.5)
			if px < b.Min.X || py < b.Min.Y || px >= b.Max.X || py >= b.Max.Y {
				continue
			}
			sum += float64(m.AlphaAt(px, py).A)
		}
	}
	return uint8(sum/float64(ss*ss) + 0.5)
}

func sampleBilinear4(src image.Image, x, y float64) (uint8, uint8, uint8, uint8) {
	const d = 0.35
	var rs, gs, bs, as int
	for _, oy := range []float64{-d, d} {
		for _, ox := range []float64{-d, d} {
			r, g, b, a := sampleBilinear(src, x+ox, y+oy)
			rs += int(r)
			gs += int(g)
			bs += int(b)
			as += int(a)
		}
	}
	return uint8(rs / 4), uint8(gs / 4), uint8(bs / 4), uint8(as / 4)
}

func sampleAlpha4(m *image.Alpha, x, y float64) uint8 {
	const d = 0.35
	var s int
	for _, oy := range []float64{-d, d} {
		for _, ox := range []float64{-d, d} {
			s += int(sampleAlpha(m, x+ox, y+oy))
		}
	}
	return uint8(s / 4)
}

func sampleBilinear(src image.Image, x, y float64) (uint8, uint8, uint8, uint8) {
	b := src.Bounds()
	x0, y0 := int(math.Floor(x-0.5)), int(math.Floor(y-0.5))
	fx, fy := x-0.5-float64(x0), y-0.5-float64(y0)
	get := func(px, py int) (float64, float64, float64, float64) {
		if px < b.Min.X {
			px = b.Min.X
		}
		if py < b.Min.Y {
			py = b.Min.Y
		}
		if px >= b.Max.X {
			px = b.Max.X - 1
		}
		if py >= b.Max.Y {
			py = b.Max.Y - 1
		}
		r, g, bb, a := src.At(px, py).RGBA()
		return float64(r >> 8), float64(g >> 8), float64(bb >> 8), float64(a >> 8)
	}
	r00, g00, b00, a00 := get(x0, y0)
	r10, g10, b10, a10 := get(x0+1, y0)
	r01, g01, b01, a01 := get(x0, y0+1)
	r11, g11, b11, a11 := get(x0+1, y0+1)
	lerp := func(v00, v10, v01, v11 float64) uint8 {
		top := v00*(1-fx) + v10*fx
		bot := v01*(1-fx) + v11*fx
		return uint8(top*(1-fy) + bot*fy + 0.5)
	}
	return lerp(r00, r10, r01, r11), lerp(g00, g10, g01, g11),
		lerp(b00, b10, b01, b11), lerp(a00, a10, a01, a11)
}

// roundedMask 生成圆角矩形的 alpha 遮罩
func roundedMask(w, h, r int) *image.Alpha {
	m := image.NewAlpha(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			in := true
			var dx, dy int
			switch {
			case x < r && y < r:
				dx, dy = r-x, r-y
			case x >= w-r && y < r:
				dx, dy = x-(w-r), r-y
			case x < r && y >= h-r:
				dx, dy = r-x, y-(h-r)
			case x >= w-r && y >= h-r:
				dx, dy = x-(w-r), y-(h-r)
			}
			if dx != 0 || dy != 0 {
				in = float64(dx*dx+dy*dy) <= float64(r*r)
			}
			if in {
				m.SetAlpha(x, y, color.Alpha{A: 255})
			}
		}
	}
	return m
}

// boxBlurAlpha 对 alpha 图做两次盒式模糊，得到柔和的边缘
func boxBlurAlpha(src *image.Alpha, radius int) *image.Alpha {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	tmp := image.NewAlpha(image.Rect(0, 0, w, h))
	dst := image.NewAlpha(image.Rect(0, 0, w, h))
	get := func(m *image.Alpha, x, y int) int {
		if x < 0 || y < 0 || x >= w || y >= h {
			return 0
		}
		return int(m.AlphaAt(x, y).A)
	}
	for y := 0; y < h; y++ {
		sum := 0
		for x := -radius; x <= radius; x++ {
			sum += get(src, x, y)
		}
		for x := 0; x < w; x++ {
			tmp.SetAlpha(x, y, color.Alpha{A: uint8(sum / (2*radius + 1))})
			sum -= get(src, x-radius, y)
			sum += get(src, x+radius+1, y)
		}
	}
	for x := 0; x < w; x++ {
		sum := 0
		for y := -radius; y <= radius; y++ {
			sum += get(tmp, x, y)
		}
		for y := 0; y < h; y++ {
			dst.SetAlpha(x, y, color.Alpha{A: uint8(sum / (2*radius + 1))})
			sum -= get(tmp, x, y-radius)
			sum += get(tmp, x, y+radius+1)
		}
	}
	return dst
}

// makeTileShadow 生成带柔和边缘的黑色阴影（四周留 pad）
func makeTileShadow(tileW, tileH, radius, pad, strength int) *image.RGBA {
	w, h := tileW+2*pad, tileH+2*pad
	mask := image.NewAlpha(image.Rect(0, 0, w, h))
	inner := roundedMask(tileW, tileH, radius)
	draw.DrawMask(mask, image.Rect(pad, pad, pad+tileW, pad+tileH), image.NewUniform(color.Alpha{A: 255}), image.Point{}, inner, image.Point{}, draw.Over)
	blurred := boxBlurAlpha(boxBlurAlpha(mask, pad/3), pad/3)
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			a := int(blurred.AlphaAt(x, y).A) * strength / 255
			if a > 0 {
				out.SetRGBA(x, y, color.RGBA{0, 0, 0, uint8(a)})
			}
		}
	}
	return out
}

// featherAlpha 把 alpha 边缘轻微模糊，消除旋转后的锯齿
func featherAlpha(src *image.RGBA, radius int) {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	mask := image.NewAlpha(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			mask.SetAlpha(x, y, color.Alpha{A: src.RGBAAt(x, y).A})
		}
	}
	blur := boxBlurAlpha(mask, radius)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := src.RGBAAt(x, y)
			c.A = blur.AlphaAt(x, y).A
			src.SetRGBA(x, y, c)
		}
	}
}

// strokeRounded 用有符号距离场给圆角图描内边框，边缘带覆盖度渐变（抗锯齿）
func strokeRounded(src *image.RGBA, radius, width int, col color.RGBA) {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	cx, cy := float64(w)/2, float64(h)/2
	hw, hh := float64(w)/2-float64(radius), float64(h)/2-float64(radius)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			dx := math.Abs(float64(x)+0.5-cx) - hw
			dy := math.Abs(float64(y)+0.5-cy) - hh
			outside := math.Hypot(math.Max(dx, 0), math.Max(dy, 0)) + math.Min(math.Max(dx, dy), 0) - float64(radius)
			d := -outside // 正数表示在图形内部
			if d < 0 || d > float64(width)+1 {
				continue
			}
			cov := 1.0
			if d > float64(width) {
				cov = float64(width) + 1 - d
			}
			if d < 1 {
				cov = d
			}
			if cov <= 0 {
				continue
			}
			if cov > 1 {
				cov = 1
			}
			c := src.RGBAAt(x, y)
			if c.A == 0 {
				continue
			}
			a := float64(col.A) / 255 * cov
			src.SetRGBA(x, y, color.RGBA{
				uint8(float64(col.R)*a + float64(c.R)*(1-a)),
				uint8(float64(col.G)*a + float64(c.G)*(1-a)),
				uint8(float64(col.B)*a + float64(c.B)*(1-a)),
				c.A,
			})
		}
	}
}
func applyRounded(src *image.RGBA, radius int) {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	rr := float64(radius)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var d float64
			switch {
			case x < radius && y < radius:
				d = math.Hypot(float64(radius-x), float64(radius-y))
			case x >= w-radius && y < radius:
				d = math.Hypot(float64(x-(w-radius-1)), float64(radius-y))
			case x < radius && y >= h-radius:
				d = math.Hypot(float64(radius-x), float64(y-(h-radius-1)))
			case x >= w-radius && y >= h-radius:
				d = math.Hypot(float64(x-(w-radius-1)), float64(y-(h-radius-1)))
			default:
				continue
			}
			if d > rr {
				c := src.RGBAAt(x, y)
				c.A = 0
				src.SetRGBA(x, y, c)
			}
		}
	}
}

func drawTextSerif(dst *image.RGBA, text string, x, baseline, size float64, col color.RGBA, spacing float64) float64 {
	face, err := serifBoldFace(size)
	if err != nil {
		return x
	}
	defer face.Close()
	d := &font.Drawer{Dst: dst, Src: image.NewUniform(col), Face: face}
	px := x
	for _, r := range text {
		d.Dot = fixed.P(int(px), int(baseline))
		d.DrawString(string(r))
		adv, _ := face.GlyphAdvance(r)
		px += float64(adv)/64.0 + spacing
	}
	return px
}

var (
	coverSerifBoldOnce sync.Once
	coverSerifBoldFont *opentype.Font
	coverSerifBoldErr  error
)

func serifBoldFace(size float64) (font.Face, error) {
	coverSerifBoldOnce.Do(func() {
		coverSerifBoldFont, coverSerifBoldErr = opentype.Parse(coverSerifBoldBytes)
	})
	if coverSerifBoldErr != nil {
		return nil, coverSerifBoldErr
	}
	return opentype.NewFace(coverSerifBoldFont, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingFull})
}

// drawTextSerifBold 使用真正的宋体粗体
func drawTextSerifBold(dst *image.RGBA, text string, x, baseline, size float64, col color.RGBA, spacing float64) {
	face, err := serifBoldFace(size)
	if err != nil {
		return
	}
	defer face.Close()
	d := &font.Drawer{Dst: dst, Src: image.NewUniform(col), Face: face}
	px := x
	for _, r := range text {
		d.Dot = fixed.P(int(px), int(baseline))
		d.DrawString(string(r))
		adv, _ := face.GlyphAdvance(r)
		px += float64(adv)/64.0 + spacing
	}
}

func textWidthSerifBold(text string, size, spacing float64) float64 {
	face, err := serifBoldFace(size)
	if err != nil {
		return 0
	}
	defer face.Close()
	w := 0.0
	for _, r := range text {
		adv, _ := face.GlyphAdvance(r)
		w += float64(adv)/64.0 + spacing
	}
	return w
}

func textWidthSerif(text string, size, spacing float64) float64 {
	face, err := serifBoldFace(size)
	if err != nil {
		return 0
	}
	defer face.Close()
	w := 0.0
	for _, r := range text {
		adv, _ := face.GlyphAdvance(r)
		w += float64(adv)/64.0 + spacing
	}
	return w
}

// buildCover 生成 1920x1080 的媒体库封面（海报按需加载）
func buildCover(style, title, label string, count int, load func(int) (image.Image, error)) ([]byte, error) {
	if style == "text" {
		return buildTextCover(title, label, count, load)
	}
	return buildWallCover(title, label, count, load)
}

// boxBlurRGBAInPlace 原地模糊 RGBA（额外内存仅一行），用于文字风格背景
func boxBlurRGBAInPlace(m *image.RGBA, radius int) {
	w, h := m.Bounds().Dx(), m.Bounds().Dy()
	n := 2*radius + 1
	type px struct{ r, g, b int }
	row := make([]px, w)
	for y := 0; y < h; y++ {
		var sr, sg, sb int
		for x := 0; x < w; x++ {
			c := m.RGBAAt(x, y)
			row[x] = px{int(c.R), int(c.G), int(c.B)}
		}
		for x := -radius; x <= radius; x++ {
			if x >= 0 && x < w {
				sr += row[x].r
				sg += row[x].g
				sb += row[x].b
			}
		}
		for x := 0; x < w; x++ {
			m.SetRGBA(x, y, color.RGBA{uint8(sr / n), uint8(sg / n), uint8(sb / n), 255})
			if x-radius >= 0 {
				sr -= row[x-radius].r
				sg -= row[x-radius].g
				sb -= row[x-radius].b
			}
			if x+radius+1 < w {
				sr += row[x+radius+1].r
				sg += row[x+radius+1].g
				sb += row[x+radius+1].b
			}
		}
	}
	col := make([]px, h)
	for x := 0; x < w; x++ {
		var sr, sg, sb int
		for y := 0; y < h; y++ {
			c := m.RGBAAt(x, y)
			col[y] = px{int(c.R), int(c.G), int(c.B)}
		}
		for y := -radius; y <= radius; y++ {
			if y >= 0 && y < h {
				sr += col[y].r
				sg += col[y].g
				sb += col[y].b
			}
		}
		for y := 0; y < h; y++ {
			m.SetRGBA(x, y, color.RGBA{uint8(sr / n), uint8(sg / n), uint8(sb / n), 255})
			if y-radius >= 0 {
				sr -= col[y-radius].r
				sg -= col[y-radius].g
				sb -= col[y-radius].b
			}
			if y+radius+1 < h {
				sr += col[y+radius+1].r
				sg += col[y+radius+1].g
				sb += col[y+radius+1].b
			}
		}
	}
}

// blurRGBA 可分离盒式模糊（三次），用于文字风格的背景
func blurRGBA(src *image.RGBA, radius int) *image.RGBA {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	tmp := image.NewRGBA(image.Rect(0, 0, w, h))
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	pass := func(in, out *image.RGBA, horiz bool) {
		n := 2*radius + 1
		for i := 0; i < h; i++ {
			var sr, sg, sb int
			get := func(x, y int) (int, int, int) {
				if x < 0 || y < 0 || x >= w || y >= h {
					return 0, 0, 0
				}
				c := in.RGBAAt(x, y)
				return int(c.R), int(c.G), int(c.B)
			}
			for x := -radius; x <= radius; x++ {
				r, g, b := get(x, i)
				sr += r
				sg += g
				sb += b
			}
			for x := 0; x < w; x++ {
				if horiz {
					out.SetRGBA(x, i, color.RGBA{uint8(sr / n), uint8(sg / n), uint8(sb / n), 255})
					r1, g1, b1 := get(x-radius, i)
					r2, g2, b2 := get(x+radius+1, i)
					sr += r2 - r1
					sg += g2 - g1
					sb += b2 - b1
				}
			}
		}
	}
	// 横向
	pass(src, tmp, true)
	// 纵向：复用 pass 需要换维度，这里单独写
	{
		n := 2*radius + 1
		for x := 0; x < w; x++ {
			var sr, sg, sb int
			get := func(x, y int) (int, int, int) {
				if x < 0 || y < 0 || x >= w || y >= h {
					return 0, 0, 0
				}
				c := tmp.RGBAAt(x, y)
				return int(c.R), int(c.G), int(c.B)
			}
			for y := -radius; y <= radius; y++ {
				r, g, b := get(x, y)
				sr += r
				sg += g
				sb += b
			}
			for y := 0; y < h; y++ {
				dst.SetRGBA(x, y, color.RGBA{uint8(sr / n), uint8(sg / n), uint8(sb / n), 255})
				r1, g1, b1 := get(x, y-radius)
				r2, g2, b2 := get(x, y+radius+1)
				sr += r2 - r1
				sg += g2 - g1
				sb += b2 - b1
			}
		}
	}
	return dst
}

// buildTextCover 文字主导风格：海报拼成模糊背景 + 居中大标题
func buildTextCover(title, label string, count int, load func(int) (image.Image, error)) ([]byte, error) {
	const W, H = 1920, 1080
	canvas := image.NewRGBA(image.Rect(0, 0, W, H))

	// 背景：海报铺满后模糊（半分辨率合成，省内存）
	collage := image.NewRGBA(image.Rect(0, 0, W/3, H/3))
	if count > 0 {
		const cols, rows = 3, 2
		tw, th := W/3/cols, H/3/rows
		i := 0
		for r := 0; r < rows; r++ {
			for c := 0; c < cols; c++ {
				img, err := load(i % count)
				i++
				if err != nil {
					continue
				}
				tile := resizeBilinear(img, tw, th)
				img = nil
				draw.Draw(collage, image.Rect(c*tw, r*th, (c+1)*tw, (r+1)*th), tile, image.Point{}, draw.Over)
			}
		}
	}
	boxBlurRGBAInPlace(collage, 3)
	blurred := collage

	base := coverBaseColor(title)
	// 预设色优先；没配到的库再用第一张海报的主色
	if _, ok := coverPaletteByPrefix(title); !ok {
		if img, err := load(0); err == nil {
			if c, ok := dominantColor([]image.Image{img}); ok {
				base = c
			}
			img = nil
		}
	}
	h, s, l := rgbToHsl(base)
	if s < 0.35 {
		s = 0.35
	}
	if s > 0.62 {
		s = 0.62
	}
	if l < 0.26 {
		l = 0.26
	}
	if l > 0.38 {
		l = 0.38
	}
	tint := hslToRGBA(h, s, l)

	for y := 0; y < H; y++ {
		for x := 0; x < W; x++ {
			br, bg, bb, ba := sampleBilinear(blurred, float64(x)/3, float64(y)/3)
			b := color.RGBA{br, bg, bb, ba}
			c := mixRGBA(b, tint, 0.62)
			c = darken(c, 0.24)
			// 上下压暗，给文字留出对比
			dy := math.Abs(float64(y)-float64(H)/2) / (float64(H) / 2)
			c = darken(c, dy*0.12)
			edge := math.Min(math.Min(float64(x), float64(W-x)), math.Min(float64(y), float64(H-y)))
			if edge < 140 {
				c = darken(c, (140-edge)/140*0.12)
			}
			canvas.SetRGBA(x, y, c)
		}
	}

	// 居中排版：中文大标题 + 下方英文（首字母大写）
	titleSize := 220.0
	spacing := 14.0
	for titleSize > 110 && textWidthSerif(title, titleSize, spacing) > 1640 {
		titleSize -= 4
	}
	tw := textWidthSerif(title, titleSize, spacing)
	tx := (W - tw) / 2
	baseline := 560.0
	drawTextSerifBold(canvas, title, tx+6, baseline+7, titleSize, color.RGBA{0, 0, 0, 110}, spacing)
	drawTextSerifBold(canvas, title, tx, baseline, titleSize, color.RGBA{255, 255, 255, 255}, spacing)

	engText := coverEnglishTitle(coverEnglishName(title, label))
	engSize := 46.0
	engSpacing := 8.0
	ew := textWidthSerifBold(engText, engSize, engSpacing)
	ex := (W - ew) / 2
	engBase := baseline + 152
	drawTextSerifBold(canvas, engText, ex+3, engBase+4, engSize, color.RGBA{0, 0, 0, 120}, engSpacing)
	drawTextSerifBold(canvas, engText, ex, engBase, engSize, color.RGBA{255, 255, 255, 255}, engSpacing)

	var buf bytes.Buffer
	if err := png.Encode(&buf, canvas); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ---------------------------------------------------------------- 生成与上传

type coverResult struct {
	LibraryID   string `json:"library_id"`
	LibraryName string `json:"library_name"`
	OK          bool   `json:"ok"`
	Error       string `json:"error,omitempty"`
	Items       int    `json:"items"`
	Preview     string `json:"preview,omitempty"`
	Bytes       int    `json:"bytes"`
}

func (a *App) runCoverGenerate(srv EmbyServer, libIDs []string, sortBy string, items int, style string) ([]coverResult, error) {
	if items < 4 || items > 24 {
		items = 16
	}
	uid, err := embyUserID(srv)
	if err != nil {
		return nil, err
	}
	libs, err := embyLibraries(srv)
	if err != nil {
		return nil, err
	}
	byID := map[string]coverLibrary{}
	for _, l := range libs {
		byID[l.ID] = l
	}
	if len(libIDs) == 0 {
		for _, l := range libs {
			libIDs = append(libIDs, l.ID)
		}
	}
	dir := filepath.Join(filepath.Dir(a.cfgPath), "covers")
	_ = os.MkdirAll(dir, 0o755)

	var out []coverResult
	fail := func(res coverResult) []coverResult {
		a.logf("[COVER] 生成失败｜%s｜%v", res.LibraryName, res.Error)
		return append(out, res)
	}
	for _, id := range libIDs {
		lib, ok := byID[id]
		if !ok {
			out = append(out, coverResult{LibraryID: id, OK: false, Error: "媒体库不存在"})
			continue
		}
		res := coverResult{LibraryID: id, LibraryName: lib.Name}
		include := "Movie,Series"
		switch lib.Type {
		case "tvshows":
			include = "Series"
		case "movies":
			include = "Movie"
		}
		its, err := embyRecentItems(srv, uid, id, sortBy, items, include)
		if err != nil {
			res.Error = err.Error()
			out = fail(res)
			continue
		}
		// 先筛出有封面的条目，真正下载在渲染时按需进行
		var ids []string
		for _, it := range its {
			if it.Tags.Primary == "" {
				continue
			}
			ids = append(ids, it.ID)
			if len(ids) >= items {
				break
			}
		}
		res.Items = len(ids)
		if len(ids) == 0 {
			res.Error = "没有可用封面"
			out = fail(res)
			continue
		}
		label := "MOVIES"
		if lib.Type == "tvshows" {
			label = "TVSHOWS"
		}
		load := func(i int) (image.Image, error) {
			if i < 0 || i >= len(ids) {
				i = 0
			}
			return embyItemImage(srv, ids[i])
		}
		pngBytes, err := buildCover(style, lib.Name, label, len(ids), load)
		if err != nil {
			res.Error = err.Error()
			out = fail(res)
			continue
		}
		res.Bytes = len(pngBytes)
		file := filepath.Join(dir, id+".png")
		if err := os.WriteFile(file, pngBytes, 0o644); err != nil {
			res.Error = "写预览失败: " + err.Error()
			out = fail(res)
			continue
		}
		res.Preview = "/api/tools/cover/preview?lib=" + url.QueryEscape(id) + "&v=" + fmt.Sprint(time.Now().Unix())
		if err := uploadCover(srv, id, pngBytes); err != nil {
			res.Error = "上传失败: " + err.Error()
			out = fail(res)
			continue
		}
		res.OK = true
		out = append(out, res)
		a.logf("[COVER] 已生成并应用｜%s｜%d 张封面｜%d KB", res.LibraryName, res.Items, res.Bytes/1024)
	}
	return out, nil
}

func uploadCover(srv EmbyServer, libID string, pngBytes []byte) error {
	body := base64.StdEncoding.EncodeToString(pngBytes)
	u := strings.TrimRight(srv.URL, "/") + "/emby/Items/" + libID + "/Images/Primary"
	req, err := http.NewRequest("POST", u, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("X-Emby-Token", srv.APIKey)
	req.Header.Set("Content-Type", "image/png")
	resp, err := coverHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 && resp.StatusCode != 204 {
		buf := make([]byte, 200)
		n, _ := resp.Body.Read(buf)
		return fmt.Errorf("HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(buf[:n])))
	}
	return nil
}

// ---------------------------------------------------------------- HTTP 处理器

func (a *App) handleCoverOptions(w http.ResponseWriter, r *http.Request) {
	cfg := a.snapshot()
	if cfg == nil {
		http.Error(w, "配置未加载", 500)
		return
	}
	var servers []string
	for _, s := range cfg.Emby.Servers {
		if s.Enabled {
			servers = append(servers, s.Name)
		}
	}
	cc := a.loadCoverConfig()
	sel := strings.TrimSpace(r.URL.Query().Get("server"))
	if sel == "" {
		sel = cc.Server
	}
	if len(servers) > 0 {
		valid := false
		for _, n := range servers {
			if n == sel {
				valid = true
				break
			}
		}
		if !valid {
			sel = servers[0]
		}
	}
	sc := cc.forServer(sel)
	var libs []coverLibrary
	if srv, ok := a.pickEmbyServer(sel); ok {
		if l, err := embyLibraries(srv); err == nil {
			libs = l
		}
	}
	writeJSON(w, map[string]any{
		"servers":   servers,
		"libraries": libs,
		"config":    sc,
		"configs":   cc.ServerConfigs,
		"server":    sel,
	})
}

func (a *App) handleCoverLibraries(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.URL.Query().Get("server"))
	srv, ok := a.pickEmbyServer(name)
	if !ok {
		writeJSON(w, map[string]any{"ok": false, "error": "找不到 Emby 服务器"})
		return
	}
	libs, err := embyLibraries(srv)
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, map[string]any{"ok": true, "libraries": libs})
}

func (a *App) handleCoverSave(w http.ResponseWriter, r *http.Request) {
	var c CoverConfig
	if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": "参数错误"})
		return
	}
	c.Server = strings.TrimSpace(c.Server)
	if c.Server == "" {
		writeJSON(w, map[string]any{"ok": false, "error": "缺少服务器名"})
		return
	}
	if c.Items < 4 || c.Items > 24 {
		c.Items = 16
	}
	if c.Sort != "SortName" {
		c.Sort = "DateCreated"
	}
	if c.Schedule != "daily" {
		c.Schedule = "off"
	}
	if c.Style != "text" {
		c.Style = "wall"
	}
	if c.SchedMode == "" {
		if c.Schedule == "daily" {
			c.SchedMode = "daily"
		} else {
			c.SchedMode = "off"
		}
	}
	if c.SchedMode != "daily" && c.SchedMode != "weekly" && c.SchedMode != "interval" {
		c.SchedMode = "off"
	}
	if c.SchedAt == "" {
		c.SchedAt = "04:00"
	}
	if c.SchedWeekday < 0 || c.SchedWeekday > 7 {
		c.SchedWeekday = 1
	}
	if c.SchedHours < 1 {
		c.SchedHours = 24
	}

	cc := a.loadCoverConfig()
	old := cc.forServer(c.Server)
	c.LastRun = old.LastRun
	if c.SchedMode == "off" {
		c.NextRun = ""
	} else {
		spec := ScheduleSpec{Mode: c.SchedMode, At: c.SchedAt, Weekday: c.SchedWeekday, EveryHours: c.SchedHours}
		c.NextRun = nextScheduledAt(spec).Format(time.RFC3339)
	}
	c.ServerConfigs = nil
	cc.ServerConfigs[c.Server] = &c
	// 兼容旧字段：顶层保存最近一次保存的配置
	cc.Server = c.Server
	cc.Libraries = c.Libraries
	cc.Sort = c.Sort
	cc.Style = c.Style
	cc.Schedule = c.Schedule
	cc.SchedMode = c.SchedMode
	cc.SchedAt = c.SchedAt
	cc.SchedWeekday = c.SchedWeekday
	cc.SchedHours = c.SchedHours
	cc.NextRun = c.NextRun
	cc.Items = c.Items
	cc.LastRun = c.LastRun
	if err := a.saveCoverConfig(cc); err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	a.logf("[COVER] 配置已保存｜服务器 %s｜媒体库 %d 个｜排序 %s｜定时 %s",
		c.Server, len(c.Libraries), c.Sort, c.SchedMode)
	writeJSON(w, map[string]any{"ok": true})
}

func (a *App) handleCoverGenerate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Server    string   `json:"server"`
		Libraries []string `json:"libraries"`
		Sort      string   `json:"sort"`
		Style     string   `json:"style"`
		Items     int      `json:"items"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": "参数错误"})
		return
	}
	if len(req.Libraries) == 0 {
		cc0 := a.loadCoverConfig()
		sc := cc0.forServer(req.Server)
		req.Libraries = sc.Libraries
		if req.Style == "" {
			req.Style = sc.Style
		}
		if req.Sort == "" {
			req.Sort = sc.Sort
		}
	}
	a.coverMu.Lock()
	if a.coverRunning {
		a.coverMu.Unlock()
		writeJSON(w, map[string]any{"ok": false, "error": "封面任务正在运行"})
		return
	}
	a.coverRunning = true
	a.coverMu.Unlock()
	defer func() {
		a.coverMu.Lock()
		a.coverRunning = false
		a.coverMu.Unlock()
	}()

	srv, ok := a.pickEmbyServer(req.Server)
	if !ok {
		writeJSON(w, map[string]any{"ok": false, "error": "找不到 Emby 服务器"})
		return
	}
	start := time.Now()
	results, err := a.runCoverGenerate(srv, req.Libraries, req.Sort, req.Items, req.Style)
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	okN := 0
	for _, r := range results {
		if r.OK {
			okN++
		}
	}
	// 记录最近一次运行时间
	cc := a.loadCoverConfig()
	cc.LastRun = time.Now().Format(time.RFC3339)
	_ = a.saveCoverConfig(cc)

	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	a.logf("[COVER] 本次生成内存｜HeapAlloc %d MB｜HeapInuse %d MB｜HeapSys %d MB｜耗时 %.1f 秒",
		ms.HeapAlloc>>20, ms.HeapInuse>>20, ms.HeapSys>>20, time.Since(start).Seconds())
	debug.FreeOSMemory()

	writeJSON(w, map[string]any{
		"ok":      okN > 0,
		"results": results,
		"elapsed": time.Since(start).Seconds(),
	})
}

func (a *App) handleCoverPreview(w http.ResponseWriter, r *http.Request) {
	lib := strings.TrimSpace(r.URL.Query().Get("lib"))
	if lib == "" || strings.ContainsAny(lib, "/\\.") {
		http.NotFound(w, r)
		return
	}
	p := filepath.Join(filepath.Dir(a.cfgPath), "covers", lib+".png")
	b, err := os.ReadFile(p)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b)
}

// coverLoop 每台服务器按自己的定时配置重生成封面
func (a *App) coverLoop(stop <-chan struct{}) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			cc := a.loadCoverConfig()
			if len(cc.ServerConfigs) == 0 {
				continue
			}
			changed := false
			for name, sc := range cc.ServerConfigs {
				if sc == nil || sc.SchedMode == "off" || sc.SchedMode == "" {
					continue
				}
				spec := ScheduleSpec{Mode: sc.SchedMode, At: sc.SchedAt, Weekday: sc.SchedWeekday, EveryHours: sc.SchedHours}
				if sc.NextRun == "" {
					sc.NextRun = nextScheduledAt(spec).Format(time.RFC3339)
					changed = true
					continue
				}
				nr, err := time.Parse(time.RFC3339, sc.NextRun)
				if err != nil || time.Now().Before(nr) {
					continue
				}
				srv, ok := a.pickEmbyServer(name)
				if !ok {
					continue
				}
				a.coverMu.Lock()
				if a.coverRunning {
					a.coverMu.Unlock()
					continue
				}
				a.coverRunning = true
				a.coverMu.Unlock()

				results, gerr := a.runCoverGenerate(srv, sc.Libraries, sc.Sort, sc.Items, sc.Style)

				a.coverMu.Lock()
				a.coverRunning = false
				a.coverMu.Unlock()

				sc.LastRun = time.Now().Format(time.RFC3339)
				sc.NextRun = nextScheduledAt(spec).Format(time.RFC3339)
				changed = true
				if gerr != nil {
					a.logf("[COVER] 定时生成失败｜%s｜%v", name, gerr)
					continue
				}
				okN := 0
				for _, r := range results {
					if r.OK {
						okN++
					}
				}
				a.logf("[COVER] 定时生成完成｜%s｜成功 %d｜共 %d", name, okN, len(results))
			}
			if changed {
				_ = a.saveCoverConfig(cc)
			}
		case <-stop:
			return
		}
	}
}
