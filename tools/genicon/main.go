// Generate full-bleed mail icons and a classic Windows ICO (BMP, fully opaque).
// PNG-in-ICO often shows black corners in Explorer; BMP+AND-mask is reliable.
package main

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"math"
	"os"
	"path/filepath"
)

func main() {
	outDir := "assets"
	staticDir := filepath.Join("internal", "web", "static")
	_ = os.MkdirAll(outDir, 0o755)
	_ = os.MkdirAll(staticDir, 0o755)

	// Windows Shell commonly uses 16/32/48; include 256 for high DPI (BMP for all = max compatibility).
	sizes := []int{16, 32, 48, 64, 128, 256}
	imgs := make([]*image.RGBA, 0, len(sizes))
	for _, s := range sizes {
		img := makeIcon(s)
		forceOpaque(img)
		imgs = append(imgs, img)
	}

	ico, err := encodeICOBMP(imgs)
	if err != nil {
		panic(err)
	}
	_ = os.WriteFile(filepath.Join(outDir, "icon.ico"), ico, 0o644)
	_ = os.WriteFile(filepath.Join(staticDir, "favicon.ico"), ico, 0o644)
	println("icons written: assets/icon.ico + internal/web/static/favicon.ico")
}

func forceOpaque(img *image.RGBA) *image.RGBA {
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, _ := img.At(x, y).RGBA()
			img.Set(x, y, color.RGBA{uint8(r >> 8), uint8(g >> 8), uint8(bl >> 8), 255})
		}
	}
	return img
}

func makeIcon(size int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, size, size))

	cTop := color.RGBA{R: 37, G: 99, B: 235, A: 255}
	cBot := color.RGBA{R: 29, G: 78, B: 216, A: 255}
	cDeep := color.RGBA{R: 30, G: 64, B: 175, A: 255}
	envelope := color.RGBA{R: 255, G: 255, B: 255, A: 255}
	flap := color.RGBA{R: 219, G: 234, B: 254, A: 255}
	lineCol := color.RGBA{R: 191, G: 219, B: 254, A: 255}
	badge := color.RGBA{R: 52, G: 211, B: 153, A: 255}
	badgeEdge := color.RGBA{R: 16, G: 185, B: 129, A: 255}
	cloud := color.RGBA{R: 239, G: 246, B: 255, A: 255} // fully opaque (no semi-alpha)

	// Full canvas gradient — every pixel painted
	for y := 0; y < size; y++ {
		t := float64(y) / float64(max(size-1, 1))
		for x := 0; x < size; x++ {
			u := float64(x) / float64(max(size-1, 1))
			w := t*0.7 + u*0.3
			col := lerp(cTop, cBot, w)
			dx := (u - 0.5) * 2
			dy := (t - 0.5) * 2
			edge := math.Min(1, math.Sqrt(dx*dx+dy*dy))
			col = lerp(col, cDeep, edge*0.18)
			col.A = 255
			img.Set(x, y, col)
		}
	}

	f := float64(size)
	drawCloud(img, f*0.52, f*0.38, f*0.22, cloud)

	pad := f * 0.14
	x0, y0 := pad, f*0.30
	x1, y1 := f-pad, f*0.82
	fillRoundRect(img, x0, y0, x1, y1, f*0.04, envelope)
	fillRect(img, x0, y1-f*0.06, x1, y1, color.RGBA{R: 241, G: 245, B: 249, A: 255})

	midX := (x0 + x1) / 2
	foldY := y0 + (y1-y0)*0.38
	fillTriangle(img, x0, y0, x1, y0, midX, foldY, flap)
	drawLine(img, x0, y0, midX, foldY, cDeep, max(1, size/64))
	drawLine(img, x1, y0, midX, foldY, cDeep, max(1, size/64))
	drawLine(img, x0, y0, x1, y0, cDeep, max(1, size/80))

	if size >= 24 {
		lx0 := x0 + f*0.12
		lx1 := x1 - f*0.12
		for i := 0; i < 3; i++ {
			ly := foldY + f*0.12 + float64(i)*f*0.09
			if ly >= y1-f*0.1 {
				break
			}
			drawLine(img, lx0, ly, lx1, ly, lineCol, max(1, size/80))
		}
	}

	br := f * 0.12
	bx, by := f*0.78, f*0.22
	if size <= 16 {
		br = f * 0.16
		bx, by = f*0.72, f*0.28
	}
	fillCircle(img, bx, by, br+f*0.015, badgeEdge)
	fillCircle(img, bx, by, br, badge)
	if size >= 32 {
		fillCircle(img, bx-br*0.25, by-br*0.25, br*0.25, color.RGBA{255, 255, 255, 255})
	}
	if size >= 48 {
		fillCircle(img, x0+f*0.12, y1-f*0.14, f*0.05, cTop)
	}
	return img
}

func lerp(a, b color.RGBA, t float64) color.RGBA {
	if t < 0 {
		t = 0
	}
	if t > 1 {
		t = 1
	}
	return color.RGBA{
		R: uint8(float64(a.R) + (float64(b.R)-float64(a.R))*t),
		G: uint8(float64(a.G) + (float64(b.G)-float64(a.G))*t),
		B: uint8(float64(a.B) + (float64(b.B)-float64(a.B))*t),
		A: 255,
	}
}

func fillRect(img *image.RGBA, x0, y0, x1, y1 float64, c color.RGBA) {
	for y := int(math.Floor(y0)); y < int(math.Ceil(y1)); y++ {
		for x := int(math.Floor(x0)); x < int(math.Ceil(x1)); x++ {
			if in(img, x, y) {
				c.A = 255
				img.Set(x, y, c)
			}
		}
	}
}

func fillRoundRect(img *image.RGBA, x0, y0, x1, y1, rad float64, c color.RGBA) {
	c.A = 255
	for y := int(math.Floor(y0)); y < int(math.Ceil(y1)); y++ {
		for x := int(math.Floor(x0)); x < int(math.Ceil(x1)); x++ {
			if !in(img, x, y) {
				continue
			}
			fx, fy := float64(x)+0.5, float64(y)+0.5
			if insideRoundRect(fx, fy, x0, y0, x1, y1, rad) {
				img.Set(x, y, c)
			}
		}
	}
}

func insideRoundRect(x, y, x0, y0, x1, y1, r float64) bool {
	if x < x0 || x > x1 || y < y0 || y > y1 {
		return false
	}
	if x < x0+r && y < y0+r {
		return dist2(x, y, x0+r, y0+r) <= r*r
	}
	if x > x1-r && y < y0+r {
		return dist2(x, y, x1-r, y0+r) <= r*r
	}
	if x < x0+r && y > y1-r {
		return dist2(x, y, x0+r, y1-r) <= r*r
	}
	if x > x1-r && y > y1-r {
		return dist2(x, y, x1-r, y1-r) <= r*r
	}
	return true
}

func fillTriangle(img *image.RGBA, x1, y1, x2, y2, x3, y3 float64, c color.RGBA) {
	c.A = 255
	minX := int(math.Floor(math.Min(x1, math.Min(x2, x3))))
	maxX := int(math.Ceil(math.Max(x1, math.Max(x2, x3))))
	minY := int(math.Floor(math.Min(y1, math.Min(y2, y3))))
	maxY := int(math.Ceil(math.Max(y1, math.Max(y2, y3))))
	for y := minY; y <= maxY; y++ {
		for x := minX; x <= maxX; x++ {
			if !in(img, x, y) {
				continue
			}
			if pointInTriangle(float64(x)+0.5, float64(y)+0.5, x1, y1, x2, y2, x3, y3) {
				img.Set(x, y, c)
			}
		}
	}
}

func pointInTriangle(px, py, x1, y1, x2, y2, x3, y3 float64) bool {
	d := (y2-y3)*(x1-x3) + (x3-x2)*(y1-y3)
	if d == 0 {
		return false
	}
	a := ((y2-y3)*(px-x3) + (x3-x2)*(py-y3)) / d
	b := ((y3-y1)*(px-x3) + (x1-x3)*(py-y3)) / d
	c := 1 - a - b
	return a >= 0 && b >= 0 && c >= 0
}

func fillCircle(img *image.RGBA, cx, cy, r float64, c color.Color) {
	r2 := r * r
	for y := int(math.Floor(cy - r)); y <= int(math.Ceil(cy+r)); y++ {
		for x := int(math.Floor(cx - r)); x <= int(math.Ceil(cx+r)); x++ {
			if !in(img, x, y) {
				continue
			}
			dx := float64(x) + 0.5 - cx
			dy := float64(y) + 0.5 - cy
			if dx*dx+dy*dy <= r2 {
				if rgba, ok := c.(color.RGBA); ok {
					rgba.A = 255
					img.Set(x, y, rgba)
				} else {
					img.Set(x, y, c)
				}
			}
		}
	}
}

func drawCloud(img *image.RGBA, cx, cy, r float64, c color.RGBA) {
	c.A = 255
	fillCircle(img, cx-r*0.55, cy+r*0.1, r*0.7, c)
	fillCircle(img, cx+r*0.5, cy+r*0.15, r*0.65, c)
	fillCircle(img, cx, cy-r*0.25, r*0.85, c)
	fillCircle(img, cx, cy+r*0.2, r*0.75, c)
}

func drawLine(img *image.RGBA, x0, y0, x1, y1 float64, c color.RGBA, thickness int) {
	c.A = 255
	if thickness < 1 {
		thickness = 1
	}
	steps := int(math.Hypot(x1-x0, y1-y0))*2 + 1
	for i := 0; i <= steps; i++ {
		t := float64(i) / float64(max(steps, 1))
		x := x0 + (x1-x0)*t
		y := y0 + (y1-y0)*t
		for dy := -thickness / 2; dy <= thickness/2; dy++ {
			for dx := -thickness / 2; dx <= thickness/2; dx++ {
				ix, iy := int(math.Round(x))+dx, int(math.Round(y))+dy
				if in(img, ix, iy) {
					img.Set(ix, iy, c)
				}
			}
		}
	}
}

func dist2(x, y, cx, cy float64) float64 {
	dx, dy := x-cx, y-cy
	return dx*dx + dy*dy
}

func in(img *image.RGBA, x, y int) bool {
	b := img.Bounds()
	return x >= b.Min.X && x < b.Max.X && y >= b.Min.Y && y < b.Max.Y
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// encodeICOBMP writes a classic ICO with 32-bit BGRA DIBs + empty AND masks.
// Fully opaque icons: AND mask all zero → no black corners from transparency.
func encodeICOBMP(imgs []*image.RGBA) ([]byte, error) {
	count := len(imgs)
	type item struct {
		w, h byte
		dib  []byte
	}
	items := make([]item, count)
	for i, img := range imgs {
		w := img.Bounds().Dx()
		h := img.Bounds().Dy()
		wb := byte(w)
		hb := byte(h)
		if w >= 256 {
			wb = 0
		}
		if h >= 256 {
			hb = 0
		}
		items[i] = item{w: wb, h: hb, dib: encodeDIB(img)}
	}

	// ICONDIR + entries + data
	headerSize := 6 + 16*count
	offset := headerSize
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.LittleEndian, uint16(0)) // reserved
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1)) // type icon
	_ = binary.Write(&buf, binary.LittleEndian, uint16(count))

	for _, it := range items {
		buf.WriteByte(it.w)
		buf.WriteByte(it.h)
		buf.WriteByte(0) // color palette
		buf.WriteByte(0) // reserved
		_ = binary.Write(&buf, binary.LittleEndian, uint16(1))  // planes
		_ = binary.Write(&buf, binary.LittleEndian, uint16(32)) // bit count
		_ = binary.Write(&buf, binary.LittleEndian, uint32(len(it.dib)))
		_ = binary.Write(&buf, binary.LittleEndian, uint32(offset))
		offset += len(it.dib)
	}
	for _, it := range items {
		buf.Write(it.dib)
	}
	return buf.Bytes(), nil
}

// encodeDIB builds BITMAPINFOHEADER + XOR bitmap (BGRA bottom-up) + AND mask.
func encodeDIB(img *image.RGBA) []byte {
	w := img.Bounds().Dx()
	h := img.Bounds().Dy()

	// XOR: 32bpp, row size padded to 4 bytes (already aligned for 32bpp)
	xorStride := w * 4
	xorSize := xorStride * h

	// AND mask: 1bpp, rows padded to 32 bits
	andRow := ((w + 31) / 32) * 4
	andSize := andRow * h

	dib := make([]byte, 40+xorSize+andSize)

	// BITMAPINFOHEADER
	binary.LittleEndian.PutUint32(dib[0:], 40)
	binary.LittleEndian.PutUint32(dib[4:], uint32(w))
	// height is XOR+AND stacked
	binary.LittleEndian.PutUint32(dib[8:], uint32(h*2))
	binary.LittleEndian.PutUint16(dib[12:], 1)  // planes
	binary.LittleEndian.PutUint16(dib[14:], 32) // bitcount
	binary.LittleEndian.PutUint32(dib[16:], 0)  // BI_RGB
	binary.LittleEndian.PutUint32(dib[20:], uint32(xorSize+andSize))
	// rest zeros

	// XOR bitmap bottom-up BGRA, alpha channel 255
	for y := 0; y < h; y++ {
		srcY := h - 1 - y
		row := 40 + y*xorStride
		for x := 0; x < w; x++ {
			r, g, b, _ := img.At(x, srcY).RGBA()
			i := row + x*4
			dib[i+0] = byte(b >> 8)
			dib[i+1] = byte(g >> 8)
			dib[i+2] = byte(r >> 8)
			dib[i+3] = 255 // fully opaque
		}
	}
	// AND mask all zeros (no transparency → no black corners)
	// already zero-initialized
	return dib
}
