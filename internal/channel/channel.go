// Package channel definiert die Schnittstelle für Benachrichtigungs-Kanäle
// (E-Mail, später Discord-Webhooks, ntfy, ...) und verwaltet sie.
//
// Einen neuen Channel anzubinden heißt:
//
//  1. Eine Datei config/channels/<name>.yaml anlegen.
//  2. Das Interface Channel implementieren und eine Factory bereitstellen.
//  3. Die Factory in cmd/epaper-notifications/channels.go (defaultFactories) eintragen.
//
// Mehr ist nicht nötig. Templates referenzieren den Channel über den Namen
// im Header (channel: <name>), siehe config/channels/CHANNELS.md.
package channel

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"epaper-notifications/internal/config"
	"epaper-notifications/internal/domain"
)

// Message ist eine fertig gerenderte Nachricht, die ein Channel verschickt.
type Message struct {
	// Account wählt einen benannten Account des Channels (z. B. mehrere
	// SMTP-Zugänge). Leer bedeutet: der Default-Account.
	Account string

	// Recipients sind die Empfänger. Was eine Adresse ist, bestimmt der Channel
	// (E-Mail-Adressen, Discord-Kanal, ntfy-Topic, ...).
	Recipients []string

	ReplyTo string // optional
	From    string // optional: überschreibt den Absender des Accounts (aus dem Template)
	Subject string
	Body    string
	Format  domain.Format

	// Meta trägt Zusatzinformationen, z. B. "notification_id" für die Nachverfolgung.
	Meta map[string]string
}

// Channel verschickt Nachrichten über einen Kanal.
//
// Send muss nebenläufig aufrufbar sein. Fehler sind *domain.SendError und
// sagen, ob ein erneuter Versuch sinnvoll ist (Temporary). Ein Channel darf
// Zugangsdaten nie in Fehlermeldungen oder Logs ausgeben.
type Channel interface {
	Name() string
	Send(ctx context.Context, msg Message) error
}

// Factory erzeugt einen Channel aus seiner Konfigurationsdatei. Sie soll die
// Konfiguration vollständig prüfen und bei Fehlern einen *config.Error mit allen
// Problemen zurückgeben, damit der Start mit einer klaren Meldung abbricht.
type Factory func(cfg config.ChannelConfig, logger *slog.Logger) (Channel, error)

// ErrUnknownChannel wird gemeldet, wenn ein Channel nicht konfiguriert ist.
var ErrUnknownChannel = errors.New("unknown channel")

// Registry hält alle konfigurierten Channels. Nach dem Aufbau ist sie
// unveränderlich und damit nebenläufig nutzbar.
type Registry struct {
	channels map[string]Channel
}

// NewRegistry erzeugt eine leere Registry.
func NewRegistry() *Registry { return &Registry{channels: make(map[string]Channel)} }

// Register fügt einen Channel hinzu. Doppelte Namen sind ein Fehler.
func (r *Registry) Register(c Channel) error {
	name := c.Name()
	if name == "" {
		return errors.New("channel has an empty name")
	}
	if _, exists := r.channels[name]; exists {
		return fmt.Errorf("channel %q is registered twice", name)
	}
	r.channels[name] = c
	return nil
}

// Get liefert den Channel mit dem Namen.
func (r *Registry) Get(name string) (Channel, bool) {
	c, ok := r.channels[name]
	return c, ok
}

// Names liefert die sortierten Namen aller Channels.
func (r *Registry) Names() []string {
	names := make([]string, 0, len(r.channels))
	for n := range r.channels {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Send schickt msg über den Channel name. Ein unbekannter Channel ist ein
// permanenter Fehler (ein Retry würde nichts ändern).
func (r *Registry) Send(ctx context.Context, name string, msg Message) error {
	c, ok := r.channels[name]
	if !ok {
		return domain.NewPermanentError("unknown_channel",
			fmt.Sprintf("channel %q is not configured", name),
			fmt.Errorf("%w: %q", ErrUnknownChannel, name))
	}
	return c.Send(ctx, msg)
}

// Build erzeugt aus den geladenen Channel-Konfigurationen die Registry.
//
// Jede Datei config/channels/<name>.yaml braucht eine Factory gleichen Namens.
// Fehlt sie, schlägt der Start fehl. Das fängt zum Beispiel eine discord.yaml
// ab, deren Implementierung noch nicht existiert. Alle Probleme werden gesammelt.
func Build(cfgs []config.ChannelConfig, factories map[string]Factory, logger *slog.Logger) (*Registry, error) {
	reg := NewRegistry()
	var problems []string

	known := make([]string, 0, len(factories))
	for n := range factories {
		known = append(known, n)
	}
	sort.Strings(known)

	for _, cfg := range cfgs {
		factory, ok := factories[cfg.Name]
		if !ok {
			problems = append(problems, fmt.Sprintf(
				"%s: there is no implementation for channel %q (implemented: %s). Rename the file to _%s.yaml to disable it",
				cfg.Path, cfg.Name, strings.Join(known, ", "), cfg.Name))
			continue
		}
		c, err := factory(cfg, logger)
		if err != nil {
			var ce *config.Error
			if errors.As(err, &ce) {
				problems = append(problems, ce.Problems...)
			} else {
				problems = append(problems, fmt.Sprintf("%s: %v", cfg.Path, err))
			}
			continue
		}
		if c.Name() != cfg.Name {
			problems = append(problems, fmt.Sprintf("%s: factory returned channel %q, expected %q", cfg.Path, c.Name(), cfg.Name))
			continue
		}
		if err := reg.Register(c); err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", cfg.Path, err))
		}
	}

	if len(problems) > 0 {
		return nil, &config.Error{Problems: problems}
	}
	return reg, nil
}
