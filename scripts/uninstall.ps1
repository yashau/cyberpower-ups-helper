#Requires -Version 5.1
$ErrorActionPreference = 'Stop'

$taskName = 'CyberPower UPS Helper'
$dir = Join-Path $env:LOCALAPPDATA 'ups-helper'

Stop-ScheduledTask -TaskName $taskName -ErrorAction SilentlyContinue
Get-Process ups-helper -ErrorAction SilentlyContinue | Stop-Process -Force
Unregister-ScheduledTask -TaskName $taskName -Confirm:$false -ErrorAction SilentlyContinue
Start-Sleep -Milliseconds 500
Remove-Item (Join-Path $dir 'ups-helper.exe') -Force -ErrorAction SilentlyContinue
Remove-Item (Join-Path ([Environment]::GetFolderPath("Programs")) "UPS Helper.lnk") -Force -ErrorAction SilentlyContinue

Write-Host "Removed '$taskName'. History and logs kept in $dir"
