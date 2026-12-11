package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"epaper-notificaitons/internal/channel"
	"epaper-notificaitons/internal/channel/email"
	"epaper-notificaitons/internal/config"
	"epaper-notificaitons/internal/domain"
)

// defaultFactories sind alle verfügbaren Channel-Implementierungen. Ein neuer
// Channel (Discord, ntfy, ...) wird hier mit einer Zeile eingetragen. Der Schlüssel
// ist der Name der Konfigurationsdatei (config/channels/<name>.yaml).
func defaultFactories() map[string]channel.Factory {
	return map[string]channel.Factory{
		email.Name: email.New,
	}
}

const channelsUsage = `Usage:
  epaper-notifications channels test <channel> --to <empfänger> [Optionen]
      Schickt eine Testnachricht über einen konfigurierten Channel, mit der echten
      Konfiguration aus config/channels/ und der .env. So lässt sich ein Mailserver
      prüfen, ohne die API zu starten.

      epaper-notifications channels test email --to ich@example.com

  Optionen:
      --to <adresse>      Empfänger (Pflicht, mehrfach oder kommagetrennt möglich)
      --account <name>    Account des Channels (Default: default_account)
      --format text|html  Format der Testnachricht (Default: text)
      --timeout <dauer>   Gesamtdauer, Default 30s

Das Channel-Verzeichnis kommt aus CHANNELS_DIR (Default ./config/channels).
`

// channelsCommand implementiert "channels test". Exit-Codes: 0 = ok, 1 = Versand
// fehlgeschlagen oder Konfiguration ungültig, 2 = falsche Benutzung.
func channelsCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "test" {
		fmt.Fprint(stderr, channelsUsage)
		return 2
	}

	fs := flag.NewFlagSet("channels test", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		to      stringList
		account = fs.String("account", "", "")
		format  = fs.String("format", "text", "")
		timeout = fs.Duration("timeout", 30*time.Second, "")
	)
	fs.Var(&to, "to", "")
	fs.Usage = func() { fmt.Fprint(stderr, channelsUsage) }

	// Der Channel-Name steht vor den Optionen: channels test email --to ...
	rest := args[1:]
	if len(rest) == 0 || strings.HasPrefix(rest[0], "-") {
		fs.Usage()
		return 2
	}
	channelName := rest[0]
	if err := fs.Parse(rest[1:]); err != nil {
		return 2
	}
	if len(to) == 0 || fs.NArg() != 0 {
		fs.Usage()
		return 2
	}
	msgFormat := domain.Format(*format)
	if !msgFormat.Valid() {
		fmt.Fprintf(stderr, "epaper-notifications: --format must be text or html, got %q\n", *format)
		return 2
	}

	envFile := os.Getenv("ENV_FILE")
	if envFile == "" {
		envFile = ".env"
	}
	if _, err := config.LoadDotEnv(envFile); err != nil {
		fmt.Fprintln(stderr, "epaper-notifications:", err)
		return 1
	}
	dir := os.Getenv("CHANNELS_DIR")
	if dir == "" {
		dir = "./config/channels"
	}
	cfgs, err := config.LoadChannelConfigs(dir, os.LookupEnv)
	if err != nil {
		fmt.Fprintln(stderr, "epaper-notifications:", err)
		return 1
	}
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	reg, err := channel.Build(cfgs, defaultFactories(), logger)
	if err != nil {
		fmt.Fprintln(stderr, "epaper-notifications:", err)
		return 1
	}
	if _, ok := reg.Get(channelName); !ok {
		fmt.Fprintf(stderr, "epaper-notifications: channel %q is not configured (configured: %s)\n", channelName, strings.Join(reg.Names(), ", "))
		return 1
	}

	body := fmt.Sprintf("Das ist eine Testnachricht von Epaper-Notifications.\n\nChannel: %s\nZeitpunkt: %s\n\nWenn du diese Nachricht liest, funktioniert der Versand.\n",
		channelName, time.Now().Format(time.RFC1123))
	if msgFormat == domain.FormatHTML {
		body = "<p>Das ist eine <strong>Testnachricht</strong> von Epaper-Notifications.</p><p>Channel: " + channelName +
			"<br>Zeitpunkt: " + time.Now().Format(time.RFC1123) + "</p><p>Wenn du diese Nachricht liest, funktioniert der Versand.</p>"
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	start := time.Now()
	err = reg.Send(ctx, channelName, channel.Message{
		Account:    *account,
		Recipients: to,
		Subject:    "Test von Epaper-Notifications",
		Body:       body,
		Format:     msgFormat,
		Meta:       map[string]string{"notification_id": "cli-test"},
	})
	if err != nil {
		printSendError(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "OK: Der Server hat die Testnachricht an %s angenommen (%s, %s).\n",
		strings.Join(to, ", "), channelName, time.Since(start).Round(time.Millisecond))
	fmt.Fprintln(stdout, "Hinweis: \"angenommen\" heißt nicht \"zugestellt\". Prüfe das Postfach (auch den Spam-Ordner).")
	return 0
}

// printSendError zeigt die Klassifizierung und die technische Ursache. Letztere ist
// für den Betreiber gedacht und enthält keine Zugangsdaten.
func printSendError(w io.Writer, err error) {
	var se *domain.SendError
	if !errors.As(err, &se) {
		fmt.Fprintln(w, "epaper-notifications: send failed:", err)
		return
	}
	kind := "permanent (ein erneuter Versuch hilft nicht)"
	if se.Temporary {
		kind = "temporär (ein erneuter Versuch kann klappen)"
	}
	fmt.Fprintf(w, "FEHLER: %s\n  Code:    %s\n  Art:     %s\n", se.Message, se.Code, kind)
	if se.Cause != nil {
		fmt.Fprintf(w, "  Ursache: %v\n", se.Cause)
	}
}

// stringList sammelt --to mehrfach und kommagetrennt.
type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error {
	for _, part := range strings.Split(v, ",") {
		if part = strings.TrimSpace(part); part != "" {
			*s = append(*s, part)
		}
	}
	return nil
}
