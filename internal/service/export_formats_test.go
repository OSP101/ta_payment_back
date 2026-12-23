package service

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xuri/excelize/v2"
	"ta-payment-back/internal/docxgen"
)

func formatArchive(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for n, v := range files {
		w, e := z.Create(n)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = w.Write(v); e != nil {
			t.Fatal(e)
		}
	}
	if e := z.Close(); e != nil {
		t.Fatal(e)
	}
	return b.Bytes()
}
func formatEntries(t *testing.T, body []byte) map[string][]byte {
	t.Helper()
	z, e := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if e != nil {
		t.Fatal(e)
	}
	m := map[string][]byte{}
	for _, f := range z.File {
		r, e := f.Open()
		if e != nil {
			t.Fatal(e)
		}
		m[f.Name], e = io.ReadAll(r)
		r.Close()
		if e != nil {
			t.Fatal(e)
		}
	}
	return m
}
func wordTexts(t *testing.T, body []byte) (map[string]bool, string) {
	t.Helper()
	parts := formatEntries(t, body)
	raw := string(parts["word/document.xml"])
	d := xml.NewDecoder(strings.NewReader(raw))
	texts := map[string]bool{}
	for {
		tok, e := d.Token()
		if e == io.EOF {
			break
		}
		if e != nil {
			t.Fatal(e)
		}
		if start, ok := tok.(xml.StartElement); ok && start.Name.Local == "t" {
			var v string
			if e = d.DecodeElement(&v, &start); e != nil {
				t.Fatal(e)
			}
			texts[v] = true
		}
	}
	return texts, raw
}

func TestExportFormats_SelectionAndNestedArchive(t *testing.T) {
	f := excelize.NewFile()
	defer f.Close()
	f.SetCellValue("Sheet1", "A1", "ยอดเบิก 1,234.56 บาท")
	b, _ := f.WriteToBuffer()
	original := formatArchive(t, map[string][]byte{"course/course.zip": formatArchive(t, map[string][]byte{"claim.xlsx": b.Bytes(), "workload.docx": []byte("original workload"), "attachment.pdf": []byte("original pdf")}), "manifest.json": []byte(`{"total_baht":1234.56}`)})
	for _, raw := range []string{"", "xlsx", "docx", "xlsx,docx"} {
		t.Run(raw, func(t *testing.T) {
			formats, e := ParseExportFormats(raw)
			if e != nil {
				t.Fatal(e)
			}
			out, e := FormatPayoutArchive(original, formats)
			if e != nil {
				t.Fatal(e)
			}
			if !formats.DOCX && !bytes.Equal(original, out) {
				t.Fatal("default changed canonical archive")
			}
			outer := formatEntries(t, out)
			inner := formatEntries(t, outer["course/course.zip"])
			if (inner["claim.xlsx"] != nil) != formats.XLSX {
				t.Fatal("Excel selection ignored")
			}
			if (inner["claim.docx"] != nil) != formats.DOCX {
				t.Fatal("Word selection ignored")
			}
			if formats.DOCX {
				text, _ := wordTexts(t, inner["claim.docx"])
				if !text["ยอดเบิก 1,234.56 บาท"] {
					t.Fatal("Word amount missing")
				}
			}
			if string(inner["workload.docx"]) != "original workload" || string(inner["attachment.pdf"]) != "original pdf" {
				t.Fatal("existing attachments changed")
			}
			if !bytes.Equal(outer["manifest.json"], formatEntries(t, original)["manifest.json"]) {
				t.Fatal("financial manifest changed")
			}
		})
	}
	for _, raw := range []string{"pdf", "docx,", "DOCX", "xlsx,exe"} {
		if _, e := ParseExportFormats(raw); e == nil {
			t.Errorf("invalid format %q accepted", raw)
		}
	}
	if _, e := FormatPayoutArchive(original, ExportFormats{}); e == nil {
		t.Fatal("empty selection accepted")
	}
	if _, e := FormatPayoutArchive(formatArchive(t, map[string][]byte{"broken.xlsx": []byte("bad workbook")}), ExportFormats{DOCX: true}); e == nil {
		t.Fatal("corrupt workbook was sent")
	}
}

func TestExportFormats_OfficialFormsAndEveryPrintedCell(t *testing.T) {
	f, _, _ := combinedFixture(t)
	st, e := newClaimStyles(f)
	if e != nil {
		t.Fatal(e)
	}
	gd := &gradEvidenceData{CourseCode: "CC363001", AcademicYear: 2569, Semester: 1, Months: []string{"2026-06", "2026-07"}, RateGradRegular: 50, Regular: []gradEvidencePerson{{Name: "บัณฑิต ทดสอบ", LevelTH: "ป.โท", ByMonth: map[string]float64{"2026-06": 3, "2026-07": 2}}}, Special: []gradEvidencePerson{{Name: "เหมาจ่าย ทดสอบ", LevelTH: "ป.เอก", ByMonth: map[string]float64{"2026-06": 3500, "2026-07": 3500}}}}
	if e = writeGradEvidenceSheet(f, st, sheetGradEvidenceRegular, gd, gd.Regular, false); e != nil {
		t.Fatal(e)
	}
	if e = writeGradEvidenceSheet(f, st, sheetGradEvidenceSpecial, gd, gd.Special, true); e != nil {
		t.Fatal(e)
	}
	f.DeleteSheet("Sheet1")
	b, e := f.WriteToBuffer()
	if e != nil {
		t.Fatal(e)
	}
	word, e := docxgen.WorkbookDOCX(b.Bytes())
	if e != nil {
		t.Fatal(e)
	}
	texts, raw := wordTexts(t, word)
	// Read back the saved workbook: number formats become final OOXML on save.
	f, e = excelize.OpenReader(bytes.NewReader(b.Bytes()))
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	// Compare every visible source cell, not just totals. Formula cells include
	// cross-sheet links, currency formats and Thai amount-in-words (BAHTTEXT).
	count := 0
	for _, sheet := range f.GetSheetList() {
		rows, e := f.GetRows(sheet)
		if e != nil {
			t.Fatal(e)
		}
		merges, _ := f.GetMergeCells(sheet)
		covered := map[string]bool{}
		for _, m := range merges {
			c1, r1, _ := excelize.CellNameToCoordinates(m.GetStartAxis())
			c2, r2, _ := excelize.CellNameToCoordinates(m.GetEndAxis())
			for r := r1; r <= r2; r++ {
				for c := c1; c <= c2; c++ {
					if r == r1 && c == c1 {
						continue
					}
					axis, _ := excelize.CoordinatesToCellName(c, r)
					covered[axis] = true
				}
			}
		}
		for r, row := range rows {
			for c := range row {
				axis, _ := excelize.CoordinatesToCellName(c+1, r+1)
				if covered[axis] {
					continue
				}
				formula, _ := f.GetCellFormula(sheet, axis)
				var value string
				if formula != "" {
					value, e = f.CalcCellValue(sheet, axis, excelize.Options{RawCellValue: false})
				} else {
					value, e = f.GetCellValue(sheet, axis)
				}
				if e != nil {
					t.Fatal(e)
				}
				styleID, _ := f.GetCellStyle(sheet, axis)
				style, _ := f.GetStyle(styleID)
				if style.NumFmt == 14 && style.CustomNumFmt == nil && value != "" {
					// Source fixtures are 1,2,3 June 2026. Word must use Thai
					// day/month/Buddhist year, independent of Excel locale.
					dates := map[string]string{"06-01-26": "01/06/2569", "06-02-26": "02/06/2569", "06-03-26": "03/06/2569"}
					localized, ok := dates[value]
					if !ok {
						t.Fatalf("unexpected fixture date %q", value)
					}
					value = localized
				}
				if value == "" {
					continue
				}
				for _, line := range strings.Split(value, "\n") {
					if !texts[line] {
						t.Errorf("missing %s!%s: %q", sheet, axis, line)
					}
				}
				count++
			}
		}
	}
	normalized := map[string]bool{}
	for text := range texts {
		normalized[strings.TrimSpace(text)] = true
	}
	for _, expected := range []string{"150.00", "230.00", "250.00", "7,000.00", "(สองร้อยสามสิบบาทถ้วน)", "(เจ็ดพันบาทถ้วน)", "01/06/2569"} {
		if !normalized[expected] {
			t.Errorf("expected independently priced amount/date %q missing", expected)
		}
	}
	if strings.Count(raw, "แบบใบเบิกค่าตอบแทนผู้ช่วยสอนและผู้ช่วยปฏิบัติงาน") != 2 {
		t.Error("each claimant must have its own official page header")
	}
	if count < 100 {
		t.Fatalf("too few checked source cells: %d", count)
	}
	for _, structure := range []string{`w:orient="landscape"`, `w:tblHeader`, `w:gridSpan`, `w:vMerge`, `TH Sarabun New`} {
		if !strings.Contains(raw, structure) {
			t.Errorf("missing layout %s", structure)
		}
	}
	if dir := os.Getenv("DOCX_TEST_OUTPUT"); dir != "" {
		if e = os.MkdirAll(dir, 0755); e != nil {
			t.Fatal(e)
		}
		for n, v := range map[string][]byte{"official-forms.xlsx": b.Bytes(), "official-forms.docx": word} {
			if e = os.WriteFile(filepath.Join(dir, n), v, 0644); e != nil {
				t.Fatal(e)
			}
		}
	}
	t.Logf("verified %d visible cells against editable Word tables", count)
}

func TestExportFormats_TimetableUsesOfficialTemplate(t *testing.T) {
	f := newFixture(t, fixtureOpts{})
	t.Chdir("../..")
	workbook, e := exportSvcFor(f).BuildTimetableWorkbook(f.ctx, f.TAID, f.TermID)
	if e != nil {
		t.Fatal(e)
	}
	word, e := docxgen.WorkbookDOCX(workbook)
	if e != nil {
		t.Fatal(e)
	}
	texts, raw := wordTexts(t, word)
	found := false
	for text := range texts {
		found = found || strings.Contains(text, "ตารางเรียนและตารางปฏิบัติงาน")
	}
	if !found {
		t.Fatal("timetable heading missing")
	}
	if !strings.Contains(raw, "w:gridSpan") {
		t.Fatal("weekly time grid missing")
	}
	if dir := os.Getenv("DOCX_TEST_OUTPUT"); dir != "" {
		if e = os.WriteFile(filepath.Join(dir, "timetable.docx"), word, 0644); e != nil {
			t.Fatal(e)
		}
	}
}
