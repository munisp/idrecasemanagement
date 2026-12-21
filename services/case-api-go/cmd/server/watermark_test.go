package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"testing"

)

func TestWatermarkText(t *testing.T) {
	if got := watermarkText("Jane Doe (jane@x.com)", "FL26-000001", "Dec 22, 2026"); got != "Shared with Jane Doe (jane@x.com) · Case FL26-000001 · Dec 22, 2026" {
		t.Fatalf("got %q", got)
	}
}

func TestWatermarkPNG(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 600, 400))
	for i := range img.Pix {
		img.Pix[i] = 255
	}
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	out, err := applyWatermark(context.Background(), "x.png", b.Bytes(), "Shared with QA · Case FL26-1")
	if err != nil {
		t.Fatal(err)
	}
	got, err := png.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	dark := 0
	for y := 0; y < 400; y++ {
		for x := 0; x < 600; x++ {
			if c := color.GrayModel.Convert(got.At(x, y)).(color.Gray); c.Y < 240 {
				dark++
			}
		}
	}
	if dark == 0 {
		t.Fatal("no watermark pixels")
	}
}

func minimalPDF() []byte {
	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Resources << >> >>",
		"<< /Length 0 >>\nstream\n\nendstream",
	}
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	offs := []int{}
	for i, o := range objs {
		offs = append(offs, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	x := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, o := range offs {
		fmt.Fprintf(&b, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, x)
	return b.Bytes()
}

func TestWatermarkPDF(t *testing.T) {
	in := minimalPDF()
	out, err := applyWatermark(context.Background(), "a.pdf", in, "Shared with QA · Case FL26-1 · Dec 22, 2026")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(out, []byte("%PDF")) || len(out) <= len(in) {
		t.Fatalf("not stamped: %d -> %d bytes", len(in), len(out))
	}
	if p := os.Getenv("WM_SAMPLE_PDF"); p != "" {
		raw, _ := os.ReadFile(p)
		o2, err := applyWatermark(context.Background(), p, raw, "Shared with Jane Doe (jane@example.com) · Case FL25-023 · Dec 22, 2026")
		if err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(os.Getenv("WM_OUT"), o2, 0o644)
	}
}

func TestWatermarkRefusesDocx(t *testing.T) {
	if canWatermark("a.docx", []byte("PK\x03\x04")) {
		t.Fatal("docx should not be watermarkable")
	}
	if _, err := applyWatermark(context.Background(), "a.docx", []byte("PK\x03\x04"), "x"); err != errNoWatermark {
		t.Fatal(err)
	}
}
