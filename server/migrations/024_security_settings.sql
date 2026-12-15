-- Practice-wide security policy: one row, id = 1.
--
-- mfa_required: when true every account must use two-step verification (accounts without an
-- authenticator are sent to enrol at their next sign-in). When false it is optional: accounts
-- that turned it on still verify; the rest sign in with a password.
--
-- Defaults to true, matching the previous behaviour (MFA_ENFORCEMENT defaulted to "all").
-- MFA_ENFORCEMENT=none in the environment still overrides this and switches MFA off for everyone.
-- Additive and idempotent: applied at every API start.

CREATE TABLE IF NOT EXISTS security_settings (
  id            INT PRIMARY KEY DEFAULT 1 CHECK (id = 1),
  mfa_required  BOOLEAN NOT NULL DEFAULT true,
  updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_by    TEXT NOT NULL DEFAULT ''
);

INSERT INTO security_settings (id) VALUES (1) ON CONFLICT (id) DO NOTHING;
