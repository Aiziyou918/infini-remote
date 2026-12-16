//go:build windows

package gui

import (
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	procEnumDisplayMonitors      = user32DLL.NewProc("EnumDisplayMonitors")
	procGetMonitorInfoW          = user32DLL.NewProc("GetMonitorInfoW")
	procGetDpiForWindow          = user32DLL.NewProc("GetDpiForWindow")
	procSetWindowPos             = user32DLL.NewProc("SetWindowPos")
	procSetWindowRgn             = user32DLL.NewProc("SetWindowRgn")
	procSetWindowDisplayAffinity = user32DLL.NewProc("SetWindowDisplayAffinity")
	procGetWindowDisplayAffinity = user32DLL.NewProc("GetWindowDisplayAffinity")
	procUpdateLayeredWindow      = user32DLL.NewProc("UpdateLayeredWindow")
	procCreateDIBSection         = gdi32DLL.NewProc("CreateDIBSection")
	procCreateRoundRectRgn       = gdi32DLL.NewProc("CreateRoundRectRgn")
	procCreateFontW              = gdi32DLL.NewProc("CreateFontW")
)

const leaseOverlayStyle = wsExTopmost | wsExToolWindow | wsExLayered | wsExNoActivate | wsExTransparent
const leaseOverlayClassName = "InfiniRemoteLeaseOverlay"
const excludeFromCapture = 0x11 // WDA_EXCLUDEFROMCAPTURE

var supportsCaptureExclusion = sync.OnceValue(func() bool {
	return windows.RtlGetVersion().BuildNumber >= 19041
})

type monitorInfo struct {
	Size             uint32
	Bounds, WorkArea winRect
	Flags            uint32
}

type leaseOverlay struct {
	windows []uintptr
	card    *noticeCard
	banner  uintptr

	expires time.Time
	visible bool
	active  bool
}

func (o *leaseOverlay) close() {
	for _, hwnd := range o.windows {
		procDestroyWindow.Call(hwnd)
	}
}

var (
	leaseOverlayClass    = windows.StringToUTF16Ptr(leaseOverlayClassName)
	leaseOverlayTitle    = windows.StringToUTF16Ptr("Infini Remote computer use")
	leaseOverlayRegister = sync.OnceValue(func() error {
		wc := wndClassExW{CbSize: uint32(unsafe.Sizeof(wndClassExW{})), LpfnWndProc: syscall.NewCallback(leaseOverlayProc), LpszClassName: leaseOverlayClass}
		if r, _, err := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
			return fmt.Errorf("register lease overlay: %w", err)
		}
		return nil
	})
	leaseBanners      sync.Map
	leaseRefreshers   sync.Map
	enumLeaseMonitors = syscall.NewCallback(func(monitor, hdc, rect, data uintptr) uintptr {
		monitors := (*[]monitorInfo)(*(*unsafe.Pointer)(unsafe.Pointer(&data)))
		info := monitorInfo{Size: uint32(unsafe.Sizeof(monitorInfo{}))}
		if r, _, _ := procGetMonitorInfoW.Call(monitor, uintptr(unsafe.Pointer(&info))); r != 0 {
			*monitors = append(*monitors, info)
		}
		return 1
	})
)

func createLeaseOverlay(n *usageNotice, mode string) (*leaseOverlay, error) {
	if err := leaseOverlayRegister(); err != nil {
		return nil, err
	}
	var monitors []monitorInfo
	ok, _, err := procEnumDisplayMonitors.Call(0, 0, enumLeaseMonitors, uintptr(unsafe.Pointer(&monitors)))
	runtime.KeepAlive(&monitors)
	if ok == 0 || len(monitors) == 0 {
		return nil, fmt.Errorf("enumerate displays: %v", err)
	}
	card, err := createNoticeCard(n, mode, monitors)
	if err != nil {
		return nil, err
	}
	o := &leaseOverlay{card: card, banner: card.hwnd, windows: []uintptr{card.hwnd}}
	if !n.view().browser {
		for _, monitor := range monitors {
			for _, strip := range glowStrips(monitor.Bounds, card.px(34)) {
				hwnd, err := createGlowStrip(strip, monitor.Bounds)
				if err != nil {
					o.close()
					return nil, err
				}
				o.windows = append(o.windows, hwnd)
			}
		}
	}
	leaseRefreshers.Store(o.banner, o)
	if ok, _, err := procSetTimer.Call(o.banner, 1, 120, 0); ok == 0 {
		o.close()
		return nil, fmt.Errorf("start notice timer: %w", err)
	}
	o.refresh(true)
	return o, nil
}

func createLeaseLayer(rect winRect) (uintptr, error) {
	return createLeaseOverlayWindow(rect, leaseOverlayStyle, 0)
}

func createLeaseOverlayWindow(rect winRect, style, owner uintptr) (uintptr, error) {
	hwnd, _, err := procCreateWindowExW.Call(style, uintptr(unsafe.Pointer(leaseOverlayClass)),
		uintptr(unsafe.Pointer(leaseOverlayTitle)), wsPopup, uintptr(rect.Left), uintptr(rect.Top),
		uintptr(rect.Right-rect.Left), uintptr(rect.Bottom-rect.Top), owner, 0, 0, 0)
	if hwnd == 0 {
		return 0, fmt.Errorf("create lease overlay window: %w", err)
	}
	// The notice is for the person at the desktop. Export its state as
	// metadata and keep application content clear in captured images.
	if supportsCaptureExclusion() {
		procSetWindowDisplayAffinity.Call(hwnd, excludeFromCapture)
	}
	return hwnd, nil
}

func overlayExcludedFromCapture(hwnd uintptr) bool {
	if !supportsCaptureExclusion() {
		return false
	}
	var affinity uint32
	ok, _, _ := procGetWindowDisplayAffinity.Call(hwnd, uintptr(unsafe.Pointer(&affinity)))
	return ok != 0 && affinity == excludeFromCapture
}

func (o *leaseOverlay) refresh(force bool) {
	// Never hide the stop control, including over a fullscreen application.
	// Glows remain click-through and only accompany a physical input lease.
	v := o.card.n.view()
	glow := !o.expires.IsZero() && v.hold == ""
	if force || glow != o.active {
		for _, hwnd := range o.windows[1:] {
			if glow {
				procShowWindow.Call(hwnd, swShowNoActivate)
			} else {
				procShowWindow.Call(hwnd, 0)
			}
		}
		o.active = glow
	}
	o.card.update(v, o.expires, force)
	if !o.visible {
		procShowWindow.Call(o.banner, swShowNoActivate)
		o.visible = true
	}
}

func glowStrips(bounds winRect, thickness int32) []winRect {
	d := min(thickness, (bounds.Right-bounds.Left)/3, (bounds.Bottom-bounds.Top)/3)
	if d <= 0 {
		return nil
	}
	return []winRect{
		{bounds.Left, bounds.Top, bounds.Right, bounds.Top + d},
		{bounds.Left, bounds.Bottom - d, bounds.Right, bounds.Bottom},
		{bounds.Left, bounds.Top + d, bounds.Left + d, bounds.Bottom - d},
		{bounds.Right - d, bounds.Top + d, bounds.Right, bounds.Bottom - d},
	}
}

func fillGlowPixels(pixels []byte, strip, monitor winRect) {
	w, h := strip.Right-strip.Left, strip.Bottom-strip.Top
	thickness := min(w, h)
	for y := int32(0); y < h; y++ {
		for x := int32(0); x < w; x++ {
			sx, sy := strip.Left+x, strip.Top+y
			distance := min(sx-monitor.Left, monitor.Right-1-sx, sy-monitor.Top, monitor.Bottom-1-sy)
			fade := float64(max(0, thickness-distance)) / float64(thickness)
			alpha := fade * fade * 235
			gradient := (0.74*float64(sx-monitor.Left)/float64(monitor.Right-monitor.Left) +
				0.26*float64(sy-monitor.Top)/float64(monitor.Bottom-monitor.Top))
			i := 4 * (y*w + x)
			// UpdateLayeredWindow needs premultiplied BGRA, including transparent inner pixels.
			pixels[i] = byte((224 + (253-224)*gradient) * alpha / 255)
			pixels[i+1] = byte((237 + (140-237)*gradient) * alpha / 255)
			pixels[i+2] = byte((94 + (172-94)*gradient) * alpha / 255)
			pixels[i+3] = byte(alpha)
		}
	}
}

func createGlowStrip(strip, monitor winRect) (uintptr, error) {
	hwnd, err := createLeaseLayer(strip)
	if err != nil {
		return 0, err
	}
	dc, _, err := procCreateCompatibleDC.Call(0)
	if dc == 0 {
		procDestroyWindow.Call(hwnd)
		return 0, fmt.Errorf("prepare lease glow: %w", err)
	}
	defer procDeleteDC.Call(dc)
	w, h := strip.Right-strip.Left, strip.Bottom-strip.Top
	info := bitmapInfo{BmiHeader: bitmapInfoHeader{
		BiSize: uint32(unsafe.Sizeof(bitmapInfoHeader{})), BiWidth: w, BiHeight: -h, BiPlanes: 1, BiBitCount: 32,
	}}
	var data *byte
	bitmap, _, err := procCreateDIBSection.Call(dc, uintptr(unsafe.Pointer(&info)), dibRGBColors,
		uintptr(unsafe.Pointer(&data)), 0, 0)
	if bitmap == 0 {
		procDestroyWindow.Call(hwnd)
		return 0, fmt.Errorf("create lease glow bitmap: %w", err)
	}
	defer procDeleteObject.Call(bitmap)
	if data == nil {
		procDestroyWindow.Call(hwnd)
		return 0, fmt.Errorf("lease glow bitmap has no pixel buffer")
	}
	old, _, _ := procSelectObject.Call(dc, bitmap)
	if old == 0 || old == ^uintptr(0) {
		procDestroyWindow.Call(hwnd)
		return 0, fmt.Errorf("select lease glow bitmap")
	}
	defer procSelectObject.Call(dc, old)
	fillGlowPixels(unsafe.Slice(data, int(w)*int(h)*4), strip, monitor)
	point, size, source := winPoint{strip.Left, strip.Top}, winPoint{w, h}, winPoint{}
	blend := [4]byte{0, 0, 255, 1}
	if ok, _, err := procUpdateLayeredWindow.Call(hwnd, 0, uintptr(unsafe.Pointer(&point)), uintptr(unsafe.Pointer(&size)),
		dc, uintptr(unsafe.Pointer(&source)), 0, uintptr(unsafe.Pointer(&blend)), 2); ok == 0 {
		procDestroyWindow.Call(hwnd)
		return 0, fmt.Errorf("show lease glow: %w", err)
	}
	return hwnd, nil
}
