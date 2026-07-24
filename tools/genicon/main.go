// Generate the same purple rounded-square envelope mark used by the web UI.
// The classic ICO uses BGRA plus an AND mask for reliable transparent corners.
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

func makeIcon(size int) *image.RGBA {
	const scale = 4
	canvasSize := size * scale
	img := image.NewRGBA(image.Rect(0, 0, canvasSize, canvasSize))
	f := float64(canvasSize)
	accent := color.RGBA{R: 99, G: 102, B: 241, A: 255}
	white := color.RGBA{R: 255, G: 255, B: 255, A: 255}
	pad := math.Max(float64(scale), math.Round(f*0.04))
	fillRoundRect(img, pad, pad, f-pad, f-pad, f*0.24, accent)

	x0, x1 := f*0.23, f*0.77
	y0, y1 := f*0.32, f*0.70
	midX, foldY := f*0.50, f*0.54
	stroke := max(scale, int(math.Round(f*0.038)))
	drawLine(img, x0, y0, x1, y0, white, stroke)
	drawLine(img, x1, y0, x1, y1, white, stroke)
	drawLine(img, x1, y1, x0, y1, white, stroke)
	drawLine(img, x0, y1, x0, y0, white, stroke)
	drawLine(img, x0, y0, midX, foldY, white, stroke)
	drawLine(img, midX, foldY, x1, y0, white, stroke)
	return downsample(img, size, scale)
}

func downsample(src *image.RGBA, size, scale int) *image.RGBA {
	dst := image.NewRGBA(image.Rect(0, 0, size, size))
	samples := uint32(scale * scale)
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			var alpha, red, green, blue uint32
			for sy := 0; sy < scale; sy++ {
				for sx := 0; sx < scale; sx++ {
					c := src.RGBAAt(x*scale+sx, y*scale+sy)
					a := uint32(c.A)
					alpha += a
					red += uint32(c.R) * a
					green += uint32(c.G) * a
					blue += uint32(c.B) * a
				}
			}
			if alpha == 0 {
				continue
			}
			dst.SetRGBA(x, y, color.RGBA{
				R: uint8(red / alpha), G: uint8(green / alpha), B: uint8(blue / alpha),
				A: uint8(alpha / samples),
			})
		}
	}
	return dst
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
		buf.WriteByte(0)                                        // color palette
		buf.WriteByte(0)                                        // reserved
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

	andStart := 40 + xorSize
	// XOR bitmap bottom-up BGRA with alpha. Transparent pixels are also marked
	// in the AND mask so older Windows shell paths do not show black corners.
	for y := 0; y < h; y++ {
		srcY := h - 1 - y
		row := 40 + y*xorStride
		for x := 0; x < w; x++ {
			r, g, b, a := img.At(x, srcY).RGBA()
			i := row + x*4
			dib[i+0] = byte(b >> 8)
			dib[i+1] = byte(g >> 8)
			dib[i+2] = byte(r >> 8)
			dib[i+3] = byte(a >> 8)
			if a < 0x8000 {
				maskByte := andStart + y*andRow + x/8
				dib[maskByte] |= 1 << uint(7-x%8)
			}
		}
	}
	return dib
}
