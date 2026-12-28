package main

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// The posting report for one check, as Excel or CSV. It is built from the same functions as the
// screen (loadCPHeader, loadCPLines, cpSubtotals), so its totals always match what was on screen.
// It carries the patient's name and account number only: no date of birth, address or member ID.

var cpMethodLabels = map[string]string{"check": "Check", "eft": "EFT", "era": "ERA", "other": "Other"}

var cpStatusLabels = map[string]string{cpStatusOpen: "Open", cpStatusBalanced: "Balanced", cpStatusOverposted: "Overposted", cpStatusClosed: "Closed"}

type cpReportCol struct {
	title string
	width float64
	money bool
	text  func(l cpLine) string
	cents func(l cpLine) int64
}

func cpReportCols() []cpReportCol {
	opt := func(p *int64) int64 {
		if p == nil {
			return 0
		}
		return *p
	}
	return []cpReportCol{
		{title: "Patient", width: 24, text: func(l cpLine) string { return l.PatientName }},
		{title: "Account", width: 14, text: func(l cpLine) string { return l.PatientID }},
		{title: "DOS", width: 11, text: func(l cpLine) string { return l.DOS }},
		{title: "Claim", width: 14, text: func(l cpLine) string { return l.ClaimID }},
		{title: "CPT", width: 8, text: func(l cpLine) string { return l.CPT }},
		{title: "Payer", width: 20, text: func(l cpLine) string { return l.PayerName }},
		{title: "Plan", width: 20, text: func(l cpLine) string { return l.PlanName }},
		{title: "Billed", width: 11, money: true, cents: func(l cpLine) int64 { return l.BilledCents }},
		{title: "Allowed", width: 11, money: true, cents: func(l cpLine) int64 { return opt(l.AllowedCents) }},
		{title: "Paid", width: 11, money: true, cents: func(l cpLine) int64 { return l.PaidCents }},
		{title: "Deductible", width: 11, money: true, cents: func(l cpLine) int64 { return l.DeductibleCents }},
		{title: "Copay", width: 10, money: true, cents: func(l cpLine) int64 { return l.CopayCents }},
		{title: "Coinsurance", width: 11, money: true, cents: func(l cpLine) int64 { return l.CoinsuranceCents }},
		{title: "Contractual adj.", width: 13, money: true, cents: func(l cpLine) int64 { return l.ContractualCents }},
		{title: "Other adj.", width: 11, money: true, cents: func(l cpLine) int64 { return l.OtherAdjCents }},
		{title: "Denial / remark codes", width: 18, text: func(l cpLine) string {
			return strings.Trim(strings.Join([]string{l.DenialCodes, l.RemarkCodes}, " / "), " /")
		}},
		{title: "Status", width: 10, text: func(l cpLine) string {
			if l.Status == "reversed" {
				return "Reversed"
			}
			return "Posted"
		}},
		{title: "Posted by", width: 16, text: func(l cpLine) string { return l.PostedByName }},
		{title: "Posted at", width: 17, text: func(l cpLine) string { return l.PostedAt.Local().Format("2006-01-02 15:04") }},
	}
}

func cpHeaderRows(h cpHeader) [][2]string {
	rows := [][2]string{
		{"Posting", h.Ref},
		{"Payer", h.PayerName},
		{"Method", cpMethodLabels[h.Method]},
		{"Check / EFT #", h.CheckNumber},
		{"Check date", h.CheckDate},
		{"Posting date", h.PostingDate},
		{"EOB reference", h.EOBReference},
		{"Check total", centsDollars(h.TotalCents)},
		{"Posted", centsDollars(h.PostedCents)},
		{"Remaining", centsDollars(h.RemainingCents)},
		{"Status", cpStatusLabels[h.DisplayStatus]},
		{"Created by", h.CreatedByName + " · " + h.CreatedAt.Local().Format("2006-01-02 15:04")},
	}
	if h.Status == cpStatusClosed {
		rows = append(rows, [2]string{"Closed by", h.ClosedByName})
		if h.UnappliedCents != 0 {
			rows = append(rows, [2]string{"Unapplied", centsDollars(h.UnappliedCents) + " — " + h.UnappliedReason})
		}
	}
	return rows
}

func cpAuditSummary(a cpAuditRow) string {
	s := a.Event
	if a.PatientName != "" {
		s += " · " + a.PatientName
	}
	if a.AmountCents != nil {
		s += " · " + centsDollars(*a.AmountCents)
	}
	if len(a.OldValues) > 0 && len(a.NewValues) > 0 {
		s += " · " + cleanText(string(a.OldValues), 200) + " → " + cleanText(string(a.NewValues), 200)
	}
	return s
}

// GET /api/check-postings/{id}/export?format=xlsx|csv
func (s *Server) handleCPExport(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := userFrom(ctx)
	id := r.PathValue("id")
	format := r.URL.Query().Get("format")
	if format != "xlsx" && format != "csv" {
		writeErr(w, http.StatusBadRequest, "format must be xlsx or csv")
		return
	}
	h, err := loadCPHeader(ctx, s.db, id)
	if errors.Is(err, pgx.ErrNoRows) {
		writeErr(w, http.StatusNotFound, "that posting does not exist")
		return
	} else if err != nil {
		s.cpInternal(w, "build the report", err)
		return
	}
	lines, err := loadCPLines(ctx, s.db, id)
	if err != nil {
		s.cpInternal(w, "build the report", err)
		return
	}
	audit, err := s.queryCPAudit(ctx, cpAuditFilter{PostingID: id}, 2000)
	if err != nil {
		s.cpInternal(w, "build the report", err)
		return
	}
	subs, totals := cpSubtotals(lines)
	cols := cpReportCols()
	var buf bytes.Buffer
	if format == "csv" {
		cw := csv.NewWriter(&buf)
		_ = cw.Write([]string{"Manual posting report", s.practiceName(ctx)})
		for _, hr := range cpHeaderRows(h) {
			_ = cw.Write([]string{hr[0], csvSafe(hr[1])})
		}
		_ = cw.Write(nil)
		head := make([]string, len(cols))
		for i, c := range cols {
			head[i] = c.title
		}
		_ = cw.Write(head)
		for _, l := range lines {
			row := make([]string, len(cols))
			for i, c := range cols {
				if c.money {
					row[i] = centsString(c.cents(l))
				} else {
					row[i] = csvSafe(c.text(l))
				}
			}
			_ = cw.Write(row)
		}
		_ = cw.Write(nil)
		_ = cw.Write([]string{"Subtotals by plan (posted lines)", "Lines", "Allowed", "Paid", "Patient responsibility", "Adjustments"})
		for _, g := range subs {
			_ = cw.Write([]string{csvSafe(payerPlanLabel(g.PayerName, g.PlanName)), fmt.Sprint(g.Lines), centsString(g.AllowedCents),
				centsString(g.PaidCents), centsString(g.PatientRespCents), centsString(g.AdjustmentCents)})
		}
		_ = cw.Write([]string{"Grand total", fmt.Sprint(totals.Lines), centsString(totals.AllowedCents), centsString(totals.PaidCents),
			centsString(totals.DeductibleCents + totals.CopayCents + totals.CoinsuranceCents), centsString(totals.ContractualCents + totals.OtherAdjCents)})
		_ = cw.Write(nil)
		_ = cw.Write([]string{"Edit and audit history", "User", "Event", "Reason"})
		for i := len(audit) - 1; i >= 0; i-- {
			a := audit[i]
			_ = cw.Write([]string{a.At.Local().Format("2006-01-02 15:04"), csvSafe(a.ActorName), csvSafe(cpAuditSummary(a)), csvSafe(a.Reason)})
		}
		cw.Flush()
	} else {
		var rows [][]xc
		rows = append(rows, []xc{xs("Manual posting report — "+h.Ref, xsTitle)}, []xc{xs(s.practiceName(ctx), xsNote)}, nil)
		for _, hr := range cpHeaderRows(h) {
			rows = append(rows, []xc{xs(hr[0], xsBoldText), xs(hr[1], xsText)})
		}
		rows = append(rows, nil)
		headerRow := len(rows) + 1
		head := make([]xc, len(cols))
		widths := make([]float64, len(cols))
		for i, c := range cols {
			head[i], widths[i] = xs(c.title, xsHeader), c.width
		}
		rows = append(rows, head)
		for _, l := range lines {
			row := make([]xc, len(cols))
			for i, c := range cols {
				if c.money {
					row[i] = xm(c.cents(l), xsMoney)
				} else {
					row[i] = xs(c.text(l), xsText)
				}
			}
			rows = append(rows, row)
		}
		filterTo := len(rows)
		rows = append(rows, nil, []xc{xs("Subtotals by plan (posted lines)", xsBoldText), xs("Lines", xsHeader), xs("Allowed", xsHeader),
			xs("Paid", xsHeader), xs("Patient resp.", xsHeader), xs("Adjustments", xsHeader)})
		for _, g := range subs {
			rows = append(rows, []xc{xs(payerPlanLabel(g.PayerName, g.PlanName), xsText), xn(fmt.Sprint(g.Lines), xsNumber),
				xm(g.AllowedCents, xsMoney), xm(g.PaidCents, xsMoney), xm(g.PatientRespCents, xsMoney), xm(g.AdjustmentCents, xsMoney)})
		}
		rows = append(rows, []xc{xs("Grand total", xsBoldText), xn(fmt.Sprint(totals.Lines), xsNumber), xm(totals.AllowedCents, xsBoldMoney),
			xm(totals.PaidCents, xsBoldMoney), xm(totals.DeductibleCents+totals.CopayCents+totals.CoinsuranceCents, xsBoldMoney),
			xm(totals.ContractualCents+totals.OtherAdjCents, xsBoldMoney)})
		auditRows := [][]xc{{xs("When", xsHeader), xs("User", xsHeader), xs("Event", xsHeader), xs("Reason", xsHeader)}}
		for i := len(audit) - 1; i >= 0; i-- {
			a := audit[i]
			auditRows = append(auditRows, []xc{xs(a.At.Local().Format("2006-01-02 15:04"), xsText), xs(a.ActorName, xsText),
				xs(cpAuditSummary(a), xsText), xs(a.Reason, xsText)})
		}
		sheets := []xlsxSheet{
			{Name: "Posting", Rows: rows, Widths: widths, HeaderRow: headerRow, FilterTo: filterTo, Footer: h.Ref + " · " + h.PayerName + " check #" + h.CheckNumber},
			{Name: "Audit", Rows: auditRows, Widths: []float64{17, 18, 90, 40}, HeaderRow: 1},
		}
		if err := writeXLSX(&buf, sheets, "Manual posting "+h.Ref); err != nil {
			s.cpInternal(w, "build the report", err)
			return
		}
	}
	_ = s.contractAudit(ctx, s.db, "export", "check-posting", "exported", contractActor(u), nil, map[string]any{"format": format, "posting": h.Ref})
	name := fmt.Sprintf("manual-posting-%s-%s.%s", h.Ref, time.Now().Format("20060102-1504"), format)
	ct := map[string]string{"xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", "csv": "text/csv; charset=utf-8"}[format]
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(buf.Bytes())
}
