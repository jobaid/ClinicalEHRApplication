package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Practice-wide two-step verification policy.
//
// Three inputs decide what a sign-in asks for:
//
//   - security_settings.mfa_required: the practice setting, switched on and off by a SUPER_ADMIN
//     from Settings -> Security. On means every account must use an authenticator; off means it
//     is optional per account.
//   - the account's own enrolment (user_mfa.enabled): an account that turned two-step
//     verification on is asked for a code even when the practice does not require it.
//   - MFA_ENFORCEMENT=none in the environment: the operator's emergency override. It switches MFA
//     off for everyone, enrolled or not, without deleting any enrolment - for the case where the
//     practice setting itself has locked people out. It cannot be changed from the UI.

//go:embed migrations/024_security_settings.sql
var securitySettingsSchemaSQL string

func (s *Server) ensureSecuritySettingsSchema(ctx context.Context) error {
	if _, err := s.db.Exec(ctx, securitySettingsSchemaSQL); err != nil {
		return fmt.Errorf("security settings schema: %w", err)
	}
	return nil
}

// mfaEnvOverride reports whether the operator has switched MFA off for everyone.
func mfaEnvOverride() bool {
	return strings.EqualFold(strings.TrimSpace(env("MFA_ENFORCEMENT", "all")), "none")
}

// mfaPolicyRequired is the stored practice setting, ignoring the environment override.
// Fails closed: if the setting cannot be read, MFA is treated as required, which is what the
// system did before the setting existed.
func (s *Server) mfaPolicyRequired(ctx context.Context) bool {
	var required bool
	if err := s.db.QueryRow(ctx,
		`SELECT mfa_required FROM security_settings WHERE id = 1`).Scan(&required); err != nil {
		return true
	}
	return required
}

// mfaEnforced reports whether every account must satisfy MFA to sign in right now.
func (s *Server) mfaEnforced(ctx context.Context) bool {
	if mfaEnvOverride() {
		return false
	}
	return s.mfaPolicyRequired(ctx)
}

// handleMFAPolicy lets a SUPER_ADMIN turn the practice-wide requirement on or off.
// The current password is required either way: an unlocked browser must not be enough to remove
// the second factor from every account in the practice.
func (s *Server) handleMFAPolicy(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	if denyDemo(w, u) {
		return
	}
	if u.Role != "SUPER_ADMIN" {
		writeErr(w, http.StatusForbidden, "only an account admin may change the two-step verification policy")
		return
	}
	var body struct {
		Required *bool  `json:"required"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Required == nil {
		writeErr(w, http.StatusBadRequest, "malformed request")
		return
	}
	if _, err := s.authenticate(r.Context(), u.Email, body.Password); err != nil {
		// 403, not 401: the browser client treats any 401 as an expired session and signs out, so a
		// mistyped password would end the session instead of showing this message. Matches
		// handleChangePassword.
		writeErr(w, http.StatusForbidden, "that password is not correct")
		return
	}
	if _, err := s.db.Exec(r.Context(),
		`INSERT INTO security_settings (id, mfa_required, updated_at, updated_by)
		 VALUES (1, $1, now(), $2)
		 ON CONFLICT (id) DO UPDATE
		   SET mfa_required = EXCLUDED.mfa_required,
		       updated_at   = EXCLUDED.updated_at,
		       updated_by   = EXCLUDED.updated_by`,
		*body.Required, u.Email); err != nil {
		writeErr(w, http.StatusInternalServerError, "could not save the two-step verification policy")
		return
	}
	action := "Practice two-step verification requirement turned OFF"
	if *body.Required {
		action = "Practice two-step verification requirement turned ON"
	}
	s.recordLoginAudit(r.Context(), u, action)
	writeJSON(w, http.StatusOK, s.mfaPolicyInfo(r.Context()))
}

// mfaPolicyInfo is the policy as the Settings screen shows it.
func (s *Server) mfaPolicyInfo(ctx context.Context) map[string]any {
	var required bool
	var updatedAt time.Time
	var updatedBy string
	if err := s.db.QueryRow(ctx,
		`SELECT mfa_required, updated_at, updated_by FROM security_settings WHERE id = 1`).
		Scan(&required, &updatedAt, &updatedBy); err != nil {
		required, updatedBy = true, ""
	}
	info := map[string]any{
		"policyRequired":  required,
		"envOverride":     mfaEnvOverride(),
		"policyUpdatedBy": updatedBy,
	}
	if !updatedAt.IsZero() && updatedBy != "" {
		info["policyUpdatedAt"] = updatedAt.UTC().Format(time.RFC3339)
	}
	return info
}
