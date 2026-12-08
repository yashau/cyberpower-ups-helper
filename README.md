<p align="center"><img src="winres/icon.png" width="96" alt=""></p>

# UPS Helper

A small Windows tray app for a USB-connected UPS. It shows live and historical
power stats, and when the PC switches to battery it asks you to shut down.

Built for and tested with a **CyberPower OLS3000ERT2UA** on Windows 11. Other UPSes
that present themselves as a standard USB HID Power Device should mostly work.

<p align="center"><img src="docs/outage-popup.png" width="440" alt="Outage prompt"></p>

## Features

- **Outage prompt.** When mains power is lost, a prompt appears on top of every window
  with battery %, estimated runtime, power draw and time on battery. You can postpone
  it once. Two minutes later it asks again, and this time the only option is
  **Shut down now**. If power comes back, the prompt closes by itself.
- **Tray icon.** The tooltip shows live watts, battery and runtime. The icon turns red
  while you're on battery, and you get a notification when power is restored.
- **Dashboard.** A single-screen window with:
  - power draw, battery, input and output voltage and frequency, every 2 seconds
  - charts for Live, 1 h, 24 h, 7 d, 30 d and 1 y, with min–max bands and outages marked
  - for the selected period: average and peak draw, energy used (kWh) and time on battery
  - an outage log: duration, lowest battery, peak draw and whether the PC was shut down
  - device details: rated power, transfer voltages, battery bank, self-test result
- **History** is saved once a minute to a local SQLite database.

## How it works

Windows' battery driver only reports charge, runtime and whether you're on mains
power. UPS Helper reads the UPS's HID feature reports directly (`hid.dll`) to get
load, voltages, frequency and rated power. Power draw is worked out as
load % × rated watts.

HID describes electrical units in CGS, which puts volts and watts 10⁷ away from
SI. UPS Helper corrects for this from the unit descriptor, so readings come out in
volts and watts without any per-model scale tables.

The UI is HTML/CSS in a WebView2 window, the Chromium engine that ships with
Windows 11. It's written in Go with no cgo, so the result is a single
self-contained `.exe` of about 8 MB.

## Build and install

All tooling (Go and go-winres) is pinned with [mise](https://mise.jdx.dev):

```powershell
mise install
mise run install     # build, copy to %LOCALAPPDATA%\ups-helper, start at logon, add Start menu shortcut
```

| Task | What it does |
| --- | --- |
| `mise run build` | Build `bin/ups-helper.exe` |
| `mise run test-dialog` | Simulate an outage. It never actually shuts down and records no history |
| `mise run install` | Build and install as a per-user logon task, with a Start menu shortcut |
| `mise run uninstall` | Stop the app and remove the task and shortcut. History and logs are kept |
| `mise run render-icon` | Re-render the icon PNGs from `winres/*.svg` with headless Edge |

Requirements: Windows 10 or 11 (x64) with the WebView2 Runtime, which comes with
Windows 11. No admin rights are needed.

## Command-line flags

| Flag | Default | |
| --- | --- | --- |
| `-retry` | `2m` | How long after postponing before the final prompt |
| `-background` | off | Start in the tray without opening the dashboard (the logon task uses this) |
| `-simulate` | off | Pretend to be on battery, record no history and never shut down |

Launching the exe while it's already running opens the dashboard.

## Files

Everything is stored in `%LOCALAPPDATA%\ups-helper\`:

- `history.db`: per-minute history and outage log (SQLite)
- `ups-helper.log`: app log
- `webview2\`: WebView2 cache

## Notes

- The PC is shut down with `shutdown /s /f`, so unsaved work in open apps is lost.
- The app runs in your user session (prompts can't be shown from a service),
  so it only protects the PC while you're logged in.
- Power draw moves in steps of about 1% of rated power, because that's the precision
  the UPS reports load in.

## License

[MIT](LICENSE)
