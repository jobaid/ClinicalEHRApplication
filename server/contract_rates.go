package main

import (
	"context"
	_ "embed"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Contracted rates and bundle rates: the fee schedule a payer agreed to, and the screens and
// endpoints that maintain it. The variance check that uses it at payment posting is in
// contract_variance.go, and the arithmetic in contract_calc.go.
//
// Who may do what, enforced here and not only by the screens:
//   - SUPER_ADMIN and MANAGER (catalogRoles) create, edit, deactivate, copy and import rates and
//     bundles, change the tolerance and recalculate.
//   - Any role holding the Billing, Claims or Reports tab may view them, which is what a biller
//     needs while posting.

//go:embed migrations/026_contract_rates.sql
var contractSchemaSQL string

func (s *Server) ensureContractSchema(ctx context.Context) error {
	if _, err := s.db.Exec(ctx, contractSchemaSQL); err != nil {
		return fmt.Errorf("contract rates schema: %w", err)
	}
	return nil
}

// dbq is what both the pool and a transaction offer, so helpers can run inside either.
type dbq interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// ---------- permissions ----------

func contractCanEdit(u authedUser) bool { return catalogRoles[u.Role] }

func (s *Server) contractCanView(ctx context.Context, u authedUser) bool {
	if catalogRoles[u.Role] {
		return true
	}
	t := s.tabsFor(ctx, u.Role)
	return t.has("billing") || t.has("claims") || t.has("reports")
}

func (s *Server) contractView(next http.HandlerFunc) http.HandlerFunc {
	return s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		if !s.contractCanView(r.Context(), userFrom(r.Context())) {
			writeErr(w, http.StatusForbidden, "your role cannot open contracted rates or payment variance")
			return
		}
		next(w, r)
	})
}

// contractWork is for working the follow-up queue and recording payment checks: roles that post
// payments or work claims. A role that only reads reports can see the results but not change them.
func (s *Server) contractWork(next http.HandlerFunc) http.HandlerFunc {
	return s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		u := userFrom(r.Context())
		t := s.tabsFor(r.Context(), u.Role)
		if !catalogRoles[u.Role] && !t.has("billing") && !t.has("claims") {
			writeErr(w, http.StatusForbidden, "only billing and claims roles can change payment follow-up")
			return
		}
		next(w, r)
	})
}

func (s *Server) contractEdit(next http.HandlerFunc) http.HandlerFunc {
	return s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		if !contractCanEdit(userFrom(r.Context())) {
			writeErr(w, http.StatusForbidden, "only an administrator or manager can change contracted rates")
			return
		}
		next(w, r)
	})
}

func contractActor(u authedUser) string {
	if strings.TrimSpace(u.Name) != "" {
		return u.Name
	}
	return u.Email
}

func (s *Server) contractAudit(ctx context.Context, q dbq, entity, id, action, actor string, oldV, newV any) error {
	enc := func(v any) []byte {
		if v == nil {
			return nil
		}
		b, _ := json.Marshal(v)
		return b
	}
	_, err := q.Exec(ctx, `INSERT INTO contract_audit (entity, entity_id, action, changed_by, old_value, new_value)
		VALUES ($1,$2,$3,$4,$5,$6)`, entity, id, action, actor, enc(oldV), enc(newV))
	return err
}

// One lock for every write to rates or bundles. Overlap checks read then insert, so two people
// saving overlapping rates at the same moment must not both pass the check. Writes are rare and
// short, so serialising them costs nothing noticeable.
func lockContracts(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('medbill.contract_rates'))`)
	return err
}

// ---------- validation ----------

var (
	reCPT      = regexp.MustCompile(`^[A-Z0-9]{5}$`)
	reModifier = regexp.MustCompile(`^[A-Z0-9]{2}$`)
	rePOS      = regexp.MustCompile(`^[0-9]{2}$`)
	reNPI      = regexp.MustCompile(`^[0-9]{10}$`)
)

// parseDateLoose accepts 2026-03-01, 3/1/2026, 03-01-2026 and an Excel date serial, and returns
// YYYY-MM-DD.
func parseDateLoose(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false
	}
	serial := s
	if w, f, ok := strings.Cut(s, "."); ok && len(w) == 5 && f != "" && strings.Trim(f, "0123456789") == "" {
		serial = w // an Excel date-time: the whole part is the day
	}
	if n, err := strconv.Atoi(serial); err == nil && n > 20000 && n < 80000 {
		// Excel's day 0 is 1899-12-30 once its 1900 leap-year bug is allowed for.
		return time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC).AddDate(0, 0, n).Format("2006-01-02"), true
	}
	if len(s) > 10 && (s[10] == 'T' || s[10] == ' ') { // a timestamp: keep the date part
		s = s[:10]
	}
	for _, layout := range []string{"2006-01-02", "1/2/2006", "01/02/2006", "1-2-2006", "01-02-2006", "2006/01/02"} {
		if t, err := time.Parse(layout, s); err == nil && t.Year() >= 1990 && t.Year() <= 2200 {
			return t.Format("2006-01-02"), true
		}
	}
	return "", false
}

func cleanText(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) > max {
		s = s[:max]
	}
	return s
}

func cleanPlan(s string) string { return cleanText(strings.Join(strings.Fields(s), " "), 120) }

type rateInput struct {
	InsuranceID    string `json:"insuranceId"`
	PlanName       string `json:"planName"`
	CPT            string `json:"cpt"`
	Modifier       string `json:"modifier"`
	POS            string `json:"pos"`
	ProviderNPI    string `json:"providerNpi"`
	RateType       string `json:"rateType"`
	Amount         any    `json:"amount"`
	MedicareAmount any    `json:"medicareAmount"`
	Percent        any    `json:"percent"`
	UnitBasis      string `json:"unitBasis"`
	EffectiveStart string `json:"effectiveStart"`
	EffectiveEnd   string `json:"effectiveEnd"`
	Active         *bool  `json:"active"`
	Notes          string `json:"notes"`
	ContractRef    string `json:"contractRef"`
}

type rateRecord struct {
	rateDef
	Notes       string `json:"notes"`
	ContractRef string `json:"contractRef"`
}

// normalize checks one rate and returns it in stored form, or every problem with it.
func (in rateInput) normalize() (rateRecord, []string) {
	var errs []string
	r := rateRecord{}
	r.InsuranceID = strings.TrimSpace(in.InsuranceID)
	if r.InsuranceID == "" {
		errs = append(errs, "Choose the payer.")
	}
	r.Plan = cleanPlan(in.PlanName)
	r.CPT = normCode(in.CPT)
	if !reCPT.MatchString(r.CPT) {
		errs = append(errs, "CPT/HCPCS must be 5 letters or digits, for example 99213 or J1100.")
	}
	r.Modifier = normCode(in.Modifier)
	if r.Modifier != "" && !reModifier.MatchString(r.Modifier) {
		errs = append(errs, "Modifier must be 2 letters or digits, or left blank.")
	}
	r.POS = normCode(in.POS)
	if r.POS != "" && !rePOS.MatchString(r.POS) {
		errs = append(errs, "Place of service must be a 2-digit code, or left blank.")
	}
	r.NPI = strings.TrimSpace(in.ProviderNPI)
	if r.NPI != "" && !reNPI.MatchString(r.NPI) {
		errs = append(errs, "Provider NPI must be 10 digits, or left blank.")
	}
	r.Type = strings.ToLower(strings.TrimSpace(in.RateType))
	if r.Type == "" {
		r.Type = "fixed"
	}
	switch r.Type {
	case "fixed", "fixed_amount", "fixed amount":
		r.Type = "fixed"
	case "pct_medicare", "percent_of_medicare", "% of medicare", "percent of medicare":
		r.Type = "pct_medicare"
	case "pct_billed", "percent_of_billed", "% of billed", "percent of billed":
		r.Type = "pct_billed"
	default:
		errs = append(errs, "Rate type must be Fixed amount, % of Medicare or % of billed charge.")
	}
	amt, ok := parseCents(in.Amount)
	if !ok || amt < 0 {
		errs = append(errs, "Rate amount must be a dollar amount with at most 2 decimals.")
	}
	med, ok2 := parseCents(in.MedicareAmount)
	if !ok2 || med < 0 {
		errs = append(errs, "Medicare amount must be a dollar amount with at most 2 decimals.")
	}
	pct, ok3 := parsePercentBP(in.Percent)
	if !ok3 {
		errs = append(errs, "Percent must be a number with at most 2 decimals, for example 115.5.")
	}
	switch r.Type {
	case "fixed":
		if ok && amt <= 0 {
			errs = append(errs, "Enter the contracted amount.")
		}
		med, pct = 0, 0
	case "pct_medicare":
		if ok2 && med <= 0 {
			errs = append(errs, "Enter the Medicare fee the percentage applies to.")
		}
		if ok3 && pct <= 0 {
			errs = append(errs, "Enter the percentage of Medicare.")
		}
		amt = 0
	case "pct_billed":
		if ok3 && pct <= 0 {
			errs = append(errs, "Enter the percentage of the billed charge.")
		}
		amt, med = 0, 0
	}
	if pct > 100000 {
		errs = append(errs, "Percent cannot be more than 1000%.")
	}
	r.AmountCents, r.MedicareCents, r.PercentBP = amt, med, pct
	r.UnitBasis = strings.ToLower(strings.TrimSpace(in.UnitBasis))
	switch r.UnitBasis {
	case "", "per_unit", "per unit", "unit":
		r.UnitBasis = "per_unit"
	case "per_visit", "per visit", "visit", "per_case", "per case", "case":
		r.UnitBasis = "per_visit"
	default:
		errs = append(errs, "Unit basis must be Per unit or Per visit/case.")
	}
	if d, ok := parseDateLoose(in.EffectiveStart); ok {
		r.Start = d
	} else {
		errs = append(errs, "Effective start date is required (YYYY-MM-DD or MM/DD/YYYY).")
	}
	if strings.TrimSpace(in.EffectiveEnd) != "" {
		if d, ok := parseDateLoose(in.EffectiveEnd); ok {
			r.End = d
		} else {
			errs = append(errs, "Effective end date is not a date.")
		}
	}
	if r.Start != "" && r.End != "" && r.End < r.Start {
		errs = append(errs, "Effective end date is before the start date.")
	}
	r.Active = in.Active == nil || *in.Active
	r.Notes = cleanText(in.Notes, 2000)
	r.ContractRef = cleanText(in.ContractRef, 120)
	return r, errs
}

func rangesOverlap(aStart, aEnd, bStart, bEnd string) bool {
	// Open-ended ranges run forever. Dates are YYYY-MM-DD so they compare as strings.
	aEndOK := aEnd == "" || bStart <= aEnd
	bEndOK := bEnd == "" || aStart <= bEnd
	return aEndOK && bEndOK
}

func sameRateKey(a, b rateDef) bool {
	return a.InsuranceID == b.InsuranceID && normPlan(a.Plan) == normPlan(b.Plan) && normCode(a.CPT) == normCode(b.CPT) &&
		normCode(a.Modifier) == normCode(b.Modifier) && normCode(a.POS) == normCode(b.POS) && strings.TrimSpace(a.NPI) == strings.TrimSpace(b.NPI)
}

func sameRateTerms(a, b rateDef) bool {
	return a.Type == b.Type && a.AmountCents == b.AmountCents && a.MedicareCents == b.MedicareCents &&
		a.PercentBP == b.PercentBP && a.UnitBasis == b.UnitBasis && a.Start == b.Start && a.End == b.End
}

func describeRange(start, end string) string {
	if end == "" {
		return start + " onward"
	}
	return start + " to " + end
}

// rateConflict says why a rate cannot be saved next to the ones already active: "duplicate" when
// an active rate already says exactly the same thing, "overlap" when one with the same key covers
// any of the same dates.
func rateConflict(d rateDef, existing []rateDef, excludeID string) (kind, msg string) {
	if !d.Active {
		return "", ""
	}
	for _, e := range existing {
		// Rates not saved yet (an import or copy in progress) have no id, so only a real id is skipped.
		if (excludeID != "" && e.ID == excludeID) || !e.Active || !sameRateKey(d, e) || !rangesOverlap(d.Start, d.End, e.Start, e.End) {
			continue
		}
		if sameRateTerms(d, e) {
			return "duplicate", fmt.Sprintf("Duplicate: the same rate already exists (%s).", describeRange(e.Start, e.End))
		}
		return "overlap", fmt.Sprintf("Overlaps an active rate for the same payer, plan, CPT, modifier, place of service and provider, effective %s. End-date or deactivate that rate first.",
			describeRange(e.Start, e.End))
	}
	return "", ""
}

// ---------- loading ----------

const rateCols = `r.id, r.insurance_id, r.plan_name, r.cpt, r.modifier, r.pos, r.provider_npi, r.rate_type,
	r.amount_cents, r.medicare_cents, r.percent_bp, r.unit_basis, to_char(r.effective_start,'YYYY-MM-DD'),
	coalesce(to_char(r.effective_end,'YYYY-MM-DD'),''), r.active`

func scanRateDef(row pgx.Row, extra ...any) (rateDef, error) {
	var d rateDef
	dest := []any{&d.ID, &d.InsuranceID, &d.Plan, &d.CPT, &d.Modifier, &d.POS, &d.NPI, &d.Type,
		&d.AmountCents, &d.MedicareCents, &d.PercentBP, &d.UnitBasis, &d.Start, &d.End, &d.Active}
	err := row.Scan(append(dest, extra...)...)
	return d, err
}

// loadRatesFor returns every rate of the given payers, active or not. The engine filters.
func loadRatesFor(ctx context.Context, q dbq, insuranceIDs []string) ([]rateDef, error) {
	if len(insuranceIDs) == 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx, `SELECT `+rateCols+` FROM contract_rates r WHERE r.insurance_id = ANY($1)`, insuranceIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []rateDef
	for rows.Next() {
		d, err := scanRateDef(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func loadBundlesFor(ctx context.Context, q dbq, insuranceIDs []string) ([]bundleDef, error) {
	if len(insuranceIDs) == 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx, `
		SELECT b.id, b.name, b.insurance_id, b.plan_name, b.provider_npi, b.pos, b.amount_cents,
		       to_char(b.effective_start,'YYYY-MM-DD'), coalesce(to_char(b.effective_end,'YYYY-MM-DD'),''), b.active,
		       coalesce((SELECT json_agg(json_build_object('cpt', i.cpt, 'modifier', i.modifier, 'required', i.required,
		                   'minUnitsX100', i.min_units_x100, 'maxUnitsX100', i.max_units_x100) ORDER BY i.required DESC, i.cpt)
		                 FROM contract_bundle_items i WHERE i.bundle_id = b.id), '[]')
		  FROM contract_bundles b WHERE b.insurance_id = ANY($1)`, insuranceIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []bundleDef
	for rows.Next() {
		var b bundleDef
		var items []byte
		if err := rows.Scan(&b.ID, &b.Name, &b.InsuranceID, &b.Plan, &b.NPI, &b.POS, &b.AmountCents, &b.Start, &b.End, &b.Active, &items); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(items, &b.Items)
		out = append(out, b)
	}
	return out, rows.Err()
}

func loadTolerance(ctx context.Context, q dbq) tolerance {
	t := tolerance{Cents: 1}
	_ = q.QueryRow(ctx, `SELECT tolerance_cents, tolerance_bp FROM contract_settings WHERE id = 1`).Scan(&t.Cents, &t.BP)
	return t
}

// ---------- rate JSON ----------

func rateJSON(d rateDef, insName, notes, ref string, isDemo bool, createdBy, updatedBy string, createdAt, updatedAt time.Time) map[string]any {
	return map[string]any{
		"id": d.ID, "insuranceId": d.InsuranceID, "insuranceName": insName, "planName": d.Plan, "cpt": d.CPT,
		"modifier": d.Modifier, "pos": d.POS, "providerNpi": d.NPI, "rateType": d.Type,
		"amountCents": d.AmountCents, "amount": centsString(d.AmountCents),
		"medicareCents": d.MedicareCents, "medicareAmount": centsString(d.MedicareCents),
		"percentBp": d.PercentBP, "percent": centsString(d.PercentBP), "unitBasis": d.UnitBasis,
		"effectiveStart": d.Start, "effectiveEnd": d.End, "active": d.Active, "notes": notes, "contractRef": ref,
		"isDemo": isDemo, "createdBy": createdBy, "updatedBy": updatedBy,
		"createdAt": createdAt.UTC().Format(time.RFC3339), "updatedAt": updatedAt.UTC().Format(time.RFC3339),
		"summary": rateSummary(d),
	}
}

func rateSummary(d rateDef) string {
	unit := " per unit"
	if d.UnitBasis == "per_visit" {
		unit = " per visit"
	}
	switch d.Type {
	case "pct_medicare":
		return fmt.Sprintf("%s of Medicare %s%s", bpPercent(d.PercentBP), centsDollars(d.MedicareCents), unit)
	case "pct_billed":
		return fmt.Sprintf("%s of billed charge", bpPercent(d.PercentBP))
	}
	return centsDollars(d.AmountCents) + unit
}

// ---------- rate endpoints ----------

// GET /api/contract-rates
func (s *Server) handleRateList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	where := []string{"TRUE"}
	args := []any{}
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, strings.ReplaceAll(cond, "?", "$"+strconv.Itoa(len(args))))
	}
	if v := strings.TrimSpace(q.Get("insuranceId")); v != "" {
		add("r.insurance_id = ?", v)
	}
	if q.Has("plan") {
		add("lower(r.plan_name) = lower(?)", cleanPlan(q.Get("plan")))
	}
	if v := normCode(q.Get("cpt")); v != "" {
		add("r.cpt = ?", v)
	}
	switch q.Get("status") {
	case "inactive":
		where = append(where, "NOT r.active")
	case "all":
	default:
		where = append(where, "r.active")
	}
	if d, ok := parseDateLoose(q.Get("effectiveOn")); ok {
		add("r.effective_start <= ?::date AND (r.effective_end IS NULL OR r.effective_end >= ?::date)", d)
		// the same placeholder twice is fine in PostgreSQL
	}
	if v := strings.TrimSpace(q.Get("q")); v != "" {
		add(`(r.cpt ILIKE ? OR r.plan_name ILIKE ? OR r.notes ILIKE ? OR r.contract_ref ILIKE ? OR coalesce(i.name,'') ILIKE ?)`,
			"%"+strings.NewReplacer("%", `\%`, "_", `\_`).Replace(v)+"%")
	}
	page, size := pageArgs(q.Get("page"), q.Get("pageSize"), 50, 500)
	sql := `FROM contract_rates r LEFT JOIN insurance i ON i.id = r.insurance_id WHERE ` + strings.Join(where, " AND ")
	var total int
	if err := s.db.QueryRow(r.Context(), `SELECT count(*) `+sql, args...).Scan(&total); err != nil {
		writeErr(w, http.StatusInternalServerError, "could not load rates")
		return
	}
	args = append(args, size, (page-1)*size)
	rows, err := s.db.Query(r.Context(), `SELECT `+rateCols+`, coalesce(i.name,''), r.notes, r.contract_ref, r.is_demo,
		r.created_by, r.updated_by, r.created_at, r.updated_at `+sql+`
		ORDER BY lower(coalesce(i.name,'')), lower(r.plan_name), r.cpt, r.modifier, r.effective_start DESC
		LIMIT $`+strconv.Itoa(len(args)-1)+` OFFSET $`+strconv.Itoa(len(args)), args...)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not load rates")
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var name, notes, ref, cb, ub string
		var demo bool
		var ca, ua time.Time
		d, err := scanRateDef(rows, &name, &notes, &ref, &demo, &cb, &ub, &ca, &ua)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "could not load rates")
			return
		}
		out = append(out, rateJSON(d, name, notes, ref, demo, cb, ub, ca, ua))
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": out, "total": total, "page": page, "pageSize": size, "canEdit": contractCanEdit(userFrom(r.Context()))})
}

func pageArgs(p, sz string, def, max int) (int, int) {
	page, _ := strconv.Atoi(p)
	size, _ := strconv.Atoi(sz)
	if page < 1 {
		page = 1
	}
	if size < 1 {
		size = def
	}
	if size > max {
		size = max
	}
	return page, size
}

func (s *Server) insuranceExists(ctx context.Context, q dbq, id string) bool {
	var ok bool
	_ = q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM insurance WHERE id = $1)`, id).Scan(&ok)
	return ok
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "the request could not be read")
		return false
	}
	return true
}

type validationError struct {
	status int
	msgs   []string
}

func (e *validationError) Error() string { return strings.Join(e.msgs, " ") }

func writeContractErr(w http.ResponseWriter, err error, fallback string) {
	var ve *validationError
	if errors.As(err, &ve) {
		writeJSON(w, ve.status, map[string]any{"error": strings.Join(ve.msgs, " "), "errors": ve.msgs})
		return
	}
	writeErr(w, http.StatusInternalServerError, fallback)
}

// saveRate creates (id == "") or updates one rate inside tx and audits it.
func (s *Server) saveRate(ctx context.Context, tx pgx.Tx, id string, in rateInput, actor string) (string, error) {
	rec, errs := in.normalize()
	if len(errs) == 0 && !s.insuranceExists(ctx, tx, rec.InsuranceID) {
		errs = append(errs, "That payer is not in the insurance master list.")
	}
	if len(errs) > 0 {
		return "", &validationError{http.StatusUnprocessableEntity, errs}
	}
	if err := lockContracts(ctx, tx); err != nil {
		return "", err
	}
	var old map[string]any
	if id != "" {
		var oldNotes, oldRef string
		d, err := scanRateDef(tx.QueryRow(ctx, `SELECT `+rateCols+`, r.notes, r.contract_ref FROM contract_rates r WHERE r.id = $1 FOR UPDATE`, id), &oldNotes, &oldRef)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", &validationError{http.StatusNotFound, []string{"That rate no longer exists."}}
		}
		if err != nil {
			return "", err
		}
		old = auditRate(d, oldNotes, oldRef)
	}
	existing, err := loadRatesFor(ctx, tx, []string{rec.InsuranceID})
	if err != nil {
		return "", err
	}
	if kind, msg := rateConflict(rec.rateDef, existing, id); kind != "" {
		return "", &validationError{http.StatusConflict, []string{msg}}
	}
	var end any
	if rec.End != "" {
		end = rec.End
	}
	if id == "" {
		id = "RATE-" + newUID()
		_, err = tx.Exec(ctx, `INSERT INTO contract_rates (id, insurance_id, plan_name, cpt, modifier, pos, provider_npi, rate_type,
			amount_cents, medicare_cents, percent_bp, unit_basis, effective_start, effective_end, active, notes, contract_ref, created_by, updated_by)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13::date,$14::date,$15,$16,$17,$18,$18)`,
			id, rec.InsuranceID, rec.Plan, rec.CPT, rec.Modifier, rec.POS, rec.NPI, rec.Type, rec.AmountCents, rec.MedicareCents,
			rec.PercentBP, rec.UnitBasis, rec.Start, end, rec.Active, rec.Notes, rec.ContractRef, actor)
	} else {
		_, err = tx.Exec(ctx, `UPDATE contract_rates SET insurance_id=$2, plan_name=$3, cpt=$4, modifier=$5, pos=$6, provider_npi=$7,
			rate_type=$8, amount_cents=$9, medicare_cents=$10, percent_bp=$11, unit_basis=$12, effective_start=$13::date,
			effective_end=$14::date, active=$15, notes=$16, contract_ref=$17, updated_by=$18, updated_at=now() WHERE id=$1`,
			id, rec.InsuranceID, rec.Plan, rec.CPT, rec.Modifier, rec.POS, rec.NPI, rec.Type, rec.AmountCents, rec.MedicareCents,
			rec.PercentBP, rec.UnitBasis, rec.Start, end, rec.Active, rec.Notes, rec.ContractRef, actor)
	}
	if err != nil {
		return "", err
	}
	rec.ID = id
	action := "created"
	if old != nil {
		action = "updated"
		if old["active"] == true && !rec.Active {
			action = "deactivated"
		} else if old["active"] == false && rec.Active {
			action = "reactivated"
		}
	}
	return id, s.contractAudit(ctx, tx, "rate", id, action, actor, old, auditRate(rec.rateDef, rec.Notes, rec.ContractRef))
}

func auditRate(d rateDef, notes, ref string) map[string]any {
	return map[string]any{
		"insuranceId": d.InsuranceID, "planName": d.Plan, "cpt": d.CPT, "modifier": d.Modifier, "pos": d.POS,
		"providerNpi": d.NPI, "rateType": d.Type, "amount": centsString(d.AmountCents), "medicareAmount": centsString(d.MedicareCents),
		"percent": centsString(d.PercentBP), "unitBasis": d.UnitBasis, "effectiveStart": d.Start, "effectiveEnd": d.End,
		"active": d.Active, "notes": notes, "contractRef": ref,
	}
}

// POST /api/contract-rates and PUT /api/contract-rates/{id}
func (s *Server) handleRateSave(w http.ResponseWriter, r *http.Request) {
	var in rateInput
	if !decodeBody(w, r, &in) {
		return
	}
	u := userFrom(r.Context())
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not save the rate")
		return
	}
	defer tx.Rollback(r.Context())
	id, err := s.saveRate(r.Context(), tx, r.PathValue("id"), in, contractActor(u))
	if err == nil {
		err = tx.Commit(r.Context())
	}
	if err != nil {
		writeContractErr(w, err, "could not save the rate")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

// GET /api/contract-audit?entity=rate&id=...
func (s *Server) handleContractAudit(w http.ResponseWriter, r *http.Request) {
	entity, id := r.URL.Query().Get("entity"), r.URL.Query().Get("id")
	args := []any{entity}
	sql := `SELECT id, entity, entity_id, action, changed_by, changed_at, coalesce(old_value,'null'), coalesce(new_value,'null')
		FROM contract_audit WHERE entity = $1`
	if id != "" {
		args = append(args, id)
		sql += ` AND entity_id = $2`
	}
	rows, err := s.db.Query(r.Context(), sql+` ORDER BY changed_at DESC, id DESC LIMIT 500`, args...)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not load history")
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var n int64
		var e, eid, action, by string
		var at time.Time
		var oldV, newV json.RawMessage
		if rows.Scan(&n, &e, &eid, &action, &by, &at, &oldV, &newV) != nil {
			continue
		}
		out = append(out, map[string]any{"id": n, "entity": e, "entityId": eid, "action": action, "changedBy": by,
			"changedAt": at.UTC().Format(time.RFC3339), "oldValue": oldV, "newValue": newV})
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": out})
}

// GET /api/contract-rates/plans?insuranceId=  - the plan names known for a payer: from patients'
// policies, and from rates and bundles already on file.
func (s *Server) handleRatePlans(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("insuranceId"))
	rows, err := s.db.Query(r.Context(), `
		SELECT DISTINCT btrim(p.plan_name) FROM insurance_policies p
		  LEFT JOIN insurance i ON i.id = $1
		 WHERE btrim(p.plan_name) <> '' AND (p.insurance_id = $1 OR (i.id IS NOT NULL AND lower(btrim(p.insurance_company)) = lower(btrim(i.name))))
		UNION SELECT plan_name FROM contract_rates WHERE insurance_id = $1 AND plan_name <> ''
		UNION SELECT plan_name FROM contract_bundles WHERE insurance_id = $1 AND plan_name <> ''`, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not load plans")
		return
	}
	defer rows.Close()
	seen := map[string]bool{}
	out := []string{}
	for rows.Next() {
		var p string
		if rows.Scan(&p) == nil {
			p = cleanPlan(p)
			if k := normPlan(p); k != "" && !seen[k] {
				seen[k] = true
				out = append(out, p)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i]) < strings.ToLower(out[j]) })
	writeJSON(w, http.StatusOK, map[string]any{"plans": out})
}

// ---------- copy ----------

type copyRequest struct {
	FromInsuranceID string   `json:"fromInsuranceId"`
	FromPlan        string   `json:"fromPlan"`
	FromYear        int      `json:"fromYear"`
	ToInsuranceID   string   `json:"toInsuranceId"`
	ToPlan          string   `json:"toPlan"`
	EffectiveStart  string   `json:"effectiveStart"`
	EffectiveEnd    string   `json:"effectiveEnd"`
	AdjustPercent   string   `json:"adjustPercent"` // "3" raises dollar amounts by 3%, "-2.5" lowers them
	Exclude         []string `json:"exclude"`       // source rate ids the user unticked
	// EndSource, when copying forward into the same payer and plan, end-dates each copied source
	// rate the day before the new start, so the old and new rates do not overlap. Off unless the
	// user ticks it, because it changes rates already on file (each change is audited).
	EndSource bool `json:"endSource"`
}

type copyRow struct {
	EndSourceOn string         `json:"endSourceOn,omitempty"` // the source rate gets this end date on commit
	SourceID    string         `json:"sourceId"`
	Status      string         `json:"status"`
	Message     string         `json:"message"`
	Source      map[string]any `json:"source"`
	Target      map[string]any `json:"target"`
	input       rateInput
}

func (s *Server) buildCopy(ctx context.Context, q dbq, req copyRequest) ([]copyRow, error) {
	var errs []string
	if req.FromInsuranceID == "" || req.ToInsuranceID == "" {
		errs = append(errs, "Choose the payer to copy from and the payer to copy to.")
	}
	if req.FromYear < 1990 || req.FromYear > 2200 {
		errs = append(errs, "Choose the year to copy from.")
	}
	start, ok := parseDateLoose(req.EffectiveStart)
	if !ok {
		errs = append(errs, "Enter the effective start date for the copied rates.")
	}
	end := ""
	if strings.TrimSpace(req.EffectiveEnd) != "" {
		if end, ok = parseDateLoose(req.EffectiveEnd); !ok || end < start {
			errs = append(errs, "The effective end date must be a date on or after the start.")
		}
	}
	adj := int64(0)
	if a := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(req.AdjustPercent), "%")); a != "" {
		v, ok := parseCents(a)
		if !ok || v <= -10000 || v > 100000 {
			errs = append(errs, "The adjustment must be a percentage such as 3 or -2.5.")
		}
		adj = v
	}
	if cleanPlan(req.FromPlan) == cleanPlan(req.ToPlan) && req.FromInsuranceID == req.ToInsuranceID && start <= fmt.Sprintf("%d-12-31", req.FromYear) {
		errs = append(errs, "Copying into the same plan needs a start date after the year being copied.")
	}
	if len(errs) == 0 && !s.insuranceExists(ctx, q, req.ToInsuranceID) {
		errs = append(errs, "The payer to copy to is not in the insurance master list.")
	}
	if len(errs) > 0 {
		return nil, &validationError{http.StatusUnprocessableEntity, errs}
	}
	yStart, yEnd := fmt.Sprintf("%d-01-01", req.FromYear), fmt.Sprintf("%d-12-31", req.FromYear)
	rows, err := q.Query(ctx, `SELECT `+rateCols+`, r.notes, r.contract_ref FROM contract_rates r
		WHERE r.insurance_id = $1 AND lower(r.plan_name) = lower($2) AND r.active
		  AND r.effective_start <= $4::date AND (r.effective_end IS NULL OR r.effective_end >= $3::date)
		ORDER BY r.cpt, r.modifier, r.pos, r.provider_npi, r.effective_start DESC`,
		req.FromInsuranceID, cleanPlan(req.FromPlan), yStart, yEnd)
	if err != nil {
		return nil, err
	}
	type src struct {
		d          rateDef
		notes, ref string
	}
	var sources []src
	for rows.Next() {
		var notes, ref string
		d, err := scanRateDef(rows, &notes, &ref)
		if err != nil {
			rows.Close()
			return nil, err
		}
		// Of several versions of one rate during the year, the latest is the one to carry forward.
		if n := len(sources); n > 0 && sameRateKey(sources[n-1].d, d) {
			continue
		}
		sources = append(sources, src{d, notes, ref})
	}
	rows.Close()
	existing, err := loadRatesFor(ctx, q, []string{req.ToInsuranceID})
	if err != nil {
		return nil, err
	}
	excluded := map[string]bool{}
	for _, id := range req.Exclude {
		excluded[id] = true
	}
	var out []copyRow
	var accepted []rateDef
	for _, sr := range sources {
		t := sr.d
		t.ID, t.InsuranceID, t.Plan, t.Start, t.End, t.Active = "", req.ToInsuranceID, cleanPlan(req.ToPlan), start, end, true
		if adj != 0 {
			t.AmountCents = mulDivRound(t.AmountCents, 10000+adj, 10000)
			t.MedicareCents = mulDivRound(t.MedicareCents, 10000+adj, 10000)
		}
		note := sr.notes
		ref := sr.ref
		in := rateInput{InsuranceID: t.InsuranceID, PlanName: t.Plan, CPT: t.CPT, Modifier: t.Modifier, POS: t.POS, ProviderNPI: t.NPI,
			RateType: t.Type, Amount: centsString(t.AmountCents), MedicareAmount: centsString(t.MedicareCents), Percent: centsString(t.PercentBP),
			UnitBasis: t.UnitBasis, EffectiveStart: t.Start, EffectiveEnd: t.End, Notes: note, ContractRef: ref}
		row := copyRow{SourceID: sr.d.ID, Status: "valid", Source: auditRate(sr.d, sr.notes, sr.ref), Target: auditRate(t, note, ref), input: in}
		row.Source["summary"], row.Target["summary"] = rateSummary(sr.d), rateSummary(t)
		// Copying forward into the same plan: the source rate can be closed the day before.
		skipID := ""
		if req.EndSource && sameRateKey(sr.d, t) && rangesOverlap(sr.d.Start, sr.d.End, t.Start, t.End) {
			if dayBefore := addDays(start, -1); dayBefore >= sr.d.Start {
				skipID, row.EndSourceOn = sr.d.ID, dayBefore
			}
		}
		if excluded[sr.d.ID] {
			row.Status, row.Message, row.EndSourceOn = "skipped", "Not selected.", ""
		} else if kind, msg := rateConflict(t, existing, skipID); kind != "" {
			row.Status, row.Message, row.EndSourceOn = kind, msg, ""
		} else if kind, _ := rateConflict(t, accepted, ""); kind != "" {
			row.Status, row.Message, row.EndSourceOn = kind, "Duplicates another rate in this copy.", ""
			row.Status, row.Message = kind, msg
		} else {
			accepted = append(accepted, t)
			if row.EndSourceOn != "" {
				row.Message = "The current rate will be end-dated " + row.EndSourceOn + "."
			}
		}
		out = append(out, row)
	}
	return out, nil
}

// POST /api/contract-rates/copy/preview
func (s *Server) handleRateCopyPreview(w http.ResponseWriter, r *http.Request) {
	var req copyRequest
	if !decodeBody(w, r, &req) {
		return
	}
	rows, err := s.buildCopy(r.Context(), s.db, req)
	if err != nil {
		writeContractErr(w, err, "could not prepare the copy")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": rows, "counts": countStatuses(len(rows), func(i int) string { return rows[i].Status })})
}

// POST /api/contract-rates/copy/commit - recomputes the preview under the write lock and creates
// the rows that are still valid. Nothing already on file is changed.
func (s *Server) handleRateCopyCommit(w http.ResponseWriter, r *http.Request) {
	var req copyRequest
	if !decodeBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	actor := contractActor(userFrom(ctx))
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not copy the rates")
		return
	}
	defer tx.Rollback(ctx)
	if err := lockContracts(ctx, tx); err != nil {
		writeErr(w, http.StatusInternalServerError, "could not copy the rates")
		return
	}
	rows, err := s.buildCopy(ctx, tx, req)
	if err != nil {
		writeContractErr(w, err, "could not copy the rates")
		return
	}
	created := 0
	for _, row := range rows {
		if row.Status != "valid" {
			continue
		}
		row.input.Notes = strings.TrimSpace(row.input.Notes + fmt.Sprintf(" (Copied from %s %d.)", orAll(req.FromPlan), req.FromYear))
		if row.EndSourceOn != "" {
			var oldEnd string
			_ = tx.QueryRow(ctx, `SELECT coalesce(to_char(effective_end,'YYYY-MM-DD'),'') FROM contract_rates WHERE id = $1`, row.SourceID).Scan(&oldEnd)
			if _, err := tx.Exec(ctx, `UPDATE contract_rates SET effective_end = $2::date, updated_by = $3, updated_at = now() WHERE id = $1`,
				row.SourceID, row.EndSourceOn, actor); err != nil {
				writeErr(w, http.StatusInternalServerError, "could not copy the rates")
				return
			}
			_ = s.contractAudit(ctx, tx, "rate", row.SourceID, "end-dated", actor, map[string]any{"effectiveEnd": oldEnd},
				map[string]any{"effectiveEnd": row.EndSourceOn, "reason": "Copied forward to a rate starting " + row.input.EffectiveStart})
		}
		if _, err := s.saveRate(ctx, tx, "", row.input, actor); err != nil {
			writeContractErr(w, err, "could not copy the rates")
			return
		}
		created++
	}
	if err := tx.Commit(ctx); err != nil {
		writeErr(w, http.StatusInternalServerError, "could not copy the rates")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "created": created, "rows": rows})
}

func addDays(day string, n int) string {
	t, err := time.Parse("2006-01-02", day)
	if err != nil {
		return ""
	}
	return t.AddDate(0, 0, n).Format("2006-01-02")
}

func orAll(plan string) string {
	if strings.TrimSpace(plan) == "" {
		return "all plans"
	}
	return cleanPlan(plan)
}

func countStatuses(n int, at func(int) string) map[string]int {
	out := map[string]int{}
	for i := 0; i < n; i++ {
		out[at(i)]++
	}
	return out
}

// ---------- import ----------

type importRow struct {
	Line    int            `json:"line"`
	Status  string         `json:"status"` // valid | duplicate | overlap | invalid
	Errors  []string       `json:"errors"`
	Rate    map[string]any `json:"rate,omitempty"`
	Payer   string         `json:"payer"`
	Input   rateInput      `json:"input"`
	Summary string         `json:"summary"`
}

var importHeaders = map[string]string{
	"payer": "payer", "payer name": "payer", "insurance": "payer", "insurance name": "payer", "payer id": "payerId",
	"plan": "plan", "plan name": "plan", "cpt": "cpt", "hcpcs": "cpt", "cpt/hcpcs": "cpt", "cpt code": "cpt", "code": "cpt",
	"modifier": "modifier", "mod": "modifier", "pos": "pos", "place of service": "pos",
	"provider npi": "npi", "npi": "npi", "rate type": "rateType", "type": "rateType",
	"amount": "amount", "rate": "amount", "rate amount": "amount", "contracted amount": "amount", "allowed": "amount",
	"medicare amount": "medicare", "medicare": "medicare", "medicare fee": "medicare",
	"percent": "percent", "percentage": "percent", "%": "percent",
	"unit basis": "unitBasis", "basis": "unitBasis", "per": "unitBasis",
	"effective start": "start", "start": "start", "start date": "start", "effective date": "start", "effective from": "start",
	"effective end": "end", "end": "end", "end date": "end", "effective to": "end", "termination date": "end",
	"active": "active", "notes": "notes", "note": "notes", "contract ref": "ref", "contract reference": "ref", "contract": "ref",
}

const importTemplateCSV = "Payer,Payer ID,Plan,CPT,Modifier,POS,Provider NPI,Rate Type,Amount,Medicare Amount,Percent,Unit Basis,Effective Start,Effective End,Active,Contract Ref,Notes\r\n" +
	"EXAMPLE - replace with a payer from the insurance list,,Gold PPO,99213,,,,fixed,100.00,,,per unit,2026-01-01,,yes,CONTRACT-2026,\r\n"

// GET /api/contract-rates/import/template
func (s *Server) handleRateImportTemplate(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="contracted-rates-template.csv"`)
	_, _ = io.WriteString(w, importTemplateCSV)
}

func readImportTable(name string, data []byte) ([][]string, error) {
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, ".xlsx") || (len(data) > 4 && string(data[:2]) == "PK") {
		return readXLSXFirstSheet(data)
	}
	if strings.HasSuffix(lower, ".xls") {
		return nil, errors.New("old .xls files cannot be read: save the sheet as .xlsx or .csv and import that")
	}
	text := strings.TrimPrefix(string(data), "\ufeff")
	cr := csv.NewReader(strings.NewReader(text))
	cr.FieldsPerRecord = -1
	cr.LazyQuotes = true
	return cr.ReadAll()
}

func (s *Server) buildImport(ctx context.Context, q dbq, inputs []rateInput, lines []int, payers []string) ([]importRow, error) {
	// Payers by name and by payer ID, both case- and space-insensitive.
	byName, byID, names := map[string]string{}, map[string]string{}, map[string]string{}
	prow, err := q.Query(ctx, `SELECT id, name, payer_id FROM insurance`)
	if err != nil {
		return nil, err
	}
	for prow.Next() {
		var id, name, pid string
		if prow.Scan(&id, &name, &pid) == nil {
			byName[normPlan(name)] = id
			if strings.TrimSpace(pid) != "" {
				byID[strings.ToUpper(strings.TrimSpace(pid))] = id
			}
			names[id] = name
		}
	}
	prow.Close()
	ids := []string{}
	for _, id := range byName {
		ids = append(ids, id)
	}
	existing, err := loadRatesFor(ctx, q, ids)
	if err != nil {
		return nil, err
	}
	out := make([]importRow, 0, len(inputs))
	var accepted []rateDef
	for i, in := range inputs {
		row := importRow{Line: lines[i], Payer: payers[i]}
		if in.InsuranceID == "" && payers[i] != "" {
			p := payers[i]
			if id, ok := byID[strings.ToUpper(strings.TrimSpace(p))]; ok {
				in.InsuranceID = id
			} else if id, ok := byName[normPlan(p)]; ok {
				in.InsuranceID = id
			}
		}
		if in.InsuranceID != "" && names[in.InsuranceID] == "" {
			in.InsuranceID = ""
		}
		rec, errs := in.normalize()
		if in.InsuranceID == "" {
			errs = append([]string{fmt.Sprintf("Payer %q is not in the insurance master list.", payers[i])}, errs[1:]...)
			if payers[i] == "" {
				errs[0] = "Payer is missing."
			}
		}
		row.Input = in
		switch {
		case len(errs) > 0:
			row.Status, row.Errors = "invalid", errs
		default:
			if kind, msg := rateConflict(rec.rateDef, existing, ""); kind != "" {
				row.Status, row.Errors = kind, []string{msg}
			} else if kind, _ := rateConflict(rec.rateDef, accepted, ""); kind != "" {
				row.Status = kind
				if kind == "duplicate" {
					row.Errors = []string{"Duplicate of an earlier row in this file."}
				} else {
					row.Errors = []string{"Overlaps an earlier row in this file for the same payer, plan, code and dates."}
				}
			} else {
				row.Status = "valid"
				accepted = append(accepted, rec.rateDef)
			}
			m := auditRate(rec.rateDef, rec.Notes, rec.ContractRef)
			m["insuranceName"] = names[rec.InsuranceID]
			row.Rate, row.Summary = m, rateSummary(rec.rateDef)
		}
		if row.Errors == nil {
			row.Errors = []string{}
		}
		out = append(out, row)
	}
	return out, nil
}

// POST /api/contract-rates/import/preview  (multipart, field "file": .csv or .xlsx)
func (s *Server) handleRateImportPreview(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 6<<20)
	f, hdr, err := r.FormFile("file")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "choose a .csv or .xlsx file of 5 MB or less")
		return
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 5<<20+1))
	if err != nil || len(data) > 5<<20 {
		writeErr(w, http.StatusBadRequest, "the file must be 5 MB or less")
		return
	}
	table, err := readImportTable(hdr.Filename, data)
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "the file could not be read: "+err.Error())
		return
	}
	// The header is the first row with a CPT column; anything above it (a title) is skipped.
	headerAt := -1
	cols := map[string]int{}
	for i := 0; i < len(table) && i < 10 && headerAt < 0; i++ {
		m := map[string]int{}
		for j, h := range table[i] {
			if key, ok := importHeaders[strings.ToLower(strings.TrimSpace(h))]; ok {
				if _, dup := m[key]; !dup {
					m[key] = j
				}
			}
		}
		if _, ok := m["cpt"]; ok {
			headerAt, cols = i, m
		}
	}
	if headerAt < 0 {
		writeErr(w, http.StatusUnprocessableEntity, "no header row with a CPT column was found - download the template to see the expected columns")
		return
	}
	if len(table)-headerAt-1 > 5000 {
		writeErr(w, http.StatusUnprocessableEntity, "import at most 5,000 rates at a time")
		return
	}
	get := func(rec []string, key string) string {
		if j, ok := cols[key]; ok && j < len(rec) {
			return strings.TrimSpace(rec[j])
		}
		return ""
	}
	var inputs []rateInput
	var lines []int
	var payers []string
	for i := headerAt + 1; i < len(table); i++ {
		rec := table[i]
		if strings.TrimSpace(strings.Join(rec, "")) == "" {
			continue
		}
		in := rateInput{PlanName: get(rec, "plan"), CPT: get(rec, "cpt"), Modifier: get(rec, "modifier"), POS: get(rec, "pos"),
			ProviderNPI: get(rec, "npi"), RateType: get(rec, "rateType"), Amount: get(rec, "amount"), MedicareAmount: get(rec, "medicare"),
			Percent: get(rec, "percent"), UnitBasis: get(rec, "unitBasis"), EffectiveStart: get(rec, "start"), EffectiveEnd: get(rec, "end"),
			Notes: get(rec, "notes"), ContractRef: get(rec, "ref")}
		if a := strings.ToLower(get(rec, "active")); a != "" {
			v := !(a == "no" || a == "n" || a == "false" || a == "0" || a == "inactive")
			in.Active = &v
		}
		payer := get(rec, "payerId")
		if payer == "" {
			payer = get(rec, "payer")
		}
		inputs, lines, payers = append(inputs, in), append(lines, i+1), append(payers, payer)
	}
	rows, err := s.buildImport(r.Context(), s.db, inputs, lines, payers)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not check the file")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": rows, "counts": countStatuses(len(rows), func(i int) string { return rows[i].Status })})
}

// POST /api/contract-rates/import/commit  {rows: [{line, payer, input}]} - the preview's rows sent
// back. Every row is checked again under the write lock; only rows that are still valid are
// created, and nothing on file is overwritten.
func (s *Server) handleRateImportCommit(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Rows []struct {
			Line  int       `json:"line"`
			Payer string    `json:"payer"`
			Input rateInput `json:"input"`
		} `json:"rows"`
		FileName string `json:"fileName"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	if len(body.Rows) == 0 || len(body.Rows) > 5000 {
		writeErr(w, http.StatusUnprocessableEntity, "nothing to import")
		return
	}
	ctx := r.Context()
	actor := contractActor(userFrom(ctx))
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not import")
		return
	}
	defer tx.Rollback(ctx)
	if err := lockContracts(ctx, tx); err != nil {
		writeErr(w, http.StatusInternalServerError, "could not import")
		return
	}
	inputs, lines, payers := make([]rateInput, len(body.Rows)), make([]int, len(body.Rows)), make([]string, len(body.Rows))
	for i, row := range body.Rows {
		inputs[i], lines[i], payers[i] = row.Input, row.Line, row.Payer
	}
	rows, err := s.buildImport(ctx, tx, inputs, lines, payers)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not import")
		return
	}
	created := 0
	skipped := []importRow{}
	for _, row := range rows {
		if row.Status != "valid" {
			skipped = append(skipped, row)
			continue
		}
		if _, err := s.saveRate(ctx, tx, "", row.Input, actor); err != nil {
			writeContractErr(w, err, "could not import")
			return
		}
		created++
	}
	_ = s.contractAudit(ctx, tx, "import", "", "imported", actor, nil,
		map[string]any{"file": cleanText(body.FileName, 200), "created": created, "skipped": len(skipped)})
	if err := tx.Commit(ctx); err != nil {
		writeErr(w, http.StatusInternalServerError, "could not import")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "created": created, "skipped": skipped})
}

// ---------- bundles ----------

type bundleInput struct {
	Name           string `json:"name"`
	InsuranceID    string `json:"insuranceId"`
	PlanName       string `json:"planName"`
	ProviderNPI    string `json:"providerNpi"`
	POS            string `json:"pos"`
	Amount         any    `json:"amount"`
	EffectiveStart string `json:"effectiveStart"`
	EffectiveEnd   string `json:"effectiveEnd"`
	Active         *bool  `json:"active"`
	Notes          string `json:"notes"`
	ContractRef    string `json:"contractRef"`
	Items          []struct {
		CPT      string `json:"cpt"`
		Modifier string `json:"modifier"`
		Required *bool  `json:"required"`
		MinUnits any    `json:"minUnits"`
		MaxUnits any    `json:"maxUnits"`
	} `json:"items"`
}

func (in bundleInput) normalize() (bundleDef, string, string, []string) {
	var errs []string
	b := bundleDef{Name: cleanText(in.Name, 120), InsuranceID: strings.TrimSpace(in.InsuranceID), Plan: cleanPlan(in.PlanName),
		NPI: strings.TrimSpace(in.ProviderNPI), POS: normCode(in.POS)}
	if b.Name == "" {
		errs = append(errs, "Give the bundle a name.")
	}
	if b.InsuranceID == "" {
		errs = append(errs, "Choose the payer.")
	}
	if b.NPI != "" && !reNPI.MatchString(b.NPI) {
		errs = append(errs, "Provider NPI must be 10 digits, or left blank.")
	}
	if b.POS != "" && !rePOS.MatchString(b.POS) {
		errs = append(errs, "Place of service must be a 2-digit code, or left blank.")
	}
	if c, ok := parseCents(in.Amount); !ok || c <= 0 {
		errs = append(errs, "Enter the bundle amount.")
	} else {
		b.AmountCents = c
	}
	if d, ok := parseDateLoose(in.EffectiveStart); ok {
		b.Start = d
	} else {
		errs = append(errs, "Effective start date is required.")
	}
	if strings.TrimSpace(in.EffectiveEnd) != "" {
		if d, ok := parseDateLoose(in.EffectiveEnd); ok && d >= b.Start {
			b.End = d
		} else {
			errs = append(errs, "Effective end date must be a date on or after the start.")
		}
	}
	b.Active = in.Active == nil || *in.Active
	seen := map[string]bool{}
	required := 0
	for _, it := range in.Items {
		item := bundleItemDef{CPT: normCode(it.CPT), Modifier: normCode(it.Modifier), Required: it.Required == nil || *it.Required}
		if item.CPT == "" {
			continue
		}
		if !reCPT.MatchString(item.CPT) {
			errs = append(errs, fmt.Sprintf("%q is not a 5-character CPT/HCPCS code.", item.CPT))
			continue
		}
		if item.Modifier != "" && !reModifier.MatchString(item.Modifier) {
			errs = append(errs, fmt.Sprintf("Modifier %q on %s must be 2 letters or digits.", item.Modifier, item.CPT))
		}
		key := item.CPT + "/" + item.Modifier
		if seen[key] {
			errs = append(errs, fmt.Sprintf("%s is listed twice.", strings.TrimSpace(item.CPT+" "+item.Modifier)))
			continue
		}
		seen[key] = true
		mn, ok1 := parseUnitsX100(it.MinUnits)
		mx, ok2 := parseUnitsX100(it.MaxUnits)
		if !ok1 || !ok2 || (mx > 0 && mn > mx) {
			errs = append(errs, fmt.Sprintf("Units for %s: the minimum must not be above the maximum.", item.CPT))
		}
		item.MinUnits, item.MaxUnits = mn, mx
		if item.Required {
			required++
		}
		b.Items = append(b.Items, item)
	}
	if required == 0 {
		errs = append(errs, "Mark at least one included code as required: a bundle applies only when its required codes are on the claim.")
	}
	return b, cleanText(in.Notes, 2000), cleanText(in.ContractRef, 120), errs
}

func requiredSet(b bundleDef) string {
	var codes []string
	for _, it := range b.Items {
		if it.Required {
			codes = append(codes, it.CPT+"/"+it.Modifier)
		}
	}
	sort.Strings(codes)
	return strings.Join(codes, ",")
}

func bundleAudit(b bundleDef, notes, ref string) map[string]any {
	return map[string]any{"name": b.Name, "insuranceId": b.InsuranceID, "planName": b.Plan, "providerNpi": b.NPI, "pos": b.POS,
		"amount": centsString(b.AmountCents), "effectiveStart": b.Start, "effectiveEnd": b.End, "active": b.Active,
		"notes": notes, "contractRef": ref, "items": b.Items}
}

// POST /api/contract-bundles and PUT /api/contract-bundles/{id}
func (s *Server) handleBundleSave(w http.ResponseWriter, r *http.Request) {
	var in bundleInput
	if !decodeBody(w, r, &in) {
		return
	}
	ctx := r.Context()
	id := r.PathValue("id")
	actor := contractActor(userFrom(ctx))
	b, notes, ref, errs := in.normalize()
	if len(errs) == 0 && !s.insuranceExists(ctx, s.db, b.InsuranceID) {
		errs = append(errs, "That payer is not in the insurance master list.")
	}
	if len(errs) > 0 {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": strings.Join(errs, " "), "errors": errs})
		return
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not save the bundle")
		return
	}
	defer tx.Rollback(ctx)
	if err := lockContracts(ctx, tx); err != nil {
		writeErr(w, http.StatusInternalServerError, "could not save the bundle")
		return
	}
	existing, err := loadBundlesFor(ctx, tx, []string{b.InsuranceID})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not save the bundle")
		return
	}
	var old map[string]any
	if id != "" {
		found := false
		var on, or, oldIns string
		_ = tx.QueryRow(ctx, `SELECT notes, contract_ref, insurance_id FROM contract_bundles WHERE id = $1`, id).Scan(&on, &or, &oldIns)
		// The payer may have changed, so look the old row up under its own payer.
		all, _ := loadBundlesFor(ctx, tx, []string{oldIns})
		for _, e := range all {
			if e.ID == id {
				old, found = bundleAudit(e, on, or), true
			}
		}
		if !found {
			writeErr(w, http.StatusNotFound, "that bundle no longer exists")
			return
		}
	}
	if b.Active {
		for _, e := range existing {
			if e.ID == id || !e.Active || normPlan(e.Plan) != normPlan(b.Plan) || e.NPI != b.NPI || e.POS != b.POS ||
				!rangesOverlap(b.Start, b.End, e.Start, e.End) || requiredSet(e) != requiredSet(b) {
				continue
			}
			writeJSON(w, http.StatusConflict, map[string]any{"error": fmt.Sprintf(
				"Overlaps the active bundle %q, which has the same required codes for this payer and plan, effective %s. End-date or deactivate it first.",
				e.Name, describeRange(e.Start, e.End))})
			return
		}
	}
	var end any
	if b.End != "" {
		end = b.End
	}
	action := "created"
	if id == "" {
		id = "BNDL-" + newUID()
		_, err = tx.Exec(ctx, `INSERT INTO contract_bundles (id, name, insurance_id, plan_name, provider_npi, pos, amount_cents,
			effective_start, effective_end, active, notes, contract_ref, created_by, updated_by)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8::date,$9::date,$10,$11,$12,$13,$13)`,
			id, b.Name, b.InsuranceID, b.Plan, b.NPI, b.POS, b.AmountCents, b.Start, end, b.Active, notes, ref, actor)
	} else {
		action = "updated"
		if old["active"] == true && !b.Active {
			action = "deactivated"
		}
		_, err = tx.Exec(ctx, `UPDATE contract_bundles SET name=$2, insurance_id=$3, plan_name=$4, provider_npi=$5, pos=$6,
			amount_cents=$7, effective_start=$8::date, effective_end=$9::date, active=$10, notes=$11, contract_ref=$12,
			updated_by=$13, updated_at=now() WHERE id=$1`,
			id, b.Name, b.InsuranceID, b.Plan, b.NPI, b.POS, b.AmountCents, b.Start, end, b.Active, notes, ref, actor)
		if err == nil {
			_, err = tx.Exec(ctx, `DELETE FROM contract_bundle_items WHERE bundle_id = $1`, id)
		}
	}
	for _, it := range b.Items {
		if err != nil {
			break
		}
		_, err = tx.Exec(ctx, `INSERT INTO contract_bundle_items (bundle_id, cpt, modifier, required, min_units_x100, max_units_x100)
			VALUES ($1,$2,$3,$4,$5,$6)`, id, it.CPT, it.Modifier, it.Required, it.MinUnits, it.MaxUnits)
	}
	if err == nil {
		err = s.contractAudit(ctx, tx, "bundle", id, action, actor, old, bundleAudit(b, notes, ref))
	}
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not save the bundle")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

// GET /api/contract-bundles
func (s *Server) handleBundleList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	where, args := "TRUE", []any{}
	if v := strings.TrimSpace(q.Get("insuranceId")); v != "" {
		args = append(args, v)
		where += " AND b.insurance_id = $1"
	}
	switch q.Get("status") {
	case "inactive":
		where += " AND NOT b.active"
	case "all":
	default:
		where += " AND b.active"
	}
	rows, err := s.db.Query(r.Context(), `
		SELECT b.id, b.name, b.insurance_id, coalesce(i.name,''), b.plan_name, b.provider_npi, b.pos, b.amount_cents,
		       to_char(b.effective_start,'YYYY-MM-DD'), coalesce(to_char(b.effective_end,'YYYY-MM-DD'),''), b.active,
		       b.notes, b.contract_ref, b.is_demo, b.updated_by, b.updated_at,
		       coalesce((SELECT json_agg(json_build_object('cpt', it.cpt, 'modifier', it.modifier, 'required', it.required,
		                   'minUnitsX100', it.min_units_x100, 'maxUnitsX100', it.max_units_x100) ORDER BY it.required DESC, it.cpt)
		                 FROM contract_bundle_items it WHERE it.bundle_id = b.id), '[]')
		  FROM contract_bundles b LEFT JOIN insurance i ON i.id = b.insurance_id
		 WHERE `+where+` ORDER BY lower(coalesce(i.name,'')), lower(b.plan_name), lower(b.name), b.effective_start DESC LIMIT 1000`, args...)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not load bundles")
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, name, ins, insName, plan, npi, pos, start, end, notes, ref, ub string
		var amt int64
		var active, demo bool
		var ua time.Time
		var items json.RawMessage
		if err := rows.Scan(&id, &name, &ins, &insName, &plan, &npi, &pos, &amt, &start, &end, &active, &notes, &ref, &demo, &ub, &ua, &items); err != nil {
			writeErr(w, http.StatusInternalServerError, "could not load bundles")
			return
		}
		out = append(out, map[string]any{"id": id, "name": name, "insuranceId": ins, "insuranceName": insName, "planName": plan,
			"providerNpi": npi, "pos": pos, "amountCents": amt, "amount": centsString(amt), "effectiveStart": start, "effectiveEnd": end,
			"active": active, "notes": notes, "contractRef": ref, "isDemo": demo, "updatedBy": ub, "updatedAt": ua.UTC().Format(time.RFC3339),
			"items": items})
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": out, "canEdit": contractCanEdit(userFrom(r.Context()))})
}

// ---------- settings ----------

// GET /api/contract-settings
func (s *Server) handleContractSettingsGet(w http.ResponseWriter, r *http.Request) {
	t := loadTolerance(r.Context(), s.db)
	var by string
	var at time.Time
	_ = s.db.QueryRow(r.Context(), `SELECT updated_by, updated_at FROM contract_settings WHERE id = 1`).Scan(&by, &at)
	writeJSON(w, http.StatusOK, map[string]any{"toleranceCents": t.Cents, "toleranceAmount": centsString(t.Cents),
		"toleranceBp": t.BP, "tolerancePercent": centsString(t.BP), "updatedBy": by, "updatedAt": at.UTC().Format(time.RFC3339),
		"canEdit": contractCanEdit(userFrom(r.Context()))})
}

// PUT /api/contract-settings  {toleranceAmount: "0.01", tolerancePercent: "0"}
func (s *Server) handleContractSettingsPut(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ToleranceAmount  any `json:"toleranceAmount"`
		TolerancePercent any `json:"tolerancePercent"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	c, ok := parseCents(body.ToleranceAmount)
	bp, ok2 := parsePercentBP(body.TolerancePercent)
	if !ok || c < 0 || c > 100000 || !ok2 || bp > 5000 {
		writeErr(w, http.StatusUnprocessableEntity, "tolerance must be an amount from $0.00 to $1,000.00 and a percent from 0 to 50")
		return
	}
	ctx := r.Context()
	actor := contractActor(userFrom(ctx))
	old := loadTolerance(ctx, s.db)
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not save the tolerance")
		return
	}
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, `INSERT INTO contract_settings (id, tolerance_cents, tolerance_bp, updated_by, updated_at)
		VALUES (1,$1,$2,$3,now()) ON CONFLICT (id) DO UPDATE SET tolerance_cents=$1, tolerance_bp=$2, updated_by=$3, updated_at=now()`, c, bp, actor)
	if err == nil {
		err = s.contractAudit(ctx, tx, "settings", "tolerance", "updated", actor,
			map[string]any{"toleranceAmount": centsString(old.Cents), "tolerancePercent": centsString(old.BP)},
			map[string]any{"toleranceAmount": centsString(c), "tolerancePercent": centsString(bp)})
	}
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not save the tolerance")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
