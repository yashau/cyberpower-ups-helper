#Requires -Version 5.1
# Copies bin\ups-helper.exe to %LOCALAPPDATA%\ups-helper and registers a
# per-user logon task so it runs in your desktop session (needed to show dialogs).
$ErrorActionPreference = 'Stop'

$taskName = 'CyberPower UPS Helper'
$src = Join-Path $PSScriptRoot '..\bin\ups-helper.exe'
$dir = Join-Path $env:LOCALAPPDATA 'ups-helper'
$exe = Join-Path $dir 'ups-helper.exe'

if (-not (Test-Path $src)) { throw "Build first: $src not found (run 'mise run build')" }

Stop-ScheduledTask -TaskName $taskName -ErrorAction SilentlyContinue
Get-Process ups-helper -ErrorAction SilentlyContinue | Stop-Process -Force
Start-Sleep -Milliseconds 500

New-Item -ItemType Directory -Force $dir | Out-Null
Copy-Item $src $exe -Force

$user = "$env:USERDOMAIN\$env:USERNAME"
$action = New-ScheduledTaskAction -Execute $exe -Argument "-background"
$trigger = New-ScheduledTaskTrigger -AtLogOn -User $user
$principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Limited
$settings = New-ScheduledTaskSettingsSet `
    -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries `
    -ExecutionTimeLimit ([TimeSpan]::Zero) `
    -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) `
    -MultipleInstances IgnoreNew

Register-ScheduledTask -TaskName $taskName -Action $action -Trigger $trigger `
    -Principal $principal -Settings $settings -Force | Out-Null

# Start menu shortcut: launching the app (again) opens the dashboard.
$lnk = Join-Path ([Environment]::GetFolderPath("Programs")) "UPS Helper.lnk"
$sh = New-Object -ComObject WScript.Shell
$s = $sh.CreateShortcut($lnk)
$s.TargetPath = $exe
$s.WorkingDirectory = $dir
$s.Description = "Live and historical stats for your UPS"
$s.Save()

Start-ScheduledTask -TaskName $taskName

Write-Host "Installed '$taskName' -> $exe (running in the tray now, starts at every logon)"
Write-Host "Start menu: UPS Helper"
Write-Host "Log: $(Join-Path $dir 'ups-helper.log')"
