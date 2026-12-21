package main

// Watermarks for shared documents. A link with watermark on stamps every page
// (PDF) or the whole picture (PNG/JPEG) with who it was shared with, the case
// number and the date, so a copy that travels further still says where it came
// from. Other file types cannot be stamped: a watermarked link refuses them
// rather than letting an unmarked copy out.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"strings"
	"sync"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
)

// errNoWatermark: this kind of file cannot carry a watermark.
var errNoWatermark = errors.New("this file type cannot be watermarked")

var pdfcpuOnce sync.Once

// watermarkText is what goes on the page: who, which case, when.
func watermarkText(recipient, caseNumber, date string) string {
	parts := []string{}
	if recipient != "" {
		parts = append(parts, "Shared with "+recipient)
	}
	if caseNumber != "" {
		parts = append(parts, "Case "+caseNumber)
	}
	if date != "" {
		parts = append(parts, date)
	}
	// pdfcpu treats a comma inside the text as plain text, but keep it to one tidy line.
	return strings.Join(parts, " · ")
}

// canWatermark: the file types applyWatermark can stamp.
func canWatermark(name string, raw []byte) bool {
	switch wmKind(name, raw) {
	case "pdf", "png", "jpeg":
		return true
	}
	return false
}

func wmKind(name string, raw []byte) string {
	switch {
	case bytes.HasPrefix(raw, []byte("%PDF")):
		return "pdf"
	case bytes.HasPrefix(raw, []byte("\x89PNG")):
		return "png"
	case bytes.HasPrefix(raw, []byte("\xff\xd8\xff")):
		return "jpeg"
	}
	n := strings.ToLower(name)
	switch {
	case strings.HasSuffix(n, ".pdf"):
		return "pdf"
	case strings.HasSuffix(n, ".png"):
		return "png"
	case strings.HasSuffix(n, ".jpg"), strings.HasSuffix(n, ".jpeg"):
		return "jpeg"
	}
	return ""
}

// applyWatermark returns a stamped copy of raw.
func applyWatermark(ctx context.Context, name string, raw []byte, text string) ([]byte, error) {
	switch wmKind(name, raw) {
	case "pdf":
		return watermarkPDF(ctx, raw, text)
	case "png", "jpeg":
		return watermarkImage(raw, text)
	}
	return nil, errNoWatermark
}

func watermarkPDF(ctx context.Context, raw []byte, text string) ([]byte, error) {
	pdfcpuOnce.Do(api.DisableConfigDir) // no config files on the container's disk
	conf := model.NewDefaultConfiguration()
	conf.ValidationMode = model.ValidationRelaxed
	// Diagonal, light grey, see-through, scaled to the page: readable, but the page under it stays readable too.
	wm, err := api.TextWatermark(ctx, text, "font:Helvetica, points:24, rot:45, scale:0.85 rel, opacity:0.35, fillc:#b91c1c", true, false, types.POINTS, conf)
	if err != nil {
		return nil, fmt.Errorf("watermark: %w", err)
	}
	var out bytes.Buffer
	if err := api.AddWatermarks(ctx, bytes.NewReader(raw), &out, nil, wm, conf); err != nil {
		return nil, fmt.Errorf("watermark: %w", err)
	}
	return out.Bytes(), nil
}

// watermarkImage tiles the text across the picture at about a fifth of its width per line.
func watermarkImage(raw []byte, text string) ([]byte, error) {
	src, format, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("watermark: %w", err)
	}
	b := src.Bounds()
	canvas := image.NewRGBA(b)
	draw.Draw(canvas, b, src, b.Min, draw.Src)

	// Draw the text once, small, then scale it up: basicfont has one size.
	face := basicfont.Face7x13
	tw := font.MeasureString(face, text).Ceil() + 8
	small := image.NewRGBA(image.Rect(0, 0, tw, 18))
	d := &font.Drawer{Dst: small, Src: image.NewUniform(color.RGBA{75, 85, 99, 255}), Face: face, Dot: fixed.P(4, 13)}
	d.DrawString(text)

	targetW := b.Dx() * 2 / 3
	if targetW < tw {
		targetW = tw
	}
	scale := float64(targetW) / float64(tw)
	big := image.NewRGBA(image.Rect(0, 0, targetW, int(float64(18)*scale)))
	xdraw.ApproxBiLinear.Scale(big, big.Bounds(), small, small.Bounds(), xdraw.Src, nil)

	mask := image.NewUniform(color.Alpha{70}) // ~27% opaque
	step := big.Bounds().Dy() * 4
	if step < 40 {
		step = 40
	}
	row := 0
	for y := b.Min.Y + step/2; y < b.Max.Y; y += step {
		x := b.Min.X + (row%2)*(b.Dx()/6) - b.Dx()/12
		r := image.Rect(x, y, x+big.Bounds().Dx(), y+big.Bounds().Dy())
		draw.DrawMask(canvas, r, big, image.Point{}, mask, image.Point{}, draw.Over)
		row++
	}
	var out bytes.Buffer
	if format == "png" {
		err = png.Encode(&out, canvas)
	} else {
		err = jpeg.Encode(&out, canvas, &jpeg.Options{Quality: 90})
	}
	if err != nil {
		return nil, fmt.Errorf("watermark: %w", err)
	}
	return out.Bytes(), nil
}
