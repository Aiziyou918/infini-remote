//go:build windows

package gui

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
)

var (
	user32DLL                      = windows.NewLazySystemDLL("user32.dll")
	gdi32DLL                       = windows.NewLazySystemDLL("gdi32.dll")
	procSetProcessDpiAwarenessCtx  = user32DLL.NewProc("SetProcessDpiAwarenessContext")
	procGetSystemMetrics           = user32DLL.NewProc("GetSystemMetrics")
	procGetDC                      = user32DLL.NewProc("GetDC")
	procReleaseDC                  = user32DLL.NewProc("ReleaseDC")
	procGetDesktopWindow           = user32DLL.NewProc("GetDesktopWindow")
	procChildWindowFromPointEx     = user32DLL.NewProc("ChildWindowFromPointEx")
	procScreenToClient             = user32DLL.NewProc("ScreenToClient")
	procGetForegroundWindow        = user32DLL.NewProc("GetForegroundWindow")
	procSetForegroundWindow        = user32DLL.NewProc("SetForegroundWindow")
	procGetLastInputInfo           = user32DLL.NewProc("GetLastInputInfo")
	procGetCursorPos               = user32DLL.NewProc("GetCursorPos")
	procGetTickCount               = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetTickCount")
	procGetWindowRect              = user32DLL.NewProc("GetWindowRect")
	procIsWindow                   = user32DLL.NewProc("IsWindow")
	procIsWindowVisible            = user32DLL.NewProc("IsWindowVisible")
	procIsWindowEnabled            = user32DLL.NewProc("IsWindowEnabled")
	procGetWindowTextW             = user32DLL.NewProc("GetWindowTextW")
	procGetWindowTextLengthW       = user32DLL.NewProc("GetWindowTextLengthW")
	procGetClassNameW              = user32DLL.NewProc("GetClassNameW")
	procEnumWindows                = user32DLL.NewProc("EnumWindows")
	procEnumChildWindows           = user32DLL.NewProc("EnumChildWindows")
	procSendMessageW               = user32DLL.NewProc("SendMessageW")
	procSendMessageTimeoutW        = user32DLL.NewProc("SendMessageTimeoutW")
	procWindowFromPoint            = user32DLL.NewProc("WindowFromPoint")
	procGetAncestor                = user32DLL.NewProc("GetAncestor")
	procGetWindowThreadProcessId   = user32DLL.NewProc("GetWindowThreadProcessId")
	procSendInput                  = user32DLL.NewProc("SendInput")
	procSetWindowsHookExW          = user32DLL.NewProc("SetWindowsHookExW")
	procUnhookWindowsHookEx        = user32DLL.NewProc("UnhookWindowsHookEx")
	procCallNextHookEx             = user32DLL.NewProc("CallNextHookEx")
	procGetMessageW                = user32DLL.NewProc("GetMessageW")
	procTranslateMessage           = user32DLL.NewProc("TranslateMessage")
	procDispatchMessageW           = user32DLL.NewProc("DispatchMessageW")
	procGetClientRect              = user32DLL.NewProc("GetClientRect")
	procSetTimer                   = user32DLL.NewProc("SetTimer")
	procInvalidateRect             = user32DLL.NewProc("InvalidateRect")
	procUpdateWindow               = user32DLL.NewProc("UpdateWindow")
	procPostThreadMessageW         = user32DLL.NewProc("PostThreadMessageW")
	procGetDpiForSystem            = user32DLL.NewProc("GetDpiForSystem")
	procOpenInputDesktop           = user32DLL.NewProc("OpenInputDesktop")
	procCloseDesktop               = user32DLL.NewProc("CloseDesktop")
	procPrintWindow                = user32DLL.NewProc("PrintWindow")
	procRegisterClassExW           = user32DLL.NewProc("RegisterClassExW")
	procCreateWindowExW            = user32DLL.NewProc("CreateWindowExW")
	procDestroyWindow              = user32DLL.NewProc("DestroyWindow")
	procShowWindow                 = user32DLL.NewProc("ShowWindow")
	procSetLayeredWindowAttributes = user32DLL.NewProc("SetLayeredWindowAttributes")
	procDefWindowProcW             = user32DLL.NewProc("DefWindowProcW")
	procBeginPaint                 = user32DLL.NewProc("BeginPaint")
	procEndPaint                   = user32DLL.NewProc("EndPaint")
	procDrawTextW                  = user32DLL.NewProc("DrawTextW")
	procFillRect                   = user32DLL.NewProc("FillRect")
	procSetTextColor               = gdi32DLL.NewProc("SetTextColor")
	procSetBkMode                  = gdi32DLL.NewProc("SetBkMode")
	procCreateSolidBrush           = gdi32DLL.NewProc("CreateSolidBrush")
	procCreateCompatibleDC         = gdi32DLL.NewProc("CreateCompatibleDC")
	procDeleteDC                   = gdi32DLL.NewProc("DeleteDC")
	procCreateCompatibleBitmap     = gdi32DLL.NewProc("CreateCompatibleBitmap")
	procSelectObject               = gdi32DLL.NewProc("SelectObject")
	procDeleteObject               = gdi32DLL.NewProc("DeleteObject")
	procBitBlt                     = gdi32DLL.NewProc("BitBlt")
	procGetDIBits                  = gdi32DLL.NewProc("GetDIBits")
)

const (
	smXVirtualScreen  = 76
	smYVirtualScreen  = 77
	smCXVirtualScreen = 78
	smCYVirtualScreen = 79
	srccopy           = 0x00CC0020
	captureblt        = 0x40000000
	biRGB             = 0
	dibRGBColors      = 0
	pwRenderFull      = 0x00000002
	gaRoot            = 2
	wmGetText         = 0x000D
	wmGetTextLength   = 0x000E
	wmSetText         = 0x000C
	bmClick           = 0x00F5
	wmQuit            = 0x0012
	wmPaint           = 0x000F
	wmTimer           = 0x0113
	wmNCHitTest       = 0x0084
	wmNCDestroy       = 0x0082
	smtoAbortIfHung   = 0x0002
	whKeyboardLL      = 13
	whMouseLL         = 14
	llmhfInjected     = 0x00000001
	llkhfInjected     = 0x00000010
	inputMouse        = 0
	inputKeyboard     = 1
	mouseEventMove    = 0x0001
	mouseEventLeftDn  = 0x0002
	mouseEventLeftUp  = 0x0004
	mouseEventRightDn = 0x0008
	mouseEventRightUp = 0x0010
	mouseEventWheel   = 0x0800
	mouseEventAbs     = 0x8000
	mouseEventVirt    = 0x4000
	keyEventKeyUp     = 0x0002
	keyEventUnicode   = 0x0004
	wsPopup           = 0x80000000
	wsExTopmost       = 0x00000008
	wsExTransparent   = 0x00000020
	wsExToolWindow    = 0x00000080
	wsExLayered       = 0x00080000
	wsExNoActivate    = 0x08000000
	lwaAlpha          = 0x00000002
	swShowNoActivate  = 4
	dtVCenter         = 0x00000004
	dtSingleLine      = 0x00000020
	transparentBk     = 1
)

type winRect struct {
	Left, Top, Right, Bottom int32
}

type winPoint struct {
	X, Y int32
}

type bitmapInfoHeader struct {
	BiSize          uint32
	BiWidth         int32
	BiHeight        int32
	BiPlanes        uint16
	BiBitCount      uint16
	BiCompression   uint32
	BiSizeImage     uint32
	BiXPelsPerMeter int32
	BiYPelsPerMeter int32
	BiClrUsed       uint32
	BiClrImportant  uint32
}

type bitmapInfo struct {
	BmiHeader bitmapInfoHeader
	BmiColors [1]uint32
}

type mouseInput struct {
	DX          int32
	DY          int32
	MouseData   uint32
	DwFlags     uint32
	Time        uint32
	DwExtraInfo uintptr
}

type keybdInput struct {
	WVk         uint16
	WScan       uint16
	DwFlags     uint32
	Time        uint32
	DwExtraInfo uintptr
}

type winInput struct {
	Type uint32
	_    uint32
	Data [32]byte // sized for 64-bit MOUSEINPUT/KEYBDINPUT union
}

type msllHookStruct struct {
	Pt          winPoint
	MouseData   uint32
	Flags       uint32
	Time        uint32
	DwExtraInfo uintptr
}

type kbdllHookStruct struct {
	VkCode      uint32
	ScanCode    uint32
	Flags       uint32
	Time        uint32
	DwExtraInfo uintptr
}

type winMsg struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      winPoint
}

type wndClassExW struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     uintptr
	HIcon         uintptr
	HCursor       uintptr
	HbrBackground uintptr
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       uintptr
}

type paintStruct struct {
	Hdc         uintptr
	FErase      int32
	RcPaint     winRect
	FRestore    int32
	FIncUpdate  int32
	RgbReserved [32]byte
}

type windowsBackend struct {
	child        *childLink
	mu           sync.Mutex
	usageMu      sync.Mutex
	usageThread  *desktopOverlayThread
	monitorMu    sync.Mutex
	monitor      *desktopInputMonitor
	inputState   desktopInputState
	focusFailure foregroundFailure
	closed       bool
	hookState    *desktopLease
	overlay      *leaseOverlay
	selfElevated bool
	dpiInitOnce  sync.Once
}

func NewPlatformBackend() Backend {
	b := &windowsBackend{
		selfElevated: isCurrentProcessElevated(),
	}
	b.initDPIAwareness()
	return b
}

func (b *windowsBackend) initDPIAwareness() {
	b.dpiInitOnce.Do(func() {
		// DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 = (DPI_AWARENESS_CONTEXT)-4
		if procSetProcessDpiAwarenessCtx.Find() == nil {
			neg4 := ^uintptr(3)
			procSetProcessDpiAwarenessCtx.Call(neg4)
		}
	})
}

func (b *windowsBackend) Name() string { return "windows_win32" }

func (b *windowsBackend) Available() (bool, string) {
	if b.child != nil && !b.child.active() {
		return false, "Windows child session disconnected or moved to the physical console"
	}
	sessID, err := platform.CurrentWindowsSessionID()
	if err != nil {
		return false, fmt.Sprintf("unable to query Windows session id: %v", err)
	}
	if sessID == 0 {
		return false, "running in Windows Session 0 (non-interactive); gui-worker must run in an interactive user desktop session"
	}
	// OpenInputDesktop detects locked workstation / UAC secure desktop / disconnected RDP session accurately.
	const desktopReadObjects = 0x0001
	hDesk, _, derr := procOpenInputDesktop.Call(0, 0, desktopReadObjects)
	if hDesk == 0 {
		return false, fmt.Sprintf("input desktop unavailable (screen locked, UAC secure desktop, or disconnected session): %v", derr)
	}
	procCloseDesktop.Call(hDesk)

	w, _, _ := procGetSystemMetrics.Call(smCXVirtualScreen)
	h, _, _ := procGetSystemMetrics.Call(smCYVirtualScreen)
	if int32(w) <= 0 || int32(h) <= 0 {
		return false, "desktop display bounds unavailable (session may be locked or disconnected)"
	}
	return true, fmt.Sprintf("interactive Windows session %d (%dx%d)", sessID, int32(w), int32(h))
}

func (b *windowsBackend) Observe(params protocol.GUIObserveParams) (*CapturedSnapshot, error) {
	return b.previewSnapshot(params, nil)
}

var isHungPreviewWindow = user32DLL.NewProc("IsHungAppWindow")

// A live preview follows the observed window even when its title changes.
// If it stops rendering, never substitute pixels from an overlapping window.
func (b *windowsBackend) previewSnapshot(params protocol.GUIObserveParams, target *CapturedSnapshot) (*CapturedSnapshot, error) {
	if b.child != nil && !b.child.active() {
		return nil, protocol.StaleGUIRefError("Windows child session ended", nil)
	}
	b.initDPIAwareness()
	vx := int(int32(callMetric(smXVirtualScreen)))
	vy := int(int32(callMetric(smYVirtualScreen)))
	vw := int(int32(callMetric(smCXVirtualScreen)))
	vh := int(int32(callMetric(smCYVirtualScreen)))
	if vw <= 0 || vh <= 0 {
		return nil, protocol.CapabilityUnavailableError("gui_observe", protocol.CapabilityStatus{
			State:  protocol.CapSessionUnavailable,
			Reason: "virtual screen dimensions unavailable",
		})
	}

	var targetHwnd uintptr
	foreground, _, _ := procGetForegroundWindow.Call()
	var winTitle string
	var winBounds *protocol.Rect
	captureRect := protocol.Rect{X: vx, Y: vy, W: vw, H: vh}
	screenBounds := captureRect
	dpi := 96.0
	if procGetDpiForSystem.Find() == nil {
		if d, _, _ := procGetDpiForSystem.Call(); d > 0 {
			dpi = float64(d)
		}
	}

	if target != nil && target.WindowHandle != 0 {
		targetHwnd = target.WindowHandle
		rect, ok := windowRect(targetHwnd)
		visible, _, _ := procIsWindowVisible.Call(targetHwnd)
		hung, _, _ := isHungPreviewWindow.Call(targetHwnd)
		if !ok || visible == 0 || hung != 0 || isWindowMinimized(targetHwnd) || windowsProcessID(targetHwnd) != target.WindowProcessID {
			return nil, fmt.Errorf("preview target unavailable")
		}
		captureRect = protocol.Rect{X: int(rect.Left), Y: int(rect.Top), W: int(rect.Right - rect.Left), H: int(rect.Bottom - rect.Top)}
	} else if params.WindowTitle != "" {
		hwnd, title, rect, found := findWindowByTitle(params.WindowTitle)
		if !found {
			return nil, protocol.NewError(protocol.ErrNotFound, false, protocol.SideEffectNone, fmt.Sprintf("window matching %q not found", params.WindowTitle), "Call gui.observe without window_title or gui.wait for the window.", nil)
		}
		targetHwnd = hwnd
		winTitle = title
		if isWindowMinimized(hwnd) {
			return &CapturedSnapshot{
				ScreenBounds: screenBounds, WindowHandle: hwnd, ForegroundWindow: foreground,
				WindowTitle: title, WindowMinimized: true, WindowProcessID: windowsProcessID(hwnd),
				DPIScale: dpi / 96.0,
			}, nil
		}
		winBounds = &rect
		captureRect = rect
	} else if foreground != 0 {
		winTitle = getWindowText(foreground)
	}

	overlayRegions := b.overlayRegions()
	img, err := captureBitmap(targetHwnd, captureRect, target == nil)
	if err != nil {
		msg := err.Error()
		if strings.Contains(strings.ToLower(msg), "invalid handle") || strings.Contains(strings.ToLower(msg), "access is denied") {
			return nil, protocol.CapabilityUnavailableError("gui_observe", protocol.CapabilityStatus{
				State:  protocol.CapSessionUnavailable,
				Reason: fmt.Sprintf("desktop capture blocked (screen may be locked or disconnected): %v", err),
			})
		}
		return nil, protocol.NewError(protocol.ErrInternal, true, protocol.SideEffectNone, fmt.Sprintf("capture failed: %v", err), "Ensure desktop session is unlocked and active.", nil)
	}

	maxW := params.MaxWidth
	if maxW <= 0 {
		maxW = 1280
	}
	if img.Bounds().Dx() > maxW {
		img = downscaleImage(img, maxW)
	}

	format := strings.ToLower(params.Format)
	var buf bytes.Buffer
	mime := "image/png"
	if format == "jpeg" || format == "jpg" {
		mime = "image/jpeg"
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 82}); err != nil {
			return nil, err
		}
	} else {
		if err := png.Encode(&buf, img); err != nil {
			return nil, err
		}
	}

	var controls []StoredControl
	if params.IncludeControls {
		enumRoot := targetHwnd
		if enumRoot == 0 {
			enumRoot = foreground
		}
		if enumRoot != 0 {
			controls = automationControls(enumRoot, captureRect, img.Bounds().Dx(), img.Bounds().Dy())
			native := enumerateControls(enumRoot, captureRect, img.Bounds().Dx(), img.Bounds().Dy())
			seen := make(map[uintptr]bool, len(controls))
			for _, ctrl := range controls {
				seen[ctrl.Handle] = true
			}
			for _, ctrl := range native {
				if !seen[ctrl.Handle] {
					controls = append(controls, ctrl)
				}
			}
		}
	}

	if b.child != nil && !b.child.active() {
		return nil, protocol.StaleGUIRefError("Windows child session ended during capture", nil)
	}
	return &CapturedSnapshot{
		ImageBytes:       buf.Bytes(),
		ImageMime:        mime,
		ImageWidth:       img.Bounds().Dx(),
		ImageHeight:      img.Bounds().Dy(),
		ScreenBounds:     screenBounds,
		WindowHandle:     targetHwnd,
		WindowProcessID:  windowsProcessID(targetHwnd),
		ForegroundWindow: foreground,
		OverlayRegions:   overlayRegions,
		WindowTitle:      winTitle,
		WindowBounds:     winBounds,
		DPIScale:         dpi / 96.0,
		Controls:         controls,
	}, nil
}

func (b *windowsBackend) ValidateSnapshotStillValid(snap *StoredSnapshot) error {
	if b.child != nil && !b.child.active() {
		return protocol.StaleGUIRefError("Windows child session ended", nil)
	}
	if snap.Captured.WindowHandle != 0 {
		ok, _, _ := procIsWindow.Call(snap.Captured.WindowHandle)
		if ok == 0 {
			return protocol.StaleGUIRefError("target window no longer exists", map[string]any{"window_title": snap.Captured.WindowTitle})
		}
		if snap.Captured.WindowProcessID != 0 && windowsProcessID(snap.Captured.WindowHandle) != snap.Captured.WindowProcessID {
			return protocol.StaleGUIRefError("the observed window identity changed", nil)
		}
		minimized := isWindowMinimized(snap.Captured.WindowHandle)
		if minimized != snap.Captured.WindowMinimized {
			return protocol.StaleGUIRefError("the target window's minimized state changed since observation", map[string]any{"window_minimized": minimized})
		}
		if minimized {
			return nil
		}
		var wr winRect
		r1, _, _ := procGetWindowRect.Call(snap.Captured.WindowHandle, uintptr(unsafe.Pointer(&wr)))
		if r1 == 0 {
			return protocol.StaleGUIRefError("unable to query target window rect", nil)
		}
		cur := protocol.Rect{X: int(wr.Left), Y: int(wr.Top), W: int(wr.Right - wr.Left), H: int(wr.Bottom - wr.Top)}
		if snap.Captured.WindowBounds != nil && cur != *snap.Captured.WindowBounds {
			return protocol.StaleGUIRefError("target window moved or resized since snapshot", map[string]any{
				"snapshot_bounds": *snap.Captured.WindowBounds,
				"current_bounds":  cur,
			})
		}
	}
	return nil
}

func (b *windowsBackend) actControl(snap *StoredSnapshot, ctrl *StoredControl, params protocol.GUIActParams, beforeCall func() error) (string, error) {
	if len(ctrl.uiaID) > 0 {
		if err := b.checkUIPI(snapshotTarget(snap)); err != nil {
			return "", err
		}
		mechanism, err := actAutomationControl(snap, ctrl, params, beforeCall, nil)
		var rpcErr *protocol.RPCError
		if ctrl.Handle == 0 || !errors.As(err, &rpcErr) || rpcErr.Code != protocol.ErrCapabilityUnavailable {
			return mechanism, err
		}
	}
	ok, _, _ := procIsWindow.Call(ctrl.Handle)
	if ok == 0 || rootWindow(ctrl.Handle) != rootWindow(snapshotTarget(snap)) || getClassName(ctrl.Handle) != ctrl.Public.Class {
		return "", protocol.StaleGUIRefError("control no longer belongs to the observed window", map[string]any{"control_ref": ctrl.Public.Ref})
	}
	bounds, hasBounds := windowRect(ctrl.Handle)
	if !hasBounds || controlImageBounds(snap.Captured, bounds) != ctrl.Public.Bounds || getControlTextSafe(ctrl.Handle) != ctrl.Public.Name {
		return "", protocol.StaleGUIRefError("control name or position changed since observation", map[string]any{"control_ref": ctrl.Public.Ref})
	}
	if enabled, _, _ := procIsWindowEnabled.Call(ctrl.Handle); enabled == 0 {
		return "", controlUnavailable("the control is disabled")
	}
	if err := b.checkUIPI(ctrl.Handle); err != nil {
		return "", err
	}

	class := strings.ToLower(ctrl.Public.Class)
	switch params.Action {
	case "set_text", "type":
		if class != "edit" && !strings.HasPrefix(class, "richedit") && !strings.HasPrefix(class, "windowsforms10.edit.") {
			return "", controlUnavailable("the control has no supported text editing pattern")
		}
		u16, err := windows.UTF16FromString(params.Text)
		if err != nil {
			return "", protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "text contains a NUL character", "", nil)
		}
		var result uintptr
		if err := beforeCall(); err != nil {
			return "", err
		}
		r, _, _ := procSendMessageTimeoutW.Call(ctrl.Handle, wmSetText, 0, uintptr(unsafe.Pointer(&u16[0])), smtoAbortIfHung, 2000, uintptr(unsafe.Pointer(&result)))
		if r == 0 {
			return "", protocol.OutcomeUnknownError("timed out or failed delivering text to the control", nil)
		}
		if result == 0 {
			return "", controlUnavailable("the control rejected the text")
		}
		// Rich Edit can normalize line endings during WM_SETTEXT. Verify the text separately.
		buf := make([]uint16, 2*len(u16))
		if r, _, _ := procSendMessageTimeoutW.Call(ctrl.Handle, wmGetText, uintptr(len(buf)), uintptr(unsafe.Pointer(&buf[0])), smtoAbortIfHung, 2000, uintptr(unsafe.Pointer(&result))); r == 0 ||
			normalizeControlText(windows.UTF16ToString(buf)) != normalizeControlText(params.Text) {
			return "", protocol.OutcomeUnknownError("the control accepted WM_SETTEXT, but the requested value could not be verified", nil)
		}
		return "control_api", nil
	case "invoke", "click":
		if class == "button" || strings.HasPrefix(class, "windowsforms10.button.") {
			if err := beforeCall(); err != nil {
				return "", err
			}
			var result uintptr
			if r, _, _ := procSendMessageTimeoutW.Call(ctrl.Handle, bmClick, 0, 0, smtoAbortIfHung, 2000, uintptr(unsafe.Pointer(&result))); r != 0 {
				return "control_api", nil
			}
			return "", protocol.OutcomeUnknownError("timed out or failed invoking the Win32 button", nil)
		}
		return "", controlUnavailable("the control has no supported invoke pattern")
	}
	return "", controlUnavailable("unsupported control action")
}

func controlUnavailable(reason string) error {
	return protocol.CapabilityUnavailableError("gui_input", protocol.CapabilityStatus{State: protocol.CapUnsupported, Reason: reason})
}

func snapshotTarget(snap *StoredSnapshot) uintptr {
	if snap.Captured.WindowHandle != 0 {
		return snap.Captured.WindowHandle
	}
	return snap.Captured.ForegroundWindow
}

func rootWindow(hwnd uintptr) uintptr {
	if root, _, _ := procGetAncestor.Call(hwnd, gaRoot); root != 0 {
		return root
	}
	return hwnd
}

func (b *windowsBackend) windowAt(screenX, screenY int) uintptr {
	pt := uintptr(uint32(int32(screenX))) | (uintptr(uint32(int32(screenY))) << 32)
	hwnd, _, _ := procWindowFromPoint.Call(pt)
	b.mu.Lock()
	overlay := b.overlay
	b.mu.Unlock()
	if overlay != nil && slices.Contains(overlay.windows, rootWindow(hwnd)) {
		desktop, _, _ := procGetDesktopWindow.Call()
		point := winPoint{X: int32(screenX), Y: int32(screenY)}
		procScreenToClient.Call(desktop, uintptr(unsafe.Pointer(&point)))
		pt = uintptr(uint32(point.X)) | (uintptr(uint32(point.Y)) << 32)
		const skipInvisibleDisabledTransparent = 0x7
		hwnd, _, _ = procChildWindowFromPointEx.Call(desktop, pt, skipInvisibleDisabledTransparent)
		if slices.Contains(overlay.windows, hwnd) || hwnd == desktop {
			return 0
		}
	}
	return hwnd
}

func (b *windowsBackend) validateForeground(target uintptr) error {
	fg, _, _ := procGetForegroundWindow.Call()
	if target == 0 || fg == 0 || rootWindow(fg) != rootWindow(target) {
		return protocol.StaleGUIRefError("the observed target window must have keyboard focus", nil)
	}
	return b.checkUIPI(fg)
}

func (b *windowsBackend) ValidateInput(snap *StoredSnapshot, screenX, screenY int, params protocol.GUIActParams) error {
	if err := b.validateInputTarget(snap, screenX, screenY, params); err != nil {
		return err
	}
	if _, err := b.multilineTypeTarget(snap, screenX, screenY, params); err != nil {
		return err
	}
	if params.X != nil && params.Y != nil {
		return b.verifyPointImage(snap, *params.X, *params.Y)
	}
	if snap.Captured.WindowHandle != 0 && (params.Action == "key" || params.Action == "type" || params.Action == "focus") {
		return b.verifyPointImage(snap, snap.Captured.ImageWidth/2, snap.Captured.ImageHeight/2)
	}
	return nil
}

func (b *windowsBackend) validateInputTarget(snap *StoredSnapshot, screenX, screenY int, params protocol.GUIActParams) error {
	target := snap.Captured.WindowHandle
	switch params.Action {
	case "focus":
		if target == 0 || params.X != nil || params.Y != nil || params.ControlRef != "" {
			return protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "focus requires a window-scoped snapshot and no coordinates or control", "", nil)
		}
	case "key":
		if _, err := parseKeyChord(params.Keys); err != nil {
			return err
		}
	case "type", "move", "click", "double_click", "right_click", "scroll":
	default:
		return protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "unsupported gui action: "+params.Action, "", nil)
	}
	if target != 0 {
		if err := b.desktopActivationAllowed(rootWindow(target)); err != nil {
			return err
		}
		return b.checkUIPI(target)
	}
	if params.Action == "key" || (params.Action == "type" && params.X == nil) {
		return b.validateForeground(snapshotTarget(snap))
	}
	hit, err := b.validatePoint(0, screenX, screenY)
	if err != nil || params.Action == "move" {
		return err
	}
	return b.desktopActivationAllowed(hit)
}

func (b *windowsBackend) validatePoint(target uintptr, x, y int) (uintptr, error) {
	if b.pointOnUsageButton(x, y) {
		return 0, protocol.StaleGUIRefError("the target point is covered by the desktop use end button", nil)
	}
	hit := rootWindow(b.windowAt(x, y))
	if hit == 0 {
		return 0, protocol.StaleGUIRefError("no visible window at the target coordinate", nil)
	}
	if target != 0 && hit != rootWindow(target) {
		return 0, protocol.StaleGUIRefError("target coordinate is occluded by another window", map[string]any{
			"occluding_window": getWindowText(hit), "screen_x": x, "screen_y": y,
		})
	}
	if err := b.checkUIPI(hit); err != nil {
		return 0, err
	}
	return hit, nil
}

func (b *windowsBackend) ActCoordinate(snap *StoredSnapshot, screenX, screenY int, params protocol.GUIActParams, progress *textInputProgress, checkLease func() error) error {
	lease, guard := b.inputLeaseGuard(checkLease)
	if err := guard(); err != nil {
		return err
	}
	if err := b.ValidateSnapshotStillValid(snap); err != nil {
		return err
	}
	multilineEditor, err := b.multilineTypeTarget(snap, screenX, screenY, params)
	if err != nil {
		return err
	}

	target := snapshotTarget(snap)
	if snap.Captured.WindowHandle != 0 {
		if err := lease.checkControlTarget(rootWindow(target)); err != nil {
			return err
		}
	}
	pointed := params.X != nil && params.Y != nil && params.Action != "key"
	var activated bool
	var directVisible bool
	if snap.Captured.WindowHandle != 0 {
		var canDirect func() bool
		if pointed {
			canDirect = func() bool {
				if _, err := b.validatePoint(snap.Captured.WindowHandle, screenX, screenY); err != nil {
					return false
				}
				return b.verifyPointImage(snap, *params.X, *params.Y) == nil
			}
		}
		var err error
		activated, directVisible, err = b.activateDesktopTargetForAction(target, lease, guard, canDirect)
		if err != nil {
			return err
		}
	}
	if params.Action == "focus" {
		return nil
	}
	partial := func(err error) error {
		if err != nil && activated {
			return partialGUIError(err, "foreground activation completed before the input was interrupted", map[string]any{"activated": true})
		}
		return err
	}
	if pointed {
		checkPoint := func() (uintptr, error) { return b.validatePoint(snap.Captured.WindowHandle, screenX, screenY) }
		var hit uintptr
		var err error
		if activated {
			hit, err = waitForVisiblePoint(checkPoint, guard, 220*time.Millisecond)
		} else {
			hit, err = checkPoint()
		}
		if err != nil {
			return partial(err)
		}
		if snap.Captured.WindowHandle == 0 {
			target = hit
			if err := lease.checkControlTarget(rootWindow(target)); err != nil {
				return err
			}
			if params.Action != "move" {
				if err := b.desktopActivationAllowed(hit); err != nil {
					return err
				}
				lease.previousWindow.Store(previousApplicationWindow(hit))
				lease.activated.Store(hit)
			}
		}
		if activated {
			if err := b.verifyPointImage(snap, *params.X, *params.Y); err != nil {
				return partial(err)
			}
			if _, err := checkPoint(); err != nil {
				return partial(err)
			}
		}
	}
	if err := guard(); err != nil {
		return partial(err)
	}
	matchesTarget := func() bool {
		fg, _, _ := procGetForegroundWindow.Call()
		return fg != 0 && rootWindow(fg) == rootWindow(target)
	}
	switch params.Action {
	case "move":
		if directVisible {
			lease.activated.Store(0)
		}
		lease.pointerUsed.Store(true)
		return partial(sendMouseAbsolute(screenX, screenY, 0, 0))
	case "click", "double_click", "right_click":
		lease.pointerUsed.Store(true)
		if err := sendClick(screenX, screenY, params.Action); err != nil {
			return partial(err)
		}
		if directVisible || (snap.Captured.WindowHandle == 0 && rootWindow(target) != rootWindow(lease.initialWindow)) {
			// Give Windows a brief moment to process activation from the click so
			// StopLeaseMonitor restores the previous foreground window reliably.
			_ = waitForActivation(matchesTarget, guard, 150*time.Millisecond)
		}
		return nil
	case "scroll":
		if directVisible {
			lease.activated.Store(0)
		}
		lease.pointerUsed.Store(true)
		delta := params.ScrollDelta
		if delta == 0 {
			delta = -120
		}
		return partial(sendMouseAbsolute(screenX, screenY, mouseEventWheel, uint32(int32(delta))))
	case "type":
		if pointed {
			lease.pointerUsed.Store(true)
			if err := sendClick(screenX, screenY, "click"); err != nil {
				return partial(err)
			}
			if directVisible {
				if err := waitForActivation(matchesTarget, guard, 350*time.Millisecond); err != nil {
					return partial(partialGUIError(err, "the target was clicked to focus before typing", map[string]any{"clicked_to_focus": true}))
				}
			}
			time.Sleep(25 * time.Millisecond)
		}
		err := typeDesktopText(target, params.Text, lease.expires, progress, func() error {
			if err := guard(); err != nil {
				return err
			}
			if multilineEditor != 0 && focusedWindowIn(target) != multilineEditor {
				return protocol.StaleGUIRefError("keyboard focus did not stay on the verified multiline editor", nil)
			}
			return b.validateForeground(target)
		})
		if pointed {
			err = partialGUIError(err, "the target was clicked before typing was interrupted", map[string]any{"clicked_to_focus": true})
		}
		return partial(err)
	case "key":
		if err := lease.checkControlTarget(rootWindow(target)); err != nil {
			return partial(err)
		}
		if err := b.validateForeground(target); err != nil {
			return partial(err)
		}
		if err := guard(); err != nil {
			return partial(err)
		}
		if err := sendNamedKey(params.Keys); err != nil {
			return partial(err)
		}
		if err := waitWhileLeased(guard, 200*time.Millisecond); err != nil {
			return partialGUIError(err, "the key was submitted before the desktop was interrupted", nil)
		}
		return nil
	}
	return nil
}

func (b *windowsBackend) checkUIPI(hwnd uintptr) error {
	if b.selfElevated || hwnd == 0 {
		return nil
	}
	var pid uint32
	procGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	if pid == 0 || pid == windows.GetCurrentProcessId() {
		return nil
	}
	hProc, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		// ACCESS_DENIED when opening process token often means target process is elevated/protected.
		return protocol.CapabilityUnavailableError("gui_input", protocol.CapabilityStatus{
			State:  protocol.CapPermissionRequired,
			Reason: "target window belongs to an elevated or protected process (UIPI blocks non-elevated input)",
		})
	}
	defer windows.CloseHandle(hProc)
	var tok windows.Token
	if err := windows.OpenProcessToken(hProc, windows.TOKEN_QUERY, &tok); err != nil {
		return protocol.CapabilityUnavailableError("gui_input", protocol.CapabilityStatus{
			State:  protocol.CapPermissionRequired,
			Reason: "cannot verify the target process token",
		})
	}
	defer tok.Close()
	if tok.IsElevated() {
		return protocol.CapabilityUnavailableError("gui_input", protocol.CapabilityStatus{
			State:  protocol.CapPermissionRequired,
			Reason: "target window is running elevated (Administrator); non-admin gui-worker cannot inject input (UIPI)",
		})
	}
	return nil
}

func callMetric(idx uintptr) uintptr {
	v, _, _ := procGetSystemMetrics.Call(idx)
	return v
}

func isCurrentProcessElevated() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}

func getWindowText(hwnd uintptr) string {
	n, _, _ := procGetWindowTextLengthW.Call(hwnd)
	if n == 0 {
		return ""
	}
	buf := make([]uint16, n+1)
	procGetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), n+1)
	return windows.UTF16ToString(buf)
}

func getClassName(hwnd uintptr) string {
	buf := make([]uint16, 256)
	n, _, _ := procGetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n == 0 {
		return ""
	}
	return windows.UTF16ToString(buf[:n])
}

func findWindowByTitle(substr string) (uintptr, string, protocol.Rect, bool) {
	want := strings.ToLower(substr)

	for _, hwnd := range topLevelWindows() {
		if getClassName(hwnd) == leaseOverlayClassName {
			continue
		}
		vis, _, _ := procIsWindowVisible.Call(hwnd)
		if vis == 0 {
			continue
		}
		title := getWindowText(hwnd)
		if title == "" {
			continue
		}
		if strings.Contains(strings.ToLower(title), want) {
			var wr winRect
			if r, _, _ := procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&wr))); r != 0 {
				w := int(wr.Right - wr.Left)
				h := int(wr.Bottom - wr.Top)
				if w > 0 && h > 0 {
					return hwnd, title, protocol.Rect{X: int(wr.Left), Y: int(wr.Top), W: w, H: h}, true
				}
			}
		}
	}
	return 0, "", protocol.Rect{}, false
}

func enumerateControls(rootHwnd uintptr, origin protocol.Rect, imgW, imgH int) []StoredControl {
	var ctrls []StoredControl
	layout := &CapturedSnapshot{ScreenBounds: origin, ImageWidth: imgW, ImageHeight: imgH}

	var handles []uintptr
	procEnumChildWindows.Call(rootHwnd, collectWindowHandle, uintptr(unsafe.Pointer(&handles)))
	for _, hwnd := range handles {
		if len(ctrls) >= 80 {
			break
		}
		vis, _, _ := procIsWindowVisible.Call(hwnd)
		if vis == 0 {
			continue
		}
		var wr winRect
		if r, _, _ := procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&wr))); r == 0 {
			continue
		}
		w := int(wr.Right - wr.Left)
		h := int(wr.Bottom - wr.Top)
		if w <= 2 || h <= 2 {
			continue
		}
		cls := getClassName(hwnd)
		role := inferWinRole(cls)
		if role == "edit" {
			const gwlStyle = ^uintptr(15) // -16
			const esPassword = 0x20
			style, _, _ := procGetWindowLongPtrW.Call(hwnd, gwlStyle)
			if style&esPassword != 0 {
				continue
			}
		}
		name := getControlTextSafe(hwnd)
		value, valueTruncated := name, false
		if role == "edit" {
			value, valueTruncated = getControlTextBounded(hwnd, maxObservedControlValue)
		}
		en, _, _ := procIsWindowEnabled.Call(hwnd)
		ctrls = append(ctrls, StoredControl{
			Handle: hwnd,
			Public: protocol.GUIControl{
				Ref:            fmt.Sprintf("c%d", len(ctrls)+1),
				Name:           name,
				Role:           role,
				Class:          cls,
				Value:          value,
				ValueTruncated: valueTruncated,
				Bounds:         controlImageBounds(layout, wr),
				Enabled:        en != 0,
			},
		})
	}
	return ctrls
}

const maxObservedControlValue = 4096

func getControlTextSafe(hwnd uintptr) string {
	value, _ := getControlTextBounded(hwnd, 512)
	return value
}

func getControlTextBounded(hwnd uintptr, limit uintptr) (string, bool) {
	var length uintptr
	r1, _, _ := procSendMessageTimeoutW.Call(hwnd, wmGetTextLength, 0, 0, smtoAbortIfHung, 200, uintptr(unsafe.Pointer(&length)))
	if r1 == 0 || length == 0 {
		return getWindowText(hwnd), false
	}
	truncated := length > limit
	length = min(length, limit)
	buf := make([]uint16, length+1)
	var copied uintptr
	r2, _, _ := procSendMessageTimeoutW.Call(hwnd, wmGetText, length+1, uintptr(unsafe.Pointer(&buf[0])), smtoAbortIfHung, 200, uintptr(unsafe.Pointer(&copied)))
	if r2 == 0 {
		return "", false
	}
	return windows.UTF16ToString(buf), truncated
}

func inferWinRole(cls string) string {
	l := strings.ToLower(cls)
	switch {
	case strings.Contains(l, "edit") || strings.Contains(l, "richedit"):
		return "edit"
	case strings.Contains(l, "button"):
		return "button"
	case strings.Contains(l, "static"):
		return "text"
	case strings.Contains(l, "combo"):
		return "combobox"
	case strings.Contains(l, "list"):
		return "list"
	default:
		return "control"
	}
}

func captureScreenOrWindow(hwnd uintptr, rect protocol.Rect) (*image.RGBA, error) {
	return captureBitmap(hwnd, rect, true)
}

func captureBitmap(hwnd uintptr, rect protocol.Rect, allowScreenFallback bool) (*image.RGBA, error) {
	if rect.W <= 0 || rect.H <= 0 {
		return nil, fmt.Errorf("invalid capture rect %+v", rect)
	}
	hdcScreen, _, _ := procGetDC.Call(0)
	if hdcScreen == 0 {
		return nil, fmt.Errorf("GetDC(0) failed")
	}
	defer procReleaseDC.Call(0, hdcScreen)

	hdcMem, _, _ := procCreateCompatibleDC.Call(hdcScreen)
	if hdcMem == 0 {
		return nil, fmt.Errorf("CreateCompatibleDC failed")
	}
	defer procDeleteDC.Call(hdcMem)

	hBmp, _, _ := procCreateCompatibleBitmap.Call(hdcScreen, uintptr(rect.W), uintptr(rect.H))
	if hBmp == 0 {
		return nil, fmt.Errorf("CreateCompatibleBitmap failed")
	}
	defer procDeleteObject.Call(hBmp)

	oldObj, _, _ := procSelectObject.Call(hdcMem, hBmp)
	defer procSelectObject.Call(hdcMem, oldObj)

	captured := false
	if hwnd != 0 {
		if r, _, _ := procPrintWindow.Call(hwnd, hdcMem, pwRenderFull); r != 0 {
			captured = true
		} else if !allowScreenFallback {
			return nil, fmt.Errorf("window preview unavailable")
		}
	}
	if !captured {
		r, _, e1 := procBitBlt.Call(hdcMem, 0, 0, uintptr(rect.W), uintptr(rect.H), hdcScreen, uintptr(int32(rect.X)), uintptr(int32(rect.Y)), srccopy|captureblt)
		if r == 0 {
			// Retry without CAPTUREBLT in case compositor rejects layered flag.
			r2, _, e2 := procBitBlt.Call(hdcMem, 0, 0, uintptr(rect.W), uintptr(rect.H), hdcScreen, uintptr(int32(rect.X)), uintptr(int32(rect.Y)), srccopy)
			if r2 == 0 {
				return nil, fmt.Errorf("BitBlt failed (rect=%+v err1=%v err2=%v)", rect, e1, e2)
			}
		}
	}

	var bi bitmapInfo
	bi.BmiHeader.BiSize = uint32(unsafe.Sizeof(bi.BmiHeader))
	bi.BmiHeader.BiWidth = int32(rect.W)
	bi.BmiHeader.BiHeight = -int32(rect.H) // top-down DIB
	bi.BmiHeader.BiPlanes = 1
	bi.BmiHeader.BiBitCount = 32
	bi.BmiHeader.BiCompression = biRGB

	raw := make([]byte, rect.W*rect.H*4)
	lines, _, _ := procGetDIBits.Call(hdcMem, hBmp, 0, uintptr(rect.H), uintptr(unsafe.Pointer(&raw[0])), uintptr(unsafe.Pointer(&bi)), dibRGBColors)
	if lines == 0 {
		return nil, fmt.Errorf("GetDIBits failed")
	}

	img := image.NewRGBA(image.Rect(0, 0, rect.W, rect.H))
	for i := 0; i < len(raw); i += 4 {
		// BGRA -> RGBA
		img.Pix[i] = raw[i+2]
		img.Pix[i+1] = raw[i+1]
		img.Pix[i+2] = raw[i]
		img.Pix[i+3] = 255
	}
	return img, nil
}

func downscaleImage(src *image.RGBA, maxW int) *image.RGBA {
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	if sw <= maxW || sw <= 0 || sh <= 0 {
		return src
	}
	dw := maxW
	dh := int(float64(sh) * float64(dw) / float64(sw))
	if dh < 1 {
		dh = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		sy := y * sh / dh
		for x := 0; x < dw; x++ {
			sx := x * sw / dw
			c := src.RGBAAt(sx, sy)
			dst.SetRGBA(x, y, color.RGBA{R: c.R, G: c.G, B: c.B, A: 255})
		}
	}
	return dst
}

func mouseAbsoluteInput(x, y int, actionFlags, mouseData uint32) (winInput, error) {
	vx := int(int32(callMetric(smXVirtualScreen)))
	vy := int(int32(callMetric(smYVirtualScreen)))
	vw := int(int32(callMetric(smCXVirtualScreen)))
	vh := int(int32(callMetric(smCYVirtualScreen)))
	var input winInput
	if vw <= 1 || vh <= 1 || x < vx || y < vy || x >= vx+vw || y >= vy+vh {
		return input, protocol.StaleGUIRefError("target point is outside the virtual screen", nil)
	}
	input.Type = inputMouse
	*(*mouseInput)(unsafe.Pointer(&input.Data[0])) = mouseInput{
		DX:        int32((x - vx) * 65535 / (vw - 1)),
		DY:        int32((y - vy) * 65535 / (vh - 1)),
		MouseData: mouseData, DwFlags: mouseEventMove | mouseEventAbs | mouseEventVirt | actionFlags,
	}
	return input, nil
}

func sendMouseAbsolute(x, y int, actionFlags uint32, mouseData uint32) error {
	input, err := mouseAbsoluteInput(x, y, actionFlags, mouseData)
	if err != nil {
		return err
	}
	return sendInputs([]winInput{input})
}

func sendClick(x, y int, action string) error {
	down, up := uint32(mouseEventLeftDn), uint32(mouseEventLeftUp)
	if action == "right_click" {
		down, up = mouseEventRightDn, mouseEventRightUp
	}
	press, err := mouseAbsoluteInput(x, y, down, 0)
	if err != nil {
		return err
	}
	release := press
	mouse := (*mouseInput)(unsafe.Pointer(&release.Data[0]))
	mouse.DwFlags = up
	inputs := []winInput{press, release}
	if action == "double_click" {
		inputs = append(inputs, press, release)
	}
	return sendInputs(inputs)
}

func keyboardInput(vk, scan uint16, flags uint32) winInput {
	input := winInput{Type: inputKeyboard}
	*(*keybdInput)(unsafe.Pointer(&input.Data[0])) = keybdInput{WVk: vk, WScan: scan, DwFlags: flags}
	return input
}

func sendInputs(inputs []winInput) error {
	if len(inputs) == 0 {
		return nil
	}
	for i := range inputs {
		if inputs[i].Type == inputMouse {
			mouse := (*mouseInput)(unsafe.Pointer(&inputs[i].Data[0]))
			mouse.DwExtraInfo = desktopInputMarker
		} else {
			keyboard := (*keybdInput)(unsafe.Pointer(&inputs[i].Data[0]))
			keyboard.DwExtraInfo = desktopInputMarker
		}
	}
	sent, _, err := procSendInput.Call(uintptr(len(inputs)), uintptr(unsafe.Pointer(&inputs[0])), unsafe.Sizeof(inputs[0]))
	if sent == 0 {
		return protocol.NewError(protocol.ErrCapabilityUnavailable, false, protocol.SideEffectNone,
			fmt.Sprintf("Windows accepted no input events: %v", err), "Verify the target window and desktop permissions.", nil)
	}
	if int(sent) != len(inputs) {
		return protocol.OutcomeUnknownError(fmt.Sprintf("Windows accepted %d of %d input events: %v", sent, len(inputs), err),
			map[string]any{"partial": true, "events_delivered": sent, "events_requested": len(inputs)})
	}
	return nil
}

func textKeyInputs(unit uint16, newlineAsKey bool) (down, up winInput) {
	if unit == '\n' {
		if newlineAsKey {
			const vkReturn = 0x0d
			scan, _, _ := procMapVirtualKeyW.Call(vkReturn, 0)
			return keyboardInput(vkReturn, uint16(scan), 0), keyboardInput(vkReturn, uint16(scan), keyEventKeyUp)
		}
		unit = '\r'
	}
	return keyboardInput(0, unit, keyEventUnicode), keyboardInput(0, unit, keyEventUnicode|keyEventKeyUp)
}

func sendUnicodeBatch(units []uint16, newlineAsKey bool) (int, error) {
	if len(units) == 0 {
		return 0, nil
	}
	inputs := make([]winInput, 0, 2*len(units))
	for _, unit := range units {
		down, up := textKeyInputs(unit, newlineAsKey)
		inputs = append(inputs, down, up)
	}
	if err := sendInputs(inputs); err != nil {
		var rpcErr *protocol.RPCError
		if errors.As(err, &rpcErr) {
			if events, ok := rpcErr.Details["events_delivered"].(uintptr); ok {
				return (int(events) + 1) / 2, err
			}
		}
		return 0, err
	}
	return len(units), nil
}

func completedTextRunes(units []uint16) int {
	count := 0
	for _, unit := range units {
		if unit < 0xd800 || unit > 0xdbff {
			count++
		}
	}
	return count
}

func parseKeyChord(chord string) ([]uint16, error) {
	modifiers := map[string]uint16{"ctrl": 0x11, "control": 0x11, "shift": 0x10, "alt": 0x12, "win": 0x5b}
	keys := map[string]uint16{
		"enter": 0x0d, "return": 0x0d, "tab": 0x09, "esc": 0x1b, "escape": 0x1b,
		"backspace": 0x08, "delete": 0x2e, "space": 0x20, "insert": 0x2d,
		"up": 0x26, "down": 0x28, "left": 0x25, "right": 0x27,
		"home": 0x24, "end": 0x23, "pageup": 0x21, "pagedown": 0x22,
	}
	invalid := func() ([]uint16, error) {
		return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone,
			"invalid key or chord: "+chord, "Use a named key or a chord such as Ctrl+S.", nil)
	}
	parts := strings.Split(strings.ToLower(chord), "+")
	if len(parts) > 5 {
		return invalid()
	}
	codes := make([]uint16, 0, len(parts))
	for _, part := range parts[:len(parts)-1] {
		vk := modifiers[strings.TrimSpace(part)]
		if vk == 0 || slices.Contains(codes, vk) {
			return invalid()
		}
		codes = append(codes, vk)
	}
	key := strings.TrimSpace(parts[len(parts)-1])
	switch {
	case keys[key] != 0:
		return append(codes, keys[key]), nil
	case len(key) == 1 && key[0] >= 'a' && key[0] <= 'z':
		return append(codes, uint16(key[0]-'a'+'A')), nil
	case len(key) == 1 && key[0] >= '0' && key[0] <= '9':
		return append(codes, uint16(key[0])), nil
	case strings.HasPrefix(key, "f"):
		if n, err := strconv.Atoi(key[1:]); err == nil && n >= 1 && n <= 24 {
			return append(codes, uint16(0x6f+n)), nil
		}
	}
	return invalid()
}

func sendNamedKey(chord string) error {
	codes, err := parseKeyChord(chord)
	if err != nil {
		return err
	}
	inputs := make([]winInput, 2*len(codes))
	for i, vk := range codes {
		var flags uint32
		if vk >= 0x21 && vk <= 0x28 || vk == 0x2d || vk == 0x2e || vk == 0x5b {
			flags = 1 // KEYEVENTF_EXTENDEDKEY
		}
		inputs[i] = keyboardInput(vk, 0, flags)
		inputs[len(inputs)-1-i] = keyboardInput(vk, 0, flags|keyEventKeyUp)
	}
	return sendInputs(inputs)
}
