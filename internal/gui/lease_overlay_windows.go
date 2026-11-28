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
	procGetTextExtent            = gdi32DLL.NewProc("GetTextExtentPoint32W")
	procEllipse                  = gdi32DLL.NewProc("Ellipse")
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
	buttons map[uintptr]winRect
	banner  uintptr
	regions []winRect
	expires time.Time
	visible bool
	active  bool
	seconds int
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
	leaseEndButtons   sync.Map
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

func createLeaseOverlay(onUserEnd func()) (*leaseOverlay, error) {
	if err := leaseOverlayRegister(); err != nil {
		return nil, err
	}
	var monitors []monitorInfo
	ok, _, err := procEnumDisplayMonitors.Call(0, 0, enumLeaseMonitors, uintptr(unsafe.Pointer(&monitors)))
	runtime.KeepAlive(&monitors)
	if ok == 0 || len(monitors) == 0 {
		return nil, fmt.Errorf("enumerate displays for lease overlay: %v", err)
	}
	overlay := &leaseOverlay{buttons: make(map[uintptr]winRect)}
	for _, monitor := range monitors {
		banner, bounds, scale, err := createLeaseBanner(monitor)
		if err != nil {
			overlay.close()
			return nil, err
		}
		overlay.windows = append(overlay.windows, banner)
		overlay.regions = append(overlay.regions, bounds)
		if overlay.banner == 0 || monitor.Flags&1 != 0 {
			overlay.banner = banner
		}
		for _, strip := range glowStrips(monitor.Bounds, scale(34)) {
			hwnd, err := createGlowStrip(strip, monitor.Bounds)
			if err != nil {
				overlay.close()
				return nil, err
			}
			overlay.windows = append(overlay.windows, hwnd)
			overlay.regions = append(overlay.regions, strip)
		}
		button, buttonBounds, err := createLeaseEndButton(banner, bounds, scale, onUserEnd)
		if err != nil {
			overlay.close()
			return nil, err
		}
		overlay.windows = append(overlay.windows, button)
		overlay.regions = append(overlay.regions, buttonBounds)
		overlay.buttons[button] = buttonBounds
	}
	leaseRefreshers.Store(overlay.banner, overlay)
	if ok, _, err := procSetTimer.Call(overlay.banner, 1, 200, 0); ok == 0 {
		overlay.close()
		return nil, fmt.Errorf("start desktop overlay timer: %w", err)
	}
	overlay.refresh(true)
	return overlay, nil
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
	fg, _, _ := procGetForegroundWindow.Call()
	visible := !desktopOverlayObscuresForeground(fg)
	active := !o.expires.IsZero()
	seconds := max(0, int((time.Until(o.expires)+time.Second-1)/time.Second))
	if !force && visible == o.visible && active == o.active && seconds == o.seconds {
		return
	}
	visibilityChanged := visible != o.visible
	o.visible, o.active, o.seconds = visible, active, seconds
	for _, hwnd := range o.windows {
		if saved, ok := leaseBanners.Load(hwnd); ok {
			content := saved.(leaseBanner)
			content.expires = o.expires
			leaseBanners.Store(hwnd, content)
			procInvalidateRect.Call(hwnd, 0, 0)
		}
		if visibilityChanged {
			if visible {
				procShowWindow.Call(hwnd, swShowNoActivate)
			} else {
				procShowWindow.Call(hwnd, 0)
			}
		}
	}
}

type leaseEndButton struct {
	font  uintptr
	onEnd func()
}

func createLeaseEndButton(owner uintptr, card winRect, scale func(int32) int32, onEnd func()) (uintptr, winRect, error) {
	right := card.Right - scale(12)
	y := card.Top + (card.Bottom-card.Top-scale(27))/2
	rect := winRect{right - scale(47), y, right, y + scale(27)}
	hwnd, err := createLeaseOverlayWindow(rect, leaseOverlayStyle&^wsExTransparent, owner)
	if err != nil {
		return 0, winRect{}, err
	}
	banner, _ := leaseBanners.Load(owner)
	leaseEndButtons.Store(hwnd, leaseEndButton{font: banner.(leaseBanner).hintFont, onEnd: onEnd})
	if ok, _, err := procSetLayeredWindowAttributes.Call(hwnd, 0, 255, lwaAlpha); ok == 0 {
		procDestroyWindow.Call(hwnd)
		return 0, winRect{}, fmt.Errorf("show desktop end button: %w", err)
	}
	return hwnd, rect, nil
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

type leaseBanner struct {
	expires             time.Time
	titleFont, hintFont uintptr
	padding, radius     int32
	buttonWidth         int32
}

func (b leaseBanner) hint(seconds int) string {
	if b.expires.IsZero() {
		return "你可以继续操作桌面"
	}
	return fmt.Sprintf("移动鼠标或按键停止 · %d 秒", seconds)
}

func createLeaseBanner(monitor monitorInfo) (uintptr, winRect, func(int32) int32, error) {
	bounds := monitor.Bounds
	hwnd, err := createLeaseLayer(winRect{bounds.Left, bounds.Top, bounds.Left + 1, bounds.Top + 1})
	if err != nil {
		return 0, winRect{}, nil, err
	}
	dpi, _, _ := procGetDpiForWindow.Call(hwnd)
	if dpi == 0 {
		dpi = 96
	}
	scale := func(n int32) int32 { return (n*int32(dpi) + 48) / 96 }
	createFont := func(size, weight int32) uintptr {
		name := windows.StringToUTF16Ptr("Microsoft YaHei UI")
		font, _, _ := procCreateFontW.Call(uintptr(-scale(size)), 0, 0, 0, uintptr(weight), 0, 0, 0,
			1, 0, 0, 5, 0, uintptr(unsafe.Pointer(name)))
		return font
	}
	content := leaseBanner{titleFont: createFont(17, 600), hintFont: createFont(12, 400), padding: scale(17), radius: scale(17), buttonWidth: scale(63)}
	leaseBanners.Store(hwnd, content)
	width := scale(288)
	if dc, _, _ := procGetDC.Call(hwnd); dc != 0 {
		width = max(width, measureLeaseText(dc, content.titleFont, "AI 正在使用桌面")+scale(110),
			measureLeaseText(dc, content.hintFont, "移动鼠标或按键停止 · 3 秒")+scale(110))
		procReleaseDC.Call(hwnd, dc)
	}
	area := monitor.WorkArea
	width = min(width, max(1, area.Right-area.Left-scale(26)))
	height := scale(64)
	x := area.Left + (area.Right-area.Left-width)/2
	y := area.Top + min(scale(68), max(scale(26), (area.Bottom-area.Top)/17))
	actual := winRect{x, y, x + width, y + height}
	const noActivateNoZOrder = 0x14
	if ok, _, err := procSetWindowPos.Call(hwnd, 0, uintptr(x), uintptr(y), uintptr(width), uintptr(height), noActivateNoZOrder); ok == 0 {
		procDestroyWindow.Call(hwnd)
		return 0, winRect{}, nil, fmt.Errorf("position lease status card: %w", err)
	}
	region, _, _ := procCreateRoundRectRgn.Call(0, 0, uintptr(width+1), uintptr(height+1), uintptr(content.radius*2), uintptr(content.radius*2))
	if region != 0 {
		if ok, _, _ := procSetWindowRgn.Call(hwnd, region, 0); ok == 0 {
			procDeleteObject.Call(region)
		}
	}
	if ok, _, err := procSetLayeredWindowAttributes.Call(hwnd, 0, 250, lwaAlpha); ok == 0 {
		procDestroyWindow.Call(hwnd)
		return 0, winRect{}, nil, fmt.Errorf("show lease status: %w", err)
	}
	return hwnd, actual, scale, nil
}

func measureLeaseText(dc, font uintptr, text string) int32 {
	var size winPoint
	u16, _ := windows.UTF16FromString(text)
	old, _, _ := procSelectObject.Call(dc, font)
	procGetTextExtent.Call(dc, uintptr(unsafe.Pointer(&u16[0])), uintptr(len(u16)-1), uintptr(unsafe.Pointer(&size)))
	procSelectObject.Call(dc, old)
	return size.X
}

func leaseOverlayProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	button, isButton := leaseEndButtons.Load(hwnd)
	switch msg {
	case wmPaint:
		var ps paintStruct
		dc, _, _ := procBeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
		if saved, ok := leaseBanners.Load(hwnd); ok && dc != 0 {
			saved.(leaseBanner).paint(hwnd, dc)
		} else if isButton && dc != 0 {
			paintLeaseEndButton(hwnd, dc, button.(leaseEndButton).font)
		}
		procEndPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
		return 0
	case wmTimer:
		if overlay, ok := leaseRefreshers.Load(hwnd); ok {
			overlay.(*leaseOverlay).refresh(false)
		}
		return 0
	case wmNCHitTest:
		if isButton {
			return 1 // HTCLIENT
		}
		return ^uintptr(0) // HTTRANSPARENT
	case 0x0021: // WM_MOUSEACTIVATE
		return 3 // MA_NOACTIVATE
	case 0x0202: // WM_LBUTTONUP
		if isButton && button.(leaseEndButton).onEnd != nil {
			go button.(leaseEndButton).onEnd()
		}
		return 0
	case wmNCDestroy:
		leaseEndButtons.Delete(hwnd)
		leaseRefreshers.Delete(hwnd)
		if saved, ok := leaseBanners.LoadAndDelete(hwnd); ok {
			content := saved.(leaseBanner)
			procDeleteObject.Call(content.titleFont)
			procDeleteObject.Call(content.hintFont)
		}
	}
	ret, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return ret
}

func paintLeaseEndButton(hwnd, dc, font uintptr) {
	var rect winRect
	procGetClientRect.Call(hwnd, uintptr(unsafe.Pointer(&rect)))
	brush, _, _ := procCreateSolidBrush.Call(0x00483930)
	procFillRect.Call(dc, uintptr(unsafe.Pointer(&rect)), brush)
	procDeleteObject.Call(brush)
	old, _, _ := procSelectObject.Call(dc, font)
	procSetBkMode.Call(dc, transparentBk)
	procSetTextColor.Call(dc, 0x00ffffff)
	label := windows.StringToUTF16Ptr("结束")
	procDrawTextW.Call(dc, uintptr(unsafe.Pointer(label)), 2, uintptr(unsafe.Pointer(&rect)), dtVCenter|dtSingleLine|1)
	procSelectObject.Call(dc, old)
}

func (b leaseBanner) paint(hwnd, dc uintptr) {
	var rect winRect
	procGetClientRect.Call(hwnd, uintptr(unsafe.Pointer(&rect)))
	fill := func(r winRect, col uintptr) {
		brush, _, _ := procCreateSolidBrush.Call(col)
		procFillRect.Call(dc, uintptr(unsafe.Pointer(&r)), brush)
		procDeleteObject.Call(brush)
	}
	fill(rect, 0x002b1c16)
	fill(winRect{0, rect.Bottom - 1, rect.Right, rect.Bottom}, 0x00947753)
	dot, _, _ := procCreateSolidBrush.Call(0x00dfeb81)
	old, _, _ := procSelectObject.Call(dc, dot)
	cy := rect.Bottom / 2
	r := max(3, b.padding/4)
	procEllipse.Call(dc, uintptr(b.padding), uintptr(cy-r), uintptr(b.padding+r*2), uintptr(cy+r))
	procSelectObject.Call(dc, old)
	procDeleteObject.Call(dot)

	procSetBkMode.Call(dc, transparentBk)
	draw := func(font uintptr, box winRect, col uintptr, text string) {
		u16, _ := windows.UTF16FromString(text)
		old, _, _ := procSelectObject.Call(dc, font)
		procSetTextColor.Call(dc, col)
		const vCenterSingleLineEllipsis = dtVCenter | dtSingleLine | 0x8000
		procDrawTextW.Call(dc, uintptr(unsafe.Pointer(&u16[0])), uintptr(len(u16)-1), uintptr(unsafe.Pointer(&box)), vCenterSingleLineEllipsis)
		procSelectObject.Call(dc, old)
	}
	left := b.padding*2 + r
	right := rect.Right - b.buttonWidth
	title := "AI 正在使用桌面"
	if !b.expires.IsZero() {
		title = "AI 正在操作桌面"
	}
	draw(b.titleFont, winRect{left, rect.Bottom / 10, right, rect.Bottom/2 + 2}, 0x00ffffff, title)
	remaining := max(0, int((time.Until(b.expires)+time.Second-1)/time.Second))
	draw(b.hintFont, winRect{left, rect.Bottom/2 + 2, right, rect.Bottom * 9 / 10}, 0x00d3cab8, b.hint(remaining))
}
