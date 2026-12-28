package main

import (
	"encoding/json"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"strings"
)

// Contracted-rate variance: the arithmetic, with no database in sight, so every rule can be tested
// on its own (contract_calc_test.go).
//
// All money is int64 cents and all percentages are int64 hundredths of a percent ("bp" here means
// 1/100 of a percent: 11550 = 115.50%). Nothing in this file uses floating point.

const (
	VarUnderpaid     = "UNDERPAID"
	VarOverpaid      = "OVERPAID"
	VarCorrect       = "PAID_CORRECTLY"
	VarNoRate        = "NO_CONTRACT_RATE"
	VarDenied        = "DENIED"
	VarBundlePending = "BUNDLE_PENDING"
)

// ---------- money ----------

// parseCents reads an amount as the browser, a CSV file or an 835 writes it: "12.34", "12",
// "$1,234.5", "-3.10", or a JSON number. More than two decimals is refused rather than rounded,
// because a value like 12.345 in a fee schedule is a typo worth seeing.
func parseCents(v any) (int64, bool) {
	var s string
	switch x := v.(type) {
	case nil:
		return 0, true
	case string:
		s = x
	case json.Number:
		s = x.String()
	case float64:
		// JSON numbers decode as float64, and browser arithmetic leaves values like
		// 99.99000000000001. Formatting to two decimals rounds that in decimal, with no float
		// multiplication, and the string is then read like any other.
		s = strconv.FormatFloat(x, 'f', 2, 64)
	case int:
		return int64(x) * 100, true
	case int64:
		return x * 100, true
	default:
		return 0, false
	}
	s = strings.TrimSpace(strings.NewReplacer("$", "", ",", "", " ", "").Replace(s))
	if s == "" {
		return 0, true
	}
	neg := false
	if strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") { // accounting negative
		neg, s = true, s[1:len(s)-1]
	}
	if strings.HasPrefix(s, "-") {
		neg, s = !neg, s[1:]
	} else if strings.HasPrefix(s, "+") {
		s = s[1:]
	}
	whole, frac, hasDot := strings.Cut(s, ".")
	if whole == "" && (!hasDot || frac == "") {
		return 0, false
	}
	if len(frac) > 2 {
		// Trailing zeros beyond the cents are harmless ("12.3400" from a spreadsheet).
		if strings.Trim(frac[2:], "0") != "" {
			return 0, false
		}
		frac = frac[:2]
	}
	for len(frac) < 2 {
		frac += "0"
	}
	if whole == "" {
		whole = "0"
	}
	for _, c := range whole + frac {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	if len(whole) > 13 { // well beyond any real charge; keeps the int64 arithmetic far from overflow
		return 0, false
	}
	w, _ := strconv.ParseInt(whole, 10, 64)
	f, _ := strconv.ParseInt(frac, 10, 64)
	c := w*100 + f
	if neg {
		c = -c
	}
	return c, true
}

// parsePercentBP reads "115.5", "115.50%", "80" as hundredths of a percent.
func parsePercentBP(v any) (int64, bool) {
	if s, ok := v.(string); ok {
		v = strings.TrimSuffix(strings.TrimSpace(s), "%")
	}
	c, ok := parseCents(v) // same two-decimal grammar: 115.50 -> 11550
	if !ok || c < 0 {
		return 0, false
	}
	return c, true
}

// parseUnitsX100 reads a unit count, which may be fractional ("1.5"), as hundredths.
func parseUnitsX100(v any) (int64, bool) {
	c, ok := parseCents(v)
	if !ok || c < 0 {
		return 0, false
	}
	return c, true
}

func centsString(c int64) string {
	sign := ""
	if c < 0 {
		sign, c = "-", -c
	}
	return fmt.Sprintf("%s%d.%02d", sign, c/100, c%100)
}

func centsDollars(c int64) string {
	neg := c < 0
	if neg {
		c = -c
	}
	whole := strconv.FormatInt(c/100, 10)
	var b strings.Builder
	for i, d := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(d)
	}
	out := fmt.Sprintf("$%s.%02d", b.String(), c%100)
	if neg {
		return "-" + out
	}
	return out
}

func bpPercent(bp int64) string {
	sign := ""
	if bp < 0 {
		sign, bp = "-", -bp
	}
	return fmt.Sprintf("%s%d.%02d%%", sign, bp/100, bp%100)
}

// mulDivRound returns a*b/d rounded half away from zero, without overflow.
func mulDivRound(a, b, d int64) int64 {
	if d == 0 {
		return 0
	}
	n := new(big.Int).Mul(big.NewInt(a), big.NewInt(b))
	den := big.NewInt(d)
	neg := (n.Sign() < 0) != (den.Sign() < 0)
	n.Abs(n)
	den.Abs(den)
	q, r := new(big.Int).QuoRem(n, den, new(big.Int))
	if new(big.Int).Mul(r, big.NewInt(2)).Cmp(den) >= 0 {
		q.Add(q, big.NewInt(1))
	}
	if neg {
		q.Neg(q)
	}
	return q.Int64()
}

// allocateCents splits total across weights in proportion, by largest remainder, so the parts
// always add up to exactly total. With no usable weight everything goes to the first part.
func allocateCents(total int64, weights []int64) []int64 {
	out := make([]int64, len(weights))
	if len(weights) == 0 {
		return out
	}
	var sum int64
	for _, w := range weights {
		if w > 0 {
			sum += w
		}
	}
	if sum <= 0 {
		out[0] = total
		return out
	}
	type rem struct {
		i int
		r *big.Int
	}
	rems := make([]rem, 0, len(weights))
	var given int64
	bt, bs := big.NewInt(total), big.NewInt(sum)
	for i, w := range weights {
		if w <= 0 {
			rems = append(rems, rem{i, big.NewInt(-1)})
			continue
		}
		q, r := new(big.Int).QuoRem(new(big.Int).Mul(bt, big.NewInt(w)), bs, new(big.Int))
		out[i] = q.Int64()
		given += out[i]
		rems = append(rems, rem{i, r})
	}
	sort.SliceStable(rems, func(a, b int) bool { return rems[a].r.Cmp(rems[b].r) > 0 })
	left := total - given
	for k := 0; left > 0 && k < len(rems); k++ {
		if rems[k].r.Sign() < 0 {
			continue
		}
		out[rems[k].i]++
		left--
	}
	return out
}

// ---------- definitions ----------

type rateDef struct {
	ID            string `json:"id"`
	InsuranceID   string `json:"insuranceId"`
	Plan          string `json:"planName"`
	CPT           string `json:"cpt"`
	Modifier      string `json:"modifier"`
	POS           string `json:"pos"`
	NPI           string `json:"providerNpi"`
	Type          string `json:"rateType"`
	AmountCents   int64  `json:"amountCents"`
	MedicareCents int64  `json:"medicareCents"`
	PercentBP     int64  `json:"percentBp"`
	UnitBasis     string `json:"unitBasis"`
	Start         string `json:"effectiveStart"`
	End           string `json:"effectiveEnd"`
	Active        bool   `json:"active"`
}

type bundleItemDef struct {
	CPT      string `json:"cpt"`
	Modifier string `json:"modifier"`
	Required bool   `json:"required"`
	MinUnits int64  `json:"minUnitsX100"`
	MaxUnits int64  `json:"maxUnitsX100"`
}

type bundleDef struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	InsuranceID string          `json:"insuranceId"`
	Plan        string          `json:"planName"`
	NPI         string          `json:"providerNpi"`
	POS         string          `json:"pos"`
	AmountCents int64           `json:"amountCents"`
	Start       string          `json:"effectiveStart"`
	End         string          `json:"effectiveEnd"`
	Active      bool            `json:"active"`
	Items       []bundleItemDef `json:"items"`
}

type tolerance struct {
	Cents int64
	BP    int64
}

// varianceLine is one claim line (charge) as seen by one payer.
type varianceLine struct {
	Key         string
	DOS         string
	InsuranceID string
	Plan        string
	NPI         string
	POS         string
	CPT         string
	Modifiers   []string
	UnitsX100   int64
	BilledCents int64

	// Posted is false for a line of the same visit that this payer has not paid yet. It still
	// counts towards matching a bundle, but gets no outcome of its own.
	Posted          bool
	AllowedCents    *int64
	PaidCents       int64
	DeductibleCents int64
	CopayCents      int64
	CoinsCents      int64
	AdjustmentCents int64
	Denied          bool
}

func (l varianceLine) patientResp() int64 { return l.DeductibleCents + l.CopayCents + l.CoinsCents }

type lineOutcome struct {
	Key                 string
	Status              string
	ExpectedCents       *int64
	AllowedCents        int64
	AllowedDerived      bool
	PatientRespCents    int64
	ExpectedAdjCents    *int64
	VarianceCents       *int64
	VarianceBP          *int64
	ShortageCents       int64
	Bundled             bool
	BundleID            string
	BundleName          string
	BundleExpectedCents *int64
	Rate                *rateDef
	Note                string
}

// ---------- matching ----------

func normCode(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

func normPlan(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }

func effectiveOn(start, end, day string) bool {
	return start != "" && start <= day && (end == "" || day <= end)
}

func hasModifier(mods []string, m string) bool {
	m = normCode(m)
	if m == "" {
		return true
	}
	for _, x := range mods {
		if normCode(x) == m {
			return true
		}
	}
	return false
}

// selectRate picks the contracted rate for a line by date of service. Of the rates that fit, the
// most specific wins: an exact plan over "all plans", then provider, then modifier, then place of
// service. The overlap check on save makes a remaining tie impossible for rates with the same key;
// the latest start date then id settle anything else deterministically.
func selectRate(rates []rateDef, l varianceLine) *rateDef {
	var best *rateDef
	bestScore := -1
	for i := range rates {
		r := &rates[i]
		if !r.Active || r.InsuranceID == "" || r.InsuranceID != l.InsuranceID || normCode(r.CPT) != normCode(l.CPT) {
			continue
		}
		if !effectiveOn(r.Start, r.End, l.DOS) {
			continue
		}
		score := 0
		if p := normPlan(r.Plan); p != "" {
			if p != normPlan(l.Plan) {
				continue
			}
			score += 8
		}
		if n := strings.TrimSpace(r.NPI); n != "" {
			if n != strings.TrimSpace(l.NPI) {
				continue
			}
			score += 4
		}
		if normCode(r.Modifier) != "" {
			if !hasModifier(l.Modifiers, r.Modifier) {
				continue
			}
			score += 2
		}
		if normCode(r.POS) != "" {
			if normCode(r.POS) != normCode(l.POS) {
				continue
			}
			score++
		}
		if best == nil || score > bestScore ||
			(score == bestScore && (r.Start > best.Start || (r.Start == best.Start && r.ID < best.ID))) {
			best, bestScore = r, score
		}
	}
	return best
}

// rateExpected is the contracted allowed amount for a line under a rate.
func rateExpected(r rateDef, l varianceLine) int64 {
	var base int64
	switch r.Type {
	case "pct_billed":
		// Already the whole line: the billed amount includes the units.
		return mulDivRound(l.BilledCents, r.PercentBP, 10000)
	case "pct_medicare":
		base = mulDivRound(r.MedicareCents, r.PercentBP, 10000)
	default:
		base = r.AmountCents
	}
	if r.UnitBasis == "per_visit" {
		return base
	}
	units := l.UnitsX100
	if units <= 0 {
		units = 100
	}
	return mulDivRound(base, units, 100)
}

func withinTolerance(variance, expected int64, tol tolerance) bool {
	v := variance
	if v < 0 {
		v = -v
	}
	if v <= tol.Cents {
		return true
	}
	return tol.BP > 0 && expected > 0 && v*10000 <= tol.BP*expected
}

func classify(expected, allowed int64, tol tolerance) string {
	v := allowed - expected
	switch {
	case withinTolerance(v, expected, tol):
		return VarCorrect
	case v < 0:
		return VarUnderpaid
	default:
		return VarOverpaid
	}
}

func i64(v int64) *int64 { return &v }

// baseOutcome fills the parts every outcome shares: allowed (as given, or paid plus patient
// responsibility when the EOB amount was not entered) and any payment shortage.
func baseOutcome(l varianceLine, tol tolerance) lineOutcome {
	o := lineOutcome{Key: l.Key, PatientRespCents: l.patientResp()}
	if l.AllowedCents != nil {
		o.AllowedCents = *l.AllowedCents
		// Paid plus what the patient owes should make up the allowed amount. Less is a shortage
		// in its own right, whatever the allowed amount itself says about the contract.
		if short := o.AllowedCents - l.PaidCents - o.PatientRespCents; short > tol.Cents {
			o.ShortageCents = short
		}
	} else {
		o.AllowedCents = l.PaidCents + o.PatientRespCents
		o.AllowedDerived = true
	}
	return o
}

func (o *lineOutcome) setExpected(expected int64, billed int64, tol tolerance) {
	o.ExpectedCents = i64(expected)
	o.ExpectedAdjCents = i64(billed - expected)
	v := o.AllowedCents - expected
	o.VarianceCents = i64(v)
	if expected != 0 {
		o.VarianceBP = i64(mulDivRound(v, 10000, expected))
	}
	o.Status = classify(expected, o.AllowedCents, tol)
}

type bundleMatch struct {
	b             *bundleDef
	lines         []int
	requiredTotal int
}

// matchBundle assigns the group's lines to a bundle's items. ok is true only when every required
// code is present; missing lists the required codes that are not.
func matchBundle(b *bundleDef, lines []varianceLine) (m bundleMatch, ok bool, missing []string, anyRequired bool) {
	m.b = b
	used := map[int]bool{}
	items := append([]bundleItemDef(nil), b.Items...)
	sort.SliceStable(items, func(i, j int) bool { return items[i].Required && !items[j].Required })
	for _, it := range items {
		if it.Required {
			m.requiredTotal++
		}
		found := -1
		for i, l := range lines {
			if used[i] || normCode(l.CPT) != normCode(it.CPT) || !hasModifier(l.Modifiers, it.Modifier) {
				continue
			}
			if p := normCode(b.POS); p != "" && normCode(l.POS) != p {
				continue
			}
			u := l.UnitsX100
			if u <= 0 {
				u = 100
			}
			if (it.MinUnits > 0 && u < it.MinUnits) || (it.MaxUnits > 0 && u > it.MaxUnits) {
				continue
			}
			found = i
			break
		}
		if found < 0 {
			if it.Required {
				missing = append(missing, strings.TrimSpace(it.CPT+" "+it.Modifier))
			}
			continue
		}
		used[found] = true
		m.lines = append(m.lines, found)
		if it.Required {
			anyRequired = true
		}
	}
	sort.Ints(m.lines)
	return m, m.requiredTotal > 0 && len(missing) == 0, missing, anyRequired
}

// bundleBetter orders two bundles that both match: more required codes first, then one written
// for this exact plan over one for all plans, then the one covering more lines, then by id.
func bundleBetter(a, b bundleMatch) bool {
	if a.requiredTotal != b.requiredTotal {
		return a.requiredTotal > b.requiredTotal
	}
	ap, bp := normPlan(a.b.Plan) != "", normPlan(b.b.Plan) != ""
	if ap != bp {
		return ap
	}
	if len(a.lines) != len(b.lines) {
		return len(a.lines) > len(b.lines)
	}
	return a.b.ID < b.b.ID
}

// evaluateGroup works out the outcome for every posted line of one visit (same patient, date of
// service, provider and payer). A matching bundle takes priority over individual rates for the
// lines it covers; lines it does not cover are checked against their own rates.
func evaluateGroup(lines []varianceLine, rates []rateDef, bundles []bundleDef, tol tolerance) []lineOutcome {
	if len(lines) == 0 {
		return nil
	}
	head := lines[0]
	var chosen *bundleMatch
	var partial []string
	for i := range bundles {
		b := &bundles[i]
		if !b.Active || b.InsuranceID == "" || b.InsuranceID != head.InsuranceID || !effectiveOn(b.Start, b.End, head.DOS) {
			continue
		}
		if p := normPlan(b.Plan); p != "" && p != normPlan(head.Plan) {
			continue
		}
		if n := strings.TrimSpace(b.NPI); n != "" && n != strings.TrimSpace(head.NPI) {
			continue
		}
		m, ok, missing, anyRequired := matchBundle(b, lines)
		if !ok {
			if anyRequired {
				partial = append(partial, fmt.Sprintf("Bundle %q not applied: missing %s.", b.Name, strings.Join(missing, ", ")))
			}
			continue
		}
		if chosen == nil || bundleBetter(m, *chosen) {
			mm := m
			chosen = &mm
		}
	}

	out := map[int]lineOutcome{}
	inBundle := map[int]bool{}
	if chosen != nil {
		for _, i := range chosen.lines {
			inBundle[i] = true
		}
		b := chosen.b
		var waiting []string
		for _, i := range chosen.lines {
			if !lines[i].Posted {
				waiting = append(waiting, lines[i].CPT)
			}
		}
		if len(waiting) > 0 {
			for _, i := range chosen.lines {
				if !lines[i].Posted {
					continue
				}
				o := baseOutcome(lines[i], tol)
				o.Status = VarBundlePending
				o.Bundled, o.BundleID, o.BundleName = true, b.ID, b.Name
				o.BundleExpectedCents = i64(b.AmountCents)
				o.Note = fmt.Sprintf("Bundle %q (%s) applies. Waiting for this payer's payment on %s before the bundle can be checked.",
					b.Name, centsDollars(b.AmountCents), strings.Join(waiting, ", "))
				out[i] = o
			}
		} else {
			// Allocation weights: the individual contracted rates if every line has one, otherwise
			// the billed amounts, otherwise everything on the first line.
			weights := make([]int64, len(chosen.lines))
			allRated := true
			for k, i := range chosen.lines {
				r := selectRate(rates, lines[i])
				if r == nil {
					allRated = false
					break
				}
				weights[k] = rateExpected(*r, lines[i])
			}
			if !allRated {
				for k, i := range chosen.lines {
					weights[k] = lines[i].BilledCents
				}
			}
			alloc := allocateCents(b.AmountCents, weights)
			var groupAllowed int64
			outs := make([]lineOutcome, len(chosen.lines))
			for k, i := range chosen.lines {
				outs[k] = baseOutcome(lines[i], tol)
				groupAllowed += outs[k].AllowedCents
			}
			groupStatus := classify(b.AmountCents, groupAllowed, tol)
			for k, i := range chosen.lines {
				o := outs[k]
				o.setExpected(alloc[k], lines[i].BilledCents, tol)
				o.Status = groupStatus // the bundle is judged as a whole, never line by line
				o.Bundled, o.BundleID, o.BundleName = true, b.ID, b.Name
				o.BundleExpectedCents = i64(b.AmountCents)
				o.Note = fmt.Sprintf("Paid under bundle %q: %s expected for the group, %s allowed. This line's share is %s.",
					b.Name, centsDollars(b.AmountCents), centsDollars(groupAllowed), centsDollars(alloc[k]))
				out[i] = o
			}
		}
	}

	results := make([]lineOutcome, 0, len(lines))
	for i, l := range lines {
		if !l.Posted {
			continue
		}
		if inBundle[i] {
			results = append(results, out[i])
			continue
		}
		o := baseOutcome(l, tol)
		note := strings.Join(partial, " ")
		explicitZero := l.AllowedCents != nil && *l.AllowedCents == 0 && l.PaidCents == 0 && o.PatientRespCents == 0
		switch r := selectRate(rates, l); {
		case l.Denied || explicitZero:
			// A denial is followed up as a denial. Counting the contracted amount as underpaid
			// would mix two different kinds of work and two different totals.
			o.Status = VarDenied
			if r != nil {
				o.Rate = r
			}
		case r == nil:
			o.Status = VarNoRate
			note = strings.TrimSpace("No contracted rate found for this plan/CPT. " + note)
		default:
			o.Rate = r
			o.setExpected(rateExpected(*r, l), l.BilledCents, tol)
		}
		o.Note = note
		results = append(results, o)
	}
	return results
}
