package main

import (
	"archive/zip"
	"bytes"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFilingForms(t *testing.T) {
	zr, err := zip.NewReader(bytes.NewReader(filingFormsZip), int64(len(filingFormsZip)))
	if err != nil || len(zr.File) != 2 {
		t.Fatalf("zip: %v, %d files", err, len(zr.File))
	}
	s := &server{}
	for q, want := range map[string]string{"": "application/zip", "?file=instructions": "application/pdf", "?file=packet": "application/pdf"} {
		w := httptest.NewRecorder()
		s.filingForms(w, httptest.NewRequest("GET", filingFormsPath+q, nil))
		if ct := w.Header().Get("Content-Type"); ct != want {
			t.Errorf("%q: content type %q, want %q", q, ct, want)
		}
		if want == "application/pdf" && !strings.HasPrefix(w.Body.String(), "%PDF") {
			t.Errorf("%q: not a PDF", q)
		}
	}
}
