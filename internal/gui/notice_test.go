package gui

import (
	"testing"
	"time"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

type mockNoticeBackend struct {
	mockGUIBackend
	notice *usageNotice
}

func (m *mockNoticeBackend) startNotice(n *usageNotice) error {
	m.notice = n
	return m.StartUsage(n.onEnd)
}

type frameBackend struct {
	mockGUIBackend
	frame  CapturedSnapshot
	calls  int
	params protocol.GUIObserveParams
}

func (b *frameBackend) Observe(p protocol.GUIObserveParams) (*CapturedSnapshot, error) {
	b.params = p
	b.calls++
	return &b.frame, nil
}

func TestLocalNoticePreviewFollowsOnlyObservedTarget(t *testing.T) {
	n := newNotice(nil)
	defer n.close()
	frame := CapturedSnapshot{WindowHandle: 42, WindowProcessID: 88, macGeneration: 7, ImageBytes: []byte("old")}
	n.observed(&StoredSnapshot{Captured: &frame, observeParams: protocol.GUIObserveParams{WindowTitle: "test", IncludeControls: true}})
	b := &frameBackend{frame: frame}
	n.refreshFrame(b)
	if b.calls != 0 {
		t.Fatal("silent mode captured frames")
	}
	n.watch(true)
	b.frame.ImageBytes = []byte("new")
	n.refreshFrame(b)
	if string(n.view().image) != "new" || b.params.IncludeControls || b.params.WindowTitle != "test" {
		t.Fatal("wrong preview target")
	}
	for _, change := range []func(*CapturedSnapshot){
		func(s *CapturedSnapshot) { s.WindowHandle++ },
		func(s *CapturedSnapshot) { s.WindowProcessID++ },
		func(s *CapturedSnapshot) { s.macGeneration++ },
		func(s *CapturedSnapshot) { s.WindowMinimized = true },
	} {
		b.frame = frame
		n.refreshFrame(b)
		change(&b.frame)
		n.refreshFrame(b)
		if len(n.view().image) != 0 {
			t.Fatal("preview followed an unavailable or different window")
		}
	}
	calls := b.calls
	n.toggleHold("paused")
	n.refreshFrame(b)
	n.toggleHold("paused")
	n.refreshFrame(b)
	if b.calls != calls {
		t.Fatal("preview ran before fresh observation")
	}
}

func TestLocalNoticeFencesUsageAndStaleInput(t *testing.T) {
	b := &mockNoticeBackend{}
	w := NewWorker(b, nil)
	defer w.shutdownUsage()
	obs, _, err := w.Observe(protocol.GUIObserveParams{IncludeControls: true})
	if err != nil {
		t.Fatal(err)
	}
	n := b.notice
	if w.Status().NoticeMode != "silent" {
		t.Fatal("unexpected default mode")
	}
	n.watch(true)
	before := n.view()
	if w.Status().NoticeMode != "watch" {
		t.Fatal("watch missing")
	}
	if _, err := w.AcquireLease(protocol.GUILeaseParams{}); err != nil {
		t.Fatal(err)
	}
	p := protocol.GUIActParams{SnapshotID: obs.SnapshotID, ControlRef: "c1", Action: "set_text", Text: "test"}
	for _, mode := range []string{"paused", "takeover"} {
		n.toggleHold(mode)
		if got := w.Status(); !got.HumanYielded || got.NoticeMode != mode || got.SessionEpoch == obs.SessionEpoch {
			t.Fatalf("hold failed: %+v", got)
		}
		if _, _, err := w.Observe(protocol.GUIObserveParams{}); err == nil {
			t.Fatal("observe while held")
		}
		if _, _, err := w.Act(p); err == nil {
			t.Fatal("write while held")
		}
		if _, err := w.AcquireLease(protocol.GUILeaseParams{}); err == nil {
			t.Fatal("lease while held")
		}
		if err := w.endUsage("", false); err == nil {
			t.Fatal("remote end cleared local hold")
		}
		if _, err := w.useDesktop("", true); err == nil {
			t.Fatal("remote restart cleared local hold")
		}
	}
	n.toggleHold("takeover")
	if w.Status().NoticeMode != "watch" {
		t.Fatal("watch was not restored")
	}
	n.publish(before.version, []byte("late"))
	if len(n.view().image) > 0 {
		t.Fatal("late preview survived a hold")
	}
	if _, _, err := w.Act(p); err == nil {
		t.Fatal("stale reference valid after resume")
	}
	obs, _, err = w.Observe(protocol.GUIObserveParams{IncludeControls: true})
	if err != nil {
		t.Fatal(err)
	}
	p.SnapshotID = obs.SnapshotID
	if _, _, err := w.Act(p); err != nil {
		t.Fatal(err)
	}
	if b.controlText != "test" {
		t.Fatal("fresh reference did not work")
	}
	v := n.view()
	if time.Now().After(v.markedUntil) || v.markerX != .4 || v.markerY != .4 {
		t.Fatalf("missing control marker: %+v", v)
	}
	n.toggleHold("paused")
	n.onEnd()
	if st := w.Status(); st.UsageID != "" || !st.UsageEndedByUser || st.OverlayVisible {
		t.Fatalf("local end failed: %+v", st)
	}
	select {
	case <-n.done:
	default:
		t.Fatal("preview loop not stopped")
	}
}

func TestLocalNoticeExpiryRespectsHold(t *testing.T) {
	b := &mockNoticeBackend{}
	w := NewWorker(b, nil)
	defer w.shutdownUsage()
	w.usageTimeout = 40 * time.Millisecond
	id, err := w.useDesktop("", true)
	if err != nil {
		t.Fatal(err)
	}
	b.notice.toggleHold("paused")
	time.Sleep(110 * time.Millisecond)
	if st := w.Status(); st.UsageID != id || st.NoticeMode != "paused" {
		t.Fatalf("expired during hold: %+v", st)
	}
	w.shutdownUsage()
	if w.Status().UsageID != "" {
		t.Fatal("shutdown did not stop a paused notice")
	}
}
