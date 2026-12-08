//go:build windows

package main

import (
	"syscall"
	"unsafe"
)

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	user32   = syscall.NewLazyDLL("user32.dll")

	procGetSystemPowerStatus = kernel32.NewProc("GetSystemPowerStatus")
	procCreateMutexW         = kernel32.NewProc("CreateMutexW")
	procMessageBoxW          = user32.NewProc("MessageBoxW")
)

const (
	mbOK            = 0x00000000
	mbYesNo         = 0x00000004
	mbIconWarning   = 0x00000030
	mbIconError     = 0x00000010
	mbDefButton2    = 0x00000100
	mbSystemModal   = 0x00001000
	mbSetForeground = 0x00010000
	mbTopmost       = 0x00040000

	idYes = 6

	errorAlreadyExists = 183
)

// systemPowerStatus mirrors SYSTEM_POWER_STATUS.
type systemPowerStatus struct {
	ACLineStatus        byte // 0 = offline (on battery), 1 = online, 255 = unknown
	BatteryFlag         byte
	BatteryLifePercent  byte // 0-100, 255 = unknown
	SystemStatusFlag    byte
	BatteryLifeTime     uint32 // seconds remaining, 0xFFFFFFFF = unknown
	BatteryFullLifeTime uint32
}

func getPowerStatus() (systemPowerStatus, error) {
	var s systemPowerStatus
	r, _, err := procGetSystemPowerStatus.Call(uintptr(unsafe.Pointer(&s)))
	if r == 0 {
		return s, err
	}
	return s, nil
}

func messageBox(title, text string, flags uint32) int32 {
	t, _ := syscall.UTF16PtrFromString(title)
	m, _ := syscall.UTF16PtrFromString(text)
	r, _, _ := procMessageBoxW.Call(0, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(t)), uintptr(flags))
	return int32(r)
}

// acquireSingleInstance returns false if another instance already holds the mutex.
func acquireSingleInstance(name string) bool {
	n, _ := syscall.UTF16PtrFromString(name)
	h, _, err := procCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(n)))
	if h == 0 {
		return false
	}
	if errno, ok := err.(syscall.Errno); ok && errno == errorAlreadyExists {
		return false
	}
	return true // handle intentionally kept open for the process lifetime
}

var (
	procSendMessageW        = user32.NewProc("SendMessageW")
	procSetWindowPos        = user32.NewProc("SetWindowPos")
	procSetForegroundWindow = user32.NewProc("SetForegroundWindow")
	procGetForegroundWindow = user32.NewProc("GetForegroundWindow")
	procGetWindowThreadPID  = user32.NewProc("GetWindowThreadProcessId")
	procAttachThreadInput   = user32.NewProc("AttachThreadInput")
	procBringWindowToTop    = user32.NewProc("BringWindowToTop")
	procMessageBeep         = user32.NewProc("MessageBeep")
	procKeybdEvent          = user32.NewProc("keybd_event")
	procGetCurrentThreadId  = kernel32.NewProc("GetCurrentThreadId")
)

const (
	hwndTopmost   = ^uintptr(0) // (HWND)-1
	swpNoSize     = 0x0001
	swpNoMove     = 0x0002
	swpShowWindow = 0x0040

	vkMenu         = 0x12
	keyeventfKeyUp = 0x0002
)

// bringToFront activates the window, taking focus from whatever app has it.
// topmost also pins it above all other windows.
func bringToFront(hwnd uintptr, topmost bool) {
	if topmost {
		procSetWindowPos.Call(hwnd, hwndTopmost, 0, 0, 0, 0, swpNoMove|swpNoSize|swpShowWindow)
	}
	fg, _, _ := procGetForegroundWindow.Call()
	if fg != 0 && fg != hwnd {
		fgThread, _, _ := procGetWindowThreadPID.Call(fg, 0)
		cur, _, _ := procGetCurrentThreadId.Call()
		if fgThread != 0 && fgThread != cur {
			procAttachThreadInput.Call(cur, fgThread, 1)
			defer procAttachThreadInput.Call(cur, fgThread, 0)
		}
	}
	procBringWindowToTop.Call(hwnd)
	procSetForegroundWindow.Call(hwnd)
	if now, _, _ := procGetForegroundWindow.Call(); now != hwnd {
		// Windows' foreground lock refused us. A synthetic Alt tap counts as
		// fresh input and lifts the lock for this process.
		procKeybdEvent.Call(vkMenu, 0, 0, 0)
		procKeybdEvent.Call(vkMenu, 0, keyeventfKeyUp, 0)
		procSetForegroundWindow.Call(hwnd)
	}
}
