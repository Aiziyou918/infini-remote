package gui

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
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

func TestLocalNoticeResumeInvalidatesPendingWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &mockNoticeBackend{}
		w := NewWorker(b, nil)
		defer w.shutdownUsage()
		done := make(chan error, 1)
		go func() {
			_, err := w.Wait(context.Background(), protocol.GUIWaitParams{ControlName: "missing"})
			done <- err
		}()
		// Pause and resume entirely between two polls.
		synctest.Wait()
		b.notice.toggleHold("paused")
		b.notice.toggleHold("paused")
		var rpcErr *protocol.RPCError
		if err := <-done; !errors.As(err, &rpcErr) || rpcErr.Code != protocol.ErrStaleGUIRef {
			t.Fatalf("pending wait survived a pause: %v", err)
		}
	})
}

func TestLocalNoticeResumeSkipsOldActionCapture(t *testing.T) {
	b := &mockNoticeBackend{}
	w := NewWorker(b, nil)
	defer w.shutdownUsage()
	obs, _, err := w.Observe(protocol.GUIObserveParams{})
	if err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	snap := w.snapshots[obs.SnapshotID]
	w.mu.Unlock()
	// The app has accepted the action, but the follow-up capture has not started.
	b.notice.toggleHold("takeover")
	b.notice.toggleHold("takeover")
	params := protocol.GUIActParams{Action: "invoke", ControlRef: "c1", ObserveAfter: true}
	result, image, err := w.finishAct(snap, params, "control_api", false, obs.UsageID, textInputProgress{}, false)
	if err != nil || !result.Delivered || result.Warning == "" || result.ObservedAfter != nil || len(image) > 0 {
		t.Fatalf("unexpected result for interrupted follow-up: %+v, %v", result, err)
	}
}

type interruptedNoticeBackend struct{ mockNoticeBackend }

func (b *interruptedNoticeBackend) StopLeaseMonitor() (string, bool) {
	b.mockGUIBackend.StopLeaseMonitor()
	return "physical input", false
}

func TestLocalNoticeResumeCannotReuseInterruptedLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &interruptedNoticeBackend{}
		w := NewWorker(b, nil)
		defer w.shutdownUsage()
		if _, err := w.AcquireLease(protocol.GUILeaseParams{}); err != nil {
			t.Fatal(err)
		}
		// Keep asynchronous monitor teardown pending across both clicks.
		w.leaseMu.Lock()
		b.notice.toggleHold("paused")
		b.notice.toggleHold("paused")
		resumed := w.Status()
		w.leaseMu.Unlock()
		if resumed.Active || resumed.ExpiresAt != nil {
			t.Fatal("the previous lease was still advertised after local resume")
		}
		if _, err := w.AcquireLease(protocol.GUILeaseParams{}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if got := w.Status(); !got.Active || got.HumanYielded || got.SessionEpoch != resumed.SessionEpoch || b.leaseStarts != 2 {
			t.Fatalf("previous monitor interfered with the new lease: %+v, starts=%d", got, b.leaseStarts)
		}
	})
}

type pauseOnStartBackend struct {
	mockNoticeBackend
	firstYield func(string)
}

func (b *pauseOnStartBackend) StartLeaseMonitor(yield func(string), expires time.Time) error {
	if b.firstYield == nil {
		b.firstYield = yield
		b.notice.toggleHold("paused")
	}
	return b.mockGUIBackend.StartLeaseMonitor(yield, expires)
}

func TestLocalNoticeResumeIgnoresFailedMonitorCallback(t *testing.T) {
	b := &pauseOnStartBackend{}
	w := NewWorker(b, nil)
	defer w.shutdownUsage()
	if _, err := w.AcquireLease(protocol.GUILeaseParams{}); err == nil {
		t.Fatal("monitor started despite a local pause")
	}
	b.notice.toggleHold("paused")
	fresh, err := w.AcquireLease(protocol.GUILeaseParams{})
	if err != nil {
		t.Fatal(err)
	}
	b.firstYield("late input")
	if got := w.Status(); !got.Active || got.SessionEpoch != fresh.SessionEpoch {
		t.Fatalf("failed monitor stopped a later lease: %+v", got)
	}
}
