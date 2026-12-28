package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Manual check / EOB posting (Billing > Post payments > Manual post): one insurance check, EFT or
// paper EOB entered once as a header, then posted line by line across as many patients as it
// pays. The header is saved as soon as it is created, so a biller can leave and resume it.
//
// The ledger is not duplicated. Every posted line writes the same ledger entries a manual payment
// always wrote (charges.postings, charges.paid / writeoff and a transactions row in the poster's
// open batch), tagged with the posting's id, check number, payer and plan, and the line row here
// points back at them. So the patient ledger, batches, reports and the contract check keep
// working as before; this file adds the check-level view, its totals and its audit trail.
//
// Rules, enforced here rather than only by the screen:
//   - Posted, remaining and the status are always computed from the stored lines, never taken
//     from the browser. Remaining = check total - paid on posted (non-reversed) lines.
//   - Balanced when remaining is 0, overposted when it is below 0. A posting closes only when
//     balanced, or, for an administrator or manager, with the unapplied amount and a reason. An
//     overposted posting cannot be closed. A closed posting is read-only until an administrator or
//     manager reopens it, with a reason.
//   - The same payer and check number twice is refused with the existing posting(s), unless an
//     administrator or manager overrides it with a reason. The same number from another payer is
//     allowed.
//   - Changing the total, check number or a date once lines exist needs a reason; posted lines are
//     never changed by a header edit (only the check number / date they display follows it).
//   - A line is never deleted: it is reversed, which leaves a Debit in the ledger. A line's amounts
//     or plan can be corrected with a reason while the posting is open; the ledger entry is
//     updated in place, the journal gets a correction row for the difference, and the old values
//     stay in the audit trail.
//   - Every change is one database transaction that locks the posting, then the charge, so two
//     billers posting the same check at once cannot lose an update.
//   - Nothing about a patient or an EOB is written to the server log.
//
// Who: any role with the Billing tab (or an administrator / manager) creates, posts and corrects
// open postings. Only SUPER_ADMIN and MANAGER (catalogRoles) reopen, close with an unapplied
// amount, or override a duplicate check.

//go:embed migrations/027_manual_postings.sql
var checkPostingSchemaSQL string

func (s *Server) ensureCheckPostingSchema(ctx context.Context) error {
	if _, err := s.db.Exec(ctx, checkPostingSchemaSQL); err != nil {
		return fmt.Errorf("manual check posting schema: %w", err)
	}
	return nil
}

// ---------- permissions ----------

func cpIsManager(u authedUser) bool { return catalogRoles[u.Role] }

func (s *Server) cpCanPost(ctx context.Context, u authedUser) bool {
	return catalogRoles[u.Role] || s.tabsFor(ctx, u.Role).has("billing")
}

func (s *Server) checkPostingAuth(next http.HandlerFunc) http.HandlerFunc {
	return s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		if !s.cpCanPost(r.Context(), userFrom(r.Context())) {
			writeErr(w, http.StatusForbidden, "only billing roles can open manual check postings")
			return
		}
		next(w, r)
	})
}

func cpActorName(u authedUser) string { return contractActor(u) }

// ---------- types ----------

type cpHeader struct {
	ID                      string     `json:"id"`
	RefNo                   int64      `json:"refNo"`
	Ref                     string     `json:"ref"`
	PayerInsuranceID        string     `json:"payerInsuranceId"`
	PayerName               string     `json:"payerName"`
	DefaultPlan             string     `json:"defaultPlan"`
	Method                  string     `json:"method"`
	CheckNumber             string     `json:"checkNumber"`
	CheckDate               string     `json:"checkDate"`
	PostingDate             string     `json:"postingDate"`
	TotalCents              int64      `json:"totalCents"`
	EOBReference            string     `json:"eobReference"`
	Notes                   string     `json:"notes"`
	Status                  string     `json:"status"`
	UnappliedCents          int64      `json:"unappliedCents"`
	UnappliedReason         string     `json:"unappliedReason"`
	DuplicateOverrideReason string     `json:"duplicateOverrideReason"`
	CreatedByName           string     `json:"createdByName"`
	CreatedAt               time.Time  `json:"createdAt"`
	UpdatedAt               time.Time  `json:"updatedAt"`
	ClosedByName            string     `json:"closedByName"`
	ClosedAt                *time.Time `json:"closedAt"`
	Version                 int        `json:"version"`
	PostedCents             int64      `json:"postedCents"`
	RemainingCents          int64      `json:"remainingCents"`
	LineCount               int        `json:"lineCount"`
	DisplayStatus           string     `json:"displayStatus"`
}

type cpLine struct {
	ID                  string     `json:"id"`
	PostingID           string     `json:"postingId"`
	PatientID           string     `json:"patientId"`
	PatientName         string     `json:"patientName"`
	ChargeID            string     `json:"chargeId"`
	ClaimID             string     `json:"claimId"`
	DOS                 string     `json:"dos"`
	CPT                 string     `json:"cpt"`
	BilledCents         int64      `json:"billedCents"`
	PolicyID            string     `json:"policyId"`
	InsuranceID         string     `json:"insuranceId"`
	PayerName           string     `json:"payerName"`
	PlanName            string     `json:"planName"`
	AllowedCents        *int64     `json:"allowedCents"`
	PaidCents           int64      `json:"paidCents"`
	DeductibleCents     int64      `json:"deductibleCents"`
	CopayCents          int64      `json:"copayCents"`
	CoinsuranceCents    int64      `json:"coinsuranceCents"`
	ContractualCents    int64      `json:"contractualCents"`
	OtherAdjCents       int64      `json:"otherAdjCents"`
	OtherAdjReason      string     `json:"otherAdjReason"`
	DenialCodes         string     `json:"denialCodes"`
	RemarkCodes         string     `json:"remarkCodes"`
	Notes               string     `json:"notes"`
	SumOverrideNote     string     `json:"sumOverrideNote"`
	Status              string     `json:"status"`
	LedgerPaymentID     string     `json:"ledgerPaymentId"`
	LedgerContractualID string     `json:"ledgerContractualId"`
	LedgerOtherAdjID    string     `json:"ledgerOtherAdjId"`
	LedgerReversalID    string     `json:"ledgerReversalId"`
	RemitID             string     `json:"remitId"`
	BatchID             string     `json:"batchId"`
	PostedByName        string     `json:"postedByName"`
	PostedAt            time.Time  `json:"postedAt"`
	UpdatedAt           time.Time  `json:"updatedAt"`
	ReversedByName      string     `json:"reversedByName"`
	ReversedAt          *time.Time `json:"reversedAt"`
	ReversedReason      string     `json:"reversedReason"`
	Version             int        `json:"version"`
}

// cpAmounts is what one EOB line says, in cents. Allowed is nil when the EOB gave none.
type cpAmounts struct {
	Allowed                                        *int64
	Paid, Ded, Copay, Coins, Contractual, OtherAdj int64
}

func (l cpLine) amounts() cpAmounts {
	return cpAmounts{Allowed: l.AllowedCents, Paid: l.PaidCents, Ded: l.DeductibleCents, Copay: l.CopayCents,
		Coins: l.CoinsuranceCents, Contractual: l.ContractualCents, OtherAdj: l.OtherAdjCents}
}

func (a cpAmounts) writeoffs() int64 { return a.Contractual + a.OtherAdj }

func (a cpAmounts) equal(b cpAmounts) bool {
	return eqp(a.Allowed, b.Allowed) && a.Paid == b.Paid && a.Ded == b.Ded && a.Copay == b.Copay && a.Coins == b.Coins &&
		a.Contractual == b.Contractual && a.OtherAdj == b.OtherAdj
}

func (a cpAmounts) asMap() map[string]any {
	m := map[string]any{"paid": centsString(a.Paid), "deductible": centsString(a.Ded), "copay": centsString(a.Copay),
		"coinsurance": centsString(a.Coins), "contractual": centsString(a.Contractual), "otherAdjustment": centsString(a.OtherAdj)}
	if a.Allowed != nil {
		m["allowed"] = centsString(*a.Allowed)
	} else {
		m["allowed"] = ""
	}
	return m
}

// ---------- rules (pure, unit tested) ----------

const (
	cpStatusOpen       = "open"
	cpStatusBalanced   = "balanced"
	cpStatusOverposted = "overposted"
	cpStatusClosed     = "closed"
)

func cpRef(n int64) string { return fmt.Sprintf("MP-%06d", n) }

// cpDisplayStatus is the status shown for a posting: Closed, or for an open one Balanced when
// nothing remains, Overposted when more was posted than the check total, otherwise Open.
func cpDisplayStatus(status string, total, posted int64) string {
	if status == cpStatusClosed {
		return cpStatusClosed
	}
	switch {
	case posted > total:
		return cpStatusOverposted
	case posted == total:
		return cpStatusBalanced
	}
	return cpStatusOpen
}

// cpCloseDecision says whether a posting may be closed now. An empty code means yes.
func cpCloseDecision(total, posted int64, unapplied, manager bool, reason string) (code, msg string) {
	remaining := total - posted
	switch {
	case remaining < 0:
		return "overposted", fmt.Sprintf("This posting is overposted by %s: the payments posted are more than the check total. Correct the check total or reverse a line before closing.", centsDollars(-remaining))
	case remaining == 0:
		return "", ""
	case !unapplied:
		return "remaining", fmt.Sprintf("%s of this check is not applied yet. Continue posting, correct the check total, or close it with the unapplied amount.", centsDollars(remaining))
	case !manager:
		return "forbidden", "Only an administrator or manager can close a posting with an unapplied amount."
	case strings.TrimSpace(reason) == "":
		return "reason", "Give a reason for closing with an unapplied amount."
	}
	return "", ""
}

// cpHeaderReasonRequired: once any line has been posted, changing the check total, the check
// number or a date needs a reason. The EOB reference, notes and default plan never do.
func cpHeaderReasonRequired(lines int, old, nu cpHeader) bool {
	if lines == 0 {
		return false
	}
	return old.TotalCents != nu.TotalCents || !strings.EqualFold(old.CheckNumber, nu.CheckNumber) ||
		old.CheckDate != nu.CheckDate || old.PostingDate != nu.PostingDate
}

// cpValidateAmounts returns what makes an EOB line impossible to post.
func cpValidateAmounts(a cpAmounts, otherAdjReason, denialCodes string) []string {
	var errs []string
	if a.Paid < 0 {
		errs = append(errs, "The paid amount cannot be negative. To take back a payment, reverse the line.")
	}
	if a.Allowed != nil && *a.Allowed < 0 {
		errs = append(errs, "The allowed amount cannot be negative.")
	}
	for _, f := range []struct {
		v    int64
		name string
	}{{a.Ded, "deductible"}, {a.Copay, "copay"}, {a.Coins, "coinsurance"}, {a.Contractual, "contractual adjustment"}, {a.OtherAdj, "other adjustment"}} {
		if f.v < 0 {
			errs = append(errs, "The "+f.name+" cannot be negative.")
		}
	}
	if a.OtherAdj > 0 && strings.TrimSpace(otherAdjReason) == "" {
		errs = append(errs, "Give a reason for the other adjustment.")
	}
	if a.Paid == 0 && a.Ded == 0 && a.Copay == 0 && a.Coins == 0 && a.writeoffs() == 0 && strings.TrimSpace(denialCodes) == "" &&
		(a.Allowed == nil || *a.Allowed == 0) {
		errs = append(errs, "Enter a paid amount, patient responsibility, an adjustment or a denial code.")
	}
	return errs
}

// cpSumMismatch: paid plus patient responsibility should equal the allowed amount the EOB gives.
func cpSumMismatch(a cpAmounts) bool {
	return a.Allowed != nil && a.Paid+a.Ded+a.Copay+a.Coins != *a.Allowed
}

// cpAdjustmentLimit is the most that may be written off on a line: what is left of its balance
// once this payment is applied. A payment may overpay a line (it is money received); a write-off
// may not take the balance below zero.
func cpAdjustmentLimit(balance, paid int64) int64 {
	if r := balance - paid; r > 0 {
		return r
	}
	return 0
}

type cpWarning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func cpUnconfirmed(ws []cpWarning, confirm []string) []cpWarning {
	ok := map[string]bool{}
	for _, c := range confirm {
		ok[c] = true
	}
	var out []cpWarning
	for _, w := range ws {
		if !ok[w.Code] {
			out = append(out, w)
		}
	}
	return out
}

// cpPlanSubtotal is one row of the "by plan" subtotals.
type cpPlanSubtotal struct {
	InsuranceID      string `json:"insuranceId"`
	PayerName        string `json:"payerName"`
	PlanName         string `json:"planName"`
	Lines            int    `json:"lines"`
	PaidCents        int64  `json:"paidCents"`
	AllowedCents     int64  `json:"allowedCents"`
	PatientRespCents int64  `json:"patientRespCents"`
	AdjustmentCents  int64  `json:"adjustmentCents"`
}

type cpTotals struct {
	Lines            int   `json:"lines"`
	PaidCents        int64 `json:"paidCents"`
	AllowedCents     int64 `json:"allowedCents"`
	DeductibleCents  int64 `json:"deductibleCents"`
	CopayCents       int64 `json:"copayCents"`
	CoinsuranceCents int64 `json:"coinsuranceCents"`
	ContractualCents int64 `json:"contractualCents"`
	OtherAdjCents    int64 `json:"otherAdjCents"`
	ReversedLines    int   `json:"reversedLines"`
}

// cpSubtotals groups the posted (non-reversed) lines by payer and plan, each line under its own
// plan, and totals them. Reversed lines are counted but add nothing.
func cpSubtotals(lines []cpLine) ([]cpPlanSubtotal, cpTotals) {
	var t cpTotals
	idx := map[string]int{}
	var out []cpPlanSubtotal
	for _, l := range lines {
		if l.Status != "posted" {
			t.ReversedLines++
			continue
		}
		t.Lines++
		t.PaidCents += l.PaidCents
		if l.AllowedCents != nil {
			t.AllowedCents += *l.AllowedCents
		}
		t.DeductibleCents += l.DeductibleCents
		t.CopayCents += l.CopayCents
		t.CoinsuranceCents += l.CoinsuranceCents
		t.ContractualCents += l.ContractualCents
		t.OtherAdjCents += l.OtherAdjCents
		k := payerKey(l.InsuranceID, l.PayerName) + "|" + normPlan(l.PlanName)
		i, ok := idx[k]
		if !ok {
			i = len(out)
			idx[k] = i
			out = append(out, cpPlanSubtotal{InsuranceID: l.InsuranceID, PayerName: l.PayerName, PlanName: l.PlanName})
		}
		g := &out[i]
		g.Lines++
		g.PaidCents += l.PaidCents
		if l.AllowedCents != nil {
			g.AllowedCents += *l.AllowedCents
		}
		g.PatientRespCents += l.DeductibleCents + l.CopayCents + l.CoinsuranceCents
		g.AdjustmentCents += l.ContractualCents + l.OtherAdjCents
	}
	sort.SliceStable(out, func(a, b int) bool {
		if out[a].PayerName != out[b].PayerName {
			return out[a].PayerName < out[b].PayerName
		}
		return out[a].PlanName < out[b].PlanName
	})
	return out, t
}

// payerPlanLabel is how a line's insurance is shown: "UnitedHealthcare — UHC Medicare".
func payerPlanLabel(payer, plan string) string {
	payer, plan = strings.TrimSpace(payer), strings.TrimSpace(plan)
	if plan == "" || strings.EqualFold(plan, payer) {
		return payer
	}
	if payer == "" {
		return plan
	}
	return payer + " — " + plan
}

// ---------- loading ----------

const cpHeaderCols = `p.id, p.ref_no, p.payer_insurance_id, p.payer_name, p.default_plan, p.method, p.check_number,
	coalesce(to_char(p.check_date,'YYYY-MM-DD'),''), to_char(p.posting_date,'YYYY-MM-DD'), p.total_cents, p.eob_reference,
	p.notes, p.status, p.unapplied_cents, p.unapplied_reason, p.duplicate_override_reason, p.created_by_name, p.created_at,
	p.updated_at, p.closed_by_name, p.closed_at, p.version, t.posted, t.n`

const cpHeaderFrom = ` FROM payment_postings p LEFT JOIN LATERAL (SELECT coalesce(sum(l.paid_cents),0)::bigint AS posted,
	count(*)::int AS n FROM payment_posting_lines l WHERE l.posting_id = p.id AND l.status = 'posted') t ON true`

func scanCPHeader(row pgx.Row) (cpHeader, error) {
	var h cpHeader
	err := row.Scan(&h.ID, &h.RefNo, &h.PayerInsuranceID, &h.PayerName, &h.DefaultPlan, &h.Method, &h.CheckNumber,
		&h.CheckDate, &h.PostingDate, &h.TotalCents, &h.EOBReference, &h.Notes, &h.Status, &h.UnappliedCents,
		&h.UnappliedReason, &h.DuplicateOverrideReason, &h.CreatedByName, &h.CreatedAt, &h.UpdatedAt, &h.ClosedByName,
		&h.ClosedAt, &h.Version, &h.PostedCents, &h.LineCount)
	h.Ref = cpRef(h.RefNo)
	h.RemainingCents = h.TotalCents - h.PostedCents
	h.DisplayStatus = cpDisplayStatus(h.Status, h.TotalCents, h.PostedCents)
	return h, err
}

func loadCPHeader(ctx context.Context, q dbq, id string) (cpHeader, error) {
	return scanCPHeader(q.QueryRow(ctx, `SELECT `+cpHeaderCols+cpHeaderFrom+` WHERE p.id = $1`, id))
}

// lockCPHeader takes the posting's row lock for the rest of the transaction, then reads it with
// its totals as they stand under that lock.
func lockCPHeader(ctx context.Context, tx pgx.Tx, id string) (cpHeader, error) {
	var x string
	if err := tx.QueryRow(ctx, `SELECT id FROM payment_postings WHERE id = $1 FOR UPDATE`, id).Scan(&x); err != nil {
		return cpHeader{}, err
	}
	return loadCPHeader(ctx, tx, id)
}

const cpLineCols = `l.id, l.posting_id, l.patient_id, coalesce(pt.name,''), l.charge_id, l.claim_id, l.dos, l.cpt, l.billed_cents,
	l.policy_id, l.insurance_id, l.payer_name, l.plan_name, l.allowed_cents, l.paid_cents, l.deductible_cents, l.copay_cents,
	l.coinsurance_cents, l.contractual_cents, l.other_adj_cents, l.other_adj_reason, l.denial_codes, l.remark_codes, l.notes,
	l.sum_override_note, l.status, l.ledger_payment_id, l.ledger_contractual_id, l.ledger_other_adj_id, l.ledger_reversal_id,
	l.remit_id, l.batch_id, l.posted_by_name, l.posted_at, l.updated_at, l.reversed_by_name, l.reversed_at, l.reversed_reason,
	l.version`

const cpLineFrom = ` FROM payment_posting_lines l LEFT JOIN patients pt ON pt.id = l.patient_id`

func scanCPLine(row pgx.Row) (cpLine, error) {
	var l cpLine
	err := row.Scan(&l.ID, &l.PostingID, &l.PatientID, &l.PatientName, &l.ChargeID, &l.ClaimID, &l.DOS, &l.CPT, &l.BilledCents,
		&l.PolicyID, &l.InsuranceID, &l.PayerName, &l.PlanName, &l.AllowedCents, &l.PaidCents, &l.DeductibleCents, &l.CopayCents,
		&l.CoinsuranceCents, &l.ContractualCents, &l.OtherAdjCents, &l.OtherAdjReason, &l.DenialCodes, &l.RemarkCodes, &l.Notes,
		&l.SumOverrideNote, &l.Status, &l.LedgerPaymentID, &l.LedgerContractualID, &l.LedgerOtherAdjID, &l.LedgerReversalID,
		&l.RemitID, &l.BatchID, &l.PostedByName, &l.PostedAt, &l.UpdatedAt, &l.ReversedByName, &l.ReversedAt, &l.ReversedReason,
		&l.Version)
	return l, err
}

func loadCPLines(ctx context.Context, q dbq, postingID string) ([]cpLine, error) {
	rows, err := q.Query(ctx, `SELECT `+cpLineCols+cpLineFrom+` WHERE l.posting_id = $1 ORDER BY l.posted_at, l.id`, postingID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []cpLine{}
	for rows.Next() {
		l, err := scanCPLine(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// ---------- audit ----------

type cpAuditEntry struct {
	PostingID, LineID, Event                                     string
	PatientID, PayerName, PlanName, CheckNumber, ClaimID, Reason string
	Amount                                                       *int64
	Old, New                                                     any
}

// cpAudit appends one entry to the posting's own history and mirrors it into the app-wide audit
// log (which feeds each patient's Audit History tab). Both are inside the caller's transaction,
// so an action and its record are stored together or not at all.
func cpAudit(ctx context.Context, q dbq, u authedUser, e cpAuditEntry) error {
	enc := func(v any) []byte {
		if v == nil {
			return nil
		}
		b, _ := json.Marshal(v)
		return b
	}
	var patientName string
	if e.PatientID != "" {
		_ = q.QueryRow(ctx, `SELECT name FROM patients WHERE id = $1`, e.PatientID).Scan(&patientName)
	}
	if _, err := q.Exec(ctx, `INSERT INTO payment_posting_audit (posting_id, line_id, event, actor_id, actor_name, patient_id,
		patient_name, payer_name, plan_name, check_number, claim_id, amount_cents, old_values, new_values, reason)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`,
		e.PostingID, e.LineID, e.Event, u.UID, cpActorName(u), e.PatientID, patientName, e.PayerName, e.PlanName,
		e.CheckNumber, e.ClaimID, e.Amount, enc(e.Old), enc(e.New), cleanText(e.Reason, 2000)); err != nil {
		return err
	}
	desc := func(v any) any {
		if v == nil {
			return nil
		}
		b, _ := json.Marshal(v)
		return cleanText(string(b), 2000)
	}
	summary := fmt.Sprintf("Check #%s · %s", e.CheckNumber, payerPlanLabel(e.PayerName, e.PlanName))
	if e.Amount != nil {
		summary += " · " + centsDollars(*e.Amount)
	}
	if e.Reason != "" {
		summary += " · Reason: " + cleanText(e.Reason, 500)
	}
	newV := desc(e.New)
	if newV == nil {
		newV = summary
	} else {
		newV = summary + " · " + newV.(string)
	}
	var pid any
	if e.PatientID != "" {
		pid = e.PatientID
	}
	_, err := q.Exec(ctx, `INSERT INTO audit_logs (id, patient_id, "user", action, entity_type, entity_id, old_values, new_values, timestamp)
		VALUES ($1,$2,$3,$4,'checkPosting',$5,$6,$7,$8)`,
		"AUD"+newUID(), pid, cpActorName(u), "Check posting: "+e.Event, e.PostingID, desc(e.Old), newV,
		time.Now().UTC().Format("2006-01-02T15:04:05.000Z"))
	return err
}

// ---------- request helpers ----------

func cpDecode(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "the request could not be read")
		return false
	}
	return true
}

func cpMoney(v any, field string, errs *[]string) int64 {
	c, ok := parseCents(v)
	if !ok {
		*errs = append(*errs, "The "+field+" is not a valid amount.")
	}
	return c
}

func cpOptMoney(v any, field string, errs *[]string) *int64 {
	if v == nil {
		return nil
	}
	if s, ok := v.(string); ok && strings.TrimSpace(s) == "" {
		return nil
	}
	c := cpMoney(v, field, errs)
	return &c
}

func cpDate(s, field string, required bool, errs *[]string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		if required {
			*errs = append(*errs, "The "+field+" is required.")
		}
		return ""
	}
	d, ok := parseDateLoose(s)
	if !ok {
		*errs = append(*errs, "The "+field+" is not a valid date.")
	}
	return d
}

func cpFail(w http.ResponseWriter, status int, body map[string]any) { writeJSON(w, status, body) }

func (s *Server) cpInternal(w http.ResponseWriter, what string, err error) {
	// The error text from the database can quote values; only the operation is logged.
	log.Printf("check posting: %s failed (%T)", what, err)
	writeErr(w, http.StatusInternalServerError, "could not "+what)
}

func cpMethod(m string) string {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case "eft":
		return "eft"
	case "era":
		return "era"
	case "other":
		return "other"
	}
	return "check"
}

// cpDuplicates lists other postings from the same payer with the same check number.
func cpDuplicates(ctx context.Context, q dbq, payerID, checkNo, exceptID string) ([]cpHeader, error) {
	rows, err := q.Query(ctx, `SELECT `+cpHeaderCols+cpHeaderFrom+`
		WHERE p.payer_insurance_id = $1 AND lower(btrim(p.check_number)) = lower(btrim($2)) AND p.id <> $3
		ORDER BY p.created_at`, payerID, checkNo, exceptID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []cpHeader{}
	for rows.Next() {
		h, err := scanCPHeader(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

func (s *Server) cpDetail(ctx context.Context, id string) (map[string]any, error) {
	h, err := loadCPHeader(ctx, s.db, id)
	if err != nil {
		return nil, err
	}
	lines, err := loadCPLines(ctx, s.db, id)
	if err != nil {
		return nil, err
	}
	subs, totals := cpSubtotals(lines)
	audit, err := s.queryCPAudit(ctx, cpAuditFilter{PostingID: id}, 500)
	if err != nil {
		return nil, err
	}
	if subs == nil {
		subs = []cpPlanSubtotal{}
	}
	return map[string]any{"posting": h, "lines": lines, "subtotals": subs, "totals": totals, "audit": audit}, nil
}

// ---------- list / create / detail ----------

// GET /api/check-postings
func (s *Server) handleCPList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	where := []string{"true"}
	var args []any
	arg := func(v any) string { args = append(args, v); return "$" + strconv.Itoa(len(args)) }
	if t := strings.TrimSpace(q.Get("q")); t != "" {
		p := arg("%" + likeEscape(strings.ToLower(t)) + "%")
		where = append(where, `(lower(p.check_number) LIKE `+p+` OR lower(p.payer_name) LIKE `+p+` OR lower(p.eob_reference) LIKE `+p+
			` OR lower('mp-' || lpad(p.ref_no::text, 6, '0')) LIKE `+p+`)`)
	}
	if v := strings.TrimSpace(q.Get("check")); v != "" {
		where = append(where, `lower(p.check_number) LIKE `+arg(likeEscape(strings.ToLower(v))+"%"))
	}
	if v := strings.TrimSpace(q.Get("payerId")); v != "" {
		where = append(where, `p.payer_insurance_id = `+arg(v))
	}
	switch q.Get("status") {
	case "open":
		where = append(where, `p.status = 'open'`)
	case "closed":
		where = append(where, `p.status = 'closed'`)
	case "balanced":
		where = append(where, `p.status = 'open' AND t.posted = p.total_cents`)
	case "overposted":
		where = append(where, `p.status = 'open' AND t.posted > p.total_cents`)
	case "unapplied":
		where = append(where, `p.status = 'open' AND t.posted < p.total_cents`)
	}
	switch q.Get("remaining") {
	case "nonzero":
		where = append(where, `p.total_cents <> t.posted`)
	case "zero":
		where = append(where, `p.total_cents = t.posted`)
	}
	if d, ok := parseDateLoose(q.Get("from")); ok {
		where = append(where, `p.posting_date >= `+arg(d)+`::date`)
	}
	if d, ok := parseDateLoose(q.Get("to")); ok {
		where = append(where, `p.posting_date <= `+arg(d)+`::date`)
	}
	rows, err := s.db.Query(r.Context(), `SELECT `+cpHeaderCols+cpHeaderFrom+` WHERE `+strings.Join(where, " AND ")+`
		ORDER BY (p.status = 'open') DESC, p.posting_date DESC, p.ref_no DESC LIMIT 300`, args...)
	if err != nil {
		s.cpInternal(w, "list postings", err)
		return
	}
	defer rows.Close()
	out := []cpHeader{}
	for rows.Next() {
		h, err := scanCPHeader(rows)
		if err != nil {
			s.cpInternal(w, "list postings", err)
			return
		}
		out = append(out, h)
	}
	writeJSON(w, http.StatusOK, map[string]any{"postings": out})
}

func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

type cpHeaderInput struct {
	PayerInsuranceID        *string `json:"payerInsuranceId"`
	DefaultPlan             *string `json:"defaultPlan"`
	Method                  *string `json:"method"`
	CheckNumber             *string `json:"checkNumber"`
	CheckDate               *string `json:"checkDate"`
	PostingDate             *string `json:"postingDate"`
	Total                   any     `json:"total"`
	EOBReference            *string `json:"eobReference"`
	Notes                   *string `json:"notes"`
	DuplicateOverrideReason string  `json:"duplicateOverrideReason"`
	Reason                  string  `json:"reason"`
	ConfirmOverposted       bool    `json:"confirmOverposted"`
	Version                 int     `json:"version"`
}

func strv(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// POST /api/check-postings
func (s *Server) handleCPCreate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := userFrom(ctx)
	var in cpHeaderInput
	if !cpDecode(w, r, &in) {
		return
	}
	var errs []string
	h := cpHeader{Method: cpMethod(strv(in.Method)), CheckNumber: cleanText(strv(in.CheckNumber), 40),
		DefaultPlan: cleanPlan(strv(in.DefaultPlan)), EOBReference: cleanText(strv(in.EOBReference), 80), Notes: cleanText(strv(in.Notes), 2000)}
	if h.CheckNumber == "" {
		errs = append(errs, "The check / EFT number is required.")
	}
	h.CheckDate = cpDate(strv(in.CheckDate), "check date", false, &errs)
	h.PostingDate = cpDate(strv(in.PostingDate), "posting date", false, &errs)
	if h.PostingDate == "" {
		h.PostingDate = time.Now().Format("2006-01-02")
	}
	if in.Total == nil {
		errs = append(errs, "The check total is required.")
	}
	h.TotalCents = cpMoney(in.Total, "check total", &errs)
	if h.TotalCents < 0 {
		errs = append(errs, "The check total cannot be negative.")
	}
	payerID := strings.TrimSpace(strv(in.PayerInsuranceID))
	if payerID == "" {
		errs = append(errs, "Choose the payer from the insurance list.")
	} else if err := s.db.QueryRow(ctx, `SELECT name FROM insurance WHERE id = $1`, payerID).Scan(&h.PayerName); err != nil {
		errs = append(errs, "That payer is not in the insurance list.")
	}
	h.PayerInsuranceID = payerID
	if len(errs) > 0 {
		writeErr(w, http.StatusBadRequest, strings.Join(errs, " "))
		return
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		s.cpInternal(w, "create the posting", err)
		return
	}
	defer tx.Rollback(ctx)
	// Two billers entering the same check at the same moment: serialize on payer + number so the
	// duplicate check below sees the other one.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "cp|"+payerID+"|"+strings.ToLower(h.CheckNumber)); err != nil {
		s.cpInternal(w, "create the posting", err)
		return
	}
	dups, err := cpDuplicates(ctx, tx, payerID, h.CheckNumber, "")
	if err != nil {
		s.cpInternal(w, "create the posting", err)
		return
	}
	override := strings.TrimSpace(in.DuplicateOverrideReason)
	if len(dups) > 0 {
		if override == "" {
			cpFail(w, http.StatusConflict, map[string]any{"code": "duplicate", "duplicates": dups,
				"error": fmt.Sprintf("%s check #%s is already entered. Open the existing posting to continue it.", h.PayerName, h.CheckNumber)})
			return
		}
		if !cpIsManager(u) {
			writeErr(w, http.StatusForbidden, "Only an administrator or manager can enter the same payer and check number twice.")
			return
		}
	}
	h.ID = "MP" + newUID()
	if err := tx.QueryRow(ctx, `INSERT INTO payment_postings (id, payer_insurance_id, payer_name, default_plan, method, check_number,
		check_date, posting_date, total_cents, eob_reference, notes, duplicate_override_reason, created_by, created_by_name)
		VALUES ($1,$2,$3,$4,$5,$6,NULLIF($7,'')::date,$8::date,$9,$10,$11,$12,$13,$14) RETURNING ref_no`,
		h.ID, h.PayerInsuranceID, h.PayerName, h.DefaultPlan, h.Method, h.CheckNumber, h.CheckDate, h.PostingDate, h.TotalCents,
		h.EOBReference, h.Notes, cleanText(override, 1000), u.UID, cpActorName(u)).Scan(&h.RefNo); err != nil {
		s.cpInternal(w, "create the posting", err)
		return
	}
	total := h.TotalCents
	if err := cpAudit(ctx, tx, u, cpAuditEntry{PostingID: h.ID, Event: "created", PayerName: h.PayerName, PlanName: h.DefaultPlan,
		CheckNumber: h.CheckNumber, Amount: &total, New: map[string]any{"ref": cpRef(h.RefNo), "method": h.Method,
			"checkDate": h.CheckDate, "postingDate": h.PostingDate, "total": centsString(h.TotalCents), "eobReference": h.EOBReference}}); err != nil {
		s.cpInternal(w, "create the posting", err)
		return
	}
	if len(dups) > 0 {
		ids := make([]string, len(dups))
		for i, d := range dups {
			ids[i] = d.Ref
		}
		if err := cpAudit(ctx, tx, u, cpAuditEntry{PostingID: h.ID, Event: "duplicate override", PayerName: h.PayerName,
			CheckNumber: h.CheckNumber, Reason: override, New: map[string]any{"existingPostings": ids}}); err != nil {
			s.cpInternal(w, "create the posting", err)
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		s.cpInternal(w, "create the posting", err)
		return
	}
	s.changed("auditLogs")
	s.cpRespondDetail(w, r, h.ID, http.StatusCreated, nil)
}

func (s *Server) cpRespondDetail(w http.ResponseWriter, r *http.Request, id string, status int, extra map[string]any) {
	d, err := s.cpDetail(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		writeErr(w, http.StatusNotFound, "that posting does not exist")
		return
	} else if err != nil {
		s.cpInternal(w, "read the posting", err)
		return
	}
	for k, v := range extra {
		d[k] = v
	}
	writeJSON(w, status, d)
}

// GET /api/check-postings/{id}
func (s *Server) handleCPGet(w http.ResponseWriter, r *http.Request) {
	s.cpRespondDetail(w, r, r.PathValue("id"), http.StatusOK, nil)
}

// GET /api/check-postings/duplicates?payerInsuranceId=&checkNumber=
// Asked by the Add Posting form while the biller types, so the warning shows before saving.
func (s *Server) handleCPDuplicates(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	payer, num := strings.TrimSpace(q.Get("payerInsuranceId")), strings.TrimSpace(q.Get("checkNumber"))
	if payer == "" || num == "" {
		writeJSON(w, http.StatusOK, map[string]any{"duplicates": []cpHeader{}, "otherPayers": 0})
		return
	}
	dups, err := cpDuplicates(r.Context(), s.db, payer, num, strings.TrimSpace(q.Get("except")))
	if err != nil {
		s.cpInternal(w, "check for duplicates", err)
		return
	}
	var others int
	_ = s.db.QueryRow(r.Context(), `SELECT count(*) FROM payment_postings WHERE payer_insurance_id <> $1
		AND lower(btrim(check_number)) = lower(btrim($2))`, payer, num).Scan(&others)
	writeJSON(w, http.StatusOK, map[string]any{"duplicates": dups, "otherPayers": others})
}

// ---------- header edit ----------

// PATCH /api/check-postings/{id}
func (s *Server) handleCPPatch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := userFrom(ctx)
	id := r.PathValue("id")
	var in cpHeaderInput
	if !cpDecode(w, r, &in) {
		return
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		s.cpInternal(w, "save the posting", err)
		return
	}
	defer tx.Rollback(ctx)
	old, err := lockCPHeader(ctx, tx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		writeErr(w, http.StatusNotFound, "that posting does not exist")
		return
	} else if err != nil {
		s.cpInternal(w, "save the posting", err)
		return
	}
	if old.Status == cpStatusClosed {
		writeErr(w, http.StatusConflict, "This posting is closed. An administrator or manager must reopen it before it can be changed.")
		return
	}
	if in.Version > 0 && in.Version != old.Version {
		cpFail(w, http.StatusConflict, map[string]any{"code": "stale", "error": "Someone else changed this posting since you opened it. Reload it and make your change again."})
		return
	}
	if in.PayerInsuranceID != nil && strings.TrimSpace(*in.PayerInsuranceID) != old.PayerInsuranceID {
		writeErr(w, http.StatusBadRequest, "The payer of a posting cannot be changed. Reverse its lines and enter the check under the right payer.")
		return
	}
	var errs []string
	nu := old
	if in.CheckNumber != nil {
		nu.CheckNumber = cleanText(*in.CheckNumber, 40)
		if nu.CheckNumber == "" {
			errs = append(errs, "The check / EFT number is required.")
		}
	}
	if in.CheckDate != nil {
		nu.CheckDate = cpDate(*in.CheckDate, "check date", false, &errs)
	}
	if in.PostingDate != nil {
		nu.PostingDate = cpDate(*in.PostingDate, "posting date", true, &errs)
	}
	if in.Total != nil {
		nu.TotalCents = cpMoney(in.Total, "check total", &errs)
		if nu.TotalCents < 0 {
			errs = append(errs, "The check total cannot be negative.")
		}
	}
	if in.EOBReference != nil {
		nu.EOBReference = cleanText(*in.EOBReference, 80)
	}
	if in.Notes != nil {
		nu.Notes = cleanText(*in.Notes, 2000)
	}
	if in.DefaultPlan != nil {
		nu.DefaultPlan = cleanPlan(*in.DefaultPlan)
	}
	if in.Method != nil {
		nu.Method = cpMethod(*in.Method)
	}
	if len(errs) > 0 {
		writeErr(w, http.StatusBadRequest, strings.Join(errs, " "))
		return
	}
	var allLines int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM payment_posting_lines WHERE posting_id = $1`, id).Scan(&allLines); err != nil {
		s.cpInternal(w, "save the posting", err)
		return
	}
	reason := strings.TrimSpace(in.Reason)
	if cpHeaderReasonRequired(allLines, old, nu) && reason == "" {
		cpFail(w, http.StatusBadRequest, map[string]any{"code": "reason", "error": "Lines are already posted on this check. Give a reason for changing its total, number or dates."})
		return
	}
	if nu.TotalCents-old.PostedCents < 0 && nu.TotalCents != old.TotalCents {
		if !in.ConfirmOverposted {
			cpFail(w, http.StatusConflict, map[string]any{"code": "overposted", "remainingCents": nu.TotalCents - old.PostedCents,
				"error": fmt.Sprintf("With a total of %s this check would be overposted by %s. It can be saved, but it cannot be closed until it balances.",
					centsDollars(nu.TotalCents), centsDollars(old.PostedCents-nu.TotalCents))})
			return
		}
		if reason == "" {
			writeErr(w, http.StatusBadRequest, "Give a reason for saving an overposted check total.")
			return
		}
	}
	numberChanged := !strings.EqualFold(strings.TrimSpace(old.CheckNumber), strings.TrimSpace(nu.CheckNumber))
	if numberChanged {
		dups, err := cpDuplicates(ctx, tx, old.PayerInsuranceID, nu.CheckNumber, id)
		if err != nil {
			s.cpInternal(w, "save the posting", err)
			return
		}
		if len(dups) > 0 {
			if strings.TrimSpace(in.DuplicateOverrideReason) == "" {
				cpFail(w, http.StatusConflict, map[string]any{"code": "duplicate", "duplicates": dups,
					"error": fmt.Sprintf("%s check #%s is already entered as another posting.", old.PayerName, nu.CheckNumber)})
				return
			}
			if !cpIsManager(u) {
				writeErr(w, http.StatusForbidden, "Only an administrator or manager can enter the same payer and check number twice.")
				return
			}
		}
	}
	type change struct{ event, field, from, to string }
	var changes []change
	add := func(event, field, from, to string) {
		if from != to {
			changes = append(changes, change{event, field, from, to})
		}
	}
	add("total edited", "total", centsString(old.TotalCents), centsString(nu.TotalCents))
	add("check number edited", "checkNumber", old.CheckNumber, nu.CheckNumber)
	add("check date edited", "checkDate", old.CheckDate, nu.CheckDate)
	add("posting date edited", "postingDate", old.PostingDate, nu.PostingDate)
	add("header edited", "eobReference", old.EOBReference, nu.EOBReference)
	add("header edited", "notes", old.Notes, nu.Notes)
	add("header edited", "defaultPlan", old.DefaultPlan, nu.DefaultPlan)
	add("header edited", "method", old.Method, nu.Method)
	if len(changes) == 0 {
		writeErr(w, http.StatusBadRequest, "Nothing was changed.")
		return
	}
	if _, err := tx.Exec(ctx, `UPDATE payment_postings SET check_number=$2, check_date=NULLIF($3,'')::date, posting_date=$4::date,
		total_cents=$5, eob_reference=$6, notes=$7, default_plan=$8, method=$9,
		duplicate_override_reason = CASE WHEN $10 <> '' THEN $10 ELSE duplicate_override_reason END,
		version = version + 1, updated_at = now() WHERE id = $1`,
		id, nu.CheckNumber, nu.CheckDate, nu.PostingDate, nu.TotalCents, nu.EOBReference, nu.Notes, nu.DefaultPlan, nu.Method,
		cleanText(in.DuplicateOverrideReason, 1000)); err != nil {
		s.cpInternal(w, "save the posting", err)
		return
	}
	// The check number and date shown on each posted line follow the header; the amounts do not.
	ledgerTouched := false
	if numberChanged || old.CheckDate != nu.CheckDate {
		if ledgerTouched, err = s.cpPropagateCheck(ctx, tx, id, old.CheckNumber, nu.CheckNumber, nu.CheckDate); err != nil {
			s.cpInternal(w, "save the posting", err)
			return
		}
	}
	for _, c := range changes {
		var amt *int64
		if c.field == "total" {
			t := nu.TotalCents
			amt = &t
		}
		if err := cpAudit(ctx, tx, u, cpAuditEntry{PostingID: id, Event: c.event, PayerName: old.PayerName, PlanName: nu.DefaultPlan,
			CheckNumber: nu.CheckNumber, Amount: amt, Reason: reason,
			Old: map[string]string{c.field: c.from}, New: map[string]string{c.field: c.to}}); err != nil {
			s.cpInternal(w, "save the posting", err)
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		s.cpInternal(w, "save the posting", err)
		return
	}
	s.changed("auditLogs")
	if ledgerTouched {
		s.changed("charges")
		s.changed("transactions")
	}
	s.cpRespondDetail(w, r, id, http.StatusOK, nil)
}

// cpPropagateCheck rewrites the check number and check date shown on the ledger entries of every
// line of a posting, and the reference on their journal rows and payment checks.
func (s *Server) cpPropagateCheck(ctx context.Context, tx pgx.Tx, postingID, oldNo, newNo, checkDate string) (bool, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT charge_id FROM payment_posting_lines WHERE posting_id = $1 ORDER BY charge_id`, postingID)
	if err != nil {
		return false, err
	}
	var chargeIDs []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			rows.Close()
			return false, err
		}
		chargeIDs = append(chargeIDs, c)
	}
	rows.Close()
	touched := false
	for _, cid := range chargeIDs {
		ch, err := cpLockCharge(ctx, tx, cid)
		if err != nil {
			return false, err
		}
		var ids []string
		for _, p := range ch.Postings {
			if pstr(p, "checkPostingId") != postingID {
				continue
			}
			ids = append(ids, pstr(p, "id"))
			if pstr(p, "reference") == "" || pstr(p, "reference") == oldNo {
				p["reference"] = newNo
			}
			p["checkNumber"] = newNo
			if checkDate != "" {
				p["checkDate"] = checkDate
			} else {
				delete(p, "checkDate")
			}
		}
		if len(ids) == 0 {
			continue
		}
		if err := cpSavePostings(ctx, tx, cid, ch.Postings); err != nil {
			return false, err
		}
		if _, err := tx.Exec(ctx, `UPDATE transactions SET reference = $1 WHERE charge_id = $2 AND posting_id = ANY($3) AND reference = $4`,
			newNo, cid, ids, oldNo); err != nil {
			return false, err
		}
		if _, err := tx.Exec(ctx, `UPDATE claim_line_variances SET reference = $1 WHERE charge_id = $2 AND posting_id = ANY($3)`,
			newNo, cid, ids); err != nil {
			return false, err
		}
		touched = true
	}
	return touched, nil
}

// ---------- close / reopen ----------

// POST /api/check-postings/{id}/close   {unapplied, reason}
func (s *Server) handleCPClose(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := userFrom(ctx)
	id := r.PathValue("id")
	var in struct {
		Unapplied bool   `json:"unapplied"`
		Reason    string `json:"reason"`
	}
	if !cpDecode(w, r, &in) {
		return
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		s.cpInternal(w, "close the posting", err)
		return
	}
	defer tx.Rollback(ctx)
	h, err := lockCPHeader(ctx, tx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		writeErr(w, http.StatusNotFound, "that posting does not exist")
		return
	} else if err != nil {
		s.cpInternal(w, "close the posting", err)
		return
	}
	if h.Status == cpStatusClosed {
		writeErr(w, http.StatusConflict, "This posting is already closed.")
		return
	}
	code, msg := cpCloseDecision(h.TotalCents, h.PostedCents, in.Unapplied, cpIsManager(u), in.Reason)
	if code != "" {
		status := http.StatusConflict
		if code == "forbidden" {
			status = http.StatusForbidden
		} else if code == "reason" {
			status = http.StatusBadRequest
		}
		cpFail(w, status, map[string]any{"code": code, "error": msg, "remainingCents": h.RemainingCents})
		return
	}
	unapplied := h.RemainingCents
	event, reason := "closed", ""
	if unapplied > 0 {
		event, reason = "closed with unapplied amount", strings.TrimSpace(in.Reason)
	}
	if _, err := tx.Exec(ctx, `UPDATE payment_postings SET status='closed', unapplied_cents=$2, unapplied_reason=$3, closed_by_name=$4,
		closed_at=now(), version=version+1, updated_at=now() WHERE id=$1`, id, unapplied, cleanText(reason, 1000), cpActorName(u)); err != nil {
		s.cpInternal(w, "close the posting", err)
		return
	}
	amt := unapplied
	if err := cpAudit(ctx, tx, u, cpAuditEntry{PostingID: id, Event: event, PayerName: h.PayerName, PlanName: h.DefaultPlan,
		CheckNumber: h.CheckNumber, Amount: &amt, Reason: reason,
		Old: map[string]any{"status": h.DisplayStatus},
		New: map[string]any{"status": "closed", "posted": centsString(h.PostedCents), "total": centsString(h.TotalCents), "unapplied": centsString(unapplied)}}); err != nil {
		s.cpInternal(w, "close the posting", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.cpInternal(w, "close the posting", err)
		return
	}
	s.changed("auditLogs")
	s.cpRespondDetail(w, r, id, http.StatusOK, nil)
}

// POST /api/check-postings/{id}/reopen   {reason}
func (s *Server) handleCPReopen(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := userFrom(ctx)
	id := r.PathValue("id")
	if !cpIsManager(u) {
		writeErr(w, http.StatusForbidden, "Only an administrator or manager can reopen a closed posting.")
		return
	}
	var in struct {
		Reason string `json:"reason"`
	}
	if !cpDecode(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Reason) == "" {
		writeErr(w, http.StatusBadRequest, "Give a reason for reopening this posting.")
		return
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		s.cpInternal(w, "reopen the posting", err)
		return
	}
	defer tx.Rollback(ctx)
	h, err := lockCPHeader(ctx, tx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		writeErr(w, http.StatusNotFound, "that posting does not exist")
		return
	} else if err != nil {
		s.cpInternal(w, "reopen the posting", err)
		return
	}
	if h.Status != cpStatusClosed {
		writeErr(w, http.StatusConflict, "This posting is not closed.")
		return
	}
	if _, err := tx.Exec(ctx, `UPDATE payment_postings SET status='open', unapplied_cents=0, unapplied_reason='', closed_by_name='',
		closed_at=NULL, version=version+1, updated_at=now() WHERE id=$1`, id); err != nil {
		s.cpInternal(w, "reopen the posting", err)
		return
	}
	if err := cpAudit(ctx, tx, u, cpAuditEntry{PostingID: id, Event: "reopened", PayerName: h.PayerName, PlanName: h.DefaultPlan,
		CheckNumber: h.CheckNumber, Reason: in.Reason,
		Old: map[string]any{"status": "closed", "closedBy": h.ClosedByName, "unapplied": centsString(h.UnappliedCents), "unappliedReason": h.UnappliedReason},
		New: map[string]any{"status": "open"}}); err != nil {
		s.cpInternal(w, "reopen the posting", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.cpInternal(w, "reopen the posting", err)
		return
	}
	s.changed("auditLogs")
	s.cpRespondDetail(w, r, id, http.StatusOK, nil)
}

// ---------- audit search ----------

type cpAuditRow struct {
	ID          int64           `json:"id"`
	PostingID   string          `json:"postingId"`
	PostingRef  string          `json:"postingRef"`
	LineID      string          `json:"lineId"`
	Event       string          `json:"event"`
	ActorName   string          `json:"actorName"`
	At          time.Time       `json:"at"`
	PatientID   string          `json:"patientId"`
	PatientName string          `json:"patientName"`
	PayerName   string          `json:"payerName"`
	PlanName    string          `json:"planName"`
	CheckNumber string          `json:"checkNumber"`
	ClaimID     string          `json:"claimId"`
	AmountCents *int64          `json:"amountCents"`
	OldValues   json.RawMessage `json:"oldValues"`
	NewValues   json.RawMessage `json:"newValues"`
	Reason      string          `json:"reason"`
}

type cpAuditFilter struct {
	PostingID, Check, Insurance, Plan, Patient, User, Event, From, To string
}

func (s *Server) queryCPAudit(ctx context.Context, f cpAuditFilter, limit int) ([]cpAuditRow, error) {
	where := []string{"true"}
	var args []any
	arg := func(v any) string { args = append(args, v); return "$" + strconv.Itoa(len(args)) }
	like := func(v string) string { return "%" + likeEscape(strings.ToLower(strings.TrimSpace(v))) + "%" }
	if f.PostingID != "" {
		where = append(where, `a.posting_id = `+arg(f.PostingID))
	}
	if v := strings.TrimSpace(f.Check); v != "" {
		where = append(where, `lower(a.check_number) LIKE `+arg(likeEscape(strings.ToLower(v))+"%"))
	}
	if v := strings.TrimSpace(f.Insurance); v != "" {
		p := arg(like(v))
		where = append(where, `(lower(a.payer_name) LIKE `+p+` OR lower(a.plan_name) LIKE `+p+
			` OR lower(a.payer_name || ' — ' || a.plan_name) LIKE `+p+`)`)
	}
	if v := strings.TrimSpace(f.Plan); v != "" {
		where = append(where, `lower(a.plan_name) LIKE `+arg(like(v)))
	}
	if v := strings.TrimSpace(f.Patient); v != "" {
		p := arg(like(v))
		where = append(where, `(lower(a.patient_id) LIKE `+p+` OR lower(a.patient_name) LIKE `+p+`)`)
	}
	if v := strings.TrimSpace(f.User); v != "" {
		where = append(where, `lower(a.actor_name) LIKE `+arg(like(v)))
	}
	if v := strings.TrimSpace(f.Event); v != "" {
		where = append(where, `a.event = `+arg(v))
	}
	if d, ok := parseDateLoose(f.From); ok {
		where = append(where, `a.at >= `+arg(d)+`::date`)
	}
	if d, ok := parseDateLoose(f.To); ok {
		where = append(where, `a.at < (`+arg(d)+`::date + 1)`)
	}
	rows, err := s.db.Query(ctx, `SELECT a.id, a.posting_id, coalesce(p.ref_no, 0), a.line_id, a.event, a.actor_name, a.at, a.patient_id,
		a.patient_name, a.payer_name, a.plan_name, a.check_number, a.claim_id, a.amount_cents, a.old_values, a.new_values, a.reason
		FROM payment_posting_audit a LEFT JOIN payment_postings p ON p.id = a.posting_id
		WHERE `+strings.Join(where, " AND ")+` ORDER BY a.at DESC, a.id DESC LIMIT `+strconv.Itoa(limit), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []cpAuditRow{}
	for rows.Next() {
		var a cpAuditRow
		var ref int64
		var oldV, newV []byte
		if err := rows.Scan(&a.ID, &a.PostingID, &ref, &a.LineID, &a.Event, &a.ActorName, &a.At, &a.PatientID, &a.PatientName,
			&a.PayerName, &a.PlanName, &a.CheckNumber, &a.ClaimID, &a.AmountCents, &oldV, &newV, &a.Reason); err != nil {
			return nil, err
		}
		if ref > 0 {
			a.PostingRef = cpRef(ref)
		}
		if len(oldV) > 0 {
			a.OldValues = oldV
		}
		if len(newV) > 0 {
			a.NewValues = newV
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// GET /api/check-postings/audit?check=&insurance=&plan=&patient=&user=&from=&to=&posting=
func (s *Server) handleCPAudit(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := cpAuditFilter{PostingID: q.Get("posting"), Check: q.Get("check"), Insurance: q.Get("insurance"), Plan: q.Get("plan"),
		Patient: q.Get("patient"), User: q.Get("user"), Event: q.Get("event"), From: q.Get("from"), To: q.Get("to")}
	rows, err := s.queryCPAudit(r.Context(), f, 1000)
	if err != nil {
		s.cpInternal(w, "read the audit trail", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"audit": rows})
}

// ---------- patient search ----------

type cpPatientHit struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	DOB          string `json:"dob"`
	BalanceCents int64  `json:"balanceCents"`
	OpenLines    int    `json:"openLines"`
	Primary      string `json:"primaryInsurance"`
	MatchedClaim string `json:"matchedClaim"`
}

// cpDOB reads a date of birth typed as 2001-02-03, 2/3/2001 or 02/03/2001. Unlike the import
// date parser it accepts any year a living patient can have.
func cpDOB(s string) (string, bool) {
	s = strings.TrimSpace(s)
	for _, layout := range []string{"2006-01-02", "1/2/2006", "01/02/2006", "1-2-2006", "01-02-2006"} {
		if t, err := time.Parse(layout, s); err == nil && t.Year() >= 1880 && t.Year() <= 2200 {
			return t.Format("2006-01-02"), true
		}
	}
	return "", false
}

// GET /api/check-postings/patient-search?q=
// Account number (prefix), partial name (every word), date of birth or claim number. At most 25
// patients, with their balance and primary insurance, for the autocomplete.
func (s *Server) handleCPPatientSearch(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.URL.Query().Get("q"))
	if len([]rune(raw)) < 2 {
		writeJSON(w, http.StatusOK, map[string]any{"patients": []cpPatientHit{}})
		return
	}
	if len(raw) > 80 {
		raw = raw[:80]
	}
	low := strings.ToLower(raw)
	prefix := likeEscape(low) + "%"
	var conds []string
	args := []any{prefix}
	conds = append(conds, `lower(p.id) LIKE $1`, `p.id IN (SELECT cl.patient_id FROM claims cl WHERE lower(cl.id) LIKE $1)`)
	var words []string
	for _, f := range strings.Fields(low) {
		words = append(words, "%"+likeEscape(f)+"%")
	}
	if len(words) > 0 {
		args = append(args, words)
		conds = append(conds, `lower(p.name) LIKE ALL($2::text[])`)
	}
	if d, ok := cpDOB(raw); ok {
		args = append(args, d)
		conds = append(conds, `p.dob = $`+strconv.Itoa(len(args)))
	}
	rows, err := s.db.Query(r.Context(), `SELECT p.id, p.name, p.dob,
		coalesce((SELECT sum(c.charge - c.paid - c.writeoff - c.credits) FROM charges c WHERE c.patient_id = p.id), 0)::text,
		(SELECT count(*) FROM charges c WHERE c.patient_id = p.id AND c.charge - c.paid - c.writeoff - c.credits > 0.004)::int,
		coalesce((SELECT ip.insurance_company || CASE WHEN ip.plan_name <> '' THEN ' — ' || ip.plan_name ELSE '' END
			FROM insurance_policies ip WHERE ip.patient_id = p.id AND ip.status = 'Active'
			ORDER BY (ip.priority = 'Primary') DESC, ip.id LIMIT 1), ''),
		coalesce((SELECT cl.id FROM claims cl WHERE cl.patient_id = p.id AND lower(cl.id) LIKE $1 ORDER BY cl.id LIMIT 1), '')
		FROM patients p WHERE `+strings.Join(conds, " OR ")+`
		ORDER BY (lower(p.id) LIKE $1) DESC, p.name LIMIT 25`, args...)
	if err != nil {
		s.cpInternal(w, "search patients", err)
		return
	}
	defer rows.Close()
	out := []cpPatientHit{}
	for rows.Next() {
		var h cpPatientHit
		var bal string
		if err := rows.Scan(&h.ID, &h.Name, &h.DOB, &bal, &h.OpenLines, &h.Primary, &h.MatchedClaim); err != nil {
			s.cpInternal(w, "search patients", err)
			return
		}
		h.BalanceCents, _ = parseCents(bal)
		out = append(out, h)
	}
	writeJSON(w, http.StatusOK, map[string]any{"patients": out})
}
