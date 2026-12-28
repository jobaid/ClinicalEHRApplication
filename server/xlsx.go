package main

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"time"
)

// A small Excel (.xlsx) writer and reader on the standard library alone: archive/zip and
// encoding/xml. An .xlsx file is a zip of XML parts, and what the reports need of it (styled cells,
// number formats, frozen panes, filters, print setup) is a few hundred lines. That is less to keep
// safe than a third-party spreadsheet library with its own dependencies.

// ---------- writer ----------

// Cell styles. The numbers are indexes into cellXfs in xlsxStyles below; keep them in step.
const (
	xsDefault = iota
	xsTitle
	xsHeader
	xsText
	xsMoney
	xsPercent
	xsBoldText
	xsBoldMoney
	xsBoldPercent
	xsUnder
	xsOver
	xsCorrect
	xsNoRate
	xsBundled
	xsNote
	xsNumber
	xsDenied
	xsSubText
	xsSubMoney
	xsSubPercent
)

type xc struct {
	kind  byte // 's' text, 'n' number (text holds the exact decimal), 0 empty
	text  string
	style int
}

func xs(s string, style int) xc { return xc{'s', s, style} }
func xm(c int64, style int) xc  { return xc{'n', centsString(c), style} }

// xp writes hundredths of a percent as the fraction Excel's percent format expects: -1500 -> -0.15.
func xp(bp int64, style int) xc {
	sign := ""
	if bp < 0 {
		sign, bp = "-", -bp
	}
	return xc{'n', fmt.Sprintf("%s%d.%04d", sign, bp/10000, bp%10000), style}
}
func xn(n string, style int) xc { return xc{'n', n, style} }
func xblank(style int) xc       { return xc{0, "", style} }

type xlsxSheet struct {
	Name      string
	Rows      [][]xc
	Widths    []float64
	HeaderRow int // 1-based row of the table header: frozen below it, filtered, repeated on print
	FilterTo  int // last row the filter covers, so a total row under the data stays put; 0 = last row
	Footer    string
}

func xlsxEsc(s string) string {
	var b bytes.Buffer
	// Characters XML 1.0 cannot hold at all are dropped rather than written as an invalid file.
	clean := strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' || (r >= 0x20 && r != 0xFFFE && r != 0xFFFF) {
			return r
		}
		return -1
	}, s)
	_ = xml.EscapeText(&b, []byte(clean))
	return b.String()
}

func colName(i int) string { // 0 -> A
	s := ""
	for i++; i > 0; i = (i - 1) / 26 {
		s = string(rune('A'+(i-1)%26)) + s
	}
	return s
}

func sheetRefName(name string) string { return "'" + strings.ReplaceAll(name, "'", "''") + "'" }

func cleanSheetName(n string, used map[string]bool) string {
	n = strings.Map(func(r rune) rune {
		if strings.ContainsRune(`[]:*?/\`, r) {
			return '-'
		}
		return r
	}, n)
	if len(n) > 31 {
		n = n[:31]
	}
	if n == "" {
		n = "Sheet"
	}
	base := n
	for i := 2; used[strings.ToLower(n)]; i++ {
		suffix := fmt.Sprintf(" %d", i)
		if len(base)+len(suffix) > 31 {
			n = base[:31-len(suffix)] + suffix
		} else {
			n = base + suffix
		}
	}
	used[strings.ToLower(n)] = true
	return n
}

const xlsxStyles = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
<numFmts count="2"><numFmt numFmtId="164" formatCode="&quot;$&quot;#,##0.00;[Red]\-&quot;$&quot;#,##0.00"/><numFmt numFmtId="165" formatCode="0.00%"/></numFmts>
<fonts count="5">
<font><sz val="10"/><name val="Calibri"/><family val="2"/></font>
<font><b/><sz val="14"/><name val="Calibri"/><family val="2"/></font>
<font><b/><sz val="10"/><color rgb="FFFFFFFF"/><name val="Calibri"/><family val="2"/></font>
<font><b/><sz val="10"/><name val="Calibri"/><family val="2"/></font>
<font><i/><sz val="9"/><color rgb="FF555555"/><name val="Calibri"/><family val="2"/></font>
</fonts>
<fills count="10">
<fill><patternFill patternType="none"/></fill>
<fill><patternFill patternType="gray125"/></fill>
<fill><patternFill patternType="solid"><fgColor rgb="FF1F3A5F"/><bgColor indexed="64"/></patternFill></fill>
<fill><patternFill patternType="solid"><fgColor rgb="FFFDE2E1"/><bgColor indexed="64"/></patternFill></fill>
<fill><patternFill patternType="solid"><fgColor rgb="FFEDE4FB"/><bgColor indexed="64"/></patternFill></fill>
<fill><patternFill patternType="solid"><fgColor rgb="FFE1F5E6"/><bgColor indexed="64"/></patternFill></fill>
<fill><patternFill patternType="solid"><fgColor rgb="FFFFF1D6"/><bgColor indexed="64"/></patternFill></fill>
<fill><patternFill patternType="solid"><fgColor rgb="FFDDEBFA"/><bgColor indexed="64"/></patternFill></fill>
<fill><patternFill patternType="solid"><fgColor rgb="FFE9E9E9"/><bgColor indexed="64"/></patternFill></fill>
<fill><patternFill patternType="solid"><fgColor rgb="FFF3F5F8"/><bgColor indexed="64"/></patternFill></fill>
</fills>
<borders count="3">
<border><left/><right/><top/><bottom/><diagonal/></border>
<border><left/><right/><top/><bottom style="thin"><color rgb="FFB8C2CF"/></bottom><diagonal/></border>
<border><left/><right/><top style="thin"><color rgb="FF1F3A5F"/></top><bottom style="thin"><color rgb="FF1F3A5F"/></bottom><diagonal/></border>
</borders>
<cellStyleXfs count="1"><xf numFmtId="0" fontId="0" fillId="0" borderId="0"/></cellStyleXfs>
<cellXfs count="20">
<xf numFmtId="0" fontId="0" fillId="0" borderId="0" xfId="0"/>
<xf numFmtId="0" fontId="1" fillId="0" borderId="0" xfId="0" applyFont="1"/>
<xf numFmtId="0" fontId="2" fillId="2" borderId="0" xfId="0" applyFont="1" applyFill="1" applyAlignment="1"><alignment wrapText="1" vertical="center"/></xf>
<xf numFmtId="0" fontId="0" fillId="0" borderId="1" xfId="0" applyBorder="1"/>
<xf numFmtId="164" fontId="0" fillId="0" borderId="1" xfId="0" applyNumberFormat="1" applyBorder="1"/>
<xf numFmtId="165" fontId="0" fillId="0" borderId="1" xfId="0" applyNumberFormat="1" applyBorder="1"/>
<xf numFmtId="0" fontId="3" fillId="0" borderId="2" xfId="0" applyFont="1" applyBorder="1"/>
<xf numFmtId="164" fontId="3" fillId="0" borderId="2" xfId="0" applyNumberFormat="1" applyFont="1" applyBorder="1"/>
<xf numFmtId="165" fontId="3" fillId="0" borderId="2" xfId="0" applyNumberFormat="1" applyFont="1" applyBorder="1"/>
<xf numFmtId="0" fontId="3" fillId="3" borderId="1" xfId="0" applyFont="1" applyFill="1" applyBorder="1"/>
<xf numFmtId="0" fontId="3" fillId="4" borderId="1" xfId="0" applyFont="1" applyFill="1" applyBorder="1"/>
<xf numFmtId="0" fontId="3" fillId="5" borderId="1" xfId="0" applyFont="1" applyFill="1" applyBorder="1"/>
<xf numFmtId="0" fontId="3" fillId="6" borderId="1" xfId="0" applyFont="1" applyFill="1" applyBorder="1"/>
<xf numFmtId="0" fontId="3" fillId="7" borderId="1" xfId="0" applyFont="1" applyFill="1" applyBorder="1"/>
<xf numFmtId="0" fontId="4" fillId="0" borderId="0" xfId="0" applyFont="1"/>
<xf numFmtId="0" fontId="0" fillId="0" borderId="1" xfId="0" applyBorder="1"/>
<xf numFmtId="0" fontId="3" fillId="8" borderId="1" xfId="0" applyFont="1" applyFill="1" applyBorder="1"/>
<xf numFmtId="0" fontId="3" fillId="9" borderId="1" xfId="0" applyFont="1" applyFill="1" applyBorder="1"/>
<xf numFmtId="164" fontId="3" fillId="9" borderId="1" xfId="0" applyNumberFormat="1" applyFont="1" applyFill="1" applyBorder="1"/>
<xf numFmtId="165" fontId="3" fillId="9" borderId="1" xfId="0" applyNumberFormat="1" applyFont="1" applyFill="1" applyBorder="1"/>
</cellXfs>
<cellStyles count="1"><cellStyle name="Normal" xfId="0" builtinId="0"/></cellStyles>
</styleSheet>`

func writeXLSX(w io.Writer, sheets []xlsxSheet, title string) error {
	if len(sheets) == 0 {
		return errors.New("no sheets")
	}
	zw := zip.NewWriter(w)
	put := func(name, body string) error {
		f, err := zw.Create(name)
		if err != nil {
			return err
		}
		_, err = io.WriteString(f, body)
		return err
	}
	used := map[string]bool{}
	for i := range sheets {
		sheets[i].Name = cleanSheetName(sheets[i].Name, used)
	}

	var ct, wbSheets, wbRels, defined strings.Builder
	ct.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">
<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>
<Default Extension="xml" ContentType="application/xml"/>
<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>
<Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/>
<Override PartName="/docProps/core.xml" ContentType="application/vnd.openxmlformats-package.core-properties+xml"/>
<Override PartName="/docProps/app.xml" ContentType="application/vnd.openxmlformats-officedocument.extended-properties+xml"/>
`)
	for i, sh := range sheets {
		n := i + 1
		fmt.Fprintf(&ct, `<Override PartName="/xl/worksheets/sheet%d.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>`+"\n", n)
		fmt.Fprintf(&wbSheets, `<sheet name="%s" sheetId="%d" r:id="rId%d"/>`, xlsxEsc(sh.Name), n, n)
		fmt.Fprintf(&wbRels, `<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet%d.xml"/>`, n, n)
		if sh.HeaderRow > 0 {
			last := filterEnd(sh)
			cols := 1
			if sh.HeaderRow <= len(sh.Rows) {
				cols = len(sh.Rows[sh.HeaderRow-1])
			}
			fmt.Fprintf(&defined, `<definedName name="_xlnm._FilterDatabase" localSheetId="%d" hidden="1">%s!$A$%d:$%s$%d</definedName>`,
				i, xlsxEsc(sheetRefName(sh.Name)), sh.HeaderRow, colName(cols-1), maxInt(last, sh.HeaderRow))
			fmt.Fprintf(&defined, `<definedName name="_xlnm.Print_Titles" localSheetId="%d">%s!$%d:$%d</definedName>`,
				i, xlsxEsc(sheetRefName(sh.Name)), sh.HeaderRow, sh.HeaderRow)
		}
	}
	ct.WriteString(`</Types>`)
	n := len(sheets)
	fmt.Fprintf(&wbRels, `<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/>`, n+1)

	now := time.Now().UTC().Format("2006-01-02T15:04:05Z")
	parts := []struct{ name, body string }{
		{"[Content_Types].xml", ct.String()},
		{"_rels/.rels", `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/>
<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/package/2006/relationships/metadata/core-properties" Target="docProps/core.xml"/>
<Relationship Id="rId3" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/extended-properties" Target="docProps/app.xml"/>
</Relationships>`},
		{"docProps/core.xml", `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<cp:coreProperties xmlns:cp="http://schemas.openxmlformats.org/package/2006/metadata/core-properties" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:dcterms="http://purl.org/dc/terms/" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance">
<dc:title>` + xlsxEsc(title) + `</dc:title><dc:creator>MedBill</dc:creator>
<dcterms:created xsi:type="dcterms:W3CDTF">` + now + `</dcterms:created></cp:coreProperties>`},
		{"docProps/app.xml", `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Properties xmlns="http://schemas.openxmlformats.org/officeDocument/2006/extended-properties"><Application>MedBill</Application></Properties>`},
		{"xl/workbook.xml", `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
<bookViews><workbookView/></bookViews><sheets>` + wbSheets.String() + `</sheets>` + func() string {
			if defined.Len() == 0 {
				return ""
			}
			return "<definedNames>" + defined.String() + "</definedNames>"
		}() + `</workbook>`},
		{"xl/_rels/workbook.xml.rels", `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` + wbRels.String() + `</Relationships>`},
		{"xl/styles.xml", xlsxStyles},
	}
	for _, p := range parts {
		if err := put(p.name, p.body); err != nil {
			return err
		}
	}
	for i, sh := range sheets {
		if err := put(fmt.Sprintf("xl/worksheets/sheet%d.xml", i+1), sheetXML(sh, i == 0)); err != nil {
			return err
		}
	}
	return zw.Close()
}

func filterEnd(sh xlsxSheet) int {
	if sh.FilterTo > 0 {
		return maxInt(sh.FilterTo, sh.HeaderRow)
	}
	return maxInt(len(sh.Rows), sh.HeaderRow)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func sheetXML(sh xlsxSheet, selected bool) string {
	var b strings.Builder
	maxCols := 1
	for _, r := range sh.Rows {
		if len(r) > maxCols {
			maxCols = len(r)
		}
	}
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
<sheetPr><pageSetUpPr fitToPage="1"/></sheetPr>`)
	fmt.Fprintf(&b, `<dimension ref="A1:%s%d"/>`, colName(maxCols-1), maxInt(len(sh.Rows), 1))
	b.WriteString(`<sheetViews><sheetView workbookViewId="0"`)
	if selected {
		b.WriteString(` tabSelected="1"`)
	}
	b.WriteString(`>`)
	if sh.HeaderRow > 0 {
		fmt.Fprintf(&b, `<pane ySplit="%d" topLeftCell="A%d" activePane="bottomLeft" state="frozen"/><selection pane="bottomLeft" activeCell="A%d" sqref="A%d"/>`,
			sh.HeaderRow, sh.HeaderRow+1, sh.HeaderRow+1, sh.HeaderRow+1)
	}
	b.WriteString(`</sheetView></sheetViews><sheetFormatPr defaultRowHeight="14"/>`)
	if len(sh.Widths) > 0 {
		b.WriteString(`<cols>`)
		for i, wd := range sh.Widths {
			fmt.Fprintf(&b, `<col min="%d" max="%d" width="%.1f" customWidth="1"/>`, i+1, i+1, wd)
		}
		b.WriteString(`</cols>`)
	}
	b.WriteString(`<sheetData>`)
	for ri, row := range sh.Rows {
		fmt.Fprintf(&b, `<row r="%d"`, ri+1)
		if ri+1 == sh.HeaderRow {
			b.WriteString(` ht="30" customHeight="1"`)
		}
		b.WriteString(`>`)
		for ci, c := range row {
			ref := colName(ci) + strconv.Itoa(ri+1)
			switch c.kind {
			case 's':
				fmt.Fprintf(&b, `<c r="%s" s="%d" t="inlineStr"><is><t xml:space="preserve">%s</t></is></c>`, ref, c.style, xlsxEsc(c.text))
			case 'n':
				fmt.Fprintf(&b, `<c r="%s" s="%d"><v>%s</v></c>`, ref, c.style, c.text)
			default:
				if c.style != 0 {
					fmt.Fprintf(&b, `<c r="%s" s="%d"/>`, ref, c.style)
				}
			}
		}
		b.WriteString(`</row>`)
	}
	b.WriteString(`</sheetData>`)
	if sh.HeaderRow > 0 && sh.HeaderRow <= len(sh.Rows) {
		fmt.Fprintf(&b, `<autoFilter ref="A%d:%s%d"/>`, sh.HeaderRow, colName(len(sh.Rows[sh.HeaderRow-1])-1), filterEnd(sh))
	}
	b.WriteString(`<pageMargins left="0.4" right="0.4" top="0.5" bottom="0.6" header="0.3" footer="0.3"/>`)
	b.WriteString(`<pageSetup orientation="landscape" paperSize="1" fitToWidth="1" fitToHeight="0"/>`)
	footer := "&amp;L" + xlsxEsc(strings.ReplaceAll(sh.Footer, "&", "&&")) + "&amp;RPage &amp;P of &amp;N"
	fmt.Fprintf(&b, `<headerFooter><oddFooter>%s</oddFooter></headerFooter>`, footer)
	b.WriteString(`</worksheet>`)
	return b.String()
}

// ---------- reader ----------

type xlsxRel struct {
	ID     string `xml:"Id,attr"`
	Target string `xml:"Target,attr"`
}

// readXLSXFirstSheet returns the first worksheet's cells as text, row by row. It reads shared and
// inline strings, numbers and booleans; formulas give their last calculated value.
func readXLSXFirstSheet(data []byte) ([][]string, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, errors.New("not an .xlsx file")
	}
	files := map[string]*zip.File{}
	for _, f := range zr.File {
		files[f.Name] = f
	}
	read := func(name string, limit int64) ([]byte, error) {
		f, ok := files[name]
		if !ok {
			return nil, fmt.Errorf("missing %s", name)
		}
		if f.UncompressedSize64 > uint64(limit) {
			return nil, errors.New("the spreadsheet is too large")
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		return io.ReadAll(io.LimitReader(rc, limit))
	}
	var wb struct {
		Sheets []struct {
			RID string `xml:"http://schemas.openxmlformats.org/officeDocument/2006/relationships id,attr"`
		} `xml:"sheets>sheet"`
	}
	raw, err := read("xl/workbook.xml", 4<<20)
	if err != nil {
		return nil, err
	}
	if err := xml.Unmarshal(raw, &wb); err != nil || len(wb.Sheets) == 0 {
		return nil, errors.New("the workbook has no sheets")
	}
	sheetPath := "xl/worksheets/sheet1.xml"
	if raw, err := read("xl/_rels/workbook.xml.rels", 4<<20); err == nil {
		var rels struct {
			Rels []xlsxRel `xml:"Relationship"`
		}
		if xml.Unmarshal(raw, &rels) == nil {
			for _, rel := range rels.Rels {
				if rel.ID == wb.Sheets[0].RID {
					t := rel.Target
					if strings.HasPrefix(t, "/") {
						sheetPath = strings.TrimPrefix(t, "/")
					} else {
						sheetPath = path.Clean("xl/" + t)
					}
				}
			}
		}
	}
	var shared []string
	if raw, err := read("xl/sharedStrings.xml", 64<<20); err == nil {
		var sst struct {
			SI []struct {
				T string `xml:"t"`
				R []struct {
					T string `xml:"t"`
				} `xml:"r"`
			} `xml:"si"`
		}
		if err := xml.Unmarshal(raw, &sst); err != nil {
			return nil, errors.New("the spreadsheet's text could not be read")
		}
		for _, si := range sst.SI {
			t := si.T
			for _, r := range si.R {
				t += r.T
			}
			shared = append(shared, t)
		}
	}
	raw, err = read(sheetPath, 128<<20)
	if err != nil {
		return nil, err
	}
	var ws struct {
		Rows []struct {
			R     int `xml:"r,attr"`
			Cells []struct {
				Ref string `xml:"r,attr"`
				T   string `xml:"t,attr"`
				V   string `xml:"v"`
				IS  struct {
					T string `xml:"t"`
					R []struct {
						T string `xml:"t"`
					} `xml:"r"`
				} `xml:"is"`
			} `xml:"c"`
		} `xml:"sheetData>row"`
	}
	if err := xml.Unmarshal(raw, &ws); err != nil {
		return nil, errors.New("the worksheet could not be read")
	}
	var out [][]string
	for ri, row := range ws.Rows {
		rn := row.R
		if rn <= 0 {
			rn = ri + 1
		}
		if rn > 200000 {
			break
		}
		for len(out) < rn {
			out = append(out, nil)
		}
		var cells []string
		for ci, c := range row.Cells {
			col := ci
			if c.Ref != "" {
				col = colIndex(c.Ref)
			}
			if col < 0 || col > 200 {
				continue
			}
			for len(cells) <= col {
				cells = append(cells, "")
			}
			v := c.V
			switch c.T {
			case "s":
				if i, err := strconv.Atoi(strings.TrimSpace(c.V)); err == nil && i >= 0 && i < len(shared) {
					v = shared[i]
				}
			case "inlineStr":
				v = c.IS.T
				for _, r := range c.IS.R {
					v += r.T
				}
			case "b":
				if v == "1" {
					v = "TRUE"
				} else {
					v = "FALSE"
				}
			case "str", "e":
			default:
				v = tidyXLSXNumber(v)
			}
			cells[col] = v
		}
		out[rn-1] = cells
	}
	return out, nil
}

// tidyXLSXNumber undoes binary floating-point noise in a stored number: Excel can write a typed
// 99.99 as 99.990000000000009. A value with a genuine third decimal (12.345) is left as it is, so
// the import still reports it instead of rounding it away.
func tidyXLSXNumber(v string) string {
	v = strings.TrimSpace(v)
	whole, frac, ok := strings.Cut(v, ".")
	if !ok || len(frac) < 10 || strings.ContainsAny(v, "eE") {
		if ok && strings.Trim(frac, "0") == "" {
			return whole
		}
		return v
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return v
	}
	s := strconv.FormatFloat(f, 'f', 6, 64)
	s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	return s
}

func colIndex(ref string) int {
	n := 0
	for _, r := range ref {
		if r >= 'A' && r <= 'Z' {
			n = n*26 + int(r-'A'+1)
		} else if r >= 'a' && r <= 'z' {
			n = n*26 + int(r-'a'+1)
		} else {
			break
		}
	}
	return n - 1
}
