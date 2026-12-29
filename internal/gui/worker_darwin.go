//go:build darwin && cgo

package gui

/*
#cgo CFLAGS: -fobjc-arc -fblocks
#cgo LDFLAGS: -framework AppKit -framework ApplicationServices -framework Carbon -framework Foundation -framework CoreGraphics -framework ImageIO -framework IOKit -framework QuartzCore -framework ScreenCaptureKit -framework SystemConfiguration -framework UniformTypeIdentifiers
#include <stdlib.h>
#include "desktop_darwin.h"
*/
import "C"

import (
	"bytes"
	"fmt"
	"image/png"
	"runtime"
	"runtime/cgo"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

const nativeDarwinDesktop = true

// SetMacDesktopMode is a process startup option. Never take it from a GUI RPC.
func SetMacDesktopMode(mode string) error {
	switch mode {
	case "isolated":
		C.ir_set_shared_desktop(0)
	case "shared":
		C.ir_set_shared_desktop(1)
	default:
		return fmt.Errorf("choose --desktop-mode isolated or shared")
	}
	return nil
}

func macDesktopMode() string {
	if C.ir_desktop_is_isolated() != 0 {
		return "isolated"
	}
	return "shared"
}

func (*darwinBackend) desktopMode() string { return macDesktopMode() }

func init() {
	// AppKit must run on the initial OS thread.
	runtime.LockOSThread()
}

type darwinBackend struct {
	captureMu        sync.Mutex
	usage            cgo.Handle
	inputHook        cgo.Handle
	windowPlacements map[macWindowKey]C.struct_ir_window_placement // guarded by the worker action lock
}

func NewPlatformBackend() Backend {
	return &darwinBackend{}
}

func (b *darwinBackend) Name() string { return "macos_screencapturekit" }

func (b *darwinBackend) Available() (bool, string) {
	status := b.captureCapability()
	return status.State == protocol.CapAvailable, status.Reason
}

func (b *darwinBackend) captureCapability() protocol.CapabilityStatus {
	return macCaptureCapability(C.ir_screen_status())
}

func macCaptureCapability(status C.enum_ir_capture_status) protocol.CapabilityStatus {
	switch status {
	case C.IR_CAPTURE_OK:
		return protocol.CapabilityStatus{State: protocol.CapAvailable, Reason: "ScreenCaptureKit is available"}
	case C.IR_CAPTURE_UNSUPPORTED:
		return protocol.CapabilityStatus{State: protocol.CapUnsupported, Reason: "ScreenCaptureKit screenshots require macOS 14 or later"}
	case C.IR_CAPTURE_PERMISSION:
		return protocol.CapabilityStatus{State: protocol.CapPermissionRequired, Reason: "allow rwd in System Settings > Privacy & Security > Screen & System Audio Recording, then restart the desktop worker"}
	default:
		if macDesktopMode() == "isolated" {
			return protocol.CapabilityStatus{State: protocol.CapSessionUnavailable, Reason: "no verified separate macOS desktop for this account; sign in as the dedicated user via Screen Sharing while a different user owns the primary console"}
		}
		return protocol.CapabilityStatus{State: protocol.CapSessionUnavailable, Reason: "the worker needs the active macOS desktop session for its user"}
	}
}

func (b *darwinBackend) Observe(params protocol.GUIObserveParams) (*CapturedSnapshot, error) {
	generation := C.ir_desktop_generation()
	// A local preview may be finishing. Queue the agent's request instead
	// of rejecting an otherwise valid observation or input verification.
	b.captureMu.Lock()
	defer b.captureMu.Unlock()

	if strings.ContainsRune(params.WindowTitle, 0) {
		return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "window title contains a NUL byte", "", nil)
	}
	title := C.CString(params.WindowTitle)
	defer C.free(unsafe.Pointer(title))

	maxWidth := params.MaxWidth
	if maxWidth <= 0 {
		maxWidth = 1280
	}
	maxWidth = min(maxWidth, 4096)
	quality := screenshotJPEGQuality(params)
	var limit C.size_t
	if params.InlineImage {
		limit = protocol.MaxInlineImageBytes
	}
	result := C.ir_capture(title, C.int(maxWidth), C.int(quality), limit)
	defer C.ir_capture_free(result)

	switch result.status {
	case C.IR_CAPTURE_OK:
	case C.IR_CAPTURE_NOT_FOUND:
		return nil, protocol.NewError(protocol.ErrNotFound, false, protocol.SideEffectNone, fmt.Sprintf("visible window matching %q not found", params.WindowTitle), "Check the window title or observe the desktop.", nil)
	case C.IR_CAPTURE_FAILED:
		return nil, protocol.NewError(protocol.ErrInternal, true, protocol.SideEffectNone, C.GoString(result.error), "Check that the desktop is unlocked and active.", nil)
	default:
		return nil, protocol.CapabilityUnavailableError("gui_observe", macCaptureCapability(result.status))
	}

	bounds := protocol.Rect{X: int(result.x), Y: int(result.y), W: int(result.width), H: int(result.height)}
	snapshot := &CapturedSnapshot{
		macGeneration:   uint64(generation),
		ImageBytes:      C.GoBytes(result.data, C.int(result.size)),
		ImageMime:       "image/png",
		jpegQuality:     int(result.jpeg_quality),
		ImageWidth:      int(result.image_width),
		ImageHeight:     int(result.image_height),
		ScreenBounds:    bounds,
		DPIScale:        float64(result.scale),
		WindowProcessID: uint32(result.window_pid),
		WindowMinimized: result.window_minimized != 0,
	}
	if snapshot.jpegQuality != 0 {
		snapshot.ImageMime = "image/jpeg"
	} else if params.InlineImage && len(snapshot.ImageBytes) > 0 && (quality != 0 || len(snapshot.ImageBytes) > protocol.MaxInlineImageBytes) {
		img, err := png.Decode(bytes.NewReader(snapshot.ImageBytes))
		if err != nil {
			return nil, err
		}
		if err := encodeScreenshot(snapshot, img, params); err != nil {
			return nil, err
		}
	}
	for _, window := range unsafe.Slice(result.desktop_windows, int(result.desktop_window_count)) {
		target := window.target
		snapshot.macDesktopWindows = append(snapshot.macDesktopWindows, macDesktopWindow{
			id: uint32(target.id), pid: uint32(target.pid), title: C.GoString(window.title),
			bounds: protocol.Rect{X: int(target.x), Y: int(target.y), W: int(target.width), H: int(target.height)},
		})
	}
	if result.window_id != 0 {
		snapshot.WindowTitle = C.GoString(result.title)
		target := protocol.Rect{X: int(result.window_x), Y: int(result.window_y), W: int(result.window_width), H: int(result.window_height)}
		snapshot.macWindowBounds = &target
		if params.WindowTitle != "" {
			snapshot.WindowHandle = uintptr(result.window_id)
			if !snapshot.WindowMinimized {
				snapshot.WindowBounds = &target
			}
		} else {
			snapshot.ForegroundWindow = uintptr(result.window_id)
		}
		if params.IncludeControls && !snapshot.WindowMinimized {
			snapshot.Controls = macControls(snapshot)
		}
	}
	// ScreenCaptureKit and AX calls can span a user switch. Never publish
	// pixels or controls after the verified desktop has gone away.
	if C.ir_desktop_session_active() == 0 || C.ir_desktop_generation() != generation {
		return nil, protocol.StaleGUIRefError("macOS desktop changed during capture", nil)
	}
	return snapshot, nil
}

func (b *darwinBackend) runDesktop(serve func() error) error {
	done := make(chan error, 1)
	go func() {
		done <- serve()
		C.ir_stop_app()
	}()
	C.ir_run_app()
	return <-done
}

func (b *darwinBackend) StartUsage(onUserEnd func()) error {
	return b.startNotice(newNotice(onUserEnd))
}

func (b *darwinBackend) startNotice(n *usageNotice) error {
	handle := cgo.NewHandle(n)
	if C.ir_show_usage(C.uintptr_t(handle)) == 0 {
		handle.Delete()
		return fmt.Errorf("could not display the desktop usage notice")
	}
	b.usage = handle
	return nil
}

func (b *darwinBackend) StopUsage() {
	if b.usage != 0 {
		C.ir_hide_usage()
		b.usage.Delete()
		b.usage = 0
	}
}

func (b *darwinBackend) OverlayVisible() bool { return C.ir_usage_visible() != 0 }

// Use the input resolver rather than assuming the foreground window owns
// a desktop click. Refresh before a short action can reuse an existing lease.
func (w *Worker) markActionWindow(s *StoredSnapshot, x, y int, pointed bool) {
	target, _ := macInputTarget(s.Captured, x, y, pointed)
	w.mu.Lock()
	n := w.notice
	if n == nil || w.usageBlocked || w.sessionEpoch != s.SessionEpoch {
		w.mu.Unlock()
		return
	}
	n.mu.Lock()
	if !n.closed && n.state.hold == "" {
		n.state.windowID, n.state.windowPID = uint32(target.id), uint32(target.pid)
	}
	n.mu.Unlock()
	w.mu.Unlock()
	// AppKit calls back into the notice. Never hold either lock across it.
	if C.ir_usage_active() != 0 {
		C.ir_refresh_usage()
	}
}

func (b *darwinBackend) Close() {
	if C.ir_get_monitor_state() != C.IR_MONITOR_OFF {
		b.StopLeaseMonitor()
	}
}

//export irDarwinEndUsage
func irDarwinEndUsage(handle C.uintptr_t) {
	C.ir_interrupt_input()
	n := cgo.Handle(handle).Value().(*usageNotice)
	n.endLocally()
}

//export irDarwinNoticeCommand
func irDarwinNoticeCommand(handle C.uintptr_t, button C.int) {
	n := cgo.Handle(handle).Value().(*usageNotice)
	switch button {
	case 0, 1:
		n.watch(button == 1)
	case 2:
		C.ir_interrupt_input()
		n.toggleHold("paused")
	case 3:
		C.ir_interrupt_input()
		n.toggleHold("takeover")
	}
}

//export irDarwinRefreshNotice
func irDarwinRefreshNotice(handle C.uintptr_t, version C.uint64_t) {
	v := cgo.Handle(handle).Value().(*usageNotice).view()
	hold := 0
	if v.hold == "paused" {
		hold = 1
	} else if v.hold == "takeover" {
		hold = 2
	}
	watch := 0
	if v.watch {
		watch = 1
	}
	var buf unsafe.Pointer
	if v.version != uint64(version) && v.watch && len(v.image) > 0 {
		buf = unsafe.Pointer(&v.image[0])
	}
	x, y := -1.0, -1.0
	if time.Now().Before(v.markedUntil) {
		x, y = v.markerX, v.markerY
	}
	s := C.CString(v.activity)
	defer C.free(unsafe.Pointer(s))
	C.ir_update_usage(s, buf, C.size_t(len(v.image)), C.uint64_t(v.version), C.int(watch), C.int(hold),
		C.double(x), C.double(y), C.uint32_t(v.windowID), C.int(v.windowPID))
}
