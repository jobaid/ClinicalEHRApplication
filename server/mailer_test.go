package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"math/big"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeSMTP accepts one connection and records what it was told.
type fakeSMTP struct {
	implicitTLS, startTLS bool
	auth                  string // the AUTH mechanisms offered, or ""
	rejectAuth            bool

	port string
	done chan struct{}

	user, pass, rcpt, data string
	encrypted              bool
}

func (f *fakeSMTP) start(t *testing.T) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"localhost"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	mailRootCAs = x509.NewCertPool()
	mailRootCAs.AddCert(cert)
	t.Cleanup(func() { mailRootCAs = nil })
	cfg := &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	_, f.port, _ = net.SplitHostPort(ln.Addr().String())
	f.done = make(chan struct{})

	go func() {
		defer close(f.done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if f.implicitTLS {
			conn, f.encrypted = tls.Server(conn, cfg), true
		}
		r := bufio.NewReader(conn)
		say := func(l string) { _, _ = conn.Write([]byte(l + "\r\n")) }
		read := func() string { l, _ := r.ReadString('\n'); return strings.TrimRight(l, "\r\n") }
		b64 := func(v string) string { d, _ := base64.StdEncoding.DecodeString(v); return string(d) }
		authDone := func() {
			if f.rejectAuth {
				say("535 5.7.8 bad credentials")
				return
			}
			say("235 ok")
		}
		say("220 fake ESMTP")
		for {
			line := read()
			switch up := strings.ToUpper(line); {
			case line == "":
				return
			case strings.HasPrefix(up, "EHLO"):
				say("250-fake") // the first line is a greeting, not an extension
				if f.startTLS && !f.encrypted {
					say("250-STARTTLS")
				}
				if f.auth != "" {
					say("250-AUTH " + f.auth)
				}
				say("250 8BITMIME")
			case up == "STARTTLS":
				say("220 go")
				conn, f.encrypted = tls.Server(conn, cfg), true
				r = bufio.NewReader(conn)
			case strings.HasPrefix(up, "AUTH PLAIN "):
				if p := strings.Split(b64(line[len("AUTH PLAIN "):]), "\x00"); len(p) == 3 {
					f.user, f.pass = p[1], p[2]
				}
				authDone()
			case up == "AUTH LOGIN":
				say("334 " + base64.StdEncoding.EncodeToString([]byte("Username:")))
				f.user = b64(read())
				say("334 " + base64.StdEncoding.EncodeToString([]byte("Password:")))
				f.pass = b64(read())
				authDone()
			case strings.HasPrefix(up, "RCPT TO:"):
				f.rcpt = line[len("RCPT TO:"):]
				say("250 ok")
			case up == "DATA":
				say("354 go")
				for l := read(); l != "."; l = read() {
					f.data += l + "\n"
				}
				say("250 queued")
			case up == "QUIT":
				say("221 bye")
				return
			default:
				say("250 ok")
			}
		}
	}()
}

func (f *fakeSMTP) send(security string) error {
	return sendMail(context.Background(), smtpConfig{Host: "localhost", Port: f.port, User: "u@x.test", Pass: "s3cret",
		From: "office@x.test", Security: security}, "to@x.test", plainMail("office@x.test", "to@x.test", "Hi", "body\n"))
}

func TestSendMailDelivers(t *testing.T) {
	for name, tc := range map[string]struct {
		server   fakeSMTP
		security string
	}{
		"STARTTLS with AUTH PLAIN":           {fakeSMTP{startTLS: true, auth: "PLAIN LOGIN"}, "starttls"},
		"implicit TLS with AUTH PLAIN":       {fakeSMTP{implicitTLS: true, auth: "PLAIN"}, "tls"},
		"AUTH LOGIN only, as Microsoft does": {fakeSMTP{startTLS: true, auth: "LOGIN XOAUTH2"}, "starttls"},
	} {
		t.Run(name, func(t *testing.T) {
			f := tc.server
			f.start(t)
			if err := f.send(tc.security); err != nil {
				t.Fatal(err)
			}
			<-f.done
			if !f.encrypted || f.user != "u@x.test" || f.pass != "s3cret" {
				t.Errorf("encrypted=%v user=%q pass=%q", f.encrypted, f.user, f.pass)
			}
			if f.rcpt != "<to@x.test>" || !strings.Contains(f.data, "Subject: Hi") || !strings.Contains(f.data, "body") {
				t.Errorf("rcpt=%q data=%q", f.rcpt, f.data)
			}
		})
	}
}

// A server that offers no encryption must never be given the password or the message.
func TestSendMailRefusesPlaintext(t *testing.T) {
	f := fakeSMTP{auth: "PLAIN LOGIN"}
	f.start(t)
	if err := f.send("starttls"); err == nil {
		t.Fatal("sent without encryption")
	}
	<-f.done
	if f.pass != "" || f.data != "" {
		t.Errorf("leaked pass=%q data=%q", f.pass, f.data)
	}
}

func TestSendMailRejectsUntrustedCertificate(t *testing.T) {
	f := fakeSMTP{implicitTLS: true, auth: "PLAIN"}
	f.start(t)
	mailRootCAs = x509.NewCertPool()
	err := f.send("tls")
	var cert *tls.CertificateVerificationError
	if !errors.As(err, &cert) || !strings.Contains(explainMailError(err), "certificate") {
		t.Fatalf("err = %v", err)
	}
}

func TestMailLoginFailureIsExplained(t *testing.T) {
	f := fakeSMTP{startTLS: true, auth: "PLAIN", rejectAuth: true}
	f.start(t)
	err := f.send("starttls")
	if err == nil {
		t.Fatal("sent with a refused password")
	}
	for _, want := range []string{"app password", "535", "bad credentials"} {
		if got := explainMailError(err); !strings.Contains(got, want) {
			t.Errorf("%q does not mention %q", got, want)
		}
	}
}

// Cloudflare swaps the body of these for its own page, which hid every explanation above.
func TestUpstreamFailureStatusSurvivesCloudflare(t *testing.T) {
	if s := statusUpstreamFailed; s >= 500 {
		t.Errorf("status %d hides the reason behind a proxy error page", s)
	}
}

// Staff-entered servers must not reach the private network, including through a hostname.
func TestPersonalMailCannotReachPrivateNetwork(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "localhost", "10.0.0.5", "169.254.169.254", "::1", "0.0.0.0"} {
		err := sendMail(context.Background(), smtpConfig{Host: host, Port: "587", From: "a@x.test",
			Security: "starttls", PublicOnly: true}, "b@x.test", nil)
		if !errors.Is(err, errPrivateMailHost) {
			t.Errorf("%s: err = %v", host, err)
		}
	}
	for ip, want := range map[string]bool{"8.8.8.8": true, "172.18.0.2": false, "100.64.0.1": false,
		"::ffff:127.0.0.1": false, "fd00::1": false, "2606:4700::1": true} {
		if got := isPublicIP(net.ParseIP(ip)); got != want {
			t.Errorf("isPublicIP(%s) = %v", ip, got)
		}
	}
}

func TestCleanAddress(t *testing.T) {
	if got, ok := cleanAddress("  a.b@x.test "); !ok || got != "a.b@x.test" {
		t.Errorf("got %q %v", got, ok)
	}
	for _, bad := range []string{"", "nope", "a@x.test\r\nBcc: b@x.test", "a@x.test, b@x.test", "Name <a@x.test>"} {
		if _, ok := cleanAddress(bad); ok {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestPublicURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://my.example.com, https://example.com": "https://my.example.com",
		"https://my.example.com/":                     "https://my.example.com",
		"*":                                           "",
		"":                                            "",
	} {
		if got := publicURL(in); got != want {
			t.Errorf("publicURL(%q) = %q, want %q", in, got, want)
		}
	}
	t.Setenv("APP_URL", "https://app.example.com")
	if got := publicURL("https://other.example.com"); got != "https://app.example.com" {
		t.Errorf("APP_URL ignored: %q", got)
	}
}

func TestCheckNewPassword(t *testing.T) {
	for pw, ok := range map[string]bool{
		"short":                 false,
		"eleven-char":           false,
		"twelve-chars":          true,
		strings.Repeat("x", 73): false,
		"Someone@Example.com":   false,
	} {
		if err := checkNewPassword(pw, "someone@example.com"); (err == nil) != ok {
			t.Errorf("checkNewPassword(%q) = %v", pw, err)
		}
	}
}

func TestThrottleIPGroupsIPv6(t *testing.T) {
	ip := func(addr string) string {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = addr
		return throttleIP(r)
	}
	if ip("[2001:db8:1:2::1]:1") != ip("[2001:db8:1:2:ffff::9]:1") {
		t.Error("addresses in one /64 are counted separately")
	}
	if ip("[2001:db8:1:2::1]:1") == ip("[2001:db8:1:3::1]:1") || ip("8.8.8.8:1") != "8.8.8.8" {
		t.Error("different networks are counted together")
	}
}

func TestSealedSecretNeedsItsOwnKey(t *testing.T) {
	s := &Server{jwtSecret: []byte(strings.Repeat("k", 32))}
	enc, err := sealSecret(s.mailKey(), "mail password")
	if err != nil || strings.Contains(enc, "mail password") {
		t.Fatalf("enc=%q err=%v", enc, err)
	}
	if got, err := openSecret(s.mailKey(), enc); err != nil || got != "mail password" {
		t.Errorf("got %q %v", got, err)
	}
	if _, err := s.decryptSecret(enc); err == nil {
		t.Error("the MFA key opened a mail password")
	}
}
