package test

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"fmt"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSMTP ist ein kleiner SMTP-Server für Tests. Er speichert angenommene Mails
// und lässt sich pro Protokollschritt auf Fehler und Verzögerungen einstellen.
// Schritte (Schlüssel für replies und delays): greeting, ehlo, starttls, auth,
// mail, rcpt, data, dot, rset.
type fakeSMTP struct {
	ln   net.Listener
	Host string
	Port int

	tlsConf     *tls.Config // nil = kein TLS
	implicitTLS bool        // TLS von Anfang an

	authMechs        []string // z. B. {"PLAIN","LOGIN"}; leer = kein AUTH
	authUser         string
	authPass         string
	authOnlyAfterTLS bool // AUTH erst nach TLS anbieten

	replies     map[string]string        // schrittweise feste Antwort, z. B. "rcpt": "550 5.1.1 no such user"
	rcptReplies map[string]string        // Antwort pro Empfängeradresse (klein geschrieben)
	delays      map[string]time.Duration // Verzögerung vor der Antwort

	done chan struct{} // wird beim Schließen geschlossen und weckt Verzögerungen

	mu    sync.Mutex
	mails []fakeMail
	helos []string // Argument der EHLO/HELO-Befehle
	conns int
	wg    sync.WaitGroup
}

// fakeMail ist eine vom Fake-Server angenommene Nachricht.
type fakeMail struct {
	From     string
	To       []string
	Data     string
	AuthUser string
	TLS      bool
}

func newFakeSMTP(t *testing.T, opts ...func(*fakeSMTP)) *fakeSMTP {
	t.Helper()
	s := &fakeSMTP{
		replies:     map[string]string{},
		rcptReplies: map[string]string{},
		delays:      map[string]time.Duration{},
		done:        make(chan struct{}),
	}
	for _, o := range opts {
		o(s)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.ln = ln
	addr := ln.Addr().(*net.TCPAddr)
	s.Host, s.Port = "127.0.0.1", addr.Port

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conns++
			s.mu.Unlock()
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				s.handle(conn)
			}()
		}
	}()
	t.Cleanup(s.Close)
	return s
}

// Close beendet den Server und wartet auf laufende Verbindungen.
func (s *fakeSMTP) Close() {
	select {
	case <-s.done:
	default:
		close(s.done)
	}
	_ = s.ln.Close()
	s.wg.Wait()
}

// Mails liefert eine Kopie aller angenommenen Mails.
func (s *fakeSMTP) Mails() []fakeMail {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]fakeMail(nil), s.mails...)
}

// Helos liefert die bisher gesendeten EHLO/HELO-Namen.
func (s *fakeSMTP) Helos() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.helos...)
}

// Conns liefert die Anzahl bisher angenommener Verbindungen.
func (s *fakeSMTP) Conns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conns
}

// ---- Optionen

func fakeWithTLS(t *testing.T) func(*fakeSMTP) {
	return func(s *fakeSMTP) { s.tlsConf = fakeTLSConfig(t) }
}
func fakeWithImplicitTLS(t *testing.T) func(*fakeSMTP) {
	return func(s *fakeSMTP) { s.tlsConf = fakeTLSConfig(t); s.implicitTLS = true }
}
func fakeWithAuth(user, pass string, mechs ...string) func(*fakeSMTP) {
	return func(s *fakeSMTP) { s.authUser, s.authPass, s.authMechs = user, pass, mechs }
}
func fakeAuthOnlyAfterTLS(s *fakeSMTP) { s.authOnlyAfterTLS = true }
func fakeReply(stage, line string) func(*fakeSMTP) {
	return func(s *fakeSMTP) { s.replies[stage] = line }
}
func fakeRcptReply(addr, line string) func(*fakeSMTP) {
	return func(s *fakeSMTP) { s.rcptReplies[strings.ToLower(addr)] = line }
}
func fakeDelay(stage string, d time.Duration) func(*fakeSMTP) {
	return func(s *fakeSMTP) { s.delays[stage] = d }
}

// fakeTLSConfig erzeugt ein selbstsigniertes Zertifikat für 127.0.0.1 und localhost.
func fakeTLSConfig(t *testing.T) *tls.Config {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "fake-smtp.test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		MinVersion:   tls.VersionTLS12,
	}
}

// ---- Protokoll

type fakeSession struct {
	s      *fakeSMTP
	conn   net.Conn
	r      *bufio.Reader
	tls    bool
	authed string
	from   string
	to     []string
}

func (s *fakeSMTP) handle(raw net.Conn) {
	defer raw.Close()
	_ = raw.SetDeadline(time.Now().Add(30 * time.Second))

	ss := &fakeSession{s: s, conn: raw}
	if s.implicitTLS {
		tc := tls.Server(raw, s.tlsConf)
		if err := tc.Handshake(); err != nil {
			return
		}
		ss.conn, ss.tls = tc, true
	}
	ss.r = bufio.NewReader(ss.conn)
	ss.run()
}

func (ss *fakeSession) write(line string) { fmt.Fprintf(ss.conn, "%s\r\n", line) }

// say wartet ggf. und antwortet mit der festen Antwort des Schritts oder mit def.
// Es liefert true, wenn eine feste Antwort gesendet wurde.
func (ss *fakeSession) say(stage, def string) (overridden bool) {
	if d := ss.s.delays[stage]; d > 0 {
		select {
		case <-time.After(d):
		case <-ss.s.done:
		}
	}
	if line, ok := ss.s.replies[stage]; ok {
		ss.write(line)
		return true
	}
	if def != "" {
		ss.write(def)
	}
	return false
}

func (ss *fakeSession) run() {
	ss.say("greeting", "220 fake.test ESMTP ready")
	if line, ok := ss.s.replies["greeting"]; ok && (strings.HasPrefix(line, "4") || strings.HasPrefix(line, "5")) {
		return // Server lehnt schon in der Begrüßung ab und trennt
	}

	for {
		line, err := ss.r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		verb, arg, _ := strings.Cut(line, " ")
		switch strings.ToUpper(verb) {
		case "EHLO", "HELO":
			ss.s.mu.Lock()
			ss.s.helos = append(ss.s.helos, arg)
			ss.s.mu.Unlock()
			ss.ehlo()
		case "STARTTLS":
			if !ss.starttls() {
				return
			}
		case "AUTH":
			ss.auth(arg)
		case "MAIL":
			ss.mail(arg)
		case "RCPT":
			ss.rcpt(arg)
		case "DATA":
			ss.data()
		case "RSET":
			ss.from, ss.to = "", nil
			ss.say("rset", "250 2.0.0 OK")
		case "NOOP":
			ss.write("250 2.0.0 OK")
		case "QUIT":
			ss.write("221 2.0.0 bye")
			return
		default:
			ss.write("502 5.5.2 command not recognized")
		}
	}
}

func (ss *fakeSession) ehlo() {
	if ss.say("ehlo", "") {
		return
	}
	var lines []string
	lines = append(lines, "250-fake.test")
	if ss.s.tlsConf != nil && !ss.s.implicitTLS && !ss.tls {
		lines = append(lines, "250-STARTTLS")
	}
	if len(ss.s.authMechs) > 0 && (!ss.s.authOnlyAfterTLS || ss.tls) {
		lines = append(lines, "250-AUTH "+strings.Join(ss.s.authMechs, " "))
	}
	lines = append(lines, "250 8BITMIME")
	for _, l := range lines {
		ss.write(l)
	}
}

func (ss *fakeSession) starttls() bool {
	if ss.s.tlsConf == nil || ss.s.implicitTLS || ss.tls {
		ss.write("502 5.5.1 STARTTLS not available")
		return true
	}
	if ss.say("starttls", "220 2.0.0 ready to start TLS") && !strings.HasPrefix(ss.s.replies["starttls"], "220") {
		return true
	}
	tc := tls.Server(ss.conn, ss.s.tlsConf)
	if err := tc.Handshake(); err != nil {
		return false
	}
	ss.conn, ss.r, ss.tls = tc, bufio.NewReader(tc), true
	ss.from, ss.to, ss.authed = "", nil, ""
	return true
}

func (ss *fakeSession) auth(arg string) {
	if len(ss.s.authMechs) == 0 {
		ss.write("503 5.5.1 AUTH not supported")
		return
	}
	if ss.s.delays["auth"] > 0 || ss.s.replies["auth"] != "" {
		if ss.say("auth", "") {
			return
		}
	}
	mech, initial, _ := strings.Cut(arg, " ")
	var user, pass string
	switch strings.ToUpper(mech) {
	case "PLAIN":
		resp := initial
		if resp == "" {
			ss.write("334 ")
			l, err := ss.r.ReadString('\n')
			if err != nil {
				return
			}
			resp = strings.TrimSpace(l)
		}
		raw, err := base64.StdEncoding.DecodeString(resp)
		if err != nil {
			ss.write("501 5.5.2 cannot decode")
			return
		}
		parts := strings.Split(string(raw), "\x00")
		if len(parts) != 3 {
			ss.write("501 5.5.2 malformed")
			return
		}
		user, pass = parts[1], parts[2]
	case "LOGIN":
		ss.write("334 VXNlcm5hbWU6") // "Username:"
		u, err := ss.r.ReadString('\n')
		if err != nil {
			return
		}
		ss.write("334 UGFzc3dvcmQ6") // "Password:"
		p, err := ss.r.ReadString('\n')
		if err != nil {
			return
		}
		ub, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(u))
		pb, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(p))
		user, pass = string(ub), string(pb)
	default:
		ss.write("504 5.5.4 mechanism not supported")
		return
	}
	if user == ss.s.authUser && pass == ss.s.authPass {
		ss.authed = user
		ss.write("235 2.7.0 Authentication successful")
		return
	}
	ss.write("535 5.7.8 Authentication credentials invalid")
}

func (ss *fakeSession) mail(arg string) {
	if ss.s.delays["mail"] > 0 || ss.s.replies["mail"] != "" {
		if ss.say("mail", "") {
			return
		}
	}
	ss.from = extractAddr(arg)
	ss.write("250 2.1.0 OK")
}

func (ss *fakeSession) rcpt(arg string) {
	addr := strings.ToLower(extractAddr(arg))
	if line, ok := ss.s.rcptReplies[addr]; ok {
		ss.write(line)
		return
	}
	if ss.say("rcpt", "") {
		return
	}
	ss.to = append(ss.to, addr)
	ss.write("250 2.1.5 OK")
}

func (ss *fakeSession) data() {
	if ss.say("data", "") {
		return
	}
	ss.write("354 end data with <CR><LF>.<CR><LF>")
	var b strings.Builder
	for {
		l, err := ss.r.ReadString('\n')
		if err != nil {
			return
		}
		if strings.TrimRight(l, "\r\n") == "." {
			break
		}
		b.WriteString(strings.TrimPrefix(l, ".")) // Dot-Stuffing rückgängig machen
	}
	if ss.say("dot", "250 2.0.0 OK queued") && !strings.HasPrefix(ss.s.replies["dot"], "250") {
		return
	}
	ss.s.mu.Lock()
	ss.s.mails = append(ss.s.mails, fakeMail{From: ss.from, To: ss.to, Data: b.String(), AuthUser: ss.authed, TLS: ss.tls})
	ss.s.mu.Unlock()
	ss.from, ss.to = "", nil
}

// extractAddr liest die Adresse aus "FROM:<a@b.c> ..." bzw. "TO:<a@b.c>".
func extractAddr(arg string) string {
	i, j := strings.IndexByte(arg, '<'), strings.IndexByte(arg, '>')
	if i < 0 || j < i {
		return ""
	}
	return arg[i+1 : j]
}
