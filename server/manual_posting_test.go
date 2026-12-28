package main

import "testing"

func TestCPDisplayStatus(t *testing.T) {
	cases := []struct {
		status        string
		total, posted int64
		want          string
	}{
		{"open", 100000, 95000, cpStatusOpen},
		{"open", 120000, 120000, cpStatusBalanced},
		{"open", 90000, 95000, cpStatusOverposted},
		{"open", 0, 0, cpStatusBalanced},
		{"closed", 100000, 95000, cpStatusClosed},
	}
	for _, c := range cases {
		if got := cpDisplayStatus(c.status, c.total, c.posted); got != c.want {
			t.Errorf("cpDisplayStatus(%s, %d, %d) = %s, want %s", c.status, c.total, c.posted, got, c.want)
		}
	}
}

func TestCPCloseDecision(t *testing.T) {
	cases := []struct {
		name          string
		total, posted int64
		unapplied     bool
		manager       bool
		reason        string
		want          string
	}{
		{"balanced closes", 120000, 120000, false, false, "", ""},
		{"overposted never closes", 100000, 120000, true, true, "x", "overposted"},
		{"remaining needs a choice", 100000, 95000, false, true, "", "remaining"},
		{"biller cannot close unapplied", 100000, 95000, true, false, "short pay", "forbidden"},
		{"manager needs a reason", 100000, 95000, true, true, " ", "reason"},
		{"manager closes unapplied with reason", 100000, 95000, true, true, "payer recoupment", ""},
	}
	for _, c := range cases {
		if got, _ := cpCloseDecision(c.total, c.posted, c.unapplied, c.manager, c.reason); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestCPHeaderReasonRequired(t *testing.T) {
	old := cpHeader{TotalCents: 100000, CheckNumber: "12345", CheckDate: "2026-12-01", PostingDate: "2026-12-27", Notes: "a"}
	notes := old
	notes.Notes = "b"
	total := old
	total.TotalCents = 120000
	num := old
	num.CheckNumber = "12346"
	sameNum := old
	sameNum.CheckNumber = "12345"
	date := old
	date.CheckDate = "2026-12-02"
	if cpHeaderReasonRequired(0, old, total) {
		t.Error("no lines: no reason needed")
	}
	if cpHeaderReasonRequired(3, old, notes) {
		t.Error("notes never need a reason")
	}
	for name, nu := range map[string]cpHeader{"total": total, "number": num, "date": date} {
		if !cpHeaderReasonRequired(3, old, nu) {
			t.Errorf("%s change with lines should need a reason", name)
		}
	}
	if cpHeaderReasonRequired(3, old, sameNum) {
		t.Error("unchanged number should not need a reason")
	}
}

func TestCPValidateAmounts(t *testing.T) {
	if errs := cpValidateAmounts(cpAmounts{Paid: -100}, "", ""); len(errs) == 0 {
		t.Error("negative paid must be refused")
	}
	if errs := cpValidateAmounts(cpAmounts{Paid: 100, OtherAdj: 50}, "", ""); len(errs) == 0 {
		t.Error("other adjustment needs a reason")
	}
	if errs := cpValidateAmounts(cpAmounts{}, "", ""); len(errs) == 0 {
		t.Error("an empty line must be refused")
	}
	if errs := cpValidateAmounts(cpAmounts{}, "", "CO-50"); len(errs) != 0 {
		t.Errorf("a $0 denial is a valid line: %v", errs)
	}
	if errs := cpValidateAmounts(cpAmounts{Allowed: i64(10000), Paid: 8000, Copay: 2000, Contractual: 5000}, "", ""); len(errs) != 0 {
		t.Errorf("valid line refused: %v", errs)
	}
}

func TestCPSumMismatch(t *testing.T) {
	if cpSumMismatch(cpAmounts{Allowed: i64(10000), Paid: 8000, Ded: 1000, Copay: 500, Coins: 500}) {
		t.Error("paid + PR = allowed is not a mismatch")
	}
	if !cpSumMismatch(cpAmounts{Allowed: i64(10000), Paid: 8000}) {
		t.Error("paid below allowed with no PR is a mismatch")
	}
	if cpSumMismatch(cpAmounts{Paid: 8000}) {
		t.Error("no allowed amount: nothing to compare")
	}
}

func TestCPAdjustmentLimit(t *testing.T) {
	if got := cpAdjustmentLimit(50000, 40000); got != 10000 {
		t.Errorf("got %d", got)
	}
	if got := cpAdjustmentLimit(30000, 40000); got != 0 {
		t.Errorf("overpaid line leaves no room to adjust, got %d", got)
	}
}

func TestCPUnconfirmed(t *testing.T) {
	ws := []cpWarning{{"sum", "a"}, {"duplicate", "b"}, {"otherPayer", "c"}}
	left := cpUnconfirmed(ws, []string{"sum", "otherPayer"})
	if len(left) != 1 || left[0].Code != "duplicate" {
		t.Errorf("got %v", left)
	}
}

// The acceptance example: one UHC check paying commercial and Medicare plans.
func TestCPSubtotalsByPlan(t *testing.T) {
	lines := []cpLine{
		{Status: "posted", InsuranceID: "UHC", PayerName: "UnitedHealthcare", PlanName: "UHC Choice Plus", PaidCents: 40000},
		{Status: "posted", InsuranceID: "UHC", PayerName: "UnitedHealthcare", PlanName: "UHC Choice Plus", PaidCents: 35000},
		{Status: "posted", InsuranceID: "UHC", PayerName: "UnitedHealthcare", PlanName: "uhc  choice plus", PaidCents: 20000},
		{Status: "posted", InsuranceID: "UHC", PayerName: "UnitedHealthcare", PlanName: "UHC Medicare", PaidCents: 25000, CopayCents: 1000},
		{Status: "reversed", InsuranceID: "UHC", PayerName: "UnitedHealthcare", PlanName: "UHC Medicare", PaidCents: 99900},
	}
	subs, tot := cpSubtotals(lines)
	if tot.PaidCents != 120000 || tot.Lines != 4 || tot.ReversedLines != 1 {
		t.Fatalf("totals %+v", tot)
	}
	if len(subs) != 2 {
		t.Fatalf("want 2 plans, got %+v", subs)
	}
	got := map[string]int64{}
	for _, s := range subs {
		got[normPlan(s.PlanName)] = s.PaidCents
	}
	if got["uhc choice plus"] != 95000 || got["uhc medicare"] != 25000 {
		t.Errorf("subtotals %v", got)
	}
}

func TestPayerPlanLabel(t *testing.T) {
	if got := payerPlanLabel("UnitedHealthcare", "UHC Medicare"); got != "UnitedHealthcare — UHC Medicare" {
		t.Error(got)
	}
	if got := payerPlanLabel("Aetna", ""); got != "Aetna" {
		t.Error(got)
	}
	if got := payerPlanLabel("Aetna", "aetna"); got != "Aetna" {
		t.Error(got)
	}
}

func TestRemitDelta(t *testing.T) {
	old := &varianceContribution{Paid: 40000, Ded: 0, Copay: 2000, Adj: 8000, Allowed: i64(42000)}
	nu := &varianceContribution{Paid: 38000, Ded: 0, Copay: 4000, Adj: 8000, Allowed: i64(42000)}
	d := remitDelta("P1", "2026-12-27", old, nu)
	if d.PaidCents != -2000 || d.Copay != 2000 || d.Adj != 0 || d.Allowed == nil || *d.Allowed != 0 {
		t.Errorf("delta %+v", d)
	}
	r := remitDelta("P1", "2026-12-27", old, nil)
	if r.PaidCents != -40000 || r.Copay != -2000 || r.Adj != -8000 || r.Allowed == nil || *r.Allowed != -42000 {
		t.Errorf("reversal %+v", r)
	}
}

func TestCPDOB(t *testing.T) {
	for in, want := range map[string]string{"1956-03-04": "1956-03-04", "3/4/1956": "1956-03-04", "03/04/1956": "1956-03-04"} {
		if got, ok := cpDOB(in); !ok || got != want {
			t.Errorf("cpDOB(%q) = %q %v", in, got, ok)
		}
	}
	if _, ok := cpDOB("smith"); ok {
		t.Error("a name is not a date")
	}
}

// A line reversed on a check posting no longer counts on a patient statement: not its payment,
// and not the copay it reported.
func TestStatementSkipsReversedCheckLine(t *testing.T) {
	raw := []byte(`[{"id":"a","field":"paid","type":"Insurance Credit","amount":100,"debited":100,"copay":"20.00","reversed":true,"checkPostingId":"MP1"},
		{"id":"b","type":"Debit","amount":100,"reversalOf":"a"},
		{"id":"c","field":"paid","type":"Insurance Credit","amount":50,"debited":0,"copay":"10.00","checkPostingId":"MP1"}]`)
	s, err := splitPostings(raw)
	if err != nil {
		t.Fatal(err)
	}
	if s.insurancePaid != 5000 || s.copay != 1000 {
		t.Errorf("got %+v", s)
	}
}
