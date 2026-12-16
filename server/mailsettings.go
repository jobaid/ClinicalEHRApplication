package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
)

// Outgoing mail accounts: one for the practice, set by a SUPER_ADMIN, and optionally one per
// person, which is used for the mail that person sends.
//
// Stored passwords are encrypted and are never returned: the screens only learn that one exists.

const practiceMailOwner = "" // the mail_accounts row that belongs to the practice

var (
	errMailNotConfigured = errors.New("email is not set up yet - an administrator can do this in Settings, under Email")
	errMailSecret        = errors.New("the saved email password can no longer be read - please enter it again in Settings, under Email")
)

type mailAccount struct {
	Host, Security, Username, PasswordEnc string
	Port                                  int
	FromEmail, FromName                   string
	UpdatedAt                             time.Time
	UpdatedBy                             string
}

// mailKey is separate from the MFA key, though both derive from JWT_SECRET by default.
func (s *Server) mailKey() []byte {
	mac := hmac.New(sha256.New, s.jwtSecret)
	mac.Write([]byte("medbill/mail-password-encryption/v1"))
	return mac.Sum(nil)
}

func (s *Server) loadMailAccount(ctx context.Context, owner string) (mailAccount, bool, error) {
	var a mailAccount
	err := s.db.QueryRow(ctx,
		`SELECT host, port, security, username, password_enc, from_email, from_name, updated_at, updated_by
		   FROM mail_accounts WHERE owner = $1`, owner).
		Scan(&a.Host, &a.Port, &a.Security, &a.Username, &a.PasswordEnc, &a.FromEmail, &a.FromName, &a.UpdatedAt, &a.UpdatedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, false, nil
	}
	return a, err == nil, err
}

func (s *Server) mailConfigFrom(a mailAccount, owner string) (smtpConfig, error) {
	c := smtpConfig{
		Host: a.Host, Port: strconv.Itoa(a.Port), User: a.Username, Security: a.Security,
		From: a.FromEmail, FromName: a.FromName, PublicOnly: owner != practiceMailOwner,
	}
	if a.PasswordEnc != "" {
		pass, err := openSecret(s.mailKey(), a.PasswordEnc)
		if err != nil {
			return smtpConfig{}, errMailSecret
		}
		c.Pass = pass
	}
	return c, nil
}

// envMailConfig reads the SMTP_* variables, used when nothing has been saved in Settings.
func envMailConfig() (smtpConfig, bool) {
	c := smtpConfig{
		Host:     strings.TrimSpace(os.Getenv("SMTP_HOST")),
		Port:     env("SMTP_PORT", "587"),
		User:     strings.TrimSpace(os.Getenv("SMTP_USER")),
		Pass:     os.Getenv("SMTP_PASSWORD"),
		From:     strings.TrimSpace(os.Getenv("SMTP_FROM")),
		Security: "auto",
	}
	if c.Port == "465" {
		c.Security = "tls"
	}
	return c, c.Host != "" && c.From != ""
}

// practiceMail is the account used for anything the system itself sends.
func (s *Server) practiceMail(ctx context.Context) (smtpConfig, error) {
	a, found, err := s.loadMailAccount(ctx, practiceMailOwner)
	if err != nil {
		return smtpConfig{}, err
	}
	if found {
		return s.mailConfigFrom(a, practiceMailOwner)
	}
	if c, ok := envMailConfig(); ok {
		return c, nil
	}
	return smtpConfig{}, errMailNotConfigured
}

func (s *Server) userMailAllowed(ctx context.Context) bool {
	var ok bool
	err := s.db.QueryRow(ctx, `SELECT allow_user_mail FROM security_settings WHERE id = 1`).Scan(&ok)
	return err == nil && ok
}

// mailFor is the account used for mail a person sends: their own if they have one and the practice
// allows it, otherwise the practice's. A broken personal account is an error rather than a silent
// switch to a different sender.
func (s *Server) mailFor(ctx context.Context, u authedUser) (smtpConfig, error) {
	if s.userMailAllowed(ctx) {
		a, found, err := s.loadMailAccount(ctx, u.UID)
		if err != nil {
			return smtpConfig{}, err
		}
		if found {
			return s.mailConfigFrom(a, u.UID)
		}
	}
	return s.practiceMail(ctx)
}

// ---------- endpoints ----------

// mailOwner decides whose account a request is about, and whether the caller may touch it. The
// owner comes from the route and the session, never from the request.
func (s *Server) mailOwner(w http.ResponseWriter, r *http.Request) (u authedUser, owner string, ok bool) {
	u = userFrom(r.Context())
	if denyDemo(w, u) {
		return u, "", false
	}
	if strings.HasPrefix(r.URL.Path, "/api/admin/") {
		if u.Role != "SUPER_ADMIN" {
			writeErr(w, http.StatusForbidden, "only an account admin may manage the practice email account")
			return u, "", false
		}
		return u, practiceMailOwner, true
	}
	if (r.Method == http.MethodPut || r.Method == http.MethodPost) && !s.userMailAllowed(r.Context()) {
		writeErr(w, http.StatusForbidden, "your practice does not allow personal email accounts")
		return u, "", false
	}
	return u, u.UID, true
}

func (s *Server) handleMailGet(w http.ResponseWriter, r *http.Request) {
	if _, owner, ok := s.mailOwner(w, r); ok {
		s.writeMailAccount(w, r, owner)
	}
}

func (s *Server) writeMailAccount(w http.ResponseWriter, r *http.Request, owner string) {
	a, found, err := s.loadMailAccount(r.Context(), owner)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not load the email settings")
		return
	}
	out := map[string]any{"configured": found, "allowUserMail": s.userMailAllowed(r.Context())}
	if found {
		out["host"], out["port"], out["security"] = a.Host, a.Port, a.Security
		out["username"], out["hasPassword"] = a.Username, a.PasswordEnc != ""
		out["fromEmail"], out["fromName"] = a.FromEmail, a.FromName
		out["updatedAt"], out["updatedBy"] = a.UpdatedAt.UTC().Format(time.RFC3339), a.UpdatedBy
	}
	if c, err := s.practiceMail(r.Context()); err == nil {
		out["practiceFrom"] = c.From
	}
	writeJSON(w, http.StatusOK, out)
}

var (
	mailHostRe    = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.\-]{0,251}[A-Za-z0-9])?$`)
	userMailPorts = []int{465, 587, 2525}
)

func hasControl(v string) bool { return strings.ContainsFunc(v, unicode.IsControl) }

func (s *Server) handleMailSave(w http.ResponseWriter, r *http.Request) {
	u, owner, ok := s.mailOwner(w, r)
	if !ok {
		return
	}
	var b struct {
		Host, Security, Username, Password, FromEmail, FromName string
		Port                                                    int
		CurrentPassword                                         string
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&b); err != nil {
		writeErr(w, http.StatusBadRequest, "malformed request")
		return
	}
	b.Host, b.Username, b.FromName = strings.TrimSpace(b.Host), strings.TrimSpace(b.Username), strings.TrimSpace(b.FromName)
	from, fromOK := cleanAddress(b.FromEmail)

	problem := ""
	switch {
	case !mailHostRe.MatchString(b.Host):
		problem = "enter the mail server name, for example smtp.gmail.com"
	case b.Port < 1 || b.Port > 65535:
		problem = "enter a valid port, usually 587 or 465"
	case owner != practiceMailOwner && !slices.Contains(userMailPorts, b.Port):
		problem = "the port must be 587, 465 or 2525"
	case b.Security != "starttls" && b.Security != "tls":
		problem = "choose STARTTLS or SSL/TLS encryption"
	case !fromOK:
		problem = "enter a valid sender address"
	case len(b.Username) > 320 || len(b.FromName) > 100 || len(b.Password) > 512 ||
		hasControl(b.Username) || hasControl(b.FromName) || hasControl(b.Password):
		problem = "one of the fields is too long or contains invalid characters"
	}
	if problem != "" {
		writeErr(w, http.StatusBadRequest, problem)
		return
	}

	// Password reset links go out through the practice account. Somebody able to point it at their
	// own server could collect them, so an unlocked browser is not enough to change it.
	if owner == practiceMailOwner && !s.confirmPassword(w, r, u, b.CurrentPassword) {
		return
	}

	old, found, err := s.loadMailAccount(r.Context(), owner)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not load the email settings")
		return
	}
	enc := ""
	switch {
	case b.Username == "":
		// A relay that needs no sign-in; nothing to store.
	case b.Password != "":
		if enc, err = sealSecret(s.mailKey(), b.Password); err != nil {
			writeErr(w, http.StatusInternalServerError, "could not save the email settings")
			return
		}
	case found && old.PasswordEnc != "" && strings.EqualFold(old.Host, b.Host) && old.Port == b.Port && old.Username == b.Username:
		enc = old.PasswordEnc
	default:
		// Never carried over to a different server, or changing the server field would be a way to
		// have the saved password delivered to somebody else.
		writeErr(w, http.StatusBadRequest, "enter the email password")
		return
	}

	if _, err := s.db.Exec(r.Context(),
		`INSERT INTO mail_accounts (owner, host, port, security, username, password_enc, from_email, from_name, updated_at, updated_by)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now(), $9)
		 ON CONFLICT (owner) DO UPDATE SET
		   host = EXCLUDED.host, port = EXCLUDED.port, security = EXCLUDED.security,
		   username = EXCLUDED.username, password_enc = EXCLUDED.password_enc,
		   from_email = EXCLUDED.from_email, from_name = EXCLUDED.from_name,
		   updated_at = now(), updated_by = EXCLUDED.updated_by`,
		owner, b.Host, b.Port, b.Security, b.Username, enc, from, b.FromName, u.Email); err != nil {
		writeErr(w, http.StatusInternalServerError, "could not save the email settings")
		return
	}
	s.recordLoginAudit(r.Context(), u, mailAuditLabel(owner)+" saved: "+from+" via "+b.Host)
	s.writeMailAccount(w, r, owner)
}

func mailAuditLabel(owner string) string {
	if owner == practiceMailOwner {
		return "Practice email account"
	}
	return "Personal email account"
}

func (s *Server) handleMailDelete(w http.ResponseWriter, r *http.Request) {
	u, owner, ok := s.mailOwner(w, r)
	if !ok {
		return
	}
	tag, err := s.db.Exec(r.Context(), `DELETE FROM mail_accounts WHERE owner = $1`, owner)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not remove the email account")
		return
	}
	if tag.RowsAffected() > 0 {
		s.recordLoginAudit(r.Context(), u, mailAuditLabel(owner)+" removed")
	}
	s.writeMailAccount(w, r, owner)
}

// handleMailTest sends a fixed message through the SAVED account, so what is tested is what will
// be used.
func (s *Server) handleMailTest(w http.ResponseWriter, r *http.Request) {
	u, owner, ok := s.mailOwner(w, r)
	if !ok {
		return
	}
	var b struct{ To string }
	if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
		writeErr(w, http.StatusBadRequest, "malformed request")
		return
	}
	to, valid := cleanAddress(b.To)
	if !valid {
		writeErr(w, http.StatusBadRequest, "enter a valid address to send the test to")
		return
	}
	if !s.allow(w, r, "mail-test:"+u.UID, "", 10, nil, "") {
		return
	}
	var cfg smtpConfig
	var err error
	if owner == practiceMailOwner {
		cfg, err = s.practiceMail(r.Context())
	} else {
		var a mailAccount
		var found bool
		if a, found, err = s.loadMailAccount(r.Context(), owner); err == nil {
			if !found {
				err = errors.New("save your email account first")
			} else {
				cfg, err = s.mailConfigFrom(a, owner)
			}
		}
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	msg := plainMail(cfg.from(), to, "Test message from "+mfaIssuer,
		"This is a test message. If you are reading it, outgoing email is working.\n")
	if err := sendMail(r.Context(), cfg, to, msg); err != nil {
		log.Printf("mail test via %s failed: %v", cfg.Host, err)
		writeErr(w, http.StatusBadGateway, explainMailError(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sent": true, "to": to})
}

// handleMailPolicy lets a SUPER_ADMIN decide whether staff may send from their own accounts.
func (s *Server) handleMailPolicy(w http.ResponseWriter, r *http.Request) {
	u, owner, ok := s.mailOwner(w, r)
	if !ok {
		return
	}
	var b struct{ AllowUserMail *bool }
	if err := json.NewDecoder(r.Body).Decode(&b); err != nil || b.AllowUserMail == nil {
		writeErr(w, http.StatusBadRequest, "malformed request")
		return
	}
	if _, err := s.db.Exec(r.Context(),
		`INSERT INTO security_settings (id, allow_user_mail) VALUES (1, $1)
		 ON CONFLICT (id) DO UPDATE SET allow_user_mail = EXCLUDED.allow_user_mail`, *b.AllowUserMail); err != nil {
		writeErr(w, http.StatusInternalServerError, "could not save that setting")
		return
	}
	state := "OFF"
	if *b.AllowUserMail {
		state = "ON"
	}
	s.recordLoginAudit(r.Context(), u, "Personal email accounts turned "+state)
	s.writeMailAccount(w, r, owner)
}
