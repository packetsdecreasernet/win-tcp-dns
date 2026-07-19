# Installs tcp-dns: copies the exe to Program Files, makes it start
# automatically at boot, and points every active network adapter at it.
#
# The easy way to run this: right-click INSTALL.bat -> "Run as administrator".
#
# Or, from an *administrator* PowerShell:
#   .\install.ps1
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

function Say($msg)  { Write-Host "  $msg" }
function Step($msg) { Write-Host ""; Write-Host "==> $msg" -ForegroundColor Cyan }

Write-Host ""
Write-Host "tcp-dns installer" -ForegroundColor White

# Pick the right binary for this machine, so the user does not have to.
$arch = $env:PROCESSOR_ARCHITECTURE
$candidates = switch ($arch) {
    'ARM64' { @('tcp-dns-arm64.exe', 'tcp-dns.exe') }
    'x86'   { @('tcp-dns-x86.exe', 'tcp-dns.exe') }
    default { @('tcp-dns.exe') }
}
$exeSource = $null
foreach ($c in $candidates) {
    $p = Join-Path $PSScriptRoot $c
    if (Test-Path $p) { $exeSource = $p; break }
}
if (-not $exeSource) {
    throw "No tcp-dns executable found next to this script ($PSScriptRoot). Expected one of: $($candidates -join ', ')"
}

Step "Installing $(Split-Path $exeSource -Leaf) to $InstallDir"
New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
$exe = Join-Path $InstallDir 'tcp-dns.exe'
Stop-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
Start-Sleep -Milliseconds 500
Copy-Item $exeSource $exe -Force
Say "done"

Step "Backing up your current DNS settings"
$backup = Join-Path $InstallDir 'dns-backup.json'
if (-not (Test-Path $backup)) {
    Get-DnsClientServerAddress |
        Where-Object { $_.ServerAddresses.Count -gt 0 } |
        Select-Object InterfaceIndex, InterfaceAlias, AddressFamily, ServerAddresses |
        ConvertTo-Json -Depth 4 | Set-Content $backup -Encoding UTF8
    Say "saved to $backup"
    Say "uninstall.ps1 restores exactly these settings"
} else {
    Say "a backup already exists, keeping it: $backup"
}

Step "Setting up automatic start at boot"
$argList = @('-upstream', ($Upstream -join ','))
if ($Tls)     { $argList += '-tls' }
if ($TlsName) { $argList += @('-tls-name', $TlsName) }

$action    = New-ScheduledTaskAction  -Execute $exe -Argument ($argList -join ' ') -WorkingDirectory $InstallDir
$trigger   = New-ScheduledTaskTrigger -AtStartup
$principal = New-ScheduledTaskPrincipal -UserId 'SYSTEM' -LogonType ServiceAccount -RunLevel Highest
# RestartCount/-Interval covers a crash or a network stack that was not ready
# yet at boot. ExecutionTimeLimit 0 means "run forever".
$settings  = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries `
                -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) `
                -ExecutionTimeLimit (New-TimeSpan -Seconds 0) -MultipleInstances IgnoreNew

Register-ScheduledTask -TaskName $TaskName -Action $action -Trigger $trigger `
    -Principal $principal -Settings $settings -Force | Out-Null
Start-ScheduledTask -TaskName $TaskName
Start-Sleep -Seconds 2
Say "scheduled task '$TaskName' created and started"
Say "upstream: $($Upstream -join ', ')$(if ($Tls) { ' (over TLS)' })"

Step "Pointing network adapters at 127.0.0.1"
foreach ($a in (Get-NetAdapter | Where-Object Status -eq 'Up')) {
    Set-DnsClientServerAddress -InterfaceIndex $a.ifIndex -ServerAddresses '127.0.0.1'
    # IPv6 matters too: if an external IPv6 resolver stays configured, Windows
    # will use it and bypass this proxy entirely.
    try { Set-DnsClientServerAddress -InterfaceIndex $a.ifIndex -ServerAddresses '::1' -ErrorAction Stop }
    catch { Write-Warning "could not set the IPv6 DNS server on '$($a.Name)': $($_.Exception.Message)" }
    Say "$($a.Name) -> 127.0.0.1 / ::1"
}

Clear-DnsClientCache

Step "Checking that name resolution works"
try {
    $r = Resolve-DnsName example.com -Server 127.0.0.1 -ErrorAction Stop
    Say "example.com resolved to $(($r | Where-Object { $_.IPAddress } | Select-Object -First 3 -ExpandProperty IPAddress) -join ', ')"
    Write-Host ""
    Write-Host "All set. DNS now goes over TCP." -ForegroundColor Green
} catch {
    Write-Host ""
    Write-Warning "Name resolution did not work yet: $($_.Exception.Message)"
    Write-Host "Try running it in the foreground to see what is wrong:" -ForegroundColor Yellow
    Write-Host "  Stop-ScheduledTask -TaskName $TaskName"
    Write-Host "  & '$exe' -upstream $($Upstream -join ',') -v"
}

Write-Host ""
Write-Host "Test it yourself : Resolve-DnsName example.com -Server 127.0.0.1"
Write-Host "Undo everything  : .\uninstall.ps1"
Write-Host ""
