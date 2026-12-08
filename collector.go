//go:build windows

package main

import (
	"log"
	"sync"
	"time"
)

// Reading is one snapshot of the UPS. Numeric fields are -1 when unknown.
type Reading struct {
	Time            int64   `json:"t"` // unix ms
	Connected       bool    `json:"connected"`
	OnBattery       bool    `json:"onBattery"`
	BatteryPct      float64 `json:"batteryPct"`
	RuntimeSec      int     `json:"runtimeSec"`
	BatteryV        float64 `json:"batteryV"`
	NominalBatteryV float64 `json:"nominalBatteryV"`
	InputV          float64 `json:"inputV"`
	NominalInputV   float64 `json:"nominalInputV"`
	InputHz         float64 `json:"inputHz"`
	OutputV         float64 `json:"outputV"`
	OutputHz        float64 `json:"outputHz"`
	LoadPct         float64 `json:"loadPct"`
	LoadW           float64 `json:"loadW"`
	RatedW          float64 `json:"ratedW"`
	TransferLowV    float64 `json:"transferLowV"`
	TransferHighV   float64 `json:"transferHighV"`
	SelfTest        string  `json:"selfTest"`
	Alarm           string  `json:"alarm"`
	Vendor          string  `json:"vendor"`
	Model           string  `json:"model"`
	Serial          string  `json:"serial"`
	Source          string  `json:"source"` // "usb-hid" or "windows"
}

func blankReading() Reading {
	return Reading{BatteryPct: -1, RuntimeSec: -1, BatteryV: -1, NominalBatteryV: -1, InputV: -1,
		NominalInputV: -1, InputHz: -1, OutputV: -1, OutputHz: -1, LoadPct: -1, LoadW: -1, RatedW: -1,
		TransferLowV: -1, TransferHighV: -1}
}

// LivePoint is a compact 2-second sample for the live chart: [t, W, inV, batt%, onBattery].
type LivePoint [5]float64

const (
	sampleEvery = 2 * time.Second
	liveWindow  = 15 * time.Minute
)

type collector struct {
	simulate bool
	store    *store

	mu      sync.RWMutex
	latest  Reading
	live    []LivePoint
	dev     *hidUPS
	nextTry time.Time
}

func newCollector(st *store, simulate bool) *collector {
	return &collector{store: st, simulate: simulate, latest: blankReading()}
}

func (c *collector) Latest() Reading {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.latest
}

func (c *collector) Live(window time.Duration) []LivePoint {
	c.mu.RLock()
	defer c.mu.RUnlock()
	cut := float64(time.Now().Add(-window).UnixMilli())
	out := make([]LivePoint, 0, len(c.live))
	for _, p := range c.live {
		if p[0] >= cut {
			out = append(out, p)
		}
	}
	return out
}

// run samples forever; call in its own goroutine.
func (c *collector) run() {
	c.sample()
	t := time.NewTicker(sampleEvery)
	for range t.C {
		c.sample()
	}
}

func (c *collector) sample() {
	r := blankReading()
	r.Time = time.Now().UnixMilli()

	// Windows' view: authoritative for "on battery", fallback for charge/runtime.
	if ps, err := getPowerStatus(); err == nil {
		r.OnBattery = ps.ACLineStatus == 0
		if ps.BatteryLifePercent <= 100 {
			r.BatteryPct = float64(ps.BatteryLifePercent)
		}
		if ps.BatteryLifeTime != 0xFFFFFFFF {
			r.RuntimeSec = int(ps.BatteryLifeTime)
		}
		r.Source = "windows"
		r.Connected = ps.BatteryFlag != 128 // 128 = no system battery
	}

	if c.dev == nil && time.Now().After(c.nextTry) {
		dev, err := openUPS()
		if err != nil {
			c.nextTry = time.Now().Add(15 * time.Second)
		} else {
			log.Printf("connected to %s %s over USB HID", dev.vendor, dev.model)
			c.dev = dev
		}
	}
	if c.dev != nil {
		winOnBattery := r.OnBattery
		if err := c.dev.read(&r); err != nil {
			log.Printf("UPS read failed, reconnecting: %v", err)
			c.dev.close()
			c.dev = nil
		} else {
			r.Source = "usb-hid"
			r.Connected = true
			r.OnBattery = winOnBattery
		}
	}
	if c.simulate {
		r.OnBattery = true
	}

	c.mu.Lock()
	c.latest = r
	onb := 0.0
	if r.OnBattery {
		onb = 1
	}
	c.live = append(c.live, LivePoint{float64(r.Time), r.LoadW, r.InputV, r.BatteryPct, onb})
	cut := float64(time.Now().Add(-liveWindow).UnixMilli())
	i := 0
	for i < len(c.live) && c.live[i][0] < cut {
		i++
	}
	c.live = c.live[i:]
	c.mu.Unlock()

	if c.store != nil && !c.simulate {
		c.store.add(r)
	}
}
