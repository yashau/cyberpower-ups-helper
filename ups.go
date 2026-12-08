//go:build windows

package main

import (
	"encoding/binary"
	"errors"
	"math"
	"syscall"
	"unsafe"
)

// Reads a USB HID Power Device (usage page 0x84/0x85) directly, for the stats
// Windows' battery driver doesn't surface: load, voltages, frequency, rated power.

var (
	hidDLL                    = syscall.NewLazyDLL("hid.dll")
	cfgmgr32                  = syscall.NewLazyDLL("cfgmgr32.dll")
	procCMGetIfaceListSize    = cfgmgr32.NewProc("CM_Get_Device_Interface_List_SizeW")
	procCMGetIfaceList        = cfgmgr32.NewProc("CM_Get_Device_Interface_ListW")
	procHidGetPreparsedData   = hidDLL.NewProc("HidD_GetPreparsedData")
	procHidFreePreparsedData  = hidDLL.NewProc("HidD_FreePreparsedData")
	procHidPGetCaps           = hidDLL.NewProc("HidP_GetCaps")
	procHidPGetValueCaps      = hidDLL.NewProc("HidP_GetValueCaps")
	procHidGetFeature         = hidDLL.NewProc("HidD_GetFeature")
	procHidPGetUsageValue     = hidDLL.NewProc("HidP_GetUsageValue")
	procHidGetProductString   = hidDLL.NewProc("HidD_GetProductString")
	procHidGetManufacturerStr = hidDLL.NewProc("HidD_GetManufacturerString")
	procHidGetSerialString    = hidDLL.NewProc("HidD_GetSerialNumberString")
	procCloseHandle           = kernel32.NewProc("CloseHandle")
)

var hidInterfaceGUID = syscall.GUID{Data1: 0x4D1E55B2, Data2: 0xF16F, Data3: 0x11CF,
	Data4: [8]byte{0x88, 0xCB, 0x00, 0x11, 0x11, 0x00, 0x00, 0x30}}

const (
	hidpFeature      = 2
	hidpStatusOK     = 0x00110000
	pagePowerDevice  = 0x84
	pageBatterySys   = 0x85
	usageUPS         = 0x04
	collInput        = 0x1A
	collOutput       = 0x1C
	collPowerSummary = 0x24
)

type valueCap struct {
	page, usage, linkUsage, link uint16
	reportID                     byte
	bitSize                      uint16
	logicalMin                   int32
	exponent                     int // decimal exponent applied to the raw value
}

type hidUPS struct {
	h                     syscall.Handle
	prep                  uintptr
	featLen               int
	caps                  []valueCap
	vendor, model, serial string
}

// openUPS finds the first HID device whose top-level collection is a UPS.
func openUPS() (*hidUPS, error) {
	var n uint32
	procCMGetIfaceListSize.Call(uintptr(unsafe.Pointer(&n)), uintptr(unsafe.Pointer(&hidInterfaceGUID)), 0, 0)
	if n == 0 {
		return nil, errors.New("no HID devices")
	}
	buf := make([]uint16, n)
	procCMGetIfaceList.Call(uintptr(unsafe.Pointer(&hidInterfaceGUID)), 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(n), 0)
	start := 0
	for i, c := range buf {
		if c != 0 {
			continue
		}
		if i > start {
			if u := tryOpenUPS(syscall.UTF16ToString(buf[start:i])); u != nil {
				return u, nil
			}
		}
		start = i + 1
	}
	return nil, errors.New("no HID UPS found")
}

func tryOpenUPS(path string) *hidUPS {
	p, _ := syscall.UTF16PtrFromString(path)
	share := uint32(syscall.FILE_SHARE_READ | syscall.FILE_SHARE_WRITE)
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE, share, nil, syscall.OPEN_EXISTING, 0, 0)
	if err != nil {
		if h, err = syscall.CreateFile(p, 0, share, nil, syscall.OPEN_EXISTING, 0, 0); err != nil {
			return nil
		}
	}
	u := &hidUPS{h: h}
	if r, _, _ := procHidGetPreparsedData.Call(uintptr(h), uintptr(unsafe.Pointer(&u.prep))); r == 0 {
		syscall.CloseHandle(h)
		return nil
	}
	var caps [64]byte // HIDP_CAPS
	procHidPGetCaps.Call(u.prep, uintptr(unsafe.Pointer(&caps[0])))
	le := binary.LittleEndian
	if le.Uint16(caps[0:]) != usageUPS || le.Uint16(caps[2:]) != pagePowerDevice {
		u.close()
		return nil
	}
	u.featLen = int(le.Uint16(caps[8:]))
	nv := le.Uint16(caps[60:])
	if nv == 0 || u.featLen == 0 {
		u.close()
		return nil
	}
	raw := make([]byte, 72*int(nv)) // HIDP_VALUE_CAPS is 72 bytes on x64
	procHidPGetValueCaps.Call(hidpFeature, uintptr(unsafe.Pointer(&raw[0])), uintptr(unsafe.Pointer(&nv)), u.prep)
	for i := 0; i < int(nv); i++ {
		c := raw[i*72:]
		if c[12] != 0 { // IsRange: not used by UPS descriptors we care about
			continue
		}
		exp := int(le.Uint32(c[32:]) & 0xF)
		if exp > 7 {
			exp -= 16
		}
		units := le.Uint32(c[36:])
		// Electrical units in HID are CGS-derived (g, cm), which puts volts and
		// watts 10^7 off SI. If the unit involves mass, undo that offset.
		if (units>>8)&0xF != 0 {
			exp -= 7
		}
		u.caps = append(u.caps, valueCap{
			page:       le.Uint16(c[0:]),
			reportID:   c[2],
			link:       le.Uint16(c[6:]),
			linkUsage:  le.Uint16(c[8:]),
			bitSize:    le.Uint16(c[18:]),
			logicalMin: int32(le.Uint32(c[40:])),
			usage:      le.Uint16(c[56:]),
			exponent:   exp,
		})
	}
	u.vendor = hidString(procHidGetManufacturerStr, h)
	u.model = hidString(procHidGetProductString, h)
	u.serial = hidString(procHidGetSerialString, h)
	return u
}

func hidString(proc *syscall.LazyProc, h syscall.Handle) string {
	var b [127]uint16
	if r, _, _ := proc.Call(uintptr(h), uintptr(unsafe.Pointer(&b[0])), unsafe.Sizeof(b)); r == 0 {
		return ""
	}
	return syscall.UTF16ToString(b[:])
}

func (u *hidUPS) close() {
	if u.prep != 0 {
		procHidFreePreparsedData.Call(u.prep)
		u.prep = 0
	}
	if u.h != 0 {
		syscall.CloseHandle(u.h)
		u.h = 0
	}
}

// read fetches every feature report once and decodes the values into r.
// Values the device doesn't report are left untouched (-1).
func (u *hidUPS) read(r *Reading) error {
	reports := map[byte][]byte{}
	ok := 0
	for _, c := range u.caps {
		if _, seen := reports[c.reportID]; seen {
			continue
		}
		buf := make([]byte, u.featLen)
		buf[0] = c.reportID
		if res, _, _ := procHidGetFeature.Call(uintptr(u.h), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf))); res == 0 {
			reports[c.reportID] = nil
			continue
		}
		reports[c.reportID] = buf
		ok++
	}
	if ok == 0 {
		return errors.New("UPS did not answer")
	}
	for _, c := range u.caps {
		buf := reports[c.reportID]
		if buf == nil {
			continue
		}
		var raw uint32
		st, _, _ := procHidPGetUsageValue.Call(hidpFeature, uintptr(c.page), uintptr(c.link), uintptr(c.usage),
			uintptr(unsafe.Pointer(&raw)), u.prep, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		if uint32(st) != hidpStatusOK {
			continue
		}
		v := float64(raw)
		if c.logicalMin < 0 && c.bitSize > 0 && c.bitSize < 32 && raw&(1<<(c.bitSize-1)) != 0 {
			v = float64(int64(raw) - int64(1)<<c.bitSize) // sign-extend
		}
		v *= math.Pow(10, float64(c.exponent))
		u.assign(r, c, v, raw)
	}
	r.Vendor, r.Model, r.Serial = u.vendor, u.model, u.serial
	if r.LoadPct >= 0 && r.RatedW > 0 {
		r.LoadW = math.Round(r.LoadPct / 100 * r.RatedW)
	}
	return nil
}

func (u *hidUPS) assign(r *Reading, c valueCap, v float64, raw uint32) {
	round1 := func(x float64) float64 { return math.Round(x*10) / 10 }
	switch c.page {
	case pagePowerDevice:
		switch c.usage {
		case 0x30: // Voltage
			switch c.linkUsage {
			case collInput:
				r.InputV = round1(v)
			case collOutput:
				r.OutputV = round1(v)
			case collPowerSummary:
				r.BatteryV = round1(v)
			}
		case 0x40: // ConfigVoltage
			switch c.linkUsage {
			case collInput:
				r.NominalInputV = round1(v)
			case collPowerSummary:
				r.NominalBatteryV = round1(v)
			}
		case 0x32: // Frequency
			switch c.linkUsage {
			case collInput:
				r.InputHz = round1(v)
			case collOutput:
				r.OutputHz = round1(v)
			}
		case 0x35: // PercentLoad
			r.LoadPct = v
		case 0x34: // ActivePower (some models report it directly)
			r.LoadW = math.Round(v)
		case 0x44: // ConfigActivePower
			r.RatedW = math.Round(v)
		case 0x53:
			r.TransferLowV = round1(v)
		case 0x54:
			r.TransferHighV = round1(v)
		case 0x58: // Test
			r.SelfTest = map[uint32]string{1: "Passed", 2: "Warning", 3: "Failed", 4: "Aborted", 5: "In progress", 6: "Not run"}[raw]
		case 0x5A: // AudibleAlarmControl
			r.Alarm = map[uint32]string{1: "Disabled", 2: "Enabled", 3: "Muted"}[raw]
		}
	case pageBatterySys:
		switch c.usage {
		case 0x66: // RemainingCapacity
			r.BatteryPct = v
		case 0x68: // RunTimeToEmpty (s)
			r.RuntimeSec = int(v)
		}
	}
}
