package main

// View-only links: the document is shown as page pictures in a plain page, so the PDF itself never
// reaches the recipient's browser (a browser's own PDF viewer always offers Download and Print).
// Pages are drawn by PDFium compiled to WebAssembly: no cgo, no system packages in the image.

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"image/jpeg"
	"strings"
	"sync"
	"time"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/requests"
	"github.com/klippa-app/go-pdfium/webassembly"
)

const (
	viewerPageWidth = 1100 // pixels: sharp on a laptop, readable when zoomed
	viewerMaxPages  = 120  // a longer document is cut off with a note
)

var (
	pdfiumOnce sync.Once
	pdfiumPool pdfium.Pool
	pdfiumErr  error
)

func pdfiumInstance() (pdfium.Pdfium, error) {
	pdfiumOnce.Do(func() {
		pdfiumPool, pdfiumErr = webassembly.Init(webassembly.Config{MinIdle: 0, MaxIdle: 1, MaxTotal: 2})
	})
	if pdfiumErr != nil {
		return nil, pdfiumErr
	}
	return pdfiumPool.GetInstance(60 * time.Second)
}

// renderPDFPages draws each page as a JPEG; total is the document's page count.
func renderPDFPages(pdf []byte) (pages [][]byte, total int, err error) {
	inst, err := pdfiumInstance()
	if err != nil {
		return nil, 0, fmt.Errorf("page renderer unavailable: %w", err)
	}
	defer inst.Close()
	doc, err := inst.OpenDocument(&requests.OpenDocument{File: &pdf})
	if err != nil {
		return nil, 0, fmt.Errorf("the document could not be opened: %w", err)
	}
	defer inst.FPDF_CloseDocument(&requests.FPDF_CloseDocument{Document: doc.Document})
	pc, err := inst.FPDF_GetPageCount(&requests.FPDF_GetPageCount{Document: doc.Document})
	if err != nil {
		return nil, 0, err
	}
	total = pc.PageCount
	n := min(total, viewerMaxPages)
	for i := 0; i < n; i++ {
		res, err := inst.RenderPageInPixels(&requests.RenderPageInPixels{
			Page:  requests.Page{ByIndex: &requests.PageByIndex{Document: doc.Document, Index: i}},
			Width: viewerPageWidth,
		})
		if err != nil {
			return nil, total, fmt.Errorf("page %d could not be drawn: %w", i+1, err)
		}
		var buf bytes.Buffer
		err = jpeg.Encode(&buf, res.Result.Image, &jpeg.Options{Quality: 82})
		res.Cleanup()
		if err != nil {
			return nil, total, err
		}
		pages = append(pages, buf.Bytes())
	}
	if len(pages) == 0 {
		return nil, total, errors.New("the document has no pages")
	}
	return pages, total, nil
}

// viewOnlyPage is the page a view-only link shows: the document's pages as pictures, no script,
// nothing to save or print. Pictures are inline, so the same page works signed in (fetched with a
// token) and through a public or name-and-email link.
func viewOnlyPage(name, caseNumber string, pages [][]byte, total int) string {
	var b strings.Builder
	b.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">`)
	b.WriteString(`<title>` + escHTML(name) + ` — view only</title><style>
:root{color-scheme:light}
body{margin:0;background:#e9ecef;font:14px/1.45 system-ui,-apple-system,sans-serif;color:#1f2937;-webkit-user-select:none;user-select:none}
header{position:sticky;top:0;background:#123B2F;color:#fff;padding:10px 16px;display:flex;flex-wrap:wrap;gap:4px 16px;align-items:baseline}
header b{font-size:15px}header span{opacity:.8;font-size:13px}
main{max-width:1000px;margin:0 auto;padding:16px 10px 40px}
img{display:block;width:100%;height:auto;margin:0 0 14px;background:#fff;box-shadow:0 1px 4px rgba(0,0,0,.18);pointer-events:none;-webkit-user-drag:none;-webkit-touch-callout:none}
p.more{text-align:center;color:#6b7280}
@media print{body *{display:none!important}body::after{content:"This document is shared for viewing only.";display:block;padding:40px;font:16px system-ui}}
</style></head><body>`)
	b.WriteString(`<header><b>` + escHTML(name) + `</b><span>Case ` + escHTML(caseNumber) + ` · view only: downloading and printing are turned off for this link</span></header><main>`)
	for i, p := range pages {
		fmt.Fprintf(&b, `<img alt="Page %d" draggable="false" src="data:image/jpeg;base64,%s">`, i+1, base64.StdEncoding.EncodeToString(p))
	}
	if total > len(pages) {
		fmt.Fprintf(&b, `<p class="more">Showing the first %d of %d pages. Ask your case coordinator for the rest.</p>`, len(pages), total)
	}
	b.WriteString(`</main></body></html>`)
	return b.String()
}
