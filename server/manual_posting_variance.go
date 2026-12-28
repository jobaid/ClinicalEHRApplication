package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// The contract check (contract_variance.go) for payments posted from a manual check posting.
//
// Two things differ from an ordinary manual payment:
//   - The line names its plan explicitly (a patient can have two plans with one payer, and the
//     check says which one paid), so the check uses that plan rather than guessing it from the
//     patient's policies. See explicitPayer.
//   - A posted line can later be corrected (amounts, or the plan) or reversed. The stored check
//     adds every payment from a payer on a claim line together, so a correction must replace this
//     payment's share of that total, not add to it. correctVariance does that.

// explicitPayer is the payer and plan a posting entry names itself, when it names a payer from
// the insurance list. Otherwise the payer found by resolvePayer stands.
func explicitPayer(ctx context.Context, q dbq, insuranceID, plan string, fallback payerInfo) payerInfo {
	insuranceID = strings.TrimSpace(insuranceID)
	if insuranceID == "" {
		return fallback
	}
	var name string
	if err := q.QueryRow(ctx, `SELECT name FROM insurance WHERE id = $1`, insuranceID).Scan(&name); err != nil {
		return fallback
	}
	return payerInfo{InsuranceID: insuranceID, Name: name, Plan: cleanPlan(plan)}
}

// postingPlan reads the explicit insurance id and plan of a stored payment posting, if it has one.
func postingPlan(cc chargeCtx, postingID string) (insID, plan string, ok bool) {
	for _, p := range cc.Postings {
		if pstr(p, "id") == postingID && pstr(p, "checkPostingId") != "" && pstr(p, "insuranceId") != "" {
			return pstr(p, "insuranceId"), pstr(p, "planName"), true
		}
	}
	return "", "", false
}

// varianceContribution is one payment's share of a claim line's check.
type varianceContribution struct {
	InsuranceID, PayerName, Plan string
	Paid, Ded, Copay, Coins, Adj int64
	Allowed                      *int64
	Denied                       bool
	DenialReason                 string
}

// remitDelta is the change from old to nu as a payment the engine can add to the stored total.
// nu == nil is a reversal: the whole of old comes off.
func remitDelta(postingID, date string, old, nu *varianceContribution) remitData {
	r := remitData{PostingID: postingID, Date: date}
	sub := func(n, o int64) int64 { return n - o }
	var n varianceContribution
	if nu != nil {
		n = *nu
	}
	var o varianceContribution
	if old != nil {
		o = *old
	}
	r.PaidCents, r.Ded, r.Copay, r.Coins, r.Adj = sub(n.Paid, o.Paid), sub(n.Ded, o.Ded), sub(n.Copay, o.Copay), sub(n.Coins, o.Coins), sub(n.Adj, o.Adj)
	if n.Allowed != nil || o.Allowed != nil {
		var a int64
		if n.Allowed != nil {
			a = *n.Allowed
		}
		if o.Allowed != nil {
			a -= *o.Allowed
		}
		r.Allowed = &a
	}
	r.Denied, r.DenialReason = n.Denied, n.DenialReason
	return r
}

// contribAsRemit is a whole payment, for a payer that has no stored check on the line yet.
func contribAsRemit(postingID, date string, c *varianceContribution) remitData {
	return remitDelta(postingID, date, nil, c)
}

// correctVariance brings the stored contract check up to date after a posted payment was
// corrected (amounts or plan) or reversed (nu == nil). It changes the check in place and records
// the old and new outcome as an event, so the follow-up history stays with the line.
//
// A payment that was never checked (the check failed, or the payer is not checkable) is simply
// checked now, if it still stands.
func (s *Server) correctVariance(ctx context.Context, chargeID, postingID string, old, nu *varianceContribution, actor, reason string) (*varianceRow, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	cc, err := s.loadCharge(ctx, tx, chargeID)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "clv|"+cc.PatientID+"|"+cc.DOS); err != nil {
		return nil, err
	}
	own, err := scanVariance(tx.QueryRow(ctx, `SELECT `+varianceCols+varianceFrom+` WHERE v.charge_id = $1 AND v.posting_id = $2`, chargeID, postingID))
	if errors.Is(err, pgx.ErrNoRows) {
		_ = tx.Rollback(ctx)
		if nu == nil {
			return nil, nil
		}
		res := s.recordOne(ctx, recordLine{ChargeID: chargeID, PostingID: postingID}, "manual", actor)
		if !res.OK {
			return nil, errors.New(res.Error)
		}
		return res.Row, nil
	} else if err != nil {
		return nil, err
	}
	// The row that stands for this payer now: this payment's own, or a later one that added to it.
	cur := own
	for i := 0; cur.SupersededBy != "" && i < 50; i++ {
		if cur, err = scanVariance(tx.QueryRow(ctx, `SELECT `+varianceCols+varianceFrom+` WHERE v.id = $1`, cur.SupersededBy)); err != nil {
			return nil, err
		}
	}
	date := own.PaymentDate
	if date == "" {
		date = time.Now().Format("2006-01-02")
	}
	oldPayer := payerInfo{InsuranceID: cur.InsuranceID, Name: cur.PayerName, Plan: cur.PlanName}
	var newPayer payerInfo
	if nu != nil {
		newPayer = explicitPayer(ctx, tx, nu.InsuranceID, nu.Plan, payerInfo{InsuranceID: nu.InsuranceID, Name: nu.PayerName, Plan: cleanPlan(nu.Plan)})
	}
	note := "Posting corrected"
	if nu == nil {
		note = "Payment reversed"
	}
	if reason != "" {
		note += ": " + reason
	}

	// apply recomputes target, the current row of payer on this line, with delta added to what
	// it holds, and stores the result in place.
	apply := func(target varianceRow, payer payerInfo, delta remitData, action string) (*varianceRow, error) {
		c, err := s.compute(ctx, tx, cc, payer, delta)
		if err != nil {
			return nil, err
		}
		v := target
		v.InsuranceID, v.PayerName, v.PlanName = payer.InsuranceID, firstText(payer.Name, target.PayerName), payer.Plan
		applyOutcome(&v, c.outcome, c.line, c.group)
		v.RateSnapshot = c.snapshot(c.outcome)
		if !c.line.Denied {
			v.DenialReason = ""
		} else if delta.DenialReason != "" {
			v.DenialReason = cleanText(delta.DenialReason, 300)
		}
		work := needsWork(v.Status, v.ShortageCents)
		var events [][3]string
		if v.WorkStatus == nil && work {
			v.WorkStatus = strp(WorkOpen)
		} else if v.WorkStatus != nil && !work && (*v.WorkStatus == WorkOpen || *v.WorkStatus == WorkAppealed) {
			// The variance came from a posting mistake that is now corrected: nothing to follow up.
			events = append(events, [3]string{"work status", workStatusLabels[*v.WorkStatus], "No follow-up needed after the posting correction"})
			v.WorkStatus = nil
		}
		if err := updateCalculated(ctx, tx, v); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE claim_line_variances SET insurance_id=$2, payer_name=$3, paid_cents=$4, deductible_cents=$5,
			copay_cents=$6, coinsurance_cents=$7, adjustment_cents=$8, denial_reason=$9 WHERE id=$1`,
			v.ID, v.InsuranceID, v.PayerName, v.PaidCents, v.DeductibleCents, v.CopayCents, v.CoinsuranceCents, v.AdjustmentCents, v.DenialReason); err != nil {
			return nil, err
		}
		if err := addEvent(ctx, tx, v.ID, actor, action, describeOutcome(target), describeOutcome(v), note); err != nil {
			return nil, err
		}
		for _, e := range events {
			if err := addEvent(ctx, tx, v.ID, actor, e[0], e[1], e[2], ""); err != nil {
				return nil, err
			}
		}
		if err := s.reevaluateSiblings(ctx, tx, c, actor, "bundle re-evaluated"); err != nil {
			return nil, err
		}
		return &v, nil
	}

	var result *varianceRow
	switch {
	case nu == nil:
		result, err = apply(cur, oldPayer, remitDelta(postingID, date, old, nil), "payment reversed")
	case payerKey(newPayer.InsuranceID, newPayer.Name) == payerKey(oldPayer.InsuranceID, oldPayer.Name):
		// Same payer: the plan and/or amounts change on the row that already stands for it.
		action := "posting corrected"
		if normPlan(newPayer.Plan) != normPlan(oldPayer.Plan) {
			action = "plan corrected"
		}
		result, err = apply(cur, newPayer, remitDelta(postingID, date, old, nu), action)
	default:
		// Another payer. Take this payment off the old payer's check...
		var hasPrev bool
		_ = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM claim_line_variances WHERE superseded_by = $1)`, own.ID).Scan(&hasPrev)
		current, qerr := queryVariances(ctx, tx, `v.charge_id = $1 AND v.superseded_by = ''`, chargeID)
		if qerr != nil {
			return nil, qerr
		}
		var target *varianceRow
		for i := range current {
			if rowMatchesPayer(current[i], newPayer) {
				target = &current[i]
			}
		}
		if cur.ID == own.ID && !hasPrev && target == nil {
			// The usual case: this payment is the only one on its check, and the new payer has
			// none on this line. Move the check over whole.
			// compute() treats a current row of the same payer as earlier payments; there is none
			// for the new payer, so it sees this payment alone.
			c, cerr := s.compute(ctx, tx, cc, newPayer, contribAsRemit(postingID, date, nu))
			if cerr != nil {
				return nil, cerr
			}
			v := own
			v.InsuranceID, v.PayerName, v.PlanName = newPayer.InsuranceID, newPayer.Name, newPayer.Plan
			applyOutcome(&v, c.outcome, c.line, c.group)
			v.RateSnapshot = c.snapshot(c.outcome)
			if !c.line.Denied {
				v.DenialReason = ""
			} else {
				v.DenialReason = cleanText(nu.DenialReason, 300)
			}
			if v.WorkStatus == nil && needsWork(v.Status, v.ShortageCents) {
				v.WorkStatus = strp(WorkOpen)
			} else if v.WorkStatus != nil && !needsWork(v.Status, v.ShortageCents) && (*v.WorkStatus == WorkOpen || *v.WorkStatus == WorkAppealed) {
				v.WorkStatus = nil
			}
			if err := updateCalculated(ctx, tx, v); err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, `UPDATE claim_line_variances SET insurance_id=$2, payer_name=$3, paid_cents=$4, deductible_cents=$5,
				copay_cents=$6, coinsurance_cents=$7, adjustment_cents=$8, denial_reason=$9 WHERE id=$1`,
				v.ID, v.InsuranceID, v.PayerName, v.PaidCents, v.DeductibleCents, v.CopayCents, v.CoinsuranceCents, v.AdjustmentCents, v.DenialReason); err != nil {
				return nil, err
			}
			if err := addEvent(ctx, tx, v.ID, actor, "payer corrected", own.PayerName+" "+describeOutcome(own), v.PayerName+" "+describeOutcome(v), note); err != nil {
				return nil, err
			}
			if err := s.reevaluateSiblings(ctx, tx, c, actor, "bundle re-evaluated"); err != nil {
				return nil, err
			}
			result = &v
			break
		}
		if _, err = apply(cur, oldPayer, remitDelta(postingID, date, old, nil), "payment moved to another payer"); err != nil {
			return nil, err
		}
		// ...and add it to the new payer's.
		if target != nil {
			result, err = apply(*target, newPayer, contribAsRemit(postingID, date, nu), "payment moved from another payer")
		} else {
			result, err = s.insertMovedVariance(ctx, tx, cc, newPayer, postingID, date, nu, actor, note)
		}
	}
	if err != nil {
		return nil, err
	}
	return result, tx.Commit(ctx)
}

// insertMovedVariance starts a check for a payer that had none on this line, for a payment moved
// to it by a correction. Its posting id is the payment's with a suffix, because the payment's own
// id stays on the old payer's row (one row per payment and line).
func (s *Server) insertMovedVariance(ctx context.Context, tx pgx.Tx, cc chargeCtx, payer payerInfo, postingID, date string, nu *varianceContribution, actor, note string) (*varianceRow, error) {
	remit := contribAsRemit(postingID, date, nu)
	c, err := s.compute(ctx, tx, cc, payer, remit)
	if err != nil {
		return nil, err
	}
	v := varianceRow{ID: "CLV-" + newUID(), ChargeID: cc.ID, PatientID: cc.PatientID, ClaimID: cc.ClaimID, PostingID: postingID + "~" + newUID()[:6],
		AdjustmentPostingIDs: []string{}, BatchID: cc.BatchID, Source: "manual", PaymentDate: date, DOS: cc.DOS,
		InsuranceID: payer.InsuranceID, PayerName: payer.Name, PlanName: payer.Plan, Provider: cc.Provider, ProviderNPI: cc.NPI, CPT: cc.CPT,
		Modifier: strings.Join(cc.Modifiers, " "), POS: cc.POS, UnitsX100: cc.UnitsX100, BilledCents: cc.BilledCents,
		IsDemo: isDemoPatient(cc.PatientID), CreatedBy: actor}
	applyOutcome(&v, c.outcome, c.line, c.group)
	v.RateSnapshot = c.snapshot(c.outcome)
	if c.line.Denied {
		v.DenialReason = cleanText(nu.DenialReason, 300)
	}
	if needsWork(v.Status, v.ShortageCents) {
		v.WorkStatus = strp(WorkOpen)
		v.WorkOpenedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if err := insertVariance(ctx, tx, &v); err != nil {
		return nil, err
	}
	if err := addEvent(ctx, tx, v.ID, actor, "payment moved from another payer", "", describeOutcome(v), note); err != nil {
		return nil, err
	}
	if err := s.reevaluateSiblings(ctx, tx, c, actor, "bundle re-evaluated"); err != nil {
		return nil, err
	}
	return &v, nil
}
