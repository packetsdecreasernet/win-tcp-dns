# Undoes install.ps1: stops and removes the scheduled task and restores the
# DNS servers that were configured before.
#
# The easy way to run this: right-click UNINSTALL.bat -> "Run as administrator".
#
#Requires -RunAsAdministrator

param(
    [string] $InstallDir = "$env:ProgramFiles\tcp-dns",
    [string] $TaskName = 'tcp-dns'
)

$ErrorActionPreference = 'Continue'

Write-Host ""
Write-Host "==> Removing the scheduled task" -ForegroundColor Cyan
Stop-ScheduledTask       -TaskName $TaskName -ErrorAction SilentlyContinue
Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false -ErrorAction SilentlyContinue
Write-Host "  '$TaskName' removed"

Write-Host ""
Write-Host "==> Restoring your DNS settings" -ForegroundColor Cyan
$backup = Join-Path $InstallDir 'dns-backup.json'
if (Test-Path $backup) {
    foreach ($e in (Get-Content $backup -Raw | ConvertFrom-Json)) {
        try {
            Set-DnsClientServerAddress -InterfaceIndex $e.InterfaceIndex -ServerAddresses $e.ServerAddresses
            Write-Host "  $($e.InterfaceAlias) -> $($e.ServerAddresses -join ', ')"
        } catch {
            Write-Warning "$($e.InterfaceAlias): $($_.Exception.Message)"
        }
    }
} else {
    Write-Warning "No backup found. Falling back to automatic (DHCP) DNS on every adapter."
    Get-NetAdapter | Where-Object Status -eq 'Up' | ForEach-Object {
        Set-DnsClientServerAddress -InterfaceIndex $_.ifIndex -ResetServerAddresses
    }
}

Clear-DnsClientCache
Write-Host ""
Write-Host "Done. The files in $InstallDir can be deleted manually if you want." -ForegroundColor Green
Write-Host ""
