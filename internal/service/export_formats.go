package service

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"path"
	"strings"

	"ta-payment-back/internal/docxgen"
)

// ExportFormats is a delivery preference. The canonical, frozen archive stays
// byte-for-byte unchanged, regardless of which representation is downloaded.
type ExportFormats struct{ XLSX, DOCX bool }

func ParseExportFormats(raw string) (ExportFormats, error) {
	if raw == "" {
		return ExportFormats{XLSX: true}, nil
	}
	out := ExportFormats{}
	for _, format := range strings.Split(raw, ",") {
		switch format {
		case "xlsx":
			out.XLSX = true
		case "docx":
			out.DOCX = true
		default:
			return out, Invalid("รูปแบบเอกสารต้องเป็น xlsx หรือ docx")
		}
	}
	return out, nil
}
func (f ExportFormats) Label() string {
	if f.XLSX && f.DOCX {
		return "xlsx,docx"
	}
	if f.DOCX {
		return "docx"
	}
	return "xlsx"
}
func (f ExportFormats) FileName(name string) string {
	if !f.DOCX {
		return name
	}
	suffix := "-docx"
	if f.XLSX {
		suffix = "-xlsx-docx"
	}
	return strings.TrimSuffix(name, ".zip") + suffix + ".zip"
}

func FormatPayoutArchive(body []byte, formats ExportFormats) ([]byte, error) {
	if !formats.XLSX && !formats.DOCX {
		return nil, Invalid("กรุณาเลือกรูปแบบเอกสารอย่างน้อยหนึ่งแบบ")
	}
	if !formats.DOCX {
		return body, nil
	}
	budget := int64(128 * 1024 * 1024)
	return formatPayoutArchive(body, formats, 0, &budget)
}
func formatPayoutArchive(body []byte, formats ExportFormats, depth int, budget *int64) ([]byte, error) {
	if depth > 2 {
		return nil, fmt.Errorf("payout archive nesting exceeds limit")
	}
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	names := map[string]bool{}
	add := func(name string, data []byte) error {
		if names[name] {
			return fmt.Errorf("duplicate payout document name")
		}
		names[name] = true
		if out.Len()+len(data) > 128*1024*1024 {
			return fmt.Errorf("payout archive exceeds limit")
		}
		w, e := zw.Create(name)
		if e != nil {
			return e
		}
		_, e = w.Write(data)
		return e
	}
	for _, entry := range zr.File {
		if path.IsAbs(entry.Name) || path.Clean(entry.Name) != strings.TrimSuffix(entry.Name, "/") || strings.HasPrefix(entry.Name, "../") {
			return nil, fmt.Errorf("invalid payout document path")
		}
		if entry.FileInfo().IsDir() {
			continue
		}
		if entry.UncompressedSize64 > uint64(*budget) {
			return nil, fmt.Errorf("payout documents exceed limit")
		}
		r, e := entry.Open()
		if e != nil {
			return nil, e
		}
		data, e := io.ReadAll(io.LimitReader(r, *budget+1))
		r.Close()
		if e != nil {
			return nil, e
		}
		*budget -= int64(len(data))
		if *budget < 0 {
			return nil, fmt.Errorf("payout documents exceed limit")
		}
		switch strings.ToLower(path.Ext(entry.Name)) {
		case ".zip":
			data, e = formatPayoutArchive(data, formats, depth+1, budget)
			if e == nil {
				e = add(entry.Name, data)
			}
		case ".xlsx":
			if formats.XLSX {
				if e = add(entry.Name, data); e != nil {
					return nil, e
				}
			}
			var word []byte
			word, e = docxgen.WorkbookDOCX(data)
			if e == nil {
				e = add(strings.TrimSuffix(entry.Name, path.Ext(entry.Name))+".docx", word)
			}
		default:
			e = add(entry.Name, data)
		}
		if e != nil {
			return nil, fmt.Errorf("payout document %s: %w", entry.Name, e)
		}
	}
	if err = zw.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
