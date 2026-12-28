package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Posting, correcting and reversing one line of a manual check posting. See manual_posting.go for
// the rules. Each handler is one transaction: the posting is locked first, then the charge, so
// the check's totals and the line's balance are read and written under the same locks.

// ---------- the charge, as a line posting needs it ----------

type cpCharge struct {
	ID, PatientID, DOS, CPT, ChargeInsID string
	ChargeC, PaidC, WriteoffC, CreditsC  int64
	Postings                             []map[string]any
}

func (c cpCharge) balance() int64 { return c.ChargeC - c.PaidC - c.WriteoffC - c.CreditsC }

func cpLockCharge(ctx context.Context, tx pgx.Tx, id string) (cpCharge, error) {
	var c cpCharge
	var charge, paid, wo, cr string
	var postings []byte
	err := tx.QueryRow(ctx, `SELECT id, coalesce(patient_id,''), dos, cpt, coalesce(charge_insurance_id,''), charge::text, paid::text,
		writeoff::text, credits::text, postings FROM charges WHERE id = $1 FOR UPDATE`, id).
		Scan(&c.ID, &c.PatientID, &c.DOS, &c.CPT, &c.ChargeInsID, &charge, &paid, &wo, &cr, &postings)
	if err != nil {
		return c, err
	}
	c.ChargeC, _ = parseCents(charge)
	c.PaidC, _ = parseCents(paid)
	c.WriteoffC, _ = parseCents(wo)
	c.CreditsC, _ = parseCents(cr)
	if err := json.Unmarshal(postings, &c.Postings); err != nil {
		return c, err
	}
	if c.Postings == nil {
		c.Postings = []map[string]any{}
	}
	return c, nil
}

func cpSavePostings(ctx context.Context, tx pgx.Tx, chargeID string, postings []map[string]any) error {
	b, err := json.Marshal(postings)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE charges SET postings = $2 WHERE id = $1`, chargeID, b)
	return err
}

func cpFindPosting(postings []map[string]any, id string) map[string]any {
	if id == "" {
		return nil
	}
	for _, p := range postings {
		if pstr(p, "id") == id {
			return p
		}
	}
	return nil
}

// cpDollars is how the ledger stores an amount: a JSON number of dollars, as the browser writes it.
func cpDollars(c int64) float64 { return math.Round(float64(c)) / 100 }

func cpOpenBatch(ctx context.Context, q dbq, userID string) string {
	var id string
	_ = q.QueryRow(ctx, `SELECT id FROM batches WHERE user_id = $1 AND status = 'OPEN' ORDER BY opened_at DESC NULLS LAST LIMIT 1`, userID).Scan(&id)
	return id
}

func cpTxn(ctx context.Context, q dbq, chargeID, patientID, typ string, cents int64, date, source, ref, postingID, batchID, by string) error {
	if cents == 0 {
		return nil
	}
	_, err := q.Exec(ctx, `INSERT INTO transactions (id, charge_id, patient_id, type, amount, date, source, reference, posting_id,
		batch_id, posted_by, posted_at) VALUES ($1,$2,$3,$4,$5::numeric,$6,$7,$8,$9,$10,$11,$12)`,
		"TXN"+newUID(), chargeID, patientID, typ, centsString(cents), date, cleanText(source, 200), ref, postingID, batchID, by,
		time.Now().UTC().Format("2006-01-02T15:04:05.000Z"))
	return err
}

// ---------- the plan a line is paid under ----------

type cpPlan struct{ PolicyID, InsuranceID, PayerName, PlanName string }

type cpUserError struct{ msg string }

func (e cpUserError) Error() string { return e.msg }

// cpResolvePlan works out the payer and plan of a line: the patient's policy when one is chosen
// (its plan, under its payer), or a payer from the insurance list with a plan name, or else the
// posting's own payer and default plan.
func cpResolvePlan(ctx context.Context, q dbq, patientID, policyID, insuranceID, planName string, h cpHeader) (cpPlan, error) {
	policyID, insuranceID = strings.TrimSpace(policyID), strings.TrimSpace(insuranceID)
	masterName := func(id string) string {
		var n string
		_ = q.QueryRow(ctx, `SELECT name FROM insurance WHERE id = $1`, id).Scan(&n)
		return n
	}
	if policyID != "" {
		var company, plan, insID string
		err := q.QueryRow(ctx, `SELECT insurance_company, plan_name, coalesce(insurance_id,'') FROM insurance_policies
			WHERE id = $1 AND patient_id = $2`, policyID, patientID).Scan(&company, &plan, &insID)
		if errors.Is(err, pgx.ErrNoRows) {
			return cpPlan{}, cpUserError{"That insurance plan is not on this patient's coverage."}
		} else if err != nil {
			return cpPlan{}, err
		}
		if insID == "" {
			_ = q.QueryRow(ctx, `SELECT id FROM insurance WHERE lower(btrim(name)) = lower(btrim($1)) LIMIT 1`, company).Scan(&insID)
		}
		out := cpPlan{PolicyID: policyID, InsuranceID: insID, PayerName: strings.TrimSpace(company), PlanName: cleanPlan(plan)}
		if insID != "" {
			if n := masterName(insID); n != "" {
				out.PayerName = n
			} else {
				out.InsuranceID = ""
			}
		}
		if out.PlanName == "" {
			out.PlanName = cleanPlan(planName)
		}
		return out, nil
	}
	if insuranceID != "" {
		n := masterName(insuranceID)
		if n == "" {
			return cpPlan{}, cpUserError{"That payer is not in the insurance list."}
		}
		return cpPlan{InsuranceID: insuranceID, PayerName: n, PlanName: cleanPlan(planName)}, nil
	}
	plan := cleanPlan(planName)
	if plan == "" {
		plan = h.DefaultPlan
	}
	return cpPlan{InsuranceID: h.PayerInsuranceID, PayerName: h.PayerName, PlanName: plan}, nil
}

// ---------- ledger entries ----------

// cpEntryMeta is what every ledger entry of a line carries: which check, which payer and plan.
func cpEntryMeta(h cpHeader, l cpLine) map[string]any {
	m := map[string]any{"insuranceName": l.PayerName, "payer": l.PayerName, "planName": l.PlanName, "insuranceId": l.InsuranceID,
		"policyId": l.PolicyID, "checkNumber": h.CheckNumber, "reference": h.CheckNumber, "paymentMethod": h.Method,
		"checkPostingId": h.ID, "checkPostingRef": h.Ref, "checkLineId": l.ID, "source": "check-posting", "remitId": l.RemitID}
	if h.CheckDate != "" {
		m["checkDate"] = h.CheckDate
	}
	if h.EOBReference != "" {
		m["eobReference"] = h.EOBReference
	}
	return m
}

func cpDenied(l cpLine) bool { return l.PaidCents == 0 && strings.TrimSpace(l.DenialCodes) != "" }

// cpPayFields are the EOB figures on the payment entry, in the form the ledger and the contract
// check already read (strings of dollars).
func cpPayFields(p map[string]any, l cpLine) {
	if l.AllowedCents != nil {
		p["allowedAmount"] = centsString(*l.AllowedCents)
	} else {
		delete(p, "allowedAmount")
	}
	p["deductible"] = centsString(l.DeductibleCents)
	p["copay"] = centsString(l.CopayCents)
	p["coinsurance"] = centsString(l.CoinsuranceCents)
	p["denialCodes"] = l.DenialCodes
	p["remarkCodes"] = l.RemarkCodes
	p["notes"] = l.Notes
	if cpDenied(l) {
		p["claimStatus"] = "4"
		p["denialReason"] = "Denied: " + l.DenialCodes
	} else {
		delete(p, "claimStatus")
		delete(p, "denialReason")
	}
}

func cpNewEntry(h cpHeader, l cpLine, u authedUser, batchID, field, typ string, cents int64) map[string]any {
	e := cpEntryMeta(h, l)
	e["id"] = "PST" + newUID()
	e["field"] = field
	e["type"] = typ
	e["amount"] = cpDollars(cents)
	e["debited"] = 0
	e["postedBy"] = cpActorName(u)
	e["postedAt"] = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	e["date"] = h.PostingDate
	e["batchId"] = batchID
	return e
}

func cpLineContribution(l cpLine) *varianceContribution {
	return &varianceContribution{InsuranceID: l.InsuranceID, PayerName: l.PayerName, Plan: l.PlanName, Paid: l.PaidCents,
		Ded: l.DeductibleCents, Copay: l.CopayCents, Coins: l.CoinsuranceCents, Adj: l.ContractualCents + l.OtherAdjCents,
		Allowed: l.AllowedCents, Denied: cpDenied(l), DenialReason: l.DenialCodes}
}

// ---------- input ----------

type cpLineInput struct {
	ChargeID             string   `json:"chargeId"`
	PolicyID             *string  `json:"policyId"`
	InsuranceID          *string  `json:"insuranceId"`
	PlanName             *string  `json:"planName"`
	Allowed              any      `json:"allowed"`
	Paid                 any      `json:"paid"`
	Deductible           any      `json:"deductible"`
	Copay                any      `json:"copay"`
	Coinsurance          any      `json:"coinsurance"`
	Contractual          any      `json:"contractual"`
	OtherAdj             any      `json:"otherAdj"`
	OtherAdjReason       string   `json:"otherAdjReason"`
	DenialCodes          string   `json:"denialCodes"`
	RemarkCodes          string   `json:"remarkCodes"`
	Notes                string   `json:"notes"`
	SumOverrideNote      string   `json:"sumOverrideNote"`
	Confirm              []string `json:"confirm"`
	VarianceIgnoreReason string   `json:"varianceIgnoreReason"`
	Reason               string   `json:"reason"`
}

func (in cpLineInput) amounts() (cpAmounts, []string) {
	var errs []string
	a := cpAmounts{Allowed: cpOptMoney(in.Allowed, "allowed amount", &errs), Paid: cpMoney(in.Paid, "paid amount", &errs),
		Ded: cpMoney(in.Deductible, "deductible", &errs), Copay: cpMoney(in.Copay, "copay", &errs),
		Coins: cpMoney(in.Coinsurance, "coinsurance", &errs), Contractual: cpMoney(in.Contractual, "contractual adjustment", &errs),
		OtherAdj: cpMoney(in.OtherAdj, "other adjustment", &errs)}
	return a, errs
}

func cpCodes(s string) string {
	return cleanText(strings.Join(strings.FieldsFunc(strings.ToUpper(s), func(r rune) bool { return r == ',' || r == ' ' || r == ';' }), ", "), 200)
}

func (s *Server) cpLineWarnings(a cpAmounts, sumNote string, confirm []string) ([]cpWarning, string) {
	var ws []cpWarning
	if cpSumMismatch(a) {
		ws = append(ws, cpWarning{"sum", fmt.Sprintf("Paid + deductible + copay + coinsurance is %s, but the allowed amount is %s. Check the EOB, or add a note to post it as entered.",
			centsDollars(a.Paid+a.Ded+a.Copay+a.Coins), centsDollars(*a.Allowed))})
	}
	if cpSumMismatch(a) && strings.TrimSpace(sumNote) == "" {
		for _, c := range confirm {
			if c == "sum" {
				return ws, "Add a note explaining why the amounts do not add up to the allowed amount."
			}
		}
	}
	return ws, ""
}

func cpWarn(w http.ResponseWriter, ws []cpWarning) {
	msgs := make([]string, len(ws))
	for i, x := range ws {
		msgs[i] = x.Message
	}
	cpFail(w, http.StatusConflict, map[string]any{"code": "confirm", "warnings": ws, "error": strings.Join(msgs, " ")})
}

// ---------- post a line ----------

// POST /api/check-postings/{id}/lines
func (s *Server) handleCPPostLine(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := userFrom(ctx)
	id := r.PathValue("id")
	var in cpLineInput
	if !cpDecode(w, r, &in) {
		return
	}
	a, errs := in.amounts()
	in.DenialCodes, in.RemarkCodes = cpCodes(in.DenialCodes), cpCodes(in.RemarkCodes)
	errs = append(errs, cpValidateAmounts(a, in.OtherAdjReason, in.DenialCodes)...)
	if strings.TrimSpace(in.ChargeID) == "" {
		errs = append(errs, "Choose the claim line this payment is for.")
	}
	if len(errs) > 0 {
		writeErr(w, http.StatusBadRequest, strings.Join(errs, " "))
		return
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		s.cpInternal(w, "post the payment", err)
		return
	}
	defer tx.Rollback(ctx)
	h, err := lockCPHeader(ctx, tx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		writeErr(w, http.StatusNotFound, "that posting does not exist")
		return
	} else if err != nil {
		s.cpInternal(w, "post the payment", err)
		return
	}
	if h.Status == cpStatusClosed {
		writeErr(w, http.StatusConflict, "This posting is closed. An administrator or manager must reopen it before more payments are posted.")
		return
	}
	batchID := cpOpenBatch(ctx, tx, u.UID)
	if batchID == "" {
		writeErr(w, http.StatusConflict, "Open your batch before posting payments — see the batch status in the header.")
		return
	}
	ch, err := cpLockCharge(ctx, tx, in.ChargeID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeErr(w, http.StatusNotFound, "That claim line does not exist.")
		return
	} else if err != nil {
		s.cpInternal(w, "post the payment", err)
		return
	}
	plan, err := cpResolvePlan(ctx, tx, ch.PatientID, strv(in.PolicyID), strv(in.InsuranceID), strv(in.PlanName), h)
	var ue cpUserError
	if errors.As(err, &ue) {
		writeErr(w, http.StatusBadRequest, ue.msg)
		return
	} else if err != nil {
		s.cpInternal(w, "post the payment", err)
		return
	}
	balance := ch.balance()
	if limit := cpAdjustmentLimit(balance, a.Paid); a.writeoffs() > limit {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("The adjustments (%s) are more than the balance left after this payment (%s).",
			centsDollars(a.writeoffs()), centsDollars(limit)))
		return
	}
	ws, noteErr := s.cpLineWarnings(a, in.SumOverrideNote, in.Confirm)
	if noteErr != "" {
		writeErr(w, http.StatusBadRequest, noteErr)
		return
	}
	if payerKey(plan.InsuranceID, plan.PayerName) != payerKey(h.PayerInsuranceID, h.PayerName) {
		ws = append(ws, cpWarning{"otherPayer", fmt.Sprintf("%s is not the payer of this check (%s). Post it here only if this check really paid it.",
			payerPlanLabel(plan.PayerName, plan.PlanName), h.PayerName)})
	}
	var dupes int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM payment_posting_lines WHERE posting_id = $1 AND status = 'posted'
		AND (charge_id = $2 OR (patient_id = $3 AND dos = $4 AND cpt = $5))`, id, ch.ID, ch.PatientID, ch.DOS, ch.CPT).Scan(&dupes); err != nil {
		s.cpInternal(w, "post the payment", err)
		return
	}
	if dupes > 0 {
		ws = append(ws, cpWarning{"duplicate", fmt.Sprintf("This check already has a payment posted for this patient, DOS %s and CPT %s.", ch.DOS, ch.CPT)})
	}
	if a.Paid > balance && a.Paid > 0 {
		ws = append(ws, cpWarning{"overpay", fmt.Sprintf("The payment (%s) is more than the line's balance (%s); the line will show a credit.",
			centsDollars(a.Paid), centsDollars(balance))})
	}
	if pending := cpUnconfirmed(ws, in.Confirm); len(pending) > 0 {
		cpWarn(w, pending)
		return
	}
	var claimID string
	_ = tx.QueryRow(ctx, `SELECT id FROM claims WHERE charge_id = $1 ORDER BY id LIMIT 1`, ch.ID).Scan(&claimID)

	l := cpLine{ID: "PPL" + newUID(), PostingID: id, PatientID: ch.PatientID, ChargeID: ch.ID, ClaimID: claimID, DOS: ch.DOS, CPT: ch.CPT,
		BilledCents: ch.ChargeC, PolicyID: plan.PolicyID, InsuranceID: plan.InsuranceID, PayerName: plan.PayerName, PlanName: plan.PlanName,
		AllowedCents: a.Allowed, PaidCents: a.Paid, DeductibleCents: a.Ded, CopayCents: a.Copay, CoinsuranceCents: a.Coins,
		ContractualCents: a.Contractual, OtherAdjCents: a.OtherAdj, OtherAdjReason: cleanText(in.OtherAdjReason, 300),
		DenialCodes: in.DenialCodes, RemarkCodes: in.RemarkCodes, Notes: cleanText(in.Notes, 1000),
		SumOverrideNote: cleanText(in.SumOverrideNote, 1000), Status: "posted", RemitID: "RMT" + newUID(), BatchID: batchID}
	if !cpSumMismatch(a) {
		l.SumOverrideNote = ""
	}
	// The payment entry is written even at $0, so a denial or a zero-pay EOB line shows in the ledger.
	pay := cpNewEntry(h, l, u, batchID, "paid", "Insurance Credit", a.Paid)
	cpPayFields(pay, l)
	l.LedgerPaymentID = pstr(pay, "id")
	entries := []map[string]any{pay}
	if a.Contractual > 0 {
		e := cpNewEntry(h, l, u, batchID, "writeoff", "Contractual Adjustment", a.Contractual)
		e["reason"] = "Contractual adjustment"
		l.LedgerContractualID = pstr(e, "id")
		entries = append(entries, e)
	}
	if a.OtherAdj > 0 {
		e := cpNewEntry(h, l, u, batchID, "writeoff", "Write-off", a.OtherAdj)
		e["reason"] = l.OtherAdjReason
		l.LedgerOtherAdjID = pstr(e, "id")
		entries = append(entries, e)
	}
	ch.Postings = append(ch.Postings, entries...)
	pb, _ := json.Marshal(ch.Postings)
	if _, err := tx.Exec(ctx, `UPDATE charges SET paid = paid + $2::numeric, writeoff = writeoff + $3::numeric, postings = $4 WHERE id = $1`,
		ch.ID, centsString(a.Paid), centsString(a.writeoffs()), pb); err != nil {
		s.cpInternal(w, "post the payment", err)
		return
	}
	label := payerPlanLabel(l.PayerName, l.PlanName)
	by := cpActorName(u)
	for _, t := range []struct {
		typ, source, pid string
		c                int64
	}{{"payment", label, l.LedgerPaymentID, a.Paid}, {"writeoff", "Contractual adjustment · " + l.PayerName, l.LedgerContractualID, a.Contractual},
		{"writeoff", "Write-off · " + l.OtherAdjReason, l.LedgerOtherAdjID, a.OtherAdj}} {
		if err := cpTxn(ctx, tx, ch.ID, ch.PatientID, t.typ, t.c, h.PostingDate, t.source, h.CheckNumber, t.pid, batchID, by); err != nil {
			s.cpInternal(w, "post the payment", err)
			return
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO payment_posting_lines (id, posting_id, patient_id, charge_id, claim_id, dos, cpt, billed_cents,
		policy_id, insurance_id, payer_name, plan_name, allowed_cents, paid_cents, deductible_cents, copay_cents, coinsurance_cents,
		contractual_cents, other_adj_cents, other_adj_reason, denial_codes, remark_codes, notes, sum_override_note, status,
		ledger_payment_id, ledger_contractual_id, ledger_other_adj_id, remit_id, batch_id, posted_by, posted_by_name)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,'posted',$25,$26,$27,$28,$29,$30,$31)`,
		l.ID, l.PostingID, l.PatientID, l.ChargeID, l.ClaimID, l.DOS, l.CPT, l.BilledCents, l.PolicyID, l.InsuranceID, l.PayerName,
		l.PlanName, l.AllowedCents, l.PaidCents, l.DeductibleCents, l.CopayCents, l.CoinsuranceCents, l.ContractualCents,
		l.OtherAdjCents, l.OtherAdjReason, l.DenialCodes, l.RemarkCodes, l.Notes, l.SumOverrideNote, l.LedgerPaymentID,
		l.LedgerContractualID, l.LedgerOtherAdjID, l.RemitID, batchID, u.UID, by); err != nil {
		s.cpInternal(w, "post the payment", err)
		return
	}
	paid := a.Paid
	confirmed := map[string]any{}
	for _, x := range ws {
		confirmed[x.Code] = x.Message
	}
	newV := a.asMap()
	newV["dos"], newV["cpt"], newV["denialCodes"], newV["remarkCodes"] = l.DOS, l.CPT, l.DenialCodes, l.RemarkCodes
	if len(confirmed) > 0 {
		newV["warningsConfirmed"] = confirmed
	}
	if l.SumOverrideNote != "" {
		newV["sumOverrideNote"] = l.SumOverrideNote
	}
	if err := cpAudit(ctx, tx, u, cpAuditEntry{PostingID: id, LineID: l.ID, Event: "payment posted", PatientID: l.PatientID,
		PayerName: l.PayerName, PlanName: l.PlanName, CheckNumber: h.CheckNumber, ClaimID: l.ClaimID, Amount: &paid, New: newV}); err != nil {
		s.cpInternal(w, "post the payment", err)
		return
	}
	if _, err := tx.Exec(ctx, `UPDATE payment_postings SET updated_at = now() WHERE id = $1`, id); err != nil {
		s.cpInternal(w, "post the payment", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.cpInternal(w, "post the payment", err)
		return
	}
	s.changed("charges")
	s.changed("transactions")
	s.changed("auditLogs")
	// The contract check runs after the payment is stored, in its own transaction: it is
	// informational and never blocks or changes a posting.
	extra := map[string]any{"lineId": l.ID}
	res := s.recordOne(ctx, recordLine{ChargeID: ch.ID, PostingID: l.LedgerPaymentID, IgnoreReason: in.VarianceIgnoreReason, Note: l.Notes},
		"manual", by)
	if res.Row != nil {
		extra["variance"] = res.Row
	} else if res.Error != "" {
		extra["varianceError"] = res.Error
	}
	s.cpRespondDetail(w, r, id, http.StatusCreated, extra)
}

// ---------- correct a line ----------

func (s *Server) cpLockLine(ctx context.Context, tx pgx.Tx, postingID, lineID string) (cpLine, error) {
	var x string
	if err := tx.QueryRow(ctx, `SELECT id FROM payment_posting_lines WHERE id = $1 AND posting_id = $2 FOR UPDATE`, lineID, postingID).Scan(&x); err != nil {
		return cpLine{}, err
	}
	return scanCPLine(tx.QueryRow(ctx, `SELECT `+cpLineCols+cpLineFrom+` WHERE l.id = $1`, lineID))
}

// PATCH /api/check-postings/{id}/lines/{lineId}
// Corrects a posted line's amounts or plan, with a reason. The ledger entries are updated in
// place (the same payment, never a second one), the journal records the difference in the
// corrector's open batch, and the audit trail keeps the old values.
func (s *Server) handleCPEditLine(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := userFrom(ctx)
	id, lineID := r.PathValue("id"), r.PathValue("lineId")
	var in cpLineInput
	if !cpDecode(w, r, &in) {
		return
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		writeErr(w, http.StatusBadRequest, "Give a reason for the correction.")
		return
	}
	a, errs := in.amounts()
	in.DenialCodes, in.RemarkCodes = cpCodes(in.DenialCodes), cpCodes(in.RemarkCodes)
	errs = append(errs, cpValidateAmounts(a, in.OtherAdjReason, in.DenialCodes)...)
	if len(errs) > 0 {
		writeErr(w, http.StatusBadRequest, strings.Join(errs, " "))
		return
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		s.cpInternal(w, "correct the line", err)
		return
	}
	defer tx.Rollback(ctx)
	h, err := lockCPHeader(ctx, tx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		writeErr(w, http.StatusNotFound, "that posting does not exist")
		return
	} else if err != nil {
		s.cpInternal(w, "correct the line", err)
		return
	}
	if h.Status == cpStatusClosed {
		writeErr(w, http.StatusConflict, "This posting is closed. An administrator or manager must reopen it before a line can be corrected.")
		return
	}
	old, err := s.cpLockLine(ctx, tx, id, lineID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeErr(w, http.StatusNotFound, "that line does not exist on this posting")
		return
	} else if err != nil {
		s.cpInternal(w, "correct the line", err)
		return
	}
	if old.Status != "posted" {
		writeErr(w, http.StatusConflict, "A reversed line cannot be corrected. Post the payment again as a new line.")
		return
	}
	ch, err := cpLockCharge(ctx, tx, old.ChargeID)
	if err != nil {
		s.cpInternal(w, "correct the line", err)
		return
	}
	plan := cpPlan{PolicyID: old.PolicyID, InsuranceID: old.InsuranceID, PayerName: old.PayerName, PlanName: old.PlanName}
	if in.PolicyID != nil || in.InsuranceID != nil {
		if plan, err = cpResolvePlan(ctx, tx, ch.PatientID, strv(in.PolicyID), strv(in.InsuranceID), strv(in.PlanName), h); err != nil {
			var ue cpUserError
			if errors.As(err, &ue) {
				writeErr(w, http.StatusBadRequest, ue.msg)
				return
			}
			s.cpInternal(w, "correct the line", err)
			return
		}
	}
	nu := old
	nu.PolicyID, nu.InsuranceID, nu.PayerName, nu.PlanName = plan.PolicyID, plan.InsuranceID, plan.PayerName, plan.PlanName
	nu.AllowedCents, nu.PaidCents, nu.DeductibleCents, nu.CopayCents, nu.CoinsuranceCents = a.Allowed, a.Paid, a.Ded, a.Copay, a.Coins
	nu.ContractualCents, nu.OtherAdjCents = a.Contractual, a.OtherAdj
	nu.OtherAdjReason, nu.DenialCodes, nu.RemarkCodes = cleanText(in.OtherAdjReason, 300), in.DenialCodes, in.RemarkCodes
	nu.Notes, nu.SumOverrideNote = cleanText(in.Notes, 1000), cleanText(in.SumOverrideNote, 1000)
	if !cpSumMismatch(a) {
		nu.SumOverrideNote = ""
	}
	oldA := old.amounts()
	amountsChanged := !oldA.equal(a)
	planChanged := plan.PolicyID != old.PolicyID || plan.InsuranceID != old.InsuranceID || plan.PayerName != old.PayerName || plan.PlanName != old.PlanName
	codesChanged := nu.DenialCodes != old.DenialCodes || nu.RemarkCodes != old.RemarkCodes || nu.Notes != old.Notes || nu.OtherAdjReason != old.OtherAdjReason
	if !amountsChanged && !planChanged && !codesChanged {
		writeErr(w, http.StatusBadRequest, "Nothing was changed.")
		return
	}
	// The line's own amounts are taken off the balance before the new ones are checked.
	balance := ch.balance() + old.PaidCents + oldA.writeoffs()
	if limit := cpAdjustmentLimit(balance, a.Paid); a.writeoffs() > limit {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("The adjustments (%s) are more than the balance left after this payment (%s).",
			centsDollars(a.writeoffs()), centsDollars(limit)))
		return
	}
	ws, noteErr := s.cpLineWarnings(a, in.SumOverrideNote, in.Confirm)
	if noteErr != "" {
		writeErr(w, http.StatusBadRequest, noteErr)
		return
	}
	newKey := payerKey(plan.InsuranceID, plan.PayerName)
	if planChanged && newKey != payerKey(h.PayerInsuranceID, h.PayerName) {
		ws = append(ws, cpWarning{"otherPayer", fmt.Sprintf("%s is not the payer of this check (%s).", payerPlanLabel(plan.PayerName, plan.PlanName), h.PayerName)})
	}
	if planChanged && newKey != payerKey(old.InsuranceID, old.PayerName) {
		ws = append(ws, cpWarning{"claimPayer", fmt.Sprintf("This moves the payment from %s to a different payer, %s. The patient's coverage is not changed.",
			old.PayerName, plan.PayerName)})
	}
	if pending := cpUnconfirmed(ws, in.Confirm); len(pending) > 0 {
		cpWarn(w, pending)
		return
	}
	paidDelta, conDelta, othDelta := a.Paid-old.PaidCents, a.Contractual-old.ContractualCents, a.OtherAdj-old.OtherAdjCents
	batchID := ""
	if paidDelta != 0 || conDelta != 0 || othDelta != 0 {
		if batchID = cpOpenBatch(ctx, tx, u.UID); batchID == "" {
			writeErr(w, http.StatusConflict, "Open your batch before correcting an amount — see the batch status in the header.")
			return
		}
	}
	by := cpActorName(u)
	stamp := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	meta := cpEntryMeta(h, nu)
	touch := func(e map[string]any) {
		for k, v := range meta {
			if k != "date" {
				e[k] = v
			}
		}
		e["editedBy"], e["editedAt"], e["editReason"] = by, stamp, cleanText(reason, 300)
	}
	pay := cpFindPosting(ch.Postings, old.LedgerPaymentID)
	if pay == nil {
		writeErr(w, http.StatusConflict, "The ledger entry for this line is missing (it may have been removed with a System Debit), so it cannot be corrected here.")
		return
	}
	if pcents(pay, "debited") > 0 {
		writeErr(w, http.StatusConflict, "Part of this payment was already debited on the patient's ledger, so it cannot be corrected here. Reverse the line instead.")
		return
	}
	pay["amount"] = cpDollars(a.Paid)
	cpPayFields(pay, nu)
	touch(pay)
	setAdj := func(idp *string, cents int64, typ, why string) error {
		if *idp != "" {
			e := cpFindPosting(ch.Postings, *idp)
			if e == nil {
				return cpUserError{"An adjustment entry for this line is missing from the ledger, so it cannot be corrected here."}
			}
			if pcents(e, "debited") > 0 {
				return cpUserError{"An adjustment of this line was already debited on the ledger. Reverse the line instead."}
			}
			e["amount"] = cpDollars(cents)
			e["reason"] = why
			touch(e)
			return nil
		}
		if cents > 0 {
			e := cpNewEntry(h, nu, u, batchID, "writeoff", typ, cents)
			e["reason"] = why
			*idp = pstr(e, "id")
			ch.Postings = append(ch.Postings, e)
		}
		return nil
	}
	if err := setAdj(&nu.LedgerContractualID, a.Contractual, "Contractual Adjustment", "Contractual adjustment"); err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if err := setAdj(&nu.LedgerOtherAdjID, a.OtherAdj, "Write-off", nu.OtherAdjReason); err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	pb, _ := json.Marshal(ch.Postings)
	if _, err := tx.Exec(ctx, `UPDATE charges SET paid = paid + $2::numeric, writeoff = writeoff + $3::numeric, postings = $4 WHERE id = $1`,
		ch.ID, centsString(paidDelta), centsString(conDelta+othDelta), pb); err != nil {
		s.cpInternal(w, "correct the line", err)
		return
	}
	label := payerPlanLabel(nu.PayerName, nu.PlanName)
	src := "Check #" + h.CheckNumber + " correction · "
	for _, t := range []struct {
		typ, source, pid string
		c                int64
	}{{"payment", src + label, nu.LedgerPaymentID, paidDelta}, {"writeoff", src + "contractual adjustment", nu.LedgerContractualID, conDelta},
		{"writeoff", src + "write-off", nu.LedgerOtherAdjID, othDelta}} {
		if err := cpTxn(ctx, tx, ch.ID, ch.PatientID, t.typ, t.c, time.Now().Format("2006-01-02"), t.source, h.CheckNumber, t.pid, batchID, by); err != nil {
			s.cpInternal(w, "correct the line", err)
			return
		}
	}
	if planChanged {
		// The original journal rows name the payer they were posted under; they follow the
		// correction, so batch and credit reports show the right insurance.
		if _, err := tx.Exec(ctx, `UPDATE transactions SET source = $1 WHERE charge_id = $2 AND posting_id = $3 AND type = 'payment'
			AND source NOT LIKE 'Check #% correction%'`, label, ch.ID, nu.LedgerPaymentID); err != nil {
			s.cpInternal(w, "correct the line", err)
			return
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE payment_posting_lines SET policy_id=$2, insurance_id=$3, payer_name=$4, plan_name=$5, allowed_cents=$6,
		paid_cents=$7, deductible_cents=$8, copay_cents=$9, coinsurance_cents=$10, contractual_cents=$11, other_adj_cents=$12,
		other_adj_reason=$13, denial_codes=$14, remark_codes=$15, notes=$16, sum_override_note=$17, ledger_contractual_id=$18,
		ledger_other_adj_id=$19, updated_at=now(), version=version+1 WHERE id=$1`,
		lineID, nu.PolicyID, nu.InsuranceID, nu.PayerName, nu.PlanName, nu.AllowedCents, nu.PaidCents, nu.DeductibleCents, nu.CopayCents,
		nu.CoinsuranceCents, nu.ContractualCents, nu.OtherAdjCents, nu.OtherAdjReason, nu.DenialCodes, nu.RemarkCodes, nu.Notes,
		nu.SumOverrideNote, nu.LedgerContractualID, nu.LedgerOtherAdjID); err != nil {
		s.cpInternal(w, "correct the line", err)
		return
	}
	paid := a.Paid
	if planChanged {
		if err := cpAudit(ctx, tx, u, cpAuditEntry{PostingID: id, LineID: lineID, Event: "plan changed", PatientID: old.PatientID,
			PayerName: nu.PayerName, PlanName: nu.PlanName, CheckNumber: h.CheckNumber, ClaimID: old.ClaimID, Amount: &paid, Reason: reason,
			Old: map[string]string{"payer": old.PayerName, "plan": old.PlanName, "policyId": old.PolicyID},
			New: map[string]string{"payer": nu.PayerName, "plan": nu.PlanName, "policyId": nu.PolicyID}}); err != nil {
			s.cpInternal(w, "correct the line", err)
			return
		}
	}
	if amountsChanged || codesChanged {
		oldV, newV := oldA.asMap(), a.asMap()
		oldV["denialCodes"], oldV["remarkCodes"], oldV["notes"] = old.DenialCodes, old.RemarkCodes, old.Notes
		newV["denialCodes"], newV["remarkCodes"], newV["notes"] = nu.DenialCodes, nu.RemarkCodes, nu.Notes
		if nu.SumOverrideNote != "" {
			newV["sumOverrideNote"] = nu.SumOverrideNote
		}
		if err := cpAudit(ctx, tx, u, cpAuditEntry{PostingID: id, LineID: lineID, Event: "line edited", PatientID: old.PatientID,
			PayerName: nu.PayerName, PlanName: nu.PlanName, CheckNumber: h.CheckNumber, ClaimID: old.ClaimID, Amount: &paid, Reason: reason,
			Old: oldV, New: newV}); err != nil {
			s.cpInternal(w, "correct the line", err)
			return
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE payment_postings SET updated_at = now() WHERE id = $1`, id); err != nil {
		s.cpInternal(w, "correct the line", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.cpInternal(w, "correct the line", err)
		return
	}
	s.changed("charges")
	s.changed("transactions")
	s.changed("auditLogs")
	extra := map[string]any{}
	if amountsChanged || planChanged {
		row, verr := s.correctVariance(ctx, ch.ID, nu.LedgerPaymentID, cpLineContribution(old), cpLineContribution(nu), by, reason)
		if verr != nil {
			extra["varianceError"] = "The payment was corrected, but its contract check could not be updated."
		} else if row != nil {
			extra["variance"] = row
		}
	}
	s.cpRespondDetail(w, r, id, http.StatusOK, extra)
}

// ---------- reverse a line ----------

// POST /api/check-postings/{id}/lines/{lineId}/reverse   {reason}
// Takes a posted line back. Nothing is deleted: each ledger entry is marked debited, a Debit is
// added to the ledger and the journal, and the check's remaining amount goes back up.
func (s *Server) handleCPReverseLine(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := userFrom(ctx)
	id, lineID := r.PathValue("id"), r.PathValue("lineId")
	var in struct {
		Reason string `json:"reason"`
	}
	if !cpDecode(w, r, &in) {
		return
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		writeErr(w, http.StatusBadRequest, "Give a reason for reversing this line.")
		return
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		s.cpInternal(w, "reverse the line", err)
		return
	}
	defer tx.Rollback(ctx)
	h, err := lockCPHeader(ctx, tx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		writeErr(w, http.StatusNotFound, "that posting does not exist")
		return
	} else if err != nil {
		s.cpInternal(w, "reverse the line", err)
		return
	}
	if h.Status == cpStatusClosed {
		writeErr(w, http.StatusConflict, "This posting is closed. An administrator or manager must reopen it before a line can be reversed.")
		return
	}
	l, err := s.cpLockLine(ctx, tx, id, lineID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeErr(w, http.StatusNotFound, "that line does not exist on this posting")
		return
	} else if err != nil {
		s.cpInternal(w, "reverse the line", err)
		return
	}
	if l.Status != "posted" {
		writeErr(w, http.StatusConflict, "This line is already reversed.")
		return
	}
	ch, err := cpLockCharge(ctx, tx, l.ChargeID)
	if err != nil {
		s.cpInternal(w, "reverse the line", err)
		return
	}
	by := cpActorName(u)
	stamp := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	today := time.Now().Format("2006-01-02")
	var payBack, adjBack int64
	var debits []map[string]any
	type rev struct {
		entryID, field string
	}
	for _, x := range []rev{{l.LedgerPaymentID, "paid"}, {l.LedgerContractualID, "writeoff"}, {l.LedgerOtherAdjID, "writeoff"}} {
		e := cpFindPosting(ch.Postings, x.entryID)
		if e == nil {
			continue
		}
		left := pcents(e, "amount") - pcents(e, "debited")
		if left <= 0 {
			e["reversed"] = true // a $0 line (a denial) is reversed too, so it stops counting anywhere
			continue
		}
		e["debited"] = cpDollars(pcents(e, "amount"))
		e["reversed"] = true
		d := map[string]any{"id": "PST" + newUID(), "type": "Debit", "amount": cpDollars(left), "date": today, "reversalOf": x.entryID,
			"reason": "Check #" + h.CheckNumber + " reversal: " + cleanText(reason, 300), "postedBy": by, "postedAt": stamp,
			"checkPostingId": h.ID, "checkPostingRef": h.Ref, "checkLineId": l.ID, "checkNumber": h.CheckNumber,
			"insuranceName": l.PayerName, "planName": l.PlanName, "source": "check-posting"}
		if x.field == "paid" {
			d["debitType"] = "Check posting reversal"
			payBack += left
		} else {
			d["debitType"] = "Adjustment reversal"
			d["field"] = "writeoff"
			adjBack += left
		}
		debits = append(debits, d)
	}
	batchID := ""
	if payBack > 0 || adjBack > 0 {
		if batchID = cpOpenBatch(ctx, tx, u.UID); batchID == "" {
			writeErr(w, http.StatusConflict, "Open your batch before reversing a payment — see the batch status in the header.")
			return
		}
	}
	for _, d := range debits {
		d["batchId"] = batchID
	}
	ch.Postings = append(ch.Postings, debits...)
	pb, _ := json.Marshal(ch.Postings)
	if _, err := tx.Exec(ctx, `UPDATE charges SET paid = paid - $2::numeric, writeoff = writeoff - $3::numeric, postings = $4 WHERE id = $1`,
		ch.ID, centsString(payBack), centsString(adjBack), pb); err != nil {
		s.cpInternal(w, "reverse the line", err)
		return
	}
	reversalID := ""
	for _, d := range debits {
		amt, _ := parseCents(d["amount"])
		typ := "debit"
		if pstr(d, "field") == "writeoff" {
			typ, amt = "writeoff", -amt
		}
		if reversalID == "" {
			reversalID = pstr(d, "id")
		}
		if err := cpTxn(ctx, tx, ch.ID, ch.PatientID, typ, amt, today, "Check #"+h.CheckNumber+" reversal", h.CheckNumber, pstr(d, "id"), batchID, by); err != nil {
			s.cpInternal(w, "reverse the line", err)
			return
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE payment_posting_lines SET status='reversed', reversed_by_name=$2, reversed_at=now(), reversed_reason=$3,
		ledger_reversal_id=$4, updated_at=now(), version=version+1 WHERE id=$1`, lineID, by, cleanText(reason, 1000), reversalID); err != nil {
		s.cpInternal(w, "reverse the line", err)
		return
	}
	paid := l.PaidCents
	if err := cpAudit(ctx, tx, u, cpAuditEntry{PostingID: id, LineID: lineID, Event: "line reversed", PatientID: l.PatientID,
		PayerName: l.PayerName, PlanName: l.PlanName, CheckNumber: h.CheckNumber, ClaimID: l.ClaimID, Amount: &paid, Reason: reason,
		Old: l.amounts().asMap(), New: map[string]any{"status": "reversed", "paidReversed": centsString(payBack), "adjustmentReversed": centsString(adjBack)}}); err != nil {
		s.cpInternal(w, "reverse the line", err)
		return
	}
	if _, err := tx.Exec(ctx, `UPDATE payment_postings SET updated_at = now() WHERE id = $1`, id); err != nil {
		s.cpInternal(w, "reverse the line", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.cpInternal(w, "reverse the line", err)
		return
	}
	s.changed("charges")
	s.changed("transactions")
	s.changed("auditLogs")
	extra := map[string]any{}
	if _, verr := s.correctVariance(ctx, ch.ID, l.LedgerPaymentID, cpLineContribution(l), nil, by, reason); verr != nil {
		extra["varianceError"] = "The line was reversed, but its contract check could not be updated."
	}
	s.cpRespondDetail(w, r, id, http.StatusOK, extra)
}
