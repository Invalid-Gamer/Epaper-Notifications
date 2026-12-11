package test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"epaper-notifications/internal/channel"
	"epaper-notifications/internal/channel/email"
	"epaper-notifications/internal/config"
	"epaper-notifications/internal/domain"
)

// chStub ist ein Channel für Tests: Er merkt sich Nachrichten und kann Fehler liefern.
type chStub struct {
	name string
	err  error

	mu   sync.Mutex
	sent []channel.Message
}

func (c *chStub) Name() string { return c.name }
func (c *chStub) Send(_ context.Context, msg channel.Message) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = append(c.sent, msg)
	return c.err
}

// chStubFactory erzeugt eine Factory, die einen chStub mit dem Namen der Konfigurationsdatei liefert.
func chStubFactory(created *[]*chStub) channel.Factory {
	return func(cc config.ChannelConfig, _ *slog.Logger) (channel.Channel, error) {
		s := &chStub{name: cc.Name}
		*created = append(*created, s)
		return s, nil
	}
}

// chConfigs legt die Dateien (Name -> YAML) in einem Temp-Verzeichnis an und lädt sie wie der Service.
func chConfigs(t *testing.T, files map[string]string) []config.ChannelConfig {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfgs, err := config.LoadChannelConfigs(dir, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	return cfgs
}

func chProblems(t *testing.T, err error) []string {
	t.Helper()
	var ce *config.Error
	if !errors.As(err, &ce) {
		t.Fatalf("expected *config.Error, got %T: %v", err, err)
	}
	return ce.Problems
}

func TestChannelRegistryBasics(t *testing.T) {
	reg := channel.NewRegistry()
	b, a := &chStub{name: "beta"}, &chStub{name: "alpha"}
	for _, c := range []channel.Channel{b, a} {
		if err := reg.Register(c); err != nil {
			t.Fatal(err)
		}
	}
	if got := reg.Names(); !reflect.DeepEqual(got, []string{"alpha", "beta"}) {
		t.Errorf("Names = %v (must be sorted)", got)
	}
	if got, ok := reg.Get("alpha"); !ok || got != channel.Channel(a) {
		t.Error("Get(alpha) failed")
	}
	if _, ok := reg.Get("nope"); ok {
		t.Error("Get(nope) must be false")
	}
	if err := reg.Register(&chStub{name: "alpha"}); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Errorf("duplicate registration: %v", err)
	}
	if err := reg.Register(&chStub{name: ""}); err == nil {
		t.Error("empty name must be rejected")
	}
}

func TestChannelRegistrySend(t *testing.T) {
	reg := channel.NewRegistry()
	ok := &chStub{name: "ok"}
	failing := &chStub{name: "failing", err: domain.NewTemporaryError("boom", "down", nil)}
	_ = reg.Register(ok)
	_ = reg.Register(failing)

	msg := channel.Message{Recipients: []string{"a@b.de"}, Subject: "s", Body: "b", Format: domain.FormatText}
	if err := reg.Send(context.Background(), "ok", msg); err != nil {
		t.Fatal(err)
	}
	if len(ok.sent) != 1 || ok.sent[0].Subject != "s" {
		t.Errorf("message not delivered to the channel: %+v", ok.sent)
	}

	// Fehler des Channels kommen unverändert durch (Klassifizierung bleibt erhalten).
	err := reg.Send(context.Background(), "failing", msg)
	if !domain.IsTemporary(err) {
		t.Errorf("channel error lost its classification: %v", err)
	}

	// Unbekannter Channel: permanent, mit sprechendem Code und errors.Is-fähig.
	err = reg.Send(context.Background(), "discord", msg)
	var se *domain.SendError
	if !errors.As(err, &se) || se.Code != "unknown_channel" || se.Temporary {
		t.Fatalf("unknown channel: %v", err)
	}
	if !errors.Is(err, channel.ErrUnknownChannel) || domain.IsTemporary(err) {
		t.Errorf("unknown channel must be a permanent ErrUnknownChannel: %v", err)
	}
}

func TestChannelBuildCreatesOneChannelPerFile(t *testing.T) {
	var created []*chStub
	f := chStubFactory(&created)
	cfgs := chConfigs(t, map[string]string{"alpha.yaml": "a: 1\n", "beta.yml": "a: 1\n", "_off.yaml": "a: 1\n"})

	reg, err := channel.Build(cfgs, map[string]channel.Factory{"alpha": f, "beta": f}, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if got := reg.Names(); !reflect.DeepEqual(got, []string{"alpha", "beta"}) {
		t.Errorf("Names = %v", got)
	}
	if len(created) != 2 {
		t.Errorf("factory calls: %d", len(created))
	}
}

func TestChannelBuildFileWithoutImplementationFailsStart(t *testing.T) {
	var created []*chStub
	cfgs := chConfigs(t, map[string]string{"discord.yaml": "webhook: x\n"})

	_, err := channel.Build(cfgs, map[string]channel.Factory{"email": chStubFactory(&created), "ntfy": chStubFactory(&created)}, slog.Default())
	ps := chProblems(t, err)
	if len(ps) != 1 {
		t.Fatalf("problems: %q", ps)
	}
	for _, want := range []string{"discord.yaml", `no implementation for channel "discord"`, "implemented: email, ntfy", "_discord.yaml"} {
		if !strings.Contains(ps[0], want) {
			t.Errorf("problem %q lacks %q", ps[0], want)
		}
	}
}

func TestChannelBuildCollectsAllProblems(t *testing.T) {
	cfgs := chConfigs(t, map[string]string{
		"a.yaml": "x: 1\n",
		"b.yaml": "x: 1\n",
		"c.yaml": "x: 1\n",
		"d.yaml": "x: 1\n",
	})
	factories := map[string]channel.Factory{
		// Mehrere Probleme aus einer Konfiguration werden alle übernommen.
		"a": func(cc config.ChannelConfig, _ *slog.Logger) (channel.Channel, error) {
			return nil, &config.Error{Problems: []string{cc.Path + ": first", cc.Path + ": second"}}
		},
		// Ein gewöhnlicher Fehler bekommt den Dateipfad vorangestellt.
		"b": func(config.ChannelConfig, *slog.Logger) (channel.Channel, error) {
			return nil, fmt.Errorf("kaputt")
		},
		// Ein Channel, der unter falschem Namen antwortet.
		"c": func(config.ChannelConfig, *slog.Logger) (channel.Channel, error) {
			return &chStub{name: "other"}, nil
		},
		// d hat keine Factory.
	}
	_, err := channel.Build(cfgs, factories, slog.Default())
	ps := chProblems(t, err)
	if len(ps) != 5 {
		t.Fatalf("expected 5 problems, got %d: %q", len(ps), ps)
	}
	for _, want := range []string{"a.yaml: first", "a.yaml: second", "b.yaml: kaputt", `factory returned channel "other", expected "c"`, `no implementation for channel "d"`} {
		if !emailHas(ps, want) {
			t.Errorf("missing %q in %q", want, ps)
		}
	}
}

// Zusammenspiel mit dem echten E-Mail-Channel: Konfiguration -> Registry -> Versand.
func TestChannelBuildWithEmailChannel(t *testing.T) {
	srv := newFakeSMTP(t)
	cfgs := chConfigs(t, map[string]string{"email.yaml": emailAccountYAML(srv.Host, srv.Port, "tls: none", "timeout: 2s")})

	reg, err := channel.Build(cfgs, map[string]channel.Factory{email.Name: email.New}, emailLogger)
	if err != nil {
		t.Fatal(err)
	}
	err = reg.Send(context.Background(), "email", channel.Message{
		Recipients: []string{"user@example.com"}, Subject: "Hi", Body: "Hallo", Format: domain.FormatText,
	})
	if err != nil {
		t.Fatal(err)
	}
	if mails := srv.Mails(); len(mails) != 1 || mails[0].To[0] != "user@example.com" {
		t.Errorf("mails: %+v", mails)
	}
}

func TestChannelBuildInvalidEmailConfigFailsWithAllProblems(t *testing.T) {
	cfgs := chConfigs(t, map[string]string{"email.yaml": "accounts:\n  main:\n    tls: ssl\n"})
	_, err := channel.Build(cfgs, map[string]channel.Factory{email.Name: email.New}, emailLogger)
	ps := chProblems(t, err)
	for _, want := range []string{"host: is required", `"ssl" is not allowed`, "from: is required"} {
		if !emailHas(ps, want) {
			t.Errorf("missing %q in %q", want, ps)
		}
	}
}
