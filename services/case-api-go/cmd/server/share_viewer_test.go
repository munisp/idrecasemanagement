package main

import (
	"fmt"
	"image"
	"strings"
	"testing"
)

// onePagePDF is a minimal valid PDF with one line of text.
func onePagePDF() []byte {
	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>",
		"", // content stream, below
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
	}
	content := "BT /F1 24 Tf 72 700 Td (View only test) Tj ET"
	objs[3] = fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content)
	var b strings.Builder
	b.WriteString("%PDF-1.4\n")
	offs := []int{}
	for i, o := range objs {
		offs = append(offs, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, o := range offs {
		fmt.Fprintf(&b, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)
	return []byte(b.String())
}

func TestRenderPDFPagesAndViewer(t *testing.T) {
	pages, total, err := renderPDFPages(onePagePDF(), func(im image.Image) image.Image {
		return stampViewerPage(im, []string{"Dr. Test Viewer (t@example.test)", "Case FL26-1 · 22 Dec 2026 10:00 UTC · IP 10.0.0.1"}, "ABCD-EFGH")
	})
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(pages) != 1 || len(pages[0]) < 1000 || pages[0][0] != 0xFF || pages[0][1] != 0xD8 {
		t.Fatalf("want one JPEG page, got total=%d pages=%d", total, len(pages))
	}
	html := viewOnlyPage(`Letter <x>.pdf`, "FL26-1", pages, 3, "ABCD-EFGH", "https://portal.test/api/share/event")
	for _, want := range []string{`data:image/jpeg;base64,`, `Letter &lt;x&gt;.pdf`, "view only", "first 1 of 3 pages", "@media print", `"ABCD-EFGH"`, "sendBeacon", "printscreen"} {
		if !strings.Contains(html, want) {
			t.Errorf("viewer page lacks %q", want)
		}
	}
	for _, bad := range []string{"application/pdf", "download="} {
		if strings.Contains(html, bad) {
			t.Errorf("viewer page must not contain %q", bad)
		}
	}
}

func TestRenderPDFPagesRejectsJunk(t *testing.T) {
	if _, _, err := renderPDFPages([]byte("not a pdf"), nil); err == nil {
		t.Fatal("junk should not render")
	}
}
