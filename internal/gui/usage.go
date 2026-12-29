package gui

import (
	"time"

	"github.com/google/uuid"
	"github.com/infini-remote/infini-remote/pkg/protocol"
)

const desktopUsageTimeout = 2 * time.Minute

func desktopUsageEnded() error {
	return protocol.NewError(protocol.ErrCapabilityUnavailable, false, protocol.SideEffectNone,
		"desktop use has ended", "Explicitly begin desktop use again, then obtain a new snapshot.", nil)
}

func (w *Worker) useDesktop(requestedID string, explicit bool) (string, error) {
	return w.useDesktopFor(requestedID, explicit, false)
}

func (w *Worker) useDesktopFor(requestedID string, explicit, controlsOnly bool) (string, error) {
	w.leaseMu.Lock()
	defer w.leaseMu.Unlock()

	w.mu.Lock()
	id, blocked := w.usageID, w.usageBlocked
	held := w.heldLocked()
	w.mu.Unlock()
	if held {
		return "", localHoldError()
	}
	if (requestedID != "" && requestedID != id) || (blocked && (!explicit || id != "")) {
		return "", desktopUsageEnded()
	}
	if id == "" {
		if controlsOnly {
			if capability := w.controlsCapability(false); capability.State != protocol.CapAvailable {
				return "", protocol.CapabilityUnavailableError("gui_controls", capability)
			}
		} else if capability := w.captureCapability(); capability.State != protocol.CapAvailable &&
			!(explicit && w.controlsCapability(false).State == protocol.CapAvailable) {
			return "", protocol.CapabilityUnavailableError("gui_observe", capability)
		}
		id = uuid.NewString()
		if w.desktopMode() == "child" {
			id = childPrefix + id
		}
		w.mu.Lock()
		w.usageID, w.usageBlocked = id, false
		w.humanYielded, w.yieldReason = false, ""
		w.mu.Unlock()
		end := func() { w.endUsage(id, true) }
		var err error
		if local, ok := w.backend.(noticeBackend); ok {
			n := newNotice(end)
			n.onHold = func(mode string) { w.setLocalHold(id, mode) }
			if w.desktopMode() == "background" {
				n.state.mainDesktop = true
				n.onMainControl = func(allow bool) { w.setMainControl(id, allow) }
			}
			w.mu.Lock()
			n.state.mainControl = n.state.mainDesktop && !w.backgroundOnly
			w.notice = n
			w.mu.Unlock()
			err = local.startNotice(n)
			if err == nil {
				go n.preview(w.backend)
			} else {
				n.close()
			}
		} else {
			err = w.backend.StartUsage(end)
		}
		if err != nil {
			w.mu.Lock()
			w.notice = nil
			w.usageID, w.usageBlocked = "", blocked
			w.mu.Unlock()
			return "", protocol.CapabilityUnavailableError("gui_observe", protocol.CapabilityStatus{
				State: protocol.CapPermissionRequired, Reason: err.Error(),
			})
		}
	}
	if controlsOnly {
		w.mu.Lock()
		if w.notice != nil {
			w.notice.beginControlsOnly()
		}
		w.mu.Unlock()
	}
	w.scheduleExpiry(id)
	return id, nil
}

func (w *Worker) scheduleExpiry(id string) {
	w.usageDeadline = time.Now().Add(w.usageTimeout)
	if w.usageTimer != nil {
		w.usageTimer.Stop()
	}
	w.usageTimer = time.AfterFunc(w.usageTimeout, func() {
		w.leaseMu.Lock()
		defer w.leaseMu.Unlock()
		if !time.Now().Before(w.usageDeadline) {
			w.mu.Lock()
			held := w.usageID == id && w.heldLocked()
			w.mu.Unlock()
			if held {
				w.scheduleExpiry(id)
				return
			}
			w.stopUsage(id)
		}
	})
}

func (w *Worker) shutdownUsage() {
	w.leaseMu.Lock()
	defer w.leaseMu.Unlock()
	w.stopUsage("")
}

func (w *Worker) endUsage(id string, byUser bool) error {
	if byUser {
		// Fence new observations and actions even if a lease is waiting for idle.
		w.mu.Lock()
		if w.usageID == id {
			w.usageBlocked = true
		}
		w.mu.Unlock()
	}
	w.leaseMu.Lock()
	defer w.leaseMu.Unlock()
	w.mu.Lock()
	held := w.heldLocked()
	w.mu.Unlock()
	if held && !byUser {
		return localHoldError()
	}
	w.stopUsage(id)
	return nil
}

// stopUsage is called under leaseMu.
func (w *Worker) stopUsage(id string) {
	w.mu.Lock()
	if w.usageID == "" || (id != "" && w.usageID != id) {
		w.mu.Unlock()
		return
	}
	w.usageID = ""
	if w.notice != nil {
		w.notice.close()
		w.notice = nil
	}
	w.invalidateSnapshotsLocked()
	w.mu.Unlock()
	if w.usageTimer != nil {
		w.usageTimer.Stop()
		w.usageTimer = nil
	}
	w.stopLease(0, "")
	w.backend.StopUsage()
}
