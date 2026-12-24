// Command make_icon generates assets/icon.png and assets/icon.ico for
// LanLink using only the Go standard library, so the repository does not
// need to store binary icon files. Run it from the repository root:
//
//	go run tools/make_icon.go
package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
)

const size = 256

func main() {
	img := draw()
	if err := os.MkdirAll("assets", 0o755); err != nil {
		fatal(err)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		fatal(err)
	}
	pngPath := filepath.Join("assets", "icon.png")
	if err := os.WriteFile(pngPath, buf.Bytes(), 0o644); err != nil {
		fatal(err)
	}
	icoPath := filepath.Join("assets", "icon.ico")
	if err := os.WriteFile(icoPath, wrapICO(buf.Bytes()), 0o644); err != nil {
		fatal(err)
	}
	fmt.Println("wrote", pngPath, "and", icoPath)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "make_icon:", err)
	os.Exit(1)
}

// wrapICO wraps PNG data in an ICO container (supported since Windows Vista).
func wrapICO(pngData []byte) []byte {
	var b bytes.Buffer
	// ICONDIR: reserved, type=1 (icon), count=1.
	binary.Write(&b, binary.LittleEndian, uint16(0))
	binary.Write(&b, binary.LittleEndian, uint16(1))
	binary.Write(&b, binary.LittleEndian, uint16(1))
	// ICONDIRENTRY: 256x256 is encoded as 0.
	b.WriteByte(0) // width
	b.WriteByte(0) // height
	b.WriteByte(0) // palette colors
	b.WriteByte(0) // reserved
	binary.Write(&b, binary.LittleEndian, uint16(1))  // color planes
	binary.Write(&b, binary.LittleEndian, uint16(32)) // bits per pixel
	binary.Write(&b, binary.LittleEndian, uint32(len(pngData)))
	binary.Write(&b, binary.LittleEndian, uint32(6+16)) // offset of PNG data
	b.Write(pngData)
	return b.Bytes()
}

type point struct{ x, y float64 }

// Two opposing horizontal arrows, in a 256x256 coordinate space.
var arrows = [][]point{
	// Upper arrow pointing right.
	{{56, 76}, {146, 76}, {146, 56}, {202, 96}, {146, 136}, {146, 116}, {56, 116}},
	// Lower arrow pointing left.
	{{200, 140}, {110, 140}, {110, 120}, {54, 160}, {110, 200}, {110, 180}, {200, 180}},
}

func draw() *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	const ss = 4 // supersampling factor for anti-aliasing
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			var r, g, b, a float64
			for sy := 0; sy < ss; sy++ {
				for sx := 0; sx < ss; sx++ {
					px := float64(x) + (float64(sx)+0.5)/ss
					py := float64(y) + (float64(sy)+0.5)/ss
					c := sample(px, py)
					r += float64(c.R)
					g += float64(c.G)
					b += float64(c.B)
					a += float64(c.A)
				}
			}
			n := float64(ss * ss)
			img.SetRGBA(x, y, color.RGBA{
				R: uint8(r / n), G: uint8(g / n), B: uint8(b / n), A: uint8(a / n),
			})
		}
	}
	return img
}

func sample(x, y float64) color.RGBA {
	// Rounded-square background with a blue-to-teal diagonal gradient.
	if !insideRoundedRect(x, y, 8, 8, size-8, size-8, 52) {
		return color.RGBA{}
	}
	t := (x + y) / (2 * size)
	bg := lerpColor(
		color.RGBA{0x1D, 0x6F, 0xD8, 0xFF}, // blue
		color.RGBA{0x0E, 0xB5, 0xAC, 0xFF}, // teal
		t,
	)
	for _, arrow := range arrows {
		if insidePolygon(x, y, arrow) {
			return color.RGBA{0xFF, 0xFF, 0xFF, 0xFF}
		}
	}
	return bg
}

func insideRoundedRect(x, y, x0, y0, x1, y1, radius float64) bool {
	cx := math.Max(x0+radius, math.Min(x, x1-radius))
	cy := math.Max(y0+radius, math.Min(y, y1-radius))
	dx, dy := x-cx, y-cy
	return dx*dx+dy*dy <= radius*radius
}

func insidePolygon(x, y float64, poly []point) bool {
	inside := false
	for i, j := 0, len(poly)-1; i < len(poly); j, i = i, i+1 {
		xi, yi := poly[i].x, poly[i].y
		xj, yj := poly[j].x, poly[j].y
		if (yi > y) != (yj > y) && x < (xj-xi)*(y-yi)/(yj-yi)+xi {
			inside = !inside
		}
	}
	return inside
}

func lerpColor(a, b color.RGBA, t float64) color.RGBA {
	lerp := func(u, v uint8) uint8 {
		return uint8(float64(u) + (float64(v)-float64(u))*t)
	}
	return color.RGBA{lerp(a.R, b.R), lerp(a.G, b.G), lerp(a.B, b.B), 0xFF}
}
