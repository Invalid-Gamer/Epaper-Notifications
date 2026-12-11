# Fortschritt: Epaper-Notifications

Diese Seite wird nach jeder Phase aktualisiert. Sie beantwortet drei Fragen: **Was ist das Ziel? Was ist schon erreicht? Was kommt als Nächstes?**

**Stand:** 11.12.2026, Phase 3 abgeschlossen

---

## 1. Aktueller Stand

### Ziel des Projekts

Ein Notification-Microservice in Go, der in einem eigenen Docker-Container als Teil eines größeren Netzwerks läuft:

- Andere Services senden Aufträge per **REST-API** (PSK-geschützt).
- Inhalte kommen aus **Templates** (HTML oder Text), eine Datei pro Template.
- Versand über **Channels**. Zuerst E-Mail via SMTP, später Discord-Webhooks, ntfy usw. Neue Channels sollen ohne Umbau anschließbar sein.
- Versand ist **asynchron** mit Retries. Der Status ist abfragbar.
- E-Mail-Adressen lassen sich **bestätigen** (eigener Public-Port, `/confirm/{token}`).
- Alles Wichtige ist über `.env` bzw. `config/channels/*.yaml` konfigurierbar, mit ausführlichem Error-Handling.

### Erreicht

| Bereich | Stand |
|---|---|
| Projektgerüst, Docker, Compose, Makefile | fertig |
| Graceful Shutdown, `/healthz`, `/readyz`, Docker-Healthcheck | fertig |
| `.env`-Konfiguration mit gesammelter Validierung | fertig |
| Channel-Konfiguration (`config/channels/*.yaml` mit `${ENV}`-Expansion) | fertig |
| Domain-Typen (Notification, Status-Übergänge, `SendError` temporär/permanent) | fertig |
| Persistenz-Interfaces + In-Memory-Implementierung | fertig |
| Template-Engine (Laden, Validieren, Rendern, HTML/Text) | fertig (Phase 2) |
| Fünf mitgelieferte Templates (Passwort, E-Mail bestätigen, 2FA, Alert, Support) | fertig (Phase 2) |
| CLI `templates check` / `templates render` zum Prüfen und Vorschauen | fertig (Phase 2) |
| **Channel-Interface und Registry** (`internal/channel`, Start bricht bei Channel-Datei ohne Implementierung ab) | **fertig (Phase 3)** |
| **E-Mail-Channel** (go-mail, TLS-Modi, Anmeldeverfahren, mehrere Accounts) | **fertig (Phase 3)** |
| **Fehlerklassifizierung** SMTP und Netzwerk auf `SendError` temporär/permanent (27 Codes) | **fertig (Phase 3)** |
| **CLI** `channels test` bzw. `make mail-test TO=...` zum Prüfen des Mailservers | **fertig (Phase 3)** |
| Dispatcher (Queue, Worker, Retries) | offen, Phase 4 |
| REST-API (`/v1/...`, PSK-Auth) | offen, Phase 5 |
| Bestätigung (`/confirm/{token}`, Public-Port) | offen, Phase 6 |
| Härtung, Integrationstests, vollständige Doku | offen, Phase 7 |

### Nächste Schritte (Phase 4: Dispatcher)

1. Dispatcher in `internal/dispatcher`: nimmt Aufträge an, rendert das Template und übergibt die Nachricht über die Channel-Registry (`channel.Registry.Send`). Die Registry wird in `main.go` bisher gebaut, aber noch nicht verdrahtet (`_ = chReg`).
2. Queue (`QUEUE_SIZE`) und Worker-Pool (`WORKER_COUNT`), Status-Übergänge der `Notification` im Store.
3. Retries mit Exponential Backoff (`RETRY_MAX_ATTEMPTS`, `RETRY_BASE_DELAY`, `RETRY_MAX_DELAY`). Wiederholt werden nur **temporäre** `SendError`, alles andere gilt als endgültig fehlgeschlagen.
4. Geordnetes Herunterfahren: die Queue leerlaufen lassen (Platzhalter in `main.go`), begrenzt durch `SHUTDOWN_TIMEOUT`.
5. Aufbewahrungsfrist für den In-Memory-Store (er wächst bisher unbegrenzt).
6. Offen aus Phase 3, mit der API in Phase 5 zu entscheiden: Mehrere Empfänger pro Auftrag in einzelne Mails aufteilen oder weiter als eine Mail senden.

---

## 2. Phasenübersicht

| Phase | Inhalt | Status |
|---|---|---|
| 0 | Fundament: Modul, Docker, Compose, Makefile, Graceful Shutdown | abgeschlossen |
| 1 | Config, Domain, Repository-Interfaces mit In-Memory-Store | abgeschlossen |
| 2 | Template-Engine und Standard-Templates | abgeschlossen |
| 3 | E-Mail-Channel (go-mail, TLS-Modi, Fehlerklassifizierung) | **abgeschlossen** |
| 4 | Dispatcher (Queue, Worker-Pool, Retries mit Backoff) | als Nächstes |
| 5 | REST-API (Router, Middleware, PSK-Auth, einheitliches Fehlerformat) | offen |
| 6 | Bestätigungs-Grundgerüst (Tokens, Public-Server, Polling-Endpoint) | offen |
| 7 | Härtung (Integrationstests, Logging-Review) und README | offen |

Später, nicht Teil dieses Plans: Discord- und ntfy-Channel, Adapter für den zentralen DB-Service, Webhook-Callback bei Bestätigung, mehrere SMTP-Accounts per `account`-Feld im Request, Multipart-Mails (HTML und Text), Mehrsprachigkeit.

---

## 3. Phasenprotokoll

### Phase 0 und 1: Fundament, Config, Domain

**Ziel:** Ein startfähiger Service mit sauberer Konfiguration und den Kerntypen, auf denen alles Weitere aufsetzt.

**Ergebnis:**
- Service startet, hört auf `API_PORT`, beendet sich bei SIGTERM geordnet (`/readyz` wechselt sofort auf 503).
- Fehlerhafte Konfiguration bricht den Start ab und nennt **alle** Probleme auf einmal, ohne Secrets in der Meldung.
- Channel-YAMLs werden streng dekodiert (Tippfehler wie `hots:` fallen beim Start auf). `${VAR}`-Ersetzung läuft auf dem geparsten YAML, damit Passwörter mit `#` oder `:` nichts zerstören.
- Bestätigungs-Tokens werden nur als Hash gespeichert, das Einlösen ist atomar und einmalig.
- Nicht klassifizierte Sendefehler gelten als permanent, damit Mails nicht durch blindes Wiederholen doppelt ankommen.

### Phase 2: Template-Engine

**Ziel:** Neue Mail-Inhalte sollen sich allein durch eine neue Datei in `templates/` hinzufügen lassen, mit HTML oder Text nach Wahl, und Fehler sollen beim Start auffallen statt beim Versand.

**Ergebnis:**
- **Format:** `templates/<name>.tmpl` mit YAML-Header (`channel`, `format`, `subject`, `required`, `optional`, optional `description` und `from`) und Go-Template als Body. Anleitung: [TEMPLATES.md](../templates/TEMPLATES.md).
- **Format-Wahl:** `html` nutzt `html/template` (Auto-Escaping, `javascript:`-URLs werden entschärft), `text` nutzt `text/template`. Der Betreff ist immer Text und wird ohne Zeilenumbrüche ausgegeben (Schutz gegen Header-Injection).
- **Fail Fast beim Start**, mit allen Problemen auf einmal und Zeilennummern, die zur Datei passen:
  - Header-Fehler (fehlende Pflichtfelder, unbekannte Schlüssel, ungültiges Format oder Absender)
  - Syntaxfehler im Betreff oder Body
  - Variablen, die ein Template verwendet, aber nicht deklariert (mit Tippfehler-Vorschlag, z. B. `.usr_name` → `.user_name`)
  - HTML-Escaping-Fehler (z. B. nicht geschlossenes Attribut)
  - Template verweist auf einen Channel ohne Konfigurationsdatei
- **Pflichtvariablen:** Fehlende, `null`- oder leere Werte ergeben `MissingVarsError` mit sortierter Liste (die API macht daraus später HTTP 422). Optionale Variablen werden bei Nichtangabe zu `""`, nie zu `<no value>`.
- **Mitgeliefert:** `password_reset`, `verify_email`, `support` (HTML), `two_factor`, `alert` (Text).
- **Werkzeuge:** `make templates-check` und `make template-render T=... D='{...}'` (bzw. `epaper-notifications templates ...`).

**Prüfung:**
- 143 Tests insgesamt (davon 69 für die Template-Engine), Abdeckung von `./internal/...` 91,8 %.
- Mutations-Check: Wird das Betreff-Sanitizing, der HTML-Trockenlauf oder die Variablen-Analyse ausgebaut, schlägt jeweils mindestens ein Test fehl.
- Zusätzlicher Test erzwingt, dass jedes mitgelieferte Template Beispieldaten hat, jede Pflichtvariable einzeln geprüft wird und HTML-Templates eingesetzte Daten escapen.
- Ende-zu-Ende mit echtem Binary: Normalstart, Template mit unbekanntem Channel, kaputte Templates, leeres Verzeichnis.

### Phase 3: E-Mail-Channel

**Ziel:** Eine gerenderte Nachricht soll über einen konfigurierbaren SMTP-Server verschickt werden können. Fehler müssen so eingeordnet sein, dass der Dispatcher (Phase 4) weiß, ob ein erneuter Versuch sinnvoll ist. Weitere Channels (Discord, ntfy) sollen ohne Umbau anschließbar sein.

**Ergebnis:**
- **Channel-Schnittstelle:** `internal/channel` mit `Channel`, `Factory`, `Message` und `Registry`. Ein neuer Channel besteht aus einer Datei in `config/channels/`, einer Implementierung und einem Eintrag in `defaultFactories()` (`cmd/epaper-notifications/channels.go`). Anleitung: [CHANNELS.md](../config/channels/CHANNELS.md).
- **Fail Fast beim Start:** `channel.Build` prüft jede Channel-Datei durch ihre Implementierung und meldet alle Probleme auf einmal. Eine Datei ohne Implementierung verhindert den Start (mit Hinweis, sie per `_`-Präfix zu deaktivieren). Templates dürfen nur Channels verwenden, die konfiguriert **und** implementiert sind.
- **E-Mail-Channel** (`internal/channel/email`, `wneessen/go-mail` v0.8.2):
  - `tls`: `starttls` (Pflicht, kein Downgrade auf Klartext), `tls` (implizit) oder `none`. TLS 1.2 ist das Minimum.
  - `auth`: `auto` (nur bei verschlüsselter Verbindung), `plain` oder `login`. Zugangsdaten ohne Verschlüsselung brauchen ein ausdrückliches `plain` oder `login`, sonst startet der Service nicht. Mit der Einstellung startet er und warnt im Log.
  - Mehrere Accounts pro Channel (`default_account`, Auswahl später per `account` im Request), `Reply-To`, Absender-Override pro Template, `timeout` und `skip_tls_verify` (nur für Testserver, warnt im Log).
  - Jede Mail trägt `Auto-Submitted: auto-generated`, eine `Message-ID` mit der Domain des Absenders und, wenn bekannt, `X-Notification-ID`.
- **Fehlerklassifizierung:** SMTP-Antworten und Netzwerkfehler werden zu `domain.SendError` mit Code (z. B. `smtp_auth_failed`, `tls_certificate_invalid`, `smtp_recipient_deferred`). 4xx, Netzwerk und Timeout gelten als temporär, 5xx, Auth- und TLS-Fehler als permanent. Nicht Einordenbares ist permanent. Passwörter erscheinen nie in Fehlermeldungen. Alle Codes stehen in [CHANNELS.md](../config/channels/CHANNELS.md).
- **Werkzeug:** `make mail-test TO=du@example.com` bzw. `epaper-notifications channels test email --to ...` (optional `--account`, `--format`, `--timeout`) schickt eine Testmail über die echte Konfiguration und zeigt bei Fehlern Code, Wiederholbarkeit und technische Ursache.
- **Konfiguration:** neue Variablen `SMTP_AUTH` und `SMTP_SKIP_TLS_VERIFY` in `.env.example` und `config/channels/email.yaml`. Die Defaults zeigen jetzt auf einen echten Server (`smtp.example.com`, Port 587, `starttls`) statt auf Mailpit.

**Prüfung:**
- Fake-SMTP-Server in den Tests (STARTTLS, implizites TLS, AUTH, Fehlerantworten, Verzögerungen), damit jede Fehlerklasse ohne echten Mailserver geprüft wird.
- Eigene Tests für E-Mail-Konfiguration, Versand, Fehlerklassifizierung und Registry (`channel_test.go`, `email_config_test.go`, `email_send_test.go`) sowie Ende-zu-Ende-Tests mit dem echten Binary für `channels test` und den Start (`cli_test.go`).
- Ein Test erzwingt, dass die mitgelieferte `config/channels/email.yaml` mit den Werten aus `.env.example` gültig ist.

---

## 4. Entscheidungen

| Thema | Entscheidung | Warum |
|---|---|---|
| Versand | Asynchron (202), Worker-Pool, Retries | Aufrufer werden nicht von einem trägen Mailserver blockiert |
| Persistenz | Nur Interfaces, In-Memory-Implementierung | Der zentrale DB-Service steht noch nicht fest |
| Auth | PSK im Header `Authorization: Bearer`, benannt, Vergleich in konstanter Zeit | Logs zeigen, welcher Service anfragt |
| Ports | Interner API-Port und eigener Public-Port nur für `/confirm/{token}` | Der Reverse Proxy leitet ausschließlich den Public-Port weiter |
| Template-Format | Eine Datei, YAML-Header, `format: html \| text` | Neues Template = neue Datei |
| Template-Variablen | `required` und `optional` müssen deklariert werden, Nutzung wird statisch geprüft | Tippfehler fallen beim Start auf |
| Leere Pflichtwerte | `""` und `null` gelten als fehlend, `0` und `false` nicht | Ein leerer Name in einer Mail ist fast immer ein Bug |
| Tests | Zentral in `test/` als externe Tests (`package test`) | Entscheidung aus deinem Repo-Stand |
| Channels | Eigenes Interface plus Registry, neuer Channel = YAML-Datei + Implementierung + ein Eintrag in `defaultFactories()` | Discord und ntfy lassen sich ohne Umbau ergänzen |
| Verschlüsselung | `starttls` sendet nie im Klartext, Anmeldung ohne TLS nur mit ausdrücklichem `auth: plain\|login` | Passwörter gehen nicht versehentlich unverschlüsselt über das Netz |
| Mehrere Empfänger | Eine Mail an alle Empfänger (eine SMTP-Transaktion), Aufteilen wird in Phase 5 entschieden | Lehnt der Server eine Adresse ab, scheitert die ganze Nachricht |
| SMTP-Verbindung | Pro Versand eine eigene Verbindung, kein Pooling | Keine Zustandsprobleme bei parallelen Sendungen |
| Test-Mailserver | Mailpit entfernt (Compose-Service, `make dev`). Tests nutzen einen Fake-SMTP-Server, der echte Server wird mit `make mail-test` geprüft | Der Mailserver kommt aus der `.env`, ein mitgelieferter Testserver wird nicht mehr gebraucht |

---

## 5. Offene Punkte und bekannte Einschränkungen

- **Modulname:** `go.mod` heißt `epaper-notificaitons` (mit Tippfehler, „notificaitons"). Er wurde unverändert übernommen. Umbenennen geht mit  
  `grep -rl "epaper-notificaitons" --include='*.go' --include=go.mod . | xargs sed -i 's/epaper-notificaitons/epaper-notifications/g'`
- **Go-Version:** `go.mod` verlangt Go 1.27, `go-mail` v0.8.2 mindestens 1.26.10. **Im Dockerfile auf GitHub (Commit `c8e57a7`) steht noch `golang:1.23-alpine`**, obwohl die Commit-Nachricht 1.27 nennt. Der Docker-Build bricht damit ab (das offizielle Image setzt `GOTOOLCHAIN=local`). Korrektur: `FROM golang:1.27-alpine AS build`. Ein Lauf von `make test-race` auf Go 1.27 steht ebenfalls noch aus.
- **Docker-Build** (Dockerfile, Compose) wurde bisher nicht in einer Umgebung mit Docker ausgeführt, nur das Binary und die Compose-Syntax wurden geprüft. Neu in Phase 3 ist `user: "1000:1000"` im Compose-Service. Bei gemounteten Ordnern (`templates`, `config`) müssen diese für diese Nutzer-ID lesbar sein.
- **SMTP-Versand** wurde gegen einen Fake-Server getestet, nicht gegen einen echten Mailserver. Vor dem produktiven Einsatz einmal `make mail-test TO=...` mit den echten Zugangsdaten ausführen.
- **Mehrere Empfänger** gehen als eine Mail raus. Lehnt der Server eine Adresse ab, scheitert die ganze Nachricht (Entscheidung zum Aufteilen in Phase 5).
- **Kein Connection-Pooling:** Jeder Versand baut eine eigene SMTP-Verbindung auf. Bei hohem Durchsatz (Phase 4) kann das ein Thema werden.
- **`verify_email`:** Das Template verlangt `confirm_link` vom Aufrufer. Ab Phase 6 wird der Link automatisch erzeugt, dann entfällt er aus `required`.
- **`{{define}}`-Blöcke** in Templates werden bei der Variablen-Analyse nicht geprüft. Innerhalb von `{{range}}` und `{{with}}` werden Elementfelder nicht geprüft (`$.name` schon).
- **In-Memory-Store** wächst unbegrenzt. Eine Aufbewahrungsfrist kommt mit dem Dispatcher (Phase 4).
- **Templates** werden nur beim Start geladen. Nach Änderungen: `make restart`.

---

## 6. Übernahme aus dem GitHub-Repo

Stand von `Invalid-Gamer/Epaper-Notifications` (Commit `e7fbd3a`, „Update README.md") wurde als Basis übernommen:

- Umbenennung: Modul `epaper-notificaitons`, `cmd/epaper-notifications`, Binary, Compose-Service und Container `epaper-notifications`
- Tests zentral in `test/` (`package test`), `LICENSE`, `/zips/` in `.gitignore`, Beispiel-Domain und Absender `DoorSign`

Dabei gefundene und behobene Probleme:

| Problem | Folge | Korrektur |
|---|---|---|
| Dockerfile baute mit `golang:1.23`, `go.mod` verlangt `go 1.27` | Build bricht ab (Offizielles Image setzt `GOTOOLCHAIN=local`) | `golang:1.27-alpine` |
| `go.sum` fehlte im Repo | `COPY go.mod go.sum` im Dockerfile schlägt fehl | `go.sum` ergänzt |
| `make restart` und `make logs` nannten noch den Service `notifier` | Befehle laufen ins Leere | auf `epaper-notifications` umgestellt |
| `TestShippedEmailYAML` suchte nach dem Verschieben unter `../../config/channels` | Test schlug fehl | Pfad auf `../config/channels` |
| `make cover` zeigte nach dem Verschieben überall 0 % | Coverage zählt nur das getestete Paket | `-coverpkg=./internal/...` |
| `.env.example` setzte `SMTP_FROM="Notifier <...>"` | überschrieb den neuen Default `DoorSign` | auf `DoorSign` angeglichen |

**Abgleich mit GitHub am 11.12.2026** (Commit `c8e57a7`, „Phase 3: email channel (go-mail), channel registry, mail test tool"):

- **Im Repo behoben:** `go.sum` ist vorhanden, `make restart` und `make logs` nennen `epaper-notifications`, der Test für `email.yaml` nutzt `../config/channels`, `make cover` nutzt `-coverpkg=./internal/...`, `.env.example` verwendet `DoorSign`.
- **Im Repo noch offen:** Das Dockerfile baut weiter mit `golang:1.23-alpine` (siehe Abschnitt 5). Auch der Modulname `epaper-notificaitons` ist unverändert.
- **Seit dem letzten Stand erledigt:** `templates/TEMPLATES.md` (leerer Code-Span behoben), README ohne Verweis auf die lokale `PROGRESS.md`.
- Diese Datei liegt unter `docs/PROGRESS.md` und steht in der `.gitignore`. Sie ist nicht im Repository.
