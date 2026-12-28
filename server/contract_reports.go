package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// The Contract Variance Report, the Contract Performance dashboard and the follow-up workqueue.
// All three, and every export of them, build their WHERE clause from one place (varianceFilters)
// and their totals from one query (varianceTotals), so the same filters always give the same
// numbers on every screen and in every file.
//
// Every figure counts current rows only (superseded_by = ''): one row per claim line per payer,
// holding everything that payer has paid on it.

type varianceFilters struct {
	DateType         string   `json:"dateType"` // "dos" (default) or "payment"
	From             string   `json:"from"`
	To               string   `json:"to"`
	InsuranceID      string   `json:"insuranceId"`
	Plan             string   `json:"plan"`
	Provider         string   `json:"provider"`
	CPT              string   `json:"cpt"`
	PatientID        string   `json:"patientId"`
	ClaimID          string   `json:"claimId"`
	BatchID          string   `json:"batchId"`
	Statuses         []string `json:"statuses"`
	MinVarianceCents int64    `json:"minVarianceCents"`
	AssignedTo       string   `json:"assignedTo"`
	FollowUpDue      bool     `json:"followUpDue"`
	Demo             string   `json:"demo"`  // "exclude" (default) | "only" | "include"
	Aging            int      `json:"aging"` // 1-4: open underpayments 0-30, 31-60, 61-90, 90+ days from payment; 0 = any
	hasPlan          bool
}

var statusFilterSQL = map[string]string{
	"UNDERPAID": "v.status = 'UNDERPAID'", "OVERPAID": "v.status = 'OVERPAID'", "PAID_CORRECTLY": "v.status = 'PAID_CORRECTLY'",
	"NO_CONTRACT_RATE": "v.status = 'NO_CONTRACT_RATE'", "DENIED": "v.status = 'DENIED'", "BUNDLE_PENDING": "v.status = 'BUNDLE_PENDING'",
	"BUNDLED": "v.bundled", "SHORTAGE": "v.shortage_cents > 0",
	"OPEN": "v.work_status = 'open'", "APPEALED": "v.work_status = 'appealed'", "RECOVERED": "v.work_status = 'recovered'",
	"CORRECTED": "v.work_status = 'corrected'", "WRITTEN_OFF": "v.work_status = 'written_off'", "IGNORED": "v.work_status = 'ignored'",
	"FOLLOW_UP": "v.work_status IS NOT NULL",
}

var statusFilterLabels = map[string]string{
	"UNDERPAID": "Underpaid", "OVERPAID": "Overpaid", "PAID_CORRECTLY": "Paid correctly", "NO_CONTRACT_RATE": "No contract rate",
	"DENIED": "Denied", "BUNDLE_PENDING": "Bundle pending", "BUNDLED": "Bundled", "SHORTAGE": "Payment shortage",
	"OPEN": "Open", "APPEALED": "Appealed / payer contacted", "RECOVERED": "Recovered", "CORRECTED": "Corrected by payer",
	"WRITTEN_OFF": "Written off", "IGNORED": "Ignored with reason", "FOLLOW_UP": "In the workqueue",
}

func parseVarianceFilters(m map[string]string) varianceFilters {
	f := varianceFilters{DateType: "dos", Demo: "exclude"}
	if m == nil {
		return f
	}
	if m["dateType"] == "payment" {
		f.DateType = "payment"
	}
	f.From, _ = parseDateLoose(m["from"])
	f.To, _ = parseDateLoose(m["to"])
	f.InsuranceID = strings.TrimSpace(m["insuranceId"])
	if p, ok := m["plan"]; ok && strings.TrimSpace(p) != "" {
		f.Plan, f.hasPlan = cleanPlan(p), true
	}
	f.Provider = cleanText(m["provider"], 120)
	f.CPT = normCode(m["cpt"])
	f.PatientID = cleanText(m["patientId"], 80)
	f.ClaimID = cleanText(m["claimId"], 80)
	f.BatchID = cleanText(m["batchId"], 80)
	for _, s := range strings.Split(m["status"], ",") {
		s = strings.ToUpper(strings.TrimSpace(s))
		if _, ok := statusFilterSQL[s]; ok {
			f.Statuses = append(f.Statuses, s)
		}
	}
	if c, ok := parseCents(m["minVariance"]); ok && c > 0 {
		f.MinVarianceCents = c
	}
	f.AssignedTo = cleanText(m["assignedTo"], 80)
	f.FollowUpDue = m["followUpDue"] == "1" || m["followUpDue"] == "true"
	switch m["demo"] {
	case "only", "include":
		f.Demo = m["demo"]
	}
	if a, err := strconv.Atoi(m["aging"]); err == nil && a >= 1 && a <= 4 {
		f.Aging = a
	}
	return f
}

func filtersFromQuery(q url.Values) varianceFilters {
	m := map[string]string{}
	for k := range q {
		m[k] = q.Get(k)
	}
	return parseVarianceFilters(m)
}

// forUser shows a demo account its demo data unless it asked otherwise, and everyone else real
// data only. Demo rows (patients whose id starts DEMO-) never mix into real totals by default.
func (f varianceFilters) forUser(u authedUser, q url.Values) varianceFilters {
	if u.IsDemo && q.Get("demo") == "" {
		f.Demo = "only"
	}
	return f
}

// where returns the condition for current rows matching the filters. workOnly limits it to lines
// in the follow-up workqueue.
func (f varianceFilters) where(workOnly bool) (string, []any) {
	conds := []string{"v.superseded_by = ''"}
	var args []any
	add := func(cond string, v any) {
		args = append(args, v)
		conds = append(conds, strings.ReplaceAll(cond, "?", "$"+strconv.Itoa(len(args))))
	}
	dateCol := "v.dos"
	if f.DateType == "payment" {
		dateCol = "v.payment_date"
	}
	if f.From != "" {
		add(dateCol+" >= ?::date", f.From)
	}
	if f.To != "" {
		add(dateCol+" <= ?::date", f.To)
	}
	if f.InsuranceID != "" {
		add("v.insurance_id = ?", f.InsuranceID)
	}
	if f.hasPlan {
		add("lower(v.plan_name) = lower(?)", f.Plan)
	}
	if f.Provider != "" {
		add("(lower(v.provider) = lower(?) OR v.provider_npi = ?)", f.Provider)
	}
	if f.CPT != "" {
		add("v.cpt = ?", f.CPT)
	}
	if f.PatientID != "" {
		add("v.patient_id = ?", f.PatientID)
	}
	if f.ClaimID != "" {
		add("(v.claim_id = ? OR v.charge_id = ?)", f.ClaimID)
	}
	if f.BatchID != "" {
		add("v.batch_id = ?", f.BatchID)
	}
	if len(f.Statuses) > 0 {
		var ors []string
		for _, s := range f.Statuses {
			ors = append(ors, statusFilterSQL[s])
		}
		conds = append(conds, "("+strings.Join(ors, " OR ")+")")
	}
	if f.MinVarianceCents > 0 {
		add("abs(coalesce(v.variance_cents,0)) >= ?", f.MinVarianceCents)
	}
	if f.AssignedTo == "none" {
		conds = append(conds, "v.assigned_to = ''")
	} else if f.AssignedTo != "" {
		add("v.assigned_to = ?", f.AssignedTo)
	}
	if f.FollowUpDue {
		conds = append(conds, "v.follow_up IS NOT NULL AND v.follow_up <= current_date")
	}
	switch f.Demo {
	case "only":
		conds = append(conds, "v.is_demo")
	case "include":
	default:
		conds = append(conds, "NOT v.is_demo")
	}
	if workOnly {
		conds = append(conds, "v.work_status IS NOT NULL")
	}
	if f.Aging > 0 {
		age := "(current_date - coalesce(v.payment_date, v.dos))"
		bounds := [][2]int{{0, 30}, {31, 60}, {61, 90}, {91, 1000000}}[f.Aging-1]
		conds = append(conds, fmt.Sprintf("v.status = 'UNDERPAID' AND v.work_status IN ('open','appealed') AND %s BETWEEN %d AND %d", age, bounds[0], bounds[1]))
	}
	return strings.Join(conds, " AND "), args
}

// describe lists the filters in words, for the head of an export.
func (s *Server) describeFilters(ctx context.Context, f varianceFilters) []string {
	var out []string
	label := "Date of service"
	if f.DateType == "payment" {
		label = "Payment date"
	}
	switch {
	case f.From != "" && f.To != "":
		out = append(out, fmt.Sprintf("%s: %s to %s", label, f.From, f.To))
	case f.From != "":
		out = append(out, fmt.Sprintf("%s: from %s", label, f.From))
	case f.To != "":
		out = append(out, fmt.Sprintf("%s: through %s", label, f.To))
	default:
		out = append(out, label+": all dates")
	}
	if f.InsuranceID != "" {
		var name string
		_ = s.db.QueryRow(ctx, `SELECT name FROM insurance WHERE id = $1`, f.InsuranceID).Scan(&name)
		out = append(out, "Payer: "+firstText(name, f.InsuranceID))
	}
	if f.hasPlan {
		out = append(out, "Plan: "+f.Plan)
	}
	if f.Provider != "" {
		out = append(out, "Provider: "+f.Provider)
	}
	if f.CPT != "" {
		out = append(out, "CPT: "+f.CPT)
	}
	if f.PatientID != "" {
		out = append(out, "Patient account: "+f.PatientID)
	}
	if f.ClaimID != "" {
		out = append(out, "Claim: "+f.ClaimID)
	}
	if f.BatchID != "" {
		out = append(out, "Batch: "+f.BatchID)
	}
	if len(f.Statuses) > 0 {
		var l []string
		for _, st := range f.Statuses {
			l = append(l, statusFilterLabels[st])
		}
		out = append(out, "Status: "+strings.Join(l, ", "))
	}
	if f.MinVarianceCents > 0 {
		out = append(out, "Variance at least "+centsDollars(f.MinVarianceCents))
	}
	if f.AssignedTo != "" {
		out = append(out, "Assigned: "+f.AssignedTo)
	}
	if f.FollowUpDue {
		out = append(out, "Follow-up due")
	}
	if f.Aging > 0 {
		out = append(out, "Open underpayments aged "+[]string{"0-30", "31-60", "61-90", "90+"}[f.Aging-1]+" days")
	}
	switch f.Demo {
	case "only":
		out = append(out, "DEMO DATA ONLY")
	case "include":
		out = append(out, "Including demo data")
	}
	return out
}

// ---------- totals ----------

type varianceTotals struct {
	Lines             int64 `json:"lines"`
	Claims            int64 `json:"claims"`
	BilledCents       int64 `json:"billedCents"`
	ExpectedCents     int64 `json:"expectedCents"`
	AllowedCents      int64 `json:"allowedCents"`
	PaidCents         int64 `json:"paidCents"`
	PatientRespCents  int64 `json:"patientRespCents"`
	AdjustmentCents   int64 `json:"adjustmentCents"`
	UnderpaymentCents int64 `json:"underpaymentCents"`
	OverpaymentCents  int64 `json:"overpaymentCents"`
	ShortageCents     int64 `json:"shortageCents"`
	CorrectLines      int64 `json:"correctLines"`
	UnderpaidLines    int64 `json:"underpaidLines"`
	OverpaidLines     int64 `json:"overpaidLines"`
	NoRateLines       int64 `json:"noRateLines"`
	DeniedLines       int64 `json:"deniedLines"`
	PendingLines      int64 `json:"pendingLines"`
	BundledLines      int64 `json:"bundledLines"`
	UnderpaidClaims   int64 `json:"underpaidClaims"`
	OverpaidClaims    int64 `json:"overpaidClaims"`
	OpenUnderpayCents int64 `json:"openUnderpaymentCents"`
	RecoveredCents    int64 `json:"recoveredCents"`
	CorrectPercentBP  int64 `json:"correctPercentBp"` // of lines checked against a contract
	ComparedLines     int64 `json:"comparedLines"`
}

const totalsSelect = `count(*), count(DISTINCT coalesce(nullif(v.claim_id,''), v.charge_id)),
	coalesce(sum(v.billed_cents),0), coalesce(sum(v.expected_cents),0), coalesce(sum(v.payer_allowed_cents),0),
	coalesce(sum(v.paid_cents),0), coalesce(sum(v.patient_resp_cents),0), coalesce(sum(v.adjustment_cents),0),
	coalesce(sum(CASE WHEN v.status = 'UNDERPAID' THEN -v.variance_cents ELSE 0 END),0),
	coalesce(sum(CASE WHEN v.status = 'OVERPAID' THEN v.variance_cents ELSE 0 END),0),
	coalesce(sum(v.shortage_cents),0),
	count(*) FILTER (WHERE v.status = 'PAID_CORRECTLY'), count(*) FILTER (WHERE v.status = 'UNDERPAID'),
	count(*) FILTER (WHERE v.status = 'OVERPAID'), count(*) FILTER (WHERE v.status = 'NO_CONTRACT_RATE'),
	count(*) FILTER (WHERE v.status = 'DENIED'), count(*) FILTER (WHERE v.status = 'BUNDLE_PENDING'), count(*) FILTER (WHERE v.bundled),
	count(DISTINCT coalesce(nullif(v.claim_id,''), v.charge_id)) FILTER (WHERE v.status = 'UNDERPAID'),
	count(DISTINCT coalesce(nullif(v.claim_id,''), v.charge_id)) FILTER (WHERE v.status = 'OVERPAID'),
	coalesce(sum(CASE WHEN v.status = 'UNDERPAID' AND v.work_status IN ('open','appealed') THEN -v.variance_cents ELSE 0 END),0),
	coalesce(sum(v.recovered_cents),0)`

func scanTotals(row pgx.Row, extra ...any) (varianceTotals, error) {
	var t varianceTotals
	dest := []any{&t.Lines, &t.Claims, &t.BilledCents, &t.ExpectedCents, &t.AllowedCents, &t.PaidCents, &t.PatientRespCents,
		&t.AdjustmentCents, &t.UnderpaymentCents, &t.OverpaymentCents, &t.ShortageCents, &t.CorrectLines, &t.UnderpaidLines,
		&t.OverpaidLines, &t.NoRateLines, &t.DeniedLines, &t.PendingLines, &t.BundledLines, &t.UnderpaidClaims, &t.OverpaidClaims,
		&t.OpenUnderpayCents, &t.RecoveredCents}
	err := row.Scan(append(extra, dest...)...)
	t.ComparedLines = t.CorrectLines + t.UnderpaidLines + t.OverpaidLines
	if t.ComparedLines > 0 {
		t.CorrectPercentBP = mulDivRound(t.CorrectLines, 10000, t.ComparedLines)
	}
	return t, err
}

func (s *Server) totalsFor(ctx context.Context, where string, args []any) (varianceTotals, error) {
	return scanTotals(s.db.QueryRow(ctx, `SELECT `+totalsSelect+` FROM claim_line_variances v WHERE `+where, args...))
}

type groupTotal struct {
	Key    string         `json:"key"`
	Label  string         `json:"label"`
	Sub    string         `json:"sub,omitempty"`
	Totals varianceTotals `json:"totals"`
	// What to filter the report by to see exactly these lines.
	Drill map[string]string `json:"drill"`
}

// groupedTotals sums the filtered rows by one dimension, largest underpayment first.
func (s *Server) groupedTotals(ctx context.Context, where string, args []any, dim string, limit int) ([]groupTotal, error) {
	var keyExpr, labelExpr, subExpr string
	switch dim {
	case "payerPlan":
		keyExpr, labelExpr, subExpr = "v.insurance_id || '|' || lower(v.plan_name) || '|' || v.payer_name", "max(v.payer_name)", "max(v.plan_name)"
	case "payer":
		keyExpr, labelExpr, subExpr = "v.insurance_id || '|' || v.payer_name", "max(v.payer_name)", "''"
	case "cpt":
		keyExpr, labelExpr, subExpr = "v.cpt", "max(v.cpt)", "''"
	case "provider":
		keyExpr, labelExpr, subExpr = "lower(v.provider)", "max(v.provider)", "max(v.provider_npi)"
	case "month":
		keyExpr = "to_char(coalesce(v.dos, v.payment_date), 'YYYY-MM')"
		labelExpr, subExpr = "max("+keyExpr+")", "''"
	case "paymentMonth":
		keyExpr = "to_char(coalesce(v.payment_date, v.dos), 'YYYY-MM')"
		labelExpr, subExpr = "max("+keyExpr+")", "''"
	default:
		return nil, errors.New("unknown grouping")
	}
	// Column 13 is the underpayment: key, label, sub and payer come first, then totalsSelect.
	order := "13 DESC, 1"
	if dim == "month" || dim == "paymentMonth" {
		order = "1"
	}
	sql := `SELECT ` + keyExpr + `, ` + labelExpr + `, ` + subExpr + `, max(v.insurance_id), ` + totalsSelect +
		` FROM claim_line_variances v WHERE ` + where + ` GROUP BY 1 ORDER BY ` + order
	if limit > 0 {
		sql += " LIMIT " + strconv.Itoa(limit)
	}
	rows, err := s.db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []groupTotal{}
	for rows.Next() {
		var g groupTotal
		var ins string
		t, err := scanTotals(rows, &g.Key, &g.Label, &g.Sub, &ins)
		if err != nil {
			return nil, err
		}
		g.Totals = t
		switch dim {
		case "payerPlan":
			g.Drill = map[string]string{"insuranceId": ins, "plan": g.Sub}
			if g.Sub == "" {
				g.Sub = "(no plan on file)"
			}
		case "payer":
			g.Drill = map[string]string{"insuranceId": ins}
		case "cpt":
			g.Drill = map[string]string{"cpt": g.Label}
		case "provider":
			g.Drill = map[string]string{"provider": g.Label}
		case "month", "paymentMonth":
			first := g.Label + "-01"
			if t, err := time.Parse("2006-01-02", first); err == nil {
				g.Drill = map[string]string{"from": first, "to": t.AddDate(0, 1, -1).Format("2006-01-02"),
					"dateType": map[bool]string{true: "payment", false: "dos"}[dim == "paymentMonth"]}
			}
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// ---------- report ----------

var varianceSorts = map[string]string{
	"paymentDate": "v.payment_date", "dos": "v.dos", "patient": "lower(coalesce(pt.name,''))", "payer": "lower(v.payer_name)",
	"plan": "lower(v.plan_name)", "provider": "lower(v.provider)", "cpt": "v.cpt", "billed": "v.billed_cents",
	"expected": "v.expected_cents", "allowed": "v.payer_allowed_cents", "paid": "v.paid_cents", "patientResp": "v.patient_resp_cents",
	"adjustment": "v.adjustment_cents", "variance": "v.variance_cents", "variancePct": "v.variance_bp", "status": "v.status",
	"claim": "v.claim_id", "workStatus": "v.work_status", "followUp": "v.follow_up", "assigned": "lower(coalesce(au.name,''))",
	"shortage": "v.shortage_cents",
}

func sortClause(q url.Values, def string) string {
	col, ok := varianceSorts[q.Get("sort")]
	if !ok {
		col = varianceSorts[def]
	}
	dir := "DESC"
	if q.Get("dir") == "asc" {
		dir = "ASC"
	}
	return col + " " + dir + " NULLS LAST, v.dos DESC, v.id"
}

type reportData struct {
	Rows      []varianceRow
	Total     int64
	Totals    varianceTotals
	Subtotals []groupTotal
}

func (s *Server) loadReport(ctx context.Context, f varianceFilters, workOnly bool, order string, limit, offset int) (reportData, error) {
	var d reportData
	where, args := f.where(workOnly)
	var err error
	if d.Totals, err = s.totalsFor(ctx, where, args); err != nil {
		return d, err
	}
	d.Total = d.Totals.Lines
	if d.Subtotals, err = s.groupedTotals(ctx, where, args, "payerPlan", 0); err != nil {
		return d, err
	}
	pargs := append(append([]any{}, args...), limit, offset)
	n := len(pargs)
	d.Rows, err = queryVariances(ctx, s.db, where+` ORDER BY `+order+` LIMIT $`+strconv.Itoa(n-1)+` OFFSET $`+strconv.Itoa(n), pargs...)
	if d.Rows == nil {
		d.Rows = []varianceRow{}
	}
	return d, err
}

// GET /api/contract-variance/report
func (s *Server) handleVarianceReport(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ctx := r.Context()
	f := filtersFromQuery(q).forUser(userFrom(ctx), q)
	page, size := pageArgs(q.Get("page"), q.Get("pageSize"), 50, 500)
	d, err := s.loadReport(ctx, f, q.Get("workOnly") == "1", sortClause(q, "dos"), size, (page-1)*size)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not load the report")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": d.Rows, "total": d.Total, "page": page, "pageSize": size,
		"totals": d.Totals, "subtotals": d.Subtotals, "filters": s.describeFilters(ctx, f)})
}

// ---------- dashboard ----------

type dashboardData struct {
	Totals     varianceTotals `json:"totals"`
	ByPayer    []groupTotal   `json:"byPayerPlan"`
	ByCPT      []groupTotal   `json:"byCpt"`
	ByProvider []groupTotal   `json:"byProvider"`
	Monthly    []groupTotal   `json:"monthly"`
	TopPlans   []groupTotal   `json:"topPlans"`
	Aging      []agingBucket  `json:"aging"`
	Filters    []string       `json:"filters"`
}

type agingBucket struct {
	Label  string            `json:"label"`
	Lines  int64             `json:"lines"`
	Cents  int64             `json:"cents"`
	Drill  map[string]string `json:"drill"`
	MinAge int               `json:"minAge"`
}

func (s *Server) loadDashboard(ctx context.Context, f varianceFilters) (dashboardData, error) {
	var d dashboardData
	where, args := f.where(false)
	var err error
	if d.Totals, err = s.totalsFor(ctx, where, args); err != nil {
		return d, err
	}
	if d.ByPayer, err = s.groupedTotals(ctx, where, args, "payerPlan", 50); err != nil {
		return d, err
	}
	if d.ByCPT, err = s.groupedTotals(ctx, where, args, "cpt", 50); err != nil {
		return d, err
	}
	if d.ByProvider, err = s.groupedTotals(ctx, where, args, "provider", 50); err != nil {
		return d, err
	}
	dim := "month"
	if f.DateType == "payment" {
		dim = "paymentMonth"
	}
	if d.Monthly, err = s.groupedTotals(ctx, where, args, dim, 0); err != nil {
		return d, err
	}
	for _, g := range d.ByPayer {
		if g.Totals.UnderpaymentCents > 0 && len(d.TopPlans) < 10 {
			d.TopPlans = append(d.TopPlans, g)
		}
	}
	if d.TopPlans == nil {
		d.TopPlans = []groupTotal{}
	}
	// Aging of the underpayment still to recover, from the payment date.
	rows, err := s.db.Query(ctx, `SELECT
		CASE WHEN current_date - coalesce(v.payment_date, v.dos) <= 30 THEN 0
		     WHEN current_date - coalesce(v.payment_date, v.dos) <= 60 THEN 1
		     WHEN current_date - coalesce(v.payment_date, v.dos) <= 90 THEN 2 ELSE 3 END,
		count(*), coalesce(sum(-v.variance_cents),0)
		FROM claim_line_variances v WHERE `+where+` AND v.status = 'UNDERPAID' AND v.work_status IN ('open','appealed') GROUP BY 1`, args...)
	if err != nil {
		return d, err
	}
	labels := []string{"0-30 days", "31-60 days", "61-90 days", "90+ days"}
	mins := []int{0, 31, 61, 91}
	d.Aging = make([]agingBucket, 4)
	for i := range d.Aging {
		d.Aging[i] = agingBucket{Label: labels[i], MinAge: mins[i], Drill: map[string]string{"aging": strconv.Itoa(i + 1)}}
	}
	for rows.Next() {
		var b int
		var n, c int64
		if rows.Scan(&b, &n, &c) == nil && b >= 0 && b < 4 {
			d.Aging[b].Lines, d.Aging[b].Cents = n, c
		}
	}
	rows.Close()
	d.Filters = s.describeFilters(ctx, f)
	return d, nil
}

// GET /api/contract-variance/dashboard
func (s *Server) handleVarianceDashboard(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ctx := r.Context()
	d, err := s.loadDashboard(ctx, filtersFromQuery(q).forUser(userFrom(ctx), q))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not load the dashboard")
		return
	}
	writeJSON(w, http.StatusOK, d)
}

// ---------- detail ----------

// GET /api/contract-variance/{id}
func (s *Server) handleVarianceDetail(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	v, err := scanVariance(s.db.QueryRow(ctx, `SELECT `+varianceCols+varianceFrom+` WHERE v.id = $1`, r.PathValue("id")))
	if err != nil {
		writeErr(w, http.StatusNotFound, "that line was not found")
		return
	}
	history, _ := queryVariances(ctx, s.db, `v.charge_id = $1 AND v.insurance_id = $2 AND v.payer_name = $3 ORDER BY v.created_at`, v.ChargeID, v.InsuranceID, v.PayerName)
	var siblings []varianceRow
	if v.BundleGroup != "" {
		siblings, _ = queryVariances(ctx, s.db, `v.bundle_group = $1 AND v.superseded_by = '' ORDER BY v.cpt`, v.BundleGroup)
	}
	events := []map[string]any{}
	if rows, err := s.db.Query(ctx, `SELECT at, by_user, action, from_value, to_value, note FROM claim_line_variance_events WHERE variance_id = $1 ORDER BY at, id`, v.ID); err == nil {
		for rows.Next() {
			var at time.Time
			var by, action, from, to, note string
			if rows.Scan(&at, &by, &action, &from, &to, &note) == nil {
				events = append(events, map[string]any{"at": at.UTC().Format(time.RFC3339), "by": by, "action": action, "from": from, "to": to, "note": note})
			}
		}
		rows.Close()
	}
	// The charge's insurance payments, so the screen can show the EOB details and offer to link a
	// corrected payment that was posted without a check.
	payments := []map[string]any{}
	if cc, err := s.loadCharge(ctx, s.db, v.ChargeID); err == nil {
		checked := map[string]bool{}
		if rows, err := s.db.Query(ctx, `SELECT posting_id FROM claim_line_variances WHERE charge_id = $1`, v.ChargeID); err == nil {
			for rows.Next() {
				var id string
				if rows.Scan(&id) == nil {
					checked[id] = true
				}
			}
			rows.Close()
		}
		for _, p := range cc.Postings {
			if !isInsurancePayment(p) && !isAdjustmentPosting(p) {
				continue
			}
			id := pstr(p, "id")
			payments = append(payments, map[string]any{"id": id, "type": pstr(p, "type"), "payer": pstr(p, "insuranceName"),
				"amountCents": pcents(p, "amount"), "debitedCents": pcents(p, "debited"), "date": postingDate(p),
				"checkNumber": firstText(pstr(p, "checkNumber"), pstr(p, "reference")), "allowed": pstr(p, "allowedAmount"),
				"source": pstr(p, "source"), "postedBy": pstr(p, "postedBy"), "checked": checked[id], "isPayment": isInsurancePayment(p)})
		}
	}
	var claimStatus string
	_ = s.db.QueryRow(ctx, `SELECT status FROM claims WHERE id = $1`, v.ClaimID).Scan(&claimStatus)
	writeJSON(w, http.StatusOK, map[string]any{"row": v, "history": history, "siblings": siblings, "events": events,
		"payments": payments, "claimStatus": claimStatus, "canEdit": contractCanEdit(userFrom(ctx))})
}

// GET /api/contract-variance/by-patient/{id} - the current check for every line of a patient, for
// the ledger.
func (s *Server) handleVarianceByPatient(w http.ResponseWriter, r *http.Request) {
	rows, err := queryVariances(r.Context(), s.db, `v.patient_id = $1 AND v.superseded_by = '' ORDER BY v.dos DESC, v.created_at`, r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not load the payment checks")
		return
	}
	if rows == nil {
		rows = []varianceRow{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": rows})
}

// ---------- workqueue ----------

// GET /api/contract-variance/workqueue
func (s *Server) handleWorkqueue(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ctx := r.Context()
	f := filtersFromQuery(q).forUser(userFrom(ctx), q)
	page, size := pageArgs(q.Get("page"), q.Get("pageSize"), 50, 500)
	d, err := s.loadReport(ctx, f, true, sortClause(q, "followUp"), size, (page-1)*size)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not load the workqueue")
		return
	}
	// Counts by follow-up status for the tabs, with every filter but the status applied.
	f2 := f
	f2.Statuses = nil
	where, args := f2.where(true)
	counts := map[string]int64{}
	if rows, err := s.db.Query(ctx, `SELECT v.work_status, count(*) FROM claim_line_variances v WHERE `+where+` GROUP BY 1`, args...); err == nil {
		for rows.Next() {
			var st string
			var n int64
			if rows.Scan(&st, &n) == nil {
				counts[st] = n
			}
		}
		rows.Close()
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": d.Rows, "total": d.Total, "page": page, "pageSize": size,
		"totals": d.Totals, "counts": counts, "filters": s.describeFilters(ctx, f)})
}

// GET /api/contract-variance/assignees - people who can work the queue.
func (s *Server) handleAssignees(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rows, err := s.db.Query(ctx, `SELECT id, name, email, role FROM users WHERE NOT disabled ORDER BY lower(name), lower(email)`)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not load users")
		return
	}
	defer rows.Close()
	out := []map[string]string{}
	for rows.Next() {
		var id, name, email, role string
		if rows.Scan(&id, &name, &email, &role) != nil {
			continue
		}
		if s.contractCanView(ctx, authedUser{Role: role}) {
			out = append(out, map[string]string{"id": id, "name": firstText(name, email)})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": out})
}

type workUpdate struct {
	WorkStatus      *string `json:"workStatus"`
	AssignedTo      *string `json:"assignedTo"`
	FollowUp        *string `json:"followUp"`
	AppealRef       *string `json:"appealRef"`
	Note            string  `json:"note"`
	RecoveredAmount *string `json:"recoveredAmount"`
	RecoveredDate   *string `json:"recoveredDate"`
	LinkPostingID   string  `json:"linkPostingId"`
}

// applyWork validates and applies one update to one current row inside tx.
func (s *Server) applyWork(ctx context.Context, tx pgx.Tx, id string, up workUpdate, actor string) error {
	v, err := scanVariance(tx.QueryRow(ctx, `SELECT `+varianceCols+varianceFrom+` WHERE v.id = $1 FOR UPDATE OF v`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return &validationError{http.StatusNotFound, []string{"That line was not found."}}
	} else if err != nil {
		return err
	}
	if v.SupersededBy != "" {
		return &validationError{http.StatusConflict, []string{"A later payment replaced this line. Reload to see the current one."}}
	}
	note := cleanText(up.Note, 2000)
	type change struct{ action, from, to string }
	var changes []change
	cur := ""
	if v.WorkStatus != nil {
		cur = *v.WorkStatus
	}
	next := cur
	if up.WorkStatus != nil {
		next = strings.TrimSpace(*up.WorkStatus)
		if _, ok := workStatusLabels[next]; !ok {
			return &validationError{http.StatusUnprocessableEntity, []string{"Unknown follow-up status."}}
		}
		if (next == WorkIgnored || next == WorkWrittenOff) && next != cur && note == "" {
			return &validationError{http.StatusUnprocessableEntity, []string{"Give a reason to ignore or write off a variance."}}
		}
		if next != cur {
			changes = append(changes, change{"work status", workStatusLabels[cur], workStatusLabels[next]})
		}
	}
	assigned := v.AssignedTo
	if up.AssignedTo != nil {
		assigned = strings.TrimSpace(*up.AssignedTo)
		if assigned != "" {
			var name, role string
			var disabled bool
			if err := tx.QueryRow(ctx, `SELECT coalesce(nullif(name,''), email), role, disabled FROM users WHERE id = $1`, assigned).Scan(&name, &role, &disabled); err != nil || disabled ||
				!s.contractCanView(ctx, authedUser{Role: role}) {
				return &validationError{http.StatusUnprocessableEntity, []string{"That user cannot work this queue."}}
			}
			if assigned != v.AssignedTo {
				changes = append(changes, change{"assigned", v.AssignedName, name})
			}
		} else if v.AssignedTo != "" {
			changes = append(changes, change{"assigned", v.AssignedName, "Unassigned"})
		}
	}
	follow := v.FollowUp
	if up.FollowUp != nil {
		follow = ""
		if strings.TrimSpace(*up.FollowUp) != "" {
			d, ok := parseDateLoose(*up.FollowUp)
			if !ok {
				return &validationError{http.StatusUnprocessableEntity, []string{"Follow-up date is not a date."}}
			}
			follow = d
		}
		if follow != v.FollowUp {
			changes = append(changes, change{"follow-up date", v.FollowUp, follow})
		}
	}
	appeal := v.AppealRef
	if up.AppealRef != nil {
		appeal = cleanText(*up.AppealRef, 120)
		if appeal != v.AppealRef {
			changes = append(changes, change{"appeal reference", v.AppealRef, appeal})
		}
	}
	recovered, recDate := v.RecoveredCents, v.RecoveredDate
	if up.RecoveredAmount != nil {
		c, ok := parseCents(*up.RecoveredAmount)
		if !ok || c < 0 {
			return &validationError{http.StatusUnprocessableEntity, []string{"Recovered amount must be a dollar amount."}}
		}
		if c != recovered {
			changes = append(changes, change{"recovered amount", centsDollars(recovered), centsDollars(c)})
		}
		recovered = c
	}
	if up.RecoveredDate != nil {
		recDate = ""
		if strings.TrimSpace(*up.RecoveredDate) != "" {
			d, ok := parseDateLoose(*up.RecoveredDate)
			if !ok {
				return &validationError{http.StatusUnprocessableEntity, []string{"Recovered date is not a date."}}
			}
			recDate = d
		}
	}
	if next == WorkRecovered && recDate == "" && recovered > 0 {
		recDate = time.Now().Format("2006-01-02")
	}
	if len(changes) == 0 && note == "" {
		return nil
	}
	var ws, fu, rd any
	if next != "" {
		ws = next
	}
	if follow != "" {
		fu = follow
	}
	if recDate != "" {
		rd = recDate
	}
	workNote := v.WorkNote
	if note != "" {
		workNote = note
	}
	if _, err := tx.Exec(ctx, `UPDATE claim_line_variances SET work_status=$2, assigned_to=$3, follow_up=$4::date, appeal_ref=$5,
		work_note=$6, recovered_cents=$7, recovered_date=$8::date,
		work_opened_at = CASE WHEN $2::text IS NOT NULL AND work_opened_at IS NULL THEN now() ELSE work_opened_at END WHERE id=$1`,
		v.ID, ws, assigned, fu, appeal, workNote, recovered, rd); err != nil {
		return err
	}
	if len(changes) == 0 {
		return addEvent(ctx, tx, v.ID, actor, "note", "", "", note)
	}
	for i, c := range changes {
		n := ""
		if i == 0 {
			n = note
		}
		if err := addEvent(ctx, tx, v.ID, actor, c.action, c.from, c.to, n); err != nil {
			return err
		}
	}
	return nil
}

// PATCH /api/contract-variance/{id}
func (s *Server) handleVariancePatch(w http.ResponseWriter, r *http.Request) {
	var up workUpdate
	if !decodeBody(w, r, &up) {
		return
	}
	ctx := r.Context()
	actor := contractActor(userFrom(ctx))
	id := r.PathValue("id")
	if up.LinkPostingID != "" {
		// Link a corrected or additional payment: check it like any other, which supersedes this
		// line and resolves the follow-up if the line is now paid correctly.
		var chargeID, superseded string
		if err := s.db.QueryRow(ctx, `SELECT charge_id, superseded_by FROM claim_line_variances WHERE id = $1`, id).Scan(&chargeID, &superseded); err != nil {
			writeErr(w, http.StatusNotFound, "that line was not found")
			return
		}
		if superseded != "" {
			writeErr(w, http.StatusConflict, "a later payment replaced this line; reload to see the current one")
			return
		}
		res := s.recordOne(ctx, recordLine{ChargeID: chargeID, PostingID: up.LinkPostingID, Note: up.Note}, "manual", actor)
		if !res.OK {
			writeErr(w, http.StatusUnprocessableEntity, res.Error)
			return
		}
		s.hub.broadcast("contractVariance")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "row": res.Row})
		return
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not save")
		return
	}
	defer tx.Rollback(ctx)
	if err := s.applyWork(ctx, tx, id, up, actor); err != nil {
		writeContractErr(w, err, "could not save")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeErr(w, http.StatusInternalServerError, "could not save")
		return
	}
	s.hub.broadcast("contractVariance")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// POST /api/contract-variance/bulk  {ids: [...], workStatus?, assignedTo?, followUp?, note}
// All or nothing: one line that cannot take the change stops the whole update.
func (s *Server) handleVarianceBulk(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IDs []string `json:"ids"`
		workUpdate
	}
	if !decodeBody(w, r, &body) {
		return
	}
	if len(body.IDs) == 0 || len(body.IDs) > 1000 {
		writeErr(w, http.StatusUnprocessableEntity, "choose between 1 and 1,000 lines")
		return
	}
	body.LinkPostingID, body.RecoveredAmount, body.RecoveredDate = "", nil, nil
	ctx := r.Context()
	actor := contractActor(userFrom(ctx))
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not save")
		return
	}
	defer tx.Rollback(ctx)
	ids := append([]string(nil), body.IDs...)
	sort.Strings(ids) // a fixed lock order, so two bulk updates cannot deadlock
	for _, id := range ids {
		if err := s.applyWork(ctx, tx, id, body.workUpdate, actor); err != nil {
			var ve *validationError
			if errors.As(err, &ve) {
				ve.msgs = append([]string{"Nothing was changed."}, ve.msgs...)
			}
			writeContractErr(w, err, "could not save")
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		writeErr(w, http.StatusInternalServerError, "could not save")
		return
	}
	s.hub.broadcast("contractVariance")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "updated": len(ids)})
}

// practiceName is the clinic name for report headings, from Claims & Billing Settings.
func (s *Server) practiceName(ctx context.Context) string {
	var raw []byte
	if err := s.db.QueryRow(ctx, `SELECT value FROM claim_settings WHERE key = 'practice'`).Scan(&raw); err == nil {
		var v map[string]any
		if json.Unmarshal(raw, &v) == nil {
			if n, ok := v["organizationName"].(string); ok && strings.TrimSpace(n) != "" {
				return strings.TrimSpace(n)
			}
		}
	}
	return "Medical Billing"
}
