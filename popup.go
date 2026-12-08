//go:build windows

package main

import (
	_ "embed"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/jchv/go-webview2"
)

// A frameless, always-on-top WebView2 window (the same Chromium engine
// Electron uses, already part of Windows 11) rendering ui/popup.html.

//go:embed ui/popup.html
var popupHTML string

type popupConfig struct {
	Mode   string `json:"mode"`   // "first" or "final"
	LostAt string `json:"lostAt"` // e.g. "9:18 PM"
	Since  int64  `json:"since"`  // unix ms when mains power was lost
	Retry  string `json:"retry"`  // e.g. "2 min"
}

// popupReading supplies the live numbers shown in the popup (set by main).
var popupReading func() Reading

type popup struct {
	result    chan string // "shutdown" or "remind"
	cancelled atomic.Bool
	mu        sync.Mutex
	w         webview2.WebView
	hwnd      uintptr
	closed    bool
}

// showPopup opens the window on its own OS thread and returns immediately.
func showPopup(cfg popupConfig) *popup {
	p := &popup{result: make(chan string, 1)}
	go func() {
		// Never unlocked: the thread exits with the goroutine, so no stray
		// WM_QUIT from this window's message loop can reach a later popup.
		runtime.LockOSThread()
		p.result <- p.run(cfg)
	}()
	return p
}

// cancel closes the window without its answer being acted on (power restored).
func (p *popup) cancel() {
	p.cancelled.Store(true)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.w != nil && !p.closed {
		p.w.Dispatch(p.close)
	}
}

// close must run on the window's thread.
func (p *popup) close() {
	p.mu.Lock()
	p.closed = true
	hwnd := p.hwnd
	p.mu.Unlock()
	allowClose(hwnd)
	procDestroyWindow.Call(hwnd) // WM_DESTROY ends the webview's message loop
}

func (p *popup) run(cfg popupConfig) string {
	cfgJSON, _ := json.Marshal(cfg)
	html := strings.Replace(popupHTML, "/*CFG*/{}", string(cfgJSON), 1)

	w := webview2.NewWithOptions(webview2.WebViewOptions{
		DataPath:  filepath.Join(os.Getenv("LOCALAPPDATA"), "ups-helper", "webview2"),
		AutoFocus: true,
		// Created tiny; it stays hidden until the page reports its size.
		WindowOptions: webview2.WindowOptions{Title: appTitle, Width: 1, Height: 1, IconId: 1},
	})
	if w == nil {
		log.Println("WebView2 unavailable, falling back to a message box")
		return fallbackPrompt(cfg)
	}
	hwnd := uintptr(w.Window())
	procShowWindow.Call(hwnd, swHide)
	makeFrameless(hwnd)

	p.mu.Lock()
	p.w, p.hwnd = w, hwnd
	cancelled := p.cancelled.Load()
	p.mu.Unlock()
	if cancelled {
		p.close()
	}

	var choice string
	_ = w.Bind("battery", func() Reading { return popupReading() })
	_ = w.Bind("ready", func(width, height int) {
		// Size for the page at the window's DPI, centre on the work area,
		// give WebView2 a moment to paint at the new size, then show.
		placeCentered(hwnd, width, height)
		go func() {
			time.Sleep(120 * time.Millisecond)
			w.Dispatch(func() {
				procSetWindowPos.Call(hwnd, hwndTopmost, 0, 0, 0, 0, swpNoMove|swpNoSize|swpShowWindow)
				bringToFront(hwnd, true)
				// The webview moves keyboard focus into the page on WM_ACTIVATE
				// (AutoFocus); send one explicitly in case activation happened
				// while the window was still hidden.
				procSendMessageW.Call(hwnd, wmActivate, waActive, 0)
				w.Eval(`document.querySelector("body.final") ? document.getElementById("shutdown").focus() : document.getElementById("remind").focus()`)
				procMessageBeep.Call(mbIconWarning)
			})
		}()
	})
	_ = w.Bind("drag", func() {
		procReleaseCapture.Call()
		procSendMessageW.Call(hwnd, wmNCLButtonDown, htCaption, 0)
	})
	_ = w.Bind("choose", func(action string) {
		choice = action
		w.Dispatch(p.close)
	})

	w.SetHtml(html)
	w.Run()
	return choice
}

// fallbackPrompt is used only if the WebView2 runtime is missing.
func fallbackPrompt(cfg popupConfig) string {
	if cfg.Mode == "final" {
		messageBox(appTitle, "The PC is still on battery power and needs to shut down.\n\nPress OK to shut down.",
			mbOK|mbIconError|mbSystemModal|mbSetForeground|mbTopmost)
		return "shutdown"
	}
	if messageBox(appTitle, "Mains power was lost at "+cfg.LostAt+".\n\nShut down now? (No asks again in "+cfg.Retry+".)",
		mbYesNo|mbIconWarning|mbDefButton2|mbSystemModal|mbSetForeground|mbTopmost) == idYes {
		return "shutdown"
	}
	return "remind"
}

// ---- window chrome -------------------------------------------------------

var (
	dwmapi                       = syscall.NewLazyDLL("dwmapi.dll")
	procDwmSetWindowAttribute    = dwmapi.NewProc("DwmSetWindowAttribute")
	procDwmExtendFrameIntoClient = dwmapi.NewProc("DwmExtendFrameIntoClientArea")
	procSetWindowLongPtrW        = user32.NewProc("SetWindowLongPtrW")
	procCallWindowProcW          = user32.NewProc("CallWindowProcW")
	procDefWindowProcW           = user32.NewProc("DefWindowProcW")
	procDestroyWindow            = user32.NewProc("DestroyWindow")
	procShowWindow               = user32.NewProc("ShowWindow")
	procReleaseCapture           = user32.NewProc("ReleaseCapture")
	procGetDpiForWindow          = user32.NewProc("GetDpiForWindow")
	procMonitorFromWindow        = user32.NewProc("MonitorFromWindow")
	procGetMonitorInfoW          = user32.NewProc("GetMonitorInfoW")
	procGetCursorPos             = user32.NewProc("GetCursorPos")
	procMonitorFromPoint         = user32.NewProc("MonitorFromPoint")
	subclassProc                 = syscall.NewCallback(popupWndProc)
	subclassMu                   sync.Mutex
	origProcs                    = map[uintptr]uintptr{}
	closable                     = map[uintptr]bool{}
)

const (
	gwlStyle    = ^uintptr(15) // -16
	gwlpWndProc = ^uintptr(3)  // -4

	wsPopup        = 0x80000000
	wsThickFrame   = 0x00040000
	wsClipChildren = 0x02000000

	swHide          = 0
	swpFrameChanged = 0x0020
	swpNoZOrder     = 0x0004
	swpNoActivate   = 0x0010

	wmClose         = 0x0010
	wmNCCalcSize    = 0x0083
	wmNCHitTest     = 0x0084
	wmNCLButtonDown = 0x00A1
	wmNCDestroy     = 0x0082
	wmActivate      = 0x0006
	waActive        = 1
	htClient        = 1
	htCaption       = 2

	dwmwaUseImmersiveDarkMode = 20
	dwmwaCornerPreference     = 33
	dwmwcpRound               = 2

	monitorDefaultToNearest = 2
)

// makeFrameless removes the title bar and borders while keeping the Windows 11
// drop shadow and rounded corners (a thick-frame popup whose non-client area
// is collapsed in WM_NCCALCSIZE).
func makeFrameless(hwnd uintptr) {
	subclassMu.Lock()
	orig, _, _ := procSetWindowLongPtrW.Call(hwnd, gwlpWndProc, subclassProc)
	origProcs[hwnd] = orig
	subclassMu.Unlock()

	procSetWindowLongPtrW.Call(hwnd, gwlStyle, wsPopup|wsThickFrame|wsClipChildren)
	pref := uint32(dwmwcpRound)
	procDwmSetWindowAttribute.Call(hwnd, dwmwaCornerPreference, uintptr(unsafe.Pointer(&pref)), 4)
	dark := uint32(1)
	procDwmSetWindowAttribute.Call(hwnd, dwmwaUseImmersiveDarkMode, uintptr(unsafe.Pointer(&dark)), 4)
	margins := [4]int32{0, 0, 0, 1} // lets DWM draw the shadow
	procDwmExtendFrameIntoClient.Call(hwnd, uintptr(unsafe.Pointer(&margins)))
	procSetWindowPos.Call(hwnd, 0, 0, 0, 0, 0, swpFrameChanged|swpNoMove|swpNoSize|swpNoZOrder|swpNoActivate)
}

func allowClose(hwnd uintptr) {
	subclassMu.Lock()
	closable[hwnd] = true
	subclassMu.Unlock()
}

func popupWndProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	subclassMu.Lock()
	orig := origProcs[hwnd]
	canClose := closable[hwnd]
	if msg == wmNCDestroy {
		delete(origProcs, hwnd)
		delete(closable, hwnd)
	}
	subclassMu.Unlock()

	switch msg {
	case wmNCCalcSize:
		if wParam != 0 {
			return 0 // client area = whole window
		}
	case wmNCHitTest:
		return htClient // no resize borders
	case wmClose:
		if !canClose {
			return 0 // Alt+F4 must not dismiss the prompt
		}
	}
	if orig == 0 {
		r, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
		return r
	}
	r, _, _ := procCallWindowProcW.Call(orig, hwnd, msg, wParam, lParam)
	return r
}

type rect struct{ Left, Top, Right, Bottom int32 }

type monitorInfo struct {
	Size    uint32
	Monitor rect
	Work    rect
	Flags   uint32
}

// placeCentered sizes the window to w×h CSS pixels and centres it on the
// monitor under the mouse cursor.
func placeCentered(hwnd uintptr, w, h int) { placeWindow(hwnd, w, h, false) }

// placeCenteredMax is placeCentered, shrunk to fit 92% of the work area. Returns the DPI.
func placeCenteredMax(hwnd uintptr, w, h int) uintptr { return placeWindow(hwnd, w, h, true) }

func placeWindow(hwnd uintptr, w, h int, fit bool) uintptr {
	var pt struct{ X, Y int32 }
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	mon, _, _ := procMonitorFromPoint.Call(uintptr(uint32(pt.X))|uintptr(uint32(pt.Y))<<32, monitorDefaultToNearest)
	mi := monitorInfo{Size: uint32(unsafe.Sizeof(monitorInfo{}))}
	procGetMonitorInfoW.Call(mon, uintptr(unsafe.Pointer(&mi)))

	// Move onto that monitor first so GetDpiForWindow reports its DPI.
	procSetWindowPos.Call(hwnd, 0, uintptr(mi.Work.Left), uintptr(mi.Work.Top), 1, 1, swpNoZOrder|swpNoActivate)
	dpi, _, _ := procGetDpiForWindow.Call(hwnd)
	if dpi == 0 {
		dpi = 96
	}
	pw, ph := int32(w*int(dpi)/96), int32(h*int(dpi)/96)
	if fit {
		pw = min(pw, (mi.Work.Right-mi.Work.Left)*92/100)
		ph = min(ph, (mi.Work.Bottom-mi.Work.Top)*92/100)
	}
	x := mi.Work.Left + (mi.Work.Right-mi.Work.Left-pw)/2
	y := mi.Work.Top + (mi.Work.Bottom-mi.Work.Top-ph)/2
	procSetWindowPos.Call(hwnd, 0, uintptr(x), uintptr(y), uintptr(pw), uintptr(ph), swpNoZOrder|swpNoActivate)
	return dpi
}
