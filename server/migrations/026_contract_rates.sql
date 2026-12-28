-- Contracted rates, bundle rates, and the underpayment / overpayment check made at payment posting.
--
-- Additive and idempotent: run by the API at every start (ensureContractSchema) and by docker
-- initdb on an empty database. Nothing here changes an existing table.
--
-- The payer is a row of the insurance master list (insurance.id). This application has no plan
-- master: a plan is the free-text plan_name on a patient's policy. A rate names a plan, or leaves
-- plan_name blank to apply to every plan of that payer; a rate for the exact plan wins.
--
-- Money is stored in whole cents (BIGINT) and percentages in hundredths of a percent, so no
-- calculation ever touches floating point.

CREATE TABLE IF NOT EXISTS contract_rates (
  id              TEXT PRIMARY KEY,
  insurance_id    TEXT NOT NULL,
  plan_name       TEXT NOT NULL DEFAULT '',
  cpt             TEXT NOT NULL,
  modifier        TEXT NOT NULL DEFAULT '',
  pos             TEXT NOT NULL DEFAULT '',
  provider_npi    TEXT NOT NULL DEFAULT '',
  -- fixed: amount_cents. pct_medicare: medicare_cents x percent_bp. pct_billed: billed x percent_bp.
  rate_type       TEXT NOT NULL DEFAULT 'fixed' CHECK (rate_type IN ('fixed', 'pct_medicare', 'pct_billed')),
  amount_cents    BIGINT NOT NULL DEFAULT 0 CHECK (amount_cents >= 0),
  medicare_cents  BIGINT NOT NULL DEFAULT 0 CHECK (medicare_cents >= 0),
  percent_bp      INTEGER NOT NULL DEFAULT 0 CHECK (percent_bp >= 0),   -- 11550 = 115.50%
  -- per_unit: multiplied by the line's units. per_visit: one amount whatever the units.
  unit_basis      TEXT NOT NULL DEFAULT 'per_unit' CHECK (unit_basis IN ('per_unit', 'per_visit')),
  effective_start DATE NOT NULL,
  effective_end   DATE,
  active          BOOLEAN NOT NULL DEFAULT TRUE,
  notes           TEXT NOT NULL DEFAULT '',
  contract_ref    TEXT NOT NULL DEFAULT '',
  is_demo         BOOLEAN NOT NULL DEFAULT FALSE,
  created_by      TEXT NOT NULL DEFAULT '',
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_by      TEXT NOT NULL DEFAULT '',
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (effective_end IS NULL OR effective_end >= effective_start)
);
CREATE INDEX IF NOT EXISTS idx_contract_rates_lookup
  ON contract_rates (insurance_id, cpt, effective_start);
CREATE INDEX IF NOT EXISTS idx_contract_rates_plan
  ON contract_rates (insurance_id, lower(plan_name), active);

CREATE TABLE IF NOT EXISTS contract_bundles (
  id              TEXT PRIMARY KEY,
  name            TEXT NOT NULL,
  insurance_id    TEXT NOT NULL,
  plan_name       TEXT NOT NULL DEFAULT '',
  provider_npi    TEXT NOT NULL DEFAULT '',
  pos             TEXT NOT NULL DEFAULT '',
  amount_cents    BIGINT NOT NULL CHECK (amount_cents >= 0),
  effective_start DATE NOT NULL,
  effective_end   DATE,
  active          BOOLEAN NOT NULL DEFAULT TRUE,
  notes           TEXT NOT NULL DEFAULT '',
  contract_ref    TEXT NOT NULL DEFAULT '',
  is_demo         BOOLEAN NOT NULL DEFAULT FALSE,
  created_by      TEXT NOT NULL DEFAULT '',
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_by      TEXT NOT NULL DEFAULT '',
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (effective_end IS NULL OR effective_end >= effective_start)
);
CREATE INDEX IF NOT EXISTS idx_contract_bundles_lookup
  ON contract_bundles (insurance_id, effective_start);

CREATE TABLE IF NOT EXISTS contract_bundle_items (
  bundle_id       TEXT NOT NULL REFERENCES contract_bundles(id) ON DELETE CASCADE,
  cpt             TEXT NOT NULL,
  modifier        TEXT NOT NULL DEFAULT '',
  required        BOOLEAN NOT NULL DEFAULT TRUE,
  min_units_x100  INTEGER NOT NULL DEFAULT 0,   -- 0 = no minimum
  max_units_x100  INTEGER NOT NULL DEFAULT 0,   -- 0 = no maximum
  PRIMARY KEY (bundle_id, cpt, modifier)
);

-- Who changed a rate, bundle or setting, when, and from what to what.
CREATE TABLE IF NOT EXISTS contract_audit (
  id          BIGSERIAL PRIMARY KEY,
  entity      TEXT NOT NULL,        -- 'rate' | 'bundle' | 'settings' | 'recalculation'
  entity_id   TEXT NOT NULL DEFAULT '',
  action      TEXT NOT NULL,
  changed_by  TEXT NOT NULL DEFAULT '',
  changed_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  old_value   JSONB,
  new_value   JSONB
);
CREATE INDEX IF NOT EXISTS idx_contract_audit_entity ON contract_audit (entity, entity_id, changed_at DESC);

CREATE TABLE IF NOT EXISTS contract_settings (
  id              INTEGER PRIMARY KEY DEFAULT 1 CHECK (id = 1),
  tolerance_cents BIGINT NOT NULL DEFAULT 1 CHECK (tolerance_cents >= 0),
  tolerance_bp    INTEGER NOT NULL DEFAULT 0 CHECK (tolerance_bp >= 0),  -- 0 = no percentage tolerance
  updated_by      TEXT NOT NULL DEFAULT '',
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
INSERT INTO contract_settings (id) VALUES (1) ON CONFLICT (id) DO NOTHING;

-- One row per insurance payment posting, holding everything as it was calculated at posting time.
-- A later payment from the same payer for the same charge supersedes the row (superseded_by) and
-- carries its follow-up work forward, so totals count each claim line once.
CREATE TABLE IF NOT EXISTS claim_line_variances (
  id                        TEXT PRIMARY KEY,
  charge_id                 TEXT NOT NULL,
  patient_id                TEXT NOT NULL DEFAULT '',
  claim_id                  TEXT NOT NULL DEFAULT '',
  posting_id                TEXT NOT NULL,
  adjustment_posting_ids    JSONB NOT NULL DEFAULT '[]'::jsonb,
  batch_id                  TEXT NOT NULL DEFAULT '',
  reference                 TEXT NOT NULL DEFAULT '',        -- check / EFT number on the payment
  source                    TEXT NOT NULL DEFAULT 'manual',   -- 'manual' | 'era' | 'backfill'
  payment_date              DATE,
  dos                       DATE,
  insurance_id              TEXT NOT NULL DEFAULT '',
  payer_name                TEXT NOT NULL DEFAULT '',
  plan_name                 TEXT NOT NULL DEFAULT '',
  provider                  TEXT NOT NULL DEFAULT '',
  provider_npi              TEXT NOT NULL DEFAULT '',
  cpt                       TEXT NOT NULL DEFAULT '',
  modifier                  TEXT NOT NULL DEFAULT '',
  pos                       TEXT NOT NULL DEFAULT '',
  units_x100                INTEGER NOT NULL DEFAULT 100,
  billed_cents              BIGINT NOT NULL DEFAULT 0,
  expected_cents            BIGINT,                 -- NULL: no contracted rate or bundle applied
  payer_allowed_cents       BIGINT,
  allowed_derived           BOOLEAN NOT NULL DEFAULT FALSE,  -- allowed = paid + patient responsibility
  paid_cents                BIGINT NOT NULL DEFAULT 0,
  deductible_cents          BIGINT NOT NULL DEFAULT 0,
  copay_cents               BIGINT NOT NULL DEFAULT 0,
  coinsurance_cents         BIGINT NOT NULL DEFAULT 0,
  patient_resp_cents        BIGINT NOT NULL DEFAULT 0,
  adjustment_cents          BIGINT NOT NULL DEFAULT 0,
  expected_adjustment_cents BIGINT,
  variance_cents            BIGINT,
  variance_bp               INTEGER,
  shortage_cents            BIGINT NOT NULL DEFAULT 0,
  status                    TEXT NOT NULL,
  bundled                   BOOLEAN NOT NULL DEFAULT FALSE,
  bundle_id                 TEXT NOT NULL DEFAULT '',
  bundle_name               TEXT NOT NULL DEFAULT '',
  bundle_group              TEXT NOT NULL DEFAULT '',
  bundle_expected_cents     BIGINT,
  note                      TEXT NOT NULL DEFAULT '',
  rate_id                   TEXT NOT NULL DEFAULT '',
  rate_snapshot             JSONB NOT NULL DEFAULT '{}'::jsonb,
  denial_reason             TEXT NOT NULL DEFAULT '',
  posting_note              TEXT NOT NULL DEFAULT '',
  superseded_by             TEXT NOT NULL DEFAULT '',
  work_status               TEXT,                   -- NULL: nothing to follow up
  assigned_to               TEXT NOT NULL DEFAULT '',
  follow_up                 DATE,
  appeal_ref                TEXT NOT NULL DEFAULT '',
  work_note                 TEXT NOT NULL DEFAULT '',
  recovered_cents           BIGINT NOT NULL DEFAULT 0,
  recovered_date            DATE,
  work_opened_at            TIMESTAMPTZ,
  is_demo                   BOOLEAN NOT NULL DEFAULT FALSE,
  created_by                TEXT NOT NULL DEFAULT '',
  created_at                TIMESTAMPTZ NOT NULL DEFAULT now(),
  calculated_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
  -- Posting ids are only unique within their charge (the browser makes them short), so the pair is
  -- the key: one check per payment.
  UNIQUE (charge_id, posting_id)
);
CREATE INDEX IF NOT EXISTS idx_clv_charge      ON claim_line_variances (charge_id, insurance_id, superseded_by);
CREATE INDEX IF NOT EXISTS idx_clv_patient     ON claim_line_variances (patient_id);
CREATE INDEX IF NOT EXISTS idx_clv_payment     ON claim_line_variances (payment_date);
CREATE INDEX IF NOT EXISTS idx_clv_dos         ON claim_line_variances (dos);
CREATE INDEX IF NOT EXISTS idx_clv_status      ON claim_line_variances (status) WHERE superseded_by = '';
CREATE INDEX IF NOT EXISTS idx_clv_work        ON claim_line_variances (work_status, follow_up) WHERE work_status IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_clv_claim       ON claim_line_variances (claim_id);
CREATE INDEX IF NOT EXISTS idx_clv_group       ON claim_line_variances (bundle_group) WHERE bundle_group <> '';
CREATE INDEX IF NOT EXISTS idx_clv_payer_plan  ON claim_line_variances (insurance_id, plan_name);

CREATE TABLE IF NOT EXISTS claim_line_variance_events (
  id           BIGSERIAL PRIMARY KEY,
  variance_id  TEXT NOT NULL,
  at           TIMESTAMPTZ NOT NULL DEFAULT now(),
  by_user      TEXT NOT NULL DEFAULT '',
  action       TEXT NOT NULL,
  from_value   TEXT NOT NULL DEFAULT '',
  to_value     TEXT NOT NULL DEFAULT '',
  note         TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_clv_events ON claim_line_variance_events (variance_id, at);
