//go:build windows

package gui

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"runtime"
	"strings"
	"sync"
	"syscall"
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
	procGetForegroundWindow        = user32DLL.NewProc("GetForegroundWindow")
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
	smXVirtualScreen = 76
	smYVirtualScreen = 77
	smCXVirtualScreen = 78
	smCYVirtualScreen = 79
	smCXScreen       = 0
	srccopy          = 0x00CC0020
	captureblt       = 0x40000000
	biRGB            = 0
	dibRGBColors     = 0
	pwRenderFull     = 0x00000002
	gaRoot           = 2
	wmGetText        = 0x000D
	wmGetTextLength  = 0x000E
	wmSetText        = 0x000C
	bmClick          = 0x00F5
	wmQuit           = 0x0012
	wmPaint          = 0x000F
	smtoAbortIfHung  = 0x0002
	whKeyboardLL     = 13
	whMouseLL        = 14
	llmhfInjected    = 0x00000001
	llkhfInjected    = 0x00000010
	inputMouse       = 0
	inputKeyboard    = 1
	mouseEventMove   = 0x0001
	mouseEventLeftDn = 0x0002
	mouseEventLeftUp = 0x0004
	mouseEventRightDn = 0x0008
	mouseEventRightUp = 0x0010
	mouseEventWheel  = 0x0800
	mouseEventAbs    = 0x8000
	mouseEventVirt   = 0x4000
	keyEventKeyUp    = 0x0002
	keyEventUnicode  = 0x0004
	wsPopup          = 0x80000000
	wsExTopmost      = 0x00000008
	wsExToolWindow   = 0x00000080
	wsExLayered      = 0x00080000
	wsExNoActivate   = 0x08000000
	lwaAlpha         = 0x00000002
	swShowNoActivate = 4
	dtCenter         = 0x00000001
	dtVCenter        = 0x00000004
	dtSingleLine     = 0x00000020
	transparentBk    = 1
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
	mu            sync.Mutex
	hookThreadID  uint32
	hookStopCh    chan struct{}
	overlayHwnd   uintptr
	overlayText   string
	selfElevated  bool
	dpiInitOnce   sync.Once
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
	var winTitle string
	var winBounds *protocol.Rect
	captureRect := protocol.Rect{X: vx, Y: vy, W: vw, H: vh}

	if params.WindowTitle != "" {
		hwnd, title, rect, found := findWindowByTitle(params.WindowTitle)
		if !found {
			return nil, protocol.NewError(protocol.ErrNotFound, false, protocol.SideEffectNone, fmt.Sprintf("window matching %q not found", params.WindowTitle), "Call gui.observe without window_title or gui.wait for the window.", nil)
		}
		targetHwnd = hwnd
		winTitle = title
		winBounds = &rect
		captureRect = rect
	} else {
		fg, _, _ := procGetForegroundWindow.Call()
		if fg != 0 {
			winTitle = getWindowText(fg)
		}
	}

	img, err := captureScreenOrWindow(targetHwnd, captureRect)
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

	dpi := 96.0
	if procGetDpiForSystem.Find() == nil {
		if d, _, _ := procGetDpiForSystem.Call(); d > 0 {
			dpi = float64(d)
		}
	}

	var controls []StoredControl
	if params.IncludeControls {
		enumRoot := targetHwnd
		if enumRoot == 0 {
			enumRoot, _, _ = procGetForegroundWindow.Call()
		}
		if enumRoot != 0 {
			controls = enumerateControls(enumRoot, captureRect, img.Bounds().Dx(), img.Bounds().Dy())
		}
	}

	return &CapturedSnapshot{
		ImageBytes:   buf.Bytes(),
		ImageMime:    mime,
		ImageWidth:   img.Bounds().Dx(),
		ImageHeight:  img.Bounds().Dy(),
		ScreenBounds: protocol.Rect{X: vx, Y: vy, W: vw, H: vh},
		WindowHandle: targetHwnd,
		WindowTitle:  winTitle,
		WindowBounds: winBounds,
		DPIScale:     dpi / 96.0,
		Controls:     controls,
	}, nil
}

func (b *windowsBackend) ValidateSnapshotStillValid(snap *StoredSnapshot) error {
	if snap.Captured.WindowHandle != 0 {
		ok, _, _ := procIsWindow.Call(snap.Captured.WindowHandle)
		if ok == 0 {
			return protocol.StaleGUIRefError("target window no longer exists", map[string]any{"window_title": snap.Captured.WindowTitle})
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

func (b *windowsBackend) ActControl(snap *StoredSnapshot, ctrl *StoredControl, params protocol.GUIActParams) (string, bool, error) {
	if ctrl.Handle == 0 {
		return "", false, protocol.StaleGUIRefError("control handle unavailable", nil)
	}
	ok, _, _ := procIsWindow.Call(ctrl.Handle)
	if ok == 0 {
		return "", false, protocol.StaleGUIRefError("control handle no longer valid", map[string]any{"control_ref": ctrl.Public.Ref})
	}
	if err := b.checkUIPI(ctrl.Handle); err != nil {
		return "", false, err
	}

	// Layer 1: Non-mouse/keyboard Win32 control interfaces (WM_SETTEXT, BM_CLICK).
	switch params.Action {
	case "set_text", "type":
		if !params.AllowRealInput || params.Action == "set_text" {
			ptr, err := windows.UTF16PtrFromString(params.Text)
			if err != nil {
				return "", false, err
			}
			var res uintptr
			r1, _, _ := procSendMessageTimeoutW.Call(ctrl.Handle, wmSetText, 0, uintptr(unsafe.Pointer(ptr)), smtoAbortIfHung, 2000, uintptr(unsafe.Pointer(&res)))
			if r1 != 0 {
				return "control_api", false, nil
			}
			if !params.AllowRealInput {
				return "", false, protocol.NewError(protocol.ErrCapabilityUnavailable, false, protocol.SideEffectNone, "control did not accept WM_SETTEXT and allow_real_input=false", "Set allow_real_input=true to use shared-desktop keyboard input.", nil)
			}
		}
	case "invoke", "click":
		if !params.AllowRealInput || params.Action == "invoke" {
			cls := strings.ToLower(ctrl.Public.Class)
			if strings.Contains(cls, "button") {
				var res uintptr
				r1, _, _ := procSendMessageTimeoutW.Call(ctrl.Handle, bmClick, 0, 0, smtoAbortIfHung, 2000, uintptr(unsafe.Pointer(&res)))
				if r1 != 0 {
					return "control_api", false, nil
				}
			}
			if !params.AllowRealInput {
				return "", false, protocol.NewError(protocol.ErrCapabilityUnavailable, false, protocol.SideEffectNone, "control does not support direct Win32 invoke without real input", "Set allow_real_input=true to click via shared-desktop lease.", nil)
			}
		}
	}

	// Fallback to Layer 3 (real input at control center) only if explicitly allowed.
	cx := ctrl.Public.Bounds.X + ctrl.Public.Bounds.W/2
	cy := ctrl.Public.Bounds.Y + ctrl.Public.Bounds.H/2
	sx, sy, err := MapImageToScreen(snap.Captured, cx, cy)
	if err != nil {
		return "", false, err
	}
	if err := b.ActCoordinate(snap, sx, sy, params); err != nil {
		return "", false, err
	}
	return "send_input", true, nil
}

func (b *windowsBackend) ActCoordinate(snap *StoredSnapshot, screenX, screenY int, params protocol.GUIActParams) error {
	// Occlusion check: verify the pixel under (screenX, screenY) belongs to the expected target window (if window-scoped).
	ptPacked := uintptr(uint32(int32(screenX))) | (uintptr(uint32(int32(screenY))) << 32)
	hitHwnd, _, _ := procWindowFromPoint.Call(ptPacked)
	if hitHwnd != 0 {
		if err := b.checkUIPI(hitHwnd); err != nil {
			return err
		}
		if snap.Captured.WindowHandle != 0 {
			hitRoot, _, _ := procGetAncestor.Call(hitHwnd, gaRoot)
			targetRoot, _, _ := procGetAncestor.Call(snap.Captured.WindowHandle, gaRoot)
			if targetRoot == 0 {
				targetRoot = snap.Captured.WindowHandle
			}
			if hitRoot != targetRoot && hitHwnd != snap.Captured.WindowHandle {
				return protocol.StaleGUIRefError("target coordinate is occluded by another window", map[string]any{
					"expected_window":  snap.Captured.WindowTitle,
					"occluding_window": getWindowText(hitRoot),
					"screen_x":         screenX,
					"screen_y":         screenY,
				})
			}
		}
	}

	switch params.Action {
	case "move":
		return sendMouseAbsolute(screenX, screenY, 0, 0)
	case "click":
		if err := sendMouseAbsolute(screenX, screenY, mouseEventLeftDn, 0); err != nil {
			return err
		}
		time.Sleep(15 * time.Millisecond)
		return sendMouseAbsolute(screenX, screenY, mouseEventLeftUp, 0)
	case "double_click":
		for i := 0; i < 2; i++ {
			if err := sendMouseAbsolute(screenX, screenY, mouseEventLeftDn, 0); err != nil {
				return err
			}
			time.Sleep(15 * time.Millisecond)
			if err := sendMouseAbsolute(screenX, screenY, mouseEventLeftUp, 0); err != nil {
				return err
			}
			time.Sleep(40 * time.Millisecond)
		}
		return nil
	case "right_click":
		if err := sendMouseAbsolute(screenX, screenY, mouseEventRightDn, 0); err != nil {
			return err
		}
		time.Sleep(15 * time.Millisecond)
		return sendMouseAbsolute(screenX, screenY, mouseEventRightUp, 0)
	case "scroll":
		delta := params.ScrollDelta
		if delta == 0 {
			delta = -120
		}
		return sendMouseAbsolute(screenX, screenY, mouseEventWheel, uint32(int32(delta)))
	case "type":
		if params.X != nil && params.Y != nil {
			_ = sendMouseAbsolute(screenX, screenY, mouseEventLeftDn, 0)
			time.Sleep(15 * time.Millisecond)
			_ = sendMouseAbsolute(screenX, screenY, mouseEventLeftUp, 0)
			time.Sleep(25 * time.Millisecond)
		}
		return sendUnicodeText(params.Text)
	case "key":
		return sendNamedKey(params.Keys)
	default:
		return protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "unsupported gui action: "+params.Action, "", nil)
	}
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
		return nil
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

// StartLeaseMonitor installs WH_MOUSE_LL + WH_KEYBOARD_LL hooks on a dedicated OS thread with message pump
// and displays a topmost non-activating overlay banner while the AI holds the shared-desktop lease.
func (b *windowsBackend) StartLeaseMonitor(onHumanYield func(reason string), bannerText string) error {
	b.StopLeaseMonitor()

	readyCh := make(chan error, 1)
	stopCh := make(chan struct{})

	b.mu.Lock()
	b.hookStopCh = stopCh
	b.overlayText = bannerText
	b.mu.Unlock()

	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		tid := windows.GetCurrentThreadId()
		b.mu.Lock()
		b.hookThreadID = tid
		b.mu.Unlock()

		var lastPhysPt winPoint
		var hasLastPhys bool
		var yieldOnce sync.Once
		trigger := func(reason string) {
			yieldOnce.Do(func() {
				go onHumanYield(reason)
			})
		}

		mouseProc := syscall.NewCallback(func(code int, wParam uintptr, lParam uintptr) uintptr {
			if code >= 0 && lParam != 0 {
				info := (*msllHookStruct)(*(*unsafe.Pointer)(unsafe.Pointer(&lParam)))
				if (info.Flags & llmhfInjected) == 0 {
					// Physical mouse event: ignore tiny 1-8px sensor jitter on move, yield immediately on real move or click.
					const wmMouseMove = 0x0200
					if wParam != wmMouseMove {
						trigger("physical_mouse_button_or_wheel")
					} else {
						if !hasLastPhys {
							lastPhysPt = info.Pt
							hasLastPhys = true
						} else {
							dx := float64(info.Pt.X - lastPhysPt.X)
							dy := float64(info.Pt.Y - lastPhysPt.Y)
							if math.Hypot(dx, dy) >= 10.0 {
								trigger("physical_mouse_movement")
							}
						}
					}
				}
			}
			ret, _, _ := procCallNextHookEx.Call(0, uintptr(code), wParam, lParam)
			return ret
		})

		kbdProc := syscall.NewCallback(func(code int, wParam uintptr, lParam uintptr) uintptr {
			if code >= 0 && lParam != 0 {
				info := (*kbdllHookStruct)(*(*unsafe.Pointer)(unsafe.Pointer(&lParam)))
				if (info.Flags & llkhfInjected) == 0 {
					trigger("physical_keyboard_input")
				}
			}
			ret, _, _ := procCallNextHookEx.Call(0, uintptr(code), wParam, lParam)
			return ret
		})

		hMouse, _, e1 := procSetWindowsHookExW.Call(whMouseLL, mouseProc, 0, 0)
		hKbd, _, e2 := procSetWindowsHookExW.Call(whKeyboardLL, kbdProc, 0, 0)
		if hMouse == 0 || hKbd == 0 {
			if hMouse != 0 {
				procUnhookWindowsHookEx.Call(hMouse)
			}
			if hKbd != 0 {
				procUnhookWindowsHookEx.Call(hKbd)
			}
			readyCh <- fmt.Errorf("SetWindowsHookEx failed: mouse=%v kbd=%v", e1, e2)
			return
		}

		overlayHwnd := createLeaseOverlayBanner(bannerText)
		b.mu.Lock()
		b.overlayHwnd = overlayHwnd
		b.mu.Unlock()

		readyCh <- nil

		var msg winMsg
		for {
			r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
			if int32(r) <= 0 {
				break
			}
		}

		if overlayHwnd != 0 {
			procDestroyWindow.Call(overlayHwnd)
		}
		procUnhookWindowsHookEx.Call(hMouse)
		procUnhookWindowsHookEx.Call(hKbd)
		close(stopCh)
	}()

	return <-readyCh
}

func (b *windowsBackend) StopLeaseMonitor() {
	b.mu.Lock()
	tid := b.hookThreadID
	stopCh := b.hookStopCh
	b.hookThreadID = 0
	b.hookStopCh = nil
	b.overlayHwnd = 0
	b.mu.Unlock()

	if tid != 0 {
		procPostThreadMessageW.Call(uintptr(tid), wmQuit, 0, 0)
		if stopCh != nil {
			select {
			case <-stopCh:
			case <-time.After(1 * time.Second):
			}
		}
	}
}

var (
	overlayClassOnce sync.Once
	overlayBannerTxt string
	overlayTxtMu     sync.RWMutex
)

func createLeaseOverlayBanner(text string) uintptr {
	overlayTxtMu.Lock()
	overlayBannerTxt = text
	overlayTxtMu.Unlock()

	clsName, _ := windows.UTF16PtrFromString("InfiniRemoteLeaseBanner")
	overlayClassOnce.Do(func() {
		wndProc := syscall.NewCallback(func(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
			if msg == wmPaint {
				var ps paintStruct
				hdc, _, _ := procBeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
				brush, _, _ := procCreateSolidBrush.Call(0x001E1E2E) // dark neutral slate
				procFillRect.Call(hdc, uintptr(unsafe.Pointer(&ps.RcPaint)), brush)
				procDeleteObject.Call(brush)
				procSetBkMode.Call(hdc, transparentBk)
				procSetTextColor.Call(hdc, 0x00FFFFFF)
				overlayTxtMu.RLock()
				t := overlayBannerTxt
				overlayTxtMu.RUnlock()
				u16, _ := windows.UTF16FromString(t)
				procDrawTextW.Call(hdc, uintptr(unsafe.Pointer(&u16[0])), uintptr(len(u16)-1), uintptr(unsafe.Pointer(&ps.RcPaint)), dtCenter|dtVCenter|dtSingleLine)
				procEndPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
				return 0
			}
			r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
			return r
		})
		wc := wndClassExW{
			CbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
			LpfnWndProc:   wndProc,
			LpszClassName: clsName,
		}
		procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	})

	screenW := int(int32(callMetric(smCXScreen)))
	w := 620
	h := 34
	x := (screenW - w) / 2
	if x < 0 {
		x = 0
	}
	title, _ := windows.UTF16PtrFromString("Infini Remote Lease")
	hwnd, _, _ := procCreateWindowExW.Call(
		wsExTopmost|wsExToolWindow|wsExLayered|wsExNoActivate,
		uintptr(unsafe.Pointer(clsName)),
		uintptr(unsafe.Pointer(title)),
		wsPopup,
		uintptr(x), 8, uintptr(w), uintptr(h),
		0, 0, 0, 0,
	)
	if hwnd != 0 {
		procSetLayeredWindowAttributes.Call(hwnd, 0, 225, lwaAlpha)
		procShowWindow.Call(hwnd, swShowNoActivate)
	}
	return hwnd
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
	var foundHwnd uintptr
	var foundTitle string
	var foundRect protocol.Rect

	cb := syscall.NewCallback(func(hwnd uintptr, lParam uintptr) uintptr {
		vis, _, _ := procIsWindowVisible.Call(hwnd)
		if vis == 0 {
			return 1
		}
		title := getWindowText(hwnd)
		if title == "" {
			return 1
		}
		if strings.Contains(strings.ToLower(title), want) {
			var wr winRect
			if r, _, _ := procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&wr))); r != 0 {
				w := int(wr.Right - wr.Left)
				h := int(wr.Bottom - wr.Top)
				if w > 0 && h > 0 {
					foundHwnd = hwnd
					foundTitle = title
					foundRect = protocol.Rect{X: int(wr.Left), Y: int(wr.Top), W: w, H: h}
					return 0
				}
			}
		}
		return 1
	})
	procEnumWindows.Call(cb, 0)
	return foundHwnd, foundTitle, foundRect, foundHwnd != 0
}

func enumerateControls(rootHwnd uintptr, origin protocol.Rect, imgW, imgH int) []StoredControl {
	var ctrls []StoredControl
	idx := 0
	scaleX := float64(imgW) / float64(origin.W)
	scaleY := float64(imgH) / float64(origin.H)

	cb := syscall.NewCallback(func(hwnd uintptr, lParam uintptr) uintptr {
		if len(ctrls) >= 80 {
			return 0
		}
		vis, _, _ := procIsWindowVisible.Call(hwnd)
		if vis == 0 {
			return 1
		}
		var wr winRect
		if r, _, _ := procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&wr))); r == 0 {
			return 1
		}
		w := int(wr.Right - wr.Left)
		h := int(wr.Bottom - wr.Top)
		if w <= 2 || h <= 2 {
			return 1
		}
		cls := getClassName(hwnd)
		name := getControlTextSafe(hwnd)
		en, _, _ := procIsWindowEnabled.Call(hwnd)
		idx++
		relX := int(float64(int(wr.Left)-origin.X) * scaleX)
		relY := int(float64(int(wr.Top)-origin.Y) * scaleY)
		relW := int(float64(w) * scaleX)
		relH := int(float64(h) * scaleY)
		ctrls = append(ctrls, StoredControl{
			Handle: hwnd,
			Public: protocol.GUIControl{
				Ref:     fmt.Sprintf("c%d", idx),
				Name:    name,
				Role:    inferWinRole(cls),
				Class:   cls,
				Value:   name,
				Bounds:  protocol.Rect{X: relX, Y: relY, W: relW, H: relH},
				Enabled: en != 0,
			},
		})
		return 1
	})
	procEnumChildWindows.Call(rootHwnd, cb, 0)
	return ctrls
}

func getControlTextSafe(hwnd uintptr) string {
	var length uintptr
	r1, _, _ := procSendMessageTimeoutW.Call(hwnd, wmGetTextLength, 0, 0, smtoAbortIfHung, 200, uintptr(unsafe.Pointer(&length)))
	if r1 == 0 || length == 0 {
		return getWindowText(hwnd)
	}
	if length > 512 {
		length = 512
	}
	buf := make([]uint16, length+1)
	var copied uintptr
	r2, _, _ := procSendMessageTimeoutW.Call(hwnd, wmGetText, length+1, uintptr(unsafe.Pointer(&buf[0])), smtoAbortIfHung, 200, uintptr(unsafe.Pointer(&copied)))
	if r2 == 0 {
		return ""
	}
	return windows.UTF16ToString(buf)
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

func sendMouseAbsolute(x, y int, actionFlags uint32, mouseData uint32) error {
	vx := int(int32(callMetric(smXVirtualScreen)))
	vy := int(int32(callMetric(smYVirtualScreen)))
	vw := int(int32(callMetric(smCXVirtualScreen)))
	vh := int(int32(callMetric(smCYVirtualScreen)))
	if vw <= 1 || vh <= 1 {
		return fmt.Errorf("invalid virtual screen bounds")
	}
	nx := int32(((x - vx) * 65535) / (vw - 1))
	ny := int32(((y - vy) * 65535) / (vh - 1))

	var inp winInput
	inp.Type = inputMouse
	mi := mouseInput{
		DX:        nx,
		DY:        ny,
		MouseData: mouseData,
		DwFlags:   mouseEventMove | mouseEventAbs | mouseEventVirt | actionFlags,
	}
	*(*mouseInput)(unsafe.Pointer(&inp.Data[0])) = mi
	sent, _, e1 := procSendInput.Call(1, uintptr(unsafe.Pointer(&inp)), unsafe.Sizeof(inp))
	if sent == 0 {
		return fmt.Errorf("SendInput mouse failed: %v", e1)
	}
	return nil
}

func sendUnicodeText(text string) error {
	for _, r := range text {
		var down, up winInput
		down.Type = inputKeyboard
		*(*keybdInput)(unsafe.Pointer(&down.Data[0])) = keybdInput{
			WScan:   uint16(r),
			DwFlags: keyEventUnicode,
		}
		up.Type = inputKeyboard
		*(*keybdInput)(unsafe.Pointer(&up.Data[0])) = keybdInput{
			WScan:   uint16(r),
			DwFlags: keyEventUnicode | keyEventKeyUp,
		}
		inputs := [2]winInput{down, up}
		sent, _, e1 := procSendInput.Call(2, uintptr(unsafe.Pointer(&inputs[0])), unsafe.Sizeof(down))
		if sent == 0 {
			return fmt.Errorf("SendInput unicode failed: %v", e1)
		}
	}
	return nil
}

func sendNamedKey(key string) error {
	vkMap := map[string]uint16{
		"enter": 0x0D, "return": 0x0D, "tab": 0x09, "esc": 0x1B, "escape": 0x1B,
		"backspace": 0x08, "delete": 0x2E, "space": 0x20,
		"up": 0x26, "down": 0x28, "left": 0x25, "right": 0x27,
	}
	vk, ok := vkMap[strings.ToLower(strings.TrimSpace(key))]
	if !ok {
		return sendUnicodeText(key)
	}
	var down, up winInput
	down.Type = inputKeyboard
	*(*keybdInput)(unsafe.Pointer(&down.Data[0])) = keybdInput{WVk: vk}
	up.Type = inputKeyboard
	*(*keybdInput)(unsafe.Pointer(&up.Data[0])) = keybdInput{WVk: vk, DwFlags: keyEventKeyUp}
	inputs := [2]winInput{down, up}
	sent, _, e1 := procSendInput.Call(2, uintptr(unsafe.Pointer(&inputs[0])), unsafe.Sizeof(down))
	if sent == 0 {
		return fmt.Errorf("SendInput key failed: %v", e1)
	}
	return nil
}
