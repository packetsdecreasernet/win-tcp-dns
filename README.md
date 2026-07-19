# tcp-dns

Lokaler DNS-Proxy für Windows: nimmt Anfragen auf `127.0.0.1:53` entgegen und
leitet sie **ausschließlich über TCP** an einen Upstream-Resolver weiter.

Anwendungsfall ist der **Drop-UDP-Modus von packets-decreaser**: davor wird
sämtlicher UDP-Verkehr verworfen, womit auch klassisches DNS wegfällt und auf
dem geschützten Server keine Namensauflösung mehr funktioniert. Der Proxy legt
die Auflösung auf TCP um, das durch die Filterung durchgeht — der Drop-UDP-Modus
kann aktiv bleiben.

Keine externen Abhängigkeiten, nur die Go-Standardbibliothek. Windows 10 oder
neuer, x64 / x86 / arm64.

## Bauen

```sh
./build.sh          # -> build/tcp-dns.exe, tcp-dns-x86.exe, tcp-dns-arm64.exe
```

## Installieren

`build/tcp-dns.exe` zusammen mit `install.ps1` auf den Server kopieren, dann in
einer **PowerShell als Administrator**:

```powershell
.\install.ps1 -Upstream 1.1.1.1,8.8.8.8
```

Das Skript legt die exe unter `C:\Program Files\tcp-dns` ab, registriert einen
Autostart-Task unter dem Konto SYSTEM, **sichert die bisherige DNS-Konfiguration**
nach `dns-backup.json` und stellt alle aktiven Adapter auf `127.0.0.1` / `::1` um.

Verschlüsselt zum Upstream (DNS over TLS, Port 853):

```powershell
.\install.ps1 -Upstream 1.1.1.1 -Tls -TlsName cloudflare-dns.com
```

Rückgängig machen — stellt die gesicherten DNS-Server wieder her:

```powershell
.\uninstall.ps1
```

## Testen

```powershell
Resolve-DnsName example.com -Server 127.0.0.1
Resolve-DnsName example.com -Server 127.0.0.1 -TcpOnly
```

Zum Debuggen den Task stoppen und die exe von Hand starten:

```powershell
Stop-ScheduledTask -TaskName tcp-dns
& "C:\Program Files\tcp-dns\tcp-dns.exe" -upstream 1.1.1.1 -v
```

## Optionen

| Flag              | Standard                | Bedeutung |
|-------------------|-------------------------|-----------|
| `-listen`         | `127.0.0.1:53,[::1]:53` | Lokale Adressen, UDP **und** TCP, kommagetrennt |
| `-upstream`       | `1.1.1.1,8.8.8.8`       | Resolver in Prioritätsreihenfolge; Port optional |
| `-tls`            | aus                     | DNS over TLS zum Upstream (Standardport dann 853) |
| `-tls-name`       | –                       | Erwarteter Zertifikatsname, z. B. `cloudflare-dns.com` |
| `-timeout`        | `4s`                    | Timeout pro Upstream-Anfrage |
| `-idle`           | `25s`                   | Wie lange Upstream-Verbindungen offen bleiben |
| `-max-concurrent` | `256`                   | Obergrenze gleichzeitiger Anfragen |
| `-v`              | aus                     | Jede Anfrage protokollieren |

## Wie es funktioniert

DNS über TCP ist Standard (RFC 1035 §4.2.2, RFC 7766) — das Wireformat ist
identisch zu UDP, es steht lediglich ein 2-Byte-Längenpräfix davor. Der Proxy
muss die Nachrichten deshalb nicht interpretieren, sondern reicht sie durch.

Nur an drei Stellen wird tatsächlich geparst:

* **EDNS-Buffergröße** – Antworten, die größer sind als der vom Client
  angekündigte UDP-Puffer, werden gekürzt und mit gesetztem TC-Bit
  zurückgegeben. Der Client fragt dann per TCP nach und landet wieder hier.
* **SERVFAIL-Antworten** – ist kein Upstream erreichbar, kommt eine echte
  Fehlerantwort statt Schweigen. Sonst läuft der Windows-Resolver in mehrere
  Sekunden Retry-Timeout pro Anfrage.
* **QNAME** – nur für die Logausgabe mit `-v`.

Upstream-Verbindungen werden gepoolt und offen gehalten. Ohne das kostet jede
einzelne Anfrage einen TCP-Handshake (bei DoT zusätzlich einen TLS-Handshake).
Kommt eine gepoolte Verbindung tot zurück, weil der Server sie ihrerseits
geschlossen hat, wird genau einmal mit einer frischen Verbindung wiederholt.

## Zu beachten

* **Port 53 braucht Administratorrechte.** Der Autostart-Task läuft deshalb als
  SYSTEM.
* **IPv6 nicht vergessen.** Bleibt auf dem Adapter ein externer IPv6-Resolver
  eingetragen, geht Windows dorthin und umgeht den Proxy. `install.ps1` setzt
  deshalb auch `::1`.
* **Der Upstream muss per IP erreichbar sein** — ein Hostname ließe sich zum
  Startzeitpunkt nicht auflösen (Henne-Ei).
* **Läuft auch TCP/53 nicht durch die Filterung**, auf `-tls` ausweichen: DoT
  auf Port 853, oder ein Resolver, der TCP/443 anbietet.
