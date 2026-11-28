//go:build windows

package gui

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

var (
	procMonitorFromWindow      = user32DLL.NewProc("MonitorFromWindow")
	procIsIconic               = user32DLL.NewProc("IsIconic")
	procQueryNotificationState = windows.NewLazySystemDLL("shell32.dll").NewProc("SHQueryUserNotificationState")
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

func desktopActivationAllowed(target uintptr) error {
	if visible, _, _ := procIsWindowVisible.Call(target); visible == 0 {
		return protocol.StaleGUIRefError("the target window is no longer visible", nil)
	}
	if minimized, _, _ := procIsIconic.Call(target); minimized != 0 {
		return protocol.StaleGUIRefError("the target window is minimized", nil)
	}
	if err := onCurrentVirtualDesktop(target); err != nil {
		return err
	}
	fg, _, _ := procGetForegroundWindow.Call()
	if rootWindow(fg) == target {
		return nil
	}
	var status uint32
	hr, _, _ := procQueryNotificationState.Call(uintptr(unsafe.Pointer(&status)))
	if !uiaFailed(hr) && (status == 2 || status == 3 || status == 4) || foregroundFillsMonitor(fg) {
		return protocol.NewError(protocol.ErrCapabilityUnavailable, true, protocol.SideEffectNone,
			"the current foreground application is full-screen or presenting", "Wait for the user to leave full-screen or presentation mode.", nil)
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
	target = rootWindow(target)
	if err := desktopActivationAllowed(target); err != nil {
		return false, err
	}
	if err := guard(); err != nil {
		return false, err
	}
	fg, _, _ := procGetForegroundWindow.Call()
	if fg != 0 && rootWindow(fg) == target {
		return false, nil
	}

	lease.activated.Store(target)
	procSetForegroundWindow.Call(target)
	matches := func() bool {
		fg, _, _ := procGetForegroundWindow.Call()
		return fg != 0 && rootWindow(fg) == target
	}
	if err := waitForActivation(matches, guard, 350*time.Millisecond); err != nil {
		var rpcErr *protocol.RPCError
		details := map[string]any{}
		if errors.As(err, &rpcErr) && rpcErr.Details["human_yielded"] == true {
			details["human_yielded"] = true
		}
		return false, protocol.OutcomeUnknownError("requested foreground activation could not be confirmed: "+err.Error(), details)
	}
	return true, nil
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
			return fmt.Errorf("the target did not become the foreground window in time")
		}
		time.Sleep(15 * time.Millisecond)
	}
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
	for _, r := range b.overlay.regions {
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
