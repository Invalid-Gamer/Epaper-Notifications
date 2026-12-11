package test

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"epaper-notificaitons/internal/channel"
	"epaper-notificaitons/internal/channel/email"
	"epaper-notificaitons/internal/config"
)

// ---------------------------------------------------------------- Helfer

var emailLogger = slog.New(slog.NewTextHandler(io.Discard, nil))

// emailChannelConfig legt yaml als email.yaml ab und lädt sie wie der Service.
func emailChannelConfig(t *testing.T, yaml string) config.ChannelConfig {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "email.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgs, err := config.LoadChannelConfigs(dir, func(string) (string, bool) { return "", false })
	if err != nil || len(cfgs) != 1 {
		t.Fatalf("LoadChannelConfigs: %v (%d configs)", err, len(cfgs))
	}
	return cfgs[0]
}

func emailParseConfig(t *testing.T, yaml string) (*email.Config, error) {
	t.Helper()
	return email.ParseConfig(emailChannelConfig(t, yaml))
}

// emailAccountYAML baut eine Konfiguration mit einem Account "main"; extra sind zusätzliche
// Zeilen (ohne Einrückung), z. B. "tls: none".
func emailAccountYAML(host string, port int, extra ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "default_account: main\naccounts:\n  main:\n    host: %s\n", host)
	if port != 0 {
		fmt.Fprintf(&b, "    port: %d\n", port)
	}
	b.WriteString("    from: \"Test <noreply@example.com>\"\n")
	for _, e := range extra {
		b.WriteString("    " + e + "\n")
	}
	return b.String()
}

func emailNewChannel(t *testing.T, yaml string) channel.Channel {
	t.Helper()
	ch, err := email.New(emailChannelConfig(t, yaml), emailLogger)
	if err != nil {
		t.Fatalf("email.New: %v", err)
	}
	return ch
}

func emailProblems(t *testing.T, err error) []string {
	t.Helper()
	var ce *config.Error
	if !errors.As(err, &ce) {
		t.Fatalf("expected *config.Error, got %T: %v", err, err)
	}
	return ce.Problems
}

func emailHas(problems []string, substr string) bool {
	for _, p := range problems {
		if strings.Contains(p, substr) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------- Konfiguration

func TestEmailConfigDefaults(t *testing.T) {
	cfg, err := emailParseConfig(t, "accounts:\n  main:\n    host: smtp.example.com\n    from: noreply@example.com\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultAccount != "main" { // genau ein Account: wird automatisch Default
		t.Errorf("DefaultAccount = %q", cfg.DefaultAccount)
	}
	a := cfg.Accounts["main"]
	if a.TLS != email.TLSStartTLS || a.Port != 587 || a.Auth != email.AuthAuto || a.Timeout != 10*time.Second {
		t.Errorf("defaults: %+v", a)
	}
	if a.HasCredentials() || a.SkipTLSVerify {
		t.Errorf("unexpected: %+v", a)
	}
}

func TestEmailConfigDefaultPortFollowsTLSMode(t *testing.T) {
	for mode, port := range map[string]int{"starttls": 587, "tls": 465, "none": 25} {
		cfg, err := emailParseConfig(t, emailAccountYAML("h", 0, "tls: "+mode))
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		if got := cfg.Accounts["main"].Port; got != port {
			t.Errorf("tls %s: port %d, want %d", mode, got, port)
		}
	}
	// Ein ausdrücklich gesetzter Port gewinnt immer.
	cfg, _ := emailParseConfig(t, emailAccountYAML("h", 2525, "tls: tls"))
	if cfg.Accounts["main"].Port != 2525 {
		t.Error("explicit port ignored")
	}
}

func TestEmailConfigFullAccount(t *testing.T) {
	cfg, err := emailParseConfig(t, emailAccountYAML("mail.example.com", 465,
		"tls: TLS", "auth: Login", "username: user", "password: 'p@ss: w#rd'",
		"timeout: 30s", "skip_tls_verify: true", "helo_name: relay.example.com"))
	if err != nil {
		t.Fatal(err)
	}
	a := cfg.Accounts["main"]
	if a.TLS != "tls" || a.Auth != "login" || a.Username != "user" || a.Password != "p@ss: w#rd" ||
		a.Timeout != 30*time.Second || !a.SkipTLSVerify || a.HeloName != "relay.example.com" || a.Port != 465 {
		t.Errorf("%+v", a)
	}
	if !a.HasCredentials() {
		t.Error("HasCredentials must be true")
	}
}

func TestEmailConfigProblems(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want string
	}{
		{"no accounts", "default_account: main\n", "at least one account is required"},
		{"empty accounts", "accounts: {}\n", "at least one account is required"},
		{"missing host", emailAccountYAML("''", 0), "accounts.main.host: is required"},
		{"host with scheme", emailAccountYAML("smtp://mail.example.com", 0), "plain host name"},
		{"host with path", emailAccountYAML("mail.example.com/x", 0), "plain host name"},
		{"host with port", emailAccountYAML("mail.example.com:587", 0), "must not contain a port"},
		{"bad tls", emailAccountYAML("h", 0, "tls: ssl"), `"ssl" is not allowed`},
		{"port too large", emailAccountYAML("h", 70000), "out of range"},
		{"negative port", emailAccountYAML("h", -1), "out of range"},
		{"bad auth", emailAccountYAML("h", 0, "auth: oauth"), `"oauth" is not allowed`},
		{"username without password", emailAccountYAML("h", 0, "username: u"), "password: is required when username is set"},
		{"password without username", emailAccountYAML("h", 0, "password: p"), "username: is required when password is set"},
		{"auth plain without credentials", emailAccountYAML("h", 0, "auth: plain"), `"plain" requires username and password`},
		{"credentials without encryption and auto auth", emailAccountYAML("h", 0, "tls: none", "username: u", "password: p"), "sent unencrypted"},
		{"bad timeout", emailAccountYAML("h", 0, "timeout: fast"), "not a valid duration"},
		{"timeout without unit", emailAccountYAML("h", 0, "timeout: 10"), "not a valid duration"},
		{"timeout too small", emailAccountYAML("h", 0, "timeout: 100ms"), "out of range"},
		{"timeout too large", emailAccountYAML("h", 0, "timeout: 1h"), "out of range"},
		{"helo with space", emailAccountYAML("h", 0, "helo_name: 'a b'"), "must not contain spaces"},
		{"unknown field", emailAccountYAML("h", 0, "hots: typo"), "hots"},
		{"bad account name", "accounts:\n  Main:\n    host: h\n    from: a@b.de\n", "account name must be"},
		{"missing from", "accounts:\n  main:\n    host: h\n", "from: is required"},
		{"invalid from", "accounts:\n  main:\n    host: h\n    from: not-an-address\n", "is not a valid address"},
		{"two accounts without default", "accounts:\n  a:\n    host: h\n    from: a@b.de\n  b:\n    host: h\n    from: a@b.de\n", "default_account: is required when more than one account"},
		{"unknown default account", "default_account: zzz\naccounts:\n  a:\n    host: h\n    from: a@b.de\n", `"zzz" is not defined under accounts (available: a)`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := emailParseConfig(t, tt.yaml)
			if err == nil {
				t.Fatal("expected an error")
			}
			if !emailHas(emailProblems(t, err), tt.want) {
				t.Errorf("problems %q do not contain %q", emailProblems(t, err), tt.want)
			}
		})
	}
}

func TestEmailConfigUnencryptedLoginIsAllowedWhenExplicit(t *testing.T) {
	for _, auth := range []string{"plain", "login"} {
		_, err := emailParseConfig(t, emailAccountYAML("h", 0, "tls: none", "auth: "+auth, "username: u", "password: p"))
		if err != nil {
			t.Errorf("auth %s with tls none must be allowed when explicit: %v", auth, err)
		}
	}
}

func TestEmailConfigCollectsAllProblemsAndNamesTheFile(t *testing.T) {
	_, err := emailParseConfig(t, "accounts:\n  main:\n    port: 0\n    tls: ssl\n    auth: oauth\n    timeout: fast\n    username: u\n")
	ps := emailProblems(t, err)
	for _, want := range []string{"host: is required", `"ssl" is not allowed`, `"oauth" is not allowed`, "not a valid duration", "password: is required", "from: is required"} {
		if !emailHas(ps, want) {
			t.Errorf("missing %q in %q", want, ps)
		}
	}
	for _, p := range ps {
		if !strings.Contains(p, "email.yaml") {
			t.Errorf("problem does not name the file: %q", p)
		}
	}
}

func TestEmailConfigIPv6Host(t *testing.T) {
	if _, err := emailParseConfig(t, emailAccountYAML("'::1'", 0)); err != nil {
		t.Errorf("IPv6 literal rejected: %v", err)
	}
}

func TestEmailConfigWarnings(t *testing.T) {
	cfg, err := emailParseConfig(t, emailAccountYAML("h", 0, "tls: none", "auth: plain", "username: u", "password: p"))
	if err != nil {
		t.Fatal(err)
	}
	if w := cfg.Warnings(); len(w) != 1 || !strings.Contains(w[0], "unencrypted") {
		t.Errorf("warnings: %v", w)
	}
	cfg, _ = emailParseConfig(t, emailAccountYAML("h", 0, "skip_tls_verify: true"))
	if w := cfg.Warnings(); len(w) != 1 || !strings.Contains(w[0], "NOT verified") {
		t.Errorf("warnings: %v", w)
	}
	cfg, _ = emailParseConfig(t, emailAccountYAML("h", 0))
	if w := cfg.Warnings(); len(w) != 0 {
		t.Errorf("unexpected warnings: %v", w)
	}
}

func TestEmailConfigAccountNamesSorted(t *testing.T) {
	cfg, err := emailParseConfig(t, "default_account: b\naccounts:\n  b:\n    host: h\n    from: a@b.de\n  a:\n    host: h\n    from: a@b.de\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.AccountNames(); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Errorf("AccountNames = %v", got)
	}
}

// Die mitgelieferte config/channels/email.yaml muss mit den Werten aus
// .env.example gültig sein, auch mit den Defaults und mit Overrides.
func TestShippedEmailYAMLIsValid(t *testing.T) {
	load := func(env map[string]string) *email.Config {
		t.Helper()
		cfgs, err := config.LoadChannelConfigs("../config/channels", func(k string) (string, bool) { v, ok := env[k]; return v, ok })
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range cfgs {
			if c.Name == email.Name {
				cfg, err := email.ParseConfig(c)
				if err != nil {
					t.Fatal(err)
				}
				return cfg
			}
		}
		t.Fatal("config/channels/email.yaml not found")
		return nil
	}

	// Nur das Pflicht-Env, alles andere aus den Defaults der Datei.
	a := load(map[string]string{"SMTP_HOST": "smtp.example.com"}).Accounts["main"]
	if a.Host != "smtp.example.com" || a.Port != 587 || a.TLS != "starttls" || a.Auth != "auto" ||
		a.HasCredentials() || a.SkipTLSVerify || !strings.Contains(a.From, "noreply@example.com") {
		t.Errorf("defaults: %+v", a)
	}

	// Alle Variablen aus .env.example gesetzt (Testserver ohne Verschlüsselung, Login ausdrücklich).
	a = load(map[string]string{
		"SMTP_HOST": "mail.test", "SMTP_PORT": "2525", "SMTP_TLS": "none", "SMTP_AUTH": "plain",
		"SMTP_USER": "u", "SMTP_PASSWORD": "p", "SMTP_FROM": "Eigene <eigene@example.org>", "SMTP_SKIP_TLS_VERIFY": "true",
	}).Accounts["main"]
	if a.Port != 2525 || a.TLS != "none" || a.Auth != "plain" || a.Username != "u" || a.Password != "p" ||
		a.From != "Eigene <eigene@example.org>" || !a.SkipTLSVerify {
		t.Errorf("overrides: %+v", a)
	}
}
