-- Server-side sessions, sign-in attempt limits, password reset links and outgoing mail accounts.
--
-- Additive and idempotent: applied at every API start.

-- One row per sign-in. The session token names the row, and every request checks it, so a session
-- can be ended from the server: by signing out, by inactivity, or by its absolute expiry.
CREATE TABLE IF NOT EXISTS user_sessions (
  id             TEXT PRIMARY KEY,
  user_id        TEXT NOT NULL,
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  last_seen_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  expires_at     TIMESTAMPTZ NOT NULL,
  revoked_at     TIMESTAMPTZ,
  revoke_reason  TEXT NOT NULL DEFAULT '',
  ip             TEXT NOT NULL DEFAULT '',
  user_agent     TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_user_sessions_user ON user_sessions(user_id);

-- Attempt counters for anything that can be guessed. `account` is the lower-cased address the
-- counter belongs to, so a password reset can clear it; empty where that does not apply.
CREATE TABLE IF NOT EXISTS auth_throttle (
  key           TEXT PRIMARY KEY,
  account       TEXT NOT NULL DEFAULT '',
  attempts      INTEGER NOT NULL DEFAULT 0,
  window_start  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_auth_throttle_account ON auth_throttle(account);

-- Emailed reset links. Only a hash of the link's token is stored.
CREATE TABLE IF NOT EXISTS password_resets (
  token_hash  TEXT PRIMARY KEY,
  user_id     TEXT NOT NULL,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  expires_at  TIMESTAMPTZ NOT NULL,
  used_at     TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_password_resets_user ON password_resets(user_id);

-- Outgoing mail. owner = '' is the practice account, set by a SUPER_ADMIN; any other value is a
-- user id and is that person's own sending account. password_enc is AES-GCM ciphertext.
CREATE TABLE IF NOT EXISTS mail_accounts (
  owner         TEXT PRIMARY KEY,
  host          TEXT NOT NULL,
  port          INTEGER NOT NULL,
  security      TEXT NOT NULL CHECK (security IN ('starttls', 'tls')),
  username      TEXT NOT NULL DEFAULT '',
  password_enc  TEXT NOT NULL DEFAULT '',
  from_email    TEXT NOT NULL,
  from_name     TEXT NOT NULL DEFAULT '',
  updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_by    TEXT NOT NULL DEFAULT ''
);

-- Whether staff may send from their own mail account instead of the practice one.
ALTER TABLE security_settings ADD COLUMN IF NOT EXISTS allow_user_mail BOOLEAN NOT NULL DEFAULT true;
