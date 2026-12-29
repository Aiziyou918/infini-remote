//go:build darwin && cgo

package gui

/*
#include <CoreGraphics/CoreGraphics.h>
#include <stdlib.h>
#include "desktop_darwin.h"
*/
import "C"

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"runtime/cgo"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

func (b *darwinBackend) inputCapability() protocol.CapabilityStatus {
	if capture := b.captureCapability(); capture.State != protocol.CapAvailable {
		return capture
	}
	if C.ir_secure_input_enabled() != 0 {
		return protocol.CapabilityStatus{State: protocol.CapSessionUnavailable, Reason: "macOS Secure Event Input is active"}
	}
	var needed []string
	permissions := C.ir_input_permissions()
	if C.ir_ax_trusted() == 0 || permissions&C.IR_POST_PERMISSION == 0 {
		needed = append(needed, "Device Control and Data Access / Accessibility")
	}
	if permissions&C.IR_LISTEN_PERMISSION == 0 {
		needed = append(needed, "Input Monitoring")
	}
	if len(needed) > 0 {
		return protocol.CapabilityStatus{State: protocol.CapPermissionRequired,
			Reason: "allow rwd in System Settings > Privacy & Security > " + strings.Join(needed, " and ") + ", then restart the desktop worker"}
	}
	return protocol.CapabilityStatus{State: protocol.CapAvailable, Reason: "Accessibility and Core Graphics input are available"}
}

func macTarget(snap *CapturedSnapshot) C.struct_ir_target_window {
	bounds := snap.macWindowBounds
	if bounds == nil {
		return C.struct_ir_target_window{}
	}
	id := snap.WindowHandle
	if id == 0 {
		id = snap.ForegroundWindow
	}
	return C.struct_ir_target_window{id: C.uint32_t(id), pid: C.int(snap.WindowProcessID),
		x: C.int(bounds.X), y: C.int(bounds.Y), width: C.int(bounds.W), height: C.int(bounds.H)}
}

func macInputTarget(snap *CapturedSnapshot, x, y int, pointed bool) (C.struct_ir_target_window, string) {
	if !pointed || snap.WindowHandle != 0 {
		return macTarget(snap), snap.WindowTitle
	}
	for _, window := range snap.macDesktopWindows {
		bounds := window.bounds
		if x >= bounds.X && x < bounds.X+bounds.W && y >= bounds.Y && y < bounds.Y+bounds.H {
			return C.struct_ir_target_window{id: C.uint32_t(window.id), pid: C.int(window.pid),
				x: C.int(bounds.X), y: C.int(bounds.Y), width: C.int(bounds.W), height: C.int(bounds.H)}, window.title
		}
	}
	return C.struct_ir_target_window{}, ""
}

type macAXControl struct {
	Identity struct {
		Name       string        `json:"name"`
		Role       string        `json:"role"`
		Subrole    string        `json:"subrole"`
		Identifier string        `json:"identifier"`
		Bounds     protocol.Rect `json:"bounds"`
	} `json:"identity"`
	Path           []int  `json:"path"`
	Enabled        bool   `json:"enabled"`
	Value          string `json:"value"`
	ValueTruncated bool   `json:"value_truncated"`
}

func macControls(snap *CapturedSnapshot) []StoredControl {
	title := C.CString(snap.WindowTitle)
	defer C.free(unsafe.Pointer(title))
	data := C.ir_ax_controls(macTarget(snap), title)
	if data == nil {
		return nil
	}
	defer C.free(unsafe.Pointer(data))
	var controls []macAXControl
	if err := json.Unmarshal([]byte(C.GoString(data)), &controls); err != nil {
		return nil
	}
	display := snap.ScreenBounds
	if snap.WindowBounds != nil {
		display = *snap.WindowBounds
	}
	// Without a screenshot expose window-relative logical points. The
	// controls-only snapshot never accepts coordinate input.
	width, height := snap.ImageWidth, snap.ImageHeight
	if width == 0 && height == 0 {
		width, height = display.W, display.H
	}
	result := make([]StoredControl, 0, len(controls))
	for _, control := range controls {
		r := control.Identity.Bounds
		x1, y1 := max(r.X, display.X), max(r.Y, display.Y)
		x2, y2 := min(r.X+r.W, display.X+display.W), min(r.Y+r.H, display.Y+display.H)
		if x2 <= x1 || y2 <= y1 {
			continue
		}
		left, top := (x1-display.X)*width/display.W, (y1-display.Y)*height/display.H
		right := (x2 - display.X) * width / display.W
		bottom := (y2 - display.Y) * height / display.H
		reference, err := json.Marshal(control)
		if err != nil {
			continue
		}
		role := strings.ToLower(strings.TrimPrefix(control.Identity.Role, "AX"))
		switch role {
		case "textfield", "textarea":
			role = "edit"
		}
		result = append(result, StoredControl{axRef: string(reference), Public: protocol.GUIControl{
			Ref: fmt.Sprintf("c%d", len(result)+1), Name: control.Identity.Name, Role: role,
			Class: control.Identity.Role, Value: control.Value, ValueTruncated: control.ValueTruncated, Enabled: control.Enabled,
			Bounds: protocol.Rect{X: left, Y: top, W: max(1, right-left), H: max(1, bottom-top)},
		}})
	}
	return result
}

func macBusy() error {
	return protocol.NewError(protocol.ErrCapabilityUnavailable, true, protocol.SideEffectNone,
		"the macOS desktop is busy or the input monitor is unavailable", "Wait for an idle desktop and retry.", nil)
}

func macUnsupported(reason string) error {
	return protocol.CapabilityUnavailableError("gui_input", protocol.CapabilityStatus{State: protocol.CapUnsupported, Reason: reason})
}

func (b *darwinBackend) macActionError(status C.enum_ir_action_status) error {
	switch status {
	case C.IR_ACTION_OK:
		return nil
	case C.IR_ACTION_STALE:
		return protocol.StaleGUIRefError("the observed macOS window or control changed", nil)
	case C.IR_ACTION_BUSY:
		if err := macInputGuard(nil); err != nil {
			return err
		}
		return macBusy()
	case C.IR_ACTION_PERMISSION:
		return protocol.CapabilityUnavailableError("gui_input", b.inputCapability())
	case C.IR_ACTION_UNSUPPORTED:
		return macUnsupported("the selected macOS control does not support this action")
	default:
		return protocol.OutcomeUnknownError("macOS did not confirm the desktop action", nil)
	}
}

func (b *darwinBackend) ValidateSnapshotStillValid(snap *StoredSnapshot) error {
	if C.ir_desktop_session_active() == 0 || snap.Captured.macGeneration != uint64(C.ir_desktop_generation()) {
		return protocol.StaleGUIRefError("the macOS desktop session or display changed", nil)
	}
	if snap.Captured.WindowHandle == 0 {
		// Desktop coordinate actions validate their own window at the observed point.
		return nil
	}
	target := macTarget(snap.Captured)
	if target.id == 0 {
		return macUnsupported("observe a visible window by title before acting")
	}
	if snap.Captured.WindowMinimized {
		title := C.CString(snap.Captured.WindowTitle)
		defer C.free(unsafe.Pointer(title))
		if C.ir_window_minimized(target, title) != 0 {
			return nil
		}
		return protocol.StaleGUIRefError("the observed macOS window is no longer minimized", nil)
	}
	if C.ir_window_valid(target) == 0 {
		return protocol.StaleGUIRefError("the observed window moved, closed, or left the visible desktop", nil)
	}
	return nil
}

func (b *darwinBackend) ValidateControl(snap *StoredSnapshot, params protocol.GUIActParams) error {
	if err := b.ValidateSnapshotStillValid(snap); err != nil {
		return err
	}
	if err := macDesktopInputAllowed(macTarget(snap.Captured), snap.Captured.WindowTitle); err != nil {
		return err
	}
	var control *StoredControl
	for i := range snap.Captured.Controls {
		if snap.Captured.Controls[i].Public.Ref == params.ControlRef {
			control = &snap.Captured.Controls[i]
			break
		}
	}
	err := b.axAction(snap, control, params, nil)
	if params.AllowRealInput && params.ControlRef != "" && (params.Action == "click" || params.Action == "invoke" || params.Action == "type") {
		// Let the shared worker select coordinate fallback when AX has no matching action.
		if rpc, ok := err.(*protocol.RPCError); ok && rpc.Code == protocol.ErrCapabilityUnavailable && rpc.Details["state"] == protocol.CapUnsupported {
			return nil
		}
	}
	return err
}

//export irDarwinControlAllowed
func irDarwinControlAllowed(handle C.uintptr_t) C.int {
	if cgo.Handle(handle).Value().(func() bool)() {
		return 1
	}
	return 0
}

// A nil guard only validates the provider. A direct call checks consent
// synchronously from Objective-C, after the potentially slow AX traversal.
func (b *darwinBackend) axAction(snap *StoredSnapshot, ctrl *StoredControl, params protocol.GUIActParams, guard func() error) error {
	apply := guard != nil
	if params.Action == "restore" || params.Action == "maximize" {
		return b.macWindowAction(snap.Captured, params.Action == "maximize", apply)
	}
	var action C.enum_ir_ax_action
	switch params.Action {
	case "invoke", "click":
		action = C.IR_AX_PRESS
	case "type", "set_text":
		action = C.IR_AX_SET_TEXT
	default:
		return macUnsupported("use an Accessibility action or provide coordinates")
	}
	if strings.ContainsRune(params.Text, 0) {
		return protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "text contains a NUL byte", "", nil)
	}
	title, content := C.CString(snap.Captured.WindowTitle), C.CString(normalizeControlText(params.Text))
	defer C.free(unsafe.Pointer(title))
	defer C.free(unsafe.Pointer(content))
	var reference *C.char
	if ctrl != nil {
		reference = C.CString(ctrl.axRef)
		defer C.free(unsafe.Pointer(reference))
	}
	var perform C.int
	if apply {
		perform = 1
	}
	var handle cgo.Handle
	var stopped error
	if apply && directControl(params) {
		handle = cgo.NewHandle(func() bool {
			stopped = guard()
			return stopped == nil
		})
		defer handle.Delete()
	}
	status := C.ir_ax_apply(macTarget(snap.Captured), title, reference, action, content, perform, C.uintptr_t(handle))
	if stopped != nil {
		return stopped
	}
	if status == C.IR_ACTION_PERMISSION && directControl(params) {
		return protocol.CapabilityUnavailableError("gui_controls_input", b.controlsCapability(true))
	}
	return b.macActionError(status)
}

type macWindowKey struct {
	id    C.uint32_t
	pid   C.int
	title string
}

func (b *darwinBackend) macWindowAction(snap *CapturedSnapshot, maximize, apply bool) error {
	target := macTarget(snap)
	key := macWindowKey{id: target.id, pid: target.pid, title: snap.WindowTitle}
	placement := b.windowPlacements[key]
	title := C.CString(snap.WindowTitle)
	defer C.free(unsafe.Pointer(title))
	var expand, perform C.int
	if maximize {
		expand = 1
	}
	if apply {
		perform = 1
	}
	err := b.macActionError(C.ir_ax_window_action(target, title, expand, perform, &placement))
	if err != nil || !apply || placement.changed == 0 {
		return err
	}
	if maximize {
		if b.windowPlacements == nil || len(b.windowPlacements) >= 128 {
			b.windowPlacements = make(map[macWindowKey]C.struct_ir_window_placement)
		}
		b.windowPlacements[key] = placement
	} else {
		delete(b.windowPlacements, key)
	}
	return nil
}

func (b *darwinBackend) ActControl(snap *StoredSnapshot, ctrl *StoredControl, params protocol.GUIActParams, check func() error) (string, error) {
	if check == nil {
		return "", macUnsupported("unsupported control action")
	}
	guard := func() error { return macInputGuard(check) }
	if directControl(params) {
		guard = func() error {
			if err := macSessionInputAllowed(); err != nil {
				return err
			}
			if uint64(C.ir_desktop_generation()) != snap.Captured.macGeneration || C.ir_usage_visible() == 0 {
				return protocol.StaleGUIRefError("macOS desktop or use notice changed", nil)
			}
			return check()
		}
	}
	if err := guard(); err != nil {
		return "", err
	}
	if params.Action == "restore" || params.Action == "maximize" {
		return "window_api", b.axAction(snap, ctrl, params, guard)
	}
	changes, stop := b.watchDesktopChanges(snap.Captured.WindowProcessID)
	defer stop()
	if err := guard(); err != nil {
		return "", err
	}
	takeMacChange(changes)
	err := b.axAction(snap, ctrl, params, guard)
	if err == nil {
		settle := 200 * time.Millisecond
		if params.Action == "type" || params.Action == "set_text" {
			settle = 50 * time.Millisecond
		}
		_, err = waitForMacCondition(guard, macQuietAfterChange(changes), settle)
		err = partialGUIError(err, "the macOS control action was submitted before the desktop was interrupted", nil)
	}
	return "control_api", err
}

func (b *darwinBackend) WaitForIdle(checkUse func() error) error {
	if C.ir_start_input_monitor() == 0 {
		return protocol.NewError(protocol.ErrCapabilityUnavailable, true, protocol.SideEffectNone,
			"macOS could not start the input monitor", "Check Input Monitoring permission and desktop session availability.", nil)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if err := checkUse(); err != nil {
			b.StopLeaseMonitor()
			return err
		}
		if err := macSessionInputAllowed(); err != nil {
			b.StopLeaseMonitor()
			return err
		}
		if C.ir_get_monitor_state() != C.IR_MONITOR_WAITING {
			b.StopLeaseMonitor()
			return macBusy()
		}
		if !time.Now().Before(deadline) {
			b.StopLeaseMonitor()
			return protocol.NewError(protocol.ErrCapabilityUnavailable, true, protocol.SideEffectNone,
				"macOS keyboard or pointer did not stay idle for two seconds",
				"Prefer a control_ref action or wait for input to stop before requesting desktop control.", nil)
		}
		if C.ir_input_idle() != 0 {
			return nil
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func (b *darwinBackend) StartLeaseMonitor(onYield func(string), expires time.Time) error {
	handle := cgo.NewHandle(onYield)
	if C.ir_set_usage_deadline(C.double(expires.UnixNano())/1e9) == 0 || C.ir_arm_input_monitor(C.uintptr_t(handle)) == 0 {
		handle.Delete()
		C.ir_set_usage_deadline(0)
		return macBusy()
	}
	b.inputHook = handle
	return nil
}

func (b *darwinBackend) StopLeaseMonitor() (string, bool) {
	var focusFailed C.int
	state := C.ir_stop_input_monitor(&focusFailed)
	if b.inputHook != 0 {
		b.inputHook.Delete()
		b.inputHook = 0
		C.ir_set_usage_deadline(0)
	}
	return macYieldReason(state), focusFailed != 0
}

func macYieldReason(state C.enum_ir_monitor_state) string {
	switch state {
	case C.IR_MONITOR_HUMAN:
		return "physical keyboard or pointing-device input"
	case C.IR_MONITOR_FAILED:
		return "macOS input monitoring stopped"
	default:
		return ""
	}
}

//export irDarwinInputYield
func irDarwinInputYield(handle C.uintptr_t, state C.int) {
	onYield := cgo.Handle(handle).Value().(func(string))
	go onYield(macYieldReason(C.enum_ir_monitor_state(state)))
}

func macInputGuard(checkLease func() error) error {
	state := C.ir_get_monitor_state()
	if reason := macYieldReason(state); reason != "" {
		return protocol.NewError(protocol.ErrCapabilityUnavailable, false, protocol.SideEffectNone,
			reason, "Observe again after the desktop becomes idle.", map[string]any{"human_yielded": true})
	}
	if state != C.IR_MONITOR_ACTIVE {
		return macBusy()
	}
	if checkLease != nil {
		return checkLease()
	}
	return nil
}

var macMouseActions = map[string]C.enum_ir_mouse_action{
	"move": C.IR_MOUSE_MOVE, "click": C.IR_MOUSE_CLICK, "double_click": C.IR_MOUSE_DOUBLE_CLICK,
	"right_click": C.IR_MOUSE_RIGHT_CLICK, "scroll": C.IR_MOUSE_SCROLL,
}

func (b *darwinBackend) ValidateInput(snap *StoredSnapshot, x, y int, params protocol.GUIActParams) error {
	if err := b.ValidateSnapshotStillValid(snap); err != nil {
		return err
	}
	switch params.Action {
	case "key":
		if _, _, err := macKeyChord(params.Keys); err != nil {
			return err
		}
	case "type":
		if strings.ContainsRune(params.Text, 0) {
			return protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "text contains a NUL byte", "", nil)
		}
	case "focus":
		if snap.Captured.WindowHandle == 0 || params.X != nil || params.Y != nil || params.ControlRef != "" {
			return protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "focus uses a window snapshot without coordinates", "", nil)
		}
	case "move", "click", "double_click", "right_click", "scroll":
	default:
		return macUnsupported("unsupported macOS input action")
	}
	pointed := params.X != nil && params.Y != nil
	target, title := macInputTarget(snap.Captured, x, y, pointed)
	if target.id == 0 && (!pointed || params.Action != "move") {
		return macUnsupported("the macOS snapshot has no target window at the requested point or keyboard focus")
	}
	if pointed {
		if C.ir_usage_button_at(C.int(x), C.int(y)) != 0 || (snap.Captured.WindowHandle != 0 &&
			(x < int(target.x) || x >= int(target.x+target.width) || y < int(target.y) || y >= int(target.y+target.height))) {
			return protocol.StaleGUIRefError("the input point is outside the observed window or on the desktop notice", nil)
		}
	}
	return macDesktopInputAllowed(target, title)
}

func macSessionInputAllowed() error {
	var reason string
	switch {
	case C.ir_desktop_session_active() == 0:
		reason = "the macOS desktop is locked or inactive"
	case C.ir_secure_input_enabled() != 0:
		reason = "macOS Secure Event Input is active"
	}
	if reason == "" {
		return nil
	}
	return protocol.CapabilityUnavailableError("gui_input", protocol.CapabilityStatus{State: protocol.CapSessionUnavailable, Reason: reason})
}

func macDesktopInputAllowed(target C.struct_ir_target_window, title string) error {
	if err := macSessionInputAllowed(); err != nil {
		return err
	}
	if C.ir_foreground_keeps_display_awake() != 0 {
		return macUnsupported("the foreground macOS application is keeping the display awake, possibly for playback or a presentation")
	}
	if C.ir_desktop_fullscreen() == 0 || C.ir_input_idle_for(C.double(fullscreenIdleThreshold().Seconds())) != 0 {
		return nil
	}
	if target.id != 0 {
		name := C.CString(title)
		defer C.free(unsafe.Pointer(name))
		if C.ir_keyboard_target(target, name) != 0 {
			return nil
		}
	}
	return macUnsupported("the foreground macOS window is full screen and the user was recently active")
}

func (b *darwinBackend) ValidateStandaloneLease() error {
	return macDesktopInputAllowed(C.struct_ir_target_window{}, "")
}

func (b *darwinBackend) verifyMacInputPoint(snap *CapturedSnapshot, screenX, screenY, imageX, imageY int) error {
	title := ""
	if snap.WindowHandle != 0 {
		title = snap.WindowTitle
	}
	current, err := b.Observe(protocol.GUIObserveParams{
		WindowTitle: title, MaxWidth: snap.ImageWidth, Format: strings.TrimPrefix(snap.ImageMime, "image/"), Quality: snap.jpegQuality,
	})
	if err != nil {
		return err
	}
	oldWindow, oldTitle := macInputTarget(snap, screenX, screenY, true)
	newWindow, newTitle := macInputTarget(current, screenX, screenY, true)
	if newWindow != oldWindow || newTitle != oldTitle || current.ScreenBounds != snap.ScreenBounds ||
		current.ImageWidth != snap.ImageWidth || current.ImageHeight != snap.ImageHeight {
		return protocol.StaleGUIRefError("the macOS screenshot geometry changed before input", nil)
	}
	before, _, oldErr := image.Decode(bytes.NewReader(snap.ImageBytes))
	after, _, newErr := image.Decode(bytes.NewReader(current.ImageBytes))
	if oldErr != nil || newErr != nil || !macPointUnchanged(before, after, imageX, imageY) {
		return protocol.StaleGUIRefError("the image at the requested macOS input point changed", nil)
	}
	return nil
}

func macPointUnchanged(before, after image.Image, x, y int) bool {
	bounds := before.Bounds()
	if after.Bounds() != bounds {
		return false
	}
	region := image.Rect(x-5, y-5, x+6, y+6).Intersect(bounds)
	if region.Empty() {
		return false
	}
	changed := 0
	for row := region.Min.Y; row < region.Max.Y; row++ {
		for col := region.Min.X; col < region.Max.X; col++ {
			r1, g1, b1, _ := before.At(col, row).RGBA()
			r2, g2, b2, _ := after.At(col, row).RGBA()
			if max(max(r1, r2)-min(r1, r2), max(g1, g2)-min(g1, g2), max(b1, b2)-min(b1, b2)) > 32*257 {
				changed++
			}
		}
	}
	return changed*10 < region.Dx()*region.Dy()*3
}

func (b *darwinBackend) ActCoordinate(snap *StoredSnapshot, x, y int, params protocol.GUIActParams, progress *textInputProgress, checkLease func() error) (err error) {
	if err := b.ValidateInput(snap, x, y, params); err != nil {
		return err
	}
	if err := macInputGuard(checkLease); err != nil {
		return err
	}
	pointed := params.X != nil && params.Y != nil
	target, windowTitle := macInputTarget(snap.Captured, x, y, pointed)
	var changes <-chan struct{}
	switch params.Action {
	case "click", "right_click", "double_click", "key", "scroll":
		var stop func()
		changes, stop = b.watchDesktopChanges(uint32(target.pid))
		defer stop()
	}
	title := C.CString(windowTitle)
	defer C.free(unsafe.Pointer(title))
	text := normalizeControlText(params.Text)
	multiline := strings.ContainsRune(text, '\n')
	var textArea unsafe.Pointer
	hitsWindow := func() bool {
		return C.ir_window_at(target, title, C.int(x), C.int(y)) != 0 && C.ir_usage_button_at(C.int(x), C.int(y)) == 0
	}
	activated := false
	defer func() {
		if activated && err != nil {
			err = partialGUIError(err, "the macOS target was brought forward before the action was interrupted", map[string]any{"activated": true})
		}
	}()
	if pointed {
		if !hitsWindow() && snap.Captured.WindowHandle != 0 && C.ir_keyboard_target(target, title) == 0 {
			if err := b.focusMacTarget(target, title, checkLease); err != nil {
				return err
			}
			activated = true
			visible, err := waitForMacInput(checkLease, hitsWindow, 350*time.Millisecond)
			if err != nil {
				return err
			}
			if !visible {
				return protocol.StaleGUIRefError("the input point remained covered after the macOS window was brought forward", nil)
			}
		}
		if !hitsWindow() {
			return protocol.StaleGUIRefError("the input point is covered or no longer belongs to the observed window", nil)
		}
		if err := b.verifyMacInputPoint(snap.Captured, x, y, *params.X, *params.Y); err != nil {
			return err
		}
		if !hitsWindow() {
			return protocol.StaleGUIRefError("the window at the macOS input point changed", nil)
		}
		if params.Action == "type" {
			var requireMultiline C.int
			if multiline {
				requireMultiline = 1
			}
			textArea = C.ir_ax_editable_at(target, title, C.int(x), C.int(y), requireMultiline)
			if textArea == nil && multiline {
				return macUnsupported("multiline typing requires a writable macOS text area")
			}
			defer C.ir_ax_free_text(textArea)
			if textArea == nil && utf8.RuneCountInString(text) > textMaxUnreadableRunes {
				return macUnreadableText(utf8.RuneCountInString(text))
			}
		}
	}
	if err := macInputGuard(checkLease); err != nil {
		return err
	}

	if action, ok := macMouseActions[params.Action]; ok {
		if action == C.IR_MOUSE_SCROLL {
			return macScroll(x, y, params.ScrollDelta, hitsWindow, checkLease, changes)
		}
		if action != C.IR_MOUSE_MOVE {
			C.ir_note_activation(target.pid)
		}
		takeMacChange(changes) // Ignore any focus changes from preparation.
		posted := C.ir_emit_mouse(action, C.int(x), C.int(y), 0)
		if posted < 0 {
			return protocol.OutcomeUnknownError("only part of the macOS mouse action was posted", nil)
		}
		if posted == 0 {
			if err := macInputGuard(checkLease); err != nil {
				return err
			}
			return macBusy()
		}
		if action != C.IR_MOUSE_MOVE {
			_, err := waitForMacInput(checkLease, macQuietAfterChange(changes), 150*time.Millisecond)
			return partialGUIError(err, "the macOS click was submitted before the desktop was interrupted", nil)
		}
		return nil
	}

	if params.Action == "focus" {
		return b.focusMacTarget(target, title, checkLease)
	}
	if (params.Action == "key" || !pointed) && (snap.Captured.WindowHandle != 0 || pointed) && C.ir_keyboard_target(target, title) == 0 {
		if err := b.focusMacTarget(target, title, checkLease); err != nil {
			return err
		}
		activated = true
		if pointed && !hitsWindow() {
			return protocol.StaleGUIRefError("the observed macOS window no longer owns the point after activation", nil)
		}
	}
	if params.Action == "type" && pointed {
		C.ir_note_activation(target.pid)
		posted := C.ir_emit_mouse(C.IR_MOUSE_CLICK, C.int(x), C.int(y), 0)
		if posted < 0 {
			return protocol.OutcomeUnknownError("only part of the macOS mouse click was posted", nil)
		}
		if posted == 0 {
			return macBusy()
		}
		if multiline {
			return macTypeMultiline(target, title, text, textArea, progress, checkLease)
		}
		defer func() {
			err = partialGUIError(err, "the macOS target was clicked before typing completed", map[string]any{"clicked_to_focus": true})
		}()
		if textArea != nil {
			focused, err := waitForMacInput(checkLease, func() bool { return C.ir_ax_text_target(target, title, textArea) != 0 }, 400*time.Millisecond)
			if err != nil {
				return err
			}
			if !focused {
				return protocol.StaleGUIRefError("macOS did not focus the clicked editor", nil)
			}
		}
		if err := awaitMacFocus(target, title, checkLease); err != nil {
			return partialGUIError(err, "the macOS click was submitted before keyboard focus could be confirmed", nil)
		}
	}
	if C.ir_keyboard_target(target, title) == 0 {
		return protocol.StaleGUIRefError("the observed macOS window does not have keyboard focus", nil)
	}
	if params.Action == "key" {
		key, flags, err := macKeyChord(params.Keys)
		if err != nil {
			return err
		}
		if err := macInputGuard(checkLease); err != nil {
			return err
		}
		takeMacChange(changes)
		if C.ir_emit_key(C.uint16_t(key), C.uint64_t(flags), nil, 0) == 0 {
			if err := macInputGuard(checkLease); err != nil {
				return err
			}
			return macBusy()
		}
		_, err = waitForMacInput(checkLease, macQuietAfterChange(changes), 200*time.Millisecond)
		return partialGUIError(err, "the macOS shortcut was submitted before the desktop was interrupted", nil)
	}

	progress.verification = protocol.GUITextUnavailable
	if !multiline {
		return macTypeSegment(target, title, text, textArea, false, progress, checkLease)
	}
	return macTypeMultiline(target, title, text, nil, progress, checkLease)
}

func (b *darwinBackend) focusMacTarget(target C.struct_ir_target_window, title *C.char, checkLease func() error) error {
	if err := macInputGuard(checkLease); err != nil {
		return err
	}
	if C.ir_keyboard_target(target, title) != 0 {
		return nil
	}
	if err := b.macActionError(C.ir_focus_target(target, title)); err != nil {
		return err
	}
	return partialGUIError(awaitMacFocus(target, title, checkLease), "macOS accepted a request to focus the target window", nil)
}

func macScroll(x, y, delta int, hitsWindow func() bool, checkLease func() error, changes <-chan struct{}) (err error) {
	xpos, ypos := C.int(x), C.int(y)
	pointerAt := func() bool { return C.ir_pointer_at(xpos, ypos) != 0 }
	if !pointerAt() {
		if C.ir_emit_mouse(C.IR_MOUSE_MOVE, xpos, ypos, 0) == 0 {
			if err := macInputGuard(checkLease); err != nil {
				return err
			}
			return macBusy()
		}
		defer func() {
			err = partialGUIError(err, "the macOS pointer was moved before scrolling completed", nil)
		}()
		positioned, err := waitForMacInput(checkLease, pointerAt, 120*time.Millisecond)
		if err != nil {
			return err
		}
		if !positioned {
			return protocol.OutcomeUnknownError("macOS did not confirm the pointer position for scrolling", nil)
		}
	}
	if !hitsWindow() || !pointerAt() {
		return protocol.StaleGUIRefError("the macOS scroll point is no longer on the observed window", nil)
	}
	if err := macInputGuard(checkLease); err != nil {
		return err
	}
	takeMacChange(changes)
	if C.ir_emit_mouse(C.IR_MOUSE_SCROLL, xpos, ypos, C.int(macScrollLines(delta))) == 0 {
		if err := macInputGuard(checkLease); err != nil {
			return err
		}
		return macBusy()
	}
	_, err = waitForMacInput(checkLease, macQuietAfterChange(changes), 100*time.Millisecond)
	return partialGUIError(err, "the macOS scroll event was submitted before the desktop was interrupted", nil)
}

func macScrollLines(delta int) int {
	// The protocol uses Windows wheel deltas. One detent (120) is three lines.
	if delta == 0 {
		return -3
	}
	const deltaPerLine = 40
	lines := min(250, max(-250, delta/deltaPerLine))
	if lines == 0 && delta < 0 {
		return -1
	}
	if lines == 0 {
		return 1
	}
	return lines
}

func macTextExpectation(target C.struct_ir_target_window, title *C.char, text string, multiline bool, previous unsafe.Pointer) unsafe.Pointer {
	typed := C.CString(text)
	defer C.free(unsafe.Pointer(typed))
	var requireTextArea C.int
	if multiline {
		requireTextArea = 1
	}
	return C.ir_ax_expected_text(target, title, typed, requireTextArea, previous)
}

func macTypeMultiline(target C.struct_ir_target_window, title *C.char, text string, clickedArea unsafe.Pointer, progress *textInputProgress, checkLease func() error) error {
	var field unsafe.Pointer
	deadline := time.Now().Add(400 * time.Millisecond)
	for {
		if err := macInputGuard(checkLease); err != nil {
			if clickedArea != nil {
				var details map[string]any
				if rpc, ok := err.(*protocol.RPCError); ok {
					details = rpc.Details
				}
				return protocol.OutcomeUnknownError("the Mac click was posted before text input was interrupted", details)
			}
			return err
		}
		field = macTextExpectation(target, title, "\n", true, clickedArea)
		if field != nil {
			break
		}
		if clickedArea == nil {
			return macUnsupported("multiline typing requires a writable macOS text area with readable text and selection")
		}
		if !time.Now().Before(deadline) {
			return protocol.OutcomeUnknownError("the Mac click was posted but focus in the clicked text area could not be verified", nil)
		}
		time.Sleep(20 * time.Millisecond)
	}
	defer C.ir_ax_free_text(field)
	for {
		line, rest, newline := strings.Cut(text, "\n")
		if line != "" {
			if err := macTypeSegment(target, title, line, field, true, progress, checkLease); err != nil {
				return err
			}
		}
		if !newline {
			return nil
		}
		if err := macTypeSegment(target, title, "\n", field, true, progress, checkLease); err != nil {
			return err
		}
		text = rest
	}
}

func macTypeSegment(target C.struct_ir_target_window, title *C.char, text string, field unsafe.Pointer, multiline bool, progress *textInputProgress, checkLease func() error) error {
	runes := []rune(text)
	if len(runes) == 0 {
		count := progress.injected
		progress.confirmed = &count
		progress.verification = protocol.GUITextSettled
		return nil
	}
	for offset := 0; offset < len(runes); {
		end := min(offset+textMaxInFlightRunes, len(runes))
		chunk := runes[offset:end]
		expected := macTextExpectation(target, title, string(chunk), multiline, field)
		if expected == nil && (multiline || field != nil) {
			return macPartialText(macUnsupported("the macOS editor could not be verified before typing"), progress)
		}
		if expected == nil && len(runes) > textMaxUnreadableRunes {
			return macUnreadableText(len(runes))
		}
		keep := field == nil && expected != nil
		if keep {
			field = expected
			defer C.ir_ax_free_text(field)
		}
		err := macTypeChunk(target, title, chunk, field, expected, progress, checkLease)
		if !keep {
			C.ir_ax_free_text(expected)
		}
		if err != nil {
			return err
		}
		offset = end
	}
	return nil
}

func macTypeChunk(target C.struct_ir_target_window, title *C.char, runes []rune, field, expected unsafe.Pointer, progress *textInputProgress, checkLease func() error) error {
	started := progress.injected
	if expected != nil {
		progress.verification = protocol.GUITextPending
	}
	readback := func() bool {
		var matching C.int
		if C.ir_ax_verify_text(target, title, expected, &matching) != 0 {
			count := progress.injected
			progress.confirmed = &count
			progress.verification = protocol.GUITextSettled
			return true
		}
		if matching >= 0 {
			count := started + min(int(matching), progress.injected-started)
			progress.confirmed = &count
		}
		return false
	}
	for _, r := range runes {
		if err := macInputGuard(checkLease); err != nil {
			return macPartialText(err, progress)
		}
		if !progress.leaseExpires.IsZero() && time.Until(progress.leaseExpires) <= 150*time.Millisecond {
			if expected != nil && progress.injected > started {
				readback()
			}
			return macPartialText(protocol.NewError(protocol.ErrCapabilityUnavailable, false, protocol.SideEffectNone,
				"the macOS input lease reached its text time limit", "Re-observe the editor, or use set_text for longer input.", nil), progress)
		}
		valid := C.int(0)
		if field != nil {
			valid = C.ir_ax_text_target(target, title, field)
		} else {
			valid = C.ir_keyboard_target(target, title)
		}
		if valid == 0 {
			return macPartialText(protocol.StaleGUIRefError("the macOS keyboard target changed while typing", nil), progress)
		}
		key := C.uint16_t(0)
		var characters []uint16
		if r == '\n' {
			key = 36
		} else {
			characters = utf16.Encode([]rune{r})
		}
		var chars *C.uint16_t
		if len(characters) > 0 {
			chars = (*C.uint16_t)(unsafe.Pointer(&characters[0]))
		}
		if C.ir_emit_key(key, 0, chars, C.size_t(len(characters))) == 0 {
			if err := macInputGuard(checkLease); err != nil {
				return macPartialText(err, progress)
			}
			return macPartialText(macBusy(), progress)
		}
		progress.injected++
	}
	if expected == nil {
		_, err := waitForMacInput(checkLease, nil, 75*time.Millisecond)
		return macPartialText(err, progress)
	}
	settled, err := waitForMacInput(checkLease, readback, 250*time.Millisecond)
	if err != nil {
		return macPartialText(err, progress)
	}
	if settled {
		return nil
	}
	reason := "the latest text could not be verified in the macOS editor"
	if len(runes) == 1 && runes[0] == '\n' {
		reason = "the newline could not be verified in the macOS text area"
	}
	return macPartialText(protocol.OutcomeUnknownError(reason, nil), progress)
}

func macUnreadableText(runes int) error {
	return protocol.NewError(protocol.ErrCapabilityUnavailable, false, protocol.SideEffectNone,
		"long keyboard input requires a readable target control", "Use the set_text control action or choose a readable editor.",
		map[string]any{"text_runes_requested": runes, "text_verification": protocol.GUITextUnavailable})
}

func macPartialText(err error, progress *textInputProgress) error {
	if err == nil || progress.injected == 0 {
		return err
	}
	details := map[string]any{"text_runes_injected": progress.injected, "text_verification": progress.verification}
	if progress.confirmed != nil {
		details["text_runes_confirmed"] = *progress.confirmed
	}
	if rpc, ok := err.(*protocol.RPCError); ok {
		if rpc.Details["human_yielded"] == true {
			details["human_yielded"] = true
		}
		if rpc.Code == protocol.ErrOutcomeUnknown {
			return protocol.OutcomeUnknownError(rpc.Message, details)
		}
	}
	return protocol.OutcomeUnknownError("part of the macOS text was posted. Re-observe the field before continuing", details)
}

func awaitMacFocus(target C.struct_ir_target_window, title *C.char, checkLease func() error) error {
	focused, err := waitForMacInput(checkLease, func() bool { return C.ir_keyboard_target(target, title) != 0 }, 500*time.Millisecond)
	if err != nil || focused {
		return err
	}
	return protocol.OutcomeUnknownError("macOS did not focus the observed window", nil)
}

func waitForMacInput(checkLease func() error, ready func() bool, duration time.Duration) (bool, error) {
	return waitForMacCondition(func() error { return macInputGuard(checkLease) }, ready, duration)
}

func waitForMacCondition(guard func() error, ready func() bool, duration time.Duration) (bool, error) {
	deadline := time.Now().Add(duration)
	for {
		if err := guard(); err != nil {
			return false, err
		}
		if ready != nil && ready() {
			return true, nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false, nil
		}
		time.Sleep(min(remaining, 15*time.Millisecond))
	}
}

var macKeys = map[string]uint16{
	"A": 0, "B": 11, "C": 8, "D": 2, "E": 14, "F": 3, "G": 5, "H": 4, "I": 34, "J": 38, "K": 40,
	"L": 37, "M": 46, "N": 45, "O": 31, "P": 35, "Q": 12, "R": 15, "S": 1, "T": 17, "U": 32, "V": 9,
	"W": 13, "X": 7, "Y": 16, "Z": 6, "0": 29, "1": 18, "2": 19, "3": 20, "4": 21, "5": 23,
	"6": 22, "7": 26, "8": 28, "9": 25, "ENTER": 36, "RETURN": 36, "TAB": 48, "SPACE": 49, "BACKSPACE": 51,
	"ESC": 53, "ESCAPE": 53, "DELETE": 117, "HOME": 115, "END": 119, "PAGEUP": 116, "PAGEDOWN": 121,
	"LEFT": 123, "RIGHT": 124, "DOWN": 125, "UP": 126, "F1": 122, "F2": 120, "F3": 99, "F4": 118,
	"F5": 96, "F6": 97, "F7": 98, "F8": 100, "F9": 101, "F10": 109, "F11": 103, "F12": 111,
}

func macKeyChord(chord string) (uint16, uint64, error) {
	var key uint16
	var flags uint64
	haveKey := false
	for _, part := range strings.Split(strings.ToUpper(chord), "+") {
		switch token := strings.TrimSpace(part); token {
		case "CTRL", "CONTROL":
			flags |= C.kCGEventFlagMaskControl
		case "ALT", "OPTION":
			flags |= C.kCGEventFlagMaskAlternate
		case "CMD", "COMMAND", "META", "WIN":
			flags |= C.kCGEventFlagMaskCommand
		case "SHIFT":
			flags |= C.kCGEventFlagMaskShift
		default:
			code, ok := macKeys[token]
			if !ok || haveKey {
				return 0, 0, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "invalid macOS key chord: "+chord, "", nil)
			}
			key, haveKey = code, true
		}
	}
	if !haveKey {
		return 0, 0, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "a macOS key chord requires a base key", "", nil)
	}
	return key, flags, nil
}
