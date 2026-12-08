//go:build windows

package main

import (
	_ "embed"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"github.com/jchv/go-webview2"
	"golang.org/x/sys/windows/registry"
)

//go:embed ui/dashboard.html
var dashboardHTML string

type snapshot struct {
	Reading Reading     `json:"reading"`
	Live    []LivePoint `json:"live"`
}

// dashboardWindow is a single, re-openable WebView2 window. Closing it
// destroys the webview (no memory held while it's not on screen).
type dashboardWindow struct {
	col   *collector
	store *store

	mu      sync.Mutex
	w       webview2.WebView
	hwnd    uintptr
	opening bool
}

// open shows the dashboard, or brings it forward if it's already open.
func (d *dashboardWindow) open() {
	d.mu.Lock()
	if d.w != nil {
		w, hwnd := d.w, d.hwnd
		d.mu.Unlock()
		w.Dispatch(func() {
			procShowWindow.Call(hwnd, swRestore)
			bringToFront(hwnd, false)
		})
		return
	}
	if d.opening {
		d.mu.Unlock()
		return
	}
	d.opening = true
	d.mu.Unlock()

	go func() {
		runtime.LockOSThread() // never unlocked: see showPopup
		d.run()
		d.mu.Lock()
		d.w, d.hwnd, d.opening = nil, 0, false
		d.mu.Unlock()
	}()
}

func (d *dashboardWindow) run() {
	w := webview2.NewWithOptions(webview2.WebViewOptions{
		DataPath:      filepath.Join(os.Getenv("LOCALAPPDATA"), "ups-helper", "webview2"),
		AutoFocus:     true,
		WindowOptions: webview2.WindowOptions{Title: appTitle, Width: 1, Height: 1, IconId: 1},
	})
	if w == nil {
		log.Println("dashboard: WebView2 unavailable")
		messageBox(appTitle, "The dashboard needs the Microsoft Edge WebView2 Runtime, which wasn't found.", mbOK|mbIconError)
		return
	}
	hwnd := uintptr(w.Window())
	procShowWindow.Call(hwnd, swHide)
	styleCaption(hwnd)

	_ = w.Bind("getSnapshot", func() snapshot {
		return snapshot{Reading: d.col.Latest(), Live: d.col.Live(10 * time.Minute)}
	})
	_ = w.Bind("getHistory", func(rangeKey string) (historyResult, error) {
		if d.store == nil {
			return historyResult{Range: rangeKey}, nil
		}
		return d.store.history(rangeKey)
	})
	var shown bool
	_ = w.Bind("appReady", func() {
		if shown {
			return
		}
		shown = true
		dpi := placeCenteredMax(hwnd, 1320, 860)
		w.SetSize(960*int(dpi)/96, 640*int(dpi)/96, webview2.HintMin)
		go func() {
			time.Sleep(150 * time.Millisecond) // let WebView2 paint at the final size
			w.Dispatch(func() {
				procShowWindow.Call(hwnd, swShow)
				bringToFront(hwnd, false)
			})
		}()
	})

	d.mu.Lock()
	d.w, d.hwnd = w, hwnd
	d.mu.Unlock()

	w.SetHtml(dashboardHTML)
	w.Run()
}

// styleCaption colours the native title bar to match the page background.
func styleCaption(hwnd uintptr) {
	light := false
	if k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`, registry.QUERY_VALUE); err == nil {
		if v, _, err := k.GetIntegerValue("AppsUseLightTheme"); err == nil && v == 1 {
			light = true
		}
		k.Close()
	}
	dark, caption, text := uint32(1), uint32(0x00161211), uint32(0x00EFEFEF) // COLORREF is 0x00BBGGRR
	if light {
		dark, caption, text = 0, 0x00F7F5F4, 0x00191919
	}
	procDwmSetWindowAttribute.Call(hwnd, dwmwaUseImmersiveDarkMode, uintptr(unsafe.Pointer(&dark)), 4)
	procDwmSetWindowAttribute.Call(hwnd, dwmwaCaptionColor, uintptr(unsafe.Pointer(&caption)), 4)
	procDwmSetWindowAttribute.Call(hwnd, dwmwaTextColor, uintptr(unsafe.Pointer(&text)), 4)
}

const (
	swShow    = 5
	swRestore = 9

	dwmwaCaptionColor = 35
	dwmwaTextColor    = 36
)
