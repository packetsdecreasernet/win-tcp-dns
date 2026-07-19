# Macht install.ps1 rueckgaengig: stoppt den Task und stellt die gesicherte
# DNS-Konfiguration wieder her.
#
#Requires -RunAsAdministrator

param(
    [string] $InstallDir = "$env:ProgramFiles\tcp-dns",
    [string] $TaskName = 'tcp-dns'
)

$ErrorActionPreference = 'Continue'

Stop-ScheduledTask       -TaskName $TaskName -ErrorAction SilentlyContinue
Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false -ErrorAction SilentlyContinue
Write-Host "Task '$TaskName' entfernt."

$backup = Join-Path $InstallDir 'dns-backup.json'
if (Test-Path $backup) {
    foreach ($e in (Get-Content $backup -Raw | ConvertFrom-Json)) {
        try {
            Set-DnsClientServerAddress -InterfaceIndex $e.InterfaceIndex -ServerAddresses $e.ServerAddresses
            Write-Host "DNS auf '$($e.InterfaceAlias)' wiederhergestellt: $($e.ServerAddresses -join ', ')"
        } catch {
            Write-Warning "'$($e.InterfaceAlias)': $($_.Exception.Message)"
        }
    }
} else {
    Write-Warning "Kein Backup gefunden. Setze alle Adapter auf DHCP-DNS zurueck."
    Get-NetAdapter | Where-Object Status -eq 'Up' | ForEach-Object {
        Set-DnsClientServerAddress -InterfaceIndex $_.ifIndex -ResetServerAddresses
    }
}

Clear-DnsClientCache
Write-Host 'Fertig.' -ForegroundColor Green
