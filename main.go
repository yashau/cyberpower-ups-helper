//go:build windows

// UPS Helper: a tray app for a USB-connected UPS (built for a CyberPower
// OLS3000ERT2UA). It samples the UPS every 2 seconds, keeps per-minute
// history in SQLite, shows live and historical stats in a dashboard, and
// when the PC switches to battery it asks to shut down: postponable once,
// then asked again after the retry delay with shut down as the only option.
// If mains power returns, open prompts close and the cycle resets.
package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

const appTitle = "UPS Helper"

type stage int

const (
	stageOnAC         stage = iota // mains power, nothing shown
	stageFirstPrompt               // first (postponable) prompt is open
	stageDismissed                 // user postponed once, waiting for retry delay
	stageFinalPrompt               // final (shutdown-only) prompt is open
	stageShuttingDown              // shutdown issued
)

func main() {
	retry := flag.Duration("retry", 2*time.Minute, "how long after postponing before asking again")
	background := flag.Bool("background", false, "start in the tray without opening the dashboard (used at logon)")
	simulate := flag.Bool("simulate", false, "pretend to be on battery, record no history and never actually shut down")
	flag.Parse()

	setupLogging()

	if *simulate {
		if !isFlagSet("retry") {
			*retry = 10 * time.Second
		}
	} else if !acquireSingleInstance(`Local\cyberpower-ups-helper`) {
		// Already running: launching again just opens its dashboard.
		if !*background {
			signalRunningInstance()
		}
		return
	}
	log.Printf("started (retry=%s simulate=%v)", *retry, *simulate)

	var st *store
	if !*simulate {
		var err error
		st, err = openStore(filepath.Join(dataDir(), "history.db"))
		if err != nil {
			log.Printf("history disabled: %v", err)
			st = nil
		}
	}
	col := newCollector(st, *simulate)
	popupReading = col.Latest
	go col.run()

	dash := &dashboardWindow{col: col, store: st}
	quit := make(chan struct{})
	t := &tray{
		status: func() (string, bool) { r := col.Latest(); return trayTip(r), r.OnBattery },
		onOpen: dash.open,
		onQuit: func() { close(quit) },
	}
	go t.run()
	if !*background {
		dash.open()
	}

	watchPower(col, st, t, *retry, *simulate, quit)

	t.quit()
	if st != nil {
		st.close()
	}
	log.Println("quit")
}

// watchPower runs the on-battery prompt state machine until quit is closed.
func watchPower(col *collector, st *store, t *tray, retry time.Duration, simulate bool, quit <-chan struct{}) {
	var (
		stg            = stageOnAC
		dlg            *popup
		retryAt        time.Time
		onBatterySince time.Time
	)
	prompt := func(mode string) *popup {
		return showPopup(popupConfig{
			Mode:   mode,
			LostAt: onBatterySince.Format("3:04 PM"),
			Since:  onBatterySince.UnixMilli(),
			Retry:  human(retry),
		})
	}

	check := func() {
		r := col.Latest()
		if r.Time == 0 {
			return // no sample yet
		}
		if !r.OnBattery {
			if stg != stageOnAC && stg != stageShuttingDown {
				log.Println("mains power restored")
				t.notify("Mains power restored", fmt.Sprintf("The PC ran on battery for %s.", human(time.Since(onBatterySince))))
				if dlg != nil {
					dlg.cancel()
					dlg = nil
				}
				stg = stageOnAC
			}
			return
		}
		switch stg {
		case stageOnAC:
			onBatterySince = time.Now()
			log.Printf("on battery (%s)", describe(r))
			dlg = prompt("first")
			stg = stageFirstPrompt
		case stageDismissed:
			if time.Now().After(retryAt) {
				log.Printf("still on battery after %s, showing final prompt (%s)", retry, describe(r))
				dlg = prompt("final")
				stg = stageFinalPrompt
			}
		}
	}

	shutdown := func() {
		stg = stageShuttingDown
		if simulate {
			log.Println("simulate: would shut down now")
			messageBox(appTitle+" (simulation)", "Simulation: the PC would shut down now.", mbOK|mbSystemModal|mbTopmost)
			stg = stageDismissed // keep the simulation going
			retryAt = time.Now().Add(retry)
			return
		}
		log.Println("shutting down")
		if st != nil {
			st.markShutdown()
		}
		cmd := exec.Command("shutdown.exe", "/s", "/f", "/t", "0", "/d", "u:6:12", "/c", "UPS on battery")
		if out, err := cmd.CombinedOutput(); err != nil {
			log.Printf("shutdown failed: %v: %s", err, out)
			messageBox(appTitle, fmt.Sprintf("Shutdown failed: %v\n%s", err, out), mbOK|mbIconError|mbSystemModal|mbTopmost)
			stg = stageDismissed // ask again after the retry delay
			retryAt = time.Now().Add(retry)
		}
	}

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		var result <-chan string
		if dlg != nil {
			result = dlg.result
		}
		select {
		case <-quit:
			if dlg != nil {
				dlg.cancel()
			}
			return
		case <-ticker.C:
			check()
		case r := <-result:
			d := dlg
			dlg = nil
			if d.cancelled.Load() {
				continue
			}
			switch stg {
			case stageFirstPrompt:
				if r == "shutdown" {
					shutdown()
				} else {
					log.Printf("postponed; asking again in %s", retry)
					stg = stageDismissed
					retryAt = time.Now().Add(retry)
				}
			case stageFinalPrompt:
				shutdown()
			}
		}
	}
}

// trayTip is the notification-area tooltip (max 127 characters).
func trayTip(r Reading) string {
	if r.Time == 0 {
		return appTitle + "\nStarting…"
	}
	if !r.Connected {
		return appTitle + "\nNo UPS detected"
	}
	line := ""
	if r.LoadW >= 0 {
		line = fmt.Sprintf("%.0f W", r.LoadW)
	}
	if r.BatteryPct >= 0 {
		if line != "" {
			line += " · "
		}
		line += fmt.Sprintf("Battery %.0f%%", r.BatteryPct)
	}
	if r.RuntimeSec >= 0 {
		line += " · " + human(time.Duration(r.RuntimeSec)*time.Second)
	}
	state := "On mains power"
	if r.OnBattery {
		state = "ON BATTERY"
	}
	if r.InputV >= 0 {
		state += fmt.Sprintf(" · %.0f V", r.InputV)
	}
	return appTitle + "\n" + line + "\n" + state
}

func describe(r Reading) string {
	s := "battery "
	if r.BatteryPct >= 0 {
		s += fmt.Sprintf("%.0f%%", r.BatteryPct)
	} else {
		s += "unknown"
	}
	if r.RuntimeSec >= 0 {
		s += fmt.Sprintf(", about %s left", human(time.Duration(r.RuntimeSec)*time.Second))
	}
	if r.LoadW >= 0 {
		s += fmt.Sprintf(", load %.0f W", r.LoadW)
	}
	return s
}

// human formats durations like "2 minutes", "1 hour 5 minutes" or "40 seconds".
func human(d time.Duration) string {
	plural := func(n int, unit string) string {
		if n == 1 {
			return "1 " + unit
		}
		return fmt.Sprintf("%d %ss", n, unit)
	}
	if d < time.Minute {
		return plural(int(d.Round(time.Second)/time.Second), "second")
	}
	m := int(d.Round(time.Minute) / time.Minute)
	if m < 60 {
		return plural(m, "minute")
	}
	s := plural(m/60, "hour")
	if m%60 != 0 {
		s += " " + plural(m%60, "minute")
	}
	return s
}

func isFlagSet(name string) bool {
	set := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}

func dataDir() string {
	dir := filepath.Join(os.Getenv("LOCALAPPDATA"), "ups-helper")
	_ = os.MkdirAll(dir, 0o755)
	return dir
}

// setupLogging writes to %LOCALAPPDATA%\ups-helper\ups-helper.log (the exe has no console).
func setupLogging() {
	path := filepath.Join(dataDir(), "ups-helper.log")
	if fi, err := os.Stat(path); err == nil && fi.Size() > 1<<20 {
		_ = os.Rename(path, path+".old")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	log.SetOutput(io.MultiWriter(f, os.Stderr))
}
