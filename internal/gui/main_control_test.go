package gui

import (
	"testing"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

type testMainDesktop struct{ mockNoticeBackend }

func (*testMainDesktop) desktopMode() string { return "background" }
func (b *testMainDesktop) SetBackgroundValue(_ *StoredSnapshot, p protocol.GUIActParams, guard func() error) error {
	if err := guard(); err != nil {
		return err
	}
	b.controlText = p.Text
	return nil
}

func TestMainDesktopAutomaticAndBackgroundOnly(t *testing.T) {
	b := &testMainDesktop{}
	w := NewWorker(b, nil)
	defer w.shutdownUsage()
	observe := func(id string) *protocol.GUIObserveResult {
		t.Helper()
		o, _, err := w.Observe(protocol.GUIObserveParams{UsageID: id, WindowTitle: "Test", IncludeControls: true})
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	act := func(o *protocol.GUIObserveResult, real bool) error {
		t.Helper()
		x, y := 12, 34
		_, _, err := w.Act(protocol.GUIActParams{SnapshotID: o.SnapshotID, Action: "click", X: &x, Y: &y, AllowRealInput: real})
		return err
	}
	first := observe("")
	n := b.notice
	if !first.MainControlAllowed || n.onMainControl == nil || act(first, false) == nil || b.leaseStarts != 0 {
		t.Fatal("automatic mode requires explicit input opt-in")
	}
	if _, _, err := w.Act(protocol.GUIActParams{SnapshotID: first.SnapshotID, Action: "set_text", ControlRef: "c1", Text: "ok"}); err != nil || b.controlText != "ok" || b.leaseStarts != 0 {
		t.Fatalf("ordinary background edit failed: %v", err)
	}
	if err := act(first, true); err != nil || b.leaseStarts != 1 || b.lastClickX == 0 {
		t.Fatalf("automatic input failed: %v", err)
	}
	n.onMainControl(false)
	if w.Status().MainControlAllowed || act(first, true) == nil || act(observe(first.UsageID), true) == nil {
		t.Fatal("background-only mode allowed input")
	}
	n.onMainControl(true)
	if !w.Status().MainControlAllowed || act(first, true) == nil {
		t.Fatal("grant did not invalidate old snapshot")
	}
	if _, err := w.AcquireLease(protocol.GUILeaseParams{}); err == nil {
		t.Fatal("accepted anonymous main desktop lease")
	}
	fresh := observe(first.UsageID)
	if !fresh.MainControlAllowed || fresh.SessionEpoch == first.SessionEpoch || act(fresh, false) == nil {
		t.Fatal("expected fresh snapshot and explicit opt-in")
	}
	if err := act(fresh, true); err != nil || b.leaseStarts != 2 || b.lastClickX == 0 {
		t.Fatalf("approved click: %v", err)
	}
	if _, _, err := w.Act(protocol.GUIActParams{SnapshotID: fresh.SnapshotID, Action: "key", Keys: "ENTER", AllowRealInput: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.AcquireLease(protocol.GUILeaseParams{UsageID: first.UsageID}); err != nil {
		t.Fatal(err)
	}
	n.onMainControl(false)
	if w.Status().MainControlAllowed || act(fresh, true) == nil {
		t.Fatal("stale input after revoke")
	}
	w.ReleaseLease()
	for _, mode := range []string{"paused", "takeover"} {
		n.onMainControl(true)
		n.toggleHold(mode)
		n.onMainControl(true)
		n.toggleHold(mode)
		if w.Status().MainControlAllowed || act(observe(first.UsageID), true) == nil {
			t.Fatalf("grant survived %s", mode)
		}
	}
	n.onMainControl(true)
	n.onMainControl(false)
	if err := w.endUsage(first.UsageID, false); err != nil {
		t.Fatal(err)
	}
	next := observe("")
	n.onMainControl(true)
	if next.UsageID == first.UsageID || w.Status().MainControlAllowed || act(next, true) == nil {
		t.Fatal("a new use or a stale local callback bypassed background-only mode")
	}
}

func TestControlUnavailableOnOtherNotices(t *testing.T) {
	b := &mockNoticeBackend{}
	w := NewWorker(b, nil)
	defer w.shutdownUsage()
	if _, err := w.useDesktop("", true); err != nil {
		t.Fatal(err)
	}
	if b.notice.onMainControl != nil || b.notice.view().mainDesktop {
		t.Fatal("main control on another desktop")
	}
}

type revokeWhileWaiting struct{ testMainDesktop }

func (b *revokeWhileWaiting) WaitForIdle(checkUse func() error) error {
	b.notice.onMainControl(false)
	return checkUse()
}

func TestMainControlRevokedWhileWaitingForIdle(t *testing.T) {
	b := &revokeWhileWaiting{}
	w := NewWorker(b, nil)
	defer w.shutdownUsage()
	id, err := w.useDesktop("", true)
	if err != nil {
		t.Fatal(err)
	}
	snap, _, err := w.Observe(protocol.GUIObserveParams{UsageID: id})
	if err != nil || !snap.MainControlAllowed {
		t.Fatalf("expected approved capture: %v", err)
	}
	_, _, err = w.Act(protocol.GUIActParams{
		SnapshotID: snap.SnapshotID, Action: "key", Keys: "ENTER", AllowRealInput: true,
	})
	if err == nil || b.leaseStarts != 0 || w.Status().MainControlAllowed {
		t.Fatal("pending input survived local revocation")
	}
}
