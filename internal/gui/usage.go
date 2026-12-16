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
	w.leaseMu.Lock()
	defer w.leaseMu.Unlock()

	w.mu.Lock()
	id, blocked := w.usageID, w.usageBlocked
	w.mu.Unlock()
	if (requestedID != "" && requestedID != id) || (blocked && (!explicit || id != "")) {
		return "", desktopUsageEnded()
	}
	if id == "" {
		if capability := w.captureCapability(); capability.State != protocol.CapAvailable {
			return "", protocol.CapabilityUnavailableError("gui_observe", capability)
		}
		id = uuid.NewString()
		if w.desktopMode() == "child" {
			id = childPrefix + id
		}
		w.mu.Lock()
		w.usageID, w.usageBlocked = id, false
		w.mu.Unlock()
		if err := w.backend.StartUsage(func() { w.endUsage(id, true) }); err != nil {
			w.mu.Lock()
			w.usageID, w.usageBlocked = "", blocked
			w.mu.Unlock()
			return "", protocol.CapabilityUnavailableError("gui_observe", protocol.CapabilityStatus{
				State: protocol.CapPermissionRequired, Reason: err.Error(),
			})
		}
	}
	w.usageDeadline = time.Now().Add(w.usageTimeout)
	if w.usageTimer != nil {
		w.usageTimer.Stop()
	}
	w.usageTimer = time.AfterFunc(w.usageTimeout, func() {
		w.leaseMu.Lock()
		defer w.leaseMu.Unlock()
		if !time.Now().Before(w.usageDeadline) {
			w.stopUsage(id)
		}
	})
	return id, nil
}

func (w *Worker) endUsage(id string, byUser bool) {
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
	w.stopUsage(id)
}

// stopUsage is called under leaseMu.
func (w *Worker) stopUsage(id string) {
	w.mu.Lock()
	if w.usageID == "" || (id != "" && w.usageID != id) {
		w.mu.Unlock()
		return
	}
	w.usageID = ""
	w.sessionEpoch = uuid.NewString()
	clear(w.snapshots)
	w.mu.Unlock()
	if w.usageTimer != nil {
		w.usageTimer.Stop()
		w.usageTimer = nil
	}
	w.stopLease(0, "")
	w.backend.StopUsage()
}
