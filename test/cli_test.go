package test

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Diese Tests bauen das echte Binary und starten es. Sie prüfen damit auch den
// Teil in cmd/, der als package main nicht direkt testbar ist: Unterbefehle,
// Exit-Codes, Startverhalten und Graceful Shutdown. Mit -short werden sie übersprungen.

var (
	cliOnce   sync.Once
	cliBinDir string
	cliBinary string
	cliBuild  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if cliBinDir != "" {
		_ = os.RemoveAll(cliBinDir)
	}
	os.Exit(code)
}

func cliBin(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("CLI tests build and start the binary; skipped with -short")
	}
	if runtime.GOOS == "windows" {
		t.Skip("CLI tests use POSIX signals")
	}
	cliOnce.Do(func() {
		dir, err := os.MkdirTemp("", "epn-cli-")
		if err != nil {
			cliBuild = err
			return
		}
		cliBinDir = dir
		cliBinary = filepath.Join(dir, "epaper-notifications")
		cmd := exec.Command("go", "build", "-o", cliBinary, "./cmd/epaper-notifications")
		cmd.Dir = ".."
		if out, err := cmd.CombinedOutput(); err != nil {
			cliBuild = fmt.Errorf("go build failed: %v\n%s", err, out)
		}
	})
	if cliBuild != nil {
		t.Fatal(cliBuild)
	}
	return cliBinary
}

type cliResult struct {
	code           int
	stdout, stderr string
}

// cliEnv baut eine minimale Umgebung. Die .env des Projekts wird nie geladen.
func cliEnv(env map[string]string) []string {
	out := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.TempDir(), "ENV_FILE=/nonexistent"}
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

// cliRun führt das Binary im Repo-Wurzelverzeichnis aus (dort liegen templates/ und config/).
func cliRun(t *testing.T, env map[string]string, args ...string) cliResult {
	t.Helper()
	cmd := exec.Command(cliBin(t), args...)
	cmd.Dir = ".."
	cmd.Env = cliEnv(env)
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return cliResult{code: code, stdout: so.String(), stderr: se.String()}
}

func cliExpect(t *testing.T, r cliResult, code int) {
	t.Helper()
	if r.code != code {
		t.Fatalf("exit code %d, want %d\nstdout:\n%s\nstderr:\n%s", r.code, code, r.stdout, r.stderr)
	}
}

func cliContains(t *testing.T, what, s string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(s, w) {
			t.Errorf("%s does not contain %q:\n%s", what, w, s)
		}
	}
}

// ---------------------------------------------------------------- templates

func TestCLITemplatesCheck(t *testing.T) {
	r := cliRun(t, nil, "templates", "check")
	cliExpect(t, r, 0)
	cliContains(t, "stdout", r.stdout, "OK: 5 templates", "password_reset", "verify_email", "two_factor", "alert", "support")
}

func TestCLITemplatesRender(t *testing.T) {
	r := cliRun(t, nil, "templates", "render", "alert", `{"title":"Disk voll","message":"Nur noch 2% frei","severity":"CRITICAL"}`)
	cliExpect(t, r, 0)
	cliContains(t, "stdout", r.stdout, "Channel: email", "Format:  text", "Subject: [CRITICAL] Disk voll", "Nur noch 2% frei")

	// HTML: Werte werden escaped.
	r = cliRun(t, nil, "templates", "render", "password_reset", `{"user_name":"Max <b>","reset_link":"https://example.com/r?a=1&b=2"}`)
	cliExpect(t, r, 0)
	cliContains(t, "stdout", r.stdout, "Format:  html", "Max &lt;b&gt;", "a=1&amp;b=2")
	if strings.Contains(r.stdout, "Max <b>") {
		t.Error("user input must be escaped in HTML output")
	}
}

func TestCLITemplatesRenderErrors(t *testing.T) {
	tests := []struct {
		name string
		args []string
		code int
		want string
	}{
		{"missing variable", []string{"templates", "render", "alert", `{"title":"x"}`}, 1, "missing required variables: message"},
		{"unknown template", []string{"templates", "render", "nope", "{}"}, 1, "available:"},
		{"invalid json", []string{"templates", "render", "alert", "{kaputt"}, 1, "not a valid JSON object"},
		{"no arguments", []string{"templates"}, 2, "Usage:"},
		{"unknown subcommand", []string{"templates", "bogus"}, 2, "unknown command"},
		{"render without name", []string{"templates", "render"}, 2, "Usage:"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := cliRun(t, nil, tt.args...)
			cliExpect(t, r, tt.code)
			cliContains(t, "stderr", r.stderr, tt.want)
		})
	}
}

func TestCLITemplatesCheckReportsBrokenTemplates(t *testing.T) {
	dir := tplWrite(t, map[string]string{
		"ok.tmpl":  tplFile(tplBasicHeader, "{{.a}}"),
		"bad.tmpl": tplFile("channel: email\nformat: text\nsubject: s\nrequired: [user_name]", "Hi {{.usr_name}}"),
	})
	r := cliRun(t, map[string]string{"TEMPLATES_DIR": dir}, "templates", "check")
	cliExpect(t, r, 1)
	cliContains(t, "stderr", r.stderr, "invalid templates", "bad.tmpl", "did you mean .user_name?")
}

// ---------------------------------------------------------------- channels test

func cliSMTPEnv(srv *fakeSMTP, extra map[string]string) map[string]string {
	env := map[string]string{
		"SMTP_HOST": srv.Host, "SMTP_PORT": fmt.Sprint(srv.Port), "SMTP_TLS": "none",
	}
	for k, v := range extra {
		env[k] = v
	}
	return env
}

func TestCLIChannelsTestSendsMail(t *testing.T) {
	srv := newFakeSMTP(t)
	r := cliRun(t, cliSMTPEnv(srv, nil), "channels", "test", "email", "--to", "a@example.com,b@example.com")
	cliExpect(t, r, 0)
	cliContains(t, "stdout", r.stdout, "OK:", "a@example.com, b@example.com", "nicht \"zugestellt\"")

	mails := srv.Mails()
	if len(mails) != 1 || len(mails[0].To) != 2 {
		t.Fatalf("mails: %+v", mails)
	}
	h, body := emailParseMail(t, mails[0].Data)
	if emailDecodeHeader(t, h.Get("Subject")) != "Test von Epaper-Notifications" || h.Get("X-Notification-ID") != "cli-test" {
		t.Errorf("headers: %v", h)
	}
	if !strings.Contains(body, "Testnachricht") {
		t.Errorf("body: %q", body)
	}
	if !strings.Contains(emailDecodeHeader(t, h.Get("From")), "noreply@example.com") {
		t.Errorf("default From from email.yaml not applied: %q", h.Get("From"))
	}

	// HTML-Variante
	r = cliRun(t, cliSMTPEnv(srv, nil), "channels", "test", "email", "--to", "a@example.com", "--format", "html")
	cliExpect(t, r, 0)
	h, _ = emailParseMail(t, srv.Mails()[1].Data)
	if !strings.HasPrefix(h.Get("Content-Type"), "text/html") {
		t.Errorf("Content-Type = %q", h.Get("Content-Type"))
	}
}

func TestCLIChannelsTestReportsFailures(t *testing.T) {
	t.Run("recipient rejected is permanent", func(t *testing.T) {
		srv := newFakeSMTP(t, fakeReply("rcpt", "550 5.1.1 User unknown"))
		r := cliRun(t, cliSMTPEnv(srv, nil), "channels", "test", "email", "--to", "a@example.com")
		cliExpect(t, r, 1)
		cliContains(t, "stderr", r.stderr, "FEHLER", "smtp_recipient_rejected", "permanent", "550", "Ursache:")
	})
	t.Run("connection refused is temporary", func(t *testing.T) {
		srv := newFakeSMTP(t)
		env := cliSMTPEnv(srv, nil)
		srv.Close()
		r := cliRun(t, env, "channels", "test", "email", "--to", "a@example.com")
		cliExpect(t, r, 1)
		cliContains(t, "stderr", r.stderr, "connection_failed", "temporär")
	})
	t.Run("wrong password never shows the password", func(t *testing.T) {
		const password = "hunter2-secret"
		srv := newFakeSMTP(t, fakeWithTLS(t), fakeWithAuth("user", "richtig-123456", "PLAIN"))
		env := cliSMTPEnv(srv, map[string]string{
			"SMTP_TLS": "starttls", "SMTP_USER": "user", "SMTP_PASSWORD": password, "SMTP_SKIP_TLS_VERIFY": "true",
		})
		r := cliRun(t, env, "channels", "test", "email", "--to", "a@example.com")
		cliExpect(t, r, 1)
		cliContains(t, "stderr", r.stderr, "smtp_auth_failed", "permanent")
		if strings.Contains(r.stdout+r.stderr, password) {
			t.Errorf("password leaked:\n%s%s", r.stdout, r.stderr)
		}
	})
	t.Run("unencrypted login needs explicit auth", func(t *testing.T) {
		srv := newFakeSMTP(t, fakeWithAuth("user", "pw-123456", "PLAIN"))
		env := cliSMTPEnv(srv, map[string]string{"SMTP_USER": "user", "SMTP_PASSWORD": "pw-123456"})
		r := cliRun(t, env, "channels", "test", "email", "--to", "a@example.com")
		cliExpect(t, r, 1)
		cliContains(t, "stderr", r.stderr, "sent unencrypted", "auth: plain")

		env["SMTP_AUTH"] = "plain"
		r = cliRun(t, env, "channels", "test", "email", "--to", "a@example.com")
		cliExpect(t, r, 0)
		if m := srv.Mails(); len(m) != 1 || m[0].AuthUser != "user" {
			t.Errorf("mails: %+v", m)
		}
	})
}

func TestCLIChannelsTestUsageErrors(t *testing.T) {
	srv := newFakeSMTP(t)
	env := cliSMTPEnv(srv, nil)
	tests := []struct {
		name string
		args []string
		code int
		want string
	}{
		{"no arguments", []string{"channels"}, 2, "Usage:"},
		{"unknown subcommand", []string{"channels", "bogus"}, 2, "Usage:"},
		{"missing channel name", []string{"channels", "test"}, 2, "Usage:"},
		{"missing recipient", []string{"channels", "test", "email"}, 2, "Usage:"},
		{"invalid format", []string{"channels", "test", "email", "--to", "a@b.de", "--format", "pdf"}, 2, "--format must be text or html"},
		{"unconfigured channel", []string{"channels", "test", "discord", "--to", "x"}, 1, `channel "discord" is not configured (configured: email)`},
		{"unknown account", []string{"channels", "test", "email", "--to", "a@b.de", "--account", "zzz"}, 1, "unknown_account"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := cliRun(t, env, tt.args...)
			cliExpect(t, r, tt.code)
			cliContains(t, "stderr", r.stderr, tt.want)
		})
	}
	if n := len(srv.Mails()); n != 0 {
		t.Errorf("usage errors must not send mails, got %d", n)
	}
}

// ---------------------------------------------------------------- Service

// lockedBuffer ist ein bytes.Buffer, in den ein Prozess schreibt, während der Test mitliest.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuffer) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

func cliFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func cliServiceEnv(t *testing.T, srv *fakeSMTP, extra map[string]string) (map[string]string, int) {
	t.Helper()
	apiPort := cliFreePort(t)
	env := map[string]string{
		"API_PORT": fmt.Sprint(apiPort), "PUBLIC_PORT": fmt.Sprint(cliFreePort(t)),
		"PUBLIC_BASE_URL": "https://notify.example.com", "API_PSKS": "orders:0123456789abcdef0123",
		"LOG_FORMAT": "text", "SHUTDOWN_TIMEOUT": "5s",
	}
	for k, v := range cliSMTPEnv(srv, nil) {
		env[k] = v
	}
	for k, v := range extra {
		env[k] = v
	}
	return env, apiPort
}

func TestCLIServiceStartsAndShutsDownGracefully(t *testing.T) {
	srv := newFakeSMTP(t)
	env, port := cliServiceEnv(t, srv, nil)

	cmd := exec.Command(cliBin(t))
	cmd.Dir = ".."
	cmd.Env = cliEnv(env)
	out := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	// Eigener Client ohne Keep-Alive: Jede Verbindung wird vollständig genutzt und
	// geschlossen. Ein Client, der Verbindungen offen oder ungenutzt lässt, hält den
	// Graceful Shutdown des Servers auf (net/http wartet auf Verbindungen ohne Anfrage).
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	get := func(path string) (int, error) {
		resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, path))
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode, nil
	}

	deadline := time.Now().Add(15 * time.Second)
	for {
		if status, err := get("/healthz"); err == nil && status == 200 {
			break
		}
		select {
		case e := <-exited:
			t.Fatalf("service exited early: %v\n%s", e, out.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("service did not become healthy\n%s", out.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	if status, err := get("/readyz"); err != nil || status != 200 {
		t.Errorf("readyz: status %d, err %v", status, err)
	}
	client.CloseIdleConnections()

	// Der Start muss Templates, Channel und Account protokolliert haben, ohne Geheimnisse.
	log := out.String()
	cliContains(t, "log", log, "template loaded", "template=password_reset", "email account configured", "account=main", "api server listening")
	if strings.Contains(log, "0123456789abcdef0123") {
		t.Error("PSK leaked into the log")
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Errorf("graceful shutdown must exit 0: %v\n%s", err, out.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("service did not stop after SIGTERM\n%s", out.String())
	}
	cliContains(t, "log", out.String(), "shutdown signal received", "shutdown complete")
}

func TestCLIServiceRefusesToStart(t *testing.T) {
	srv := newFakeSMTP(t)
	badTemplates := tplWrite(t, map[string]string{
		"x.tmpl": tplFile("channel: discord\nformat: text\nsubject: s", "Hi"),
	})
	tests := []struct {
		name  string
		extra map[string]string
		drop  []string
		want  []string
	}{
		{"missing SMTP_HOST", nil, []string{"SMTP_HOST"}, []string{"email.yaml", "SMTP_HOST", "is not set"}},
		{"invalid email config", map[string]string{"SMTP_TLS": "ssl"}, nil, []string{`"ssl" is not allowed`}},
		{"unencrypted login without explicit auth", map[string]string{"SMTP_USER": "u", "SMTP_PASSWORD": "p"}, nil, []string{"sent unencrypted"}},
		{"template with unavailable channel", map[string]string{"TEMPLATES_DIR": badTemplates}, nil, []string{`template "x" uses channel "discord", which is not available (available: email)`}},
		{"missing PSK", nil, []string{"API_PSKS"}, []string{"API_PSKS: is required"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, _ := cliServiceEnv(t, srv, tt.extra)
			for _, d := range tt.drop {
				delete(env, d)
			}
			cmd := exec.Command(cliBin(t))
			cmd.Dir = ".."
			cmd.Env = cliEnv(env)
			var so, se bytes.Buffer
			cmd.Stdout, cmd.Stderr = &so, &se
			done := make(chan error, 1)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			go func() { done <- cmd.Wait() }()
			select {
			case err := <-done:
				ee, ok := err.(*exec.ExitError)
				if !ok || ee.ExitCode() != 1 {
					t.Fatalf("want exit code 1, got %v\nstdout:\n%s\nstderr:\n%s", err, so.String(), se.String())
				}
			case <-time.After(10 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatalf("service should have refused to start but kept running\n%s%s", so.String(), se.String())
			}
			cliContains(t, "stderr", se.String(), tt.want...)
		})
	}
}
