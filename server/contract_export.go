package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-pdf/fpdf"
)

// Excel, CSV and PDF exports of the Contract Variance Report, the workqueue and the dashboard.
// Each export loads its data through the same functions as the screen (loadReport, loadDashboard),
// with the same filters, so a file's totals always match what was on screen.
//
// Patient data is kept to what the work needs: the patient's name and account number. No date of
// birth, address, member ID or diagnosis appears in any export, and nothing about an export's
// contents is logged; the audit entry records only who exported what kind of report, when.

const (
	maxExportRows    = 20000
	maxPDFDetailRows = 3000
)

type vcol struct {
	title string
	width float64 // Excel column width, in characters
	kind  byte    // 't' text, 'm' money (cents), 'p' percent (hundredths), 'u' units (hundredths), 's' status
	text  func(v varianceRow) string
	num   func(v varianceRow) *int64
}

func i64p(v int64) *int64 { return &v }

func rowStatusText(v varianceRow) string { return statusLabels[v.Status] }

func workText(v varianceRow) string {
	if v.WorkStatus == nil {
		return ""
	}
	return workStatusLabels[*v.WorkStatus]
}

// rateUsed describes the rate or bundle a line was checked against, from its stored snapshot.
func rateUsed(v varianceRow) string {
	var snap struct {
		Rate *struct {
			Summary        string `json:"summary"`
			EffectiveStart string `json:"effectiveStart"`
			EffectiveEnd   string `json:"effectiveEnd"`
		} `json:"rate"`
		Bundle *struct {
			Name           string `json:"name"`
			Amount         string `json:"amount"`
			EffectiveStart string `json:"effectiveStart"`
			EffectiveEnd   string `json:"effectiveEnd"`
		} `json:"bundle"`
	}
	_ = json.Unmarshal(v.RateSnapshot, &snap)
	if snap.Bundle != nil && v.Bundled {
		return fmt.Sprintf("Bundle %s $%s (%s)", snap.Bundle.Name, snap.Bundle.Amount, describeRange(snap.Bundle.EffectiveStart, snap.Bundle.EffectiveEnd))
	}
	if snap.Rate != nil {
		return fmt.Sprintf("%s (%s)", snap.Rate.Summary, describeRange(snap.Rate.EffectiveStart, snap.Rate.EffectiveEnd))
	}
	return ""
}

var reportCols = []vcol{
	{"Payment date", 11, 't', func(v varianceRow) string { return v.PaymentDate }, nil},
	{"DOS", 11, 't', func(v varianceRow) string { return v.DOS }, nil},
	{"Patient", 22, 't', func(v varianceRow) string { return v.PatientName }, nil},
	{"Account", 12, 't', func(v varianceRow) string { return v.PatientID }, nil},
	{"Claim #", 14, 't', func(v varianceRow) string { return firstText(v.ClaimID, v.ChargeID) }, nil},
	{"Payer", 20, 't', func(v varianceRow) string { return v.PayerName }, nil},
	{"Plan", 16, 't', func(v varianceRow) string { return v.PlanName }, nil},
	{"Provider", 16, 't', func(v varianceRow) string { return v.Provider }, nil},
	{"CPT", 8, 't', func(v varianceRow) string { return v.CPT }, nil},
	{"Modifier", 8, 't', func(v varianceRow) string { return v.Modifier }, nil},
	{"Units", 7, 'u', nil, func(v varianceRow) *int64 { return i64p(v.UnitsX100) }},
	{"Billed", 12, 'm', nil, func(v varianceRow) *int64 { return i64p(v.BilledCents) }},
	{"Expected", 12, 'm', nil, func(v varianceRow) *int64 { return v.ExpectedCents }},
	{"Allowed", 12, 'm', nil, func(v varianceRow) *int64 { return v.PayerAllowedCents }},
	{"Paid", 12, 'm', nil, func(v varianceRow) *int64 { return i64p(v.PaidCents) }},
	{"Patient resp", 12, 'm', nil, func(v varianceRow) *int64 { return i64p(v.PatientRespCents) }},
	{"Adjustment", 12, 'm', nil, func(v varianceRow) *int64 { return i64p(v.AdjustmentCents) }},
	{"Expected adj", 12, 'm', nil, func(v varianceRow) *int64 { return v.ExpectedAdjCents }},
	{"Variance $", 12, 'm', nil, func(v varianceRow) *int64 { return v.VarianceCents }},
	{"Variance %", 10, 'p', nil, func(v varianceRow) *int64 { return v.VarianceBP }},
	{"Shortage", 11, 'm', nil, func(v varianceRow) *int64 { return i64p(v.ShortageCents) }},
	{"Status", 16, 's', rowStatusText, nil},
	{"Bundle", 18, 't', func(v varianceRow) string { return v.BundleName }, nil},
	{"Rate / bundle used", 34, 't', rateUsed, nil},
	{"Follow-up", 16, 't', workText, nil},
	{"Assigned", 14, 't', func(v varianceRow) string { return v.AssignedName }, nil},
	{"Follow-up date", 12, 't', func(v varianceRow) string { return v.FollowUp }, nil},
	{"Check / EFT", 14, 't', func(v varianceRow) string { return v.Reference }, nil},
	{"Batch", 14, 't', func(v varianceRow) string { return v.BatchID }, nil},
	{"Source", 9, 't', func(v varianceRow) string { return v.Source }, nil},
}

var workqueueCols = []vcol{
	{"Follow-up", 16, 't', workText, nil},
	{"Assigned", 14, 't', func(v varianceRow) string { return v.AssignedName }, nil},
	{"Follow-up date", 12, 't', func(v varianceRow) string { return v.FollowUp }, nil},
	{"Opened", 11, 't', func(v varianceRow) string { return v.WorkOpenedAt }, nil},
	{"Appeal ref", 14, 't', func(v varianceRow) string { return v.AppealRef }, nil},
	{"Payment date", 11, 't', func(v varianceRow) string { return v.PaymentDate }, nil},
	{"DOS", 11, 't', func(v varianceRow) string { return v.DOS }, nil},
	{"Patient", 22, 't', func(v varianceRow) string { return v.PatientName }, nil},
	{"Account", 12, 't', func(v varianceRow) string { return v.PatientID }, nil},
	{"Claim #", 14, 't', func(v varianceRow) string { return firstText(v.ClaimID, v.ChargeID) }, nil},
	{"Payer", 20, 't', func(v varianceRow) string { return v.PayerName }, nil},
	{"Plan", 16, 't', func(v varianceRow) string { return v.PlanName }, nil},
	{"CPT", 8, 't', func(v varianceRow) string { return v.CPT }, nil},
	{"Expected", 12, 'm', nil, func(v varianceRow) *int64 { return v.ExpectedCents }},
	{"Allowed", 12, 'm', nil, func(v varianceRow) *int64 { return v.PayerAllowedCents }},
	{"Paid", 12, 'm', nil, func(v varianceRow) *int64 { return i64p(v.PaidCents) }},
	{"Variance $", 12, 'm', nil, func(v varianceRow) *int64 { return v.VarianceCents }},
	{"Shortage", 11, 'm', nil, func(v varianceRow) *int64 { return i64p(v.ShortageCents) }},
	{"Status", 16, 's', rowStatusText, nil},
	{"Recovered", 12, 'm', nil, func(v varianceRow) *int64 { return i64p(v.RecoveredCents) }},
	{"Recovered date", 12, 't', func(v varianceRow) string { return v.RecoveredDate }, nil},
	{"Note", 40, 't', func(v varianceRow) string { return v.WorkNote }, nil},
}

func statusStyle(v varianceRow) int {
	switch {
	case v.Status == VarUnderpaid:
		return xsUnder
	case v.Status == VarOverpaid:
		return xsOver
	case v.Status == VarCorrect && v.Bundled:
		return xsBundled
	case v.Status == VarCorrect:
		return xsCorrect
	case v.Status == VarNoRate:
		return xsNoRate
	case v.Status == VarBundlePending:
		return xsBundled
	}
	return xsDenied
}

func (c vcol) xlsx(v varianceRow) xc {
	switch c.kind {
	case 'm':
		if p := c.num(v); p != nil {
			return xm(*p, xsMoney)
		}
		return xblank(xsText)
	case 'p':
		if p := c.num(v); p != nil {
			return xp(*p, xsPercent)
		}
		return xblank(xsText)
	case 'u':
		return xn(centsString(*c.num(v)), xsNumber)
	case 's':
		return xs(c.text(v), statusStyle(v))
	}
	return xs(c.text(v), xsText)
}

func (c vcol) csv(v varianceRow) string {
	switch c.kind {
	case 'm', 'p', 'u':
		if p := c.num(v); p != nil {
			return centsString(*p)
		}
		return ""
	}
	return c.text(v)
}

// csvSafe stops a spreadsheet from treating a cell as a formula when the CSV is opened.
func csvSafe(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		if _, ok := parseCents(s); ok && (s[0] == '-' || s[0] == '+') {
			return s // a plain signed number
		}
		return "'" + s
	}
	return s
}

// ---------- shared summary content ----------

func kpiRows(t varianceTotals) [][3]any {
	// label, value, kind ('m' money, 'n' count, 'p' percent)
	return [][3]any{
		{"Lines checked", t.Lines, 'n'}, {"Claims", t.Claims, 'n'},
		{"Total billed", t.BilledCents, 'm'}, {"Total expected (contracted)", t.ExpectedCents, 'm'},
		{"Total allowed by payer", t.AllowedCents, 'm'}, {"Total paid", t.PaidCents, 'm'},
		{"Total patient responsibility", t.PatientRespCents, 'm'}, {"Total adjustments", t.AdjustmentCents, 'm'},
		{"Total underpayment", t.UnderpaymentCents, 'm'}, {"Total overpayment", t.OverpaymentCents, 'm'},
		{"Payment shortage (paid + patient below allowed)", t.ShortageCents, 'm'},
		{"Lines paid correctly", t.CorrectLines, 'n'}, {"Paid correctly (% of lines with a contract)", t.CorrectPercentBP, 'p'},
		{"Underpaid lines", t.UnderpaidLines, 'n'}, {"Underpaid claims", t.UnderpaidClaims, 'n'},
		{"Overpaid lines", t.OverpaidLines, 'n'}, {"Overpaid claims", t.OverpaidClaims, 'n'},
		{"No contract rate", t.NoRateLines, 'n'}, {"Denied (worked as denials)", t.DeniedLines, 'n'},
		{"Bundle pending", t.PendingLines, 'n'}, {"Lines paid under a bundle", t.BundledLines, 'n'},
		{"Open underpayment to recover", t.OpenUnderpayCents, 'm'}, {"Recovered", t.RecoveredCents, 'm'},
	}
}

func kpiText(v any, kind rune) string {
	n := v.(int64)
	switch kind {
	case 'm':
		return centsDollars(n)
	case 'p':
		return bpPercent(n)
	}
	return fmt.Sprintf("%d", n)
}

type exportMeta struct {
	Title, Clinic, Generated, By string
	Filters                      []string
}

func titleRows(m exportMeta, cols int) [][]xc {
	_ = cols
	rows := [][]xc{
		{xs(m.Title, xsTitle)},
		{xs(m.Clinic, xsBoldText)},
		{xs("Generated "+m.Generated+" by "+m.By, xsNote)},
		{xs("Filters: "+strings.Join(m.Filters, "; "), xsNote)},
	}
	return rows
}

func summarySheet(m exportMeta, t varianceTotals) xlsxSheet {
	rows := titleRows(m, 2)
	rows = append(rows, nil)
	for _, f := range m.Filters {
		rows = append(rows, []xc{xs(f, xsNote)})
	}
	rows = append(rows, nil, []xc{xs("Measure", xsHeader), xs("Value", xsHeader)})
	header := len(rows)
	for _, k := range kpiRows(t) {
		var c xc
		switch k[2].(rune) {
		case 'm':
			c = xm(k[1].(int64), xsMoney)
		case 'p':
			c = xp(k[1].(int64), xsPercent)
		default:
			c = xn(fmt.Sprintf("%d", k[1].(int64)), xsNumber)
		}
		rows = append(rows, []xc{xs(k[0].(string), xsText), c})
	}
	_ = header
	return xlsxSheet{Name: "Summary", Rows: rows, Widths: []float64{48, 20}, Footer: m.Clinic + " - " + m.Title}
}

var groupHeads = []string{"Lines", "Claims", "Billed", "Expected", "Allowed", "Paid", "Patient resp", "Underpayment", "Overpayment",
	"Shortage", "Paid correctly %", "Underpaid lines", "Overpaid lines", "No contract rate"}

func groupCells(t varianceTotals, bold bool) []xc {
	ms, ps, ns := xsMoney, xsPercent, xsNumber
	if bold {
		ms, ps, ns = xsBoldMoney, xsBoldPercent, xsBoldText
	}
	n := func(v int64) xc { return xn(fmt.Sprintf("%d", v), ns) }
	return []xc{n(t.Lines), n(t.Claims), xm(t.BilledCents, ms), xm(t.ExpectedCents, ms), xm(t.AllowedCents, ms), xm(t.PaidCents, ms),
		xm(t.PatientRespCents, ms), xm(t.UnderpaymentCents, ms), xm(t.OverpaymentCents, ms), xm(t.ShortageCents, ms),
		xp(t.CorrectPercentBP, ps), n(t.UnderpaidLines), n(t.OverpaidLines), n(t.NoRateLines)}
}

func groupSheet(name string, m exportMeta, labels []string, groups []groupTotal, total varianceTotals) xlsxSheet {
	rows := titleRows(m, len(labels)+len(groupHeads))
	rows = append(rows, nil)
	var head []xc
	for _, l := range labels {
		head = append(head, xs(l, xsHeader))
	}
	for _, h := range groupHeads {
		head = append(head, xs(h, xsHeader))
	}
	rows = append(rows, head)
	headerRow := len(rows)
	for _, g := range groups {
		r := []xc{xs(g.Label, xsText)}
		if len(labels) > 1 {
			r = append(r, xs(g.Sub, xsText))
		}
		rows = append(rows, append(r, groupCells(g.Totals, false)...))
	}
	filterTo := len(rows)
	totalRow := []xc{xs("Grand total", xsBoldText)}
	if len(labels) > 1 {
		totalRow = append(totalRow, xs("", xsBoldText))
	}
	rows = append(rows, nil, append(totalRow, groupCells(total, true)...))
	widths := []float64{26}
	if len(labels) > 1 {
		widths = append(widths, 20)
	}
	for range groupHeads {
		widths = append(widths, 13)
	}
	return xlsxSheet{Name: name, Rows: rows, Widths: widths, HeaderRow: headerRow, FilterTo: filterTo, Footer: m.Clinic + " - " + m.Title}
}

func detailSheet(name string, m exportMeta, cols []vcol, rows []varianceRow, t varianceTotals, netVariance int64) xlsxSheet {
	out := titleRows(m, len(cols))
	out = append(out, nil)
	var head []xc
	var widths []float64
	for _, c := range cols {
		head = append(head, xs(c.title, xsHeader))
		widths = append(widths, c.width)
	}
	out = append(out, head)
	headerRow := len(out)
	for _, v := range rows {
		r := make([]xc, len(cols))
		for i, c := range cols {
			r[i] = c.xlsx(v)
		}
		out = append(out, r)
	}
	filterTo := len(out)
	total := make([]xc, len(cols))
	for i, c := range cols {
		total[i] = xblank(xsBoldText)
		switch c.title {
		case "Payment date", "Follow-up":
			total[i] = xs(fmt.Sprintf("Grand total: %d lines", t.Lines), xsBoldText)
		case "Billed":
			total[i] = xm(t.BilledCents, xsBoldMoney)
		case "Expected":
			total[i] = xm(t.ExpectedCents, xsBoldMoney)
		case "Allowed":
			total[i] = xm(t.AllowedCents, xsBoldMoney)
		case "Paid":
			total[i] = xm(t.PaidCents, xsBoldMoney)
		case "Patient resp":
			total[i] = xm(t.PatientRespCents, xsBoldMoney)
		case "Adjustment":
			total[i] = xm(t.AdjustmentCents, xsBoldMoney)
		case "Variance $":
			total[i] = xm(netVariance, xsBoldMoney)
		case "Shortage":
			total[i] = xm(t.ShortageCents, xsBoldMoney)
		case "Recovered":
			total[i] = xm(t.RecoveredCents, xsBoldMoney)
		}
	}
	under := make([]xc, len(cols))
	for i := range under {
		under[i] = xblank(0)
	}
	under[0] = xs(fmt.Sprintf("Underpayment %s   Overpayment %s   (net variance %s)", centsDollars(t.UnderpaymentCents),
		centsDollars(t.OverpaymentCents), centsDollars(netVariance)), xsBoldText)
	out = append(out, nil, total, under)
	return xlsxSheet{Name: name, Rows: out, Widths: widths, HeaderRow: headerRow, FilterTo: filterTo, Footer: m.Clinic + " - " + m.Title}
}

// ---------- PDF ----------

type pdfCol struct {
	title string
	w     float64
	align string
}

type pdfDoc struct {
	pdf  *fpdf.Fpdf
	meta exportMeta
}

const (
	pdfPageW   = 279.4 // US Letter, landscape
	pdfPageH   = 215.9
	pdfMargin  = 10.0
	pdfBottom  = 14.0
	pdfRowH    = 4.2
	pdfHeadH   = 5.2
	pdfFontRow = 6.5
)

func newPDFDoc(m exportMeta) *pdfDoc {
	pdf := fpdf.New("L", "mm", "Letter", "")
	pdf.SetMargins(pdfMargin, pdfMargin, pdfMargin)
	pdf.SetAutoPageBreak(false, pdfBottom)
	pdf.AliasNbPages("{nb}")
	pdf.SetTitle(tr(m.Title), false)
	pdf.SetCreator("MedBill", false)
	pdf.SetFooterFunc(func() {
		pdf.SetY(-9)
		pdf.SetFont("Helvetica", "", 7)
		pdf.SetTextColor(110, 110, 110)
		pdf.CellFormat(150, 4, tr(m.Clinic+" - "+m.Title+" - generated "+m.Generated), "", 0, "L", false, 0, "")
		pdf.CellFormat(0, 4, fmt.Sprintf("Page %d of {nb}", pdf.PageNo()), "", 0, "R", false, 0, "")
	})
	d := &pdfDoc{pdf: pdf, meta: m}
	pdf.AddPage()
	pdf.SetTextColor(20, 30, 45)
	pdf.SetFont("Helvetica", "B", 15)
	pdf.CellFormat(0, 7, tr(m.Title), "", 1, "L", false, 0, "")
	pdf.SetFont("Helvetica", "B", 9.5)
	pdf.CellFormat(0, 5, tr(m.Clinic), "", 1, "L", false, 0, "")
	pdf.SetFont("Helvetica", "", 7.5)
	pdf.SetTextColor(85, 85, 85)
	pdf.CellFormat(0, 4, tr("Generated "+m.Generated+" by "+m.By), "", 1, "L", false, 0, "")
	pdf.MultiCell(0, 3.6, tr("Filters: "+strings.Join(m.Filters, "; ")), "", "L", false)
	pdf.Ln(1.5)
	return d
}

func (d *pdfDoc) ensure(h float64) bool {
	if d.pdf.GetY()+h > pdfPageH-pdfBottom {
		d.pdf.AddPage()
		return true
	}
	return false
}

func (d *pdfDoc) fit(s string, w float64) string {
	s = tr(s)
	if d.pdf.GetStringWidth(s) <= w-1.2 {
		return s
	}
	for len(s) > 1 && d.pdf.GetStringWidth(s+"..") > w-1.2 {
		s = s[:len(s)-1]
	}
	return s + ".."
}

func (d *pdfDoc) kpis(t varianceTotals) {
	items := kpiRows(t)
	const perRow = 6
	w := (pdfPageW - 2*pdfMargin) / perRow
	y := d.pdf.GetY()
	for i, k := range items {
		if i%perRow == 0 {
			d.ensure(11)
			y = d.pdf.GetY() // every box in a row shares the row's top edge
		}
		x := pdfMargin + float64(i%perRow)*w
		label, val := k[0].(string), kpiText(k[1], k[2].(rune))
		fill := [3]int{243, 245, 248}
		if label == "Total underpayment" || label == "Open underpayment to recover" {
			fill = [3]int{253, 226, 225}
		} else if label == "Total overpayment" {
			fill = [3]int{237, 228, 251}
		} else if strings.HasPrefix(label, "Paid correctly") || label == "Lines paid correctly" {
			fill = [3]int{225, 245, 230}
		}
		d.pdf.SetFillColor(fill[0], fill[1], fill[2])
		d.pdf.Rect(x+0.5, y, w-1, 10, "F")
		d.pdf.SetXY(x+1.5, y+0.8)
		d.pdf.SetFont("Helvetica", "", 6)
		d.pdf.SetTextColor(85, 85, 85)
		d.pdf.CellFormat(w-3, 3.2, d.fit(label, w-3), "", 0, "L", false, 0, "")
		d.pdf.SetXY(x+1.5, y+4.4)
		d.pdf.SetFont("Helvetica", "B", 9)
		d.pdf.SetTextColor(20, 30, 45)
		d.pdf.CellFormat(w-3, 4.6, tr(val), "", 0, "L", false, 0, "")
		if i%perRow == perRow-1 || i == len(items)-1 {
			d.pdf.SetXY(pdfMargin, y+11)
		}
	}
	d.pdf.Ln(1)
}

type pdfRow struct {
	cells  []string
	kind   int // 0 line, 1 subtotal, 2 grand total
	status string
}

func (d *pdfDoc) header(cols []pdfCol) {
	d.pdf.SetFont("Helvetica", "B", pdfFontRow)
	d.pdf.SetFillColor(31, 58, 95)
	d.pdf.SetTextColor(255, 255, 255)
	d.pdf.SetX(pdfMargin)
	for _, c := range cols {
		d.pdf.CellFormat(c.w, pdfHeadH, d.fit(c.title, c.w), "", 0, c.align, true, 0, "")
	}
	d.pdf.Ln(-1)
}

// table draws rows under a header that repeats at the top of every page it spans.
func (d *pdfDoc) table(title string, cols []pdfCol, rows []pdfRow, statusCol int) {
	d.ensure(9 + pdfHeadH + pdfRowH)
	d.pdf.SetFont("Helvetica", "B", 9)
	d.pdf.SetTextColor(20, 30, 45)
	d.pdf.CellFormat(0, 6, tr(title), "", 1, "L", false, 0, "")
	d.header(cols)
	for i, r := range rows {
		if d.ensure(pdfRowH) {
			d.pdf.SetFont("Helvetica", "B", 8)
			d.pdf.SetTextColor(20, 30, 45)
			d.pdf.CellFormat(0, 5, tr(title+" (continued)"), "", 1, "L", false, 0, "")
			d.header(cols)
		}
		style := ""
		if r.kind > 0 {
			style = "B"
		}
		d.pdf.SetFont("Helvetica", style, pdfFontRow)
		d.pdf.SetTextColor(25, 25, 25)
		switch {
		case r.kind == 2:
			d.pdf.SetFillColor(223, 229, 238)
		case r.kind == 1:
			d.pdf.SetFillColor(240, 243, 247)
		case i%2 == 1:
			d.pdf.SetFillColor(250, 251, 252)
		default:
			d.pdf.SetFillColor(255, 255, 255)
		}
		d.pdf.SetX(pdfMargin)
		for ci, c := range cols {
			text := ""
			if ci < len(r.cells) {
				text = r.cells[ci]
			}
			if ci == statusCol && r.kind == 0 {
				fr, fg, fb := statusRGB(r.status)
				d.pdf.SetFillColor(fr, fg, fb)
				d.pdf.SetFont("Helvetica", "B", pdfFontRow)
				d.pdf.CellFormat(c.w, pdfRowH, d.fit(text, c.w), "B", 0, c.align, true, 0, "")
				d.pdf.SetFont("Helvetica", style, pdfFontRow)
				if i%2 == 1 {
					d.pdf.SetFillColor(250, 251, 252)
				} else {
					d.pdf.SetFillColor(255, 255, 255)
				}
				continue
			}
			d.pdf.SetDrawColor(220, 225, 232)
			d.pdf.CellFormat(c.w, pdfRowH, d.fit(text, c.w), "B", 0, c.align, true, 0, "")
		}
		d.pdf.Ln(-1)
	}
	d.pdf.Ln(2)
}

func statusRGB(status string) (int, int, int) {
	switch status {
	case VarUnderpaid:
		return 253, 226, 225
	case VarOverpaid:
		return 237, 228, 251
	case VarCorrect:
		return 225, 245, 230
	case VarNoRate:
		return 255, 241, 214
	case "BUNDLED", VarBundlePending:
		return 221, 235, 250
	}
	return 233, 233, 233
}

func moneyOrBlank(p *int64) string {
	if p == nil {
		return ""
	}
	return centsDollars(*p)
}

func pctOrBlank(p *int64) string {
	if p == nil {
		return ""
	}
	return bpPercent(*p)
}

// Widths total 259.4mm: Letter landscape less both margins.
var pdfReportCols = []pdfCol{
	{"Paid on", 14.5, "L"}, {"DOS", 14.5, "L"}, {"Patient", 27, "L"}, {"Claim #", 17, "L"}, {"Payer / plan", 33, "L"},
	{"CPT-mod", 13, "L"}, {"Units", 8, "R"}, {"Billed", 16, "R"}, {"Expected", 16, "R"}, {"Allowed", 16, "R"},
	{"Paid", 16, "R"}, {"Pt resp", 15, "R"}, {"Variance", 16, "R"}, {"Var %", 11.4, "R"}, {"Status", 26, "L"},
}

func pdfReportRow(v varianceRow) pdfRow {
	status := rowStatusText(v)
	st := v.Status
	if v.Bundled {
		status += " - " + v.BundleName
		if v.Status == VarCorrect {
			st = "BUNDLED"
		}
	}
	cpt := v.CPT
	if v.Modifier != "" {
		cpt += "-" + strings.ReplaceAll(v.Modifier, " ", ",")
	}
	payer := v.PayerName
	if v.PlanName != "" {
		payer += " / " + v.PlanName
	}
	return pdfRow{status: st, cells: []string{v.PaymentDate, v.DOS, v.PatientName, firstText(v.ClaimID, v.ChargeID), payer, cpt,
		centsString(v.UnitsX100), centsDollars(v.BilledCents), moneyOrBlank(v.ExpectedCents), moneyOrBlank(v.PayerAllowedCents),
		centsDollars(v.PaidCents), centsDollars(v.PatientRespCents), moneyOrBlank(v.VarianceCents), pctOrBlank(v.VarianceBP), status}}
}

func pdfTotalsRow(label string, t varianceTotals, net int64, kind int) pdfRow {
	return pdfRow{kind: kind, cells: []string{label, "", "", fmt.Sprintf("%d lines", t.Lines), "", "", "", centsDollars(t.BilledCents),
		centsDollars(t.ExpectedCents), centsDollars(t.AllowedCents), centsDollars(t.PaidCents), centsDollars(t.PatientRespCents),
		centsDollars(net), "", fmt.Sprintf("Under %s", centsDollars(t.UnderpaymentCents))}}
}

var pdfGroupCols = []pdfCol{
	{"Group", 52, "L"}, {"Sub", 33, "L"}, {"Lines", 13, "R"}, {"Billed", 20, "R"}, {"Expected", 20, "R"}, {"Allowed", 20, "R"},
	{"Paid", 20, "R"}, {"Pt resp", 18, "R"}, {"Underpaid", 20, "R"}, {"Overpaid", 18, "R"}, {"Correct %", 13.4, "R"}, {"No rate", 12, "R"},
}

func pdfGroupRows(groups []groupTotal, total *varianceTotals) []pdfRow {
	var out []pdfRow
	row := func(label, sub string, t varianceTotals, kind int) pdfRow {
		return pdfRow{kind: kind, cells: []string{label, sub, fmt.Sprintf("%d", t.Lines), centsDollars(t.BilledCents), centsDollars(t.ExpectedCents),
			centsDollars(t.AllowedCents), centsDollars(t.PaidCents), centsDollars(t.PatientRespCents), centsDollars(t.UnderpaymentCents),
			centsDollars(t.OverpaymentCents), bpPercent(t.CorrectPercentBP), fmt.Sprintf("%d", t.NoRateLines)}}
	}
	for _, g := range groups {
		out = append(out, row(g.Label, g.Sub, g.Totals, 0))
	}
	if total != nil {
		out = append(out, row("Grand total", "", *total, 2))
	}
	return out
}

// ---------- handler ----------

// GET /api/contract-variance/export?format=xlsx|csv|pdf&kind=report|workqueue|dashboard&...filters
func (s *Server) handleVarianceExport(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ctx := r.Context()
	u := userFrom(ctx)
	format, kind := q.Get("format"), q.Get("kind")
	if format != "xlsx" && format != "csv" && format != "pdf" {
		writeErr(w, http.StatusBadRequest, "format must be xlsx, csv or pdf")
		return
	}
	if kind != "workqueue" && kind != "dashboard" {
		kind = "report"
	}
	f := filtersFromQuery(q).forUser(u, q)
	now := time.Now()
	meta := exportMeta{Clinic: s.practiceName(ctx), Generated: now.Format("2006-01-02 15:04 MST"), By: contractActor(u), Filters: s.describeFilters(ctx, f)}
	var buf bytes.Buffer
	var err error
	switch kind {
	case "dashboard":
		meta.Title = "Contract Performance Dashboard"
		err = s.exportDashboard(ctx, &buf, format, f, meta)
	default:
		meta.Title = "Contract Variance Report"
		if kind == "workqueue" {
			meta.Title = "Underpayment / Overpayment Workqueue"
		}
		err = s.exportReport(ctx, &buf, format, kind, f, meta, q)
	}
	if err != nil {
		if ve, ok := err.(*validationError); ok {
			writeErr(w, ve.status, strings.Join(ve.msgs, " "))
			return
		}
		writeErr(w, http.StatusInternalServerError, "could not build the export")
		return
	}
	_ = s.contractAudit(ctx, s.db, "export", kind, "exported", contractActor(u), nil,
		map[string]any{"format": format, "kind": kind, "filters": meta.Filters})
	name := fmt.Sprintf("%s-%s.%s", map[string]string{"report": "contract-variance-report", "workqueue": "variance-workqueue",
		"dashboard": "contract-performance"}[kind], now.Format("20060102-1504"), format)
	ct := map[string]string{"xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		"csv": "text/csv; charset=utf-8", "pdf": "application/pdf"}[format]
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) netVariance(ctx context.Context, f varianceFilters, workOnly bool) int64 {
	where, args := f.where(workOnly)
	var n int64
	_ = s.db.QueryRow(ctx, `SELECT coalesce(sum(v.variance_cents),0) FROM claim_line_variances v WHERE `+where, args...).Scan(&n)
	return n
}

func (s *Server) exportReport(ctx context.Context, buf *bytes.Buffer, format, kind string, f varianceFilters, meta exportMeta, q map[string][]string) error {
	workOnly := kind == "workqueue"
	def := "dos"
	if workOnly {
		def = "followUp"
	}
	d, err := s.loadReport(ctx, f, workOnly, sortClause(q, def), maxExportRows+1, 0)
	if err != nil {
		return err
	}
	if len(d.Rows) > maxExportRows {
		return &validationError{http.StatusUnprocessableEntity, []string{fmt.Sprintf("More than %d lines match. Narrow the filters (for example the date range) and export again.", maxExportRows)}}
	}
	net := s.netVariance(ctx, f, workOnly)
	cols := reportCols
	if workOnly {
		cols = workqueueCols
	}
	switch format {
	case "csv":
		cw := csv.NewWriter(buf)
		buf.WriteString("\ufeff") // so Excel reads the file as UTF-8
		var head []string
		for _, c := range cols {
			head = append(head, c.title)
		}
		_ = cw.Write(head)
		for _, v := range d.Rows {
			rec := make([]string, len(cols))
			for i, c := range cols {
				rec[i] = csvSafe(c.csv(v))
			}
			_ = cw.Write(rec)
		}
		cw.Flush()
		return cw.Error()
	case "xlsx":
		where, args := f.where(workOnly)
		byCPT, err := s.groupedTotals(ctx, where, args, "cpt", 0)
		if err != nil {
			return err
		}
		detailName := "Detail"
		if workOnly {
			detailName = "Workqueue"
		}
		sheets := []xlsxSheet{
			summarySheet(meta, d.Totals),
			detailSheet(detailName, meta, cols, d.Rows, d.Totals, net),
			groupSheet("By Payer-Plan", meta, []string{"Payer", "Plan"}, d.Subtotals, d.Totals),
			groupSheet("By CPT", meta, []string{"CPT"}, byCPT, d.Totals),
		}
		return writeXLSX(buf, sheets, meta.Title)
	}
	// PDF
	doc := newPDFDoc(meta)
	doc.kpis(d.Totals)
	rows := d.Rows
	note := ""
	if len(rows) > maxPDFDetailRows {
		rows = rows[:maxPDFDetailRows]
		note = fmt.Sprintf(" - first %d of %d lines; totals cover every line. Export to Excel for all lines", maxPDFDetailRows, d.Total)
	}
	var prow []pdfRow
	for _, v := range rows {
		prow = append(prow, pdfReportRow(v))
	}
	prow = append(prow, pdfTotalsRow("Grand total", d.Totals, net, 2))
	doc.table("Detail"+note, pdfReportCols, prow, 14)
	doc.table("Subtotals by payer and plan", pdfGroupCols, pdfGroupRows(d.Subtotals, &d.Totals), -1)
	return doc.pdf.Output(buf)
}

func (s *Server) exportDashboard(ctx context.Context, buf *bytes.Buffer, format string, f varianceFilters, meta exportMeta) error {
	d, err := s.loadDashboard(ctx, f)
	if err != nil {
		return err
	}
	switch format {
	case "csv":
		buf.WriteString("\ufeff")
		cw := csv.NewWriter(buf)
		_ = cw.Write(append([]string{"Group", "Name", "Detail"}, groupHeads...))
		write := func(section string, gs []groupTotal) {
			for _, g := range gs {
				t := g.Totals
				_ = cw.Write([]string{section, csvSafe(g.Label), csvSafe(g.Sub), fmt.Sprint(t.Lines), fmt.Sprint(t.Claims),
					centsString(t.BilledCents), centsString(t.ExpectedCents), centsString(t.AllowedCents), centsString(t.PaidCents),
					centsString(t.PatientRespCents), centsString(t.UnderpaymentCents), centsString(t.OverpaymentCents),
					centsString(t.ShortageCents), centsString(t.CorrectPercentBP), fmt.Sprint(t.UnderpaidLines),
					fmt.Sprint(t.OverpaidLines), fmt.Sprint(t.NoRateLines)})
			}
		}
		write("Total", []groupTotal{{Label: "All lines", Totals: d.Totals}})
		write("Payer / plan", d.ByPayer)
		write("CPT", d.ByCPT)
		write("Provider", d.ByProvider)
		write("Month", d.Monthly)
		for _, a := range d.Aging {
			_ = cw.Write([]string{"Open underpayment aging", a.Label, "", fmt.Sprint(a.Lines), "", "", "", "", "", "", centsString(a.Cents)})
		}
		cw.Flush()
		return cw.Error()
	case "xlsx":
		aging := titleRows(meta, 3)
		aging = append(aging, nil, []xc{xs("Age (from payment)", xsHeader), xs("Lines", xsHeader), xs("Underpayment to recover", xsHeader)})
		hr := len(aging)
		var agingTotal int64
		var agingLines int64
		for _, a := range d.Aging {
			aging = append(aging, []xc{xs(a.Label, xsText), xn(fmt.Sprint(a.Lines), xsNumber), xm(a.Cents, xsMoney)})
			agingTotal += a.Cents
			agingLines += a.Lines
		}
		ft := len(aging)
		aging = append(aging, nil, []xc{xs("Total", xsBoldText), xn(fmt.Sprint(agingLines), xsBoldText), xm(agingTotal, xsBoldMoney)})
		sheets := []xlsxSheet{
			summarySheet(meta, d.Totals),
			groupSheet("By Payer-Plan", meta, []string{"Payer", "Plan"}, d.ByPayer, d.Totals),
			groupSheet("By CPT", meta, []string{"CPT"}, d.ByCPT, d.Totals),
			groupSheet("By Provider", meta, []string{"Provider", "NPI"}, d.ByProvider, d.Totals),
			groupSheet("Monthly", meta, []string{"Month"}, d.Monthly, d.Totals),
			{Name: "Aging", Rows: aging, Widths: []float64{24, 10, 22}, HeaderRow: hr, FilterTo: ft, Footer: meta.Clinic + " - " + meta.Title},
		}
		return writeXLSX(buf, sheets, meta.Title)
	}
	doc := newPDFDoc(meta)
	doc.kpis(d.Totals)
	doc.table("Underpayment by payer and plan", pdfGroupCols, pdfGroupRows(d.ByPayer, &d.Totals), -1)
	doc.table("Underpayment by CPT", pdfGroupCols, pdfGroupRows(d.ByCPT, &d.Totals), -1)
	doc.table("Underpayment by provider", pdfGroupCols, pdfGroupRows(d.ByProvider, &d.Totals), -1)
	doc.table("By month", pdfGroupCols, pdfGroupRows(d.Monthly, &d.Totals), -1)
	var aging []pdfRow
	var at, al int64
	for _, a := range d.Aging {
		aging = append(aging, pdfRow{cells: []string{a.Label, fmt.Sprint(a.Lines), centsDollars(a.Cents)}})
		at += a.Cents
		al += a.Lines
	}
	aging = append(aging, pdfRow{kind: 2, cells: []string{"Total", fmt.Sprint(al), centsDollars(at)}})
	doc.table("Open underpayment aging (days since payment)", []pdfCol{{"Age", 40, "L"}, {"Lines", 20, "R"}, {"To recover", 30, "R"}}, aging, -1)
	return doc.pdf.Output(buf)
}
