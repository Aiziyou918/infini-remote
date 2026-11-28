//go:build windows

package gui

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/png"
	"runtime"
	"slices"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

func TestWindowsRealGUIBackendObserveAndLeaseMonitor(t *testing.T) {
	b := NewPlatformBackend()
	avail, reason := b.Available()
	if !avail {
		t.Skipf("interactive desktop unavailable: %s", reason)
	}

	// 1. Capture real downscaled Windows screenshot + foreground controls (read-only, zero input injection).
	snap, err := b.Observe(protocol.GUIObserveParams{
		IncludeControls: true,
		MaxWidth:        640,
		Format:          "png",
	})
	if err != nil {
		if avail, reason := b.Available(); !avail {
			t.Skipf("interactive desktop became unavailable: %s", reason)
		}
		t.Fatalf("real Windows Observe failed: %v", err)
	}
	if snap.ImageWidth <= 0 || snap.ImageWidth > 640 || snap.ImageHeight <= 0 {
		t.Fatalf("unexpected image dimensions: %dx%d", snap.ImageWidth, snap.ImageHeight)
	}
	if snap.DPIScale <= 0 {
		t.Fatalf("unexpected DPI scale: %f", snap.DPIScale)
	}
	img, err := png.Decode(bytes.NewReader(snap.ImageBytes))
	if err != nil {
		t.Fatalf("captured bytes are not valid PNG: %v", err)
	}
	if img.Bounds().Dx() != snap.ImageWidth || img.Bounds().Dy() != snap.ImageHeight {
		t.Fatalf("decoded PNG size %v != reported %dx%d", img.Bounds(), snap.ImageWidth, snap.ImageHeight)
	}

	// 2. Verify WH_MOUSE_LL + WH_KEYBOARD_LL + topmost overlay banner start and tear down cleanly.
	t.Cleanup(b.Close)
	if err := b.WaitForIdle(); err != nil {
		t.Skipf("desktop is in use: %v", err)
	}
	if err := b.StartLeaseMonitor(func(reason string) {}, time.Now().Add(3*time.Second)); err != nil {
		t.Fatalf("StartLeaseMonitor failed: %v", err)
	}
	t.Cleanup(func() { b.StopLeaseMonitor() })
	backend := b.(*windowsBackend)
	backend.mu.Lock()
	overlay := backend.overlay
	backend.mu.Unlock()
	if overlay == nil || len(overlay.windows) < 5 {
		t.Fatal("the upper status and display glow were not created")
	}
	for _, hwnd := range overlay.windows {
		if visible, _, _ := procIsWindowVisible.Call(hwnd); visible == 0 {
			t.Fatal("a lease overlay window did not appear")
		}
	}
	if foreground, _, _ := procGetForegroundWindow.Call(); slices.Contains(overlay.windows, foreground) {
		t.Fatal("the lease overlay took keyboard focus")
	}
	bounds, ok := windowRect(overlay.banner)
	if !ok {
		t.Fatal("the lease status card has no bounds")
	}
	monitor, _, _ := procMonitorFromWindow.Call(overlay.banner, 2)
	info := monitorInfo{Size: uint32(unsafe.Sizeof(monitorInfo{}))}
	if ok, _, _ := procGetMonitorInfoW.Call(monitor, uintptr(unsafe.Pointer(&info))); ok == 0 {
		t.Fatal("cannot locate the lease status card display")
	}
	monitorCenter := (info.WorkArea.Left + info.WorkArea.Right) / 2
	x, y := (bounds.Left+bounds.Right)/2, (bounds.Top+bounds.Bottom)/2
	if x < monitorCenter-1 || x > monitorCenter+1 || y >= info.WorkArea.Top+(info.WorkArea.Bottom-info.WorkArea.Top)/3 {
		t.Fatalf("lease card is not centered near the top: %+v", bounds)
	}
	if hit := backend.windowAt(int(x), int(y)); slices.Contains(overlay.windows, rootWindow(hit)) {
		t.Fatal("the status card intercepts pointer hit-testing")
	}
	cpuTime := func() time.Duration {
		var created, exited, kernel, user windows.Filetime
		if err := windows.GetProcessTimes(windows.CurrentProcess(), &created, &exited, &kernel, &user); err != nil {
			t.Fatal(err)
		}
		kernelTicks := uint64(kernel.HighDateTime)<<32 | uint64(kernel.LowDateTime)
		userTicks := uint64(user.HighDateTime)<<32 | uint64(user.LowDateTime)
		return time.Duration(kernelTicks+userTicks) * 100
	}
	before := cpuTime()
	time.Sleep(1100 * time.Millisecond) // Include one countdown update.
	used := cpuTime() - before
	t.Logf("lease monitor process CPU over 1.1s: %s", used)
	if used > 500*time.Millisecond {
		t.Fatalf("lease monitor consumed %s of CPU while waiting for messages", used)
	}
	b.StopLeaseMonitor()
	for _, hwnd := range overlay.windows {
		if exists, _, _ := procIsWindow.Call(hwnd); exists != 0 {
			t.Fatal("a lease overlay survived teardown")
		}
	}
}

func TestWindowsGlowFallsOffIntoTransparentInterior(t *testing.T) {
	monitor := winRect{-160, 50, 160, 230}
	strips := glowStrips(monitor, 24)
	if len(strips) != 4 {
		t.Fatalf("got %d glow strips", len(strips))
	}
	top := strips[0]
	w, h := int(top.Right-top.Left), int(top.Bottom-top.Top)
	pixels := make([]byte, w*h*4)
	fillGlowPixels(pixels, top, monitor)
	near, far := (w/2)*4, ((h-1)*w+w/2)*4
	if pixels[near+3] < 190 || pixels[far+3] > 4 {
		t.Fatalf("unexpected glow opacity, edge=%d interior=%d", pixels[near+3], pixels[far+3])
	}
	if bytes.Equal(pixels[:3], pixels[(w-1)*4:(w-1)*4+3]) {
		t.Fatal("color does not change across the top edge")
	}
}

func TestWindowsInputRevalidatesImagesAndWaitsForFocus(t *testing.T) {
	before := image.NewRGBA(image.Rect(0, 0, 50, 50))
	after := image.NewRGBA(before.Bounds())
	for i := 0; i < len(before.Pix); i += 4 {
		before.Pix[i+3], after.Pix[i+3] = 255, 255
	}
	if !imagePatchMatches(before, after, 20, 20, nil) {
		t.Fatal("identical target image was rejected")
	}
	for x := 12; x < 30; x++ {
		for y := 12; y < 30; y++ {
			after.SetRGBA(x, y, color.RGBA{R: 255, G: 255, B: 255, A: 255})
		}
	}
	if imagePatchMatches(before, after, 20, 20, nil) {
		t.Fatal("changed target point was accepted")
	}
	checks := 0
	if err := waitForActivation(func() bool { checks++; return checks == 3 }, func() error { return nil }, time.Second); err != nil {
		t.Fatalf("delayed foreground activation: %v", err)
	}
	interrupted := errors.New("human input")
	if err := waitForActivation(func() bool { return false }, func() error { return interrupted }, time.Second); !errors.Is(err, interrupted) {
		t.Fatalf("activation ignored human input: %v", err)
	}
}

func TestWindowsKeyChordRejectsUnknownNames(t *testing.T) {
	keys, err := parseKeyChord("Ctrl+Shift+S")
	if err != nil || !slices.Equal(keys, []uint16{0x11, 0x10, 'S'}) {
		t.Fatalf("physical key chord = %v, %v", keys, err)
	}
	for _, name := range []string{"", "not_a_key", "ctrl+", "ctrl+control+s", "f25"} {
		if _, err := parseKeyChord(name); err == nil {
			t.Errorf("invalid key accepted: %q", name)
		}
	}
}

func TestWindowsNativeAutomationAndForegroundGuard(t *testing.T) {
	backend := NewPlatformBackend().(*windowsBackend)
	if available, reason := backend.Available(); !available {
		t.Skipf("interactive desktop unavailable: %s", reason)
	}
	type fixture struct {
		thread              uint32
		window, edit, label uintptr
	}
	ready := make(chan fixture, 1)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		class := windows.StringToUTF16Ptr("InfiniRemoteAutomationTestWindow")
		callback := syscall.NewCallback(func(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
			ret, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
			return ret
		})
		wc := wndClassExW{CbSize: uint32(unsafe.Sizeof(wndClassExW{})), LpszClassName: class, LpfnWndProc: callback}
		procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
		window, _, _ := procCreateWindowExW.Call(wsExToolWindow|wsExNoActivate,
			uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(windows.StringToUTF16Ptr("Infini Remote automation test"))),
			wsPopup, 30, 30, 280, 120, 0, 0, 0, 0)
		if window == 0 {
			ready <- fixture{}
			return
		}
		defer procDestroyWindow.Call(window)
		child := func(class string, y uintptr) uintptr {
			hwnd, _, _ := procCreateWindowExW.Call(0, uintptr(unsafe.Pointer(windows.StringToUTF16Ptr(class))),
				uintptr(unsafe.Pointer(windows.StringToUTF16Ptr("initial"))), 0x50000000, 10, y, 240, 25, window, 0, 0, 0)
			return hwnd
		}
		edit, label := child("Edit", 10), child("Static", 50)
		procShowWindow.Call(window, swShowNoActivate)
		ready <- fixture{windows.GetCurrentThreadId(), window, edit, label}
		var msg winMsg
		for {
			r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
			if int32(r) <= 0 {
				return
			}
			procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
			procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
		}
	}()
	fixtureWindow := <-ready
	if fixtureWindow.thread != 0 {
		t.Cleanup(func() {
			procPostThreadMessageW.Call(uintptr(fixtureWindow.thread), wmQuit, 0, 0)
			<-stopped
		})
	}
	if fixtureWindow.window == 0 || fixtureWindow.edit == 0 || fixtureWindow.label == 0 {
		t.Fatal("could not create the test window and controls")
	}
	origin := protocol.Rect{X: 30, Y: 30, W: 280, H: 120}
	snapshot := &StoredSnapshot{Captured: &CapturedSnapshot{WindowHandle: fixtureWindow.window, WindowBounds: &origin, ImageWidth: 280, ImageHeight: 120}}
	controls := automationControls(fixtureWindow.window, origin, 280, 120)
	var edit *StoredControl
	for i := range controls {
		if controls[i].Handle == fixtureWindow.edit {
			edit = &controls[i]
			break
		}
	}
	if edit == nil {
		t.Fatalf("UI Automation did not enumerate the test Edit: %+v", controls)
	}
	mechanism, err := backend.ActControl(snapshot, edit, protocol.GUIActParams{Action: "set_text", Text: "中文 UIA"})
	if err != nil || mechanism != "ui_automation" || getControlTextSafe(fixtureWindow.edit) != "中文 UIA" {
		t.Fatalf("UI Automation set and readback failed: %s, %v", mechanism, err)
	}
	var rpcErr *protocol.RPCError
	labelBounds, _ := windowRect(fixtureWindow.label)
	label := &StoredControl{Handle: fixtureWindow.label, Public: protocol.GUIControl{Class: "Static", Name: "initial", Bounds: controlImageBounds(snapshot.Captured, labelBounds)}}
	_, err = backend.ActControl(snapshot, label, protocol.GUIActParams{Action: "set_text", Text: "wrong target"})
	if !errors.As(err, &rpcErr) || rpcErr.Code != protocol.ErrCapabilityUnavailable || getControlTextSafe(fixtureWindow.label) != "initial" {
		t.Fatalf("unsupported control accepted a text write: %v", err)
	}
	desktopSnapshot := &StoredSnapshot{Captured: &CapturedSnapshot{ForegroundWindow: fixtureWindow.window}}
	if err := backend.ValidateInput(desktopSnapshot, 0, 0, protocol.GUIActParams{Action: "key", Keys: "Ctrl+S"}); !errors.As(err, &rpcErr) || rpcErr.Code != protocol.ErrStaleGUIRef {
		t.Fatalf("key action for a background window was not rejected: %v", err)
	}
}
