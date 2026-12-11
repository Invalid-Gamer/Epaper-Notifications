package email

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"strings"
	"syscall"

	gomail "github.com/wneessen/go-mail"

	"epaper-notificaitons/internal/domain"
)

// Fehlercodes dieses Channels (domain.SendError.Code).
const (
	CodeTimeout            = "timeout"
	CodeCanceled           = "canceled"
	CodeConnectionFailed   = "connection_failed"
	CodeTLSCertificate     = "tls_certificate_invalid"
	CodeTLSHandshake       = "tls_handshake_failed"
	CodeTLSNotSupported    = "tls_not_supported"
	CodeAuthFailed         = "smtp_auth_failed"
	CodeAuthRequired       = "smtp_auth_required"
	CodeAuthNotSupported   = "smtp_auth_not_supported"
	CodeAuthTemporary      = "smtp_auth_temporary"
	CodeServiceUnavailable = "smtp_service_unavailable"
	CodeSenderRejected     = "smtp_sender_rejected"
	CodeSenderDeferred     = "smtp_sender_deferred"
	CodeRecipientRejected  = "smtp_recipient_rejected"
	CodeRecipientDeferred  = "smtp_recipient_deferred"
	CodeMessageRejected    = "smtp_message_rejected"
	CodeMessageDeferred    = "smtp_message_deferred"
	CodeServerRejected     = "smtp_rejected"
	CodeServerTemporary    = "smtp_temporary"
	CodeInvalidMessage     = "invalid_message"
	CodeInvalidRecipient   = "invalid_recipient"
	CodeInvalidSender      = "invalid_sender"
	CodeInvalidReplyTo     = "invalid_reply_to"
	CodeNoRecipients       = "no_recipients"
	CodeUnknownAccount     = "unknown_account"
	CodeUnsupportedFormat  = "unsupported_format"
	CodeUnclassified       = "send_failed"
)

const (
	maxServerTextLen        = 200
	hintSkipVerify          = "for test servers with a self-signed certificate set 'skip_tls_verify: true'"
	hintTLSMode             = "check 'tls' and 'port' (tls: tls = implicit TLS, usually port 465; tls: starttls = usually port 587)"
	hintSTARTTLSUnsupported = "the server does not offer STARTTLS; use 'tls: tls' for implicit TLS or, only if you accept unencrypted mail transport, 'tls: none'"
)

// classify übersetzt jeden Fehler beim Verbinden oder Senden in einen
// *domain.SendError. Die Faustregel:
//
//   - temporär: Netzwerk, Timeouts, SMTP 4xx. Es kann beim nächsten Versuch klappen.
//   - permanent: Konfiguration, Zertifikate, Zugangsdaten, SMTP 5xx, ungültige Adressen.
//     Ein Retry würde nur dieselbe Ablehnung erzeugen.
//   - Unbekanntes gilt als permanent (siehe domain.IsTemporary).
//
// Die Meldung (Message) darf in der API erscheinen und enthält nie Zugangsdaten.
// Der ursprüngliche Fehler steht in Cause und ist nur fürs Log gedacht.
func classify(err error) *domain.SendError {
	if err == nil {
		return nil
	}

	// 1. Abbruch durch den Aufrufer
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return domain.NewTemporaryError(CodeTimeout, "the mail server did not respond in time", err)
	case errors.Is(err, context.Canceled):
		return domain.NewTemporaryError(CodeCanceled, "sending was canceled", err)
	}

	// 2. Fehler der Sende-Phase (MAIL FROM, RCPT TO, DATA, ...)
	var sendErr *gomail.SendError
	if errors.As(err, &sendErr) {
		return classifySendError(sendErr, err)
	}

	// 3. Antwort des SMTP-Servers außerhalb der Sende-Phase (Begrüßung, EHLO, STARTTLS, AUTH)
	var tp *textproto.Error
	if errors.As(err, &tp) {
		return classifyReply(tp, err)
	}

	// 4. TLS
	var (
		unknownAuth  x509.UnknownAuthorityError
		hostErr      x509.HostnameError
		certInvalid  x509.CertificateInvalidError
		certVerify   *tls.CertificateVerificationError
		recordHeader tls.RecordHeaderError
	)
	switch {
	case errors.As(err, &unknownAuth), errors.As(err, &hostErr), errors.As(err, &certInvalid), errors.As(err, &certVerify):
		return domain.NewPermanentError(CodeTLSCertificate,
			"the TLS certificate of the mail server could not be verified; "+hintSkipVerify, err)
	case errors.As(err, &recordHeader):
		return domain.NewPermanentError(CodeTLSHandshake,
			"the server does not speak TLS on this port; "+hintTLSMode, err)
	}

	// 5. Konfigurationsprobleme, die go-mail nur als Text meldet
	text := err.Error()
	switch {
	case strings.Contains(text, "does not support STARTTLS"):
		return domain.NewPermanentError(CodeTLSNotSupported, hintSTARTTLSUnsupported, err)
	case errors.Is(err, gomail.ErrNoSupportedAuthDiscovered),
		errors.Is(err, gomail.ErrPlainAuthNotSupported),
		errors.Is(err, gomail.ErrLoginAuthNotSupported),
		strings.Contains(text, "does not support SMTP AUTH"):
		return domain.NewPermanentError(CodeAuthNotSupported,
			"the server does not offer a login method that matches the account settings (check 'auth', 'tls' and the server's capabilities)", err)
	case strings.Contains(text, "tls: ") && !isTimeout(err):
		// z. B. "remote error: tls: protocol version not supported" oder unerwartetes Handshake-Ende
		return domain.NewPermanentError(CodeTLSHandshake, "the TLS handshake with the mail server failed; "+hintTLSMode, err)
	}

	// 6. Netzwerk
	if isTimeout(err) {
		return domain.NewTemporaryError(CodeTimeout, "the mail server did not respond in time", err)
	}
	if isNetwork(err) {
		return domain.NewTemporaryError(CodeConnectionFailed, "the connection to the mail server failed", err)
	}

	return domain.NewPermanentError(CodeUnclassified, "sending the mail failed for an unclassified reason", err)
}

// classifySendError wertet go-mails SendError aus (Sende-Phase mit bekannter Ursache).
func classifySendError(se *gomail.SendError, err error) *domain.SendError {
	code := se.ErrorCode()
	temp := se.IsTemp()
	detail := serverDetail(se)

	// Ohne SMTP-Code ist es ein lokaler oder Verbindungsfehler.
	if code == 0 {
		switch se.Reason {
		case gomail.ErrGetSender, gomail.ErrGetRcpts, gomail.ErrNoUnencoded:
			return domain.NewPermanentError(CodeInvalidMessage, "the message could not be built (sender or recipients missing or invalid)", err)
		case gomail.ErrConnCheck, gomail.ErrWriteContent, gomail.ErrSMTPReset, gomail.ErrSMTPData, gomail.ErrSMTPDataClose:
			return domain.NewTemporaryError(CodeConnectionFailed, "the connection to the mail server was lost while sending", err)
		}
		if temp {
			return domain.NewTemporaryError(CodeServerTemporary, "the mail server reported a temporary problem"+detail, err)
		}
		return domain.NewPermanentError(CodeUnclassified, "sending the mail failed for an unclassified reason"+detail, err)
	}

	// 421 ist in jeder Phase "Dienst nicht verfügbar" (temporär), 530 "Anmeldung
	// erforderlich" (permanent: Zugangsdaten fehlen). Beide sind aussagekräftiger
	// als "Absender/Empfänger abgelehnt".
	switch code {
	case 421:
		return domain.NewTemporaryError(CodeServiceUnavailable, fmt.Sprintf("the mail server is not available (%d)%s", code, detail), err)
	case 530:
		return domain.NewPermanentError(CodeAuthRequired, fmt.Sprintf("the mail server requires authentication (%d), configure username and password%s", code, detail), err)
	}

	type pair struct{ temp, perm string }
	var codes pair
	var what string
	switch se.Reason {
	case gomail.ErrSMTPMailFrom:
		codes, what = pair{CodeSenderDeferred, CodeSenderRejected}, "the sender address"
	case gomail.ErrSMTPRcptTo:
		codes, what = pair{CodeRecipientDeferred, CodeRecipientRejected}, "a recipient address"
	case gomail.ErrSMTPData, gomail.ErrSMTPDataClose:
		codes, what = pair{CodeMessageDeferred, CodeMessageRejected}, "the message"
	default:
		codes, what = pair{CodeServerTemporary, CodeServerRejected}, "the request"
	}
	if temp {
		return domain.NewTemporaryError(codes.temp, fmt.Sprintf("the mail server temporarily refused %s (%d)%s", what, code, detail), err)
	}
	return domain.NewPermanentError(codes.perm, fmt.Sprintf("the mail server rejected %s (%d)%s", what, code, detail), err)
}

// classifyReply wertet eine SMTP-Antwort außerhalb der Sende-Phase aus.
func classifyReply(tp *textproto.Error, err error) *domain.SendError {
	detail := cleanServerText(tp.Msg)
	if detail != "" {
		detail = ": " + detail
	}
	switch {
	case tp.Code == 421:
		return domain.NewTemporaryError(CodeServiceUnavailable, fmt.Sprintf("the mail server is not available (%d)%s", tp.Code, detail), err)
	case tp.Code == 454:
		return domain.NewTemporaryError(CodeAuthTemporary, fmt.Sprintf("the mail server could not authenticate right now (%d)%s", tp.Code, detail), err)
	case tp.Code >= 400 && tp.Code < 500:
		return domain.NewTemporaryError(CodeServerTemporary, fmt.Sprintf("the mail server reported a temporary problem (%d)%s", tp.Code, detail), err)
	case tp.Code == 530:
		return domain.NewPermanentError(CodeAuthRequired, fmt.Sprintf("the mail server requires authentication (%d), configure username and password%s", tp.Code, detail), err)
	case tp.Code == 534 || tp.Code == 535 || tp.Code == 538:
		return domain.NewPermanentError(CodeAuthFailed, fmt.Sprintf("the mail server rejected the login (%d), check username and password%s", tp.Code, detail), err)
	default:
		return domain.NewPermanentError(CodeServerRejected, fmt.Sprintf("the mail server rejected the request (%d)%s", tp.Code, detail), err)
	}
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func isNetwork(err error) bool {
	var (
		opErr  *net.OpError
		dnsErr *net.DNSError
	)
	return errors.As(err, &opErr) || errors.As(err, &dnsErr) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, net.ErrClosed)
}

// serverDetail liefert die Serverantwort von go-mail (z. B. "5.1.1 User unknown")
// als Anhang für Fehlermeldungen: ": <text>" oder "".
func serverDetail(se *gomail.SendError) string {
	if esc := se.EnhancedStatusCode(); esc != "" {
		return ": enhanced status " + cleanServerText(esc)
	}
	return ""
}

// cleanServerText entfernt Steuerzeichen und kürzt, damit eine Serverantwort
// gefahrlos in Meldungen und Logs landen kann.
func cleanServerText(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > maxServerTextLen {
		s = s[:maxServerTextLen] + "..."
	}
	return s
}
