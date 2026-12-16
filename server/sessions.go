package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Server-side sessions.
//
// A signed token alone cannot be withdrawn: it stays valid until it expires, whoever holds it.
// Each token therefore names a row in user_sessions, checked on every request, which is what makes
// signing out and the inactivity limit facts on the server rather than behaviour of the browser.

//go:embed migrations/025_session_security_and_mail.sql
var sessionSecuritySchemaSQL string

func (s *Server) ensureSessionSecuritySchema(ctx context.Context) error {
	if _, err := s.db.Exec(ctx, sessionSecuritySchemaSQL); err != nil {
		return fmt.Errorf("session security schema: %w", err)
	}
	return nil
}

const (
	defaultIdleMinutes = 30
	minIdleMinutes     = 5
	maxIdleMinutes     = 12 * 60

	// The browser reports activity at most once a minute and the row is refreshed at most every
	// 30 seconds, so last_seen_at trails real activity slightly. Without this allowance somebody
	// working right up to the limit could be signed out early.
	idleGrace = 2 * time.Minute
)

// idleMinutes is the one inactivity limit. The browser is told this value at sign-in rather than
// holding its own copy, so the two cannot disagree. SESSION_IDLE_MINUTES overrides the default.
func idleMinutes() int {
	n, err := strconv.Atoi(strings.TrimSpace(env("SESSION_IDLE_MINUTES", "")))
	if err != nil {
		return defaultIdleMinutes
	}
	return min(max(n, minIdleMinutes), maxIdleMinutes)
}

// startSession records a sign-in and returns the token for it.
func (s *Server) startSession(r *http.Request, u authedUser, remember bool) (string, error) {
	ttl := sessionTTL
	if remember {
		ttl = rememberedSessionTTL
	}
	id, expires := newUID(), time.Now().Add(ttl)
	ua := r.UserAgent()
	if len(ua) > 400 {
		ua = ua[:400]
	}
	if _, err := s.db.Exec(r.Context(),
		`INSERT INTO user_sessions (id, user_id, expires_at, ip, user_agent) VALUES ($1, $2, $3, $4, $5)`,
		id, u.UID, expires, clientIP(r), strings.ToValidUTF8(ua, "")); err != nil {
		return "", err
	}
	return s.signSessionToken(u, id, remember, expires)
}

// authError carries the status a refused session should be answered with.
type authError struct {
	status  int
	message string
}

func (e *authError) Error() string { return e.message }

var errSessionExpired = &authError{http.StatusUnauthorized, "session expired"}

// sessionUser turns a verified token into the account it belongs to, or says why not. Every
// property is re-read from the database: role, disabled, and whether the session is still live.
//
// touch records the request as activity. It is false for the event stream, which reconnects by
// itself and would otherwise keep an unattended session alive.
func (s *Server) sessionUser(ctx context.Context, claims *Claims, touch bool) (authedUser, error) {
	// A challenge token means the password was right and nothing else. It must never reach an
	// application endpoint, or the second factor becomes decorative.
	if claims.Purpose != "" {
		return authedUser{}, &authError{http.StatusUnauthorized, "verification is not complete"}
	}
	// Issued before sessions were recorded, so there is nothing that could revoke it.
	if claims.ID == "" {
		return authedUser{}, errSessionExpired
	}

	u := authedUser{UID: claims.UID, SessionID: claims.ID, Remember: claims.Remember}
	var disabled, ended, idle, stale bool
	err := s.db.QueryRow(ctx,
		`SELECT u.role, u.name, u.email, u.disabled, u.is_demo, u.session_epoch,
		        s.revoked_at IS NOT NULL OR s.expires_at <= now(),
		        s.last_seen_at < now() - make_interval(secs => $3),
		        s.last_seen_at < now() - interval '30 seconds'
		   FROM user_sessions s JOIN users u ON u.id = s.user_id
		  WHERE s.id = $1 AND s.user_id = $2`,
		claims.ID, claims.UID, (time.Duration(idleMinutes())*time.Minute+idleGrace).Seconds()).
		Scan(&u.Role, &u.Name, &u.Email, &disabled, &u.IsDemo, &u.SessionEpoch, &ended, &idle, &stale)
	if errors.Is(err, pgx.ErrNoRows) {
		return authedUser{}, errSessionExpired
	}
	if err != nil {
		// Not a 401: the browser signs out on one, and a database hiccup is not a sign-out.
		return authedUser{}, &authError{http.StatusServiceUnavailable, "could not check your session - please try again"}
	}
	if disabled {
		return authedUser{}, &authError{http.StatusForbidden, "this account has been disabled"}
	}
	// The token was issued before this account's sessions were revoked - by a password change, most
	// often. A remembered session has to end at that point or "remember me" would outlive the
	// credential it was granted against.
	if claims.Epoch != u.SessionEpoch {
		return authedUser{}, &authError{http.StatusUnauthorized, "your password changed - please sign in again"}
	}
	if ended {
		return authedUser{}, errSessionExpired
	}
	if idle {
		if s.endSession(ctx, u.SessionID, "idle") {
			s.recordLoginAudit(ctx, u, idleAuditText())
		}
		return authedUser{}, &authError{http.StatusUnauthorized, "you were signed out after a period of inactivity"}
	}
	if touch && stale {
		_, _ = s.db.Exec(ctx, `UPDATE user_sessions SET last_seen_at = now() WHERE id = $1`, u.SessionID)
	}
	return u, nil
}

func idleAuditText() string {
	return fmt.Sprintf("Session expired (%d min inactivity)", idleMinutes())
}

// endSession reports whether this call is the one that ended it, so it is audited exactly once.
func (s *Server) endSession(ctx context.Context, id, reason string) bool {
	if id == "" {
		return false
	}
	tag, err := s.db.Exec(ctx,
		`UPDATE user_sessions SET revoked_at = now(), revoke_reason = $2 WHERE id = $1 AND revoked_at IS NULL`,
		id, reason)
	return err == nil && tag.RowsAffected() == 1
}

// sessionLive lets a long-lived response notice that its session has ended since it started.
// A Firebase session has no row here, so it is not tracked.
func (s *Server) sessionLive(ctx context.Context, id string) bool {
	if id == "" {
		return true
	}
	var live bool
	if err := s.db.QueryRow(ctx,
		`SELECT revoked_at IS NULL AND expires_at > now() FROM user_sessions WHERE id = $1`, id).Scan(&live); err != nil {
		return !errors.Is(err, pgx.ErrNoRows)
	}
	return live
}

// handleLogout ends the session on the server, so a copied token stops working too.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	var body struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body) // the body is optional
	action, reason := "Logout", "logout"
	if body.Reason == "timeout" {
		action, reason = idleAuditText(), "idle"
	}
	if s.endSession(r.Context(), u.SessionID, reason) || u.SessionID == "" {
		s.recordLoginAudit(r.Context(), u, action)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleHeartbeat is how the browser reports activity that makes no other request - typing a long
// note, say. requireAuth has already refreshed the session by the time this runs.
func (s *Server) handleHeartbeat(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"idleMinutes": idleMinutes()})
}

// runAuthCleanup removes rows that can no longer affect anything.
func (s *Server) runAuthCleanup(ctx context.Context) {
	for {
		for _, q := range []string{
			`DELETE FROM user_sessions   WHERE expires_at < now() - interval '7 days' OR revoked_at < now() - interval '30 days'`,
			`DELETE FROM auth_throttle   WHERE window_start < now() - interval '1 day'`,
			`DELETE FROM password_resets WHERE expires_at < now() - interval '1 day'`,
		} {
			if _, err := s.db.Exec(ctx, q); err != nil {
				log.Printf("auth cleanup: %v", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Hour):
		}
	}
}
