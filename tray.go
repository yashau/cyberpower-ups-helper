//go:build windows

package main

import (
	"log"
	"runtime"
	"sync"
	"syscall"
	"unsafe"
)

// Notification-area icon: live tooltip, left click opens the dashboard,
// right click shows a menu. Runs its own hidden window and message loop.

var (
	shell32                      = syscall.NewLazyDLL("shell32.dll")
	uxtheme                      = syscall.NewLazyDLL("uxtheme.dll")
	procShellNotifyIconW         = shell32.NewProc("Shell_NotifyIconW")
	procLoadIconMetric           = comctl32.NewProc("LoadIconMetric")
	procGetModuleHandleW         = kernel32.NewProc("GetModuleHandleW")
	procGetProcAddress           = kernel32.NewProc("GetProcAddress")
	procRegisterClassExW         = user32.NewProc("RegisterClassExW")
	procCreateWindowExW          = user32.NewProc("CreateWindowExW")
	procGetMessageW              = user32.NewProc("GetMessageW")
	procTranslateMessage         = user32.NewProc("TranslateMessage")
	procDispatchMessageW         = user32.NewProc("DispatchMessageW")
	procPostMessageW             = user32.NewProc("PostMessageW")
	procPostQuitMessage          = user32.NewProc("PostQuitMessage")
	procSetTimer                 = user32.NewProc("SetTimer")
	procRegisterWindowMsgW       = user32.NewProc("RegisterWindowMessageW")
	procCreatePopupMenu          = user32.NewProc("CreatePopupMenu")
	procAppendMenuW              = user32.NewProc("AppendMenuW")
	procTrackPopupMenu           = user32.NewProc("TrackPopupMenu")
	procDestroyMenu              = user32.NewProc("DestroyMenu")
	procSetMenuDefaultItem       = user32.NewProc("SetMenuDefaultItem")
	procFindWindowW              = user32.NewProc("FindWindowW")
	procAllowSetForegroundWindow = user32.NewProc("AllowSetForegroundWindow")
	comctl32                     = syscall.NewLazyDLL("comctl32.dll")
)

const (
	trayClass = "UPSHelperTray"

	wmApp           = 0x8000
	wmTrayCallback  = wmApp + 1
	wmOpenDashboard = wmApp + 2 // also posted by a second instance
	wmTrayNotify    = wmApp + 3
	wmTimer         = 0x0113
	wmCommand       = 0x0111
	wmContextMenu   = 0x007B
	wmNull          = 0x0000
	ninSelect       = 0x0400
	ninKeySelect    = 0x0401

	nimAdd        = 0
	nimModify     = 1
	nimDelete     = 2
	nimSetVersion = 4
	nifMessage    = 0x01
	nifIcon       = 0x02
	nifTip        = 0x04
	nifInfo       = 0x10
	nifShowTip    = 0x80
	niifUser      = 0x04
	niifLargeIcon = 0x20

	mfString     = 0x0000
	mfGrayed     = 0x0001
	mfSeparator  = 0x0800
	tpmRightBtn  = 0x0002
	tpmBottomAln = 0x0020
	tpmReturnCmd = 0x0100

	cmdOpen = 1
	cmdQuit = 2
)

type notifyIconData struct {
	CbSize           uint32
	HWnd             uintptr
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	HIcon            uintptr
	SzTip            [128]uint16
	DwState          uint32
	DwStateMask      uint32
	SzInfo           [256]uint16
	UVersion         uint32
	SzInfoTitle      [64]uint16
	DwInfoFlags      uint32
	GuidItem         syscall.GUID
	HBalloonIcon     uintptr
}

type wndClassEx struct {
	Size       uint32
	Style      uint32
	WndProc    uintptr
	ClsExtra   int32
	WndExtra   int32
	Instance   uintptr
	Icon       uintptr
	Cursor     uintptr
	Background uintptr
	MenuName   *uint16
	ClassName  *uint16
	IconSm     uintptr
}

type winMsg struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      [2]int32
	Private uint32
}

type tray struct {
	// status returns the tooltip/menu header text and whether we're on battery.
	status func() (tip string, onBattery bool)
	onOpen func()
	onQuit func()

	hwnd           uintptr
	iconNormal     uintptr
	iconBattery    uintptr
	taskbarCreated uintptr
	lastBattery    bool

	mu      sync.Mutex
	pending [][2]string // queued balloon notifications
}

var theTray *tray

// signalRunningInstance asks an already-running copy to open its dashboard.
func signalRunningInstance() bool {
	cls, _ := syscall.UTF16PtrFromString(trayClass)
	hwnd, _, _ := procFindWindowW.Call(uintptr(unsafe.Pointer(cls)), 0)
	if hwnd == 0 {
		return false
	}
	// We were just launched by the user, so we may take the foreground; pass
	// that right on so the running instance can bring its dashboard forward.
	var pid uint32
	procGetWindowThreadPID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	procAllowSetForegroundWindow.Call(uintptr(pid))
	procPostMessageW.Call(hwnd, wmOpenDashboard, 0, 0)
	return true
}

// run creates the icon and pumps messages until quit; call on its own goroutine.
func (t *tray) run() {
	runtime.LockOSThread()
	theTray = t
	enableDarkMenus()

	inst, _, _ := procGetModuleHandleW.Call(0)
	cls, _ := syscall.UTF16PtrFromString(trayClass)
	wc := wndClassEx{WndProc: syscall.NewCallback(trayWndProc), Instance: inst, ClassName: cls}
	wc.Size = uint32(unsafe.Sizeof(wc))
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	title, _ := syscall.UTF16PtrFromString(appTitle)
	t.hwnd, _, _ = procCreateWindowExW.Call(0, uintptr(unsafe.Pointer(cls)), uintptr(unsafe.Pointer(title)),
		0, 0, 0, 0, 0, 0, 0, inst, 0)
	if t.hwnd == 0 {
		log.Println("tray: could not create window")
		return
	}
	tc, _ := syscall.UTF16PtrFromString("TaskbarCreated")
	t.taskbarCreated, _, _ = procRegisterWindowMsgW.Call(uintptr(unsafe.Pointer(tc)))

	procLoadIconMetric.Call(inst, 1, 0, uintptr(unsafe.Pointer(&t.iconNormal)))  // LIM_SMALL
	procLoadIconMetric.Call(inst, 2, 0, uintptr(unsafe.Pointer(&t.iconBattery))) // LIM_SMALL
	t.add()
	procSetTimer.Call(t.hwnd, 1, 2000, 0)

	var m winMsg
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
	t.remove()
}

func (t *tray) data() notifyIconData {
	d := notifyIconData{HWnd: t.hwnd, UID: 1}
	d.CbSize = uint32(unsafe.Sizeof(d))
	return d
}

func (t *tray) add() {
	d := t.data()
	d.UFlags = nifMessage | nifIcon | nifTip | nifShowTip
	d.UCallbackMessage = wmTrayCallback
	tip, onb := t.status()
	t.lastBattery = onb
	d.HIcon = t.icon(onb)
	copyUTF16(d.SzTip[:], tip)
	procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&d)))
	d.UVersion = 4 // NOTIFYICON_VERSION_4
	procShellNotifyIconW.Call(nimSetVersion, uintptr(unsafe.Pointer(&d)))
}

func (t *tray) refresh() {
	d := t.data()
	d.UFlags = nifTip | nifShowTip | nifIcon
	tip, onb := t.status()
	t.lastBattery = onb
	d.HIcon = t.icon(onb)
	copyUTF16(d.SzTip[:], tip)
	procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&d)))
}

func (t *tray) remove() {
	d := t.data()
	procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&d)))
}

func (t *tray) icon(onBattery bool) uintptr {
	if onBattery && t.iconBattery != 0 {
		return t.iconBattery
	}
	return t.iconNormal
}

// notify shows a Windows notification from the tray icon. Safe from any goroutine.
func (t *tray) notify(title, text string) {
	if t == nil || t.hwnd == 0 {
		return
	}
	t.mu.Lock()
	t.pending = append(t.pending, [2]string{title, text})
	t.mu.Unlock()
	procPostMessageW.Call(t.hwnd, wmTrayNotify, 0, 0)
}

// quit removes the icon and ends the tray's message loop. Safe from any goroutine.
func (t *tray) quit() {
	if t != nil && t.hwnd != 0 {
		procPostMessageW.Call(t.hwnd, wmClose, 0, 0)
	}
}

func (t *tray) showMenu() {
	menu, _, _ := procCreatePopupMenu.Call()
	defer procDestroyMenu.Call(menu)
	tip, _ := t.status()
	header := tip
	for i, c := range tip { // first line is the app name; show the stats line instead
		if c == '\n' {
			header = tip[i+1:]
			break
		}
	}
	appendMenu(menu, mfString|mfGrayed, 0, firstLine(header))
	appendMenu(menu, mfSeparator, 0, "")
	appendMenu(menu, mfString, cmdOpen, "Open dashboard")
	appendMenu(menu, mfSeparator, 0, "")
	appendMenu(menu, mfString, cmdQuit, "Quit UPS Helper")
	procSetMenuDefaultItem.Call(menu, cmdOpen, 0)

	var pt [2]int32
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	procSetForegroundWindow.Call(t.hwnd) // required so the menu closes when clicking away
	cmd, _, _ := procTrackPopupMenu.Call(menu, tpmRightBtn|tpmBottomAln|tpmReturnCmd,
		uintptr(pt[0]), uintptr(pt[1]), 0, t.hwnd, 0)
	procPostMessageW.Call(t.hwnd, wmNull, 0, 0)
	switch cmd {
	case cmdOpen:
		t.onOpen()
	case cmdQuit:
		t.onQuit()
	}
}

func trayWndProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	t := theTray
	if t != nil && t.taskbarCreated != 0 && msg == t.taskbarCreated {
		t.add() // Explorer restarted
		return 0
	}
	switch msg {
	case wmTrayCallback:
		switch lParam & 0xFFFF {
		case ninSelect, ninKeySelect:
			t.onOpen()
		case wmContextMenu:
			t.showMenu()
		}
		return 0
	case wmOpenDashboard:
		t.onOpen()
		return 0
	case wmTimer:
		t.refresh()
		return 0
	case wmTrayNotify:
		t.mu.Lock()
		q := t.pending
		t.pending = nil
		t.mu.Unlock()
		for _, n := range q {
			d := t.data()
			d.UFlags = nifInfo
			d.DwInfoFlags = niifUser | niifLargeIcon
			d.HBalloonIcon = t.icon(t.lastBattery)
			copyUTF16(d.SzInfoTitle[:], n[0])
			copyUTF16(d.SzInfo[:], n[1])
			procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&d)))
		}
		return 0
	case wmClose:
		t.remove()
		procDestroyWindow.Call(hwnd)
		return 0
	case 0x0002: // WM_DESTROY
		procPostQuitMessage.Call(0)
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return r
}

func appendMenu(menu uintptr, flags uint32, id uintptr, text string) {
	var p *uint16
	if text != "" {
		p, _ = syscall.UTF16PtrFromString(text)
	}
	procAppendMenuW.Call(menu, uintptr(flags), id, uintptr(unsafe.Pointer(p)))
}

func copyUTF16(dst []uint16, s string) {
	u, _ := syscall.UTF16FromString(s)
	if len(u) > len(dst) {
		u = u[:len(dst)]
		u[len(u)-1] = 0
	}
	copy(dst, u)
}

func firstLine(s string) string {
	for i, c := range s {
		if c == '\n' {
			return s[:i]
		}
	}
	return s
}

// enableDarkMenus opts this process into dark context menus when Windows is
// in dark mode (uxtheme ordinals 135/136; undocumented but used widely).
func enableDarkMenus() {
	if err := uxtheme.Load(); err != nil {
		return
	}
	h := uxtheme.Handle()
	setMode, _, _ := procGetProcAddress.Call(h, 135)
	flush, _, _ := procGetProcAddress.Call(h, 136)
	if setMode != 0 {
		syscall.SyscallN(setMode, 1) // AllowDark
	}
	if flush != 0 {
		syscall.SyscallN(flush)
	}
}
