// Package email ist der SMTP-Channel. Er versendet gerenderte Nachrichten über
// einen oder mehrere konfigurierte SMTP-Accounts (config/channels/email.yaml).
package email

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/mail"
	"regexp"
	"strings"
	"time"

	gomail "github.com/wneessen/go-mail"

	"epaper-notificaitons/internal/channel"
	"epaper-notificaitons/internal/config"
	"epaper-notificaitons/internal/domain"
)

// Channel verschickt E-Mails per SMTP.
type Channel struct {
	cfg    *Config
	logger *slog.Logger
}

var _ channel.Channel = (*Channel)(nil)

// New ist die channel.Factory für "email". Sie prüft die Konfiguration
// vollständig und meldet riskante Einstellungen als Warnung im Log.
func New(cc config.ChannelConfig, logger *slog.Logger) (channel.Channel, error) {
	cfg, err := ParseConfig(cc)
	if err != nil {
		return nil, err
	}
	for _, name := range cfg.AccountNames() {
		a := cfg.Accounts[name]
		logger.Info("email account configured",
			"account", a.Name, "default", a.Name == cfg.DefaultAccount,
			"host", a.Host, "port", a.Port, "tls", a.TLS, "auth", a.Auth,
			"authenticated", a.HasCredentials(), "timeout", a.Timeout.String())
	}
	for _, w := range cfg.Warnings() {
		logger.Warn("email channel: " + w)
	}
	return &Channel{cfg: cfg, logger: logger}, nil
}

// Name implementiert channel.Channel.
func (c *Channel) Name() string { return Name }

// Accounts liefert die sortierten Namen der konfigurierten Accounts.
func (c *Channel) Accounts() []string { return c.cfg.AccountNames() }

// DefaultAccount liefert den Namen des Default-Accounts.
func (c *Channel) DefaultAccount() string { return c.cfg.DefaultAccount }

var notificationIDRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// Send verschickt msg als eine Mail an alle Empfänger (eine SMTP-Transaktion).
// Lehnt der Server einen Empfänger ab, scheitert die ganze Nachricht.
//
// timeout aus der Konfiguration gilt für den Verbindungsaufbau und für jeden
// einzelnen SMTP-Schritt. Die Gesamtdauer begrenzt ctx; bei Abbruch kehrt Send
// sofort zurück.
func (c *Channel) Send(ctx context.Context, msg channel.Message) error {
	acc, err := c.account(msg.Account)
	if err != nil {
		return err
	}
	m, err := buildMessage(acc, msg)
	if err != nil {
		return err
	}
	client, err := newClient(acc)
	if err != nil {
		return domain.NewPermanentError(CodeUnclassified, "the SMTP client could not be created from the account settings", err)
	}

	start := time.Now()
	// Ein Client verwaltet Verbindungszustand und ist nicht nebenläufig nutzbar,
	// deshalb pro Versand ein eigener. Der Versand läuft in einer Goroutine, damit ein
	// Abbruch von ctx sofort wirkt. Sie endet spätestens nach den Einzel-Timeouts.
	done := make(chan error, 1)
	go func() { done <- client.DialAndSendWithContext(ctx, m) }()

	select {
	case err = <-done:
	case <-ctx.Done():
		err = ctx.Err()
	}
	if err != nil {
		se := classify(err)
		c.logger.Debug("email send failed",
			"account", acc.Name, "code", se.Code, "temporary", se.Temporary, "duration", time.Since(start).String(), "cause", err.Error())
		return se
	}
	c.logger.Debug("email sent", "account", acc.Name, "recipients", len(msg.Recipients), "duration", time.Since(start).String())
	return nil
}

func (c *Channel) account(name string) (*Account, error) {
	if name == "" {
		name = c.cfg.DefaultAccount
	}
	acc, ok := c.cfg.Accounts[name]
	if !ok {
		return nil, domain.NewPermanentError(CodeUnknownAccount,
			fmt.Sprintf("email account %q is not configured (available: %s)", name, strings.Join(c.cfg.AccountNames(), ", ")), nil)
	}
	return acc, nil
}

// buildMessage setzt aus der channel.Message eine go-mail-Nachricht zusammen.
// Fehler sind permanent: Dieselbe Eingabe würde beim nächsten Versuch wieder scheitern.
func buildMessage(acc *Account, msg channel.Message) (*gomail.Msg, error) {
	if len(msg.Recipients) == 0 {
		return nil, domain.NewPermanentError(CodeNoRecipients, "the message has no recipients", nil)
	}

	var contentType gomail.ContentType
	switch msg.Format {
	case domain.FormatHTML:
		contentType = gomail.TypeTextHTML
	case domain.FormatText:
		contentType = gomail.TypeTextPlain
	default:
		return nil, domain.NewPermanentError(CodeUnsupportedFormat, fmt.Sprintf("format %q is not supported by the email channel", msg.Format), nil)
	}

	from := msg.From
	if from == "" {
		from = acc.From
	}
	parsedFrom, err := mail.ParseAddress(from)
	if err != nil {
		return nil, domain.NewPermanentError(CodeInvalidSender, "the sender address is invalid", err)
	}

	m := gomail.NewMsg()
	if err := m.From(from); err != nil {
		return nil, domain.NewPermanentError(CodeInvalidSender, "the sender address is invalid", err)
	}
	if err := m.To(msg.Recipients...); err != nil {
		return nil, domain.NewPermanentError(CodeInvalidRecipient, "a recipient address is invalid", err)
	}
	if msg.ReplyTo != "" {
		if err := m.ReplyTo(msg.ReplyTo); err != nil {
			return nil, domain.NewPermanentError(CodeInvalidReplyTo, "the reply-to address is invalid", err)
		}
	}
	m.Subject(msg.Subject)
	m.SetBodyString(contentType, msg.Body)

	// Message-ID mit der Domain des Absenders statt dem (im Container zufälligen)
	// Hostnamen. Das ist für die Zustellbarkeit besser.
	if domainPart := addressDomain(parsedFrom.Address); domainPart != "" {
		m.SetMessageIDWithValue(randomID() + "@" + domainPart)
	}
	// Kennzeichnet die Mail als automatisch erzeugt (RFC 3834). Das verhindert
	// Abwesenheitsnotizen und Antwortschleifen.
	m.SetGenHeader(gomail.Header("Auto-Submitted"), "auto-generated")
	if id := msg.Meta["notification_id"]; notificationIDRe.MatchString(id) {
		m.SetGenHeader(gomail.Header("X-Notification-ID"), id)
	}
	return m, nil
}

// newClient erzeugt einen SMTP-Client passend zu den Account-Einstellungen.
func newClient(acc *Account) (*gomail.Client, error) {
	tlsCfg := &tls.Config{
		ServerName: acc.Host,
		MinVersion: tls.VersionTLS12,
		//nolint:gosec // bewusst abschaltbar für Testserver mit selbstsigniertem Zertifikat (Warnung beim Start)
		InsecureSkipVerify: acc.SkipTLSVerify,
	}
	opts := []gomail.Option{
		gomail.WithPort(acc.Port),
		gomail.WithTimeout(acc.Timeout),
		gomail.WithTLSConfig(tlsCfg),
	}

	switch acc.TLS {
	case TLSStartTLS:
		opts = append(opts, gomail.WithTLSPolicy(gomail.TLSMandatory)) // kein stilles Downgrade auf Klartext
	case TLSImplicit:
		opts = append(opts, gomail.WithSSL())
	case TLSNone:
		opts = append(opts, gomail.WithTLSPolicy(gomail.NoTLS))
	}

	if acc.HasCredentials() {
		opts = append(opts,
			gomail.WithUsername(acc.Username),
			gomail.WithPassword(acc.Password),
			gomail.WithSMTPAuth(authType(acc)))
	}
	if acc.HeloName != "" {
		opts = append(opts, gomail.WithHELO(acc.HeloName))
	}
	return gomail.NewClient(acc.Host, opts...)
}

// authType wählt das go-mail-Verfahren. Bei "tls: none" sind PLAIN und LOGIN nur
// mit den "-NOENC"-Varianten erlaubt. Die Konfigurationsprüfung stellt sicher,
// dass man das ausdrücklich so eingestellt hat.
func authType(acc *Account) gomail.SMTPAuthType {
	unencrypted := acc.TLS == TLSNone
	switch acc.Auth {
	case AuthPlain:
		if unencrypted {
			return gomail.SMTPAuthPlainNoEnc
		}
		return gomail.SMTPAuthPlain
	case AuthLogin:
		if unencrypted {
			return gomail.SMTPAuthLoginNoEnc
		}
		return gomail.SMTPAuthLogin
	default:
		return gomail.SMTPAuthAutoDiscover
	}
}

func addressDomain(addr string) string {
	if i := strings.LastIndexByte(addr, '@'); i >= 0 && i < len(addr)-1 {
		return addr[i+1:]
	}
	return ""
}

func randomID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("email: crypto/rand unavailable: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}
