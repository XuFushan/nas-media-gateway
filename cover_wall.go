package main

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"runtime"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/math/f64"
	"golang.org/x/image/vector"
)

// 轻量海报墙：1x 画布，逐张海报旋转合成（不建整层缓冲区）
// 内存峰值约 30MB + 运行时。

func roundedRasterizer(w, h int, r float64) *vector.Rasterizer {
	var z vector.Rasterizer
	z.Reset(w, h)
	z.MoveTo(float32(r), 0)
	z.LineTo(float32(w)-float32(r), 0)
	z.QuadTo(float32(w), 0, float32(w), float32(r))
	z.LineTo(float32(w), float32(h)-float32(r))
	z.QuadTo(float32(w), float32(h), float32(w)-float32(r), float32(h))
	z.LineTo(float32(r), float32(h))
	z.QuadTo(0, float32(h), 0, float32(h)-float32(r))
	z.LineTo(0, float32(r))
	z.QuadTo(0, 0, float32(r), 0)
	z.ClosePath()
	return &z
}

func roundedMaskAA(w, h int, r float64) *image.Alpha {
	m := image.NewAlpha(image.Rect(0, 0, w, h))
	z := roundedRasterizer(w, h, r)
	z.Draw(m, m.Bounds(), image.NewUniform(color.Alpha{A: 255}), image.Point{})
	return m
}

func mixc(c, o uint8, f float64) uint8 {
	return uint8(float64(c)*(1-f) + float64(o)*f + 0.5)
}

// drawPoster 把海报裁成 w×h、圆角、描边，画到 dst 的 (x,y)
// 2x 超采样 + 3px 透明外扩，旋转后过渡带约 3-4px。
func drawPoster(dst *image.RGBA, src image.Image, x, y, w, h int, radius float64, stroke int, strokeCol color.RGBA) {
	const ss = 2
	const pad = 3
	sw2, sh2 := (w+2*pad)*ss, (h+2*pad)*ss
	radius2 := radius * ss
	stroke2 := stroke * ss
	off := pad * ss

	big := image.NewRGBA(image.Rect(0, 0, sw2, sh2))

	sb := src.Bounds()
	target := float64(w) / float64(h)
	sw, sh := float64(sb.Dx()), float64(sb.Dy())
	var cw, ch float64
	if sw/sh > target {
		ch = sh
		cw = ch * target
	} else {
		cw = sw
		ch = cw / target
	}
	sx := float64(sb.Min.X) + (sw-cw)/2
	sy := float64(sb.Min.Y) + (sh-ch)/2
	srcRect := image.Rect(int(sx), int(sy), int(sx+cw+0.999), int(sy+ch+0.999)).Intersect(sb)
	xdraw.CatmullRom.Scale(big, image.Rect(off, off, off+w*ss, off+h*ss), src, srcRect, xdraw.Src, nil)

	mask := roundedMaskAA(w*ss, h*ss, radius2)
	for yy := 0; yy < h*ss; yy++ {
		for xx := 0; xx < w*ss; xx++ {
			a := mask.AlphaAt(xx, yy).A
			c := big.RGBAAt(off+xx, off+yy)
			if a == 0 {
				big.SetRGBA(off+xx, off+yy, color.RGBA{})
				continue
			}
			c.A = uint8(uint32(c.A) * uint32(a) / 255)
			big.SetRGBA(off+xx, off+yy, c)
		}
	}

	if stroke2 > 0 && strokeCol.A > 0 {
		iw, ih := w*ss-2*stroke2, h*ss-2*stroke2
		if iw > 2 && ih > 2 {
			ir := radius2 - float64(stroke2)
			if ir < 0 {
				ir = 0
			}
			inner := roundedMaskAA(iw, ih, ir)
			for yy := 0; yy < h*ss; yy++ {
				for xx := 0; xx < w*ss; xx++ {
					oa := int(mask.AlphaAt(xx, yy).A)
					ia := 0
					ix, iy := xx-stroke2, yy-stroke2
					if ix >= 0 && iy >= 0 && ix < iw && iy < ih {
						ia = int(inner.AlphaAt(ix, iy).A)
					}
					cov := oa - ia
					if cov <= 0 {
						continue
					}
					c := big.RGBAAt(off+xx, off+yy)
					if c.A == 0 {
						continue
					}
					f := float64(cov) / 255 * float64(strokeCol.A) / 255
					c.R = mixc(c.R, strokeCol.R, f)
					c.G = mixc(c.G, strokeCol.G, f)
					c.B = mixc(c.B, strokeCol.B, f)
					big.SetRGBA(off+xx, off+yy, c)
				}
			}
		}
	}

	tw, th := w+2*pad, h+2*pad
	tmp := image.NewRGBA(image.Rect(0, 0, tw, th))
	xdraw.CatmullRom.Scale(tmp, tmp.Bounds(), big, big.Bounds(), xdraw.Src, nil)
	big = nil
	// 对 alpha 再羽化 1px，把过渡带扩展到 ~3-4px
	am := image.NewAlpha(tmp.Bounds())
	for yy := 0; yy < th; yy++ {
		for xx := 0; xx < tw; xx++ {
			am.SetAlpha(xx, yy, color.Alpha{A: tmp.RGBAAt(xx, yy).A})
		}
	}
	boxBlurAlphaInPlace(am, 1)
	for yy := 0; yy < th; yy++ {
		for xx := 0; xx < tw; xx++ {
			c := tmp.RGBAAt(xx, yy)
			c.A = am.AlphaAt(xx, yy).A
			tmp.SetRGBA(xx, yy, c)
		}
	}

	draw.Draw(dst, image.Rect(x-pad, y-pad, x-pad+tw, y-pad+th), tmp, image.Point{}, draw.Over)
}

// boxBlurAlphaInPlace 原地模糊（额外内存仅一行/一列）
func boxBlurAlphaInPlace(m *image.Alpha, radius int) {
	w, h := m.Bounds().Dx(), m.Bounds().Dy()
	n := 2*radius + 1
	row := make([]int, w)
	for y := 0; y < h; y++ {
		sum := 0
		for x := 0; x < w; x++ {
			row[x] = int(m.AlphaAt(x, y).A)
		}
		for x := -radius; x <= radius; x++ {
			if x >= 0 && x < w {
				sum += row[x]
			}
		}
		for x := 0; x < w; x++ {
			m.SetAlpha(x, y, color.Alpha{A: uint8(sum / n)})
			if x-radius >= 0 {
				sum -= row[x-radius]
			}
			if x+radius+1 < w {
				sum += row[x+radius+1]
			}
		}
	}
	col := make([]int, h)
	for x := 0; x < w; x++ {
		sum := 0
		for y := 0; y < h; y++ {
			col[y] = int(m.AlphaAt(x, y).A)
		}
		for y := -radius; y <= radius; y++ {
			if y >= 0 && y < h {
				sum += col[y]
			}
		}
		for y := 0; y < h; y++ {
			m.SetAlpha(x, y, color.Alpha{A: uint8(sum / n)})
			if y-radius >= 0 {
				sum -= col[y-radius]
			}
			if y+radius+1 < h {
				sum += col[y+radius+1]
			}
		}
	}
}

// buildWallCover 轻量海报墙（逐张旋转合成）
func buildWallCover(title, label string, count int, load func(int) (image.Image, error)) ([]byte, error) {
	const W, H = 1920, 1080
	canvas := image.NewRGBA(image.Rect(0, 0, W, H))

	base := coverBaseColor(title)
	if _, ok := coverPaletteByPrefix(title); !ok {
		if img, err := load(0); err == nil {
			if c, ok := dominantColor([]image.Image{img}); ok {
				base = c
			}
			img = nil
		}
	}
	top := lighten(base, 0.04)
	bottom := darken(base, 0.34)
	for y := 0; y < H; y++ {
		for x := 0; x < W; x++ {
			t := (float64(x)/W)*0.35 + (float64(y)/H)*0.65
			c := mixRGBA(top, bottom, t)
			edge := math.Min(math.Min(float64(x), float64(W-x)), math.Min(float64(y), float64(H-y)))
			if edge < 160 {
				c = darken(c, (160-edge)/160*0.10)
			}
			canvas.SetRGBA(x, y, c)
		}
	}

	const (
		tileW, tileH = 300, 450
		gap          = 18
		cols, rows   = 4, 3
	)
	layerW := cols*(tileW+gap) - gap
	layerH := rows*(tileH+gap) - gap
	cx, cy := 1640.0, 545.0

	if count > 0 {
		angle := 11.0 * math.Pi / 180
		cos, sin := math.Cos(angle), math.Sin(angle)
		lcx, lcy := float64(layerW)/2, float64(layerH)/2
		for i := 0; i < cols*rows; i++ {
			ox := float64((i % cols) * (tileW + gap))
			oy := float64((i / cols) * (tileH + gap))
			img, err := load(i % count)
			if err != nil {
				continue
			}
			if i%3 == 0 {
				runtime.GC()
			}
			// 阴影：四周留 18px 内边距，模糊不会在图片边界被裁断
			const shp = 18
			sm := image.NewAlpha(image.Rect(0, 0, tileW+2*shp, tileH+2*shp))
			outer := roundedMaskAA(tileW, tileH, 18)
			draw.DrawMask(sm, image.Rect(shp, shp+12, shp+tileW, shp+12+tileH),
				image.NewUniform(color.Alpha{A: 255}), image.Point{}, outer, image.Point{}, draw.Over)
			boxBlurAlphaInPlace(sm, 6)
			sh := image.NewRGBA(image.Rect(0, 0, tileW+2*shp, tileH+2*shp))
			for y := 0; y < tileH+2*shp; y++ {
				for x := 0; x < tileW+2*shp; x++ {
					a := int(sm.AlphaAt(x, y).A) * 190 / 255
					if a > 0 {
						sh.SetRGBA(x, y, color.RGBA{0, 0, 0, uint8(a)})
					}
				}
			}
			ms := f64.Aff3{cos, -sin, cx + cos*(ox-shp-lcx) - sin*(oy-shp-lcy),
				sin, cos, cy + sin*(ox-shp-lcx) + cos*(oy-shp-lcy)}
			xdraw.CatmullRom.Transform(canvas, ms, sh, sh.Bounds(), xdraw.Over, nil)
			sh = nil
			sm = nil

			tile := image.NewRGBA(image.Rect(0, 0, tileW, tileH))
			drawPoster(tile, img, 0, 0, tileW, tileH, 18, 2, color.RGBA{255, 255, 255, 60})
			img = nil
			xdraw.CatmullRom.Transform(canvas, ms, tile, tile.Bounds(), xdraw.Over, nil)
			tile = nil
		}
	}

	baseline := 590.0
	angle0 := 11.0 * math.Pi / 180
	sin0, cos0 := math.Sin(angle0), math.Cos(angle0)
	halfW, halfH := float64(layerW)/2, float64(layerH)/2
	tt := (baseline-cy+sin0*halfW)/cos0 + halfH
	leftEdge := cx - cos0*halfW - sin0*(tt-halfH)
	rightEdge := leftEdge - 60
	const leftMargin = 100.0
	titleSize := 220.0
	for titleSize > 96 && textWidthSerif(title, titleSize, 8) > rightEdge-leftMargin {
		titleSize -= 2
	}
	tx := leftMargin
	drawTextSerifBold(canvas, title, tx+2, baseline+6, titleSize, color.RGBA{0, 0, 0, 90}, 8)
	drawTextSerifBold(canvas, title, tx, baseline, titleSize, color.RGBA{255, 255, 255, 255}, 8)

	subBaseline := baseline + 86
	for y := int(subBaseline) - 32; y < int(subBaseline); y++ {
		for x := int(tx); x < int(tx)+4; x++ {
			canvas.SetRGBA(x, y, color.RGBA{110, 110, 110, 110})
		}
	}
	drawTextSerifBold(canvas, label, tx+24, subBaseline, 40, color.RGBA{240, 240, 240, 240}, 14)
	eng := coverEnglishName(title, label)
	drawTextSerif(canvas, eng, tx, 1016, 30, color.RGBA{220, 220, 220, 220}, 11)

	var buf bytes.Buffer
	if err := png.Encode(&buf, canvas); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
