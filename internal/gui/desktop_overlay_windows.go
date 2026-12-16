//go:build windows

package gui

import (
	"fmt"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const wmOverlayCommand = 0x8001 // WM_APP + 1

type desktopOverlayThread struct {
	tid      uint32
	overlay  *leaseOverlay
	stopped  chan struct{}
	commands chan func()
}

func (t *desktopOverlayThread) run(n *usageNotice, mode string, ready chan<- error) {
	defer close(t.stopped)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	t.tid = windows.GetCurrentThreadId()
	var msg winMsg
	procPeekMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0, 0)
	overlay, err := createLeaseOverlay(n, mode)
	if err != nil {
		ready <- err
		return
	}
	defer overlay.close()
	t.overlay = overlay
	ready <- nil
	for {
		result, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(result) <= 0 {
			return
		}
		if msg.Hwnd == 0 && msg.Message == wmOverlayCommand {
			select {
			case command := <-t.commands:
				command()
			default:
			}
			continue
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
}

func (b *windowsBackend) StartUsage(onEnd func()) error {
	return b.startNotice(newNotice(onEnd))
}

func (b *windowsBackend) startNotice(n *usageNotice) error {
	b.usageMu.Lock()
	defer b.usageMu.Unlock()
	if b.usageThread != nil {
		return nil
	}
	thread := &desktopOverlayThread{stopped: make(chan struct{}), commands: make(chan func(), 1)}
	ready := make(chan error, 1)
	go thread.run(n, b.desktopMode(), ready)
	if err := <-ready; err != nil {
		return err
	}
	b.usageThread = thread
	b.mu.Lock()
	b.overlay = thread.overlay
	b.mu.Unlock()
	return nil
}

func (b *windowsBackend) StopUsage() {
	b.usageMu.Lock()
	defer b.usageMu.Unlock()
	if t := b.usageThread; t != nil {
		procPostThreadMessageW.Call(uintptr(t.tid), wmQuit, 0, 0)
		<-t.stopped
		b.usageThread = nil
		b.mu.Lock()
		b.overlay = nil
		b.mu.Unlock()
	}
}

func (b *windowsBackend) OverlayVisible() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.overlay == nil {
		return false
	}
	visible, _, _ := procIsWindowVisible.Call(b.overlay.banner)
	return visible != 0
}

func (b *windowsBackend) updateUsageOverlay(expires time.Time) error {
	b.usageMu.Lock()
	defer b.usageMu.Unlock()
	t := b.usageThread
	if t == nil {
		return fmt.Errorf("desktop usage overlay is unavailable")
	}
	done := make(chan struct{})
	select {
	case t.commands <- func() {
		t.overlay.expires = expires
		t.overlay.refresh(true)
		close(done)
	}:
	case <-t.stopped:
		return fmt.Errorf("desktop usage overlay stopped")
	}
	if ok, _, err := procPostThreadMessageW.Call(uintptr(t.tid), wmOverlayCommand, 0, 0); ok == 0 {
		select {
		case <-t.commands:
		default:
		}
		return fmt.Errorf("update desktop usage overlay: %w", err)
	}
	select {
	case <-done:
		return nil
	case <-t.stopped:
		return fmt.Errorf("desktop usage overlay stopped")
	}
}

func (b *windowsBackend) pointOnUsageButton(x, y int) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.overlay == nil {
		return false
	}
	hwnd := b.overlay.banner
	r, ok := windowRect(hwnd)
	show, _, _ := procIsWindowVisible.Call(hwnd)
	return ok && show != 0 && int32(x) >= r.Left && int32(x) < r.Right && int32(y) >= r.Top && int32(y) < r.Bottom
}
