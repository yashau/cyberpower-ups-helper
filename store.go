//go:build windows

package main

import (
	"database/sql"
	"log"
	"math"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// History lives in %LOCALAPPDATA%\ups-helper\history.db: one row per minute
// (about 0.5M rows a year) plus one row per power outage.

const schema = `
PRAGMA journal_mode = WAL;
PRAGMA synchronous = NORMAL;
CREATE TABLE IF NOT EXISTS minutes (
	ts        INTEGER PRIMARY KEY, -- unix seconds, start of minute
	n         INTEGER NOT NULL,    -- samples
	w_avg     REAL, w_min REAL, w_max REAL,
	wh        REAL,                -- energy used in this minute
	in_v      REAL, in_v_min REAL, in_v_max REAL,
	out_v     REAL,
	in_hz     REAL,
	batt_pct  REAL,
	batt_v    REAL,
	runtime_s REAL,
	on_batt_s REAL                 -- seconds spent on battery
);
CREATE TABLE IF NOT EXISTS outages (
	id        INTEGER PRIMARY KEY,
	start_ms  INTEGER NOT NULL,
	end_ms    INTEGER,             -- NULL while ongoing
	min_batt  REAL,
	max_w     REAL,
	outcome   TEXT                 -- 'restored', 'shutdown', 'unknown'
);
`

type minuteAgg struct {
	ts                   int64
	n                    int
	wSum, wMin, wMax, wh float64
	wN                   int
	inSum, inMin, inMax  float64
	inN                  int
	outSum, hzSum        float64
	outN, hzN            int
	batt, battV, runtime float64
	onBattS              float64
}

type store struct {
	db *sql.DB

	mu       sync.Mutex
	agg      *minuteAgg
	lastT    int64 // unix ms of the previous sample
	outageID int64 // current outage row, 0 if none
}

func openStore(path string) (*store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	s := &store{db: db}
	// An outage left open means the PC went down (or the app died) mid-outage:
	// close it at the last minute we have data for.
	_, err = db.Exec(`UPDATE outages SET
		end_ms = COALESCE((SELECT MAX(ts)*1000 + 60000 FROM minutes WHERE ts*1000 >= outages.start_ms), start_ms),
		outcome = COALESCE(outcome, 'unknown')
		WHERE end_ms IS NULL`)
	if err != nil {
		log.Printf("closing stale outages: %v", err)
	}
	return s, nil
}

// add folds one reading into the current minute and tracks outages.
func (s *store) add(r Reading) {
	s.mu.Lock()
	defer s.mu.Unlock()

	ts := r.Time / 60000 * 60
	if s.agg != nil && s.agg.ts != ts {
		s.flush()
	}
	if s.agg == nil {
		s.agg = &minuteAgg{ts: ts, wMin: math.Inf(1), wMax: math.Inf(-1), inMin: math.Inf(1), inMax: math.Inf(-1),
			batt: -1, battV: -1, runtime: -1}
	}
	a := s.agg
	dt := 2.0
	if s.lastT > 0 {
		dt = math.Min(float64(r.Time-s.lastT)/1000, 10) // cap gaps (sleep, restarts)
	}
	s.lastT = r.Time
	a.n++
	if r.LoadW >= 0 {
		a.wSum += r.LoadW
		a.wN++
		a.wMin = math.Min(a.wMin, r.LoadW)
		a.wMax = math.Max(a.wMax, r.LoadW)
		a.wh += r.LoadW * dt / 3600
	}
	if r.InputV >= 0 {
		a.inSum += r.InputV
		a.inN++
		a.inMin = math.Min(a.inMin, r.InputV)
		a.inMax = math.Max(a.inMax, r.InputV)
	}
	if r.OutputV >= 0 {
		a.outSum += r.OutputV
		a.outN++
	}
	if r.InputHz >= 0 {
		a.hzSum += r.InputHz
		a.hzN++
	}
	a.batt, a.battV = r.BatteryPct, r.BatteryV
	a.runtime = float64(r.RuntimeSec)
	if r.OnBattery {
		a.onBattS += dt
	}

	switch {
	case r.OnBattery && s.outageID == 0:
		res, err := s.db.Exec(`INSERT INTO outages(start_ms, min_batt, max_w) VALUES(?, ?, ?)`,
			r.Time, nullIfNeg(r.BatteryPct), nullIfNeg(r.LoadW))
		if err == nil {
			s.outageID, _ = res.LastInsertId()
		}
	case r.OnBattery:
		s.db.Exec(`UPDATE outages SET
			min_batt = CASE WHEN ? < 0 THEN min_batt ELSE MIN(COALESCE(min_batt, 1e9), ?) END,
			max_w    = CASE WHEN ? < 0 THEN max_w    ELSE MAX(COALESCE(max_w, -1), ?) END
			WHERE id = ?`, r.BatteryPct, r.BatteryPct, r.LoadW, r.LoadW, s.outageID)
	case s.outageID != 0:
		s.db.Exec(`UPDATE outages SET end_ms = ?, outcome = 'restored' WHERE id = ?`, r.Time, s.outageID)
		s.outageID = 0
	}
}

// markShutdown records that this app is shutting the PC down mid-outage.
func (s *store) markShutdown() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flush()
	if s.outageID != 0 {
		s.db.Exec(`UPDATE outages SET end_ms = ?, outcome = 'shutdown' WHERE id = ?`, time.Now().UnixMilli(), s.outageID)
		s.outageID = 0
	}
}

func (s *store) flush() {
	s.write()
	s.agg = nil
}

// write upserts the current minute without resetting it.
func (s *store) write() {
	a := s.agg
	if a == nil || a.n == 0 {
		return
	}
	avg := func(sum float64, n int) any {
		if n == 0 {
			return nil
		}
		return sum / float64(n)
	}
	fin := func(v float64) any {
		if math.IsInf(v, 0) {
			return nil
		}
		return v
	}
	_, err := s.db.Exec(`INSERT OR REPLACE INTO minutes
		(ts, n, w_avg, w_min, w_max, wh, in_v, in_v_min, in_v_max, out_v, in_hz, batt_pct, batt_v, runtime_s, on_batt_s)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ts, a.n, avg(a.wSum, a.wN), fin(a.wMin), fin(a.wMax), a.wh,
		avg(a.inSum, a.inN), fin(a.inMin), fin(a.inMax), avg(a.outSum, a.outN), avg(a.hzSum, a.hzN),
		nullIfNeg(a.batt), nullIfNeg(a.battV), nullIfNeg(a.runtime), a.onBattS)
	if err != nil {
		log.Printf("saving history: %v", err)
	}
}

func (s *store) close() {
	s.mu.Lock()
	s.flush()
	s.mu.Unlock()
	s.db.Close()
}

func nullIfNeg(v float64) any {
	if v < 0 {
		return nil
	}
	return v
}

// ---- queries for the dashboard ---------------------------------------------

type historyRange struct {
	span, bucket time.Duration
}

var historyRanges = map[string]historyRange{
	"1h":  {time.Hour, time.Minute},
	"24h": {24 * time.Hour, 5 * time.Minute},
	"7d":  {7 * 24 * time.Hour, 30 * time.Minute},
	"30d": {30 * 24 * time.Hour, 2 * time.Hour},
	"1y":  {365 * 24 * time.Hour, 24 * time.Hour},
}

type historySummary struct {
	AvgW      float64 `json:"avgW"`
	PeakW     float64 `json:"peakW"`
	KWh       float64 `json:"kWh"`
	Outages   int     `json:"outages"`
	OnBattS   float64 `json:"onBattS"`
	MinInputV float64 `json:"minInputV"`
	MaxInputV float64 `json:"maxInputV"`
	CoverageS float64 `json:"coverageS"` // seconds of data in range
}

type outageRow struct {
	Start   int64   `json:"start"`
	End     int64   `json:"end"` // 0 = ongoing
	MinBatt float64 `json:"minBatt"`
	MaxW    float64 `json:"maxW"`
	Outcome string  `json:"outcome"`
}

type historyResult struct {
	Range    string         `json:"range"`
	From     int64          `json:"from"`
	To       int64          `json:"to"`
	BucketMs int64          `json:"bucketMs"`
	Points   [][9]*float64  `json:"points"` // t, wAvg, wMin, wMax, inV, inMin, inMax, batt, onBattS
	Summary  historySummary `json:"summary"`
	Outages  []outageRow    `json:"outages"`
}

func (s *store) history(key string) (historyResult, error) {
	s.mu.Lock()
	s.write() // include the minute in progress
	s.mu.Unlock()

	hr, ok := historyRanges[key]
	if !ok {
		hr, key = historyRanges["24h"], "24h"
	}
	now := time.Now()
	from := now.Add(-hr.span).Unix()
	b := int64(hr.bucket / time.Second)
	res := historyResult{Range: key, From: from * 1000, To: now.UnixMilli(), BucketMs: b * 1000}

	rows, err := s.db.Query(`SELECT (ts / ?) * ? AS bt,
			SUM(w_avg * n) / SUM(CASE WHEN w_avg IS NULL THEN 0 ELSE n END), MIN(w_min), MAX(w_max),
			AVG(in_v), MIN(in_v_min), MAX(in_v_max), AVG(batt_pct), SUM(on_batt_s)
		FROM minutes WHERE ts >= ? GROUP BY bt ORDER BY bt`, b, b, from)
	if err != nil {
		return res, err
	}
	for rows.Next() {
		var p [9]sql.NullFloat64
		var t int64
		if err := rows.Scan(&t, &p[1], &p[2], &p[3], &p[4], &p[5], &p[6], &p[7], &p[8]); err != nil {
			rows.Close()
			return res, err
		}
		var pt [9]*float64
		tf := float64(t * 1000)
		pt[0] = &tf
		for i := 1; i < 9; i++ {
			if p[i].Valid {
				v := math.Round(p[i].Float64*10) / 10
				pt[i] = &v
			}
		}
		res.Points = append(res.Points, pt)
	}
	rows.Close()

	var avgW, peakW, wh, onB, minV, maxV, cov sql.NullFloat64
	s.db.QueryRow(`SELECT SUM(w_avg * n) / SUM(CASE WHEN w_avg IS NULL THEN 0 ELSE n END), MAX(w_max), SUM(wh),
			SUM(on_batt_s), MIN(in_v_min), MAX(in_v_max), COUNT(*) * 60
		FROM minutes WHERE ts >= ?`, from).Scan(&avgW, &peakW, &wh, &onB, &minV, &maxV, &cov)
	res.Summary = historySummary{AvgW: math.Round(avgW.Float64), PeakW: peakW.Float64,
		KWh: math.Round(wh.Float64/10) / 100, OnBattS: onB.Float64, MinInputV: minV.Float64,
		MaxInputV: maxV.Float64, CoverageS: cov.Float64}

	orows, err := s.db.Query(`SELECT start_ms, COALESCE(end_ms, 0), COALESCE(min_batt, -1), COALESCE(max_w, -1),
			COALESCE(outcome, 'ongoing')
		FROM outages WHERE COALESCE(end_ms, ?) >= ? ORDER BY start_ms DESC LIMIT 200`, now.UnixMilli(), from*1000)
	if err == nil {
		for orows.Next() {
			var o outageRow
			if orows.Scan(&o.Start, &o.End, &o.MinBatt, &o.MaxW, &o.Outcome) == nil {
				res.Outages = append(res.Outages, o)
			}
		}
		orows.Close()
	}
	res.Summary.Outages = len(res.Outages)
	return res, nil
}
