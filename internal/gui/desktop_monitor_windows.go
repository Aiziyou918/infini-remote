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

	"golang.org/x/sys/windows"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

const wmDesktopMonitorCommand = 0x8001 // WM_APP + 1

var procPeekMessageW = user32DLL.NewProc("PeekMessageW")

type desktopLease struct {
	onYield        func(string)
	yieldReason    atomic.Pointer[string]
	activated      atomic.Uintptr
	pointerUsed    atomic.Bool
	initialWindow  uintptr
	initialPointer winPoint
	pointerKnown   bool
	initialInput   uint32
}

type desktopInputMonitor struct {
	tid          uint32
	stopped      chan struct{}
	commands     chan func()
	lastPhysical atomic.Uint32
	lease        atomic.Pointer[desktopLease]
}

func (m *desktopInputMonitor) input(tick uint32, reason string) {
	m.lastPhysical.Store(tick)
	if lease := m.lease.Load(); lease != nil && lease.yieldReason.CompareAndSwap(nil, &reason) {
		go lease.onYield(reason)
	}
}

var monitorThreads sync.Map

var mouseLeaseHook = syscall.NewCallback(func(code int, wParam uintptr, lParam uintptr) uintptr {
	if monitor, ok := monitorThreads.Load(windows.GetCurrentThreadId()); ok && code == 0 && lParam != 0 {
		info := (*msllHookStruct)(*(*unsafe.Pointer)(unsafe.Pointer(&lParam)))
		if info.Flags&llmhfInjected == 0 {
			reason := "physical_mouse_button_or_wheel"
			if wParam == 0x0200 { // WM_MOUSEMOVE
				reason = "physical_mouse_movement"
			}
			monitor.(*desktopInputMonitor).input(info.Time, reason)
		}
	}
	result, _, _ := procCallNextHookEx.Call(0, uintptr(code), wParam, lParam)
	return result
})

var keyboardLeaseHook = syscall.NewCallback(func(code int, wParam uintptr, lParam uintptr) uintptr {
	if monitor, ok := monitorThreads.Load(windows.GetCurrentThreadId()); ok && code == 0 && lParam != 0 {
		info := (*kbdllHookStruct)(*(*unsafe.Pointer)(unsafe.Pointer(&lParam)))
		if info.Flags&llkhfInjected == 0 {
			monitor.(*desktopInputMonitor).input(info.Time, "physical_keyboard_input")
		}
	}
	result, _, _ := procCallNextHookEx.Call(0, uintptr(code), wParam, lParam)
	return result
})

// ensureDesktopMonitor must be called with monitorMu held. The hooks stay passive
// between leases so that injected events are excluded from the quiet-time check.
func (b *windowsBackend) ensureDesktopMonitor() (*desktopInputMonitor, error) {
	if b.closed {
		return nil, fmt.Errorf("desktop worker is shutting down")
	}
	if m := b.monitor; m != nil {
		select {
		case <-m.stopped:
			b.monitor = nil
		default:
			return m, nil
		}
	}
	m := &desktopInputMonitor{stopped: make(chan struct{}), commands: make(chan func(), 1)}
	ready := make(chan error, 1)
	go m.run(ready)
	if err := <-ready; err != nil {
		return nil, err
	}
	b.monitor = m
	return m, nil
}

func (m *desktopInputMonitor) run(ready chan<- error) {
	defer close(m.stopped)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	m.tid = windows.GetCurrentThreadId()
	var msg winMsg
	procPeekMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0, 0)
	monitorThreads.Store(m.tid, m)
	defer monitorThreads.Delete(m.tid)

	// Before the first action from this worker, bootstrap idle history from
	// Windows. Subsequent events are classified directly by the hooks.
	initial := struct{ size, tick uint32 }{size: 8}
	if ok, _, _ := procGetLastInputInfo.Call(uintptr(unsafe.Pointer(&initial))); ok == 0 {
		now, _, _ := procGetTickCount.Call()
		initial.tick = uint32(now)
	}
	m.lastPhysical.Store(initial.tick)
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

	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(r) <= 0 {
			return
		}
		if msg.Hwnd == 0 && msg.Message == wmDesktopMonitorCommand {
			command := <-m.commands
			command()
			continue
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
}

func (m *desktopInputMonitor) invoke(fn func()) error {
	done := make(chan struct{})
	command := func() {
		fn()
		close(done)
	}
	select {
	case m.commands <- command:
	case <-m.stopped:
		return fmt.Errorf("desktop monitor stopped")
	}
	if ok, _, err := procPostThreadMessageW.Call(uintptr(m.tid), wmDesktopMonitorCommand, 0, 0); ok == 0 {
		<-m.commands
		return fmt.Errorf("message desktop monitor: %w", err)
	}
	select {
	case <-done:
		return nil
	case <-m.stopped:
		return fmt.Errorf("desktop monitor stopped")
	}
}

func (m *desktopInputMonitor) recentInput() bool {
	now, _, _ := procGetTickCount.Call()
	return time.Duration(uint32(now)-m.lastPhysical.Load())*time.Millisecond < humanInputCooldown
}

func desktopBusy() error {
	return protocol.NewError(protocol.ErrCapabilityUnavailable, true, protocol.SideEffectNone,
		"the desktop user is still active", "Wait for a quiet desktop and try again.", nil)
}

func (b *windowsBackend) WaitForIdle() error {
	b.monitorMu.Lock()
	m, err := b.ensureDesktopMonitor()
	b.monitorMu.Unlock()
	if err != nil {
		return err
	}
	deadline := time.Now().Add(3 * time.Second)
	for m.recentInput() {
		if time.Now().After(deadline) {
			return desktopBusy()
		}
		select {
		case <-m.stopped:
			return fmt.Errorf("desktop monitor stopped")
		case <-time.After(40 * time.Millisecond):
		}
	}
	return nil
}

func (b *windowsBackend) StartLeaseMonitor(onYield func(string), expires time.Time) error {
	b.monitorMu.Lock()
	defer b.monitorMu.Unlock()
	m, err := b.ensureDesktopMonitor()
	if err != nil {
		return err
	}
	var overlayErr error
	err = m.invoke(func() {
		if m.recentInput() {
			overlayErr = desktopBusy()
			return
		}
		lease := &desktopLease{onYield: onYield, initialInput: m.lastPhysical.Load()}
		lease.initialWindow, _, _ = procGetForegroundWindow.Call()
		ok, _, _ := procGetCursorPos.Call(uintptr(unsafe.Pointer(&lease.initialPointer)))
		lease.pointerKnown = ok != 0
		m.lease.Store(lease)
		overlay, err := createLeaseOverlay(expires)
		if err != nil {
			m.lease.Store(nil)
			overlayErr = err
			return
		}
		b.mu.Lock()
		b.hookState, b.overlay = lease, overlay
		b.mu.Unlock()
	})
	if err != nil {
		return err
	}
	return overlayErr
}

func (b *windowsBackend) StopLeaseMonitor() string {
	b.monitorMu.Lock()
	defer b.monitorMu.Unlock()
	m := b.monitor
	if m == nil {
		return ""
	}
	b.mu.Lock()
	lease, overlay := b.hookState, b.overlay
	b.hookState, b.overlay = nil, nil
	b.mu.Unlock()
	if lease == nil {
		return ""
	}
	_ = m.invoke(func() {
		m.lease.Store(nil)
		overlay.close()
	})
	if reason := lease.yieldReason.Load(); reason != nil {
		return *reason
	}
	if lease.initialInput != m.lastPhysical.Load() {
		return "physical_input"
	}
	fg, _, _ := procGetForegroundWindow.Call()
	if target := lease.activated.Load(); target != 0 && rootWindow(fg) == target && target != rootWindow(lease.initialWindow) {
		if exists, _, _ := procIsWindow.Call(lease.initialWindow); exists != 0 {
			procSetForegroundWindow.Call(lease.initialWindow)
		}
	}
	if lease.pointerKnown && lease.pointerUsed.Load() && lease.initialInput == m.lastPhysical.Load() {
		_ = sendMouseAbsolute(int(lease.initialPointer.X), int(lease.initialPointer.Y), 0, 0)
	}
	return ""
}

func (b *windowsBackend) Close() {
	b.monitorMu.Lock()
	b.closed = true
	b.monitorMu.Unlock()
	b.StopLeaseMonitor()
	b.monitorMu.Lock()
	defer b.monitorMu.Unlock()
	if m := b.monitor; m != nil {
		procPostThreadMessageW.Call(uintptr(m.tid), wmQuit, 0, 0)
		<-m.stopped
		b.monitor = nil
	}
}
