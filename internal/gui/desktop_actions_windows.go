//go:build windows

package gui

import (
	"bytes"
	"errors"
	"image"
	"os"
	"runtime"
	"strconv"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

var (
	procMonitorFromWindow      = user32DLL.NewProc("MonitorFromWindow")
	procIsIconic               = user32DLL.NewProc("IsIconic")
	procQueryNotificationState = windows.NewLazySystemDLL("shell32.dll").NewProc("SHQueryUserNotificationState")
	procAttachThreadInput      = user32DLL.NewProc("AttachThreadInput")
	procGetWindow              = user32DLL.NewProc("GetWindow")
	procGetWindowLongPtrW      = user32DLL.NewProc("GetWindowLongPtrW")
	desktopManagerCLSID        = windows.GUID{Data1: 0xaa509086, Data2: 0x5ca9, Data3: 0x4c25, Data4: [8]byte{0x8f, 0x95, 0x58, 0x9d, 0x3c, 0x07, 0xb4, 0x8a}}
	desktopManagerIID          = windows.GUID{Data1: 0xa5cd92ff, Data2: 0x29be, Data3: 0x454c, Data4: [8]byte{0x8d, 0x04, 0xd8, 0x28, 0x79, 0xfb, 0x3f, 0x1b}}
)

func onCurrentVirtualDesktop(hwnd uintptr) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if hr, _, _ := procCoInitializeEx.Call(0, 0); uiaFailed(hr) {
		return controlUnavailable("cannot verify the current Windows virtual desktop")
	}
	defer procCoUninitialize.Call()
	var manager *uiaObject
	hr, _, _ := procCoCreateInstance.Call(uintptr(unsafe.Pointer(&desktopManagerCLSID)), 0, 1,
		uintptr(unsafe.Pointer(&desktopManagerIID)), uintptr(unsafe.Pointer(&manager)))
	if uiaFailed(hr) || manager == nil {
		return controlUnavailable("cannot verify the current Windows virtual desktop")
	}
	defer manager.call(comRelease)
	var current int32
	const isWindowOnCurrentVirtualDesktop = 3
	if uiaFailed(manager.call(isWindowOnCurrentVirtualDesktop, hwnd, uintptr(unsafe.Pointer(&current)))) {
		return controlUnavailable("cannot verify which virtual desktop owns the target")
	}
	if current == 0 {
		return controlUnavailable("the target is on another Windows virtual desktop")
	}
	return nil
}

func windowRect(hwnd uintptr) (winRect, bool) {
	var bounds winRect
	r, _, _ := procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&bounds)))
	return bounds, r != 0 && bounds.Right > bounds.Left && bounds.Bottom > bounds.Top
}

var fullscreenIdleThreshold = sync.OnceValue(func() time.Duration {
	if seconds, err := strconv.Atoi(os.Getenv("RW_GUI_FULLSCREEN_IDLE_SECONDS")); err == nil && seconds > 0 && seconds <= 86400 {
		return time.Duration(seconds) * time.Second
	}
	return 5 * time.Minute
})

const (
	notificationNotPresent = 1
	notificationBusy       = 2
	notificationDirect3D   = 3
	notificationPresenting = 4
)

func desktopNotificationState() uint32 {
	var status uint32
	if hr, _, _ := procQueryNotificationState.Call(uintptr(unsafe.Pointer(&status))); uiaFailed(hr) {
		return 0
	}
	return status
}

func desktopOverlayObscuresForeground(fg uintptr) bool {
	switch desktopNotificationState() {
	case notificationNotPresent, notificationBusy, notificationDirect3D, notificationPresenting:
		return true
	}
	return foregroundFillsMonitor(fg)
}

func foregroundSwitchBlock(status uint32, fullscreen, video bool, idle time.Duration) string {
	switch {
	case status == notificationNotPresent:
		return "the desktop session is locked or inactive"
	case status == notificationPresenting || (status == notificationBusy && !fullscreen):
		return "Windows is in presentation mode"
	case video:
		return "Windows reports active video playback"
	case (status == notificationDirect3D || fullscreen) && idle < fullscreenIdleThreshold():
		return "the foreground application is full-screen and the user was recently active"
	default:
		return ""
	}
}

type foregroundFailure struct {
	target, foreground uintptr
	retryAfter         time.Time
}

var errForegroundTimeout = errors.New("the target did not become the foreground window in time")

func (b *windowsBackend) desktopActivationAllowed(target uintptr) error {
	if err := desktopTargetAvailable(target, false); err != nil {
		return err
	}
	fg, _, _ := procGetForegroundWindow.Call()
	if rootWindow(fg) == target {
		return nil
	}
	b.mu.Lock()
	failed := b.focusFailure
	b.mu.Unlock()
	if failed.target == target && failed.foreground == rootWindow(fg) && time.Now().Before(failed.retryAfter) {
		return protocol.NewError(protocol.ErrCapabilityUnavailable, false, protocol.SideEffectNone,
			"Windows recently denied foreground activation", "Wait for the desktop state to change, ask the user to bring the target forward, or use a control action.", nil)
	}
	return b.foregroundPermission(fg)
}

func desktopTargetAvailable(target uintptr, allowMinimized bool) error {
	if visible, _, _ := procIsWindowVisible.Call(target); visible == 0 {
		return protocol.StaleGUIRefError("the target window is no longer visible", nil)
	}
	if !allowMinimized && isWindowMinimized(target) {
		return protocol.StaleGUIRefError("the target window is minimized", map[string]any{"window_minimized": true})
	}
	return onCurrentVirtualDesktop(target)
}

func isWindowMinimized(hwnd uintptr) bool {
	minimized, _, _ := procIsIconic.Call(hwnd)
	return minimized != 0
}

func (b *windowsBackend) foregroundPermission(fg uintptr) error {
	fullscreen := foregroundFillsMonitor(fg)
	status := desktopNotificationState()
	idle := b.inputState.physicalIdle()
	reason := foregroundSwitchBlock(status, fullscreen, false, idle)
	if reason == "" && foregroundVideoPlaying() {
		reason = foregroundSwitchBlock(status, fullscreen, true, idle)
	}
	if reason != "" {
		return protocol.NewError(protocol.ErrCapabilityUnavailable, false, protocol.SideEffectNone,
			reason, "Wait for the foreground activity to end or use a control action.", nil)
	}
	return nil
}

func foregroundFillsMonitor(hwnd uintptr) bool {
	switch getClassName(hwnd) {
	case "Progman", "WorkerW", "Shell_TrayWnd", "Shell_SecondaryTrayWnd":
		return false
	}
	bounds, ok := windowRect(hwnd)
	if !ok {
		return false
	}
	monitor, _, _ := procMonitorFromWindow.Call(hwnd, 2) // MONITOR_DEFAULTTONEAREST
	info := monitorInfo{Size: uint32(unsafe.Sizeof(monitorInfo{}))}
	if ok, _, _ := procGetMonitorInfoW.Call(monitor, uintptr(unsafe.Pointer(&info))); ok == 0 {
		return false
	}
	m := info.Bounds
	return bounds.Left <= m.Left && bounds.Top <= m.Top && bounds.Right >= m.Right && bounds.Bottom >= m.Bottom
}

func (b *windowsBackend) activateDesktopTarget(target uintptr, lease *desktopLease, guard func() error) (bool, error) {
	activated, _, err := b.activateDesktopTargetForAction(target, lease, guard, nil)
	return activated, err
}

func (b *windowsBackend) activateDesktopTargetForAction(target uintptr, lease *desktopLease, guard func() error, canDirectPoint func() bool) (bool, bool, error) {
	target = rootWindow(target)
	if err := b.desktopActivationAllowed(target); err != nil {
		return false, false, err
	}
	if err := guard(); err != nil {
		return false, false, err
	}
	fg, _, _ := procGetForegroundWindow.Call()
	if fg != 0 && rootWindow(fg) == target {
		return false, false, nil
	}

	lease.activated.Store(target)
	lease.previousWindow.Store(previousApplicationWindow(target))
	requested, err := requestForegroundWindow(target, fg, guard)
	if err != nil {
		lease.activated.Store(0)
		return false, false, err
	}
	matches := func() bool {
		fg, _, _ := procGetForegroundWindow.Call()
		return fg != 0 && rootWindow(fg) == target
	}
	waitBudget := 350 * time.Millisecond
	if !requested {
		waitBudget = 50 * time.Millisecond
	}
	err = waitForActivation(matches, guard, waitBudget)
	var clicked bool
	if errors.Is(err, errForegroundTimeout) {
		clicked, err = b.tryTaskbarActivate(target, fg, lease, guard)
		if err == nil {
			err = waitForActivation(matches, guard, 350*time.Millisecond)
		}
	}
	if err != nil {
		currentFg, _, _ := procGetForegroundWindow.Call()
		foregroundUnchanged := rootWindow(currentFg) == rootWindow(fg) && rootWindow(currentFg) != target
		if !clicked && foregroundUnchanged && !isHumanYieldError(err) && canDirectPoint != nil && canDirectPoint() {
			return false, true, nil
		}
		if !clicked && foregroundUnchanged {
			lease.activated.Store(0)
		}
		classified := classifyActivationFailure(err, requested, clicked, foregroundUnchanged)
		if !isHumanYieldError(err) && classified.Code != protocol.ErrStaleGUIRef {
			b.mu.Lock()
			b.focusFailure = foregroundFailure{target: target, foreground: rootWindow(fg), retryAfter: time.Now().Add(15 * time.Second)}
			b.mu.Unlock()
		}
		return false, false, classified
	}
	return true, false, nil
}

func isHumanYieldError(err error) bool {
	var rpcErr *protocol.RPCError
	return errors.As(err, &rpcErr) && rpcErr.Details["human_yielded"] == true
}

func classifyActivationFailure(err error, requested, clicked, foregroundUnchanged bool) *protocol.RPCError {
	details := map[string]any{"windows_accepted_request": requested}
	if clicked {
		details["taskbar_click_attempted"] = true
	}
	var rpcErr *protocol.RPCError
	hasRPC := errors.As(err, &rpcErr)
	if hasRPC && rpcErr.Details["human_yielded"] == true {
		details["human_yielded"] = true
		if !clicked && foregroundUnchanged {
			return protocol.StaleGUIRefError("foreground activation interrupted before input was sent: "+rpcErr.Message, details)
		}
		return protocol.NewError(protocol.ErrOutcomeUnknown, false, protocol.SideEffectUnknown,
			"Windows did not confirm foreground activation: "+rpcErr.Message,
			"Observe the desktop again before retrying.", details)
	}
	if !clicked && foregroundUnchanged {
		if hasRPC && rpcErr.Code == protocol.ErrStaleGUIRef {
			return protocol.StaleGUIRefError(rpcErr.Message, details)
		}
		return protocol.NewError(protocol.ErrCapabilityUnavailable, false, protocol.SideEffectNone,
			"Windows did not confirm foreground activation: "+err.Error(),
			"Wait for the desktop state to change, ask the user to bring the target forward, or use a control action.", details)
	}
	return protocol.NewError(protocol.ErrOutcomeUnknown, false, protocol.SideEffectUnknown,
		"Windows did not confirm foreground activation: "+err.Error(),
		"Observe the desktop again. If Windows denied focus, ask the user to bring the target forward or use a control action.", details)
}

// Join the foreground input queue only for the activation request; never send
// modifier keys or change the window manager's foreground locking settings.
func requestForegroundWindow(target, foreground uintptr, guard func() error) (bool, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var queue winMsg
	procPeekMessageW.Call(uintptr(unsafe.Pointer(&queue)), 0, 0, 0, 0)
	if err := guard(); err != nil {
		return false, err
	}
	if desktopInputHeld() {
		return false, desktopBusy()
	}
	foregroundThread, _, _ := procGetWindowThreadProcessId.Call(foreground, 0)
	current := uintptr(windows.GetCurrentThreadId())
	if foregroundThread != 0 && foregroundThread != current {
		if ok, _, _ := procAttachThreadInput.Call(current, foregroundThread, 1); ok != 0 {
			defer procAttachThreadInput.Call(current, foregroundThread, 0)
		}
	}
	if err := guard(); err != nil {
		return false, err
	}
	now, _, _ := procGetForegroundWindow.Call()
	if rootWindow(now) != rootWindow(foreground) && rootWindow(now) != target {
		return false, protocol.StaleGUIRefError("the foreground window changed before activation", nil)
	}
	ok, _, _ := procSetForegroundWindow.Call(target)
	return ok != 0, nil
}

func previousApplicationWindow(hwnd uintptr) uintptr {
	for {
		hwnd, _, _ = procGetWindow.Call(hwnd, 3) // GW_HWNDPREV
		if hwnd == 0 {
			return 0
		}
		visible, _, _ := procIsWindowVisible.Call(hwnd)
		if visible != 0 && getClassName(hwnd) != leaseOverlayClassName {
			return hwnd
		}
	}
}

func visibleRelatedWindows(target uintptr) map[uintptr]struct{} {
	existing := make(map[uintptr]struct{})
	for _, hwnd := range topLevelWindows() {
		if getClassName(hwnd) == leaseOverlayClassName {
			continue
		}
		if visible, _, _ := procIsWindowVisible.Call(hwnd); visible != 0 && windowRelatedTo(hwnd, target) {
			existing[hwnd] = struct{}{}
		}
	}
	return existing
}

func newRelatedWindows(target, original uintptr, existing map[uintptr]struct{}) []uintptr {
	var created []uintptr
	for _, hwnd := range topLevelWindows() {
		if hwnd == target || hwnd == original || getClassName(hwnd) == leaseOverlayClassName {
			continue
		}
		if _, known := existing[hwnd]; known {
			continue
		}
		if visible, _, _ := procIsWindowVisible.Call(hwnd); visible != 0 && windowRelatedTo(hwnd, target) {
			created = append(created, hwnd)
		}
	}
	return created
}

func placeWindowAfter(hwnd, insertAfter uintptr) {
	if hwnd == 0 || insertAfter == 0 || hwnd == insertAfter {
		return
	}
	if exists, _, _ := procIsWindow.Call(hwnd); exists == 0 {
		return
	}
	if exists, _, _ := procIsWindow.Call(insertAfter); exists == 0 {
		return
	}
	if previousApplicationWindow(hwnd) == insertAfter {
		return
	}
	const gwlExStyle = ^uintptr(19) // -20
	targetStyle, _, _ := procGetWindowLongPtrW.Call(hwnd, gwlExStyle)
	anchorStyle, _, _ := procGetWindowLongPtrW.Call(insertAfter, gwlExStyle)
	if targetStyle&wsExTopmost == anchorStyle&wsExTopmost {
		const restoreFlags = 0x0001 | 0x0002 | 0x0010 | 0x0200 | 0x4000 // size, position, activation, owner order, async
		procSetWindowPos.Call(hwnd, insertAfter, 0, 0, 0, 0, restoreFlags)
	}
}

func (b *windowsBackend) restoreDesktopFocus(lease *desktopLease, quiet func() bool) {
	target := lease.activated.Load()
	insertAfter := lease.previousWindow.Load()
	fg, _, _ := procGetForegroundWindow.Call()
	rootForeground, original := rootWindow(fg), rootWindow(lease.initialWindow)
	control := lease.control.Load()
	if control != nil {
		target, insertAfter = control.target, control.previousWindow
	}
	if target == 0 || (control == nil && (target == original || (rootForeground != target && !windowRelatedTo(rootForeground, target)))) || !quiet() {
		return
	}
	focusTaken := rootForeground != original && (rootForeground == target || windowRelatedTo(rootForeground, target))
	if exists, _, _ := procIsWindow.Call(lease.initialWindow); exists != 0 && focusTaken {
		restoring := func() error {
			if !quiet() {
				return desktopBusy()
			}
			return nil
		}
		_, err := requestForegroundWindow(lease.initialWindow, fg, restoring)
		matches := func() bool {
			current, _, _ := procGetForegroundWindow.Call()
			return rootWindow(current) == original
		}
		if err == nil {
			err = waitForActivation(matches, restoring, 150*time.Millisecond)
		}
		if errors.Is(err, errForegroundTimeout) && time.Now().Before(lease.expires) {
			guard := func() error {
				if !time.Now().Before(lease.expires) {
					return desktopBusy()
				}
				return restoring()
			}
			currentFg, _, _ := procGetForegroundWindow.Call()
			if currentFg != 0 && rootWindow(currentFg) != original {
				if _, err := b.tryTaskbarActivate(original, currentFg, lease, guard); err == nil {
					_ = waitForActivation(matches, guard, 350*time.Millisecond)
				}
			}
		}
		if !matches() {
			if quiet() {
				lease.focusRestoreFailed.Store(true)
			}
			// Never push the still-focused window behind the previous foreground window,
			// which would route the user's typing into a hidden window.
			return
		}
	}
	if target == original || !quiet() {
		return
	}
	if insertAfter == 0 || insertAfter == target {
		insertAfter = original
	} else if exists, _, _ := procIsWindow.Call(insertAfter); exists == 0 {
		insertAfter = original
	}
	if insertAfter == 0 {
		return
	}
	placeWindowAfter(target, insertAfter)
	if control != nil {
		popupAnchor := insertAfter
		if windowRelatedTo(popupAnchor, target) {
			popupAnchor = original
		}
		popups := newRelatedWindows(target, original, control.existingRelated)
		for i := len(popups) - 1; i >= 0; i-- {
			if !quiet() {
				return
			}
			placeWindowAfter(popups[i], popupAnchor)
		}
	}
}

func windowRelatedTo(candidate, target uintptr) bool {
	if candidate == 0 || target == 0 {
		return false
	}
	pid := windowsProcessID(target)
	if pid != 0 && windowsProcessID(candidate) == pid {
		return true
	}
	for hwnd, depth := candidate, 0; hwnd != 0 && depth < 24; depth++ {
		if hwnd == target {
			return true
		}
		hwnd, _, _ = procGetWindow.Call(hwnd, 4) // GW_OWNER
	}
	return false
}

func waitForActivation(matches func() bool, guard func() error, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if err := guard(); err != nil {
			return err
		}
		if matches() {
			return nil
		}
		if time.Now().After(deadline) {
			return errForegroundTimeout
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func waitWhileLeased(guard func() error, duration time.Duration) error {
	err := waitForActivation(func() bool { return false }, guard, duration)
	if errors.Is(err, errForegroundTimeout) {
		return nil
	}
	return err
}

func waitForVisiblePoint(check func() (uintptr, error), guard func() error, timeout time.Duration) (uintptr, error) {
	var hit uintptr
	var pointErr error
	err := waitForActivation(func() bool {
		hit, pointErr = check()
		var rpcErr *protocol.RPCError
		if errors.As(pointErr, &rpcErr) {
			if _, occluded := rpcErr.Details["occluding_window"]; occluded {
				return false
			}
		}
		return true
	}, guard, timeout)
	if err != nil && !errors.Is(err, errForegroundTimeout) {
		return 0, err
	}
	return hit, pointErr
}

func captureOrigin(snapshot *CapturedSnapshot) protocol.Rect {
	if snapshot.WindowBounds != nil {
		return *snapshot.WindowBounds
	}
	return snapshot.ScreenBounds
}

func controlImageBounds(snapshot *CapturedSnapshot, bounds winRect) protocol.Rect {
	origin := captureOrigin(snapshot)
	relative := func(value, from, pixels, physical int) int {
		return int(float64(value-from) * float64(pixels) / float64(physical))
	}
	if origin.W <= 0 || origin.H <= 0 {
		return protocol.Rect{}
	}
	return protocol.Rect{
		X: relative(int(bounds.Left), origin.X, snapshot.ImageWidth, origin.W),
		Y: relative(int(bounds.Top), origin.Y, snapshot.ImageHeight, origin.H),
		W: relative(int(bounds.Right-bounds.Left), 0, snapshot.ImageWidth, origin.W),
		H: relative(int(bounds.Bottom-bounds.Top), 0, snapshot.ImageHeight, origin.H),
	}
}

func (b *windowsBackend) overlayRegions() []protocol.Rect {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.overlay == nil {
		return nil
	}
	var regions []protocol.Rect
	for i, r := range b.overlay.regions {
		hwnd := b.overlay.windows[i]
		if visible, _, _ := procIsWindowVisible.Call(hwnd); visible == 0 || overlayExcludedFromCapture(hwnd) {
			continue
		}
		regions = append(regions, protocol.Rect{X: int(r.Left), Y: int(r.Top), W: int(r.Right - r.Left), H: int(r.Bottom - r.Top)})
	}
	return regions
}

func (b *windowsBackend) verifyPointImage(snap *StoredSnapshot, x, y int) error {
	old, _, err := image.Decode(bytes.NewReader(snap.Captured.ImageBytes))
	if err != nil {
		return protocol.StaleGUIRefError("the snapshot image is no longer available", nil)
	}
	origin := captureOrigin(snap.Captured)
	fresh, err := captureScreenOrWindow(snap.Captured.WindowHandle, origin)
	if err != nil {
		return protocol.StaleGUIRefError("could not re-capture the target before sending input", nil)
	}
	fresh = downscaleImage(fresh, snap.Captured.ImageWidth)
	var ignore func(int, int) bool
	if snap.Captured.WindowHandle == 0 {
		regions := append(append([]protocol.Rect(nil), snap.Captured.OverlayRegions...), b.overlayRegions()...)
		ignore = func(ix, iy int) bool {
			sx, sy, _ := MapImageToScreen(snap.Captured, ix, iy)
			for _, r := range regions {
				if sx >= r.X && sx < r.X+r.W && sy >= r.Y && sy < r.Y+r.H {
					return true
				}
			}
			return false
		}
	}
	if !imagePatchMatches(old, fresh, x, y, ignore) {
		return protocol.StaleGUIRefError("the image around the target point changed or could not be verified", nil)
	}
	return nil
}

func imagePatchMatches(previous, current image.Image, x, y int, ignore func(int, int) bool) bool {
	if previous.Bounds() != current.Bounds() {
		return false
	}
	patch := image.Rect(x-8, y-8, x+9, y+9).Intersect(previous.Bounds())
	changed, sampled := 0, 0
	delta := func(a, b uint32) uint32 { return max(a, b) - min(a, b) }
	for iy := patch.Min.Y; iy < patch.Max.Y; iy++ {
		for ix := patch.Min.X; ix < patch.Max.X; ix++ {
			if ignore != nil && ignore(ix, iy) {
				continue
			}
			ar, ag, ab, _ := previous.At(ix, iy).RGBA()
			br, bg, bb, _ := current.At(ix, iy).RGBA()
			if delta(ar, br)+delta(ag, bg)+delta(ab, bb) > 3*28*257 {
				changed++
			}
			sampled++
		}
	}
	return sampled >= 16 && changed*5 <= sampled
}
