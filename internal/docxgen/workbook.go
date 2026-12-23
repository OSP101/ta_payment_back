package docxgen

// WorkbookDOCX prints the existing official workbook as editable Word tables.
// The workbook remains the single source of labels, formulas, merges, fonts,
// borders, signatures and print orientation. No payout is recalculated here.
import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/xuri/excelize/v2"
)

type workbookSheet struct {
	Name       string
	Rows       int
	Cols       int
	Breaks     map[int]bool
	HeaderRows int
	Widths     []int
	Scale      float64
	Section    string
	Merges     map[[2]int][4]int
}

func WorkbookDOCX(body []byte) ([]byte, error) {
	f, err := excelize.OpenReader(bytes.NewReader(body), excelize.Options{UnzipSizeLimit: 128 * 1024 * 1024, UnzipXMLSizeLimit: 32 * 1024 * 1024})
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var doc strings.Builder
	doc.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>`)
	sheets := f.GetSheetList()
	for i, name := range sheets {
		visible, e := f.GetSheetVisible(name)
		if e != nil {
			return nil, e
		}
		if !visible {
			continue
		}
		s, e := readWorkbookSheet(f, name)
		if e != nil {
			return nil, e
		}
		if s.Rows == 0 {
			continue
		}
		start := 1
		for r := 2; r <= s.Rows+1; r++ {
			if r <= s.Rows && !s.Breaks[r] {
				continue
			}
			if e = writeWorkbookTable(&doc, f, s, start, r-1); e != nil {
				return nil, fmt.Errorf("%s: %w", name, e)
			}
			if r <= s.Rows {
				doc.WriteString(`<w:p><w:pPr><w:spacing w:before="0" w:after="0" w:line="20" w:lineRule="exact"/></w:pPr><w:r><w:br w:type="page"/></w:r></w:p>`)
			}
			start = r
		}
		if i == len(sheets)-1 {
			doc.WriteString(s.Section)
		} else {
			doc.WriteString(`<w:p><w:pPr><w:spacing w:after="0" w:line="20" w:lineRule="exact"/>` + s.Section + `</w:pPr></w:p>`)
		}
	}
	doc.WriteString(`</w:body></w:document>`)
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	for _, part := range []struct{ name, body string }{{"[Content_Types].xml", workloadContentTypes}, {"_rels/.rels", rootRels}, {"word/_rels/document.xml.rels", workloadDocumentRels}, {"word/styles.xml", stylesXML}, {"word/document.xml", doc.String()}} {
		w, e := zw.Create(part.name)
		if e != nil {
			return nil, e
		}
		if _, e = w.Write([]byte(part.body)); e != nil {
			return nil, e
		}
	}
	if err = zw.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func readWorkbookSheet(f *excelize.File, name string) (workbookSheet, error) {
	s := workbookSheet{Name: name, Breaks: map[int]bool{}, Merges: map[[2]int][4]int{}}
	rows, e := f.GetRows(name)
	if e != nil {
		return s, e
	}
	s.Rows = len(rows)
	for _, row := range rows {
		if len(row) > s.Cols {
			s.Cols = len(row)
		}
	}
	merges, e := f.GetMergeCells(name)
	if e != nil {
		return s, e
	}
	for _, m := range merges {
		c1, r1, e := excelize.CellNameToCoordinates(m.GetStartAxis())
		if e != nil {
			return s, e
		}
		c2, r2, e := excelize.CellNameToCoordinates(m.GetEndAxis())
		if e != nil {
			return s, e
		}
		if r2 > 20000 || c2 > 100 {
			return s, fmt.Errorf("workbook print area exceeds limit")
		}
		if r2 > s.Rows {
			s.Rows = r2
		}
		if c2 > s.Cols {
			s.Cols = c2
		}
		for r := r1; r <= r2; r++ {
			for c := c1; c <= c2; c++ {
				s.Merges[[2]int{r, c}] = [4]int{r1, c1, r2, c2}
			}
		}
	}
	if s.Rows > 20000 || s.Cols > 100 {
		return s, fmt.Errorf("workbook print area exceeds limit")
	}
	// Read manual row breaks without depending on Excelize's private structs.
	sheetID := 0
	for id, sheetName := range f.GetSheetMap() {
		if sheetName == name {
			sheetID = id
		}
	}
	path := fmt.Sprintf("xl/worksheets/sheet%d.xml", sheetID)
	if raw, ok := f.Pkg.Load(path); ok {
		var ws struct {
			Breaks []struct {
				ID int `xml:"id,attr"`
			} `xml:"rowBreaks>brk"`
		}
		if e = xml.Unmarshal(raw.([]byte), &ws); e != nil {
			return s, e
		}
		for _, b := range ws.Breaks {
			s.Breaks[b.ID+1] = true
		}
	}
	for _, n := range f.GetDefinedName() {
		if n.Name == "_xlnm.Print_Titles" && n.Scope == name {
			re := regexp.MustCompile(`\$1:\$(\d+)`)
			m := re.FindStringSubmatch(n.RefersTo)
			if len(m) > 1 {
				s.HeaderRows, _ = strconv.Atoi(m[1])
			}
		}
	}
	layout, e := f.GetPageLayout(name)
	if e != nil {
		return s, e
	}
	margins, e := f.GetPageMargins(name)
	if e != nil {
		return s, e
	}
	width, height := 11906, 16838
	orient := ""
	if layout.Orientation != nil && *layout.Orientation == "landscape" {
		width, height = height, width
		orient = ` w:orient="landscape"`
	}
	margin := func(p *float64, fallback int) int {
		if p == nil {
			return fallback
		}
		return int(math.Round(*p * 1440))
	}
	left, right, top, bottom := margin(margins.Left, 720), margin(margins.Right, 720), margin(margins.Top, 567), margin(margins.Bottom, 567)
	s.Section = fmt.Sprintf(`<w:sectPr><w:type w:val="nextPage"/><w:pgSz w:w="%d" w:h="%d"%s/><w:pgMar w:top="%d" w:right="%d" w:bottom="%d" w:left="%d" w:header="0" w:footer="0" w:gutter="0"/></w:sectPr>`, width, height, orient, top, right, bottom, left)
	var total float64
	rawWidths := make([]float64, s.Cols)
	for c := 1; c <= s.Cols; c++ {
		col, _ := excelize.ColumnNumberToName(c)
		w, e := f.GetColWidth(name, col)
		if e != nil {
			return s, e
		}
		visible, e := f.GetColVisible(name, col)
		if e != nil {
			return s, e
		}
		if !visible {
			w = 0
		}
		rawWidths[c-1] = (w*7 + 5) * 15
		total += rawWidths[c-1]
	}
	s.Scale = math.Min(1, float64(width-left-right-20)/math.Max(1, total))
	for _, w := range rawWidths {
		s.Widths = append(s.Widths, int(math.Round(w*s.Scale)))
	}
	return s, nil
}

func writeWorkbookTable(b *strings.Builder, f *excelize.File, s workbookSheet, start, end int) error {
	b.WriteString(`<w:tbl><w:tblPr><w:tblW w:w="0" w:type="auto"/><w:tblLayout w:type="fixed"/><w:tblCellMar><w:top w:w="0" w:type="dxa"/><w:left w:w="12" w:type="dxa"/><w:bottom w:w="0" w:type="dxa"/><w:right w:w="12" w:type="dxa"/></w:tblCellMar></w:tblPr><w:tblGrid>`)
	for _, w := range s.Widths {
		fmt.Fprintf(b, `<w:gridCol w:w="%d"/>`, w)
	}
	b.WriteString(`</w:tblGrid>`)
	rowIDs := []int{}
	if start > 1 {
		for r := 1; r <= s.HeaderRows; r++ {
			rowIDs = append(rowIDs, r)
		}
	}
	for r := start; r <= end; r++ {
		rowIDs = append(rowIDs, r)
	}
	for _, r := range rowIDs {
		visible, e := f.GetRowVisible(s.Name, r)
		if e != nil {
			return e
		}
		if !visible {
			continue
		}
		h, e := f.GetRowHeight(s.Name, r)
		if e != nil {
			return e
		}
		// Excel leaves many ruled writing rows in a short claim. Word's
		// paragraph metrics otherwise push only its signature onto page two.
		// Preserve every ruled row, compacting unused portrait grid rows only.
		if !strings.Contains(s.Section, "landscape") && r > s.HeaderRows {
			empty := true
			for c := 1; c <= s.Cols; c++ {
				rr, cc := r, c
				if m, ok := s.Merges[[2]int{r, c}]; ok {
					rr, cc = m[0], m[1]
				}
				axis, _ := excelize.CoordinatesToCellName(cc, rr)
				value, err := workbookCellValue(f, s.Name, axis)
				if err != nil {
					return err
				}
				if strings.TrimSpace(value) != "" {
					empty = false
					break
				}
			}
			if empty {
				h = math.Min(h, 10)
			}
		}
		fmt.Fprintf(b, `<w:tr><w:trPr><w:cantSplit/><w:trHeight w:val="%d" w:hRule="atLeast"/>`, int(h*20*s.Scale))
		if r <= s.HeaderRows {
			b.WriteString(`<w:tblHeader/>`)
		}
		b.WriteString(`</w:trPr>`)
		for c := 1; c <= s.Cols; c++ {
			if s.Widths[c-1] == 0 {
				continue
			}
			m, merged := s.Merges[[2]int{r, c}]
			if merged && c != m[1] {
				continue
			}
			span := 1
			originR := r
			if merged {
				span = m[3] - m[1] + 1
				originR = m[0]
			}
			axis, _ := excelize.CoordinatesToCellName(c, originR)
			sid, e := f.GetCellStyle(s.Name, axis)
			if e != nil {
				return e
			}
			style, e := f.GetStyle(sid)
			if e != nil {
				return e
			}
			value := ""
			if !merged || r == originR {
				value, e = workbookCellValue(f, s.Name, axis)
				if e != nil {
					return e
				}
			}
			// Excel lets unwrapped text run across adjacent empty, unruled
			// cells. Represent that as a real Word span instead of wrapping a
			// Thai label into a narrow one-column stack.
			if !merged && strings.TrimSpace(value) != "" && (style.Alignment == nil || (!style.Alignment.WrapText && (style.Alignment.Horizontal == "" || style.Alignment.Horizontal == "left"))) {
				formula, _ := f.GetCellFormula(s.Name, axis)
				_, numeric := strconv.ParseFloat(strings.TrimSpace(value), 64)
				if formula == "" && numeric != nil {
					edge := func(st *excelize.Style, side string) bool {
						for _, br := range st.Border {
							if br.Type == side && br.Style > 0 {
								return true
							}
						}
						return false
					}
					lastStyle := style
					for next := c + 1; next <= s.Cols; next++ {
						if _, ok := s.Merges[[2]int{r, next}]; ok {
							break
						}
						nextAxis, _ := excelize.CoordinatesToCellName(next, r)
						nextValue, err := workbookCellValue(f, s.Name, nextAxis)
						if err != nil {
							return err
						}
						if strings.TrimSpace(nextValue) != "" {
							break
						}
						id, _ := f.GetCellStyle(s.Name, nextAxis)
						nextStyle, err := f.GetStyle(id)
						if err != nil {
							return err
						}
						if edge(lastStyle, "right") || edge(nextStyle, "left") {
							break
						}
						span++
						lastStyle = nextStyle
					}
					if span > 1 {
						merged = true
						m = [4]int{r, c, r, c + span - 1}
					}
				}
			}
			width := 0
			for j := c - 1; j < c-1+span; j++ {
				width += s.Widths[j]
			}
			fmt.Fprintf(b, `<w:tc><w:tcPr><w:tcW w:w="%d" w:type="dxa"/>`, width)
			if span > 1 {
				fmt.Fprintf(b, `<w:gridSpan w:val="%d"/>`, span)
			}
			if merged && m[2] > m[0] {
				if r == originR {
					b.WriteString(`<w:vMerge w:val="restart"/>`)
				} else {
					b.WriteString(`<w:vMerge/>`)
				}
			}
			b.WriteString(`<w:vAlign w:val="center"/>`)
			if style.Alignment != nil && !style.Alignment.WrapText {
				b.WriteString(`<w:noWrap/><w:tcFitText/>`)
			}
			if len(style.Fill.Color) > 0 && style.Fill.Pattern != 0 {
				fmt.Fprintf(b, `<w:shd w:fill="%s"/>`, safeWorkbookColor(style.Fill.Color[0]))
			}
			b.WriteString(`<w:tcBorders>`)
			for _, edge := range []string{"top", "left", "bottom", "right"} {
				borderStyle := style
				if merged && (edge == "bottom" || edge == "right") {
					ec, er := c, originR
					if edge == "bottom" {
						er = m[2]
					} else {
						ec = m[3]
					}
					endAxis, _ := excelize.CoordinatesToCellName(ec, er)
					endID, _ := f.GetCellStyle(s.Name, endAxis)
					if endStyle, err := f.GetStyle(endID); err == nil {
						borderStyle = endStyle
					}
				}
				for _, br := range borderStyle.Border {
					if br.Type == edge && br.Style > 0 {
						size := 4
						if br.Style == 2 || br.Style == 5 {
							size = 8
						}
						line := map[int]string{3: "dashed", 4: "dotted", 6: "double", 8: "dashed", 9: "dotDash", 10: "dotDash", 11: "dotDotDash", 12: "dotDotDash", 13: "dotDash"}[br.Style]
						if line == "" {
							line = "single"
						}
						fmt.Fprintf(b, `<w:%s w:val="%s" w:sz="%d" w:color="%s"/>`, edge, line, size, safeWorkbookColor(br.Color))
					}
				}
			}
			b.WriteString(`</w:tcBorders></w:tcPr>`)
			align := "left"
			if style.Alignment != nil {
				switch style.Alignment.Horizontal {
				case "center", "centerContinuous":
					align = "center"
				case "right":
					align = "right"
				}
			}
			font := style.Font
			if font == nil {
				font = &excelize.Font{Family: "TH Sarabun New", Size: 16}
			}
			family := font.Family
			if family == "" {
				family = "TH Sarabun New"
			}
			size := int(math.Round(font.Size * 2 * s.Scale))
			if size < 12 {
				size = 12
			}
			if strings.TrimSpace(value) == "" {
				size = 2
			}
			fmt.Fprintf(b, `<w:p><w:pPr><w:spacing w:before="0" w:after="0" w:line="240" w:lineRule="auto"/><w:jc w:val="%s"/><w:rPr><w:rFonts w:ascii="TH Sarabun New" w:hAnsi="TH Sarabun New" w:cs="TH Sarabun New"/><w:sz w:val="%d"/><w:szCs w:val="%d"/></w:rPr></w:pPr><w:r><w:rPr><w:rFonts w:ascii="`, align, size, size)
			escapeXML(b, family)
			b.WriteString(`" w:hAnsi="`)
			escapeXML(b, family)
			b.WriteString(`" w:cs="`)
			escapeXML(b, family)
			fmt.Fprintf(b, `"/><w:sz w:val="%d"/><w:szCs w:val="%d"/><w:lang w:val="th-TH" w:eastAsia="th-TH"/>`, size, size)
			if font.Bold {
				b.WriteString(`<w:b/><w:bCs/>`)
			}
			if font.Italic {
				b.WriteString(`<w:i/><w:iCs/>`)
			}
			if font.Color != "" {
				fmt.Fprintf(b, `<w:color w:val="%s"/>`, safeWorkbookColor(font.Color))
			}
			b.WriteString(`</w:rPr>`)
			for i, line := range strings.Split(value, "\n") {
				if i > 0 {
					b.WriteString(`<w:br/>`)
				}
				b.WriteString(`<w:t xml:space="preserve">`)
				escapeXML(b, line)
				b.WriteString(`</w:t>`)
			}
			b.WriteString(`</w:r></w:p></w:tc>`)
			c += span - 1
		}
		b.WriteString(`</w:tr>`)
	}
	b.WriteString(`</w:tbl>`)
	return nil
}

func safeWorkbookColor(c string) string {
	c = strings.TrimPrefix(c, "#")
	if len(c) == 8 {
		c = c[2:]
	}
	if len(c) != 6 {
		return "000000"
	}
	for _, r := range c {
		if !strings.ContainsRune("0123456789abcdefABCDEF", r) {
			return "000000"
		}
	}
	return c
}

func workbookCellValue(f *excelize.File, sheet, axis string) (string, error) {
	formula, e := f.GetCellFormula(sheet, axis)
	if e != nil {
		return "", e
	}
	if formula != "" {
		v, e := f.CalcCellValue(sheet, axis, excelize.Options{RawCellValue: false})
		if e != nil {
			return "", fmt.Errorf("cannot resolve %s!%s: %w", sheet, axis, e)
		}
		if strings.HasPrefix(v, "#REF!") || strings.HasPrefix(v, "#VALUE!") || strings.HasPrefix(v, "#DIV/0!") || strings.HasPrefix(v, "#NAME?") {
			return "", fmt.Errorf("invalid formula result %s!%s", sheet, axis)
		}
		return v, nil
	}
	// Excel's built-in short-date format is locale dependent. Word contains
	// literal text, so make ว/ด/ป unambiguous for the Thai official form.
	id, err := f.GetCellStyle(sheet, axis)
	if err != nil {
		return "", err
	}
	style, err := f.GetStyle(id)
	if err != nil {
		return "", err
	}
	if style.NumFmt == 14 && style.CustomNumFmt == nil {
		raw, err := f.GetCellValue(sheet, axis, excelize.Options{RawCellValue: true})
		if err != nil {
			return "", err
		}
		if serial, err := strconv.ParseFloat(raw, 64); err == nil {
			props, err := f.GetWorkbookProps()
			if err != nil {
				return "", err
			}
			date1904 := props.Date1904 != nil && *props.Date1904
			date, err := excelize.ExcelDateToTime(serial, date1904)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("%02d/%02d/%d", date.Day(), date.Month(), date.Year()+543), nil
		}
	}
	return f.GetCellValue(sheet, axis)
}
