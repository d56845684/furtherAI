package ingest

import (
	"archive/zip"
	"bytes"
	"os"
	"strings"
	"testing"
)

// Fixtures: deploy/sample-docs/*.pdf (cupsfilter) and *.docx (textutil),
// generated from the .md samples.
func TestExtract(t *testing.T) {
	pdfBytes, err := os.ReadFile("../../deploy/sample-docs/sales-travel-policy.pdf")
	if err != nil {
		t.Skip(err)
	}
	text, err := Extract("application/pdf", "x/sales-travel-policy.pdf", bytes.NewReader(pdfBytes))
	if err != nil || !strings.Contains(text, "商務車廂") {
		t.Fatalf("pdf: err=%v text=%q", err, firstN(text, 200))
	}

	docx, _ := os.ReadFile("../../deploy/sample-docs/hr-leave-policy.docx")
	text, err = Extract("", "x/hr-leave-policy.docx", bytes.NewReader(docx))
	if err != nil || !strings.Contains(text, "特休") || strings.Count(text, "\n") < 3 {
		t.Fatalf("docx: err=%v text=%q", err, firstN(text, 200))
	}

	// hand-built docx: tabs, breaks, paragraphs
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("word/document.xml")
	w.Write([]byte(`<?xml version="1.0"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>` +
		`<w:p><w:r><w:t>A</w:t><w:tab/><w:t xml:space="preserve">B </w:t><w:br/><w:t>C</w:t></w:r></w:p><w:p><w:r><w:t>D</w:t></w:r></w:p></w:body></w:document>`))
	zw.Close()
	text, err = Extract("", "a.docx", &buf)
	if err != nil || text != "A\tB \nC\nD\n" {
		t.Fatalf("docx tokens: %q %v", text, err)
	}

	for name, in := range map[string]struct{ ct, key, body string }{
		"garbage pdf": {"application/pdf", "a.pdf", "%PDF-1.4 nope"},
		"empty docx":  {"", "a.docx", "PK"},
		"unsupported": {"image/png", "a.png", "\x89PNG"},
		"binary text": {"text/plain", "a.txt", "\xff\xfe"},
		"empty text":  {"text/plain", "a.txt", "   \n"},
	} {
		if _, err := Extract(in.ct, in.key, strings.NewReader(in.body)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func firstN(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
