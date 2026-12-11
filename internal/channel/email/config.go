package email

import (
	"fmt"
	"net"
	"net/mail"
	"regexp"
	"sort"
	"strings"
	"time"

	"epaper-notificaitons/internal/config"
)

// Name ist der Channel-Name und damit der Dateiname der Konfiguration (email.yaml).
const Name = "email"

// TLS-Modi eines Accounts.
const (
	TLSStartTLS = "starttls" // unverschlüsselt verbinden, dann per STARTTLS upgraden (Port 587), Pflicht
	TLSImplicit = "tls"      // von Anfang an TLS (Port 465)
	TLSNone     = "none"     // keine Verschlüsselung (Port 25), nur in vertrauenswürdigen Netzen
)

// Authentifizierungs-Verfahren.
const (
	AuthAuto  = "auto"  // das stärkste vom Server angebotene Verfahren, nur bei verschlüsselter Verbindung
	AuthPlain = "plain" // AUTH PLAIN
	AuthLogin = "login" // AUTH LOGIN
)

const (
	defaultTimeout = 10 * time.Second
	minTimeout     = time.Second
	maxTimeout     = 5 * time.Minute
)

// Account ist ein SMTP-Zugang mit geprüften, vollständigen Werten.
type Account struct {
	Name          string
	Host          string
	Port          int
	TLS           string
	Auth          string
	Username      string
	Password      string // nie loggen
	From          string
	Timeout       time.Duration
	SkipTLSVerify bool
	HeloName      string
}

// HasCredentials meldet, ob der Account sich am Server anmeldet.
func (a *Account) HasCredentials() bool { return a.Username != "" }

// Config ist die geprüfte Konfiguration des E-Mail-Channels.
type Config struct {
	DefaultAccount string
	Accounts       map[string]*Account
}

// AccountNames liefert die sortierten Account-Namen.
func (c *Config) AccountNames() []string {
	names := make([]string, 0, len(c.Accounts))
	for n := range c.Accounts {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Warnings liefert Hinweise auf riskante, aber gewollte Einstellungen.
func (c *Config) Warnings() []string {
	var w []string
	for _, name := range c.AccountNames() {
		a := c.Accounts[name]
		if a.TLS == TLSNone && a.HasCredentials() {
			w = append(w, fmt.Sprintf("account %q: tls is 'none', so the password is sent unencrypted", name))
		}
		if a.SkipTLSVerify && a.TLS != TLSNone {
			w = append(w, fmt.Sprintf("account %q: skip_tls_verify is on, the server certificate is NOT verified (only for test servers)", name))
		}
	}
	return w
}

// rawConfig und rawAccount spiegeln die YAML-Datei 1:1. Strikt dekodiert, daher
// sind Tippfehler in Feldnamen ein Fehler.
type rawConfig struct {
	DefaultAccount string                `yaml:"default_account"`
	Accounts       map[string]rawAccount `yaml:"accounts"`
}

type rawAccount struct {
	Host          string `yaml:"host"`
	Port          int    `yaml:"port"`
	TLS           string `yaml:"tls"`
	Auth          string `yaml:"auth"`
	Username      string `yaml:"username"`
	Password      string `yaml:"password"`
	From          string `yaml:"from"`
	Timeout       string `yaml:"timeout"`
	SkipTLSVerify bool   `yaml:"skip_tls_verify"`
	HeloName      string `yaml:"helo_name"`
}

var accountNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// ParseConfig dekodiert und prüft config/channels/email.yaml. Bei Fehlern kommt
// ein *config.Error mit allen Problemen.
func ParseConfig(cc config.ChannelConfig) (*Config, error) {
	var raw rawConfig
	if err := cc.Decode(&raw); err != nil {
		return nil, &config.Error{Problems: []string{err.Error()}}
	}

	var problems []string
	add := func(field, format string, args ...any) {
		problems = append(problems, fmt.Sprintf("%s: %s: %s", cc.Path, field, fmt.Sprintf(format, args...)))
	}

	if len(raw.Accounts) == 0 {
		add("accounts", "at least one account is required")
		return nil, &config.Error{Problems: problems}
	}

	cfg := &Config{Accounts: make(map[string]*Account, len(raw.Accounts))}
	names := make([]string, 0, len(raw.Accounts))
	for n := range raw.Accounts {
		names = append(names, n)
	}
	sort.Strings(names)

	for _, name := range names {
		if !accountNameRe.MatchString(name) {
			add("accounts."+name, "account name must be lowercase letters, digits, '_' or '-'")
			continue
		}
		acc, probs := parseAccount(name, raw.Accounts[name])
		for _, p := range probs {
			add(p.field, "%s", p.msg)
		}
		if len(probs) == 0 {
			cfg.Accounts[name] = acc
		}
	}

	switch {
	case raw.DefaultAccount == "" && len(names) == 1:
		cfg.DefaultAccount = names[0]
	case raw.DefaultAccount == "":
		add("default_account", "is required when more than one account is defined (accounts: %s)", strings.Join(names, ", "))
	default:
		if _, ok := raw.Accounts[raw.DefaultAccount]; !ok {
			add("default_account", "%q is not defined under accounts (available: %s)", raw.DefaultAccount, strings.Join(names, ", "))
		}
		cfg.DefaultAccount = raw.DefaultAccount
	}

	if len(problems) > 0 {
		return nil, &config.Error{Problems: problems}
	}
	return cfg, nil
}

type problem struct{ field, msg string }

func parseAccount(name string, r rawAccount) (*Account, []problem) {
	var probs []problem
	add := func(field, format string, args ...any) {
		probs = append(probs, problem{"accounts." + name + "." + field, fmt.Sprintf(format, args...)})
	}

	a := &Account{
		Name:          name,
		Host:          strings.TrimSpace(r.Host),
		Username:      strings.TrimSpace(r.Username),
		Password:      r.Password,
		SkipTLSVerify: r.SkipTLSVerify,
		HeloName:      strings.TrimSpace(r.HeloName),
	}

	// host
	switch {
	case a.Host == "":
		add("host", "is required")
	case strings.Contains(a.Host, "://") || strings.ContainsAny(a.Host, "/ \t"):
		add("host", "%q must be a plain host name without scheme, path or spaces", a.Host)
	case strings.Contains(a.Host, ":") && net.ParseIP(strings.Trim(a.Host, "[]")) == nil:
		add("host", "%q must not contain a port, use the 'port' field", a.Host)
	}

	// tls
	a.TLS = strings.ToLower(strings.TrimSpace(r.TLS))
	switch a.TLS {
	case "":
		a.TLS = TLSStartTLS
	case TLSStartTLS, TLSImplicit, TLSNone:
	default:
		add("tls", "%q is not allowed (allowed: %s, %s, %s)", r.TLS, TLSStartTLS, TLSImplicit, TLSNone)
		a.TLS = TLSStartTLS // damit Folgeprüfungen sinnvoll bleiben
	}

	// port
	a.Port = r.Port
	switch {
	case a.Port == 0:
		a.Port = map[string]int{TLSStartTLS: 587, TLSImplicit: 465, TLSNone: 25}[a.TLS]
	case a.Port < 1 || a.Port > 65535:
		add("port", "%d is out of range (1-65535)", a.Port)
	}

	// auth
	a.Auth = strings.ToLower(strings.TrimSpace(r.Auth))
	switch a.Auth {
	case "":
		a.Auth = AuthAuto
	case AuthAuto, AuthPlain, AuthLogin:
	default:
		add("auth", "%q is not allowed (allowed: %s, %s, %s)", r.Auth, AuthAuto, AuthPlain, AuthLogin)
		a.Auth = AuthAuto
	}

	// Zugangsdaten
	switch {
	case a.Username != "" && a.Password == "":
		add("password", "is required when username is set")
	case a.Username == "" && a.Password != "":
		add("username", "is required when password is set")
	case a.Username == "" && a.Auth != AuthAuto:
		add("auth", "%q requires username and password", a.Auth)
	case a.Username != "" && a.TLS == TLSNone && a.Auth == AuthAuto:
		add("auth", "with 'tls: none' the password would be sent unencrypted. If that is intended, set 'auth: plain' or 'auth: login' explicitly; otherwise use 'tls: starttls' or 'tls: tls'")
	}

	// from
	if strings.TrimSpace(r.From) == "" {
		add("from", "is required (e.g. \"DoorSign <noreply@example.com>\")")
	} else if _, err := mail.ParseAddress(r.From); err != nil {
		add("from", "%q is not a valid address (expected e.g. \"DoorSign <noreply@example.com>\")", r.From)
	}
	a.From = strings.TrimSpace(r.From)

	// timeout
	a.Timeout = defaultTimeout
	if t := strings.TrimSpace(r.Timeout); t != "" {
		d, err := time.ParseDuration(t)
		switch {
		case err != nil:
			add("timeout", "%q is not a valid duration (examples: 5s, 30s, 1m)", t)
		case d < minTimeout || d > maxTimeout:
			add("timeout", "%s is out of range (allowed: %s to %s)", d, minTimeout, maxTimeout)
		default:
			a.Timeout = d
		}
	}

	if strings.ContainsAny(a.HeloName, " \t") {
		add("helo_name", "%q must not contain spaces", a.HeloName)
	}
	return a, probs
}
