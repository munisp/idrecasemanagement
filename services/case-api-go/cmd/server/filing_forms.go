// filing_forms.go — the office's Claims Dispute Filing Instructions and the blank Filing Packet, sent to anyone who
// asks how to submit a dispute (client email 2026-12-22, "Dispute Submission Files.zip"). The "how to submit" email's
// {download_link} used to be a case link to the newest document on the case, which never was these forms.
package main

import (
	"archive/zip"
	"bytes"
	_ "embed"
	"fmt"
	"net/http"
	"strings"
)

//go:embed assets/filing_instructions.pdf
var filingInstructionsPDF []byte

//go:embed assets/filing_packet.pdf
var filingPacketPDF []byte

const (
	filingFormsPath     = "/api/share/filing-forms"
	filingFormsZipName  = "Claims Dispute Filing Instructions and Filing Packet.zip"
	filingFormsTemplate = "submission_instructions" // the email whose {download_link} is these forms
)

// The files as the office names them (their dates are the versions in use).
var filingFormFiles = []struct {
	name string
	data *[]byte
}{
	{"Claims Dispute Filing Instructions 12.15.2026.pdf", &filingInstructionsPDF},
	{"Claim Dispute Resolution Program Filing Packet 01.02.2026.pdf", &filingPacketPDF},
}

// filingFormsZip is built once: the two forms in one download.
var filingFormsZip = func() []byte {
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	for _, f := range filingFormFiles {
		w, err := zw.Create(f.name)
		if err == nil {
			_, _ = w.Write(*f.data)
		}
	}
	_ = zw.Close()
	return b.Bytes()
}()

// filingForms: GET /api/share/filing-forms -- both forms as one zip; ?file=instructions|packet for one PDF. Public,
// like the Large Volume policy: they are the program's blank forms, nothing of any case.
func (s *server) filingForms(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "public, max-age=3600")
	switch r.URL.Query().Get("file") {
	case "instructions", "packet":
		f := filingFormFiles[0]
		if r.URL.Query().Get("file") == "packet" {
			f = filingFormFiles[1]
		}
		w.Header().Set("Content-Type", "application/pdf")
		w.Header().Set("Content-Disposition", fmt.Sprintf("inline; filename=%q", f.name))
		_, _ = w.Write(*f.data)
	default:
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filingFormsZipName))
		_, _ = w.Write(filingFormsZip)
	}
}

// filingFormsURL is the public download link the "how to submit" email carries.
func (s *server) filingFormsURL() string {
	return strings.TrimRight(s.cfg.PortalBaseURL, "/") + filingFormsPath
}
