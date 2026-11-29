//go:build windows

package gui

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/infini-remote/infini-remote/pkg/protocol"
	"golang.org/x/sys/windows"
)

var (
	procPeekMessageW     = user32DLL.NewProc("PeekMessageW")
	procGetAsyncKeyState = user32DLL.NewProc("GetAsyncKeyState")
)

var desktopInputMarker = uintptr(0x494e4649 ^ windows.GetCurrentProcessId())

func isWorkerInput(flags, injectedFlag uint32, extra uintptr) bool {
	return flags&injectedFlag != 0 && extra == desktopInputMarker
}

func desktopInputHeld() bool {
	for _, key := range [...]uintptr{1, 2, 4, 5, 6, 0x10, 0x11, 0x12, 0x5b, 0x5c} {
		if state, _, _ := procGetAsyncKeyState.Call(key); state&0x8000 != 0 {
			return true
		}
	}
	return false
}

type desktopLease struct {
	input              *desktopInputMonitor
	expires            time.Time
	onYield            func(string)
	yieldReason        atomic.Pointer[string]
	activated          atomic.Uintptr
	previousWindow     atomic.Uintptr
	pointerUsed        atomic.Bool
	focusRestoreFailed atomic.Bool
	control            atomic.Pointer[desktopControlBaseline]
	initialWindow      uintptr
	initialPointer     winPoint
	pointerKnown       bool
	initialInput       uint32
}

type desktopControlBaseline struct {
	target          uintptr
	previousWindow  uintptr
	existingRelated map[uintptr]struct{}
}

func (l *desktopLease) checkControlTarget(target uintptr) error {
	if baseline := l.control.Load(); baseline != nil && !windowRelatedTo(target, baseline.target) {
		return protocol.StaleGUIRefError("release the current desktop lease before using another application", nil)
	}
	return nil
}

func (l *desktopLease) yield(reason string) {
	if l.yieldReason.CompareAndSwap(nil, &reason) {
		go l.onYield(reason)
	}
}

const (
	workerInputTickSkew        = 36   // milliseconds; covers 2 Windows 15.625ms timer ticks plus rounding
	uiaFocusUnlockVK    uint32 = 0xB9 // unassigned VK injected by UIAutomationCore during background pattern calls
)

type desktopInputState struct {
	initialized  atomic.Bool
	lastSeen     atomic.Uint32
	lastPhysical atomic.Uint32
	lastWorker   atomic.Uint32
	hasWorker    atomic.Bool
}

func desktopLastInput() (uint32, bool) {
	input := struct{ size, tick uint32 }{size: 8}
	ok, _, _ := procGetLastInputInfo.Call(uintptr(unsafe.Pointer(&input)))
	return input.tick, ok != 0
}

func desktopIdleSince(tick uint32) time.Duration {
	now, _, _ := procGetTickCount.Call()
	return time.Duration(uint32(now)-tick) * time.Millisecond
}

// GetLastInputInfo and hook records use the same wrapping Windows tick counter.
func inputAfter(value, previous uint32) bool { return int32(value-previous) > 0 }

func recordLatestInput(dst *atomic.Uint32, tick uint32) {
	for last := dst.Load(); inputAfter(tick, last); last = dst.Load() {
		if dst.CompareAndSwap(last, tick) {
			break
		}
	}
}

func (s *desktopInputState) withinWorkerSkew(systemTick uint32) bool {
	if !s.hasWorker.Load() {
		return false
	}
	worker := s.lastWorker.Load()
	if inputAfter(s.lastPhysical.Load(), worker) {
		return false
	}
	skew := int32(systemTick - worker)
	return skew >= 0 && skew <= workerInputTickSkew
}

func (s *desktopInputState) physicalIdle() time.Duration {
	system, ok := desktopLastInput()
	if !ok {
		return 0
	}
	if !s.initialized.Load() {
		return desktopIdleSince(system)
	}
	if inputAfter(system, s.lastSeen.Load()) {
		if s.withinWorkerSkew(system) {
			recordLatestInput(&s.lastSeen, system)
			return desktopIdleSince(s.lastPhysical.Load())
		}
		return desktopIdleSince(system)
	}
	return desktopIdleSince(s.lastPhysical.Load())
}

type desktopInputMonitor struct {
	tid     uint32
	stopped chan struct{}
	state   *desktopInputState
	lease   atomic.Pointer[desktopLease]

	controlMu          sync.Mutex
	controlInFlight    bool
	controlSettling    bool
	controlStartTick   uint32
	controlSettleJumps int
	controlAnchorTick  uint32
	hasControlAnchor   bool
}

func (m *desktopInputMonitor) observe(tick uint32, injected bool, reason string) {
	recordLatestInput(&m.state.lastSeen, tick)
	if injected {
		recordLatestInput(&m.state.lastWorker, tick)
		m.state.hasWorker.Store(true)
		return
	}
	recordLatestInput(&m.state.lastPhysical, tick)
	if lease := m.lease.Load(); lease != nil {
		lease.yield(reason)
	}
}

func (m *desktopInputMonitor) beginControlAction() {
	now, _, _ := procGetTickCount.Call()
	m.controlMu.Lock()
	m.controlInFlight = true
	m.controlSettling = false
	m.controlStartTick = uint32(now)
	m.controlSettleJumps = 0
	m.hasControlAnchor = false
	m.controlMu.Unlock()
}

func (m *desktopInputMonitor) enterControlSettle() {
	now, _, _ := procGetTickCount.Call()
	m.controlMu.Lock()
	m.controlInFlight = false
	m.controlSettling = true
	m.controlAnchorTick = uint32(now)
	m.hasControlAnchor = true
	m.controlMu.Unlock()
}

func (m *desktopInputMonitor) endControlAction() {
	now, _, _ := procGetTickCount.Call()
	m.controlMu.Lock()
	m.controlInFlight = false
	m.controlSettling = false
	m.controlAnchorTick = uint32(now)
	m.hasControlAnchor = true
	m.controlMu.Unlock()
}

func observedInputTick(tick uint32, worker bool) uint32 {
	if worker {
		// The hook timestamp can precede delivery across a Windows clock tick.
		now, _, _ := procGetTickCount.Call()
		if inputAfter(uint32(now), tick) {
			return uint32(now)
		}
	}
	return tick
}

func (m *desktopInputMonitor) check() bool {
	// Windows may update the session timestamp while the input hook callback is
	// still pending on its own thread. Wait briefly without issuing any input.
	deadline := time.Now().Add(30 * time.Millisecond)
	for {
		select {
		case <-m.stopped:
			return false
		default:
		}
		tick, ok := desktopLastInput()
		if m.confirms(tick, ok) {
			return true
		}
		if !ok || !time.Now().Before(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if lease := m.lease.Load(); lease != nil {
		lease.yield("input_monitor_unverified")
	}
	return false
}

func (m *desktopInputMonitor) confirms(systemTick uint32, readOK bool) bool {
	if !readOK {
		return false
	}
	if !inputAfter(systemTick, m.state.lastSeen.Load()) {
		return true
	}
	if m.state.withinWorkerSkew(systemTick) {
		recordLatestInput(&m.state.lastSeen, systemTick)
		return true
	}
	if m.confirmsControlTick(systemTick) {
		recordLatestInput(&m.state.lastSeen, systemTick)
		return true
	}
	return false
}

func (m *desktopInputMonitor) confirmsControlTick(systemTick uint32) bool {
	m.controlMu.Lock()
	defer m.controlMu.Unlock()
	if !m.controlInFlight && !m.controlSettling && !m.hasControlAnchor {
		return false
	}
	if lease := m.lease.Load(); lease != nil && lease.initialInput != m.state.lastPhysical.Load() {
		return false
	}
	if m.controlInFlight {
		if int32(systemTick-m.controlStartTick) >= -workerInputTickSkew {
			m.controlAnchorTick = systemTick
			m.hasControlAnchor = true
			return true
		}
		return false
	}
	if m.hasControlAnchor {
		skew := int32(systemTick - m.controlAnchorTick)
		if skew >= 0 && skew <= workerInputTickSkew {
			return true
		}
	}
	if m.controlSettling {
		const maxControlSettleJumps = 2
		if m.controlSettleJumps < maxControlSettleJumps {
			m.controlSettleJumps++
			m.controlAnchorTick = systemTick
			m.hasControlAnchor = true
			return true
		}
	}
	return false
}

var monitorThreads sync.Map

var mouseLeaseHook = syscall.NewCallback(func(code int, wParam uintptr, lParam uintptr) uintptr {
	if monitor, ok := monitorThreads.Load(windows.GetCurrentThreadId()); ok && code == 0 && lParam != 0 {
		info := (*msllHookStruct)(*(*unsafe.Pointer)(unsafe.Pointer(&lParam)))
		reason := "physical_mouse_button_or_wheel"
		if wParam == 0x0200 { // WM_MOUSEMOVE
			reason = "physical_mouse_movement"
		}
		worker := isWorkerInput(info.Flags, llmhfInjected, info.DwExtraInfo)
		monitor.(*desktopInputMonitor).observe(observedInputTick(info.Time, worker), worker, reason)
	}
	result, _, _ := procCallNextHookEx.Call(0, uintptr(code), wParam, lParam)
	return result
})

func (m *desktopInputMonitor) isProtectedControlKey(vk, flags uint32, extra uintptr) bool {
	if vk != uiaFocusUnlockVK || flags&llkhfInjected == 0 || extra != 0 {
		return false
	}
	m.controlMu.Lock()
	active := m.controlInFlight || m.controlSettling
	m.controlMu.Unlock()
	return active
}

var keyboardLeaseHook = syscall.NewCallback(func(code int, wParam uintptr, lParam uintptr) uintptr {
	if monitor, ok := monitorThreads.Load(windows.GetCurrentThreadId()); ok && code == 0 && lParam != 0 {
		info := (*kbdllHookStruct)(*(*unsafe.Pointer)(unsafe.Pointer(&lParam)))
		m := monitor.(*desktopInputMonitor)
		worker := isWorkerInput(info.Flags, llkhfInjected, info.DwExtraInfo) ||
			m.isProtectedControlKey(info.VkCode, info.Flags, info.DwExtraInfo)
		m.observe(observedInputTick(info.Time, worker), worker, "physical_keyboard_input")
	}
	result, _, _ := procCallNextHookEx.Call(0, uintptr(code), wParam, lParam)
	return result
})

func (m *desktopInputMonitor) run(ready chan<- error) {
	defer close(m.stopped)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	m.tid = windows.GetCurrentThreadId()
	var msg winMsg
	procPeekMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0, 0)
	monitorThreads.Store(m.tid, m)
	defer monitorThreads.Delete(m.tid)

	mouse, _, err := procSetWindowsHookExW.Call(whMouseLL, mouseLeaseHook, 0, 0)
	if mouse == 0 {
		ready <- fmt.Errorf("install mouse hook: %w", err)
		return
	}
	defer procUnhookWindowsHookEx.Call(mouse)
	keyboard, _, err := procSetWindowsHookExW.Call(whKeyboardLL, keyboardLeaseHook, 0, 0)
	if keyboard == 0 {
		ready <- fmt.Errorf("install keyboard hook: %w", err)
		return
	}
	defer procUnhookWindowsHookEx.Call(keyboard)
	ready <- nil

	// This thread dispatches hooks only. Rendering and restoration run elsewhere.
	for {
		result, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(result) <= 0 {
			return
		}
	}
}

func desktopBusy() error {
	return protocol.NewError(protocol.ErrCapabilityUnavailable, true, protocol.SideEffectNone,
		"the desktop user is still active or Windows input could not be verified", "Wait for a quiet desktop and try again.", nil)
}

// startInputMonitor and stopInputMonitor run with monitorMu held.
func (b *windowsBackend) startInputMonitor() (*desktopInputMonitor, error) {
	if b.closed {
		return nil, fmt.Errorf("desktop worker is shutting down")
	}
	if b.monitor != nil {
		return b.monitor, nil
	}
	tick, ok := desktopLastInput()
	if !ok {
		return nil, desktopBusy()
	}
	if !b.inputState.initialized.Load() {
		b.inputState.lastSeen.Store(tick)
		b.inputState.lastPhysical.Store(tick)
		b.inputState.initialized.Store(true)
	} else if inputAfter(tick, b.inputState.lastSeen.Load()) {
		if b.inputState.withinWorkerSkew(tick) {
			recordLatestInput(&b.inputState.lastSeen, tick)
		} else {
			// While detached, input whose origin cannot be established is treated as user activity.
			b.inputState.lastSeen.Store(tick)
			b.inputState.lastPhysical.Store(tick)
		}
	}
	m := &desktopInputMonitor{stopped: make(chan struct{}), state: &b.inputState}
	ready := make(chan error, 1)
	go m.run(ready)
	if err := <-ready; err != nil {
		return nil, err
	}
	b.monitor = m
	return m, nil
}

func (b *windowsBackend) stopInputMonitor() {
	if m := b.monitor; m != nil {
		procPostThreadMessageW.Call(uintptr(m.tid), wmQuit, 0, 0)
		<-m.stopped
		b.monitor = nil
	}
}

func (b *windowsBackend) WaitForIdle(checkUse func() error) error {
	b.monitorMu.Lock()
	defer b.monitorMu.Unlock()
	m, err := b.startInputMonitor()
	if err != nil {
		return err
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if err := checkUse(); err != nil {
			b.stopInputMonitor()
			return err
		}
		if !m.check() {
			b.stopInputMonitor()
			return desktopBusy()
		}
		if desktopIdleSince(m.state.lastPhysical.Load()) >= humanInputCooldown && !desktopInputHeld() {
			return nil
		}
		if !time.Now().Before(deadline) {
			b.stopInputMonitor()
			return desktopBusy()
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func (b *windowsBackend) StartLeaseMonitor(onYield func(string), expires time.Time) error {
	b.monitorMu.Lock()
	defer b.monitorMu.Unlock()
	m := b.monitor
	if m == nil || !m.check() || desktopIdleSince(m.state.lastPhysical.Load()) < humanInputCooldown {
		b.stopInputMonitor()
		return desktopBusy()
	}
	lease := &desktopLease{input: m, expires: expires, onYield: onYield, initialInput: m.state.lastPhysical.Load()}
	lease.initialWindow, _, _ = procGetForegroundWindow.Call()
	ok, _, _ := procGetCursorPos.Call(uintptr(unsafe.Pointer(&lease.initialPointer)))
	lease.pointerKnown = ok != 0
	m.lease.Store(lease)
	if !m.check() || desktopIdleSince(m.state.lastPhysical.Load()) < humanInputCooldown || desktopInputHeld() {
		m.lease.Store(nil)
		b.stopInputMonitor()
		return desktopBusy()
	}
	b.mu.Lock()
	b.hookState = lease
	b.mu.Unlock()
	if err := b.updateUsageOverlay(expires); err != nil {
		m.lease.Store(nil)
		b.mu.Lock()
		b.hookState = nil
		b.mu.Unlock()
		b.stopInputMonitor()
		return err
	}

	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-m.stopped:
				return
			case <-ticker.C:
				if !m.check() {
					return
				}
			}
		}
	}()
	return nil
}

func (b *windowsBackend) StopLeaseMonitor() (string, bool) {
	b.monitorMu.Lock()
	defer b.monitorMu.Unlock()
	defer b.stopInputMonitor()
	b.mu.Lock()
	lease := b.hookState
	b.hookState = nil
	b.mu.Unlock()
	if lease == nil {
		return "", false
	}
	quiet := func() bool {
		return lease.input.check() && lease.yieldReason.Load() == nil &&
			lease.initialInput == lease.input.state.lastPhysical.Load()
	}
	if quiet() {
		b.restoreDesktopFocus(lease, quiet)
		if lease.pointerKnown && lease.pointerUsed.Load() && quiet() {
			_ = sendMouseAbsolute(int(lease.initialPointer.X), int(lease.initialPointer.Y), 0, 0)
		}
	}
	if tick, ok := desktopLastInput(); ok {
		lease.input.confirms(tick, ok)
	}
	lease.input.lease.Store(nil)
	_ = b.updateUsageOverlay(time.Time{})
	if reason := lease.yieldReason.Load(); reason != nil {
		return *reason, false
	}
	return "", lease.focusRestoreFailed.Load()
}

func (b *windowsBackend) Close() {
	b.monitorMu.Lock()
	b.closed = true
	b.monitorMu.Unlock()
	b.StopLeaseMonitor()
	b.StopUsage()
}
