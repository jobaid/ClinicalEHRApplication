package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// The underpayment / overpayment check made when an insurance payment is posted, by hand or from
// an 835. It is informational: it never changes a charge, a balance or a batch total. It stores a
// snapshot per payment (claim_line_variances) that later rate changes do not touch; only an
// explicit "Recalculate" does, and that is recorded.
//
// The browser posts the payment exactly as before, then calls /record with the ids of the postings
// it wrote. The server reads those postings back from the charge, so the figures checked are the
// ones stored, not whatever a browser sends.
//
// Rules a reader may need, in billing terms:
//   - The payer is the one making this payment (primary, secondary or tertiary alike), resolved
//     to the insurance master list through the patient's policy of that name.
//   - Several payments from one payer on one line add up (a supplemental payment, or a reversal
//     and re-payment from an 835). The newest calculation supersedes the earlier one, and the
//     follow-up work moves with it, so every total counts each claim line once per payer.
//   - A denial is kept apart from underpayments (status DENIED), so it is worked as a denial.
//   - Paid plus patient responsibility below the allowed amount is a payment shortage, recorded
//     alongside the contract status rather than instead of it.

const (
	WorkOpen       = "open"
	WorkAppealed   = "appealed"
	WorkRecovered  = "recovered"
	WorkCorrected  = "corrected"
	WorkWrittenOff = "written_off"
	WorkIgnored    = "ignored"
)

var workStatusLabels = map[string]string{
	WorkOpen: "Open", WorkAppealed: "Appealed / payer contacted", WorkRecovered: "Recovered",
	WorkCorrected: "Corrected by payer", WorkWrittenOff: "Written off", WorkIgnored: "Ignored with reason",
}

var statusLabels = map[string]string{
	VarUnderpaid: "Underpaid", VarOverpaid: "Overpaid", VarCorrect: "Paid correctly", VarNoRate: "No contract rate",
	VarDenied: "Denied", VarBundlePending: "Bundle pending",
}

// ---------- the charge as the check needs it ----------

type chargeCtx struct {
	ID, PatientID, DOS, Provider, NPI, CPT, POS, ClaimID, BatchID, ChargeInsID string
	Modifiers                                                                  []string
	UnitsX100, BilledCents                                                     int64
	Postings                                                                   []map[string]any
}

const chargeCtxSQL = `SELECT c.id, coalesce(c.patient_id,''), coalesce(c.dos,''), coalesce(c.provider,''), coalesce(c.npi,''),
	coalesce(c.cpt,''), coalesce(c.units,1)::text, coalesce(c.charge,0)::text, coalesce(c.charge_insurance_id,''),
	coalesce(c.postings,'[]'::jsonb), coalesce(c.batch_id,''),
	coalesce(c.extra->>'modifier1',''), coalesce(c.extra->>'modifier2',''), coalesce(c.extra->>'modifier3',''),
	coalesce(c.extra->>'modifiers',''), coalesce(c.extra->>'placeOfService',''),
	coalesce((SELECT cl.id FROM claims cl WHERE cl.charge_id = c.id ORDER BY cl.id LIMIT 1),''),
	coalesce((SELECT ph.npi FROM physicians ph WHERE lower(btrim(ph.name)) = lower(btrim(c.provider)) AND ph.npi <> '' LIMIT 1),'')
	FROM charges c`

func scanChargeCtx(row pgx.Row) (chargeCtx, error) {
	var c chargeCtx
	var units, billed, m1, m2, m3, mods, physNPI string
	var postings []byte
	if err := row.Scan(&c.ID, &c.PatientID, &c.DOS, &c.Provider, &c.NPI, &c.CPT, &units, &billed, &c.ChargeInsID,
		&postings, &c.BatchID, &m1, &m2, &m3, &mods, &c.POS, &c.ClaimID, &physNPI); err != nil {
		return c, err
	}
	c.CPT = normCode(c.CPT)
	if d, ok := parseDateLoose(c.DOS); ok {
		c.DOS = d
	}
	c.UnitsX100, _ = parseUnitsX100(units)
	if c.UnitsX100 <= 0 {
		c.UnitsX100 = 100
	}
	c.BilledCents, _ = parseCents(billed)
	if strings.TrimSpace(c.NPI) == "" {
		c.NPI = physNPI
	}
	c.NPI = strings.TrimSpace(c.NPI)
	if strings.TrimSpace(c.POS) == "" {
		c.POS = "11" // the practice default, the same one the claim form uses (claims.go)
	}
	if m1 != "" || m2 != "" || m3 != "" {
		for _, m := range []string{m1, m2, m3} {
			if m = normCode(m); m != "" {
				c.Modifiers = append(c.Modifiers, m)
			}
		}
	} else {
		for _, m := range strings.Fields(mods) {
			c.Modifiers = append(c.Modifiers, normCode(m))
		}
	}
	_ = json.Unmarshal(postings, &c.Postings)
	return c, nil
}

func (s *Server) loadCharge(ctx context.Context, q dbq, id string) (chargeCtx, error) {
	return scanChargeCtx(q.QueryRow(ctx, chargeCtxSQL+` WHERE c.id = $1`, id))
}

func pstr(p map[string]any, k string) string {
	switch v := p[k].(type) {
	case string:
		return strings.TrimSpace(v)
	case float64, json.Number:
		return strings.TrimSpace(fmt.Sprint(v))
	case bool:
		return fmt.Sprint(v)
	}
	return ""
}

func pcents(p map[string]any, k string) int64 {
	c, ok := parseCents(p[k])
	if !ok {
		return 0
	}
	return c
}

func isInsurancePayment(p map[string]any) bool {
	f := pstr(p, "field")
	t := pstr(p, "type")
	if f != "" && f != "paid" {
		return false
	}
	if t == "Patient Credit" || t == "Debit" || t == "Write-off" || t == "Credit" || t == "Contractual Adjustment" {
		return false
	}
	return pstr(p, "insuranceName") != ""
}

func isAdjustmentPosting(p map[string]any) bool {
	t := pstr(p, "type")
	return pstr(p, "field") == "writeoff" && (t == "Write-off" || t == "Contractual Adjustment")
}

// ---------- one remittance line ----------

type remitData struct {
	PostingID, PayerName, Date, Reference string
	InsuranceID, PlanName                 string // named by the posting itself (manual check posting), else empty
	PaidCents                             int64
	Allowed                               *int64
	Ded, Copay, Coins, Adj                int64
	AdjIDs                                []string
	Denied                                bool
	DenialReason                          string
}

func postingDate(p map[string]any) string {
	for _, k := range []string{"date", "postedAt"} {
		if d, ok := parseDateLoose(pstr(p, k)); ok {
			return d
		}
	}
	return time.Now().Format("2006-01-02")
}

// remitFromPosting reads one insurance payment posting, and the adjustment postings written with
// it, from the stored charge.
func remitFromPosting(cc chargeCtx, postingID string) (remitData, error) {
	var p map[string]any
	for _, x := range cc.Postings {
		if pstr(x, "id") == postingID {
			p = x
		}
	}
	if p == nil {
		return remitData{}, errors.New("that payment is not on the charge (it may still be saving, or was removed)")
	}
	if !isInsurancePayment(p) {
		return remitData{}, errors.New("only insurance payments are checked against contracted rates")
	}
	r := remitData{PostingID: postingID, PayerName: pstr(p, "insuranceName"), Date: postingDate(p),
		Reference: firstText(pstr(p, "checkNumber"), pstr(p, "reference"))}
	r.PaidCents = pcents(p, "amount") - pcents(p, "debited")
	if pstr(p, "checkPostingId") != "" {
		r.InsuranceID, r.PlanName = pstr(p, "insuranceId"), pstr(p, "planName")
	}
	if a := pstr(p, "allowedAmount"); a != "" {
		if c, ok := parseCents(a); ok && (c != 0 || r.PaidCents == 0) {
			r.Allowed = &c
		}
	}
	r.Ded, r.Copay, r.Coins = pcents(p, "deductible"), pcents(p, "copay"), pcents(p, "coinsurance")
	r.Denied = pstr(p, "claimStatus") == "4" || p["denied"] == true
	r.DenialReason = cleanText(pstr(p, "denialReason"), 300)
	remit := pstr(p, "remitId")
	for _, x := range cc.Postings {
		if !isAdjustmentPosting(x) {
			continue
		}
		linked := false
		if remit != "" {
			linked = pstr(x, "remitId") == remit
		} else if ref := pstr(p, "checkNumber"); ref != "" {
			// Older postings have no shared id: the write-off posted with a payment carries the same
			// check number and date.
			linked = pstr(x, "checkNumber") == ref && postingDate(x) == r.Date
		}
		if linked {
			r.Adj += pcents(x, "amount") - pcents(x, "debited")
			r.AdjIDs = append(r.AdjIDs, pstr(x, "id"))
		}
	}
	return r, nil
}

func firstText(v ...string) string {
	for _, s := range v {
		if strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// ---------- payer ----------

type payerInfo struct {
	InsuranceID, Name, Plan string
}

// resolvePayer finds the payer master row and plan for the payer named on a payment. The patient's
// own policy of that name comes first, because the plan lives on the policy. With no name, or one
// that matches nothing (835 payer names are often spelled differently), the charge's assigned
// policy is used when allowFallback is set.
func (s *Server) resolvePayer(ctx context.Context, q dbq, cc chargeCtx, name string, allowFallback bool) payerInfo {
	type pol struct{ id, company, plan, insID string }
	var pols []pol
	rows, err := q.Query(ctx, `SELECT id, insurance_company, plan_name, coalesce(insurance_id,'') FROM insurance_policies WHERE patient_id = $1`, cc.PatientID)
	if err == nil {
		for rows.Next() {
			var p pol
			if rows.Scan(&p.id, &p.company, &p.plan, &p.insID) == nil {
				pols = append(pols, p)
			}
		}
		rows.Close()
	}
	masterByName := func(n string) (string, string) {
		var id, nm string
		_ = q.QueryRow(ctx, `SELECT id, name FROM insurance WHERE lower(btrim(name)) = lower(btrim($1)) LIMIT 1`, n).Scan(&id, &nm)
		return id, nm
	}
	masterName := func(id string) string {
		var nm string
		_ = q.QueryRow(ctx, `SELECT name FROM insurance WHERE id = $1`, id).Scan(&nm)
		return nm
	}
	finish := func(p pol) payerInfo {
		out := payerInfo{InsuranceID: p.insID, Name: p.company, Plan: cleanPlan(p.plan)}
		if out.InsuranceID == "" {
			out.InsuranceID, _ = masterByName(p.company)
		}
		if out.InsuranceID != "" {
			if nm := masterName(out.InsuranceID); nm != "" {
				out.Name = nm
			} else {
				out.InsuranceID = ""
			}
		}
		return out
	}
	if n := normPlan(name); n != "" {
		var match *pol
		for i := range pols {
			if normPlan(pols[i].company) == n {
				if match == nil || pols[i].id == cc.ChargeInsID {
					match = &pols[i]
				}
			}
		}
		if match != nil {
			return finish(*match)
		}
		if id, nm := masterByName(name); id != "" {
			// A payer with no policy on this patient: right payer, plan unknown, so only rates for
			// all of the payer's plans can apply.
			return payerInfo{InsuranceID: id, Name: nm}
		}
	}
	if allowFallback || normPlan(name) == "" {
		for _, p := range pols {
			if p.id == cc.ChargeInsID {
				return finish(p)
			}
		}
	}
	return payerInfo{Name: strings.TrimSpace(name)}
}

func payerKey(insID, name string) string {
	if insID != "" {
		return insID
	}
	return "name:" + normPlan(name)
}

func groupKey(cc chargeCtx, p payerInfo) string {
	return cc.PatientID + "|" + cc.DOS + "|" + normPlan(cc.Provider) + "|" + payerKey(p.InsuranceID, p.Name)
}

// ---------- stored rows ----------

type varianceRow struct {
	ID                   string          `json:"id"`
	ChargeID             string          `json:"chargeId"`
	PatientID            string          `json:"patientId"`
	PatientName          string          `json:"patientName"`
	ClaimID              string          `json:"claimId"`
	PostingID            string          `json:"postingId"`
	AdjustmentPostingIDs []string        `json:"adjustmentPostingIds"`
	BatchID              string          `json:"batchId"`
	Reference            string          `json:"reference"`
	Source               string          `json:"source"`
	PaymentDate          string          `json:"paymentDate"`
	DOS                  string          `json:"dos"`
	InsuranceID          string          `json:"insuranceId"`
	PayerName            string          `json:"payerName"`
	PlanName             string          `json:"planName"`
	Provider             string          `json:"provider"`
	ProviderNPI          string          `json:"providerNpi"`
	CPT                  string          `json:"cpt"`
	Modifier             string          `json:"modifier"`
	POS                  string          `json:"pos"`
	UnitsX100            int64           `json:"unitsX100"`
	BilledCents          int64           `json:"billedCents"`
	ExpectedCents        *int64          `json:"expectedCents"`
	PayerAllowedCents    *int64          `json:"allowedCents"`
	AllowedDerived       bool            `json:"allowedDerived"`
	PaidCents            int64           `json:"paidCents"`
	DeductibleCents      int64           `json:"deductibleCents"`
	CopayCents           int64           `json:"copayCents"`
	CoinsuranceCents     int64           `json:"coinsuranceCents"`
	PatientRespCents     int64           `json:"patientRespCents"`
	AdjustmentCents      int64           `json:"adjustmentCents"`
	ExpectedAdjCents     *int64          `json:"expectedAdjustmentCents"`
	VarianceCents        *int64          `json:"varianceCents"`
	VarianceBP           *int64          `json:"varianceBp"`
	ShortageCents        int64           `json:"shortageCents"`
	Status               string          `json:"status"`
	Bundled              bool            `json:"bundled"`
	BundleID             string          `json:"bundleId"`
	BundleName           string          `json:"bundleName"`
	BundleGroup          string          `json:"bundleGroup"`
	BundleExpectedCents  *int64          `json:"bundleExpectedCents"`
	Note                 string          `json:"note"`
	RateID               string          `json:"rateId"`
	RateSnapshot         json.RawMessage `json:"rateSnapshot"`
	DenialReason         string          `json:"denialReason"`
	PostingNote          string          `json:"postingNote"`
	SupersededBy         string          `json:"supersededBy"`
	WorkStatus           *string         `json:"workStatus"`
	AssignedTo           string          `json:"assignedTo"`
	AssignedName         string          `json:"assignedName"`
	FollowUp             string          `json:"followUp"`
	AppealRef            string          `json:"appealRef"`
	WorkNote             string          `json:"workNote"`
	RecoveredCents       int64           `json:"recoveredCents"`
	RecoveredDate        string          `json:"recoveredDate"`
	WorkOpenedAt         string          `json:"workOpenedAt"`
	IsDemo               bool            `json:"isDemo"`
	CreatedBy            string          `json:"createdBy"`
	CreatedAt            time.Time       `json:"createdAt"`
	CalculatedAt         time.Time       `json:"calculatedAt"`
}

const varianceCols = `v.id, v.charge_id, v.patient_id, coalesce(pt.name,''), v.claim_id, v.posting_id, v.adjustment_posting_ids, v.batch_id,
	v.reference, v.source, coalesce(to_char(v.payment_date,'YYYY-MM-DD'),''), coalesce(to_char(v.dos,'YYYY-MM-DD'),''),
	v.insurance_id, v.payer_name, v.plan_name, v.provider, v.provider_npi, v.cpt, v.modifier, v.pos, v.units_x100, v.billed_cents,
	v.expected_cents, v.payer_allowed_cents, v.allowed_derived, v.paid_cents, v.deductible_cents, v.copay_cents, v.coinsurance_cents,
	v.patient_resp_cents, v.adjustment_cents, v.expected_adjustment_cents, v.variance_cents, v.variance_bp, v.shortage_cents,
	v.status, v.bundled, v.bundle_id, v.bundle_name, v.bundle_group, v.bundle_expected_cents, v.note, v.rate_id, v.rate_snapshot,
	v.denial_reason, v.posting_note, v.superseded_by, v.work_status, v.assigned_to, coalesce(au.name, au.email, ''),
	coalesce(to_char(v.follow_up,'YYYY-MM-DD'),''), v.appeal_ref, v.work_note, v.recovered_cents,
	coalesce(to_char(v.recovered_date,'YYYY-MM-DD'),''), coalesce(to_char(v.work_opened_at,'YYYY-MM-DD'),''), v.is_demo,
	v.created_by, v.created_at, v.calculated_at`

const varianceFrom = ` FROM claim_line_variances v LEFT JOIN patients pt ON pt.id = v.patient_id LEFT JOIN users au ON au.id = v.assigned_to`

func scanVariance(row pgx.Row) (varianceRow, error) {
	var v varianceRow
	var adj []byte
	err := row.Scan(&v.ID, &v.ChargeID, &v.PatientID, &v.PatientName, &v.ClaimID, &v.PostingID, &adj, &v.BatchID,
		&v.Reference, &v.Source, &v.PaymentDate, &v.DOS,
		&v.InsuranceID, &v.PayerName, &v.PlanName, &v.Provider, &v.ProviderNPI, &v.CPT, &v.Modifier, &v.POS, &v.UnitsX100, &v.BilledCents,
		&v.ExpectedCents, &v.PayerAllowedCents, &v.AllowedDerived, &v.PaidCents, &v.DeductibleCents, &v.CopayCents, &v.CoinsuranceCents,
		&v.PatientRespCents, &v.AdjustmentCents, &v.ExpectedAdjCents, &v.VarianceCents, &v.VarianceBP, &v.ShortageCents,
		&v.Status, &v.Bundled, &v.BundleID, &v.BundleName, &v.BundleGroup, &v.BundleExpectedCents, &v.Note, &v.RateID, &v.RateSnapshot,
		&v.DenialReason, &v.PostingNote, &v.SupersededBy, &v.WorkStatus, &v.AssignedTo, &v.AssignedName,
		&v.FollowUp, &v.AppealRef, &v.WorkNote, &v.RecoveredCents,
		&v.RecoveredDate, &v.WorkOpenedAt, &v.IsDemo,
		&v.CreatedBy, &v.CreatedAt, &v.CalculatedAt)
	_ = json.Unmarshal(adj, &v.AdjustmentPostingIDs)
	if v.AdjustmentPostingIDs == nil {
		v.AdjustmentPostingIDs = []string{}
	}
	return v, err
}

func queryVariances(ctx context.Context, q dbq, where string, args ...any) ([]varianceRow, error) {
	rows, err := q.Query(ctx, `SELECT `+varianceCols+varianceFrom+` WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []varianceRow
	for rows.Next() {
		v, err := scanVariance(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func rowMatchesPayer(v varianceRow, p payerInfo) bool {
	return payerKey(v.InsuranceID, v.PayerName) == payerKey(p.InsuranceID, p.Name)
}

func needsWork(status string, shortage int64) bool {
	return status == VarUnderpaid || status == VarOverpaid || shortage > 0
}

func addEvent(ctx context.Context, q dbq, varianceID, by, action, from, to, note string) error {
	_, err := q.Exec(ctx, `INSERT INTO claim_line_variance_events (variance_id, by_user, action, from_value, to_value, note)
		VALUES ($1,$2,$3,$4,$5,$6)`, varianceID, by, action, cleanText(from, 300), cleanText(to, 300), cleanText(note, 2000))
	return err
}

// ---------- calculation ----------

type computed struct {
	cc       chargeCtx
	payer    payerInfo
	prev     *varianceRow
	line     varianceLine
	outcome  lineOutcome
	siblings []siblingOutcome
	tol      tolerance
	group    string
	rates    []rateDef
	bundles  []bundleDef
}

type siblingOutcome struct {
	row     varianceRow
	outcome lineOutcome
}

func lineForCharge(cc chargeCtx, p payerInfo) varianceLine {
	return varianceLine{Key: cc.ID, DOS: cc.DOS, InsuranceID: p.InsuranceID, Plan: p.Plan, NPI: cc.NPI, POS: cc.POS, CPT: cc.CPT,
		Modifiers: cc.Modifiers, UnitsX100: cc.UnitsX100, BilledCents: cc.BilledCents}
}

// lineFromRow rebuilds the engine's input from a stored row: what this payer has paid on the line
// so far.
func lineFromRow(cc chargeCtx, p payerInfo, v varianceRow) varianceLine {
	l := lineForCharge(cc, p)
	l.Posted = true
	if !v.AllowedDerived && v.PayerAllowedCents != nil {
		a := *v.PayerAllowedCents
		l.AllowedCents = &a
	}
	l.PaidCents, l.DeductibleCents, l.CopayCents, l.CoinsCents = v.PaidCents, v.DeductibleCents, v.CopayCents, v.CoinsuranceCents
	l.AdjustmentCents = v.AdjustmentCents
	l.Denied = v.DenialReason != ""
	return l
}

// compute works out the check for one new payment on cc without writing anything. remit holds
// only this payment; earlier payments from the same payer are added from the stored row.
func (s *Server) compute(ctx context.Context, q dbq, cc chargeCtx, payer payerInfo, remit remitData) (*computed, error) {
	c := &computed{cc: cc, payer: payer, tol: loadTolerance(ctx, q), group: groupKey(cc, payer)}
	current, err := queryVariances(ctx, q, `v.charge_id = $1 AND v.superseded_by = ''`, cc.ID)
	if err != nil {
		return nil, err
	}
	for i := range current {
		if rowMatchesPayer(current[i], payer) {
			c.prev = &current[i]
		}
	}
	l := lineForCharge(cc, payer)
	l.Posted = true
	l.PaidCents, l.DeductibleCents, l.CopayCents, l.CoinsCents, l.AdjustmentCents = remit.PaidCents, remit.Ded, remit.Copay, remit.Coins, remit.Adj
	l.Denied = remit.Denied
	if remit.Allowed != nil {
		a := *remit.Allowed
		l.AllowedCents = &a
	}
	if p := c.prev; p != nil {
		l.PaidCents += p.PaidCents
		l.DeductibleCents += p.DeductibleCents
		l.CopayCents += p.CopayCents
		l.CoinsCents += p.CoinsuranceCents
		l.AdjustmentCents += p.AdjustmentCents
		if !p.AllowedDerived && p.PayerAllowedCents != nil {
			a := *p.PayerAllowedCents
			if l.AllowedCents != nil {
				a += *l.AllowedCents
			}
			l.AllowedCents = &a
		}
		// A later payment on a denied line means the payer reconsidered; the denial no longer holds
		// unless this payment says so itself.
		if !remit.Denied && l.PaidCents > 0 {
			l.Denied = false
		} else if remit.Denied {
			l.Denied = true
		} else {
			l.Denied = p.DenialReason != ""
		}
	}
	c.line = l
	lines := []varianceLine{l}
	sibRows := map[string]varianceRow{}
	sibs, err := q.Query(ctx, chargeCtxSQL+` WHERE c.patient_id = $1 AND c.id <> $2 AND lower(btrim(c.provider)) = lower(btrim($3))`, cc.PatientID, cc.ID, cc.Provider)
	if err != nil {
		return nil, err
	}
	var sibCharges []chargeCtx
	for sibs.Next() {
		sc, err := scanChargeCtx(sibs)
		if err != nil {
			sibs.Close()
			return nil, err
		}
		if sc.DOS == cc.DOS {
			sibCharges = append(sibCharges, sc)
		}
	}
	sibs.Close()
	if len(sibCharges) > 0 {
		ids := make([]string, len(sibCharges))
		for i, sc := range sibCharges {
			ids[i] = sc.ID
		}
		rows, err := queryVariances(ctx, q, `v.charge_id = ANY($1) AND v.superseded_by = ''`, ids)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if rowMatchesPayer(r, payer) {
				sibRows[r.ChargeID] = r
			}
		}
		for _, sc := range sibCharges {
			if r, ok := sibRows[sc.ID]; ok {
				lines = append(lines, lineFromRow(sc, payer, r))
			} else {
				lines = append(lines, lineForCharge(sc, payer))
			}
		}
	}
	if payer.InsuranceID != "" {
		if c.rates, err = loadRatesFor(ctx, q, []string{payer.InsuranceID}); err != nil {
			return nil, err
		}
		if c.bundles, err = loadBundlesFor(ctx, q, []string{payer.InsuranceID}); err != nil {
			return nil, err
		}
	}
	for _, o := range evaluateGroup(lines, c.rates, c.bundles, c.tol) {
		if o.Key == cc.ID {
			c.outcome = o
		} else if r, ok := sibRows[o.Key]; ok {
			c.siblings = append(c.siblings, siblingOutcome{r, o})
		}
	}
	if payer.InsuranceID == "" && c.outcome.Status == VarNoRate {
		c.outcome.Note = "No contracted rate found for this plan/CPT. The payer on this payment is not in the insurance master list."
	}
	return c, nil
}

func (c *computed) snapshot(o lineOutcome) []byte {
	m := map[string]any{"toleranceAmount": centsString(c.tol.Cents), "tolerancePercent": centsString(c.tol.BP),
		"payer": c.payer.Name, "plan": c.payer.Plan}
	if o.Rate != nil {
		m["rate"] = map[string]any{"id": o.Rate.ID, "summary": rateSummary(*o.Rate), "rateType": o.Rate.Type,
			"amount": centsString(o.Rate.AmountCents), "medicareAmount": centsString(o.Rate.MedicareCents),
			"percent": centsString(o.Rate.PercentBP), "unitBasis": o.Rate.UnitBasis, "planName": o.Rate.Plan,
			"modifier": o.Rate.Modifier, "pos": o.Rate.POS, "providerNpi": o.Rate.NPI,
			"effectiveStart": o.Rate.Start, "effectiveEnd": o.Rate.End}
	}
	if o.BundleID != "" {
		for _, b := range c.bundles {
			if b.ID == o.BundleID {
				m["bundle"] = map[string]any{"id": b.ID, "name": b.Name, "amount": centsString(b.AmountCents),
					"effectiveStart": b.Start, "effectiveEnd": b.End, "planName": b.Plan, "items": b.Items}
			}
		}
	}
	out, _ := json.Marshal(m)
	return out
}

// applyOutcome copies an engine result onto a row.
func applyOutcome(v *varianceRow, o lineOutcome, l varianceLine, group string) {
	allowed := o.AllowedCents
	v.PayerAllowedCents, v.AllowedDerived = &allowed, o.AllowedDerived
	v.PaidCents, v.DeductibleCents, v.CopayCents, v.CoinsuranceCents = l.PaidCents, l.DeductibleCents, l.CopayCents, l.CoinsCents
	v.PatientRespCents, v.AdjustmentCents = o.PatientRespCents, l.AdjustmentCents
	v.ExpectedCents, v.ExpectedAdjCents, v.VarianceCents, v.VarianceBP = o.ExpectedCents, o.ExpectedAdjCents, o.VarianceCents, o.VarianceBP
	v.ShortageCents, v.Status, v.Note = o.ShortageCents, o.Status, o.Note
	v.Bundled, v.BundleID, v.BundleName, v.BundleExpectedCents = o.Bundled, o.BundleID, o.BundleName, o.BundleExpectedCents
	v.BundleGroup = ""
	if o.Bundled {
		v.BundleGroup = group
	}
	v.RateID = ""
	if o.Rate != nil {
		v.RateID = o.Rate.ID
	}
}

func insertVariance(ctx context.Context, q dbq, v *varianceRow) error {
	adj, _ := json.Marshal(v.AdjustmentPostingIDs)
	var pay, follow, rec any
	if v.PaymentDate != "" {
		pay = v.PaymentDate
	}
	if v.FollowUp != "" {
		follow = v.FollowUp
	}
	if v.RecoveredDate != "" {
		rec = v.RecoveredDate
	}
	var dos any
	if d, ok := parseDateLoose(v.DOS); ok {
		dos = d
	}
	var opened any
	if v.WorkOpenedAt != "" {
		opened = v.WorkOpenedAt
	}
	_, err := q.Exec(ctx, `INSERT INTO claim_line_variances (id, charge_id, patient_id, claim_id, posting_id, adjustment_posting_ids,
		batch_id, reference, source, payment_date, dos, insurance_id, payer_name, plan_name, provider, provider_npi, cpt, modifier, pos,
		units_x100, billed_cents, expected_cents, payer_allowed_cents, allowed_derived, paid_cents, deductible_cents, copay_cents,
		coinsurance_cents, patient_resp_cents, adjustment_cents, expected_adjustment_cents, variance_cents, variance_bp, shortage_cents,
		status, bundled, bundle_id, bundle_name, bundle_group, bundle_expected_cents, note, rate_id, rate_snapshot, denial_reason,
		posting_note, work_status, assigned_to, follow_up, appeal_ref, work_note, recovered_cents, recovered_date, work_opened_at,
		is_demo, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::date,$11::date,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30,
		$31,$32,$33,$34,$35,$36,$37,$38,$39,$40,$41,$42,$43,$44,$45,$46,$47,$48::date,$49,$50,$51,$52::date,$53::timestamptz,$54,$55)`,
		v.ID, v.ChargeID, v.PatientID, v.ClaimID, v.PostingID, adj, v.BatchID, v.Reference, v.Source, pay, dos, v.InsuranceID, v.PayerName,
		v.PlanName, v.Provider, v.ProviderNPI, v.CPT, v.Modifier, v.POS, v.UnitsX100, v.BilledCents, v.ExpectedCents, v.PayerAllowedCents,
		v.AllowedDerived, v.PaidCents, v.DeductibleCents, v.CopayCents, v.CoinsuranceCents, v.PatientRespCents, v.AdjustmentCents,
		v.ExpectedAdjCents, v.VarianceCents, v.VarianceBP, v.ShortageCents, v.Status, v.Bundled, v.BundleID, v.BundleName, v.BundleGroup,
		v.BundleExpectedCents, v.Note, v.RateID, []byte(v.RateSnapshot), v.DenialReason, v.PostingNote, v.WorkStatus, v.AssignedTo, follow,
		v.AppealRef, v.WorkNote, v.RecoveredCents, rec, opened, v.IsDemo, v.CreatedBy)
	return err
}

// updateCalculated rewrites the calculated part of a row in place (recalculation, or a bundle
// re-evaluated when a sibling line was paid). Payment amounts and follow-up work are not touched.
func updateCalculated(ctx context.Context, q dbq, v varianceRow) error {
	_, err := q.Exec(ctx, `UPDATE claim_line_variances SET expected_cents=$2, payer_allowed_cents=$3, allowed_derived=$4,
		patient_resp_cents=$5, expected_adjustment_cents=$6, variance_cents=$7, variance_bp=$8, shortage_cents=$9, status=$10,
		bundled=$11, bundle_id=$12, bundle_name=$13, bundle_group=$14, bundle_expected_cents=$15, note=$16, rate_id=$17,
		rate_snapshot=$18, plan_name=$19, work_status=$20, work_opened_at=CASE WHEN $20::text IS NOT NULL AND work_opened_at IS NULL THEN now() ELSE work_opened_at END,
		calculated_at=now() WHERE id=$1`,
		v.ID, v.ExpectedCents, v.PayerAllowedCents, v.AllowedDerived, v.PatientRespCents, v.ExpectedAdjCents, v.VarianceCents, v.VarianceBP,
		v.ShortageCents, v.Status, v.Bundled, v.BundleID, v.BundleName, v.BundleGroup, v.BundleExpectedCents, v.Note, v.RateID,
		[]byte(v.RateSnapshot), v.PlanName, v.WorkStatus)
	return err
}

func describeOutcome(v varianceRow) string {
	s := statusLabels[v.Status]
	if v.VarianceCents != nil && *v.VarianceCents != 0 {
		s += " " + centsDollars(*v.VarianceCents)
	}
	if v.Bundled {
		s += " (bundle " + v.BundleName + ")"
	}
	return s
}

func strp(s string) *string { return &s }

// ---------- recording ----------

type recordLine struct {
	ChargeID     string `json:"chargeId"`
	PostingID    string `json:"postingId"`
	PayerName    string `json:"payerName"`   // only for a line with no payment posting (a $0 denial)
	PaymentDate  string `json:"paymentDate"` // likewise
	Reference    string `json:"reference"`   // likewise
	Allowed      any    `json:"allowed"`     // likewise
	Deductible   any    `json:"deductible"`  // likewise
	Copay        any    `json:"copay"`       // likewise
	Coinsurance  any    `json:"coinsurance"` // likewise
	Denied       bool   `json:"denied"`
	DenialReason string `json:"denialReason"`
	IgnoreReason string `json:"ignoreReason"` // the biller chose not to follow up a variance, and why
	Note         string `json:"note"`
}

type recordResult struct {
	ChargeID string       `json:"chargeId"`
	OK       bool         `json:"ok"`
	Error    string       `json:"error,omitempty"`
	Row      *varianceRow `json:"row,omitempty"`
	Existing bool         `json:"existing,omitempty"`
}

func isDemoPatient(id string) bool { return strings.HasPrefix(strings.ToUpper(id), "DEMO-") }

// recordOne stores the check for one payment, in its own transaction.
func (s *Server) recordOne(ctx context.Context, line recordLine, source, actor string) recordResult {
	res := recordResult{ChargeID: line.ChargeID}
	fail := func(msg string) recordResult { res.Error = msg; return res }
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fail("could not save the check")
	}
	defer tx.Rollback(ctx)
	cc, err := s.loadCharge(ctx, tx, line.ChargeID)
	if errors.Is(err, pgx.ErrNoRows) {
		return fail("that charge does not exist")
	} else if err != nil {
		return fail("could not read the charge")
	}
	// One visit at a time: sibling lines of a bundle are evaluated together, so two payments on
	// the same visit must not be checked at the same moment.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "clv|"+cc.PatientID+"|"+cc.DOS); err != nil {
		return fail("could not save the check")
	}
	var remit remitData
	if line.PostingID != "" {
		var existing varianceRow
		existing, err = scanVariance(tx.QueryRow(ctx, `SELECT `+varianceCols+varianceFrom+` WHERE v.charge_id = $1 AND v.posting_id = $2`, cc.ID, line.PostingID))
		if err == nil {
			res.OK, res.Row, res.Existing = true, &existing, true
			return res
		}
		if remit, err = remitFromPosting(cc, line.PostingID); err != nil {
			return fail(err.Error())
		}
		if line.Denied {
			remit.Denied = true
		}
		if line.DenialReason != "" {
			remit.DenialReason = cleanText(line.DenialReason, 300)
		}
	} else {
		// A line the payer paid nothing on has no payment posting. Only a denial or a zero
		// payment may be recorded this way, so no amount here can stand in for a stored one.
		remit = remitData{PostingID: "NOPAY-" + newUID(), PayerName: strings.TrimSpace(line.PayerName), Reference: cleanText(line.Reference, 80),
			Denied: line.Denied, DenialReason: cleanText(line.DenialReason, 300)}
		if remit.PayerName == "" {
			return fail("the payer is missing")
		}
		remit.Date, _ = parseDateLoose(line.PaymentDate)
		if remit.Date == "" {
			remit.Date = time.Now().Format("2006-01-02")
		}
		if a, ok := parseCents(line.Allowed); ok && line.Allowed != nil && line.Allowed != "" {
			remit.Allowed = &a
		}
		remit.Ded, _ = parseCents(line.Deductible)
		remit.Copay, _ = parseCents(line.Copay)
		remit.Coins, _ = parseCents(line.Coinsurance)
		if remit.Denied && remit.DenialReason == "" {
			remit.DenialReason = "Denied by payer"
		}
	}
	payer := s.resolvePayer(ctx, tx, cc, remit.PayerName, source == "era" || source == "backfill")
	// A payment from a manual check posting names its plan; that is the plan the check paid
	// under, even when the patient has more than one plan with this payer.
	payer = explicitPayer(ctx, tx, remit.InsuranceID, remit.PlanName, payer)
	c, err := s.compute(ctx, tx, cc, payer, remit)
	if err != nil {
		return fail("could not calculate the check")
	}
	v := varianceRow{ID: "CLV-" + newUID(), ChargeID: cc.ID, PatientID: cc.PatientID, ClaimID: cc.ClaimID, PostingID: remit.PostingID,
		AdjustmentPostingIDs: remit.AdjIDs, BatchID: cc.BatchID, Reference: remit.Reference, Source: source, PaymentDate: remit.Date,
		DOS: cc.DOS, InsuranceID: payer.InsuranceID, PayerName: firstText(payer.Name, remit.PayerName), PlanName: payer.Plan,
		Provider: cc.Provider, ProviderNPI: cc.NPI, CPT: cc.CPT, Modifier: strings.Join(cc.Modifiers, " "), POS: cc.POS,
		UnitsX100: cc.UnitsX100, BilledCents: cc.BilledCents, DenialReason: remit.DenialReason, PostingNote: cleanText(line.Note, 1000),
		IsDemo: isDemoPatient(cc.PatientID), CreatedBy: actor}
	if v.AdjustmentPostingIDs == nil {
		v.AdjustmentPostingIDs = []string{}
	}
	if !c.line.Denied {
		v.DenialReason = ""
	} else if v.DenialReason == "" && c.prev != nil {
		v.DenialReason = c.prev.DenialReason
	}
	applyOutcome(&v, c.outcome, c.line, c.group)
	v.RateSnapshot = c.snapshot(c.outcome)
	// Batch: the batch the payment was posted in, from its transaction, when there is one.
	_ = tx.QueryRow(ctx, `SELECT coalesce(batch_id,'') FROM transactions WHERE posting_id = $1 AND charge_id = $2 AND coalesce(batch_id,'') <> '' LIMIT 1`, remit.PostingID, cc.ID).Scan(&v.BatchID)

	var events [][3]string // action, from, to
	work := needsWork(v.Status, v.ShortageCents)
	if p := c.prev; p != nil {
		v.AssignedTo, v.FollowUp, v.AppealRef, v.WorkNote = p.AssignedTo, p.FollowUp, p.AppealRef, p.WorkNote
		v.RecoveredCents, v.RecoveredDate, v.WorkOpenedAt = p.RecoveredCents, p.RecoveredDate, p.WorkOpenedAt
		v.WorkStatus = p.WorkStatus
		if p.WorkStatus != nil {
			gained := v.PaidCents - p.PaidCents
			if gained > 0 && (p.Status == VarUnderpaid || p.ShortageCents > 0) {
				v.RecoveredCents += gained
				v.RecoveredDate = remit.Date
			}
			if !work && (*p.WorkStatus == WorkOpen || *p.WorkStatus == WorkAppealed) {
				if p.Status == VarOverpaid {
					v.WorkStatus = strp(WorkCorrected)
				} else {
					v.WorkStatus = strp(WorkRecovered)
				}
				events = append(events, [3]string{"work status", workStatusLabels[*p.WorkStatus], workStatusLabels[*v.WorkStatus] + " (resolved by a later payment)"})
			}
		}
		events = append(events, [3]string{"payment linked", describeOutcome(*p), describeOutcome(v)})
	}
	if v.WorkStatus == nil && work {
		if r := strings.TrimSpace(line.IgnoreReason); r != "" {
			v.WorkStatus, v.WorkNote = strp(WorkIgnored), cleanText(r, 2000)
			events = append(events, [3]string{"ignored", "", "Ignored with reason: " + v.WorkNote})
		} else {
			v.WorkStatus = strp(WorkOpen)
		}
		v.WorkOpenedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if err := insertVariance(ctx, tx, &v); err != nil {
		if strings.Contains(err.Error(), "duplicate key") {
			return fail("this payment was already checked")
		}
		log.Printf("contract variance: insert failed: %v", errors.Unwrap(err))
		return fail("could not save the check")
	}
	if p := c.prev; p != nil {
		if _, err := tx.Exec(ctx, `UPDATE claim_line_variances SET superseded_by = $2 WHERE id = $1`, p.ID, v.ID); err != nil {
			return fail("could not save the check")
		}
		// The follow-up history belongs to the claim line, so it moves to the current row.
		if _, err := tx.Exec(ctx, `UPDATE claim_line_variance_events SET variance_id = $2 WHERE variance_id = $1`, p.ID, v.ID); err != nil {
			return fail("could not save the check")
		}
	}
	_ = addEvent(ctx, tx, v.ID, actor, "checked", "", describeOutcome(v), fmt.Sprintf("Payment %s from %s, source %s.", centsDollars(c.line.PaidCents-prevPaid(c.prev)), v.PayerName, source))
	for _, e := range events {
		_ = addEvent(ctx, tx, v.ID, actor, e[0], e[1], e[2], "")
	}
	if err := s.reevaluateSiblings(ctx, tx, c, actor, "bundle re-evaluated"); err != nil {
		return fail("could not save the check")
	}
	if err := tx.Commit(ctx); err != nil {
		return fail("could not save the check")
	}
	saved, err := scanVariance(s.db.QueryRow(ctx, `SELECT `+varianceCols+varianceFrom+` WHERE v.id = $1`, v.ID))
	if err == nil {
		res.Row = &saved
	} else {
		res.Row = &v
	}
	res.OK = true
	return res
}

func prevPaid(p *varianceRow) int64 {
	if p == nil {
		return 0
	}
	return p.PaidCents
}

// reevaluateSiblings updates the other paid lines of the visit whose bundle outcome changed with
// this payment: a bundle that was waiting for this line, or one this line completes.
func (s *Server) reevaluateSiblings(ctx context.Context, q dbq, c *computed, actor, action string) error {
	for _, sib := range c.siblings {
		old := sib.row
		if !old.Bundled && !sib.outcome.Bundled {
			continue
		}
		v := old
		sc, err := s.loadCharge(ctx, q, old.ChargeID)
		if err != nil {
			return err
		}
		l := lineFromRow(sc, c.payer, old)
		applyOutcome(&v, sib.outcome, l, c.group)
		v.RateSnapshot = c.snapshot(sib.outcome)
		if v.Status == old.Status && eqp(v.ExpectedCents, old.ExpectedCents) && v.BundleID == old.BundleID && v.Note == old.Note {
			continue
		}
		if v.WorkStatus == nil && needsWork(v.Status, v.ShortageCents) {
			v.WorkStatus = strp(WorkOpen)
		}
		if err := updateCalculated(ctx, q, v); err != nil {
			return err
		}
		if err := addEvent(ctx, q, v.ID, actor, action, describeOutcome(old), describeOutcome(v), ""); err != nil {
			return err
		}
	}
	return nil
}

func eqp(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// POST /api/contract-variance/record
func (s *Server) handleVarianceRecord(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Source string       `json:"source"`
		Lines  []recordLine `json:"lines"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	if body.Source != "era" {
		body.Source = "manual"
	}
	if len(body.Lines) == 0 || len(body.Lines) > 2000 {
		writeErr(w, http.StatusUnprocessableEntity, "send between 1 and 2,000 lines")
		return
	}
	ctx := r.Context()
	u := userFrom(ctx)
	if !s.tabsFor(ctx, u.Role).has("billing") && !catalogRoles[u.Role] {
		writeErr(w, http.StatusForbidden, "only roles that post payments can record a payment check")
		return
	}
	actor := contractActor(u)
	results := make([]recordResult, 0, len(body.Lines))
	for _, l := range body.Lines {
		results = append(results, s.recordOne(ctx, l, body.Source, actor))
	}
	s.hub.broadcast("contractVariance")
	writeJSON(w, http.StatusOK, map[string]any{"results": results, "summary": summarizeResults(results)})
}

func summarizeResults(results []recordResult) map[string]any {
	counts := map[string]int{}
	var under, over, short int64
	failed := 0
	for _, r := range results {
		if !r.OK || r.Row == nil {
			failed++
			continue
		}
		counts[r.Row.Status]++
		if r.Row.Bundled {
			counts["BUNDLED"]++
		}
		if r.Row.VarianceCents != nil {
			if r.Row.Status == VarUnderpaid {
				under -= *r.Row.VarianceCents
			} else if r.Row.Status == VarOverpaid {
				over += *r.Row.VarianceCents
			}
		}
		short += r.Row.ShortageCents
	}
	return map[string]any{"counts": counts, "underpaymentCents": under, "overpaymentCents": over, "shortageCents": short,
		"failed": failed, "lines": len(results)}
}

// POST /api/contract-variance/preview - the check for a payment that has not been posted yet.
// Nothing is written.
func (s *Server) handleVariancePreview(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ChargeID    string `json:"chargeId"`
		PayerName   string `json:"payerName"`
		PaymentDate string `json:"paymentDate"`
		Paid        any    `json:"paid"`
		Allowed     any    `json:"allowed"`
		Deductible  any    `json:"deductible"`
		Copay       any    `json:"copay"`
		Coinsurance any    `json:"coinsurance"`
		Adjustment  any    `json:"adjustment"`
		Denied      bool   `json:"denied"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	ctx := r.Context()
	cc, err := s.loadCharge(ctx, s.db, body.ChargeID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "that charge does not exist")
		return
	}
	remit := remitData{PayerName: body.PayerName}
	var bad []string
	money := func(v any, label string) int64 {
		c, ok := parseCents(v)
		if !ok || c < 0 {
			bad = append(bad, label)
		}
		return c
	}
	remit.PaidCents = money(body.Paid, "paid")
	if s, isStr := body.Allowed.(string); body.Allowed != nil && !(isStr && strings.TrimSpace(s) == "") {
		a := money(body.Allowed, "allowed")
		if a != 0 || remit.PaidCents == 0 {
			remit.Allowed = &a
		}
	}
	remit.Ded, remit.Copay, remit.Coins = money(body.Deductible, "deductible"), money(body.Copay, "copay"), money(body.Coinsurance, "coinsurance")
	remit.Adj = money(body.Adjustment, "adjustment")
	remit.Denied = body.Denied
	if len(bad) > 0 {
		writeErr(w, http.StatusUnprocessableEntity, "these amounts are not valid: "+strings.Join(bad, ", "))
		return
	}
	payer := s.resolvePayer(ctx, s.db, cc, body.PayerName, false)
	c, err := s.compute(ctx, s.db, cc, payer, remit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not calculate the check")
		return
	}
	o := c.outcome
	out := map[string]any{
		"status": o.Status, "statusLabel": statusLabels[o.Status], "expectedCents": o.ExpectedCents, "allowedCents": o.AllowedCents,
		"allowedDerived": o.AllowedDerived, "paidCents": c.line.PaidCents, "patientRespCents": o.PatientRespCents,
		"adjustmentCents": c.line.AdjustmentCents, "expectedAdjustmentCents": o.ExpectedAdjCents, "varianceCents": o.VarianceCents,
		"varianceBp": o.VarianceBP, "shortageCents": o.ShortageCents, "bundled": o.Bundled, "bundleName": o.BundleName,
		"bundleExpectedCents": o.BundleExpectedCents, "note": o.Note, "payer": payer.Name, "plan": payer.Plan,
		"payerMatched": payer.InsuranceID != "", "billedCents": cc.BilledCents, "unitsX100": cc.UnitsX100, "cpt": cc.CPT,
		"modifier": strings.Join(cc.Modifiers, " "), "toleranceCents": c.tol.Cents, "toleranceBp": c.tol.BP,
		"needsFollowUp": needsWork(o.Status, o.ShortageCents),
	}
	if o.Rate != nil {
		out["rate"] = map[string]any{"summary": rateSummary(*o.Rate), "effectiveStart": o.Rate.Start, "effectiveEnd": o.Rate.End,
			"planName": o.Rate.Plan, "modifier": o.Rate.Modifier}
	}
	if p := c.prev; p != nil {
		out["prior"] = map[string]any{"paidCents": p.PaidCents, "allowedCents": p.PayerAllowedCents, "allowedDerived": p.AllowedDerived,
			"patientRespCents": p.PatientRespCents, "status": p.Status, "paymentDate": p.PaymentDate, "workStatus": p.WorkStatus}
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------- recalculation ----------

// recalcRows recalculates stored rows with today's rates and tolerance, group by group, and
// returns how many changed. Payment figures and follow-up work are kept.
func (s *Server) recalcRows(ctx context.Context, rows []varianceRow, actor, reason string) (checked, changed int, err error) {
	groups := map[string][]varianceRow{}
	var order []string
	for _, v := range rows {
		k := v.PatientID + "|" + v.DOS + "|" + normPlan(v.Provider) + "|" + payerKey(v.InsuranceID, v.PayerName)
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], v)
	}
	for _, k := range order {
		n, err := s.recalcGroup(ctx, groups[k][0], actor, reason)
		if err != nil {
			return checked, changed, err
		}
		checked += len(groups[k])
		changed += n
	}
	return checked, changed, nil
}

func (s *Server) recalcGroup(ctx context.Context, seed varianceRow, actor, reason string) (int, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "clv|"+seed.PatientID+"|"+seed.DOS); err != nil {
		return 0, err
	}
	// The whole visit, as it stands now, for this payer.
	charges, err := tx.Query(ctx, chargeCtxSQL+` WHERE c.patient_id = $1 AND lower(btrim(c.provider)) = lower(btrim($2))`, seed.PatientID, seed.Provider)
	if err != nil {
		return 0, err
	}
	byID := map[string]chargeCtx{}
	var ids []string
	for charges.Next() {
		cc, err := scanChargeCtx(charges)
		if err != nil {
			charges.Close()
			return 0, err
		}
		if cc.DOS == seed.DOS {
			byID[cc.ID] = cc
			ids = append(ids, cc.ID)
		}
	}
	charges.Close()
	payer := payerInfo{InsuranceID: seed.InsuranceID, Name: seed.PayerName, Plan: seed.PlanName}
	// The plan may have been corrected on the patient's policy since; re-resolve it from there.
	if cc, ok := byID[seed.ChargeID]; ok {
		if insID, plan, explicit := postingPlan(cc, seed.PostingID); explicit && insID == seed.InsuranceID {
			// The plan was named on the check posting (and corrected there if it was wrong).
			payer.Plan = cleanPlan(plan)
		} else if p := s.resolvePayer(ctx, tx, cc, seed.PayerName, true); p.InsuranceID == seed.InsuranceID {
			payer = p
		}
	}
	current, err := queryVariances(ctx, tx, `v.charge_id = ANY($1) AND v.superseded_by = ''`, ids)
	if err != nil {
		return 0, err
	}
	rowsByCharge := map[string]varianceRow{}
	for _, v := range current {
		if rowMatchesPayer(v, payer) {
			rowsByCharge[v.ChargeID] = v
		}
	}
	var lines []varianceLine
	sort.Strings(ids)
	for _, id := range ids {
		if v, ok := rowsByCharge[id]; ok {
			lines = append(lines, lineFromRow(byID[id], payer, v))
		} else {
			lines = append(lines, lineForCharge(byID[id], payer))
		}
	}
	c := &computed{payer: payer, tol: loadTolerance(ctx, tx), group: seed.PatientID + "|" + seed.DOS + "|" + normPlan(seed.Provider) + "|" + payerKey(payer.InsuranceID, payer.Name)}
	if payer.InsuranceID != "" {
		if c.rates, err = loadRatesFor(ctx, tx, []string{payer.InsuranceID}); err != nil {
			return 0, err
		}
		if c.bundles, err = loadBundlesFor(ctx, tx, []string{payer.InsuranceID}); err != nil {
			return 0, err
		}
	}
	changed := 0
	for _, o := range evaluateGroup(lines, c.rates, c.bundles, c.tol) {
		old, ok := rowsByCharge[o.Key]
		if !ok {
			continue
		}
		v := old
		l := lineFromRow(byID[o.Key], payer, old)
		applyOutcome(&v, o, l, c.group)
		v.PlanName = payer.Plan
		v.RateSnapshot = c.snapshot(o)
		if v.Status == old.Status && eqp(v.ExpectedCents, old.ExpectedCents) && eqp(v.VarianceCents, old.VarianceCents) &&
			v.BundleID == old.BundleID && v.ShortageCents == old.ShortageCents && v.PlanName == old.PlanName {
			continue
		}
		if v.WorkStatus == nil && needsWork(v.Status, v.ShortageCents) {
			v.WorkStatus = strp(WorkOpen)
		}
		if err := updateCalculated(ctx, tx, v); err != nil {
			return 0, err
		}
		if err := addEvent(ctx, tx, v.ID, actor, "recalculated", describeOutcome(old), describeOutcome(v), reason); err != nil {
			return 0, err
		}
		changed++
	}
	return changed, tx.Commit(ctx)
}

// POST /api/contract-variance/recalculate  {ids: [...]} or {filters..., includeMissing}
func (s *Server) handleVarianceRecalc(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IDs            []string          `json:"ids"`
		Filters        map[string]string `json:"filters"`
		IncludeMissing bool              `json:"includeMissing"`
		Reason         string            `json:"reason"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	ctx := r.Context()
	actor := contractActor(userFrom(ctx))
	reason := cleanText(body.Reason, 500)
	if reason == "" {
		writeErr(w, http.StatusUnprocessableEntity, "give a reason for the recalculation, for example the rate that was corrected")
		return
	}
	backfilled := 0
	var backfillErrors []string
	if body.IncludeMissing {
		f := parseVarianceFilters(body.Filters)
		if f.From == "" || f.To == "" {
			writeErr(w, http.StatusUnprocessableEntity, "choose a date-of-service range to check earlier payments")
			return
		}
		n, errs, err := s.backfill(ctx, f.From, f.To, actor)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "could not check earlier payments")
			return
		}
		backfilled, backfillErrors = n, errs
	}
	var rows []varianceRow
	var err error
	if len(body.IDs) > 0 {
		if len(body.IDs) > 5000 {
			writeErr(w, http.StatusUnprocessableEntity, "recalculate at most 5,000 lines at a time")
			return
		}
		rows, err = queryVariances(ctx, s.db, `v.id = ANY($1) AND v.superseded_by = ''`, body.IDs)
	} else {
		f := parseVarianceFilters(body.Filters)
		where, args := f.where(false)
		rows, err = queryVariances(ctx, s.db, where+` ORDER BY v.dos, v.patient_id LIMIT 5001`, args...)
		if err == nil && len(rows) > 5000 {
			writeErr(w, http.StatusUnprocessableEntity, "more than 5,000 lines match: narrow the filters")
			return
		}
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not load the lines to recalculate")
		return
	}
	checked, changed, err := s.recalcRows(ctx, rows, actor, reason)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "the recalculation stopped part way; lines already recalculated are saved")
		return
	}
	_ = s.contractAudit(ctx, s.db, "recalculation", "", "recalculated", actor, nil,
		map[string]any{"reason": reason, "checked": checked, "changed": changed, "backfilled": backfilled, "filters": body.Filters, "ids": len(body.IDs)})
	s.hub.broadcast("contractVariance")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "checked": checked, "changed": changed, "backfilled": backfilled, "backfillErrors": backfillErrors})
}

// backfill checks insurance payments posted before this feature existed (or from a screen that
// does not call /record), for charges with a date of service in the range.
func (s *Server) backfill(ctx context.Context, from, to, actor string) (int, []string, error) {
	rows, err := s.db.Query(ctx, `SELECT c.id, coalesce(c.postings,'[]'::jsonb) FROM charges c WHERE c.dos >= $1 AND c.dos <= $2 ORDER BY c.dos, c.id LIMIT 20000`, from, to)
	if err != nil {
		return 0, nil, err
	}
	type pending struct{ charge, posting string }
	var todo []pending
	for rows.Next() {
		var id string
		var raw []byte
		if rows.Scan(&id, &raw) != nil {
			continue
		}
		var ps []map[string]any
		_ = json.Unmarshal(raw, &ps)
		for _, p := range ps {
			// Payments applied from a credit balance are money moved between lines, not an EOB.
			if isInsurancePayment(p) && !strings.HasPrefix(pstr(p, "notes"), "Applied from") {
				todo = append(todo, pending{id, pstr(p, "id")})
			}
		}
	}
	rows.Close()
	done := 0
	var errs []string
	for _, t := range todo {
		var exists bool
		_ = s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM claim_line_variances WHERE charge_id = $1 AND posting_id = $2)`, t.charge, t.posting).Scan(&exists)
		if exists {
			continue
		}
		res := s.recordOne(ctx, recordLine{ChargeID: t.charge, PostingID: t.posting}, "backfill", actor)
		if res.OK {
			done++
		} else if len(errs) < 20 {
			errs = append(errs, fmt.Sprintf("charge %s: %s", t.charge, res.Error))
		}
	}
	return done, errs, nil
}
