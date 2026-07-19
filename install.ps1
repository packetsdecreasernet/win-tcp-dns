# Richtet tcp-dns.exe als Autostart-Dienst (Scheduled Task, Konto SYSTEM) ein
# und biegt den DNS-Server aller aktiven Interfaces auf den lokalen Proxy um.
#
# Aufruf in einer PowerShell *als Administrator*:
#   .\install.ps1 -Upstream 1.1.1.1,8.8.8.8
#   .\install.ps1 -Upstream 1.1.1.1 -Tls -TlsName cloudflare-dns.com
#
#Requires -RunAsAdministrator

param(
    [string[]] $Upstream = @('1.1.1.1', '8.8.8.8'),
    [switch]   $Tls,
    [string]   $TlsName = '',
    [string]   $InstallDir = "$env:ProgramFiles\tcp-dns",
    [string]   $TaskName = 'tcp-dns'
)

$ErrorActionPreference = 'Stop'
$exeSource = Join-Path $PSScriptRoot 'tcp-dns.exe'
if (-not (Test-Path $exeSource)) { throw "tcp-dns.exe nicht gefunden neben $PSScriptRoot" }

# --- Binary ablegen -------------------------------------------------------
New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
$exe = Join-Path $InstallDir 'tcp-dns.exe'
Stop-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
Start-Sleep -Milliseconds 500
Copy-Item $exeSource $exe -Force

# --- Bisherige DNS-Konfiguration sichern ----------------------------------
$backup = Join-Path $InstallDir 'dns-backup.json'
if (-not (Test-Path $backup)) {
    Get-DnsClientServerAddress |
        Where-Object { $_.ServerAddresses.Count -gt 0 } |
        Select-Object InterfaceIndex, InterfaceAlias, AddressFamily, ServerAddresses |
        ConvertTo-Json -Depth 4 | Set-Content $backup -Encoding UTF8
    Write-Host "Bisherige DNS-Einstellungen gesichert: $backup"
}

# --- Autostart als SYSTEM -------------------------------------------------
$argList = @('-upstream', ($Upstream -join ','))
if ($Tls)     { $argList += '-tls' }
if ($TlsName) { $argList += @('-tls-name', $TlsName) }

$action    = New-ScheduledTaskAction  -Execute $exe -Argument ($argList -join ' ') -WorkingDirectory $InstallDir
$trigger   = New-ScheduledTaskTrigger -AtStartup
$principal = New-ScheduledTaskPrincipal -UserId 'SYSTEM' -LogonType ServiceAccount -RunLevel Highest
# RestartCount/-Interval: faengt einen Absturz oder einen zu frueh gestarteten
# Netzwerkstack ab. ExecutionTimeLimit 0 = laeuft unbegrenzt.
$settings  = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries `
                -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) `
                -ExecutionTimeLimit (New-TimeSpan -Seconds 0) -MultipleInstances IgnoreNew

Register-ScheduledTask -TaskName $TaskName -Action $action -Trigger $trigger `
    -Principal $principal -Settings $settings -Force | Out-Null
Start-ScheduledTask -TaskName $TaskName
Start-Sleep -Seconds 2

# --- Interfaces auf den Proxy umbiegen ------------------------------------
$adapters = Get-NetAdapter | Where-Object Status -eq 'Up'
foreach ($a in $adapters) {
    Set-DnsClientServerAddress -InterfaceIndex $a.ifIndex -ServerAddresses '127.0.0.1'
    # IPv6 nicht vergessen: bleibt dort ein externer Resolver eingetragen,
    # umgeht Windows den Proxy ueber IPv6.
    try { Set-DnsClientServerAddress -InterfaceIndex $a.ifIndex -ServerAddresses '::1' -ErrorAction Stop }
    catch { Write-Warning "IPv6-DNS auf '$($a.Name)' nicht gesetzt: $($_.Exception.Message)" }
    Write-Host "DNS auf '$($a.Name)' -> 127.0.0.1 / ::1"
}

Clear-DnsClientCache
Write-Host ''
Write-Host 'Fertig. Test:  Resolve-DnsName example.com -Server 127.0.0.1' -ForegroundColor Green
Write-Host 'Log:           Get-ScheduledTask tcp-dns | Get-ScheduledTaskInfo'
