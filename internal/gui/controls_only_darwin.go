//go:build darwin && cgo

package gui

/*
#include <stdlib.h>
#include "desktop_darwin.h"
*/
import "C"

import (
	"fmt"
	"unsafe"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

func (*darwinBackend) controlsCapability(input bool) protocol.CapabilityStatus {
	if C.ir_desktop_session_active() == 0 {
		return macCaptureCapability(C.IR_CAPTURE_NO_SESSION)
	}
	if C.ir_ax_trusted() == 0 {
		return protocol.CapabilityStatus{State: protocol.CapPermissionRequired, Reason: "allow the worker under Privacy & Security > Accessibility"}
	}
	if input {
		if C.ir_secure_input_enabled() != 0 {
			return protocol.CapabilityStatus{State: protocol.CapSessionUnavailable, Reason: "macOS Secure Event Input is active"}
		}
		if C.ir_input_permissions()&C.IR_LISTEN_PERMISSION == 0 {
			return protocol.CapabilityStatus{State: protocol.CapPermissionRequired, Reason: "allow Input Monitoring so local input can interrupt Accessibility actions"}
		}
	}
	return protocol.CapabilityStatus{State: protocol.CapAvailable, Reason: "macOS Accessibility controls are available without screenshots"}
}

func (b *darwinBackend) observeControls(windowTitle string) (*CapturedSnapshot, error) {
	generation := C.ir_desktop_generation()
	b.captureMu.Lock()
	defer b.captureMu.Unlock()
	if status := b.controlsCapability(false); status.State != protocol.CapAvailable {
		return nil, protocol.CapabilityUnavailableError("gui_controls", status)
	}
	if C.ir_usage_active() == 0 || C.ir_desktop_generation() != generation {
		return nil, desktopUsageEnded()
	}
	title := C.CString(windowTitle)
	defer C.free(unsafe.Pointer(title))
	result := C.ir_ax_find_window(title)
	defer C.ir_capture_free(result)
	switch result.status {
	case C.IR_CAPTURE_NOT_FOUND:
		return nil, protocol.NewError(protocol.ErrNotFound, false, protocol.SideEffectNone,
			fmt.Sprintf("visible Accessibility window matching %q not found", windowTitle), "Specify the title of an open, visible window.", nil)
	case C.IR_CAPTURE_AMBIGUOUS:
		return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone,
			"more than one visible window matches the Accessibility target", "Use a unique window title.", nil)
	case C.IR_CAPTURE_OK:
	default:
		return nil, protocol.NewError(protocol.ErrCapabilityUnavailable, true, protocol.SideEffectNone,
			"could not finish listing Accessibility windows", "Check the application and try again when it responds.", nil)
	}
	rect := protocol.Rect{X: int(result.window_x), Y: int(result.window_y), W: int(result.window_width), H: int(result.window_height)}
	s := &CapturedSnapshot{
		WindowHandle: uintptr(result.window_id), WindowProcessID: uint32(result.window_pid),
		WindowTitle: C.GoString(result.title), WindowBounds: &rect, macWindowBounds: &rect,
		macGeneration: uint64(generation),
	}
	s.Controls = macControls(s)
	if s.Controls == nil || C.ir_usage_active() == 0 || C.ir_desktop_session_active() == 0 ||
		C.ir_desktop_generation() != generation || C.ir_window_valid(macTarget(s)) == 0 || C.ir_ax_trusted() == 0 {
		return nil, protocol.StaleGUIRefError("the Accessibility window or desktop changed during observation", nil)
	}
	return s, nil
}
