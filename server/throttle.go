package main

import (
	"context"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// Limits on anything that can be guessed: passwords, authenticator codes, reset links.
//
// Every attempt is counted BEFORE it is checked, in one atomic statement, and given back if it
// turns out to be correct. Counting only failures afterwards would let a burst of parallel
// requests all pass the check before the first failure was recorded.

const (
	throttleWindow = 15 * time.Minute

	// One address from one network: what a person mistyping their password runs into.
	limitLoginPair = 5
	// One address from everywhere. Higher, so that a stranger at one network cannot lock a real
	// user out of their own account, while guessing from many networks is still bounded.
	limitLoginAccount = 30
	// One network against any address. A whole clinic can share one public IP.
	limitLoginIP = 100
	// Authenticator codes: only reached with the correct password, so this can be strict.
	limitMFA = 5
	// Re-entering the password for a sensitive change while signed in.
	limitReauth = 5

	limitForgotEmail = 3
	limitForgotIP    = 20
	limitResetIP     = 20
)

// takeAttempt counts one attempt and returns how long to wait if the limit is already used up
// (zero: go ahead), plus whether this is the attempt that first went over.
func (s *Server) takeAttempt(ctx context.Context, key, account string, limit int) (wait time.Duration, first bool, err error) {
	var n int
	var left float64
	err = s.db.QueryRow(ctx,
		`INSERT INTO auth_throttle AS t (key, account, attempts, window_start) VALUES ($1, $2, 1, now())
		 ON CONFLICT (key) DO UPDATE SET
		   attempts     = CASE WHEN t.window_start <= now() - make_interval(secs => $3) THEN 1 ELSE t.attempts + 1 END,
		   window_start = CASE WHEN t.window_start <= now() - make_interval(secs => $3) THEN now() ELSE t.window_start END
		 RETURNING attempts, extract(epoch FROM window_start + make_interval(secs => $3) - now())::float8`,
		key, account, throttleWindow.Seconds()).Scan(&n, &left)
	if err != nil {
		return 0, false, err
	}
	if n <= limit {
		return 0, false, nil
	}
	return max(time.Duration(left*float64(time.Second)), time.Second), n == limit+1, nil
}

// refundAttempt gives back an attempt that succeeded, leaving earlier failures counted.
func (s *Server) refundAttempt(ctx context.Context, key string) {
	_, _ = s.db.Exec(ctx, `UPDATE auth_throttle SET attempts = GREATEST(attempts - 1, 0) WHERE key = $1`, key)
}

func (s *Server) clearAttempts(ctx context.Context, key string) {
	_, _ = s.db.Exec(ctx, `DELETE FROM auth_throttle WHERE key = $1`, key)
}

func writeThrottled(w http.ResponseWriter, wait time.Duration) {
	mins := int(math.Ceil(wait.Minutes()))
	unit := "minutes"
	if mins == 1 {
		unit = "minute"
	}
	w.Header().Set("Retry-After", fmt.Sprint(int(math.Ceil(wait.Seconds()))))
	writeErr(w, http.StatusTooManyRequests, fmt.Sprintf("too many attempts - please try again in %d %s", mins, unit))
}

// throttleIP is the network an attempt is counted against. An IPv6 customer is normally handed a
// whole /64, so counting single addresses would give one machine an endless supply of them.
func throttleIP(r *http.Request) string {
	raw := clientIP(r)
	ip := net.ParseIP(raw)
	if ip == nil || ip.To4() != nil {
		return raw
	}
	return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

func throttleAccount(email string) string {
	email = strings.ToLower(strings.TrimSpace(email))
	if len(email) > 320 {
		email = email[:320]
	}
	return strings.ReplaceAll(strings.ToValidUTF8(email, ""), "\x00", "")
}

// allow takes one attempt and answers the request itself when it is refused.
func (s *Server) allow(w http.ResponseWriter, r *http.Request, key, account string, limit int, audit *authedUser, what string) bool {
	wait, first, err := s.takeAttempt(r.Context(), key, account, limit)
	if err != nil {
		log.Printf("throttle: %v", err)
		writeErr(w, http.StatusServiceUnavailable, "could not process that right now - please try again")
		return false
	}
	if wait == 0 {
		return true
	}
	if first && audit != nil {
		s.recordLoginAudit(r.Context(), *audit, what)
	}
	writeThrottled(w, wait)
	return false
}

// loginAttempt is the set of counters one password attempt uses.
type loginAttempt struct{ ip, pair, account string }

func (s *Server) beginLoginAttempt(w http.ResponseWriter, r *http.Request, email string) (loginAttempt, bool) {
	acct, ip := throttleAccount(email), throttleIP(r)
	a := loginAttempt{ip: "login-ip:" + ip, pair: "login:" + acct + "|" + ip, account: "login-acct:" + acct}
	who := &authedUser{Name: acct}
	// The pair comes before the account total: once one network is refused, its further attempts
	// no longer count towards locking the account for everybody else.
	ok := s.allow(w, r, a.ip, "", limitLoginIP, who, "Sign-in paused for a network: too many attempts") &&
		s.allow(w, r, a.pair, acct, limitLoginPair, who, "Sign-in paused: too many wrong passwords") &&
		s.allow(w, r, a.account, acct, limitLoginAccount, who, "Sign-in paused for this account: too many wrong passwords")
	return a, ok
}

func (s *Server) loginSucceeded(ctx context.Context, a loginAttempt) {
	s.clearAttempts(ctx, a.pair)
	s.refundAttempt(ctx, a.ip)
	s.refundAttempt(ctx, a.account)
}

// confirmPassword re-checks the signed-in user's password before a sensitive change, answering the
// request itself when it is wrong.
//
// 403, not 401: the browser client treats a 401 as an expired session and signs out, so a mistyped
// password would end the session instead of showing this message.
func (s *Server) confirmPassword(w http.ResponseWriter, r *http.Request, u authedUser, password string) bool {
	key := "reauth:" + u.UID
	if !s.allow(w, r, key, "", limitReauth, &u, "Password confirmation paused: too many wrong passwords") {
		return false
	}
	if _, err := s.authenticate(r.Context(), u.Email, password); err != nil {
		writeErr(w, http.StatusForbidden, "that password is not correct")
		return false
	}
	s.clearAttempts(r.Context(), key)
	return true
}

// ---------- password rules ----------

const (
	minPasswordLen = 12
	maxPasswordLen = 72 // bytes; bcrypt ignores or refuses anything beyond this
)

// checkNewPassword applies to every password being SET. Existing shorter ones keep working until
// they are next changed, so raising the minimum locks nobody out.
func checkNewPassword(password, email string) error {
	switch {
	case utf8.RuneCountInString(password) < minPasswordLen:
		return fmt.Errorf("password must be at least %d characters", minPasswordLen)
	case len(password) > maxPasswordLen:
		return fmt.Errorf("password must be at most %d characters", maxPasswordLen)
	case email != "" && strings.EqualFold(strings.TrimSpace(password), strings.TrimSpace(email)):
		return fmt.Errorf("password must not be the same as the email address")
	}
	return nil
}
