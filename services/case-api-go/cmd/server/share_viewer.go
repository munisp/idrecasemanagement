package main

// View-only links: the document is shown as page pictures in a plain page, so the PDF itself never
// reaches the recipient's browser (a browser's own PDF viewer always offers Download and Print).
// Pages are drawn by PDFium compiled to WebAssembly: no cgo, no system packages in the image.

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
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

// renderPDFPages draws each page as a JPEG, passing each picture through mark first when given;
// total is the document's page count.
func renderPDFPages(pdf []byte, mark func(image.Image) image.Image) (pages [][]byte, total int, err error) {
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
		var pic image.Image = res.Result.Image
		if mark != nil {
			pic = mark(pic)
		}
		var buf bytes.Buffer
		err = jpeg.Encode(&buf, pic, &jpeg.Options{Quality: 86})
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
func viewOnlyPage(name, caseNumber string, pages [][]byte, total int, trace, eventURL string) string {
	var b strings.Builder
	b.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">`)
	b.WriteString(`<title>` + escHTML(name) + ` — view only</title><style>
:root{color-scheme:light}
body{margin:0;background:#e9ecef;font:14px/1.45 system-ui,-apple-system,sans-serif;color:#1f2937;-webkit-user-select:none;user-select:none}
header{position:sticky;top:0;background:#123B2F;color:#fff;padding:10px 16px;display:flex;flex-wrap:wrap;gap:4px 16px;align-items:baseline}
header b{font-size:15px}header span{opacity:.8;font-size:13px}
main{max-width:1000px;margin:0 auto;padding:16px 10px 40px}
img{display:block;width:100%;height:auto;margin:0 0 14px;background:#fff;box-shadow:0 1px 4px rgba(0,0,0,.18);pointer-events:none;-webkit-user-drag:none;-webkit-touch-callout:none}
main{transition:filter .08s}
body.hid main{filter:blur(22px) grayscale(1)}
#shield{display:none;position:fixed;inset:0;align-items:center;justify-content:center;text-align:center;font-size:16px;color:#123B2F;padding:20px}
body.hid #shield{display:flex}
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
	b.WriteString(`</main><div id="shield"><p><b>The document is hidden while this window is not in use.</b><br>Click here to keep reading.</p></div>`)
	if trace != "" {
		// Hides the pages when the window loses focus (most capture tools take it) or a capture or
		// print key is pressed, empties the clipboard after Print Screen, and reports the attempt.
		fmt.Fprintf(&b, `<script>(()=>{const T=%q,U=%q;let n=0;const B=document.body;
const hide=v=>B.classList.toggle("hid",v);
const log=k=>{if(n++<10)try{navigator.sendBeacon(U,new Blob([JSON.stringify({trace:T,kind:k})],{type:"text/plain"}))}catch(e){}};
addEventListener("blur",()=>hide(true));addEventListener("focus",()=>hide(false));
document.getElementById("shield").addEventListener("click",()=>{hide(false);focus()});
document.addEventListener("visibilitychange",()=>hide(document.hidden));
addEventListener("keydown",e=>{const k=(e.key||"").toLowerCase();
 if(k==="printscreen"){hide(true);log("printscreen");return}
 if((e.metaKey||e.ctrlKey)&&k==="p"){e.preventDefault();hide(true);log("print");setTimeout(()=>hide(false),1500);return}
 if((e.metaKey&&e.shiftKey&&["3","4","5","s"].includes(k))||(e.key==="s"&&e.shiftKey&&e.metaKey)||(e.ctrlKey&&e.shiftKey&&k==="s")){hide(true);log("capture");setTimeout(()=>hide(false),2500);return}
 if(k==="f12"||((e.metaKey||e.ctrlKey)&&e.shiftKey&&["i","j","c"].includes(k))){e.preventDefault();log("devtools")}},true);
addEventListener("keyup",e=>{if((e.key||"").toLowerCase()==="printscreen"){try{navigator.clipboard.writeText("")}catch(x){}setTimeout(()=>hide(false),1500)}},true);
addEventListener("contextmenu",e=>e.preventDefault());addEventListener("dragstart",e=>e.preventDefault());
addEventListener("beforeprint",()=>{hide(true);log("print")});addEventListener("afterprint",()=>hide(false));})();</script>`, trace, eventURL)
	}
	b.WriteString(`</body></html>`)
	return b.String()
}
