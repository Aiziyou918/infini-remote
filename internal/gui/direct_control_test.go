package gui

import (
	"testing"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

type directTestBackend struct {
	testMainDesktop
	controlErr   error
	beforeSubmit func()
	waits        int
}

func (b *directTestBackend) WaitForIdle(check func() error) error {
	b.waits++
	return b.mockGUIBackend.WaitForIdle(check)
}

func (b *directTestBackend) ActControl(s *StoredSnapshot, c *StoredControl, p protocol.GUIActParams, guard func() error) (string, error) {
	if b.beforeSubmit != nil {
		b.beforeSubmit()
	}
	if b.controlErr != nil {
		return "", b.controlErr
	}
	return b.mockGUIBackend.ActControl(s, c, p, guard)
}

func TestMainDesktopDirectControlsAndFallback(t *testing.T) {
	b := &directTestBackend{}
	b.recentInput = true
	w := NewWorker(b, nil)
	defer w.shutdownUsage()
	batch := newTestBatch(t, w, false)
	batch.Actions = []protocol.GUIActParams{
		{Action: "invoke", ControlRef: "c1"},
		{Action: "click", ControlRef: "c1", AllowRealInput: true},
		{Action: "set_text", ControlRef: "c1", Text: "ok"},
	}
	out, err := w.batch(t.Context(), batch)
	if err != nil || out.Result.Completed != 3 || b.invocations != 2 || b.controlText != "ok" || b.waits != 0 || b.leaseStarts != 0 {
		t.Fatalf("control batch required input: %+v %v", out, err)
	}
	p := protocol.GUIActParams{Action: "invoke", ControlRef: "c1", SnapshotID: batch.SnapshotID}
	unsupported := protocol.CapabilityUnavailableError("gui_input", protocol.CapabilityStatus{State: protocol.CapUnsupported})
	b.controlErr = unsupported
	if _, _, err := w.Act(p); err != unsupported || b.waits != 0 {
		t.Fatal("unrequested fallback")
	}
	p.AllowRealInput = true
	for _, failure := range []error{
		protocol.CapabilityUnavailableError("gui_input", protocol.CapabilityStatus{State: protocol.CapPermissionRequired}),
		protocol.OutcomeUnknownError("provider did not confirm", nil),
		partialGUIError(unsupported, "already submitted", nil),
		protocol.StaleGUIRefError("control changed", nil),
	} {
		b.controlErr = failure
		if _, _, err := w.Act(p); err != failure || b.waits != 0 {
			t.Fatalf("retried unsafe error: %v", err)
		}
	}
	b.controlErr = unsupported
	if _, _, err := w.Act(p); err == nil || b.waits != 1 || b.leaseStarts != 0 || b.lastClickX != 0 {
		t.Fatal("fallback ignored busy desktop")
	}
	b.recentInput = false
	got, _, err := w.Act(p)
	if err != nil || !got.UsedRealInput || b.lastClickX == 0 || b.leaseStarts != 1 || w.Status().Active {
		t.Fatalf("fallback not leased: %+v %v", got, err)
	}
}

func TestDirectControlRechecksConsentAtSubmission(t *testing.T) {
	for _, mode := range []string{"paused", "takeover", "background-only", "resumed"} {
		t.Run(mode, func(t *testing.T) {
			b := &directTestBackend{}
			w := NewWorker(b, nil)
			defer w.shutdownUsage()
			batch := newTestBatch(t, w, false)
			b.beforeSubmit = func() {
				switch mode {
				case "background-only":
					b.notice.onMainControl(false)
				case "resumed":
					b.notice.toggleHold("paused")
					b.notice.toggleHold("paused")
				default:
					b.notice.toggleHold(mode)
				}
			}
			p := protocol.GUIActParams{Action: "invoke", ControlRef: "c1", AllowRealInput: true, SnapshotID: batch.SnapshotID}
			if _, _, err := w.Act(p); err == nil || b.invocations != 0 || b.waits != 0 {
				t.Fatal("stale control submitted")
			}
			if mode == "background-only" {
				fresh := newTestBatch(t, w, false)
				fresh.Actions[1] = protocol.GUIActParams{Action: "invoke", ControlRef: "c1"}
				if _, err := w.batch(t.Context(), fresh); err == nil || b.controlText != "" {
					t.Fatal("batch bypassed background-only preflight")
				}
				p.SnapshotID = fresh.SnapshotID
				p.AllowRealInput = false
				if _, _, err := w.Act(p); err == nil || b.invocations != 0 {
					t.Fatal("background-only allowed Invoke")
				}
			}
		})
	}
}

type controlWithoutPointer struct{ batchBackend }

func (*controlWithoutPointer) inputCapability() protocol.CapabilityStatus {
	return protocol.CapabilityStatus{State: protocol.CapPermissionRequired, Reason: "pointer disabled"}
}

func TestControlCapabilityIndependentOfPointer(t *testing.T) {
	for _, only := range []bool{true, false} {
		b := &controlWithoutPointer{}
		b.recentInput = true
		w := NewWorker(b, nil)
		defer w.shutdownUsage()
		p := newTestBatch(t, w, only)
		if _, err := w.batch(t.Context(), p); err != nil || b.controlText != "second" || b.leaseStarts != 0 {
			t.Fatalf("controls_only=%t: %v", only, err)
		}
		if _, err := w.AcquireLease(protocol.GUILeaseParams{}); err == nil {
			t.Fatal("AX granted pointer access")
		}
	}
}
