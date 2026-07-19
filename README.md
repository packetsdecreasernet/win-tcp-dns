# tcp-dns

**DNS still works when UDP is dropped.**

If you run packets-decreaser in *drop UDP mode*, all UDP traffic is thrown away
before it reaches your server. That includes normal DNS, so your Windows server
suddenly cannot resolve any names — Windows Update fails, downloads fail,
anything using a hostname fails.

This little program fixes that. It listens for DNS requests on your own machine
and forwards them **over TCP** instead, which passes straight through the
filtering. You can leave drop UDP mode switched on.

Runs on Windows 10, Windows 11 and Windows Server 2016 or newer.
It is a single .exe with no dependencies — nothing to install, no runtime, no
configuration files.

---

## Install (the easy way)

1. Go to the [**Releases**](../../releases) page and download
   `tcp-dns-amd64.zip` (that is the right one unless your server is ARM).
2. Right-click the zip → **Extract All**.
3. Right-click **`INSTALL.bat`** → **Run as administrator**, and click **Yes**
   when Windows asks.

That's it. The installer prints what it is doing and finishes with a test
lookup. If you see **"All set. DNS now goes over TCP."** in green, you are done.

> Windows may show a blue *"Windows protected your PC"* box, because the file is
> not code-signed. Click **More info** → **Run anyway**.

### What the installer actually does

Nothing surprising, and everything is reversible:

- copies `tcp-dns.exe` to `C:\Program Files\tcp-dns`
- **saves your current DNS settings** to `dns-backup.json` in that folder
- creates a scheduled task so it starts automatically when the server boots
- sets the DNS server on your network adapters to `127.0.0.1` (itself)
- clears the DNS cache and does a test lookup

## Uninstall

Right-click **`UNINSTALL.bat`** → **Run as administrator**. It removes the
scheduled task and puts your original DNS servers back exactly as they were.

---

## Checking that it works

Open PowerShell and run:

```powershell
Resolve-DnsName example.com -Server 127.0.0.1
```

You should get IP addresses back. If you do, name resolution is going over TCP.

## Something is wrong — what now?

Stop the background task and run it in the foreground, where it prints every
query and every error:

```powershell
Stop-ScheduledTask -TaskName tcp-dns
& "C:\Program Files\tcp-dns\tcp-dns.exe" -v
```

Now try a lookup from a second PowerShell window and watch the output. Common
causes:

| What you see | What it means |
|---|---|
| `could not start any listener` | Port 53 is taken (another DNS server on this machine?) or you did not run as administrator |
| `upstream ... connection refused` / `i/o timeout` | TCP port 53 is not getting through either. Try `-tls` (see below) |
| Lookups work here but not in applications | An adapter still has an old DNS server set — check `Get-DnsClientServerAddress`, IPv6 included |

Start it again afterwards with `Start-ScheduledTask -TaskName tcp-dns`.

### If TCP port 53 is blocked too

Switch to encrypted DNS on port 853, which is much less commonly filtered.
Run the installer from an administrator PowerShell like this:

```powershell
.\install.ps1 -Upstream 1.1.1.1 -Tls -TlsName cloudflare-dns.com
```

### Using a different DNS provider

By default it uses Cloudflare (`1.1.1.1`) and falls back to Google (`8.8.8.8`).
To use your own:

```powershell
.\install.ps1 -Upstream 9.9.9.9,149.112.112.112
```

The upstream must be given as an **IP address**, not a hostname — a hostname
could not be resolved at startup, which is the very problem we are solving.

---

## All options

You normally never need these. They are passed to `tcp-dns.exe` directly.

| Flag | Default | Meaning |
|---|---|---|
| `-listen` | `127.0.0.1:53,[::1]:53` | local addresses to listen on, UDP **and** TCP |
| `-upstream` | `1.1.1.1,8.8.8.8` | upstream resolvers in order of preference |
| `-tls` | off | use DNS over TLS upstream (default port becomes 853) |
| `-tls-name` | – | expected certificate name, e.g. `cloudflare-dns.com` |
| `-timeout` | `4s` | timeout per upstream query |
| `-idle` | `25s` | how long upstream connections are kept open |
| `-max-concurrent` | `256` | maximum queries handled at the same time |
| `-v` | off | log every query |

---

## How it works

DNS over TCP is not a workaround, it is part of the standard (RFC 1035 §4.2.2,
RFC 7766). The message format is identical to UDP; there is just a two-byte
length prefix in front. So the proxy does not need to understand DNS messages,
it passes them through.

It only parses three things:

- **the EDNS buffer size** — a response larger than the buffer the client
  announced gets truncated with the TC bit set, so the client retries over TCP
  and ends up here again;
- **the header**, to build a real SERVFAIL response when no upstream can be
  reached. Staying silent instead would make Windows wait out a multi-second
  retry timeout on every single lookup;
- **the query name**, only for the `-v` log output.

Upstream connections are pooled and kept alive. Without that, every lookup would
pay for a TCP handshake (plus a TLS handshake with `-tls`). If a pooled
connection turns out to be dead because the server closed it, the query is
retried once on a fresh connection.

## Notes for administrators

- Port 53 requires administrator rights, which is why the scheduled task runs as
  SYSTEM.
- **IPv6 is easy to forget.** If an external IPv6 resolver stays configured on an
  adapter, Windows will happily use it and bypass this proxy. `install.ps1` sets
  `::1` for that reason.
- The proxy does not cache. The Windows DNS Client service already caches
  results, so lookups are not repeated for every connection.

## Building it yourself

Requires [Go](https://go.dev/dl/) 1.21 or newer. Cross-compiles from any OS:

```sh
./build.sh   # runs vet + tests, then writes build/tcp-dns.exe and friends
```

## Releasing new binaries

Pushing a version tag makes GitHub Actions build, test and publish the zips
automatically:

```sh
git tag v1.0.0
git push origin v1.0.0
```
