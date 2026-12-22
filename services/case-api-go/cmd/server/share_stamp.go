package main

// Marks drawn on the page pictures of a view-only link:
//   - the viewer's identity (name/e-mail or organization, case, date-time, IP) tiled diagonally
//     across the whole page, so a cropped screenshot still names who took it;
//   - a short trace code repeated in a tint too faint to notice, so a leaked copy can be traced
//     even with the visible marks cut away (revealTrace brings it out again).

import (
	"image"
	"image/color"
	"image/draw"
	"math"
	"sync"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/gofont/goregular"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/f64"
	"golang.org/x/image/math/fixed"
)

var (
	stampFontsOnce      sync.Once
	stampBold, stampReg *opentype.Font
)

func stampFace(bold bool, size float64) font.Face {
	stampFontsOnce.Do(func() {
		stampBold, _ = opentype.Parse(gobold.TTF)
		stampReg, _ = opentype.Parse(goregular.TTF)
	})
	f := stampReg
	if bold {
		f = stampBold
	}
	face, err := opentype.NewFace(f, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingFull})
	if err != nil {
		return nil
	}
	return face
}

// traceTint: how dark the hidden code is on white (255 -> about 246). Invisible at a glance,
// recoverable by revealTrace even after JPEG compression and resizing.
const traceTint = 16

// stampViewerPage returns the page picture with the identity tiled over it (when identity has
// lines) and the trace code hidden in it (when trace is set).
func stampViewerPage(src image.Image, identity []string, trace string) *image.RGBA {
	b := src.Bounds()
	out := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(out, out.Bounds(), src, b.Min, draw.Src)
	scale := float64(b.Dx()) / float64(viewerPageWidth)
	if trace != "" {
		if face := stampFace(true, 15*scale); face != nil {
			text := "ref " + trace
			w := font.MeasureString(face, text).Ceil()
			stepX, stepY := w+int(70*scale), int(64*scale)
			ink := image.NewUniform(color.NRGBA{0, 0, 0, traceTint})
			for row, y := 0, int(30*scale); y < b.Dy(); row, y = row+1, y+stepY {
				for x := -(row % 2) * stepX / 2; x < b.Dx(); x += stepX {
					d := &font.Drawer{Dst: out, Src: ink, Face: face, Dot: fixed.P(x, y)}
					d.DrawString(text)
				}
			}
		}
	}
	if len(identity) > 0 {
		if tile := identityTile(identity, scale); tile != nil {
			tb := tile.Bounds()
			stepX, stepY := tb.Dx()+int(30*scale), tb.Dy()+int(10*scale)
			mask := image.NewUniform(color.Alpha{46})
			for row, y := 0, -tb.Dy()/3; y < b.Dy(); row, y = row+1, y+stepY {
				for x := -(row%2)*stepX/2 - tb.Dx()/4; x < b.Dx(); x += stepX {
					r := image.Rect(x, y, x+tb.Dx(), y+tb.Dy())
					draw.DrawMask(out, r, tile, tb.Min, mask, image.Point{}, draw.Over)
				}
			}
		}
	}
	return out
}

// identityTile: the identity lines drawn in red, turned 30 degrees, on a transparent picture.
func identityTile(lines []string, scale float64) *image.RGBA {
	face := stampFace(true, 16*scale)
	if face == nil {
		return nil
	}
	lineH := int(22 * scale)
	w := 0
	for _, l := range lines {
		w = max(w, font.MeasureString(face, l).Ceil())
	}
	pad := int(12 * scale)
	flat := image.NewRGBA(image.Rect(0, 0, w+2*pad, lineH*len(lines)+2*pad))
	ink := image.NewUniform(color.RGBA{176, 18, 38, 255})
	for i, l := range lines {
		d := &font.Drawer{Dst: flat, Src: ink, Face: face, Dot: fixed.P(pad, pad+lineH*(i+1)-int(5*scale))}
		d.DrawString(l)
	}
	theta := -30 * math.Pi / 180
	c, s := math.Cos(theta), math.Sin(theta)
	fw, fh := float64(flat.Bounds().Dx()), float64(flat.Bounds().Dy())
	rw := int(math.Abs(fw*c) + math.Abs(fh*s) + 2)
	rh := int(math.Abs(fw*s) + math.Abs(fh*c) + 2)
	rot := image.NewRGBA(image.Rect(0, 0, rw, rh))
	// Maps the flat tile's points onto the turned one: rotate about the centres.
	cx, cy, dx, dy := fw/2, fh/2, float64(rw)/2, float64(rh)/2
	aff := f64.Aff3{c, -s, dx - c*cx + s*cy, s, c, dy - s*cx - c*cy}
	xdraw.BiLinear.Transform(rot, aff, flat, flat.Bounds(), xdraw.Over, nil)
	return rot
}

// revealTrace stretches the near-white tones of a picture so the faint trace code shows. Staff run
// it on a leaked screenshot, read the code, and look it up.
func revealTrace(src image.Image) *image.Gray {
	b := src.Bounds()
	out := image.NewGray(image.Rect(0, 0, b.Dx(), b.Dy()))
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, _ := src.At(x, y).RGBA()
			l := (299*float64(r>>8) + 587*float64(g>>8) + 114*float64(bl>>8)) / 1000
			v := (l - 241) * 255 / 12
			out.SetGray(x-b.Min.X, y-b.Min.Y, color.Gray{uint8(math.Max(0, math.Min(255, v)))})
		}
	}
	return out
}
