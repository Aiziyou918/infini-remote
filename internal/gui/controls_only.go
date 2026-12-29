package gui

import (
	"strings"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// Separate entry point so an unsupported backend cannot silently take a
// screenshot, including when a wait or an action refreshes its snapshot.
type controlsBackend interface {
	controlsCapability(input bool) protocol.CapabilityStatus
	observeControls(windowTitle string) (*CapturedSnapshot, error)
}

func (w *Worker) controlsCapability(input bool) protocol.CapabilityStatus {
	if b, ok := w.backend.(controlsBackend); ok {
		return b.controlsCapability(input)
	}
	return protocol.CapabilityStatus{State: protocol.CapUnsupported, Reason: "controls_only requires a native macOS desktop worker"}
}

// A control reference addresses a native provider, not the pointer. Explicit
// lease requests still reserve input for the caller's follow-up actions.
func directControl(p protocol.GUIActParams) bool {
	if p.ControlRef == "" || p.X != nil || p.Y != nil || p.LeaseDurationMs != 0 {
		return false
	}
	switch p.Action {
	case "invoke", "click", "set_text", "type":
		return true
	}
	return false
}

func backgroundValueOnly(p protocol.GUIActParams) bool {
	return directControl(p) && p.Action == "set_text" && !p.AllowRealInput
}

func (w *Worker) checkControlCapability() error {
	if _, ok := w.backend.(controlsBackend); !ok {
		return w.checkInputCapability()
	}
	if status := w.controlsCapability(true); status.State != protocol.CapAvailable {
		return protocol.CapabilityUnavailableError("gui_controls_input", status)
	}
	return nil
}

func (w *Worker) checkObservation(p protocol.GUIObserveParams) error {
	if p.ControlsOnly {
		if err := p.ValidateControlsOnly(); err != nil {
			return err
		}
		if status := w.controlsCapability(false); status.State != protocol.CapAvailable {
			return protocol.CapabilityUnavailableError("gui_controls", status)
		}
	} else if status := w.captureCapability(); status.State != protocol.CapAvailable {
		return protocol.CapabilityUnavailableError("gui_observe", status)
	}
	return nil
}

func validateControlsOnlyAction(p protocol.GUIActParams) error {
	if (p.Action != "invoke" && p.Action != "set_text") || strings.TrimSpace(p.ControlRef) == "" ||
		p.AllowRealInput || p.X != nil || p.Y != nil || p.Keys != "" || p.ScrollDelta != 0 || p.LeaseDurationMs != 0 {
		return protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone,
			"controls_only accepts only invoke and set_text with a control_ref", "Omit coordinates, keyboard input and lease options.", nil)
	}
	return nil
}

func (w *Worker) observeTarget(p protocol.GUIObserveParams) (*CapturedSnapshot, error) {
	if !p.ControlsOnly {
		return w.backend.Observe(p)
	}
	b, ok := w.backend.(controlsBackend)
	if !ok {
		return nil, protocol.CapabilityUnavailableError("gui_controls", w.controlsCapability(false))
	}
	s, err := b.observeControls(p.WindowTitle)
	if err != nil {
		return nil, err
	}
	if s == nil || s.WindowHandle == 0 || s.WindowProcessID == 0 || s.WindowMinimized || len(s.ImageBytes) > 0 {
		return nil, protocol.StaleGUIRefError("invalid Accessibility window observation", nil)
	}
	return s, nil
}
