//go:build windows

package gui

import (
	"errors"
	"time"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

var (
	procShowWindowAsync = user32DLL.NewProc("ShowWindowAsync")
	procIsZoomed        = user32DLL.NewProc("IsZoomed")
)

func (b *windowsBackend) ValidateControl(snap *StoredSnapshot, params protocol.GUIActParams) error {
	target := rootWindow(snapshotTarget(snap))
	if err := desktopTargetAvailable(target, params.Action == "restore" || params.Action == "maximize"); err != nil {
		return err
	}
	if err := b.checkUIPI(target); err != nil {
		return err
	}
	foreground, _, _ := procGetForegroundWindow.Call()
	if rootWindow(foreground) == target {
		return nil
	}
	return b.foregroundPermission(foreground)
}

func (b *windowsBackend) ActControl(snap *StoredSnapshot, ctrl *StoredControl, params protocol.GUIActParams, checkLease func() error) (string, error) {
	windowAction := params.Action == "restore" || params.Action == "maximize"
	textAction := params.Action == "set_text" || params.Action == "type"
	protected := windowAction || textAction || params.Action == "invoke" || params.Action == "click"
	if !protected {
		return b.actControl(snap, ctrl, params, func() error { return nil })
	}
	lease, guard := b.inputLeaseGuard(checkLease)
	if err := guard(); err != nil {
		return "", err
	}
	target := rootWindow(snapshotTarget(snap))
	called := false
	beforeCall := func() error {
		if err := b.ValidateSnapshotStillValid(snap); err != nil {
			return err
		}
		if err := b.ValidateControl(snap, params); err != nil {
			return err
		}
		if err := guard(); err != nil {
			return err
		}
		if err := lease.checkControlTarget(target); err != nil {
			return err
		}
		if lease.control.Load() == nil {
			previous := previousApplicationWindow(target)
			if touched := lease.activated.Load(); touched != 0 {
				if touched != target && !windowRelatedTo(touched, target) {
					return protocol.StaleGUIRefError("release the current desktop lease before using another application", nil)
				}
				if touched == target {
					previous = lease.previousWindow.Load()
				}
			}
			lease.control.Store(&desktopControlBaseline{
				target: target, previousWindow: previous, existingRelated: visibleRelatedWindows(target),
			})
		}
		if err := guard(); err != nil {
			return err
		}
		lease.input.beginControlAction()
		called = true
		return nil
	}
	var mechanism string
	var err error
	if windowAction {
		mechanism, err = b.changeWindowState(target, params.Action, lease.input, beforeCall, guard)
	} else {
		mechanism, err = b.actControl(snap, ctrl, params, beforeCall)
	}
	if called {
		lease.input.enterControlSettle()
		defer lease.input.endControlAction()
		// Control providers can queue work, such as opening a dialog or moving focus,
		// after returning. Keep monitoring briefly before the caller restores the desktop.
		settleWait := 200 * time.Millisecond
		if textAction {
			settleWait = 50 * time.Millisecond
		}
		settleErr := waitWhileLeased(guard, settleWait)
		if err == nil && settleErr != nil {
			err = partialGUIError(settleErr, "the control was invoked before the desktop was interrupted", nil)
		}
	}
	return mechanism, err
}

func (b *windowsBackend) changeWindowState(target uintptr, action string, monitor *desktopInputMonitor, beforeCall, guard func() error) (string, error) {
	const showMaximized, showRestore = 3, 9
	command := uintptr(showRestore)
	wasMinimized := isWindowMinimized(target)
	matches := func() bool {
		zoomed, _, _ := procIsZoomed.Call(target)
		if isWindowMinimized(target) {
			return false
		}
		if action == "maximize" {
			return zoomed != 0
		}
		return wasMinimized || zoomed == 0
	}
	if matches() {
		return "window_api", nil
	}
	if action == "maximize" {
		command = showMaximized
	}
	if err := beforeCall(); err != nil {
		return "", err
	}
	accepted, _, _ := procShowWindowAsync.Call(target, command)
	monitor.enterControlSettle()
	if accepted == 0 {
		return "", protocol.OutcomeUnknownError("Windows did not accept the window-state request", nil)
	}
	if err := waitForActivation(matches, guard, 350*time.Millisecond); err != nil {
		if errors.Is(err, errForegroundTimeout) {
			return "", protocol.OutcomeUnknownError("the requested window state could not be verified", nil)
		}
		return "", partialGUIError(err, "the window-state request was queued before the desktop was interrupted", nil)
	}
	return "window_api", nil
}

func (b *windowsBackend) inputLeaseGuard(checkLease func() error) (*desktopLease, func() error) {
	b.mu.Lock()
	lease := b.hookState
	b.mu.Unlock()
	return lease, func() error {
		if lease == nil || checkLease == nil {
			return protocol.StaleGUIRefError("the desktop lease has ended", nil)
		}
		if !lease.input.check() || lease.yieldReason.Load() != nil || lease.initialInput != lease.input.state.lastPhysical.Load() {
			return protocol.StaleGUIRefError("physical input or an unverified input monitor interrupted the desktop lease", map[string]any{"human_yielded": true})
		}
		return checkLease()
	}
}
