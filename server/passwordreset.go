package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// "Forgot password?": a single-use link. An account admin's goes to the address they sign in with.
// Everybody else's goes to the account admins, who set the new password or pass the link on: staff
// sign-in addresses need not be real mailboxes. An admin can set any staff password already, so
// this hands them nothing new.
//
// The request always gets the same answer, whether or not the address has an account, and the work
// happens in the background, so neither the text nor the timing reveals who has one.
//
// A reset replaces the password only. Two-step verification is still asked for afterwards, so
// control of a mailbox alone is not enough to get into an account that uses it.

const passwordResetTTL = 30 * time.Minute

// publicURL is the address put in emailed links: APP_URL, or else the first allowed origin.
//
// It is configuration, never the request's Host header. That header is chosen by whoever sends the
// request, and trusting it would let a stranger have a real user emailed a link to their own site.
func publicURL(origins string) string {
	base := strings.TrimSpace(env("APP_URL", ""))
	if base == "" {
		base = strings.TrimSpace(strings.Split(origins, ",")[0])
	}
	if p, err := url.Parse(base); err != nil || p.Host == "" || (p.Scheme != "https" && p.Scheme != "http") {
		return ""
	}
	return strings.TrimRight(base, "/")
}

// passwordResetReady reports whether links can be sent at all.
func (s *Server) passwordResetReady(ctx context.Context) bool {
	if s.appURL == "" || firebaseProjectID() != "" { // with Firebase, the password is not ours to set
		return false
	}
	_, err := s.practiceMail(ctx)
	return err == nil
}

// GET /api/auth/password/forgot - lets the login page say "ask your administrator" instead of
// promising an email that cannot be sent.
func (s *Server) handleForgotStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"enabled": s.passwordResetReady(r.Context())})
}

// POST /api/auth/password/forgot
func (s *Server) handleForgotPassword(w http.ResponseWriter, r *http.Request) {
	var b struct{ Email string }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&b); err != nil {
		writeErr(w, http.StatusBadRequest, "malformed request")
		return
	}
	email, ok := cleanAddress(b.Email)
	if !ok {
		writeErr(w, http.StatusBadRequest, "enter a valid email address")
		return
	}
	if !s.allow(w, r, "forgot-ip:"+throttleIP(r), "", limitForgotIP, nil, "") {
		return
	}
	if !s.passwordResetReady(r.Context()) {
		writeErr(w, http.StatusServiceUnavailable, "password reset by email is not set up - please ask your administrator")
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := s.sendPasswordReset(ctx, email); err != nil {
			log.Printf("password reset: %v", err)
		}
	}()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) sendPasswordReset(ctx context.Context, email string) error {
	// Over the limit is silent: saying so would confirm that the address is being handled.
	if wait, _, err := s.takeAttempt(ctx, "forgot:"+throttleAccount(email), "", limitForgotEmail); err != nil || wait > 0 {
		return err
	}
	var u authedUser
	err := s.db.QueryRow(ctx,
		`SELECT id, email, name, role FROM users WHERE lower(email) = lower($1) AND NOT disabled AND NOT is_demo`, email).
		Scan(&u.UID, &u.Email, &u.Name, &u.Role)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	recipients, err := s.resetRecipients(ctx, u)
	if err != nil {
		return err
	}
	if len(recipients) == 0 {
		return fmt.Errorf("no usable email address to send the link for account %s to", u.UID)
	}
	cfg, err := s.practiceMail(ctx)
	if err != nil {
		return err
	}

	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return err
	}
	token := base64.RawURLEncoding.EncodeToString(buf)
	if _, err := s.db.Exec(ctx,
		`INSERT INTO password_resets (token_hash, user_id, expires_at) VALUES ($1, $2, $3)`,
		hashTrustedToken(token), u.UID, time.Now().Add(passwordResetTTL)); err != nil {
		return err
	}

	// After the #, so the token is never sent to a web server and cannot end up in its logs.
	link := s.appURL + "/#reset=" + token
	subject, body := resetMessage(u, link)
	var sent []string
	var failed error
	for _, to := range recipients {
		if err := sendMail(ctx, cfg, to, plainMail(cfg.from(), to, subject, body)); err != nil {
			failed = fmt.Errorf("sending the reset link: %w", err)
			continue
		}
		sent = append(sent, to)
	}
	if len(sent) == 0 {
		s.recordLoginAudit(ctx, u, "Password reset email could not be sent")
		return failed
	}
	s.recordLoginAudit(ctx, u, "Password reset link emailed to "+strings.Join(sent, ", "))
	return failed
}

// resetRecipients always reads addresses on file, never the one typed into the form.
func (s *Server) resetRecipients(ctx context.Context, u authedUser) ([]string, error) {
	if u.Role == "SUPER_ADMIN" {
		if to, ok := cleanAddress(u.Email); ok {
			return []string{to}, nil
		}
		return nil, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT email FROM users WHERE role = 'SUPER_ADMIN' AND NOT disabled AND NOT is_demo ORDER BY email`)
	if err != nil {
		return nil, err
	}
	emails, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range emails {
		if to, ok := cleanAddress(e); ok {
			out = append(out, to)
		}
	}
	return out, nil
}

func resetMessage(u authedUser, link string) (subject, body string) {
	terms := fmt.Sprintf("It works once and expires in %d minutes.\n\n", int(passwordResetTTL.Minutes()))
	if u.Role == "SUPER_ADMIN" {
		return "Reset your password", "Hello" + greetingName(u.Name) + ",\n\n" +
			"Somebody asked to reset the password for your account. To choose a new one, open this link:\n\n" +
			link + "\n\n" + terms +
			"If this was not you, ignore this message. Your password has not changed.\n"
	}
	who := u.Email
	if name := greetingName(u.Name); name != "" {
		who = name[1:] + " (" + u.Email + ")"
	}
	return "Password reset requested for " + u.Email, "Hello,\n\n" +
		"Somebody asked to reset the password for " + who + ".\n\n" +
		"Check with them that they asked. Then open this link to set a new password for them, or " +
		"forward it so they can choose their own:\n\n" +
		link + "\n\n" + terms +
		"You can also set their password at any time in Settings, User accounts.\n\n" +
		"If they did not ask, ignore this message. Their password has not changed.\n"
}

func greetingName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" || hasControl(name) || len(name) > 100 {
		return ""
	}
	return " " + name
}

// POST /api/auth/password/reset
func (s *Server) handlePasswordReset(w http.ResponseWriter, r *http.Request) {
	var b struct{ Token, NewPassword string }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&b); err != nil {
		writeErr(w, http.StatusBadRequest, "malformed request")
		return
	}
	if !s.allow(w, r, "reset-ip:"+throttleIP(r), "", limitResetIP, nil, "") {
		return
	}
	const badLink = "this link has expired or was already used - please request a new one"
	hash := hashTrustedToken(b.Token)

	// Looked up first so a password that is too short does not use the link up.
	var u authedUser
	if err := s.db.QueryRow(r.Context(),
		`SELECT u.id, u.email, u.name, u.role FROM password_resets p JOIN users u ON u.id = p.user_id
		  WHERE p.token_hash = $1 AND p.used_at IS NULL AND p.expires_at > now() AND NOT u.disabled AND NOT u.is_demo`,
		hash).Scan(&u.UID, &u.Email, &u.Name, &u.Role); err != nil {
		writeErr(w, http.StatusBadRequest, badLink)
		return
	}
	if err := checkNewPassword(b.NewPassword, u.Email); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// The claim is this UPDATE, so two requests with the same link cannot both succeed.
	tag, err := s.db.Exec(r.Context(),
		`UPDATE password_resets SET used_at = now() WHERE token_hash = $1 AND used_at IS NULL AND expires_at > now()`, hash)
	if err != nil || tag.RowsAffected() != 1 {
		writeErr(w, http.StatusBadRequest, badLink)
		return
	}
	if err := s.setPassword(r.Context(), u.UID, b.NewPassword); err != nil {
		writeErr(w, http.StatusInternalServerError, "could not change the password - please request a new link")
		return
	}
	s.recordLoginAudit(r.Context(), u, "Password reset by emailed link")
	// Named because the person holding the link may be an admin resetting somebody else's.
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "email": u.Email})
}
