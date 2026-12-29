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
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"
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
		var rpcErr *protocol.RPCError
		if errors.As(err, &rpcErr) && rpcErr.Code == protocol.ErrCapabilityUnavailable && rpcErr.Details["state"] == protocol.CapSessionUnavailable {
			t.Skipf("interactive desktop capture unavailable: %v", err)
		}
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
	ended := make(chan struct{}, 1)
	if err := b.StartUsage(func() { ended <- struct{}{} }); err != nil {
		t.Fatalf("StartUsage failed: %v", err)
	}
	if !b.OverlayVisible() {
		fg, _, _ := procGetForegroundWindow.Call()
		if desktopOverlayObscuresForeground(fg) {
			t.Skip("the foreground application suppresses the overlay")
		}
		t.Fatal("the desktop-use notice did not appear before the lease")
	}
	backend := b.(*windowsBackend)
	backend.mu.Lock()
	overlay := backend.overlay
	backend.mu.Unlock()
	for _, hwnd := range overlay.windows[1:] {
		if visible, _, _ := procIsWindowVisible.Call(hwnd); visible != 0 {
			t.Fatal("glow should only appear during input")
		}
	}
	if err := b.WaitForIdle(func() error { return nil }); err != nil {
		t.Skipf("desktop is in use: %v", err)
	}
	if err := b.StartLeaseMonitor(func(reason string) {}, time.Now().Add(3*time.Second)); err != nil {
		t.Fatalf("StartLeaseMonitor failed: %v", err)
	}
	t.Cleanup(func() { b.StopLeaseMonitor() })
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
	x, y := (bounds.Left+bounds.Right)/2, (bounds.Top+bounds.Bottom)/2
	if bounds.Left < info.WorkArea.Left || bounds.Top < info.WorkArea.Top || bounds.Right > info.WorkArea.Right || bounds.Bottom > info.WorkArea.Bottom {
		t.Fatal("notice off screen")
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

	// Inject a short cursor move without clicking, then verify the lease restores it.
	backend.mu.Lock()
	lease := backend.hookState
	backend.mu.Unlock()
	if lease == nil || lease.yieldReason.Load() != nil {
		t.Skip("the user took back the desktop during the test")
	}
	if !lease.pointerKnown {
		t.Fatal("the lease did not save the cursor position")
	}
	original := lease.initialPointer
	moveX := int(original.X) + 12
	right := int(int32(callMetric(smXVirtualScreen))) + int(int32(callMetric(smCXVirtualScreen)))
	if moveX >= right {
		moveX = int(original.X) - 12
	}
	lease.pointerUsed.Store(true)
	if err := sendMouseAbsolute(moveX, int(original.Y), 0, 0); err != nil {
		t.Fatalf("test cursor move failed: %v", err)
	}
	cursor := func() winPoint {
		var p winPoint
		procGetCursorPos.Call(uintptr(unsafe.Pointer(&p)))
		return p
	}
	time.Sleep(35 * time.Millisecond)
	if reason, _ := b.StopLeaseMonitor(); reason != "" {
		t.Fatalf("the input monitor rejected the injected cursor move: %s", reason)
	}
	if got := cursor(); got.X < original.X-1 || got.X > original.X+1 || got.Y < original.Y-1 || got.Y > original.Y+1 {
		t.Fatalf("the initial cursor position was not restored: before=%v after=%v", original, got)
	}
	if !b.OverlayVisible() || backend.monitor != nil {
		t.Fatal("the notice should outlive the lease and its input hooks")
	}
	for _, hwnd := range overlay.windows[1:] {
		if visible, _, _ := procIsWindowVisible.Call(hwnd); visible != 0 {
			t.Fatal("glow still visible after release")
		}
	}
	bounds, _ = windowRect(overlay.banner)
	x, y = bounds.Right-overlay.card.px(38), bounds.Top+overlay.card.px(23)
	if !backend.pointOnUsageButton(int(x), int(y)) {
		t.Fatal("local end button missing")
	}
	point := uintptr(x-bounds.Left) | uintptr(y-bounds.Top)<<16
	procSendMessageW.Call(overlay.banner, 0x0201, 1, point)
	procSendMessageW.Call(overlay.banner, 0x0202, 0, point)
	select {
	case <-ended:
	case <-time.After(time.Second):
		t.Fatal("the local end button did not report its action")
	}
	b.StopUsage()
	for _, hwnd := range overlay.windows {
		if exists, _, _ := procIsWindow.Call(hwnd); exists != 0 {
			t.Fatal("a lease overlay survived teardown")
		}
	}
}

func TestWindowsInputMonitoringFailsClosed(t *testing.T) {
	state := &desktopInputState{}
	state.lastSeen.Store(0xfffffff0)
	state.lastPhysical.Store(0xfffffff0)
	monitor := &desktopInputMonitor{state: state}
	if !isWorkerInput(llmhfInjected, llmhfInjected, desktopInputMarker) ||
		isWorkerInput(llmhfInjected, llmhfInjected, 0) ||
		isWorkerInput(0, llmhfInjected, desktopInputMarker) {
		t.Fatal("non-worker desktop input must count as user input")
	}
	monitor.observe(0x10, true, "injected")
	if state.lastPhysical.Load() != 0xfffffff0 || !monitor.confirms(0x10, true) {
		t.Fatal("injected input was counted as physical or left unexplained")
	}
	// Windows can advance GetLastInputInfo on the next 15.6ms timer tick after worker SendInput.
	if !monitor.confirms(0x10+16, true) || !monitor.confirms(0x10+workerInputTickSkew, true) {
		t.Fatal("bounded Windows timer-tick skew after worker input was falsely rejected")
	}
	if state.lastPhysical.Load() != 0xfffffff0 {
		t.Fatal("worker tick skew was counted as physical user input")
	}
	if monitor.confirms(0x10+workerInputTickSkew+1, true) || monitor.confirms(0x10, false) {
		t.Fatal("system input beyond worker tick skew or unavailable tick was accepted without a hook event")
	}
	reasons := make(chan string, 1)
	lease := &desktopLease{onYield: func(reason string) { reasons <- reason }, initialInput: 0xfffffff0}
	monitor.lease.Store(lease)

	// Protected control actions (such as UIA Invoke/SetValue) may inject vk=0xB9
	// (LLKHF_INJECTED, extra=0) and advance GetLastInputInfo without worker markers,
	// while real/regular keys and sustained unexplained jumps fail closed.
	if monitor.isProtectedControlKey(uiaFocusUnlockVK, llkhfInjected, 0) {
		t.Fatal("vk=0xB9 was exempted outside a protected control action")
	}
	monitor.controlMu.Lock()
	monitor.controlInFlight = true
	monitor.controlStartTick = 0x100
	monitor.controlMu.Unlock()
	if !monitor.isProtectedControlKey(uiaFocusUnlockVK, llkhfInjected, 0) ||
		!monitor.isProtectedControlKey(uiaFocusUnlockVK, llkhfInjected|0x80, 0) {
		t.Fatal("UIA injected vk=0xB9 keydown/keyup was not exempted during controlInFlight")
	}
	if monitor.isProtectedControlKey(uiaFocusUnlockVK, 0, 0) ||
		monitor.isProtectedControlKey('A', llkhfInjected, 0) ||
		monitor.isProtectedControlKey(uiaFocusUnlockVK, llkhfInjected, 1) {
		t.Fatal("physical, regular, or tagged keyboard event was wrongly exempted during controlInFlight")
	}
	if !monitor.confirms(0x108, true) || state.lastPhysical.Load() != 0xfffffff0 {
		t.Fatal("in-flight protected control tick update was falsely rejected")
	}
	monitor.controlMu.Lock()
	monitor.controlInFlight = false
	monitor.controlSettling = true
	monitor.controlAnchorTick = 0x110
	monitor.hasControlAnchor = true
	monitor.controlMu.Unlock()
	if !monitor.isProtectedControlKey(uiaFocusUnlockVK, llkhfInjected|0x80, 0) {
		t.Fatal("trailing UIA vk=0xB9 keyup was not exempted during controlSettling")
	}
	if !monitor.confirms(0x110+16, true) {
		t.Fatal("bounded clock skew after control call was falsely rejected")
	}
	if !monitor.confirms(0x200, true) || !monitor.confirms(0x300, true) {
		t.Fatal("discrete async control settle tick updates were falsely rejected")
	}
	if monitor.confirms(0x400, true) {
		t.Fatal("sustained unexplained ticks during control settle were not rejected")
	}
	monitor.endControlAction()
	if monitor.isProtectedControlKey(uiaFocusUnlockVK, llkhfInjected, 0) {
		t.Fatal("vk=0xB9 remained exempted after endControlAction")
	}

	monitor.observe(0x500, false, "physical")
	if state.lastPhysical.Load() != 0x500 || !monitor.confirms(0x500, true) {
		t.Fatal("physical input was not recorded")
	}
	if monitor.confirms(0x501, true) {
		t.Fatal("new system input after physical input was accepted without a hook event")
	}
	select {
	case reason := <-reasons:
		if reason != "physical" {
			t.Fatalf("unexpected yield: %s", reason)
		}
	case <-time.After(time.Second):
		t.Fatal("physical input did not yield the lease")
	}
}

func TestWindowsTextBackpressureAndDrainBeforeRelease(t *testing.T) {
	// 1. Slow consumer: backpressure must cap in-flight runes and wait for all queued
	// runes to land before releasing foreground focus.
	var mu sync.Mutex
	var queued []rune
	var visible []rune
	released := false
	maxInFlight := 0
	var visibleAtRelease int
	stopConsumer := make(chan struct{})
	go func() {
		ticker := time.NewTicker(4 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopConsumer:
				return
			case <-ticker.C:
				mu.Lock()
				if !released && len(visible) < len(queued) {
					visible = append(visible, queued[len(visible)])
				}
				mu.Unlock()
			}
		}
	}()
	defer close(stopConsumer)

	want := []rune(strings.Repeat("0123456789", 8)) // 80 runes (~320ms to consume at 4ms/rune)
	progress := textInputProgress{
		release: func() {
			mu.Lock()
			released = true
			visibleAtRelease = len(visible)
			mu.Unlock()
		},
	}
	read := func() (string, bool) {
		mu.Lock()
		defer mu.Unlock()
		return string(visible), true
	}
	sendBatch := func(units []uint16) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		queued = append(queued, utf16.Decode(units)...)
		if inFlight := len(queued) - len(visible); inFlight > maxInFlight {
			maxInFlight = inFlight
		}
		return len(units), nil
	}
	err := typeDesktopTextWithSender(want, time.Now().Add(2*time.Second), &progress, func() error { return nil }, read, sendBatch)
	if err != nil || progress.injected != len(want) || progress.confirmed == nil || *progress.confirmed != len(want) ||
		progress.verification != protocol.GUITextSettled {
		t.Fatalf("slow consumer typing failed: injected=%d confirmed=%v verification=%s err=%v",
			progress.injected, progress.confirmed, progress.verification, err)
	}
	if visibleAtRelease != len(want) {
		t.Fatalf("foreground was released before queued keystrokes landed: visible_at_release=%d want=%d", visibleAtRelease, len(want))
	}
	if maxInFlight > textMaxInFlightRunes+8 {
		t.Fatalf("backpressure allowed %d runes in flight (limit %d+8)", maxInFlight, textMaxInFlightRunes)
	}

	// 2. Lease time limit reached on very long text with slow consumer:
	// drains remaining in-flight runes before release and hints set_text.
	mu.Lock()
	queued, visible, released, visibleAtRelease = nil, nil, false, 0
	mu.Unlock()
	longWant := []rune(strings.Repeat("abcdefghij", 100)) // 1000 runes
	longProgress := textInputProgress{
		release: func() {
			mu.Lock()
			released = true
			visibleAtRelease = len(visible)
			mu.Unlock()
		},
	}
	err = typeDesktopTextWithSender(longWant, time.Now().Add(450*time.Millisecond), &longProgress, func() error { return nil }, read, sendBatch)
	var rpcErr *protocol.RPCError
	if !errors.As(err, &rpcErr) || rpcErr.SideEffectState != protocol.SideEffectApplied || rpcErr.Details["partial"] != true {
		t.Fatalf("expected partial applied error on lease limit, got %v", err)
	}
	if !strings.Contains(rpcErr.RecoveryHint, "set_text") {
		t.Fatalf("expected long-text recovery hint recommending set_text, got %q", rpcErr.RecoveryHint)
	}
	if longProgress.injected == 0 || longProgress.confirmed == nil || *longProgress.confirmed != longProgress.injected || visibleAtRelease != longProgress.injected {
		t.Fatalf("partial slow-consumer text did not drain before release: injected=%d confirmed=%v visibleAtRelease=%d",
			longProgress.injected, longProgress.confirmed, visibleAtRelease)
	}
}

func TestWindowsTextDivergenceStopsAtLastMatchingPrefix(t *testing.T) {
	want := []rune("abcdefgh测一测二测三测四" + strings.Repeat("ijklmnop", 3))
	visible := ""
	batches := 0
	var progress textInputProgress
	err := typeDesktopTextWithSender(want, time.Now().Add(3*time.Second), &progress, func() error { return nil },
		func() (string, bool) { return visible, true },
		func(units []uint16) (int, error) {
			batches++
			if batches == 1 {
				visible += string(utf16.Decode(units))
			} else {
				visible += "hgfedcba"
			}
			return len(units), nil
		})
	var rpcErr *protocol.RPCError
	if !errors.As(err, &rpcErr) || rpcErr.Code != protocol.ErrOutcomeUnknown || rpcErr.Details["text_runes_last_matching"] != 8 ||
		batches != 2 || progress.injected != 16 || progress.confirmed != nil {
		t.Fatalf("typing continued or reported a guessed count after divergence: batches=%d progress=%+v err=%v", batches, progress, err)
	}
	var blocked textInputProgress
	err = typeDesktopTextWithSender(want, time.Now().Add(3*time.Second), &blocked, func() error { return nil }, nil,
		func([]uint16) (int, error) { t.Fatal("unreadable long text reached SendInput"); return 0, nil })
	if !errors.As(err, &rpcErr) || rpcErr.Code != protocol.ErrCapabilityUnavailable || rpcErr.SideEffectState != protocol.SideEffectNone {
		t.Fatalf("expected a rejection before injecting unreadable long text: %v", err)
	}
}

func TestWindowsReadbackDuringSurrogatePair(t *testing.T) {
	for _, persistent := range []bool{false, true} {
		var progress textInputProgress
		var visible string
		reads, batches := 0, 0
		err := typeDesktopTextWithSender([]rune("行🙂abc"), time.Now().Add(2*time.Second), &progress, func() error { return nil },
			func() (string, bool) {
				if batches == 1 {
					reads++
					if persistent || reads == 1 {
						return "行\uFFFD", true
					}
				}
				return visible, true
			},
			func(units []uint16) (int, error) {
				batches++
				visible += string(utf16.Decode(units))
				return len(units), nil
			})
		if persistent {
			if err == nil || batches != 1 || progress.injected != 2 {
				t.Fatalf("continued on malformed text: %d batches, %+v, %v", batches, progress, err)
			}
		} else if err != nil || reads < 2 || visible != "行🙂abc" || progress.confirmed == nil || *progress.confirmed != 5 {
			t.Fatalf("partial pair readback: %d reads, %q, %+v, %v", reads, visible, progress, err)
		}
	}
}

func TestWindowsMixedTextSeparatesGroupsAndNormalizesNewlines(t *testing.T) {
	var visible string
	var batches []string
	var progress textInputProgress
	err := typeDesktopTextWithSender([]rune("第2轮🙂abc\r\n下一行\r结束"), time.Now().Add(2*time.Second), &progress, func() error { return nil },
		func() (string, bool) { return visible, true },
		func(units []uint16) (int, error) {
			batch := string(utf16.Decode(units))
			visible += batch
			batches = append(batches, batch)
			return len(units), nil
		})
	if want := []string{"第", "2", "轮🙂", "abc", "\n", "下一行", "\n", "结束"}; !slices.Equal(batches, want) ||
		err != nil || progress.verification != protocol.GUITextSettled {
		t.Fatalf("mixed input groups or readback were wrong: %q, %+v, %v", batches, progress, err)
	}
}

func TestWindowsNewlineWithoutReadbackStopsBeforeNextLine(t *testing.T) {
	var progress textInputProgress
	var visible string
	var batches []string
	started := time.Now()
	err := typeDesktopTextWithSender([]rune("先写1行\r\n后写2行"), started.Add(3*time.Second), &progress, func() error { return nil },
		func() (string, bool) { return visible, true },
		func(units []uint16) (int, error) {
			batch := string(utf16.Decode(units))
			batches = append(batches, batch)
			if batch != "\n" {
				visible += batch
			}
			return len(units), nil
		})
	var rpcErr *protocol.RPCError
	if !errors.As(err, &rpcErr) || rpcErr.Code != protocol.ErrOutcomeUnknown ||
		rpcErr.Details["newline_after_runes"] != 4 || rpcErr.Details["text_runes_last_matching"] != 4 ||
		!slices.Equal(batches, []string{"先写", "1", "行", "\n"}) ||
		progress.injected != 5 || progress.confirmed == nil || *progress.confirmed != 4 ||
		time.Since(started) > 2*time.Second {
		t.Fatalf("newline handling continued or waited for the lease: %v, %q, %+v", err, batches, progress)
	}
}

func TestWindowsTextEnterUsesVirtualKey(t *testing.T) {
	down, up := textKeyInputs('\n', true)
	press := *(*keybdInput)(unsafe.Pointer(&down.Data[0]))
	release := *(*keybdInput)(unsafe.Pointer(&up.Data[0]))
	if press.WVk != 0x0d || press.WScan == 0 || press.DwFlags != 0 ||
		release.WVk != press.WVk || release.WScan != press.WScan || release.DwFlags != keyEventKeyUp {
		t.Fatalf("expected Enter press and release, got %+v and %+v", press, release)
	}
	down, _ = textKeyInputs('\n', false)
	press = *(*keybdInput)(unsafe.Pointer(&down.Data[0]))
	if press.WVk != 0 || press.WScan != '\r' || press.DwFlags != keyEventUnicode {
		t.Fatalf("expected a Unicode carriage return for classic Edit, got %+v", press)
	}
}

func TestWindowsMultilineTargetRequiresWritableMultilineStyle(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	class, empty := windows.StringToUTF16Ptr("Edit"), windows.StringToUTF16Ptr("")
	const multiline, wantReturn, readOnly, wmChar = 0x4, 0x1000, 0x800, 0x0102
	b := &windowsBackend{}
	x, y := 20, 20
	params := protocol.GUIActParams{Action: "type", Text: "one\ntwo", X: &x, Y: &y}
	for _, test := range []struct {
		style   uintptr
		allowed bool
	}{
		{0, false},
		{multiline | readOnly, false},
		{multiline | wantReturn, true},
	} {
		hwnd, _, err := procCreateWindowExW.Call(0, uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(empty)),
			wsPopup|test.style, 0, 0, 80, 40, 0, 0, 0, 0)
		if hwnd == 0 {
			t.Skipf("the Windows session cannot create an edit control: %v", err)
		}
		defer procDestroyWindow.Call(hwnd)
		editor, err := b.multilineTypeTarget(&StoredSnapshot{Captured: &CapturedSnapshot{WindowHandle: hwnd}}, x, y, params)
		if test.allowed {
			if err != nil || editor != hwnd {
				t.Fatalf("the writable multiline control was rejected: %v", err)
			}
			for _, r := range "甲\r" {
				procSendMessageW.Call(hwnd, wmChar, uintptr(r), 1)
			}
			if value, ok := readNativeEditText(hwnd, make([]uint16, 16)); !ok || normalizeControlText(value) != "甲\n" {
				t.Fatalf("native Edit readback did not preserve the trailing line break: %q", value)
			}
		} else {
			var rpcErr *protocol.RPCError
			if !errors.As(err, &rpcErr) || rpcErr.Code != protocol.ErrCapabilityUnavailable || rpcErr.SideEffectState != protocol.SideEffectNone {
				t.Fatalf("the unverified control was not rejected before input: %v", err)
			}
		}
	}
}

func TestWindowsActivationFailureClassification(t *testing.T) {
	// Zero input sent and foreground unchanged -> E_CAPABILITY_UNAVAILABLE with SideEffectNone.
	rpcErr := classifyActivationFailure(controlUnavailable("the verified taskbar button is no longer clickable"), false, false, true)
	if rpcErr.Code != protocol.ErrCapabilityUnavailable || rpcErr.SideEffectState != protocol.SideEffectNone {
		t.Fatalf("expected E_CAPABILITY_UNAVAILABLE (none), got %v", rpcErr)
	}
	// Human yield before any input -> E_STALE_GUI_REF with SideEffectNone.
	yieldErr := protocol.StaleGUIRefError("physical input interrupted", map[string]any{"human_yielded": true})
	rpcErr = classifyActivationFailure(yieldErr, false, false, true)
	if rpcErr.Code != protocol.ErrStaleGUIRef || rpcErr.SideEffectState != protocol.SideEffectNone || rpcErr.Details["human_yielded"] != true {
		t.Fatalf("expected E_STALE_GUI_REF (none, human_yielded), got %v", rpcErr)
	}
	// Taskbar click was actually sent -> E_OUTCOME_UNKNOWN with SideEffectUnknown.
	rpcErr = classifyActivationFailure(errForegroundTimeout, false, true, true)
	if rpcErr.Code != protocol.ErrOutcomeUnknown || rpcErr.SideEffectState != protocol.SideEffectUnknown || rpcErr.Details["taskbar_click_attempted"] != true {
		t.Fatalf("expected E_OUTCOME_UNKNOWN (unknown) after taskbar click, got %v", rpcErr)
	}
	// Foreground changed unexpectedly even without taskbar click -> E_OUTCOME_UNKNOWN.
	rpcErr = classifyActivationFailure(errForegroundTimeout, true, false, false)
	if rpcErr.Code != protocol.ErrOutcomeUnknown || rpcErr.SideEffectState != protocol.SideEffectUnknown {
		t.Fatalf("expected E_OUTCOME_UNKNOWN (unknown) when foreground changed, got %v", rpcErr)
	}
}

func TestWindowsForegroundProtectionAndTextProgress(t *testing.T) {
	if foregroundSwitchBlock(notificationBusy, true, false, 0) == "" ||
		foregroundSwitchBlock(notificationBusy, true, false, 24*time.Hour) != "" ||
		foregroundSwitchBlock(notificationPresenting, true, false, 24*time.Hour) == "" ||
		foregroundSwitchBlock(0, false, true, 24*time.Hour) == "" {
		t.Fatal("fullscreen inactivity must only override the ordinary fullscreen guard")
	}
	if n := completedTextRunes([]uint16{'A', 0xd83d, 0xde42, 0x4f60, 0xd83d}); n != 3 {
		t.Fatalf("reported %d complete runes", n)
	}
	// Probe the optional OS API without reading titles or issuing media commands.
	_ = foregroundVideoPlaying()
}

func TestWindowsTextReadbackReportsOnlyVerifiedPrefix(t *testing.T) {
	for _, test := range []struct {
		before, after, want string
		count               int
		ok                  bool
	}{
		{"", "123", "12345", 3, true},
		{"prefix tail", "prefix 🙂中tail", "🙂中文字", 2, true},
		{"prefix a tail", "prefix aba tail", "abc", 2, true},
		{"tail", "12Xtail", "12345", 0, false},
		{"existing", "existing", "existing", 0, false},
		{"", "", "12345", 0, true},
	} {
		count, ok := confirmedTextPrefix([]rune(test.before), []rune(test.after), []rune(test.want))
		if ok != test.ok || (ok && count != test.count) {
			t.Errorf("matched progress = %d/%v, want %d/%v for %+v", count, ok, test.count, test.ok, test)
		}
	}
}

func TestWindowsTextReadbackWaitsForLateCompletion(t *testing.T) {
	for _, size := range []int{300, 1000} {
		full := strings.Repeat("7", size)
		started := time.Now()
		confirmed, verification := confirmTypedText(func() (string, bool) {
			if time.Since(started) < 425*time.Millisecond {
				return full[:size/2], true
			}
			return full, true
		}, "", []rune(full), 1100*time.Millisecond, 75*time.Millisecond)
		if verification != protocol.GUITextSettled || confirmed == nil || *confirmed != size {
			t.Fatalf("late input of %d characters was not confirmed: %v %v", size, confirmed, verification)
		}
	}
	confirmed, verification := confirmTypedText(func() (string, bool) {
		return "123", true
	}, "", []rune("12345"), 90*time.Millisecond, 25*time.Millisecond)
	if verification != protocol.GUITextPending || confirmed == nil || *confirmed != 3 {
		t.Fatalf("an incomplete observation was announced as settled: %v %v", confirmed, verification)
	}
}

func TestWindowsPointWaitsForDelayedStacking(t *testing.T) {
	covering := protocol.StaleGUIRefError("occluded", map[string]any{"occluding_window": "test window"})
	attempts := 0
	hit, err := waitForVisiblePoint(func() (uintptr, error) {
		attempts++
		if attempts < 3 {
			return 0, covering
		}
		return 71, nil
	}, func() error { return nil }, 200*time.Millisecond)
	if err != nil || hit != 71 || attempts != 3 {
		t.Fatalf("the point was not rechecked after stacking changed: %x, %v (%d attempts)", hit, err, attempts)
	}
	interrupted := errors.New("human input")
	attempts = 0
	_, err = waitForVisiblePoint(func() (uintptr, error) {
		attempts++
		return 0, covering
	}, func() error {
		if attempts > 0 {
			return interrupted
		}
		return nil
	}, 200*time.Millisecond)
	if !errors.Is(err, interrupted) || attempts != 1 {
		t.Fatalf("the retry ignored a lease interruption: %v (%d attempts)", err, attempts)
	}
}

func TestWindowsTaskbarMatchesOnlyUnambiguousWindows(t *testing.T) {
	appID := "Microsoft.WindowsNotepad_8wekyb3d8bbwe!App"
	title := "notes.txt - Notepad"
	if !taskbarButtonMatches("Notepad, 1 running window", "Appid: "+appID, title, appID, true, true) ||
		!taskbarButtonMatches(title+" - 1 running window", "", title, "", true, true) ||
		!taskbarButtonMatches(title+" - 1 个运行窗口", "", title, "", true, true) ||
		!taskbarButtonMatches(title+" - 1 个运行窗口 已固定", "", title, "", true, true) ||
		!taskbarButtonMatches(title+" - 1 个正在运行的窗口 已固定", "", title, "", true, true) {
		t.Fatal("a unique app ID or title did not identify its taskbar button")
	}
	// Unpackaged Win32 full executable path and Known Folder GUID AutomationId matching.
	resolve := func(guid string) (string, bool) {
		if strings.EqualFold(guid, "{6D809377-6AF0-444B-8957-A3773F02200E}") {
			return `C:\Program Files`, true
		}
		return "", false
	}
	if !taskbarButtonMatchesWithResolver(
		"r8cover.exe - 1 个运行窗口",
		`Appid: C:\Users\tester\Temp\r8cover.exe`,
		"InfiniRemoteR8Cover",
		`c:\users\tester\temp\r8cover.exe`,
		true, true, resolve,
	) {
		t.Fatal("unpackaged Win32 full-path AutomationId did not match")
	}
	if !taskbarButtonMatchesWithResolver(
		"TightVNC Viewer - 1 个运行窗口 已固定",
		`Appid: {6D809377-6AF0-444B-8957-A3773F02200E}\TightVNC\tvnviewer.exe`,
		"hyp@host - TightVNC Viewer",
		`C:\Program Files\TightVNC\tvnviewer.exe`,
		true, true, resolve,
	) {
		t.Fatal("Known Folder GUID AutomationId did not match process executable path")
	}
	// Verify real OS Known Folder resolution and current process image path lookup.
	if pf, ok := resolveKnownFolderPath("{6D809377-6AF0-444B-8957-A3773F02200E}"); !ok || pf == "" {
		t.Fatalf("resolveKnownFolderPath(ProgramFilesX64) failed: %q %v", pf, ok)
	}
	if img := processImagePath(windows.CurrentProcess()); !strings.HasSuffix(strings.ToLower(img), ".exe") {
		t.Fatalf("processImagePath(CurrentProcess) = %q, expected .exe path", img)
	}

	if taskbarButtonMatches("Notepad, 2 running windows", "Appid: "+appID, title, appID, true, false) ||
		taskbarButtonMatches("Notepad, 2 running windows", "Appid: "+appID, title, appID, true, true) ||
		taskbarButtonMatches("Notepad - 2 running windows, pinned", "Appid: "+appID, title, appID, true, true) ||
		taskbarButtonMatches("r8cover.exe - 2 个运行窗口", `Appid: C:\Temp\r8cover.exe`, "InfiniRemoteR8Cover", `C:\Temp\r8cover.exe`, true, true) ||
		taskbarButtonMatchesWithResolver("TightVNC Viewer - 2 个运行窗口 已固定", `Appid: {6D809377-6AF0-444B-8957-A3773F02200E}\TightVNC\tvnviewer.exe`, "TightVNC Viewer", `C:\Program Files\TightVNC\tvnviewer.exe`, true, true, resolve) ||
		taskbarButtonMatches("记事本 - 2 个正在运行的窗口", "Appid: "+appID, title, appID, true, true) ||
		taskbarButtonMatchesWithResolver("r8cover.exe - 1 个运行窗口", `Appid: C:\Temp\r8cover.exe`, "InfiniRemoteR8Cover", `C:\Temp\r8cover.exe`, true, false, resolve) ||
		taskbarButtonMatches("unrelated "+title, "", title, "", true, true) ||
		taskbarButtonMatches(title, "", title, "", false, true) {
		t.Fatal("an ambiguous or unrelated taskbar button was accepted")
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

func TestWindowsLeaseRestoresForegroundAndStacking(t *testing.T) {
	backend := NewPlatformBackend().(*windowsBackend)
	if avail, reason := backend.Available(); !avail {
		t.Skipf("interactive desktop unavailable: %s", reason)
	}
	previous, _, _ := procGetForegroundWindow.Call()
	if previous == 0 || desktopOverlayObscuresForeground(previous) || foregroundVideoPlaying() {
		t.Skip("the foreground cannot be interrupted for the test")
	}
	t.Cleanup(backend.Close)
	if err := backend.WaitForIdle(func() error { return nil }); err != nil {
		t.Skipf("desktop is in use: %v", err)
	}
	if err := backend.StartUsage(nil); err != nil {
		t.Fatal(err)
	}
	type testWindows struct {
		hwnd [3]uintptr
		tid  uint32
		edit uintptr
	}
	started := make(chan testWindows, 1)
	done := make(chan struct{})
	focused := make(chan struct{}, 1)
	shortcutFocus := make(chan bool, 1)
	const wmFocusTestEdit = 0x8070
	const targetTitle = "Infini Remote focus target"
	go func() {
		defer close(done)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		fixture := testWindows{tid: windows.GetCurrentThreadId()}
		for i := range fixture.hwnd {
			label := windows.StringToUTF16Ptr("Infini Remote focus test")
			class := windows.StringToUTF16Ptr("Static")
			style := uintptr(wsExToolWindow)
			x, y, width, height := 40+i*30, 80+i*30, 150, 65
			if i == 0 {
				style = 0x00040000 // WS_EX_APPWINDOW
				label = windows.StringToUTF16Ptr(targetTitle)
			} else if i == 2 {
				x, y, width, height = 30, 70, 240, 130
			}
			hwnd, _, _ := procCreateWindowExW.Call(style, uintptr(unsafe.Pointer(class)),
				uintptr(unsafe.Pointer(label)), wsPopup, uintptr(x), uintptr(y), uintptr(width), uintptr(height), 0, 0, 0, 0)
			if hwnd == 0 {
				started <- testWindows{}
				return
			}
			fixture.hwnd[i] = hwnd
			defer procDestroyWindow.Call(hwnd)
			procShowWindow.Call(hwnd, swShowNoActivate)
		}
		editClass := windows.StringToUTF16Ptr("Edit")
		empty := windows.StringToUTF16Ptr("")
		// The fixture keeps earlier chunks. Without ES_AUTOVSCROLL a wrapped
		// line or Enter can exceed its height and Edit rejects further input.
		const (
			wsChild, wsVisible           = 0x40000000, 0x10000000
			esMultiline, esWantReturn    = 0x0004, 0x1000
			esAutoHScroll, esAutoVScroll = 0x0080, 0x0040
			editStyle                    = wsChild | wsVisible | esMultiline | esWantReturn | esAutoHScroll | esAutoVScroll
		)
		fixture.edit, _, _ = procCreateWindowExW.Call(0, uintptr(unsafe.Pointer(editClass)), uintptr(unsafe.Pointer(empty)),
			editStyle, 5, 5, 120, 26, fixture.hwnd[0], 0, 0, 0)
		started <- fixture
		var msg winMsg
		for {
			value, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
			if int32(value) <= 0 {
				return
			}
			if msg.Hwnd == 0 && msg.Message == wmFocusTestEdit {
				user32DLL.NewProc("SetFocus").Call(fixture.edit)
				focused <- struct{}{}
				continue
			}
			if msg.Hwnd == fixture.edit && msg.Message == 0x0100 && msg.WParam == 'W' { // WM_KEYDOWN
				time.AfterFunc(90*time.Millisecond, func() {
					foreground, _, _ := procGetForegroundWindow.Call()
					shortcutFocus <- rootWindow(foreground) == fixture.hwnd[0]
				})
			}
			procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
			procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
		}
	}()
	fixture := <-started
	if fixture.tid == 0 {
		t.Fatal("the owned test windows could not be created")
	}
	target, front := fixture.hwnd[0], fixture.hwnd[2]
	currentForeground := func() uintptr {
		hwnd, _, _ := procGetForegroundWindow.Call()
		return rootWindow(hwnd)
	}
	monitor := backend.monitor
	quiet := func() error {
		if !monitor.check() || monitor.state.physicalIdle() < humanInputCooldown {
			return desktopBusy()
		}
		return nil
	}
	defer func() {
		fg := currentForeground()
		if slices.Contains(fixture.hwnd[:], fg) && fg != rootWindow(previous) {
			if lastInput, ok := desktopLastInput(); ok && desktopIdleSince(lastInput) >= humanInputCooldown {
				_, _ = requestForegroundWindow(previous, fg, func() error { return nil })
			}
		}
		procPostThreadMessageW.Call(uintptr(fixture.tid), wmQuit, 0, 0)
		<-done
	}()
	if _, err := requestForegroundWindow(front, previous, quiet); err != nil {
		t.Skipf("test could not select its own foreground: %v", err)
	}
	if err := waitForActivation(func() bool { return currentForeground() == front }, quiet, 500*time.Millisecond); err != nil {
		t.Skipf("Windows did not grant focus to the test fixture: %v", err)
	}
	originalPrevious := previousApplicationWindow(target)
	if originalPrevious != fixture.hwnd[1] {
		t.Fatalf("unexpected original z-order: %x", originalPrevious)
	}
	if !windowCoveredByForeground(target, front) {
		t.Fatal("the fixture should be completely covered by its foreground window")
	}
	if fixture.edit == 0 {
		t.Fatal("the test edit control could not be created")
	}
	startTyping := func() (*desktopLease, func() error) {
		t.Helper()
		if err := backend.WaitForIdle(func() error { return nil }); err != nil {
			t.Skipf("desktop is in use: %v", err)
		}
		monitor = backend.monitor
		if err := backend.StartLeaseMonitor(func(string) {}, time.Now().Add(3*time.Second)); err != nil {
			t.Fatal(err)
		}
		lease, guard := backend.inputLeaseGuard(func() error { return nil })
		if activated, err := backend.activateDesktopTarget(target, lease, guard); err != nil || !activated {
			t.Fatalf("could not activate the target window: activated=%v err=%v", activated, err)
		}
		procPostThreadMessageW.Call(uintptr(fixture.tid), wmFocusTestEdit, 0, 0)
		select {
		case <-focused:
		case <-time.After(time.Second):
			t.Fatal("the test edit control did not get a focus request")
		}
		return lease, func() error {
			if err := guard(); err != nil {
				return err
			}
			return backend.validateForeground(target)
		}
	}
	var releaseReason string
	release := func() { releaseReason, _ = backend.StopLeaseMonitor() }
	verifyRestored := func() {
		t.Helper()
		if releaseReason != "" {
			if releaseReason == "input_monitor_unverified" {
				t.Fatal("the input monitor desynchronized after typing")
			}
			t.Skipf("the user took back the desktop during the test: %s", releaseReason)
		}
		if err := waitForActivation(func() bool {
			return currentForeground() == front && previousApplicationWindow(target) == originalPrevious
		}, func() error { return nil }, 500*time.Millisecond); err != nil {
			t.Fatalf("the desktop lease did not restore focus and z-order: %v", err)
		}
	}
	var text string
	for _, chunk := range []string{strings.Repeat("1234567890", 30), strings.Repeat("1234567890", 100), "第2轮测试xyz，\r\n下一行🙂abc"} {
		lease, guard := startTyping()
		full := textInputProgress{release: release}
		err := typeDesktopText(target, chunk, lease.expires, &full, guard)
		if releaseReason != "" && releaseReason != "input_monitor_unverified" {
			t.Skipf("the user took back the desktop during the test: %s", releaseReason)
		}
		normalized := normalizeControlText(chunk)
		runes := []rune(normalized)
		var leaseErr *protocol.RPCError
		cutByLease := len(runes) == 1000 && full.injected > 0 && full.injected < len(runes) && errors.As(err, &leaseErr) &&
			leaseErr.Code == protocol.ErrStaleGUIRef && strings.Contains(leaseErr.Message, errTextLeaseLimit.Error())
		wantCount := len(runes)
		if cutByLease {
			wantCount = full.injected
		}
		if (!cutByLease && err != nil) || full.injected != wantCount || full.confirmed == nil || *full.confirmed != wantCount ||
			full.verification != protocol.GUITextSettled {
			actual, _ := getControlTextBounded(fixture.edit, maxObservedControlValue)
			suffix := []rune(actual)
			t.Logf("native edit suffix: %q", string(suffix[max(0, len(suffix)-30):]))
			t.Fatalf("text of length %d was not verified: injected=%d confirmed=%v verification=%s err=%v",
				len(runes), full.injected, full.confirmed, full.verification, err)
		}
		text += string(runes[:wantCount])
		verifyRestored()
	}
	lease, guard := startTyping()
	part := textInputProgress{release: release}
	calls := 0
	err := typeDesktopText(target, "abcdefghijklmnopqrst", lease.expires, &part, func() error {
		calls++
		if calls > 1 {
			// Simulate takeover after the first batch lands. SendInput only
			// queues the messages. Releasing focus immediately on a slow
			// desktop can otherwise deliver the tail to the front window.
			if err := waitForActivation(func() bool {
				value, _ := getControlTextBounded(fixture.edit, maxObservedControlValue)
				return normalizeControlText(value) == text+"abcdefgh"
			}, guard, 500*time.Millisecond); err != nil {
				return err
			}
			return desktopBusy()
		}
		return guard()
	})
	value, _ := getControlTextBounded(fixture.edit, maxObservedControlValue)
	value = normalizeControlText(value)
	if err == nil || part.injected != 8 || part.confirmed == nil || *part.confirmed != 8 || value != text+"abcdefgh" {
		confirmed := -1
		if part.confirmed != nil {
			confirmed = *part.confirmed
		}
		suffix := []rune(value)
		t.Fatalf("partial progress and the edit value differ: injected=%d confirmed=%d length=%d want=%d suffix=%q err=%v", part.injected, confirmed, len(value), len(text)+8, string(suffix[max(0, len(suffix)-35):]), err)
	}
	verifyRestored()
	fresh, err := backend.Observe(protocol.GUIObserveParams{WindowTitle: targetTitle, IncludeControls: true})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(fresh.Controls, func(control StoredControl) bool {
		return control.Handle == fixture.edit && normalizeControlText(control.Public.Value) == value && !control.Public.ValueTruncated
	}) {
		t.Fatal("a fresh observation did not expose the complete edit value for recovery")
	}
	t.Run("shortcut is processed before restoring focus", func(t *testing.T) {
		_, guard := startTyping()
		if err := backend.ActCoordinate(&StoredSnapshot{Captured: fresh}, 0, 0, protocol.GUIActParams{Action: "key", Keys: "Ctrl+W"}, &textInputProgress{}, guard); err != nil {
			t.Fatal(err)
		}
		release()
		verifyRestored()
		select {
		case hadFocus := <-shortcutFocus:
			if !hadFocus {
				t.Fatal("the target lost focus before processing the shortcut")
			}
		case <-time.After(time.Second):
			t.Fatal("the target did not receive the shortcut")
		}
	})
	t.Run("taskbar fallback", func(t *testing.T) {
		if _, ok := findTaskbarButton(target); !ok {
			t.Skip("the interactive shell did not expose the fixture's taskbar button")
		}
		if err := backend.WaitForIdle(func() error { return nil }); err != nil {
			t.Skipf("desktop is in use: %v", err)
		}
		monitor = backend.monitor
		if err := backend.StartLeaseMonitor(func(string) {}, time.Now().Add(3*time.Second)); err != nil {
			t.Fatal(err)
		}
		backend.mu.Lock()
		taskbarLease := backend.hookState
		backend.mu.Unlock()
		taskbarLease.activated.Store(target)
		taskbarLease.previousWindow.Store(originalPrevious)
		t.Cleanup(func() { backend.StopLeaseMonitor() })
		clicked, err := backend.tryTaskbarActivate(target, front, taskbarLease, quiet)
		if err != nil || !clicked {
			t.Fatalf("the identified taskbar button could not be clicked: %v", err)
		}
		if err := waitForActivation(func() bool { return currentForeground() == target }, quiet, 350*time.Millisecond); err != nil {
			t.Fatalf("the verified taskbar button did not activate its window: %v", err)
		}
	})
	t.Run("restore minimized window", func(t *testing.T) {
		if accepted, _, _ := procShowWindowAsync.Call(target, 7); accepted == 0 { // SW_SHOWMINNOACTIVE
			t.Fatal("Windows did not minimize the owned test window")
		}
		if err := waitForActivation(func() bool { return isWindowMinimized(target) }, func() error { return nil }, 350*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		captured, err := backend.Observe(protocol.GUIObserveParams{WindowTitle: targetTitle, IncludeControls: true})
		if err != nil || !captured.WindowMinimized || captured.WindowBounds != nil || len(captured.ImageBytes) != 0 {
			t.Fatalf("minimized observation should be metadata only: %+v %v", captured, err)
		}
		snapshot := &StoredSnapshot{Captured: captured}
		action := protocol.GUIActParams{Action: "restore"}
		if _, err := backend.ActControl(snapshot, nil, action, nil); err == nil || !isWindowMinimized(target) {
			t.Fatalf("the control restored without a lease: %v", err)
		}
		if err := backend.WaitForIdle(func() error { return nil }); err != nil {
			t.Skipf("desktop is in use: %v", err)
		}
		monitor = backend.monitor
		if err := backend.StartLeaseMonitor(func(string) {}, time.Now().Add(3*time.Second)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { backend.StopLeaseMonitor() })
		foreground := currentForeground()
		if mechanism, err := backend.ActControl(snapshot, nil, action, quiet); err != nil || mechanism != "window_api" {
			t.Fatalf("the minimized window could not be restored under the lease: %s %v", mechanism, err)
		}
		if reason, _ := backend.StopLeaseMonitor(); reason != "" {
			t.Skipf("desktop input interrupted the test: %s", reason)
		}
		if isWindowMinimized(target) || currentForeground() != foreground {
			t.Fatal("restoring the test window left the user foreground changed")
		}
	})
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
	var rpcErr *protocol.RPCError
	if _, err := backend.ActControl(snapshot, edit, protocol.GUIActParams{Action: "set_text", Text: "no lease"}, nil); !errors.As(err, &rpcErr) || rpcErr.Code != protocol.ErrStaleGUIRef {
		t.Fatalf("protected set_text ran without an active lease: %v", err)
	}
	mechanism, err := backend.ActControl(snapshot, edit, protocol.GUIActParams{Action: "set_text", ControlRef: edit.Public.Ref, Text: "中文 UIA"}, func() error { return nil })
	if err != nil || mechanism != "ui_automation" || getControlTextSafe(fixtureWindow.edit) != "中文 UIA" {
		t.Fatalf("UI Automation set and readback failed: %s, %v", mechanism, err)
	}
	labelBounds, _ := windowRect(fixtureWindow.label)
	label := &StoredControl{Handle: fixtureWindow.label, Public: protocol.GUIControl{Class: "Static", Name: "initial", Bounds: controlImageBounds(snapshot.Captured, labelBounds)}}
	_, err = backend.actControl(snapshot, label, protocol.GUIActParams{Action: "set_text", Text: "wrong target"}, func() error { return nil })
	if !errors.As(err, &rpcErr) || rpcErr.Code != protocol.ErrCapabilityUnavailable || getControlTextSafe(fixtureWindow.label) != "initial" {
		t.Fatalf("unsupported control accepted a text write: %v", err)
	}
	desktopSnapshot := &StoredSnapshot{Captured: &CapturedSnapshot{ForegroundWindow: fixtureWindow.window}}
	if err := backend.ValidateInput(desktopSnapshot, 0, 0, protocol.GUIActParams{Action: "key", Keys: "Ctrl+S"}); !errors.As(err, &rpcErr) || rpcErr.Code != protocol.ErrStaleGUIRef {
		t.Fatalf("key action for a background window was not rejected: %v", err)
	}
}
