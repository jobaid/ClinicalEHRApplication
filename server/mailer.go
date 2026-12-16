package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strings"
	"syscall"
	"time"
)

// Outgoing mail.
//
// smtp.SendMail is not used because it upgrades to TLS only if the server happens to offer it,
// cannot speak implicit TLS (port 465), has no timeout, and knows only AUTH PLAIN - which
// Microsoft 365 does not accept.

// statusUpstreamFailed answers a request that failed because an outside service did. It is not
// 502 or 504: Cloudflare replaces the body of those with its own error page, so the person never
// saw the reason.
const statusUpstreamFailed = http.StatusUnprocessableEntity

type smtpConfig struct {
	Host, Port, User, Pass string
	From, FromName         string

	// "starttls" and "tls" refuse to send without encryption. "auto" is only used for the SMTP_*
	// environment variables, whose behaviour before this setting existed was to upgrade if offered.
	Security string

	// Set for accounts entered by ordinary staff: refuse to connect to private addresses, so the
	// form cannot be used to probe the server's own network.
	PublicOnly bool
}

// from is the header form, "Name <address>", with the name encoded if it needs to be.
func (c smtpConfig) from() string {
	return (&mail.Address{Name: c.FromName, Address: c.From}).String()
}

const (
	mailDialTimeout  = 15 * time.Second
	mailTotalTimeout = 60 * time.Second
)

// mailRootCAs is nil (the system's certificates) everywhere except in tests.
var mailRootCAs *x509.CertPool

var errPrivateMailHost = errors.New("that mail server address is not allowed")

var carrierGradeNAT = &net.IPNet{IP: net.IPv4(100, 64, 0, 0).To4(), Mask: net.CIDRMask(10, 32)}

func isPublicIP(ip net.IP) bool {
	return ip != nil && ip.IsGlobalUnicast() && !ip.IsPrivate() && !carrierGradeNAT.Contains(ip)
}

// sendMail delivers one complete message (headers and body) to one recipient.
func sendMail(ctx context.Context, c smtpConfig, to string, msg []byte) error {
	// These two ports have a fixed meaning. The wrong pairing only ever hangs or is cut off.
	if c.Security != "auto" {
		switch c.Port {
		case "465":
			c.Security = "tls"
		case "587":
			c.Security = "starttls"
		}
	}
	d := net.Dialer{Timeout: mailDialTimeout}
	if c.PublicOnly {
		// Checked on the address actually being dialled, after DNS, so a hostname that resolves to
		// an internal address is refused as well.
		d.Control = func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil || !isPublicIP(net.ParseIP(host)) {
				return errPrivateMailHost
			}
			return nil
		}
	}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(c.Host, c.Port))
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(mailTotalTimeout))

	tlsCfg := &tls.Config{ServerName: c.Host, MinVersion: tls.VersionTLS12, RootCAs: mailRootCAs}
	encrypted := c.Security == "tls"
	if encrypted {
		conn = tls.Client(conn, tlsCfg)
	}
	client, err := smtp.NewClient(conn, c.Host)
	if err != nil {
		return err
	}
	defer client.Close()

	if !encrypted {
		if offered, _ := client.Extension("STARTTLS"); offered {
			if err := client.StartTLS(tlsCfg); err != nil {
				return err
			}
		} else if c.Security != "auto" {
			return errors.New("the mail server does not offer STARTTLS encryption")
		}
	}

	if c.User != "" {
		_, methods := client.Extension("AUTH")
		var auth smtp.Auth = smtp.PlainAuth("", c.User, c.Pass, c.Host)
		if !strings.Contains(methods, "PLAIN") && strings.Contains(methods, "LOGIN") {
			auth = &loginAuth{c.User, c.Pass}
		}
		if err := client.Auth(auth); err != nil {
			return err
		}
	}
	if err := client.Mail(c.From); err != nil {
		return err
	}
	if err := client.Rcpt(to); err != nil {
		return err
	}
	w, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(msg); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	_ = client.Quit() // already accepted; a rude goodbye does not un-send it
	return nil
}

// loginAuth is AUTH LOGIN, which the standard library leaves out.
type loginAuth struct{ user, pass string }

func (a *loginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS {
		return "", nil, errors.New("refusing to send a password over an unencrypted connection")
	}
	return "LOGIN", nil, nil
}

func (a *loginAuth) Next(prompt []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	switch strings.ToLower(strings.TrimSpace(string(prompt))) {
	case "username:":
		return []byte(a.user), nil
	case "password:":
		return []byte(a.pass), nil
	}
	return nil, fmt.Errorf("unexpected AUTH LOGIN prompt")
}

// plainMail builds a text-only message.
func plainMail(from, to, subject, body string) []byte {
	return []byte("From: " + from + "\r\n" +
		"To: " + to + "\r\n" +
		"Subject: " + mime.QEncoding.Encode("utf-8", subject) + "\r\n" +
		"Date: " + time.Now().Format(time.RFC1123Z) + "\r\n" +
		"Message-ID: <" + newUID() + "@" + domainOf(from) + ">\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"Content-Transfer-Encoding: 8bit\r\n\r\n" + body)
}

func domainOf(addr string) string {
	if a, err := mail.ParseAddress(addr); err == nil {
		if i := strings.LastIndex(a.Address, "@"); i >= 0 {
			return a.Address[i+1:]
		}
	}
	return "localhost"
}

// cleanAddress accepts one bare address and nothing that could add a header or a recipient.
func cleanAddress(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	a, err := mail.ParseAddress(raw)
	if err != nil || a.Address != raw || len(raw) > 320 || strings.ContainsAny(raw, "\r\n\x00") {
		return "", false
	}
	return a.Address, true
}

// explainMailError says what to fix, for the person configuring the account.
func explainMailError(err error) string {
	var reply *textproto.Error
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var timeout net.Error
	var notTLS tls.RecordHeaderError
	said := ""
	if errors.As(err, &reply) {
		// The provider's own words often name the exact setting to change.
		said = strings.Join(strings.Fields(strings.ToValidUTF8(reply.Msg, "")), " ")
		if r := []rune(said); len(r) > 300 {
			said = string(r[:300])
		}
		said = fmt.Sprintf(" The server said: %d %s", reply.Code, said)
	}
	switch {
	case errors.Is(err, errPrivateMailHost):
		return "that mail server address is not allowed - use your email provider's public server name"
	case errors.As(err, &dns):
		return "the mail server name could not be found - check the server field"
	case errors.As(err, &cert):
		return "the mail server's security certificate is not valid for that server name"
	case errors.As(err, &reply) && (reply.Code == 535 || reply.Code == 534 || reply.Code == 530):
		return "the mail server refused the username or password. Gmail, Microsoft and others need an app password here, not your normal one." + said
	case errors.As(err, &reply):
		return "the mail server refused the message." + said
	case errors.As(err, &timeout) && timeout.Timeout():
		return "the mail server did not answer - check the server and port, and that the hosting provider allows outgoing mail"
	case errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH):
		return "could not connect to the mail server - check the server and port, and that the hosting provider allows outgoing mail"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.As(err, &notTLS):
		return "the mail server closed the connection - check that the encryption setting matches the port"
	}
	return "could not send through that mail server: " + err.Error()
}
