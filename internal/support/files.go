package support

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	pdfapi "github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu"
	pdfmodel "github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	pdftypes "github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
	_ "golang.org/x/image/webp"
	"golang.org/x/text/unicode/norm"
)

const MaxFileBytes = 10 << 20
const MaxMessageFileBytes = 25 << 20
const MaxImagePixels = 12_000_000

var ErrFile = errors.New("ไฟล์ไม่ผ่านการตรวจสอบ รองรับ JPG, PNG, WebP และ PDF ที่ไม่มีเนื้อหาทำงานแฝง ขนาดไม่เกิน 10 MB")
var ErrQuota = errors.New("เกินโควตาไฟล์แนบ กรุณาลบไฟล์ร่างที่ไม่ใช้ หรือรอแล้วลองใหม่")
var ErrRate = errors.New("ส่งบ่อยเกินไป กรุณารอสักครู่แล้วลองใหม่")

// ValidateFile checks the extension, detected bytes and parsed structure. Images
// are re-encoded to discard metadata and trailing payloads. PDFs are never inline.
func ValidateFile(name string, body []byte) (cleanName, mime string, clean []byte, err error) {
	defer func() {
		if recover() != nil {
			cleanName, mime, clean, err = "", "", nil, ErrFile
		}
	}()
	name = norm.NFC.String(strings.TrimSpace(name))
	if !utf8.ValidString(name) || name == "" || utf8.RuneCountInString(name) > 160 || strings.ContainsAny(name, "/\\") || strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") {
		return "", "", nil, ErrFile
	}
	for _, r := range name {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return "", "", nil, ErrFile
		}
	}
	ext := strings.ToLower(filepath.Ext(name))
	expected := map[string]string{".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".webp": "image/webp", ".pdf": "application/pdf"}[ext]
	if expected == "" || len(body) == 0 || len(body) > MaxFileBytes {
		return "", "", nil, ErrFile
	}
	for _, part := range strings.Split(strings.ToLower(strings.TrimSuffix(name, filepath.Ext(name))), ".") {
		switch part {
		case "exe", "com", "bat", "cmd", "msi", "ps1", "js", "vbs", "html", "htm", "svg", "zip", "rar", "7z", "scr", "jar":
			return "", "", nil, ErrFile
		}
	}
	mime = http.DetectContentType(body)
	if mime != expected {
		return "", "", nil, ErrFile
	}
	if mime == "application/pdf" {
		if err = validatePDF(body); err != nil {
			return "", "", nil, ErrFile
		}
		return name, mime, body, nil
	}
	cfg, format, e := image.DecodeConfig(bytes.NewReader(body))
	if e != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 8192 || cfg.Height > 8192 || int64(cfg.Width)*int64(cfg.Height) > MaxImagePixels {
		return "", "", nil, ErrFile
	}
	if format != "jpeg" && format != "png" && format != "webp" {
		return "", "", nil, ErrFile
	}
	img, _, e := image.Decode(bytes.NewReader(body))
	if e != nil {
		return "", "", nil, ErrFile
	}
	var out bytes.Buffer
	// Canonicalize WebP to PNG; browser animation/script metadata is never retained.
	if mime == "image/jpeg" {
		e = jpeg.Encode(&out, img, &jpeg.Options{Quality: 88})
	} else {
		e = png.Encode(&out, img)
		if mime == "image/webp" {
			mime = "image/png"
			name = strings.TrimSuffix(name, filepath.Ext(name)) + ".png"
		}
	}
	if e != nil || out.Len() > MaxFileBytes {
		return "", "", nil, ErrFile
	}
	return name, mime, out.Bytes(), nil
}
func validatePDF(body []byte) error {
	if !bytes.HasPrefix(body, []byte("%PDF-")) {
		return ErrFile
	}
	eof := bytes.LastIndex(body, []byte("%%EOF"))
	if eof < 0 || len(bytes.TrimSpace(body[eof+5:])) != 0 {
		return ErrFile
	}
	conf := pdfmodel.NewDefaultConfiguration()
	conf.Offline = true
	conf.Optimize = false
	conf.DecodeAllStreams = false
	conf.Limits = pdfmodel.ResourceLimits{MaxStreamBytes: MaxFileBytes, MaxDecodeBytes: 16 << 20, MaxImagePixels: MaxImagePixels, MaxImageBytes: 48 << 20, MaxObjectCount: 5000, MaxObjectStreamCount: 5000, MaxObjectStreamFirst: 4 << 20, MaxXRefEntries: 5000, MaxRecursionDepth: 48}
	readCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx, e := pdfcpu.ReadWithContext(readCtx, &boundedPDFReader{ReadSeeker: bytes.NewReader(body), ctx: readCtx, remaining: 64 << 20}, conf)
	if e != nil || ctx.Encrypt != nil {
		return ErrFile
	}
	if e = pdfapi.ValidateContext(ctx); e != nil || ctx.PageCount < 1 || ctx.PageCount > 200 {
		return ErrFile
	}
	budget := 100000
	for _, entry := range ctx.Table {
		if entry != nil && !entry.Free {
			if e = checkPDFObject(entry.Object, 0, &budget); e != nil {
				return e
			}
		}
	}
	return nil
}
func checkPDFObject(obj pdftypes.Object, depth int, budget *int) error {
	*budget--
	if depth > 48 || *budget < 0 {
		return ErrFile
	}
	switch v := obj.(type) {
	case pdftypes.Dict:
		for key, value := range v {
			switch key {
			case "JS", "JavaScript", "OpenAction", "AA", "EmbeddedFiles", "EmbeddedFile", "EF", "RichMedia", "XFA", "Collection":
				return ErrFile
			}
			if key == "S" {
				if n, ok := value.(pdftypes.Name); ok {
					switch string(n) {
					case "JavaScript", "Launch", "SubmitForm", "ImportData", "GoToR", "GoToE", "Rendition", "Movie", "Sound":
						return ErrFile
					}
				}
			}
			if e := checkPDFObject(value, depth+1, budget); e != nil {
				return e
			}
		}
	case pdftypes.Array:
		for _, value := range v {
			if e := checkPDFObject(value, depth+1, budget); e != nil {
				return e
			}
		}
	case pdftypes.Name:
		switch string(v) {
		case "JavaScript", "Launch", "SubmitForm", "ImportData", "GoToR", "GoToE", "Rendition", "Movie", "Sound":
			return ErrFile
		}
	case *pdftypes.StreamDict:
		return checkPDFObject(v.Dict, depth+1, budget)
	case pdftypes.StreamDict:
		return checkPDFObject(v.Dict, depth+1, budget)
	}
	return nil
}

// Limit cumulative reads as well as individual stream sizes. Repeated offsets
// in a malformed cross-reference table cannot repeatedly consume the full file.
type boundedPDFReader struct {
	io.ReadSeeker
	ctx       context.Context
	remaining int64
}

func (r *boundedPDFReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if r.remaining <= 0 {
		return 0, ErrFile
	}
	if int64(len(p)) > r.remaining {
		p = p[:r.remaining]
	}
	n, err := r.ReadSeeker.Read(p)
	r.remaining -= int64(n)
	return n, err
}
func (r *boundedPDFReader) Seek(offset int64, whence int) (int64, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.ReadSeeker.Seek(offset, whence)
}
