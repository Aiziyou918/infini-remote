//go:build windows

package gui

import (
	"bytes"
	"fmt"
	"image"
	"image/draw"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var (
	stretchPreview     = gdi32DLL.NewProc("StretchDIBits")
	previewStretchMode = gdi32DLL.NewProc("SetStretchBltMode")
	previewBrushOrigin = gdi32DLL.NewProc("SetBrushOrgEx")
	noticeRoundRect    = gdi32DLL.NewProc("RoundRect")
	noticeStock        = gdi32DLL.NewProc("GetStockObject")
	noticePointer      = user32DLL.NewProc("SetCursor")
	noticeLoadCursor   = user32DLL.NewProc("LoadCursorW")
	noticeInputSource  = user32DLL.NewProc("GetCurrentInputMessageSource")
)

// A grant must come from the local pointer. Do not treat a posted window
// message or the agent's own injected pointer input as user confirmation.
func localNoticeClick() bool {
	var source struct{ device, origin uint32 }
	ok, _, _ := noticeInputSource.Call(uintptr(unsafe.Pointer(&source)))
	return ok != 0 && source.device != 0 && source.origin == 1 // IMO_HARDWARE
}

type noticeCard struct {
	hwnd, font, small  uintptr
	n                  *usageNotice
	view               noticeView
	prefs              string
	monitors           []monitorInfo
	dpi                int32
	pos                winPoint
	w, h, previewWidth int32
	seconds            int
	expanded, marked   bool
	hover, pressed     string
	origin, mouse      winPoint
	startWidth         int32
	pixels             *image.RGBA
}

func (b *noticeCard) px(n int32) int32 { return (n*b.dpi + 48) / 96 }

func createNoticeCard(n *usageNotice, mode string, monitors []monitorInfo) (*noticeCard, error) {
	area := monitors[0].WorkArea
	for _, monitor := range monitors {
		if monitor.Flags&1 != 0 {
			area = monitor.WorkArea
		}
	}
	hwnd, err := createLeaseOverlayWindow(winRect{area.Left, area.Top, area.Left + 1, area.Top + 1}, leaseOverlayStyle&^wsExTransparent, 0)
	if err != nil {
		return nil, err
	}
	if ok, _, err := procSetLayeredWindowAttributes.Call(hwnd, 0, 255, lwaAlpha); ok == 0 {
		procDestroyWindow.Call(hwnd)
		return nil, fmt.Errorf("configure notice transparency: %w", err)
	}
	dpi, _, _ := procGetDpiForWindow.Call(hwnd)
	b := &noticeCard{hwnd: hwnd, n: n, dpi: max(96, int32(dpi)), monitors: monitors}
	if n.view().browser && mode != "" {
		mode = "browser"
	}
	if mode != "" {
		b.prefs = `Software\InfiniRemote\Notice\` + mode
	}
	newFont := func(size, weight int32) uintptr {
		name := windows.StringToUTF16Ptr("Microsoft YaHei UI")
		font, _, _ := procCreateFontW.Call(uintptr(-b.px(size)), 0, 0, 0, uintptr(weight), 0, 0, 0, 1, 0, 0, 5, 0, uintptr(unsafe.Pointer(name)))
		return font
	}
	b.font, b.small = newFont(14, 600), newFont(12, 400)
	b.previewWidth = b.px(484)
	b.pos = winPoint{area.Left + (area.Right-area.Left-b.px(394))/2, area.Top + b.px(48)}
	if n.view().browser {
		b.pos = winPoint{area.Right - b.px(424), area.Top + b.px(135)}
	}
	if b.prefs != "" {
		if k, err := registry.OpenKey(registry.CURRENT_USER, b.prefs, registry.QUERY_VALUE); err == nil {
			defer k.Close()
			x, _, ex := k.GetIntegerValue("Left")
			y, _, ey := k.GetIntegerValue("Top")
			if ex == nil && ey == nil {
				b.pos = winPoint{int32(x), int32(y)}
			}
			if v, _, err := k.GetIntegerValue("Width"); err == nil {
				b.previewWidth = max(b.px(394), min(b.px(880), int32(v)))
			}
			watch, _, _ := k.GetIntegerValue("Watch")
			n.watch(watch == 1)
		}
	}
	leaseBanners.Store(hwnd, b)
	return b, nil
}

func (b *noticeCard) save() {
	if b.prefs == "" {
		return
	}
	k, _, err := registry.CreateKey(registry.CURRENT_USER, b.prefs, registry.SET_VALUE)
	if err != nil {
		return
	}
	defer k.Close()
	watch := uint32(0)
	if b.n.view().watch {
		watch = 1
	}
	_ = k.SetDWordValue("Watch", watch)
	_ = k.SetDWordValue("Left", uint32(b.pos.X))
	_ = k.SetDWordValue("Top", uint32(b.pos.Y))
	_ = k.SetDWordValue("Width", uint32(b.previewWidth))
}

func (b *noticeCard) layout() {
	area := b.monitors[0].WorkArea
	for _, m := range b.monitors {
		if m.Flags&1 != 0 {
			area = m.WorkArea
		}
		r := m.WorkArea
		if b.pos.X >= r.Left && b.pos.X < r.Right && b.pos.Y >= r.Top && b.pos.Y < r.Bottom {
			area = r
			break
		}
	}
	width, height := b.px(394), b.px(46)
	if b.expanded {
		height = b.px(75)
	}
	if b.view.watch {
		width = b.previewWidth
		height = b.px(92) + (width-2*b.px(12))*9/16
		if b.view.browser {
			height = b.px(158)
		}
	}
	width = min(width, area.Right-area.Left)
	height = min(height, area.Bottom-area.Top)
	b.pos.X = max(area.Left, min(area.Right-width, b.pos.X))
	b.pos.Y = max(area.Top, min(area.Bottom-height, b.pos.Y))
	resized := width != b.w || height != b.h
	b.w, b.h = width, height
	const noFocus = 0x0010 | 0x0004
	procSetWindowPos.Call(b.hwnd, 0, uintptr(b.pos.X), uintptr(b.pos.Y), uintptr(width), uintptr(height), noFocus)
	if resized {
		radius := uintptr(b.px(28))
		region, _, _ := procCreateRoundRectRgn.Call(0, 0, uintptr(width+1), uintptr(height+1), radius, radius)
		if region != 0 {
			if ok, _, _ := procSetWindowRgn.Call(b.hwnd, region, 1); ok == 0 {
				procDeleteObject.Call(region)
			}
		}
	}
}

var noticeActions = [...]string{"silent", "watch", "pause", "takeover", "end"}

func (b *noticeCard) button(i int) winRect {
	left := b.w - b.px(11+int32(len(noticeActions)-i)*50)
	return winRect{left, b.px(9), left + b.px(47), b.px(37)}
}

func (b *noticeCard) mainButton() winRect {
	return winRect{b.w - b.px(137), b.px(42), b.w - b.px(11), b.px(68)}
}

func (b *noticeCard) hit(x, y int32) string {
	if x < 0 || y < 0 || x >= b.w || y >= b.h {
		return ""
	}
	for i, name := range noticeActions {
		r := b.button(i)
		if x >= r.Left && x < r.Right && y >= r.Top && y < r.Bottom {
			return name
		}
	}
	if b.view.mainDesktop && b.view.hold == "" {
		r := b.mainButton()
		if x >= r.Left && x < r.Right && y >= r.Top && y < r.Bottom {
			if b.view.mainControl {
				return "revoke"
			}
			return "grant"
		}
	}
	if b.view.watch && x > b.w-b.px(28) && y > b.h-b.px(26) {
		return "resize"
	}
	if y < b.px(46) {
		return "move"
	}
	return "preview"
}

func (b *noticeCard) update(v noticeView, expires time.Time, force bool) {
	var p winPoint
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&p)))
	if b.pressed != "" {
		if down, _, _ := procGetAsyncKeyState.Call(1); down&0x8000 == 0 {
			b.release()
		} else {
			b.drag(p)
		}
	}
	hover := b.hit(p.X-b.pos.X, p.Y-b.pos.Y)
	expanded := hover != "" || v.hold != "" || !expires.IsZero() || v.watch
	seconds := max(0, int((time.Until(expires)+time.Second-1)/time.Second))
	marked := time.Now().Before(v.markedUntil)
	if !force && b.view.version == v.version && marked == b.marked && hover == b.hover && b.expanded == expanded && seconds == b.seconds {
		return
	}
	if b.view.version != v.version {
		b.pixels = nil
		if v.watch && len(v.image) > 0 {
			if src, _, err := image.Decode(bytes.NewReader(v.image)); err == nil {
				pixels := image.NewRGBA(src.Bounds())
				draw.Draw(pixels, pixels.Bounds(), src, src.Bounds().Min, draw.Src)
				for i := 0; i < len(pixels.Pix); i += 4 {
					pixels.Pix[i], pixels.Pix[i+2] = pixels.Pix[i+2], pixels.Pix[i]
				}
				b.pixels = pixels
			}
		}
	}
	resize := b.w == 0 || b.expanded != expanded || b.view.watch != v.watch
	b.view, b.expanded, b.seconds, b.hover, b.marked = v, expanded, seconds, hover, marked
	if resize {
		b.layout()
	}
	procInvalidateRect.Call(b.hwnd, 0, 0)
}

func (b *noticeCard) drag(p winPoint) {
	dx, dy := p.X-b.mouse.X, p.Y-b.mouse.Y
	switch b.pressed {
	case "move":
		b.pos = winPoint{b.origin.X + dx, b.origin.Y + dy}
	case "resize":
		b.previewWidth = min(b.px(880), max(b.px(394), b.startWidth+dx))
	default:
		return
	}
	b.layout()
	procInvalidateRect.Call(b.hwnd, 0, 0)
}
func (b *noticeCard) release() {
	if b.pressed == "move" || b.pressed == "resize" {
		b.save()
	}
	b.pressed = ""
}
func (b *noticeCard) command(name string) {
	switch name {
	case "grant", "revoke":
		if b.n.onMainControl != nil && (name == "revoke" || localNoticeClick()) {
			b.n.onMainControl(name == "grant")
		}
	case "silent", "watch":
		b.n.watch(name == "watch")
		b.save()
	case "pause":
		b.n.toggleHold("paused")
	case "takeover":
		b.n.toggleHold("takeover")
	case "end":
		b.n.endLocally()
		return
	default:
		return
	}
	if o, ok := leaseRefreshers.Load(b.hwnd); ok {
		o.(*leaseOverlay).refresh(true)
	}
}

func leaseOverlayProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	saved, ok := leaseBanners.Load(hwnd)
	if !ok {
		if msg == wmNCHitTest {
			return ^uintptr(0)
		}
		ret, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
		return ret
	}
	b := saved.(*noticeCard)
	switch msg {
	case wmPaint:
		var ps paintStruct
		dc, _, _ := procBeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
		if dc != 0 {
			b.paint(dc)
		}
		procEndPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
		return 0
	case wmTimer:
		if overlay, ok := leaseRefreshers.Load(hwnd); ok {
			overlay.(*leaseOverlay).refresh(false)
		}
		return 0
	case 0x0021:
		return 3 // MA_NOACTIVATE
	case wmNCHitTest:
		return 1
	case 0x0201:
		b.pressed = b.hit(int32(int16(lParam)), int32(int16(lParam>>16)))
		if b.pressed == "grant" && !localNoticeClick() {
			b.pressed = ""
		}
		b.origin, b.startWidth = b.pos, b.previewWidth
		procGetCursorPos.Call(uintptr(unsafe.Pointer(&b.mouse)))
		return 0
	case 0x0200:
		var p winPoint
		procGetCursorPos.Call(uintptr(unsafe.Pointer(&p)))
		if b.pressed != "" && wParam&1 != 0 {
			b.drag(p)
		}
		cursor := uintptr(32649)
		switch b.hit(p.X-b.pos.X, p.Y-b.pos.Y) {
		case "resize":
			cursor = 32642
		case "move":
			cursor = 32646
		case "preview", "":
			cursor = 32512
		}
		h, _, _ := noticeLoadCursor.Call(0, cursor)
		noticePointer.Call(h)
		return 0
	case 0x0202:
		name := b.hit(int32(int16(lParam)), int32(int16(lParam>>16)))
		pressed := b.pressed
		b.release()
		if name == pressed {
			b.command(name)
		}
		return 0
	case wmNCDestroy:
		leaseRefreshers.Delete(hwnd)
		leaseBanners.Delete(hwnd)
		procDeleteObject.Call(b.font)
		procDeleteObject.Call(b.small)
	}
	ret, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return ret
}

func (b *noticeCard) paint(screen uintptr) {
	if b.w == 0 || b.h == 0 {
		return
	}
	dc, _, _ := procCreateCompatibleDC.Call(screen)
	buf, _, _ := procCreateCompatibleBitmap.Call(screen, uintptr(b.w), uintptr(b.h))
	if dc == 0 || buf == 0 {
		if buf != 0 {
			procDeleteObject.Call(buf)
		}
		if dc != 0 {
			procDeleteDC.Call(dc)
		}
		return
	}
	old, _, _ := procSelectObject.Call(dc, buf)
	defer func() {
		procBitBlt.Call(screen, 0, 0, uintptr(b.w), uintptr(b.h), dc, 0, 0, srccopy)
		procSelectObject.Call(dc, old)
		procDeleteObject.Call(buf)
		procDeleteDC.Call(dc)
	}()
	// GDI COLORREF values have the blue channel first.
	pill := func(r winRect, rad int32, color uintptr) {
		brush, _, _ := procCreateSolidBrush.Call(color)
		pen, _, _ := noticeStock.Call(8) // NULL_PEN
		prev, _, _ := procSelectObject.Call(dc, brush)
		oldPen, _, _ := procSelectObject.Call(dc, pen)
		noticeRoundRect.Call(dc, uintptr(r.Left), uintptr(r.Top), uintptr(r.Right+1), uintptr(r.Bottom+1), uintptr(rad), uintptr(rad))
		procSelectObject.Call(dc, oldPen)
		procSelectObject.Call(dc, prev)
		procDeleteObject.Call(brush)
	}
	text := func(r winRect, font, color uintptr, s string, align uintptr) {
		p, err := windows.UTF16PtrFromString(s)
		if err != nil {
			return
		}
		prev, _, _ := procSelectObject.Call(dc, font)
		procSetBkMode.Call(dc, transparentBk)
		procSetTextColor.Call(dc, color)
		procDrawTextW.Call(dc, uintptr(unsafe.Pointer(p)), ^uintptr(0), uintptr(unsafe.Pointer(&r)), dtVCenter|dtSingleLine|0x8000|0x800|align)
		procSelectObject.Call(dc, prev)
	}
	px := b.px
	v := b.view
	pill(winRect{0, 0, b.w, b.h}, 0, 0x28201A)
	title := "Agent 使用中"
	if v.mainDesktop {
		title = "主桌面 · 仅后台"
		if v.mainControl {
			title = "主桌面 · 自动"
			if b.seconds > 0 {
				title = "主桌面 · 控制中"
			}
		}
	}
	if v.browser {
		title = "Chrome 后台"
	}
	if v.hold == "paused" {
		title = "Agent 已暂停"
	}
	if v.hold == "takeover" {
		title = "你已接管"
	}
	tint := uintptr(0xC5DF67)
	if v.hold != "" || (v.mainControl && b.seconds > 0) {
		tint = 0x73CBFF
	}
	pill(winRect{px(14), px(19), px(22), px(27)}, px(9), tint)
	text(winRect{px(31), 0, b.button(0).Left - px(3), px(46)}, b.font, 0xFFFFFF, title, 0)
	labels := [...]string{"静默", "旁观", "暂停", "接管", "结束"}
	if v.hold == "paused" {
		labels[2] = "继续"
	}
	if v.hold == "takeover" {
		labels[3] = "交还"
	}
	for i, name := range noticeActions {
		r := b.button(i)
		bg, fg := uintptr(0x39322B), uintptr(0xEFE7E2)
		if name == "end" {
			bg, fg = 0x3C3048, 0xB9B6FF
		}
		if b.hover == name {
			bg = 0x534537
		}
		if name == v.mode() || (name == "pause" && v.hold == "paused") {
			bg, fg = tint, 0x2B2318
		}
		pill(r, px(12), bg)
		text(r, b.small, fg, labels[i], 1)
	}
	if !b.expanded {
		return
	}
	hint := v.activity
	if v.hold == "paused" {
		hint = "已暂停 · 仅可在本机继续"
	}
	if v.hold == "takeover" {
		hint = "已接管 · 点击交还后，Agent 需重新观察"
	}
	if v.browser && v.hold == "takeover" {
		hint = "已接管 · 在 Chrome 选中的标签页将退出自动操作"
	}
	if b.seconds > 0 && v.hold == "" {
		hint = fmt.Sprintf("%s  ·  移动鼠标或按键停止  ·  %d 秒", hint, b.seconds)
	}
	hintRight := b.w - px(12)
	if v.mainDesktop && v.hold == "" {
		button := b.mainButton()
		hintRight = button.Left - px(6)
		label := "恢复自动模式"
		hint = "仅后台 · 不使用主桌面键鼠"
		if v.mainControl {
			label = "切换为仅后台"
			hint = v.activity + "  ·  必要时可用键鼠"
			if b.seconds > 0 {
				hint = fmt.Sprintf("%s  ·  操作键鼠可打断  ·  %d 秒", v.activity, b.seconds)
			}
		}
		bg, fg := uintptr(0x484039), uintptr(0xFFFFFF)
		if v.mainControl || b.hover == "grant" || b.hover == "revoke" {
			bg, fg = tint, 0x2B2318
		}
		pill(button, px(12), bg)
		text(button, b.small, fg, label, 1)
	}
	text(winRect{px(15), px(42), hintRight, px(70)}, b.small, 0xD8CDC1, hint, 0)
	if !v.watch {
		return
	}
	preview := winRect{px(12), px(72), b.w - px(12), b.h - px(19)}
	pill(preview, px(12), 0x17100D)
	if img := b.pixels; img != nil && v.hold == "" {
		sw, sh := int32(img.Bounds().Dx()), int32(img.Bounds().Dy())
		width, height := preview.Right-preview.Left, preview.Bottom-preview.Top
		if sw*height > sh*width {
			height = width * sh / sw
		} else {
			width = height * sw / sh
		}
		x, y := (preview.Right+preview.Left-width)/2, (preview.Bottom+preview.Top-height)/2
		info := bitmapInfo{BmiHeader: bitmapInfoHeader{BiSize: uint32(unsafe.Sizeof(bitmapInfoHeader{})), BiWidth: sw, BiHeight: -sh, BiPlanes: 1, BiBitCount: 32}}
		previewStretchMode.Call(dc, 4) // HALFTONE
		previewBrushOrigin.Call(dc, 0, 0, 0)
		stretchPreview.Call(dc, uintptr(x), uintptr(y), uintptr(width), uintptr(height), 0, 0, uintptr(sw), uintptr(sh), uintptr(unsafe.Pointer(&img.Pix[0])), uintptr(unsafe.Pointer(&info)), 0, srccopy)
		if b.marked {
			cx, cy := x+int32(v.markerX*float64(width)), y+int32(v.markerY*float64(height))
			dot := func(r int32, c uintptr) { pill(winRect{cx - r, cy - r, cx + r, cy + r}, r*2, c) }
			dot(px(8), 0xffffff)
			dot(px(6), 0xF15F92)
			dot(px(2), 0xffffff)
		}
	} else {
		label := "等待目标画面"
		if v.browser {
			label = "后台网页 · 仅显示操作进度"
			if v.site != "" {
				label = v.site + "  ·  后台标签页"
			}
		}
		if v.hold != "" {
			label = "已停止预览"
		}
		text(preview, b.small, 0xD8CDC1, label, 1)
	}
	text(winRect{b.w - px(24), b.h - px(22), b.w - px(3), b.h}, b.small, 0xA89685, "◢", 1)
}
