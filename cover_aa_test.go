package main

import (
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"testing"
)

// TestCoverTileAlphaAA 检查圆角海报的 alpha 边缘是否存在中间值
func TestCoverTileAlphaAA(t *testing.T) {
	const w, h, r = 300, 450, 40
	src := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			src.SetRGBA(x, y, color.RGBA{220, 40, 40, 255})
		}
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	drawPoster(dst, src, 0, 0, w, h, float64(r), 0, color.RGBA{})

	t.Log("圆角左上角弧线 10 个像素的 RGBA：")
	mid := 0
	for i := 0; i < 10; i++ {
		th := math.Pi + (math.Pi/2)*float64(i)/9
		px := int(float64(r) + float64(r)*math.Cos(th))
		py := int(float64(r) + float64(r)*math.Sin(th))
		c := dst.RGBAAt(px, py)
		t.Logf("  (%3d,%3d) R=%3d G=%3d B=%3d A=%3d", px, py, c.R, c.G, c.B, c.A)
		if c.A > 0 && c.A < 255 {
			mid++
		}
	}
	if mid == 0 {
		t.Fatalf("圆角边缘 alpha 只有 0/255，抗锯齿没有生效")
	}
	t.Logf("中间 alpha 像素数：%d/10", mid)

	t.Log("水平方向跨左边缘（y=225, x=0..6）：")
	edgeMid := 0
	for x := 0; x < 7; x++ {
		c := dst.RGBAAt(x, h/2)
		t.Logf("  x=%d A=%3d", x, c.A)
		if c.A > 0 && c.A < 255 {
			edgeMid++
		}
	}
	t.Logf("左边缘过渡像素数：%d", edgeMid)
}

// TestCoverImageEdge 读取实际生成的封面，打印跨过海报边缘的 10 个像素
func TestCoverImageEdge(t *testing.T) {
	path := os.Getenv("COVER_IMG")
	if path == "" {
		t.Skip("设置 COVER_IMG 指向生成的封面 PNG")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	b := img.Bounds()
	y := b.Min.Y + b.Dy()/2 + 60

	bg := color.RGBAModel.Convert(img.At(5, y)).(color.RGBA)
	edge := -1
	for x := 800; x < 1300; x++ {
		c := color.RGBAModel.Convert(img.At(x, y)).(color.RGBA)
		d := abs(int(c.R)-int(bg.R)) + abs(int(c.G)-int(bg.G)) + abs(int(c.B)-int(bg.B))
		if d > 60 {
			edge = x
			break
		}
	}
	if edge < 0 {
		t.Fatalf("在 y=%d 没找到海报边缘", y)
	}
	t.Logf("y=%d 背景=(%d,%d,%d) 边缘 x=%d", y, bg.R, bg.G, bg.B, edge)

	mid := 0
	poster := color.RGBAModel.Convert(img.At(min2(edge+8, b.Max.X-1), y)).(color.RGBA)
	for x := edge - 4; x < edge+6; x++ {
		c := color.RGBAModel.Convert(img.At(x, y)).(color.RGBA)
		t.Logf("  x=%4d R=%3d G=%3d B=%3d A=%3d", x, c.R, c.G, c.B, c.A)
		db := abs(int(c.R)-int(bg.R)) + abs(int(c.G)-int(bg.G)) + abs(int(c.B)-int(bg.B))
		dp := abs(int(c.R)-int(poster.R)) + abs(int(c.G)-int(poster.G)) + abs(int(c.B)-int(poster.B))
		if db > 20 && dp > 20 {
			mid++
		}
	}
	if mid == 0 {
		t.Fatalf("边缘 10 个像素都是纯背景或纯海报色，色彩过渡不存在")
	}
	t.Logf("中间过渡色像素数：%d/10", mid)
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func min2(a, b int) int {
	if a < b {
		return a
	}
	return b
}
