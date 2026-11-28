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

func desktopInputHeld() bool {
	for _, key := range [...]uintptr{1, 2, 4, 5, 6, 0x10, 0x11, 0x12, 0x5b, 0x5c} {
		if state, _, _ := procGetAsyncKeyState.Call(key); state&0x8000 != 0 {
			return true
		}
	}
	return false
}

type desktopLease struct {
	input          *desktopInputMonitor
	onYield        func(string)
	yieldReason    atomic.Pointer[string]
	activated      atomic.Uintptr
	previousWindow atomic.Uintptr
	pointerUsed    atomic.Bool
	initialWindow  uintptr
	initialPointer winPoint
	pointerKnown   bool
	initialInput   uint32
}

func (l *desktopLease) yield(reason string) {
	if l.yieldReason.CompareAndSwap(nil, &reason) {
		go l.onYield(reason)
	}
}

type desktopInputState struct {
	initialized  atomic.Bool
	lastSeen     atomic.Uint32
	lastPhysical atomic.Uint32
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

func (s *desktopInputState) physicalIdle() time.Duration {
	system, ok := desktopLastInput()
	if !ok {
		return 0
	}
	if !s.initialized.Load() || inputAfter(system, s.lastSeen.Load()) {
		return desktopIdleSince(system)
	}
	return desktopIdleSince(s.lastPhysical.Load())
}

type desktopInputMonitor struct {
	tid     uint32
	stopped chan struct{}
	state   *desktopInputState
	lease   atomic.Pointer[desktopLease]
}

func (m *desktopInputMonitor) observe(tick uint32, injected bool, reason string) {
	recordLatestInput(&m.state.lastSeen, tick)
	if !injected {
		recordLatestInput(&m.state.lastPhysical, tick)
		if lease := m.lease.Load(); lease != nil {
			lease.yield(reason)
		}
	}
}

func (m *desktopInputMonitor) check() bool {
	select {
	case <-m.stopped:
		return false
	default:
	}
	tick, ok := desktopLastInput()
	if m.confirms(tick, ok) {
		return true
	}
	if lease := m.lease.Load(); lease != nil {
		lease.yield("input_monitor_unverified")
	}
	return false
}

func (m *desktopInputMonitor) confirms(systemTick uint32, readOK bool) bool {
	return readOK && !inputAfter(systemTick, m.state.lastSeen.Load())
}

var monitorThreads sync.Map

var mouseLeaseHook = syscall.NewCallback(func(code int, wParam uintptr, lParam uintptr) uintptr {
	if monitor, ok := monitorThreads.Load(windows.GetCurrentThreadId()); ok && code == 0 && lParam != 0 {
		info := (*msllHookStruct)(*(*unsafe.Pointer)(unsafe.Pointer(&lParam)))
		reason := "physical_mouse_button_or_wheel"
		if wParam == 0x0200 { // WM_MOUSEMOVE
			reason = "physical_mouse_movement"
		}
		monitor.(*desktopInputMonitor).observe(info.Time, info.Flags&llmhfInjected != 0, reason)
	}
	result, _, _ := procCallNextHookEx.Call(0, uintptr(code), wParam, lParam)
	return result
})

var keyboardLeaseHook = syscall.NewCallback(func(code int, wParam uintptr, lParam uintptr) uintptr {
	if monitor, ok := monitorThreads.Load(windows.GetCurrentThreadId()); ok && code == 0 && lParam != 0 {
		info := (*kbdllHookStruct)(*(*unsafe.Pointer)(unsafe.Pointer(&lParam)))
		monitor.(*desktopInputMonitor).observe(info.Time, info.Flags&llkhfInjected != 0, "physical_keyboard_input")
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
		// While detached, input whose origin cannot be established is treated as user activity.
		b.inputState.lastSeen.Store(tick)
		b.inputState.lastPhysical.Store(tick)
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
	lease := &desktopLease{input: m, onYield: onYield, initialInput: m.state.lastPhysical.Load()}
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

func (b *windowsBackend) StopLeaseMonitor() string {
	b.monitorMu.Lock()
	defer b.monitorMu.Unlock()
	defer b.stopInputMonitor()
	b.mu.Lock()
	lease := b.hookState
	b.hookState = nil
	b.mu.Unlock()
	if lease == nil {
		return ""
	}
	quiet := func() bool {
		return lease.input.check() && lease.yieldReason.Load() == nil &&
			lease.initialInput == lease.input.state.lastPhysical.Load()
	}
	if quiet() {
		restoreDesktopFocus(lease, quiet)
		if lease.pointerKnown && lease.pointerUsed.Load() && quiet() {
			_ = sendMouseAbsolute(int(lease.initialPointer.X), int(lease.initialPointer.Y), 0, 0)
		}
	}
	lease.input.lease.Store(nil)
	_ = b.updateUsageOverlay(time.Time{})
	if reason := lease.yieldReason.Load(); reason != nil {
		return *reason
	}
	return ""
}

func (b *windowsBackend) Close() {
	b.monitorMu.Lock()
	b.closed = true
	b.monitorMu.Unlock()
	b.StopLeaseMonitor()
	b.StopUsage()
}
