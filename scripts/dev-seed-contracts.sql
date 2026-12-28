-- DEVELOPMENT / DEMO SEED DATA for Contracted Rates and the payment variance check.
-- NOT A MIGRATION. NEVER RUN THIS AGAINST PRODUCTION.
--
-- Creates one clearly labelled demo payer, plan, patient and six open charges, plus a small fee
-- schedule and one bundle rate, so every variance outcome can be tried from the screens:
--
--   DOS          CPT    Billed   Contract                    Post this to see
--   2026-03-02   99213  150.00   100.00                      paid 100 -> PAID CORRECTLY
--   2026-03-03   99213  150.00   100.00                      allowed 85 paid 85 -> UNDERPAID 15
--   2026-03-04   99214  200.00   120.00                      allowed 140 -> OVERPAID 20
--   2026-03-05   99999  150.00   (none)                      any payment -> NO CONTRACT RATE
--   2026-03-06   99215  250.00   bundle "DEMO Annual visit"  post both lines: bundle 150.00
--   2026-03-06   36415   20.00     (99215 + 36415)           for the visit, lines BUNDLED
--
-- Everything it creates has an id beginning DEMO-, and every name says DEMO. Payment checks on a
-- DEMO- patient are stored with is_demo = true and are left out of real totals, reports and
-- exports unless the Demo data filter asks for them. scripts/dev-unseed-contracts.sql removes all
-- of it. Safe to run more than once.

\echo 'Seeding DEMO contracted-rate data. Do not run against production.'

BEGIN;

INSERT INTO insurance (id, name, payer_id, notes, status, created_by, created_at)
VALUES ('DEMO-INS-1', 'DEMO Health Plan (demo data)', 'DEMO1', 'Demo payer for contracted-rate testing. Not a real payer.', 'Active', 'demo seed', to_char(now(), 'YYYY-MM-DD'))
ON CONFLICT (id) DO NOTHING;

INSERT INTO patients (id, name, dob)
VALUES ('DEMO-PAT-1', 'DEMO Patient (demo data)', '1980-01-01')
ON CONFLICT (id) DO NOTHING;

INSERT INTO insurance_policies (id, patient_id, insurance_company, plan_name, member_id, status, priority, insurance_id, notes, created_by, created_at)
VALUES ('DEMO-POL-1', 'DEMO-PAT-1', 'DEMO Health Plan (demo data)', 'DEMO Gold PPO', 'DEMO000001', 'Active', 'Primary', 'DEMO-INS-1',
        'Demo policy. Not a real member.', 'demo seed', to_char(now(), 'YYYY-MM-DD'))
ON CONFLICT (id) DO NOTHING;

INSERT INTO charges (id, patient_id, dos, provider, cpt, charge, paid, writeoff, credits, memos, postings, charge_insurance_id, units, extra)
SELECT v.id, 'DEMO-PAT-1', v.dos, 'DEMO Provider', v.cpt, v.amt, 0, 0, 0, '[]', '[]', 'DEMO-POL-1', 1, '{"placeOfService": "11"}'
FROM (VALUES
  ('DEMO-CHG-1', '2026-03-02', '99213', 150.00),
  ('DEMO-CHG-2', '2026-03-03', '99213', 150.00),
  ('DEMO-CHG-3', '2026-03-04', '99214', 200.00),
  ('DEMO-CHG-4', '2026-03-05', '99999', 150.00),
  ('DEMO-CHG-5', '2026-03-06', '99215', 250.00),
  ('DEMO-CHG-6', '2026-03-06', '36415',  20.00)
) AS v(id, dos, cpt, amt)
ON CONFLICT (id) DO NOTHING;

INSERT INTO claims (id, patient_id, charge_id, payer, cpt, amount, submitted, status, extra)
SELECT replace(c.id, 'CHG', 'CLM'), c.patient_id, c.id, 'DEMO Health Plan (demo data)', c.cpt, c.charge, '2026-03-10', 'Submitted', '{}'
FROM charges c WHERE c.id LIKE 'DEMO-CHG-%'
ON CONFLICT (id) DO NOTHING;

INSERT INTO contract_rates (id, insurance_id, plan_name, cpt, rate_type, amount_cents, unit_basis, effective_start, effective_end, notes, contract_ref, is_demo, created_by, updated_by)
VALUES
  ('DEMO-RATE-1', 'DEMO-INS-1', 'DEMO Gold PPO', '99213', 'fixed', 10000, 'per_unit', '2026-01-01', '2026-12-31', 'Demo rate', 'DEMO-2026', TRUE, 'demo seed', 'demo seed'),
  ('DEMO-RATE-2', 'DEMO-INS-1', 'DEMO Gold PPO', '99214', 'fixed', 12000, 'per_unit', '2026-01-01', '2026-12-31', 'Demo rate', 'DEMO-2026', TRUE, 'demo seed', 'demo seed'),
  ('DEMO-RATE-3', 'DEMO-INS-1', 'DEMO Gold PPO', '99215', 'fixed', 16000, 'per_unit', '2026-01-01', '2026-12-31', 'Demo rate', 'DEMO-2026', TRUE, 'demo seed', 'demo seed'),
  ('DEMO-RATE-4', 'DEMO-INS-1', 'DEMO Gold PPO', '36415', 'fixed',  1000, 'per_unit', '2026-01-01', '2026-12-31', 'Demo rate', 'DEMO-2026', TRUE, 'demo seed', 'demo seed'),
  ('DEMO-RATE-5', 'DEMO-INS-1', 'DEMO Gold PPO', '99213', 'fixed',  9000, 'per_unit', '2025-01-01', '2025-12-31', 'Demo rate (prior year)', 'DEMO-2025', TRUE, 'demo seed', 'demo seed')
ON CONFLICT (id) DO NOTHING;

INSERT INTO contract_bundles (id, name, insurance_id, plan_name, amount_cents, effective_start, effective_end, notes, contract_ref, is_demo, created_by, updated_by)
VALUES ('DEMO-BUNDLE-1', 'DEMO Annual visit', 'DEMO-INS-1', 'DEMO Gold PPO', 15000, '2026-01-01', '2026-12-31', 'Demo bundle', 'DEMO-2026', TRUE, 'demo seed', 'demo seed')
ON CONFLICT (id) DO NOTHING;

INSERT INTO contract_bundle_items (bundle_id, cpt, modifier, required)
VALUES ('DEMO-BUNDLE-1', '99215', '', TRUE), ('DEMO-BUNDLE-1', '36415', '', TRUE)
ON CONFLICT DO NOTHING;

COMMIT;

\echo 'Done. Sign in, open a batch, then post to DEMO Patient (demo data) under DEMO Health Plan.'
