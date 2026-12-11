package test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"epaper-notifications/internal/channel"
	"epaper-notifications/internal/domain"
)

// ---------------------------------------------------------------- Helfer

func emailMessage(to ...string) channel.Message {
	if len(to) == 0 {
		to = []string{"user@example.com"}
	}
	return channel.Message{
		Recipients: to,
		Subject:    "Hallo",
		Body:       "Hallo Welt",
		Format:     domain.FormatText,
	}
}

// emailParseMail zerlegt eine vom Fake-Server angenommene Mail in Header und dekodierten Body.
func emailParseMail(t *testing.T, data string) (mail.Header, string) {
	t.Helper()
	m, err := mail.ReadMessage(strings.NewReader(data))
	if err != nil {
		t.Fatalf("cannot parse received mail: %v\n%s", err, data)
	}
	var r io.Reader = m.Body
	switch strings.ToLower(m.Header.Get("Content-Transfer-Encoding")) {
	case "quoted-printable":
		r = quotedprintable.NewReader(m.Body)
	case "base64":
		r = base64.NewDecoder(base64.StdEncoding, m.Body)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	// Auf der Leitung gilt CRLF (RFC 5321); für den Vergleich normalisieren.
	return m.Header, strings.TrimRight(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
}

func emailDecodeHeader(t *testing.T, v string) string {
	t.Helper()
	out, err := new(mime.WordDecoder).DecodeHeader(v)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// emailExpect prüft, dass err ein *domain.SendError mit dem Code und der Art ist.
func emailExpect(t *testing.T, err error, code string, temporary bool) *domain.SendError {
	t.Helper()
	var se *domain.SendError
	if !errors.As(err, &se) {
		t.Fatalf("expected *domain.SendError, got %T: %v", err, err)
	}
	if se.Code != code || se.Temporary != temporary {
		t.Fatalf("got code=%q temporary=%v, want code=%q temporary=%v\n  message: %s\n  cause:   %v", se.Code, se.Temporary, code, temporary, se.Message, se.Cause)
	}
	if domain.IsTemporary(err) != temporary {
		t.Errorf("domain.IsTemporary = %v, want %v", domain.IsTemporary(err), temporary)
	}
	if se.Message == "" {
		t.Error("SendError without a message")
	}
	return se
}

// emailPlainServer erzeugt Server und Channel ohne TLS und ohne Anmeldung.
func emailPlainServer(t *testing.T, opts ...func(*fakeSMTP)) (*fakeSMTP, channel.Channel) {
	t.Helper()
	srv := newFakeSMTP(t, opts...)
	return srv, emailNewChannel(t, emailAccountYAML(srv.Host, srv.Port, "tls: none", "timeout: 2s"))
}

// ---------------------------------------------------------------- Erfolgsfälle

func TestEmailSendPlainText(t *testing.T) {
	srv, ch := emailPlainServer(t)

	msg := emailMessage("user@example.com")
	msg.ReplyTo = "Support <support@example.com>"
	msg.Subject = "Passwort zurücksetzen für Jürgen"
	msg.Body = "Hallo Jürgen,\nhier ist dein Link: https://example.com/reset?a=1&b=2\n.Zeile mit Punkt\n"
	msg.Meta = map[string]string{"notification_id": "ntf_abc123"}

	if err := ch.Send(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	mails := srv.Mails()
	if len(mails) != 1 {
		t.Fatalf("server received %d mails", len(mails))
	}
	got := mails[0]
	if got.From != "noreply@example.com" || !reflect.DeepEqual(got.To, []string{"user@example.com"}) {
		t.Errorf("envelope: from=%q to=%v", got.From, got.To)
	}
	if got.TLS || got.AuthUser != "" {
		t.Errorf("unexpected tls/auth: %+v", got)
	}

	h, body := emailParseMail(t, got.Data)
	if from := emailDecodeHeader(t, h.Get("From")); from != `"Test" <noreply@example.com>` && from != "Test <noreply@example.com>" {
		t.Errorf("From = %q", from)
	}
	if h.Get("To") != "<user@example.com>" && h.Get("To") != "user@example.com" {
		t.Errorf("To = %q", h.Get("To"))
	}
	if rt := emailDecodeHeader(t, h.Get("Reply-To")); !strings.Contains(rt, "support@example.com") {
		t.Errorf("Reply-To = %q", rt)
	}
	if subj := emailDecodeHeader(t, h.Get("Subject")); subj != "Passwort zurücksetzen für Jürgen" {
		t.Errorf("Subject = %q", subj)
	}
	if ct := h.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") || !strings.Contains(strings.ToLower(ct), "utf-8") {
		t.Errorf("Content-Type = %q", ct)
	}
	if h.Get("Auto-Submitted") != "auto-generated" {
		t.Errorf("Auto-Submitted = %q", h.Get("Auto-Submitted"))
	}
	if h.Get("X-Notification-ID") != "ntf_abc123" {
		t.Errorf("X-Notification-ID = %q", h.Get("X-Notification-ID"))
	}
	if id := h.Get("Message-ID"); !strings.HasSuffix(id, "@example.com>") {
		t.Errorf("Message-ID must use the sender domain, got %q", id)
	}
	if h.Get("Date") == "" {
		t.Error("Date header missing")
	}
	// Umlaute, Sonderzeichen und eine Zeile, die mit "." beginnt, müssen heil ankommen.
	if body != strings.TrimRight(msg.Body, "\n") {
		t.Errorf("body = %q, want %q", body, msg.Body)
	}
}

func TestEmailSendHTML(t *testing.T) {
	srv, ch := emailPlainServer(t)
	msg := emailMessage()
	msg.Format = domain.FormatHTML
	msg.Body = "<!DOCTYPE html><html><body><p>Größe &amp; Form</p></body></html>"

	if err := ch.Send(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	h, body := emailParseMail(t, srv.Mails()[0].Data)
	if ct := h.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q", ct)
	}
	if body != msg.Body {
		t.Errorf("body = %q", body)
	}
}

func TestEmailSendMultipleRecipientsInOneMail(t *testing.T) {
	srv, ch := emailPlainServer(t)
	if err := ch.Send(context.Background(), emailMessage("a@example.com", "B@Example.com", "c@example.com")); err != nil {
		t.Fatal(err)
	}
	mails := srv.Mails()
	if len(mails) != 1 {
		t.Fatalf("expected one mail for all recipients, got %d", len(mails))
	}
	if !reflect.DeepEqual(mails[0].To, []string{"a@example.com", "b@example.com", "c@example.com"}) {
		t.Errorf("recipients: %v", mails[0].To)
	}
}

func TestEmailSendSenderOverride(t *testing.T) {
	srv, ch := emailPlainServer(t)
	msg := emailMessage()
	msg.From = "Support <support@example.org>"
	if err := ch.Send(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	got := srv.Mails()[0]
	if got.From != "support@example.org" {
		t.Errorf("envelope sender = %q", got.From)
	}
	h, _ := emailParseMail(t, got.Data)
	if !strings.Contains(emailDecodeHeader(t, h.Get("From")), "support@example.org") || !strings.HasSuffix(h.Get("Message-ID"), "@example.org>") {
		t.Errorf("From=%q Message-ID=%q", h.Get("From"), h.Get("Message-ID"))
	}
}

func TestEmailSendIgnoresUnsafeNotificationID(t *testing.T) {
	srv, ch := emailPlainServer(t)
	msg := emailMessage()
	msg.Meta = map[string]string{"notification_id": "x\r\nBcc: evil@example.com"}
	if err := ch.Send(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	h, _ := emailParseMail(t, srv.Mails()[0].Data)
	if h.Get("X-Notification-ID") != "" || h.Get("Bcc") != "" {
		t.Errorf("unsafe id leaked into headers: %v", h)
	}
}

// ---------------------------------------------------------------- TLS und Anmeldung

func TestEmailSendSTARTTLSWithAuth(t *testing.T) {
	srv := newFakeSMTP(t, fakeWithTLS(t), fakeWithAuth("user", "hunter2-secret", "PLAIN", "LOGIN"), fakeAuthOnlyAfterTLS)
	ch := emailNewChannel(t, emailAccountYAML(srv.Host, srv.Port,
		"tls: starttls", "username: user", "password: hunter2-secret", "skip_tls_verify: true", "timeout: 3s"))

	if err := ch.Send(context.Background(), emailMessage()); err != nil {
		t.Fatal(err)
	}
	got := srv.Mails()
	if len(got) != 1 || !got[0].TLS || got[0].AuthUser != "user" {
		t.Fatalf("mails: %+v", got)
	}
}

func TestEmailSendImplicitTLSWithLogin(t *testing.T) {
	srv := newFakeSMTP(t, fakeWithImplicitTLS(t), fakeWithAuth("user", "pw-123456", "LOGIN"))
	ch := emailNewChannel(t, emailAccountYAML(srv.Host, srv.Port,
		"tls: tls", "auth: login", "username: user", "password: pw-123456", "skip_tls_verify: true", "timeout: 3s"))

	if err := ch.Send(context.Background(), emailMessage()); err != nil {
		t.Fatal(err)
	}
	got := srv.Mails()
	if len(got) != 1 || !got[0].TLS || got[0].AuthUser != "user" {
		t.Fatalf("mails: %+v", got)
	}
}

func TestEmailSendImplicitTLSWithAutoAuth(t *testing.T) {
	// Regression: Bei implizitem TLS muss "auto" PLAIN/LOGIN wählen dürfen,
	// weil die Verbindung verschlüsselt ist.
	srv := newFakeSMTP(t, fakeWithImplicitTLS(t), fakeWithAuth("user", "pw-123456", "PLAIN", "LOGIN"))
	ch := emailNewChannel(t, emailAccountYAML(srv.Host, srv.Port,
		"tls: tls", "username: user", "password: pw-123456", "skip_tls_verify: true", "timeout: 3s"))

	if err := ch.Send(context.Background(), emailMessage()); err != nil {
		t.Fatalf("auto auth over implicit TLS failed: %v", err)
	}
	if got := srv.Mails(); len(got) != 1 || got[0].AuthUser != "user" {
		t.Fatalf("mails: %+v", got)
	}
}

// Testserver ohne Verschlüsselung, aber mit Anmeldung: nur mit ausdrücklichem auth.
func TestEmailSendUnencryptedLogin(t *testing.T) {
	for _, tc := range []struct {
		auth  string
		mechs []string
	}{
		{"plain", []string{"PLAIN"}},
		{"login", []string{"LOGIN"}},
	} {
		t.Run(tc.auth, func(t *testing.T) {
			srv := newFakeSMTP(t, fakeWithAuth("user", "pw-123456", tc.mechs...))
			ch := emailNewChannel(t, emailAccountYAML(srv.Host, srv.Port,
				"tls: none", "auth: "+tc.auth, "username: user", "password: pw-123456", "timeout: 2s"))
			if err := ch.Send(context.Background(), emailMessage()); err != nil {
				t.Fatal(err)
			}
			got := srv.Mails()
			if len(got) != 1 || got[0].TLS || got[0].AuthUser != "user" {
				t.Fatalf("mails: %+v", got)
			}
		})
	}
}

// ---------------------------------------------------------------- Fehlerklassifizierung: Anmeldung und TLS

func TestEmailErrorWrongPassword(t *testing.T) {
	const password = "hunter2-secret"
	srv := newFakeSMTP(t, fakeWithTLS(t), fakeWithAuth("user", "richtig-123456", "PLAIN"))
	ch := emailNewChannel(t, emailAccountYAML(srv.Host, srv.Port,
		"tls: starttls", "username: user", "password: "+password, "skip_tls_verify: true", "timeout: 3s"))

	err := ch.Send(context.Background(), emailMessage())
	se := emailExpect(t, err, "smtp_auth_failed", false)
	if !strings.Contains(se.Message, "535") {
		t.Errorf("message should name the SMTP code: %q", se.Message)
	}
	for _, s := range []string{err.Error(), se.Message, fmt.Sprint(se.Cause)} {
		if strings.Contains(s, password) {
			t.Errorf("password leaked: %q", s)
		}
	}
	if len(srv.Mails()) != 0 {
		t.Error("no mail must be accepted after a failed login")
	}
}

func TestEmailErrorAuthReplies(t *testing.T) {
	tests := []struct {
		name      string
		reply     string
		code      string
		temporary bool
	}{
		{"temporary authentication failure 454", "454 4.7.0 Temporary authentication failure", "smtp_auth_temporary", true},
		{"mechanism too weak 534", "534 5.7.9 Authentication mechanism is too weak", "smtp_auth_failed", false},
		{"encryption required 538", "538 5.7.11 Encryption required for requested authentication mechanism", "smtp_auth_failed", false},
		{"other 5xx at login", "554 5.7.1 Account disabled", "smtp_rejected", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newFakeSMTP(t, fakeWithAuth("user", "pw-123456", "PLAIN"), fakeReply("auth", tt.reply))
			ch := emailNewChannel(t, emailAccountYAML(srv.Host, srv.Port,
				"tls: none", "auth: plain", "username: user", "password: pw-123456", "timeout: 2s"))
			se := emailExpect(t, ch.Send(context.Background(), emailMessage()), tt.code, tt.temporary)
			if !strings.Contains(se.Message, tt.reply[:3]) {
				t.Errorf("message should name the SMTP code %s: %q", tt.reply[:3], se.Message)
			}
		})
	}
}

func TestEmailSendUsesConfiguredHeloName(t *testing.T) {
	srv := newFakeSMTP(t)
	ch := emailNewChannel(t, emailAccountYAML(srv.Host, srv.Port, "tls: none", "helo_name: relay.example.com", "timeout: 2s"))
	if err := ch.Send(context.Background(), emailMessage()); err != nil {
		t.Fatal(err)
	}
	helos := srv.Helos()
	if len(helos) == 0 || helos[0] != "relay.example.com" {
		t.Errorf("EHLO names seen by the server: %v", helos)
	}
}

func TestEmailErrorAuthRequired(t *testing.T) {
	// Der Server verlangt Anmeldung (530 bei MAIL FROM), der Account hat keine Zugangsdaten.
	_, ch := emailPlainServer(t, fakeReply("mail", "530 5.7.0 Authentication required"))
	se := emailExpect(t, ch.Send(context.Background(), emailMessage()), "smtp_auth_required", false)
	if !strings.Contains(se.Message, "username and password") {
		t.Errorf("message should tell what to do: %q", se.Message)
	}
}

func TestEmailErrorServerOffersNoAuth(t *testing.T) {
	srv := newFakeSMTP(t) // bietet kein AUTH an
	ch := emailNewChannel(t, emailAccountYAML(srv.Host, srv.Port,
		"tls: none", "auth: plain", "username: u", "password: pw-123456", "timeout: 2s"))
	emailExpect(t, ch.Send(context.Background(), emailMessage()), "smtp_auth_not_supported", false)
}

func TestEmailErrorSelfSignedCertificate(t *testing.T) {
	for name, opts := range map[string]struct {
		tls string
		srv func(*testing.T) *fakeSMTP
	}{
		"starttls": {"starttls", func(t *testing.T) *fakeSMTP { return newFakeSMTP(t, fakeWithTLS(t)) }},
		"implicit": {"tls", func(t *testing.T) *fakeSMTP { return newFakeSMTP(t, fakeWithImplicitTLS(t)) }},
	} {
		t.Run(name, func(t *testing.T) {
			srv := opts.srv(t)
			ch := emailNewChannel(t, emailAccountYAML(srv.Host, srv.Port, "tls: "+opts.tls, "timeout: 3s"))
			se := emailExpect(t, ch.Send(context.Background(), emailMessage()), "tls_certificate_invalid", false)
			if !strings.Contains(se.Message, "skip_tls_verify") {
				t.Errorf("message should point to skip_tls_verify: %q", se.Message)
			}
			if len(srv.Mails()) != 0 {
				t.Error("nothing may be sent over an unverified connection")
			}
		})
	}
}

func TestEmailSkipTLSVerifyDoesNotApplyToPlaintextFallback(t *testing.T) {
	// Der Server bietet kein STARTTLS an: Mit "starttls" darf nie im Klartext gesendet werden.
	srv := newFakeSMTP(t)
	ch := emailNewChannel(t, emailAccountYAML(srv.Host, srv.Port, "tls: starttls", "skip_tls_verify: true", "timeout: 2s"))
	se := emailExpect(t, ch.Send(context.Background(), emailMessage()), "tls_not_supported", false)
	if !strings.Contains(se.Message, "STARTTLS") {
		t.Errorf("message: %q", se.Message)
	}
	if len(srv.Mails()) != 0 {
		t.Error("mail must not be sent unencrypted when starttls is required")
	}
}

func TestEmailErrorTLSModeMismatch(t *testing.T) {
	// "tls: tls" gegen einen Server ohne TLS (z. B. falscher Port).
	srv := newFakeSMTP(t)
	ch := emailNewChannel(t, emailAccountYAML(srv.Host, srv.Port, "tls: tls", "timeout: 2s"))
	se := emailExpect(t, ch.Send(context.Background(), emailMessage()), "tls_handshake_failed", false)
	if !strings.Contains(se.Message, "'tls'") {
		t.Errorf("message should mention the tls setting: %q", se.Message)
	}
}

// ---------------------------------------------------------------- Fehlerklassifizierung: SMTP-Antworten

func TestEmailErrorSMTPReplies(t *testing.T) {
	tests := []struct {
		name      string
		opts      []func(*fakeSMTP)
		code      string
		temporary bool
		mention   string // muss in der Meldung vorkommen
	}{
		{"recipient unknown 550", []func(*fakeSMTP){fakeReply("rcpt", "550 5.1.1 User unknown")}, "smtp_recipient_rejected", false, "550"},
		{"recipient policy 553", []func(*fakeSMTP){fakeReply("rcpt", "553 5.1.3 Bad address syntax")}, "smtp_recipient_rejected", false, "553"},
		{"recipient greylisted 450", []func(*fakeSMTP){fakeReply("rcpt", "450 4.2.0 Greylisted, try later")}, "smtp_recipient_deferred", true, "450"},
		{"recipient mailbox full 452", []func(*fakeSMTP){fakeReply("rcpt", "452 4.2.2 Mailbox full")}, "smtp_recipient_deferred", true, "452"},
		{"sender not allowed 553", []func(*fakeSMTP){fakeReply("mail", "553 5.7.1 Sender not owned by user")}, "smtp_sender_rejected", false, "553"},
		{"sender 550", []func(*fakeSMTP){fakeReply("mail", "550 5.7.1 Sender rejected")}, "smtp_sender_rejected", false, "550"},
		{"sender deferred 452", []func(*fakeSMTP){fakeReply("mail", "452 4.5.3 Too many messages")}, "smtp_sender_deferred", true, "452"},
		{"data refused 554", []func(*fakeSMTP){fakeReply("data", "554 5.6.0 Transaction failed")}, "smtp_message_rejected", false, "554"},
		{"data deferred 451", []func(*fakeSMTP){fakeReply("data", "451 4.3.0 Local error")}, "smtp_message_deferred", true, "451"},
		{"message too big 552", []func(*fakeSMTP){fakeReply("dot", "552 5.3.4 Message too big")}, "smtp_message_rejected", false, "552"},
		{"spam 554 after dot", []func(*fakeSMTP){fakeReply("dot", "554 5.7.1 Rejected as spam")}, "smtp_message_rejected", false, "554"},
		{"deferred after dot 451", []func(*fakeSMTP){fakeReply("dot", "451 4.7.1 Try again later")}, "smtp_message_deferred", true, "451"},
		{"service unavailable at greeting 421", []func(*fakeSMTP){fakeReply("greeting", "421 4.3.2 Service not available")}, "smtp_service_unavailable", true, "421"},
		{"no service at greeting 554", []func(*fakeSMTP){fakeReply("greeting", "554 5.3.2 No SMTP service here")}, "smtp_rejected", false, "554"},
		{"service unavailable during mail 421", []func(*fakeSMTP){fakeReply("mail", "421 4.3.2 Shutting down")}, "smtp_service_unavailable", true, "421"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, ch := emailPlainServer(t, tt.opts...)
			err := ch.Send(context.Background(), emailMessage())
			se := emailExpect(t, err, tt.code, tt.temporary)
			if !strings.Contains(se.Message, tt.mention) {
				t.Errorf("message %q does not mention %q", se.Message, tt.mention)
			}
			if tt.code != "smtp_message_deferred" && len(srv.Mails()) != 0 {
				t.Errorf("no mail should be accepted, got %d", len(srv.Mails()))
			}
		})
	}
}

func TestEmailErrorOneRecipientRejectedFailsTheWholeMail(t *testing.T) {
	srv, ch := emailPlainServer(t, fakeRcptReply("bad@example.com", "550 5.1.1 User unknown"))
	err := ch.Send(context.Background(), emailMessage("good@example.com", "bad@example.com"))
	emailExpect(t, err, "smtp_recipient_rejected", false)
	if len(srv.Mails()) != 0 {
		t.Error("a mail with a rejected recipient must not be delivered to the others")
	}
}

// ---------------------------------------------------------------- Fehlerklassifizierung: Netzwerk und Abbruch

func TestEmailErrorConnectionRefused(t *testing.T) {
	srv := newFakeSMTP(t)
	port := srv.Port
	srv.Close() // Port ist jetzt zu
	ch := emailNewChannel(t, emailAccountYAML("127.0.0.1", port, "tls: none", "timeout: 2s"))
	emailExpect(t, ch.Send(context.Background(), emailMessage()), "connection_failed", true)
}

func TestEmailErrorUnresolvableHost(t *testing.T) {
	ch := emailNewChannel(t, emailAccountYAML("no-such-host.invalid", 25, "tls: none", "timeout: 2s"))
	emailExpect(t, ch.Send(context.Background(), emailMessage()), "connection_failed", true)
}

func TestEmailErrorServerDropsConnection(t *testing.T) {
	// Der Server trennt, ohne zu antworten, nachdem er die Begrüßung gesendet hat.
	srv, ch := emailPlainServer(t, fakeReply("greeting", "421 4.3.2 closing"))
	_ = srv
	emailExpect(t, ch.Send(context.Background(), emailMessage()), "smtp_service_unavailable", true)
}

func TestEmailErrorTimeout(t *testing.T) {
	srv := newFakeSMTP(t, fakeDelay("greeting", 4*time.Second))
	ch := emailNewChannel(t, emailAccountYAML(srv.Host, srv.Port, "tls: none", "timeout: 1s"))

	start := time.Now()
	err := ch.Send(context.Background(), emailMessage())
	emailExpect(t, err, "timeout", true)
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("timeout of 1s took %v", d)
	}
}

func TestEmailErrorContextDeadline(t *testing.T) {
	srv := newFakeSMTP(t, fakeDelay("greeting", 4*time.Second))
	ch := emailNewChannel(t, emailAccountYAML(srv.Host, srv.Port, "tls: none", "timeout: 30s"))

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	emailExpect(t, ch.Send(ctx, emailMessage()), "timeout", true)
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("Send must return promptly after the context deadline, took %v", d)
	}
}

func TestEmailErrorContextCanceled(t *testing.T) {
	srv := newFakeSMTP(t, fakeDelay("greeting", 4*time.Second))
	ch := emailNewChannel(t, emailAccountYAML(srv.Host, srv.Port, "tls: none", "timeout: 30s"))

	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	start := time.Now()
	emailExpect(t, ch.Send(ctx, emailMessage()), "canceled", true)
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("Send must return promptly after cancellation, took %v", d)
	}
}

// ---------------------------------------------------------------- Eingabefehler (permanent, ohne Netzwerk)

func TestEmailErrorInvalidInput(t *testing.T) {
	srv, ch := emailPlainServer(t)

	tests := []struct {
		name   string
		mutate func(*channel.Message)
		code   string
	}{
		{"no recipients", func(m *channel.Message) { m.Recipients = nil }, "no_recipients"},
		{"invalid recipient", func(m *channel.Message) { m.Recipients = []string{"not-an-address"} }, "invalid_recipient"},
		{"one invalid recipient among valid", func(m *channel.Message) { m.Recipients = []string{"ok@example.com", "kaputt"} }, "invalid_recipient"},
		{"invalid reply-to", func(m *channel.Message) { m.ReplyTo = "kaputt" }, "invalid_reply_to"},
		{"invalid sender override", func(m *channel.Message) { m.From = "kaputt" }, "invalid_sender"},
		{"unknown format", func(m *channel.Message) { m.Format = "markdown" }, "unsupported_format"},
		{"unknown account", func(m *channel.Message) { m.Account = "marketing" }, "unknown_account"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := emailMessage()
			tt.mutate(&msg)
			emailExpect(t, ch.Send(context.Background(), msg), tt.code, false)
		})
	}
	if srv.Conns() != 0 {
		t.Errorf("invalid input must be rejected before connecting, got %d connections", srv.Conns())
	}
}

func TestEmailUnknownAccountListsAvailable(t *testing.T) {
	_, ch := emailPlainServer(t)
	err := ch.Send(context.Background(), channel.Message{Account: "zzz", Recipients: []string{"a@b.de"}, Format: domain.FormatText, Body: "x", Subject: "s"})
	se := emailExpect(t, err, "unknown_account", false)
	if !strings.Contains(se.Message, "main") {
		t.Errorf("message should list the available accounts: %q", se.Message)
	}
}

// ---------------------------------------------------------------- Mehrere Accounts und Parallelität

func TestEmailMultipleAccounts(t *testing.T) {
	srvA := newFakeSMTP(t)
	srvB := newFakeSMTP(t)
	yaml := fmt.Sprintf(`default_account: alpha
accounts:
  alpha:
    host: %s
    port: %d
    tls: none
    from: "Alpha <alpha@example.com>"
    timeout: 2s
  beta:
    host: %s
    port: %d
    tls: none
    from: "Beta <beta@example.org>"
    timeout: 2s
`, srvA.Host, srvA.Port, srvB.Host, srvB.Port)
	ch := emailNewChannel(t, yaml)

	// ohne Account: Default
	if err := ch.Send(context.Background(), emailMessage()); err != nil {
		t.Fatal(err)
	}
	// ausdrücklich beta
	msg := emailMessage()
	msg.Account = "beta"
	if err := ch.Send(context.Background(), msg); err != nil {
		t.Fatal(err)
	}

	a, b := srvA.Mails(), srvB.Mails()
	if len(a) != 1 || a[0].From != "alpha@example.com" {
		t.Errorf("alpha: %+v", a)
	}
	if len(b) != 1 || b[0].From != "beta@example.org" {
		t.Errorf("beta: %+v", b)
	}
}

func TestEmailConcurrentSends(t *testing.T) {
	srv := newFakeSMTP(t)
	ch := emailNewChannel(t, emailAccountYAML(srv.Host, srv.Port, "tls: none", "timeout: 5s"))

	const n = 25
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			msg := emailMessage(fmt.Sprintf("user%d@example.com", i))
			msg.Subject = fmt.Sprintf("Mail %d", i)
			if err := ch.Send(context.Background(), msg); err != nil {
				errs <- fmt.Errorf("send %d: %w", i, err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	mails := srv.Mails()
	if len(mails) != n {
		t.Fatalf("server received %d of %d mails", len(mails), n)
	}
	seen := map[string]bool{}
	for _, m := range mails {
		if len(m.To) != 1 {
			t.Fatalf("mixed-up recipients: %v", m.To)
		}
		h, _ := emailParseMail(t, m.Data)
		// jede Mail trägt genau ihren eigenen Betreff, gehört also zum eigenen Empfänger
		var idx int
		fmt.Sscanf(m.To[0], "user%d@example.com", &idx)
		if want := fmt.Sprintf("Mail %d", idx); h.Get("Subject") != want {
			t.Errorf("recipient %s got subject %q, want %q", m.To[0], h.Get("Subject"), want)
		}
		if seen[h.Get("Message-ID")] {
			t.Errorf("duplicate Message-ID %q", h.Get("Message-ID"))
		}
		seen[h.Get("Message-ID")] = true
	}
}
