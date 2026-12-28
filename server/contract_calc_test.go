package main

import "testing"

func cents(t *testing.T, s string) int64 {
	t.Helper()
	c, ok := parseCents(s)
	if !ok {
		t.Fatalf("parseCents(%q) failed", s)
	}
	return c
}

func fixedRate(id, ins, cpt string, amount int64, start, end string) rateDef {
	return rateDef{ID: id, InsuranceID: ins, CPT: cpt, Type: "fixed", AmountCents: amount, UnitBasis: "per_unit", Start: start, End: end, Active: true}
}

func paidLine(key, cpt string, billed, allowed, paid, ded, copay, coins int64) varianceLine {
	a := allowed
	return varianceLine{Key: key, DOS: "2026-03-10", InsuranceID: "INS1", Plan: "Gold PPO", CPT: cpt, UnitsX100: 100,
		BilledCents: billed, Posted: true, AllowedCents: &a, PaidCents: paid, DeductibleCents: ded, CopayCents: copay, CoinsCents: coins}
}

var defaultTol = tolerance{Cents: 1}

func one(t *testing.T, l varianceLine, rates []rateDef, bundles []bundleDef) lineOutcome {
	t.Helper()
	out := evaluateGroup([]varianceLine{l}, rates, bundles, defaultTol)
	if len(out) != 1 {
		t.Fatalf("want 1 outcome, got %d", len(out))
	}
	return out[0]
}

func TestParseCents(t *testing.T) {
	cases := map[string]int64{
		"12.34": 1234, "12": 1200, "$1,234.5": 123450, "-3.10": -310, ".5": 50, "(4.00)": -400,
		"12.3400": 1234, "0": 0, "": 0,
	}
	for in, want := range cases {
		got, ok := parseCents(in)
		if !ok || got != want {
			t.Errorf("parseCents(%q) = %d,%v want %d", in, got, ok, want)
		}
	}
	for _, bad := range []string{"12.345", "abc", "1.2.3", "-", "1e5"} {
		if _, ok := parseCents(bad); ok {
			t.Errorf("parseCents(%q) should fail", bad)
		}
	}
	if c, ok := parseCents(19.99); !ok || c != 1999 {
		t.Errorf("float 19.99 -> %d", c)
	}
	if c, ok := parseCents(33.33 * 3); !ok || c != 9999 {
		t.Errorf("float noise should round to the cent, got %d", c)
	}
	if bp, ok := parsePercentBP("115.5%"); !ok || bp != 11550 {
		t.Errorf("percent -> %d", bp)
	}
}

// 1. Contracted $100, allowed $100, paid $80, patient $20 -> paid correctly.
func TestAcceptance1PaidCorrectly(t *testing.T) {
	rates := []rateDef{fixedRate("R1", "INS1", "99213", 10000, "2026-01-01", "")}
	o := one(t, paidLine("A", "99213", 15000, 10000, 8000, 0, 2000, 0), rates, nil)
	if o.Status != VarCorrect || *o.VarianceCents != 0 || o.ShortageCents != 0 {
		t.Fatalf("got %+v", o)
	}
	if *o.ExpectedAdjCents != 5000 {
		t.Errorf("expected adjustment %d", *o.ExpectedAdjCents)
	}
}

// 2. Allowed $85, paid $85 -> underpaid $15.
func TestAcceptance2Underpaid(t *testing.T) {
	rates := []rateDef{fixedRate("R1", "INS1", "99213", 10000, "2026-01-01", "")}
	o := one(t, paidLine("A", "99213", 15000, 8500, 8500, 0, 0, 0), rates, nil)
	if o.Status != VarUnderpaid || *o.VarianceCents != -1500 {
		t.Fatalf("got %s %d", o.Status, *o.VarianceCents)
	}
	if *o.VarianceBP != -1500 { // -15.00%
		t.Errorf("variance pct %d", *o.VarianceBP)
	}
}

// 3. Allowed $120 -> overpaid $20.
func TestAcceptance3Overpaid(t *testing.T) {
	rates := []rateDef{fixedRate("R1", "INS1", "99213", 10000, "2026-01-01", "")}
	o := one(t, paidLine("A", "99213", 15000, 12000, 12000, 0, 0, 0), rates, nil)
	if o.Status != VarOverpaid || *o.VarianceCents != 2000 {
		t.Fatalf("got %s %d", o.Status, *o.VarianceCents)
	}
}

// 4. No rate -> no contract rate with the warning.
func TestAcceptance4NoRate(t *testing.T) {
	rates := []rateDef{fixedRate("R1", "INS2", "99213", 10000, "2026-01-01", "")} // other payer
	o := one(t, paidLine("A", "99213", 15000, 9000, 9000, 0, 0, 0), rates, nil)
	if o.Status != VarNoRate || o.ExpectedCents != nil || o.Note == "" {
		t.Fatalf("got %+v", o)
	}
}

// 5. Bundle $150, allowed $130 -> underpaid $20; allocation adds up to $150.
func TestAcceptance5Bundle(t *testing.T) {
	rates := []rateDef{
		fixedRate("R1", "INS1", "99213", 10000, "2026-01-01", ""),
		fixedRate("R2", "INS1", "93000", 5000, "2026-01-01", ""),
		fixedRate("R3", "INS1", "36415", 1000, "2026-01-01", ""),
	}
	bundles := []bundleDef{{ID: "B1", Name: "Annual visit", InsuranceID: "INS1", AmountCents: 15000, Start: "2026-01-01", Active: true,
		Items: []bundleItemDef{{CPT: "99213", Required: true}, {CPT: "93000", Required: true}, {CPT: "36415", Required: false}}}}
	lines := []varianceLine{
		paidLine("A", "99213", 20000, 8000, 8000, 0, 0, 0),
		paidLine("B", "93000", 9000, 4000, 4000, 0, 0, 0),
		paidLine("C", "36415", 2000, 1000, 1000, 0, 0, 0),
	}
	out := evaluateGroup(lines, rates, bundles, defaultTol)
	if len(out) != 3 {
		t.Fatalf("outcomes %d", len(out))
	}
	var sum int64
	for _, o := range out {
		if !o.Bundled || o.BundleName != "Annual visit" || o.Status != VarUnderpaid {
			t.Fatalf("line %s: %+v", o.Key, o)
		}
		sum += *o.ExpectedCents
	}
	if sum != 15000 {
		t.Fatalf("allocation sums to %d", sum)
	}
	// Weights 100:50:10 of 150.00 -> 93.75, 46.88, 9.37 (largest remainder).
	if *out[0].ExpectedCents != 9375 || *out[1].ExpectedCents != 4688 || *out[2].ExpectedCents != 937 {
		t.Errorf("allocation %d %d %d", *out[0].ExpectedCents, *out[1].ExpectedCents, *out[2].ExpectedCents)
	}
	var v int64
	for _, o := range out {
		v += *o.VarianceCents
	}
	if v != -2000 {
		t.Errorf("group variance %d", v)
	}
}

// 6. A partial bundle does not apply; each line uses its own rate and the note says why.
func TestAcceptance6PartialBundle(t *testing.T) {
	rates := []rateDef{fixedRate("R1", "INS1", "99213", 10000, "2026-01-01", "")}
	bundles := []bundleDef{{ID: "B1", Name: "Annual visit", InsuranceID: "INS1", AmountCents: 15000, Start: "2026-01-01", Active: true,
		Items: []bundleItemDef{{CPT: "99213", Required: true}, {CPT: "93000", Required: true}}}}
	o := one(t, paidLine("A", "99213", 20000, 10000, 10000, 0, 0, 0), rates, bundles)
	if o.Bundled || o.Status != VarCorrect {
		t.Fatalf("got %+v", o)
	}
	if o.Note == "" {
		t.Error("partial bundle should explain itself")
	}
}

// 7. The rate in force on the date of service is used.
func TestAcceptance7EffectiveDate(t *testing.T) {
	rates := []rateDef{
		fixedRate("OLD", "INS1", "99213", 9000, "2025-01-01", "2025-12-31"),
		fixedRate("NEW", "INS1", "99213", 10000, "2026-01-01", ""),
	}
	l := paidLine("A", "99213", 15000, 9000, 9000, 0, 0, 0)
	l.DOS = "2025-06-01"
	o := one(t, l, rates, nil)
	if o.Rate == nil || o.Rate.ID != "OLD" || o.Status != VarCorrect {
		t.Fatalf("2025 DOS: %+v", o)
	}
	l.DOS = "2026-01-01"
	o = one(t, l, rates, nil)
	if o.Rate.ID != "NEW" || o.Status != VarUnderpaid {
		t.Fatalf("2026 DOS: %+v", o)
	}
	l.DOS = "2024-12-31"
	if o = one(t, l, rates, nil); o.Status != VarNoRate {
		t.Fatalf("before any rate: %s", o.Status)
	}
}

// 8. $50 per unit x 3 units = $150; a per-visit rate ignores units.
func TestAcceptance8Units(t *testing.T) {
	rates := []rateDef{fixedRate("R1", "INS1", "97110", 5000, "2026-01-01", "")}
	l := paidLine("A", "97110", 30000, 15000, 15000, 0, 0, 0)
	l.UnitsX100 = 300
	o := one(t, l, rates, nil)
	if *o.ExpectedCents != 15000 || o.Status != VarCorrect {
		t.Fatalf("got %d %s", *o.ExpectedCents, o.Status)
	}
	rates[0].UnitBasis = "per_visit"
	if o = one(t, l, rates, nil); *o.ExpectedCents != 5000 {
		t.Fatalf("per visit %d", *o.ExpectedCents)
	}
}

// 9. A one-cent difference is within the default tolerance; two cents is not.
func TestAcceptance9Tolerance(t *testing.T) {
	rates := []rateDef{fixedRate("R1", "INS1", "99213", 10000, "2026-01-01", "")}
	if o := one(t, paidLine("A", "99213", 15000, 9999, 9999, 0, 0, 0), rates, nil); o.Status != VarCorrect {
		t.Fatalf("1 cent: %s", o.Status)
	}
	if o := one(t, paidLine("A", "99213", 15000, 9998, 9998, 0, 0, 0), rates, nil); o.Status != VarUnderpaid {
		t.Fatalf("2 cents: %s", o.Status)
	}
	// 1% tolerance covers $1.00 on $100.
	out := evaluateGroup([]varianceLine{paidLine("A", "99213", 15000, 9900, 9900, 0, 0, 0)}, rates, nil, tolerance{Cents: 1, BP: 100})
	if out[0].Status != VarCorrect {
		t.Fatalf("1%%: %s", out[0].Status)
	}
}

func TestShortageAndDerivedAllowed(t *testing.T) {
	rates := []rateDef{fixedRate("R1", "INS1", "99213", 10000, "2026-01-01", "")}
	o := one(t, paidLine("A", "99213", 15000, 10000, 7000, 0, 2000, 0), rates, nil)
	if o.Status != VarCorrect || o.ShortageCents != 1000 {
		t.Fatalf("shortage: %+v", o)
	}
	l := paidLine("A", "99213", 15000, 0, 6000, 1000, 1000, 1000)
	l.AllowedCents = nil
	o = one(t, l, rates, nil)
	if !o.AllowedDerived || o.AllowedCents != 9000 || o.Status != VarUnderpaid {
		t.Fatalf("derived: %+v", o)
	}
}

func TestDeniedIsNotUnderpaid(t *testing.T) {
	rates := []rateDef{fixedRate("R1", "INS1", "99213", 10000, "2026-01-01", "")}
	l := paidLine("A", "99213", 15000, 0, 0, 0, 0, 0)
	if o := one(t, l, rates, nil); o.Status != VarDenied {
		t.Fatalf("zero/zero: %s", o.Status)
	}
	l = paidLine("A", "99213", 15000, 10000, 0, 0, 0, 0)
	l.Denied = true
	if o := one(t, l, rates, nil); o.Status != VarDenied {
		t.Fatalf("flagged: %s", o.Status)
	}
}

func TestRateSpecificity(t *testing.T) {
	all := fixedRate("ALL", "INS1", "99213", 9000, "2026-01-01", "")
	plan := fixedRate("PLAN", "INS1", "99213", 10000, "2026-01-01", "")
	plan.Plan = "gold  ppo" // case and spacing do not matter
	mod := fixedRate("MOD", "INS1", "99213", 11000, "2026-01-01", "")
	mod.Modifier = "25"
	rates := []rateDef{all, plan, mod}
	l := paidLine("A", "99213", 15000, 10000, 10000, 0, 0, 0)
	if r := selectRate(rates, l); r == nil || r.ID != "PLAN" {
		t.Fatalf("plan should beat all-plans and modifier rate needs the modifier: %+v", r)
	}
	l.Plan = "Silver HMO"
	l.Modifiers = []string{"25"}
	if r := selectRate(rates, l); r == nil || r.ID != "MOD" {
		t.Fatalf("modifier rate: %+v", r)
	}
	rates[2].Active = false
	if r := selectRate(rates, l); r.ID != "ALL" {
		t.Fatalf("inactive rate used: %+v", r)
	}
}

func TestPercentRates(t *testing.T) {
	r := rateDef{ID: "P", InsuranceID: "INS1", CPT: "99213", Type: "pct_medicare", MedicareCents: 8000, PercentBP: 11550, UnitBasis: "per_unit", Start: "2026-01-01", Active: true}
	l := paidLine("A", "99213", 15000, 9240, 9240, 0, 0, 0)
	if e := rateExpected(r, l); e != 9240 {
		t.Fatalf("115.5%% of 80.00 = %d", e)
	}
	r = rateDef{Type: "pct_billed", PercentBP: 6000}
	l.UnitsX100 = 300
	if e := rateExpected(r, l); e != 9000 { // units already in billed
		t.Fatalf("60%% of billed = %d", e)
	}
}

func TestBundlePendingUntilAllPosted(t *testing.T) {
	bundles := []bundleDef{{ID: "B1", Name: "Visit", InsuranceID: "INS1", AmountCents: 15000, Start: "2026-01-01", Active: true,
		Items: []bundleItemDef{{CPT: "99213", Required: true}, {CPT: "93000", Required: true}}}}
	lines := []varianceLine{paidLine("A", "99213", 20000, 10000, 10000, 0, 0, 0), paidLine("B", "93000", 9000, 0, 0, 0, 0, 0)}
	lines[1].Posted, lines[1].AllowedCents = false, nil
	out := evaluateGroup(lines, nil, bundles, defaultTol)
	if len(out) != 1 || out[0].Status != VarBundlePending || !out[0].Bundled {
		t.Fatalf("got %+v", out)
	}
}

func TestAllocateCents(t *testing.T) {
	cases := []struct {
		total   int64
		weights []int64
	}{
		{10000, []int64{1, 1, 1}}, {1, []int64{5, 5}}, {15000, []int64{0, 0}}, {999, []int64{3, 0, 7}}, {-500, []int64{1, 2}},
	}
	for _, c := range cases {
		got := allocateCents(c.total, c.weights)
		var s int64
		for _, g := range got {
			s += g
		}
		if c.total >= 0 && s != c.total {
			t.Errorf("allocate %d %v -> %v sums %d", c.total, c.weights, got, s)
		}
	}
	if got := allocateCents(10000, []int64{1, 1, 1}); got[0] != 3334 || got[1] != 3333 {
		t.Errorf("thirds %v", got)
	}
	if got := allocateCents(15000, []int64{0, 0}); got[0] != 15000 {
		t.Errorf("no weights %v", got)
	}
}
