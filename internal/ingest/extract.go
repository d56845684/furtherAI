package ingest

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/requests"
	"github.com/klippa-app/go-pdfium/webassembly"
)

const maxDoc = 50 << 20 // 50MB per document

// Extract returns the document text: text-like types as-is, PDF via pdfium
// compiled to WebAssembly (go-pdfium + wazero: pure Go, no cgo, handles CJK /
// ToUnicode CMaps; text layer only — scanned PDFs yield nothing and are
// rejected as empty), DOCX by walking word/document.xml with the stdlib.
// ponytail: no OCR, no pptx/xlsx; add when someone uploads one.
func Extract(contentType, key string, r io.Reader) (string, error) {
	ext := strings.ToLower(path.Ext(key))
	b, err := io.ReadAll(io.LimitReader(r, maxDoc+1))
	if err != nil {
		return "", err
	}
	if len(b) > maxDoc {
		return "", fmt.Errorf("document larger than %d bytes", maxDoc)
	}
	var text string
	switch {
	case ext == ".pdf" || contentType == "application/pdf":
		text, err = extractPDF(b)
	case ext == ".docx" || contentType == "application/vnd.openxmlformats-officedocument.wordprocessingml.document":
		text, err = extractDOCX(b)
	case strings.HasPrefix(contentType, "text/"), ext == ".md", ext == ".txt", ext == ".csv", ext == ".json", ext == ".yaml", ext == ".yml":
		if !utf8.Valid(b) {
			return "", errors.New("not valid UTF-8 text")
		}
		text = string(b)
	default:
		return "", fmt.Errorf("unsupported document type %q (%s)", ext, contentType)
	}
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(text) == "" {
		return "", errors.New("document has no extractable text")
	}
	return text, nil
}

var (
	pdfOnce sync.Once
	pdfPool pdfium.Pool
	pdfErr  error
)

// pdfium is a ~6MB wasm module; initialise on first PDF, never per call.
func extractPDF(b []byte) (string, error) {
	pdfOnce.Do(func() { pdfPool, pdfErr = webassembly.Init(webassembly.Config{MinIdle: 1, MaxIdle: 2, MaxTotal: 4}) })
	if pdfErr != nil {
		return "", fmt.Errorf("pdfium init: %w", pdfErr)
	}
	inst, err := pdfPool.GetInstance(30 * time.Second)
	if err != nil {
		return "", fmt.Errorf("pdfium: %w", err)
	}
	defer inst.Close()
	doc, err := inst.OpenDocument(&requests.OpenDocument{File: &b})
	if err != nil {
		return "", fmt.Errorf("pdf: %w", err)
	}
	defer inst.FPDF_CloseDocument(&requests.FPDF_CloseDocument{Document: doc.Document})
	n, err := inst.FPDF_GetPageCount(&requests.FPDF_GetPageCount{Document: doc.Document})
	if err != nil {
		return "", fmt.Errorf("pdf: %w", err)
	}
	var sb strings.Builder
	for i := 0; i < n.PageCount; i++ {
		t, err := inst.GetPageText(&requests.GetPageText{Page: requests.Page{ByIndex: &requests.PageByIndex{Document: doc.Document, Index: i}}})
		if err != nil {
			return "", fmt.Errorf("pdf page %d: %w", i+1, err)
		}
		sb.WriteString(strings.ReplaceAll(t.Text, "\r\n", "\n"))
		sb.WriteString("\n\n")
	}
	return sb.String(), nil
}

// extractDOCX reads word/document.xml: <w:t> text, <w:tab/> → tab, </w:p> → newline.
func extractDOCX(b []byte) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return "", fmt.Errorf("docx: %w", err)
	}
	var doc io.ReadCloser
	for _, f := range zr.File {
		if f.Name == "word/document.xml" {
			if doc, err = f.Open(); err != nil {
				return "", err
			}
			break
		}
	}
	if doc == nil {
		return "", errors.New("docx: word/document.xml missing")
	}
	defer doc.Close()
	var sb strings.Builder
	dec := xml.NewDecoder(io.LimitReader(doc, maxDoc))
	inText := false
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", fmt.Errorf("docx xml: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "t":
				inText = true
			case "tab":
				sb.WriteByte('\t')
			case "br", "cr":
				sb.WriteByte('\n')
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "t":
				inText = false
			case "p":
				sb.WriteByte('\n')
			}
		case xml.CharData:
			if inText {
				sb.Write(t)
			}
		}
	}
	return sb.String(), nil
}
