# Channels

Ein **Channel** ist ein Weg, eine Benachrichtigung zuzustellen. Aktuell gibt es `email` (SMTP). Discord-Webhooks, ntfy usw. kommen später und werden auf dieselbe Weise angebunden.

Jeder Channel besteht aus:

- einer **Konfigurationsdatei** in diesem Ordner. Der Dateiname ist der Channel-Name (`email.yaml` ist der Channel `email`).
- einer **Implementierung** in `internal/channel/<name>/`.

Templates wählen den Channel im Header (`channel: email`). Beim Start wird geprüft, dass jede Datei hier eine Implementierung hat und jedes Template einen vorhandenen Channel verwendet. Dateien, die mit `_` beginnen, werden ignoriert (`_discord.yaml` schaltet einen Channel ab).

In den Werten gilt `${VAR}` (Wert aus der `.env`, Fehler wenn nicht gesetzt) und `${VAR:-default}`. Passwörter gehören in die `.env`, nie direkt in die YAML-Datei.

---

## E-Mail (`email.yaml`)

```yaml
default_account: main

accounts:
  main:
    host: ${SMTP_HOST}
    port: ${SMTP_PORT:-587}
    tls: ${SMTP_TLS:-starttls}
    auth: ${SMTP_AUTH:-auto}
    username: ${SMTP_USER:-}
    password: ${SMTP_PASSWORD:-}
    from: ${SMTP_FROM:-DoorSign <noreply@example.com>}
    timeout: 10s
    skip_tls_verify: ${SMTP_SKIP_TLS_VERIFY:-false}
```

### Optionen pro Account

| Option | Pflicht | Default | Bedeutung |
|---|---|---|---|
| `host` | ja | | Hostname oder IP des SMTP-Servers, ohne Schema und ohne Port |
| `port` | nein | je nach `tls` | `starttls` 587, `tls` 465, `none` 25 |
| `tls` | nein | `starttls` | Verschlüsselung, siehe unten |
| `auth` | nein | `auto` | `auto`, `plain` oder `login` |
| `username`, `password` | nein | | Zugangsdaten. Immer beide oder keins von beiden. |
| `from` | ja | | Absender, z. B. `"DoorSign <noreply@example.com>"`. Ein Template kann ihn mit `from:` überschreiben. |
| `timeout` | nein | `10s` | Verbindungsaufbau und jeder einzelne SMTP-Schritt (1 s bis 5 min) |
| `skip_tls_verify` | nein | `false` | Zertifikat nicht prüfen. **Nur für Testserver.** |
| `helo_name` | nein | Hostname | Name im EHLO, falls der Server den Container-Hostnamen ablehnt |

Bei mehr als einem Account ist `default_account` Pflicht. Der Account wird später im Request mit `"account": "name"` gewählt, ohne Angabe gilt der Default.

### Verschlüsselung (`tls`)

| Wert | Verhalten | Typischer Port |
|---|---|---|
| `starttls` | Verbindet unverschlüsselt und schaltet per STARTTLS auf TLS um. **Ist TLS nicht möglich, wird nichts gesendet.** Es gibt kein stilles Zurückfallen auf Klartext. | 587 |
| `tls` | TLS von der ersten Sekunde an (implizit) | 465 |
| `none` | Keine Verschlüsselung. Nur in einem vertrauenswürdigen Netz. | 25 |

### Anmeldung (`auth`)

| Wert | Verhalten |
|---|---|
| `auto` | Das stärkste vom Server angebotene Verfahren. Nur bei verschlüsselter Verbindung. |
| `plain` | `AUTH PLAIN` |
| `login` | `AUTH LOGIN` |

**Anmeldung ohne Verschlüsselung** (`tls: none` mit Benutzername) wird bewusst nicht erraten: Das Passwort ginge im Klartext über das Netz. Wer das für einen Testserver will, muss `auth: plain` oder `auth: login` ausdrücklich setzen. Der Service startet sonst nicht und erklärt das. Mit der Einstellung startet er und warnt im Log.

### Typische Konfigurationen

```env
# Produktiv: Port 587 mit STARTTLS (Standard)
SMTP_HOST=smtp.example.com
SMTP_USER=notifier@example.com
SMTP_PASSWORD=...

# Produktiv: Port 465 mit implizitem TLS
SMTP_HOST=smtp.example.com
SMTP_TLS=tls
SMTP_USER=notifier@example.com
SMTP_PASSWORD=...

# Testserver ohne Verschlüsselung, mit Anmeldung
SMTP_HOST=192.168.1.20
SMTP_TLS=none
SMTP_AUTH=plain
SMTP_USER=test
SMTP_PASSWORD=test

# Testserver ohne Verschlüsselung und ohne Anmeldung
SMTP_HOST=192.168.1.20
SMTP_TLS=none

# Testserver mit selbstsigniertem Zertifikat
SMTP_HOST=mail.intern
SMTP_SKIP_TLS_VERIFY=true
```

### Verbindung testen

Schickt eine Testmail über die echte Konfiguration, ohne die API zu starten:

```bash
make mail-test TO=du@example.com
# oder direkt:
epaper-notifications channels test email --to du@example.com [--account main] [--format html]
# im Container:
docker compose run --rm epaper-notifications channels test email --to du@example.com
```

Bei einem Fehler zeigt das Werkzeug Fehlercode, ob ein erneuter Versuch sinnvoll wäre, und die technische Ursache (nie Passwörter).

### Verhalten beim Versand

- **Eine Mail an alle Empfänger** (eine SMTP-Transaktion). Lehnt der Server eine einzige Adresse ab, scheitert die ganze Nachricht. Ob mehrere Empfänger pro Auftrag gesplittet werden, wird mit der API (Phase 5) festgelegt.
- Jeder Versand baut eine eigene Verbindung auf. Es gibt kein Connection-Pooling, dafür keine Zustandsprobleme bei parallelen Sendungen.
- Die Mail trägt `Auto-Submitted: auto-generated` (verhindert Abwesenheitsantworten und Schleifen), eine `Message-ID` mit der Domain des Absenders und, wenn bekannt, `X-Notification-ID` zum Nachverfolgen.
- `Reply-To` wird gesetzt, wenn der Request ihn mitgibt.
- Ein Abbruch (Shutdown, Gesamt-Timeout) beendet den Versand sofort.

### Fehlercodes und Wiederholung

Jeder Fehler ist ein `SendError` mit Code und der Angabe, ob ein erneuter Versuch sinnvoll ist. Der Dispatcher (Phase 4) wiederholt nur **temporäre** Fehler. Nicht eindeutig einzuordnende Fehler gelten als **permanent**, damit keine Mail durch blindes Wiederholen doppelt ankommt.

| Code | Art | Bedeutung und Abhilfe |
|---|---|---|
| `connection_failed` | temporär | Server nicht erreichbar, DNS-Fehler oder Verbindung abgebrochen |
| `timeout` | temporär | Server antwortet nicht rechtzeitig (`timeout` erhöhen?) |
| `canceled` | temporär | Versand wurde abgebrochen (z. B. beim Herunterfahren) |
| `smtp_service_unavailable` | temporär | Server meldet 421, Dienst gerade nicht verfügbar |
| `smtp_recipient_deferred` | temporär | Empfänger vorübergehend abgelehnt (Greylisting, volles Postfach) |
| `smtp_sender_deferred` | temporär | Absender vorübergehend abgelehnt (z. B. Rate-Limit) |
| `smtp_message_deferred` | temporär | Server nimmt die Nachricht gerade nicht an |
| `smtp_auth_temporary` | temporär | Anmeldung momentan nicht möglich (454) |
| `smtp_temporary` | temporär | Sonstige 4xx-Antwort |
| `tls_certificate_invalid` | permanent | Zertifikat nicht vertrauenswürdig oder falscher Hostname. Für Testserver: `skip_tls_verify`. |
| `tls_handshake_failed` | permanent | Server spricht auf diesem Port kein TLS. `tls` und `port` prüfen. |
| `tls_not_supported` | permanent | `starttls` verlangt, Server bietet es nicht an |
| `smtp_auth_failed` | permanent | Benutzername oder Passwort falsch (535) |
| `smtp_auth_required` | permanent | Server verlangt Anmeldung (530), Zugangsdaten fehlen |
| `smtp_auth_not_supported` | permanent | Server bietet kein passendes Login-Verfahren an |
| `smtp_sender_rejected` | permanent | Server akzeptiert den Absender nicht (z. B. gehört nicht zum Konto) |
| `smtp_recipient_rejected` | permanent | Empfängeradresse existiert nicht oder ist abgelehnt (550, 553) |
| `smtp_message_rejected` | permanent | Nachricht abgelehnt (zu groß, als Spam eingestuft) |
| `smtp_rejected` | permanent | Sonstige 5xx-Antwort |
| `invalid_recipient`, `invalid_sender`, `invalid_reply_to`, `no_recipients` | permanent | Ungültige oder fehlende Adressen, noch vor dem Verbinden erkannt |
| `invalid_message` | permanent | Die Nachricht konnte nicht aufgebaut werden (Absender oder Empfänger fehlen) |
| `unknown_account` | permanent | Der angegebene Account existiert nicht |
| `unsupported_format` | permanent | Format weder `html` noch `text` |
| `send_failed` | permanent | Nicht eingeordneter Fehler, Details im Log |
| `unknown_channel` | permanent | Der Channel ist nicht konfiguriert |

Die Meldung zu einem Fehler nennt bei SMTP-Antworten den Statuscode, enthält aber nie Zugangsdaten.

### Sicherheit

- Kein stilles Downgrade: `starttls` sendet nie im Klartext, auch nicht mit `skip_tls_verify`.
- `skip_tls_verify: true` und Klartext-Anmeldung erzeugen beim Start eine Warnung im Log.
- Passwörter erscheinen weder in Logs noch in Fehlermeldungen noch in der Ausgabe von `channels test`.
- TLS 1.2 ist das Minimum.

---

## Einen neuen Channel hinzufügen

Beispiel: ein `ntfy`-Channel.

**1. Konfiguration** `config/channels/ntfy.yaml`:

```yaml
server: ${NTFY_SERVER:-https://ntfy.sh}
token: ${NTFY_TOKEN:-}
```

**2. Implementierung** `internal/channel/ntfy/ntfy.go`:

```go
package ntfy

const Name = "ntfy"

type Channel struct{ server, token string }

func New(cc config.ChannelConfig, logger *slog.Logger) (channel.Channel, error) {
	var raw struct {
		Server string `yaml:"server"`
		Token  string `yaml:"token"`
	}
	if err := cc.Decode(&raw); err != nil { // streng: unbekannte Felder sind ein Fehler
		return nil, &config.Error{Problems: []string{err.Error()}}
	}
	return &Channel{server: raw.Server, token: raw.Token}, nil
}

func (c *Channel) Name() string { return Name }

func (c *Channel) Send(ctx context.Context, msg channel.Message) error {
	// msg.Recipients sind hier die ntfy-Topics, msg.Subject der Titel, msg.Body der Text.
	// Fehler als *domain.SendError zurückgeben:
	//   domain.NewTemporaryError(code, message, cause)  // Retry sinnvoll (Netzwerk, 5xx)
	//   domain.NewPermanentError(code, message, cause)  // Retry sinnlos (401, 404, ungültige Eingabe)
	return nil
}
```

**3. Eintragen** in `cmd/epaper-notifications/channels.go`:

```go
func defaultFactories() map[string]channel.Factory {
	return map[string]channel.Factory{
		email.Name: email.New,
		ntfy.Name:  ntfy.New, // neu
	}
}
```

**4. Templates** verwenden den Channel mit `channel: ntfy` im Header.

Regeln für Implementierungen:

- `Send` muss nebenläufig aufrufbar sein und `ctx` beachten.
- Fehler immer als `*domain.SendError` klassifizieren (temporär oder permanent). Meldungen dürfen in der API erscheinen und keine Zugangsdaten enthalten, die technische Ursache gehört in `Cause`.
- Die Konfiguration in `New` vollständig prüfen und **alle** Probleme als `*config.Error` zurückgeben, damit der Start mit einer klaren Meldung abbricht.
