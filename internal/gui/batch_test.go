package gui

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

type batchBackend struct {
	mockNoticeBackend
	captures int
	applied  []string
	onFirst  func()
}

func (b *batchBackend) Observe(p protocol.GUIObserveParams) (*CapturedSnapshot, error) {
	b.captures++
	return b.mockGUIBackend.Observe(p)
}

func (b *batchBackend) controlsCapability(bool) protocol.CapabilityStatus {
	return protocol.CapabilityStatus{State: protocol.CapAvailable}
}

func (b *batchBackend) observeControls(title string) (*CapturedSnapshot, error) {
	s, err := b.mockGUIBackend.Observe(protocol.GUIObserveParams{WindowTitle: title})
	s.ImageBytes, s.WindowProcessID = nil, 123
	return s, err
}

func (b *batchBackend) ActControl(s *StoredSnapshot, c *StoredControl, a protocol.GUIActParams, guard func() error) (string, error) {
	mech, err := b.mockGUIBackend.ActControl(s, c, a, guard)
	if err == nil {
		b.applied = append(b.applied, a.Text)
		if b.onFirst != nil && len(b.applied) == 1 {
			b.onFirst()
		}
	}
	return mech, err
}

func newTestBatch(t *testing.T, w *Worker, controlsOnly bool) protocol.GUIBatchParams {
	t.Helper()
	s, _, err := w.Observe(protocol.GUIObserveParams{WindowTitle: "Test", IncludeControls: true, ControlsOnly: controlsOnly})
	if err != nil {
		t.Fatal(err)
	}
	return protocol.GUIBatchParams{
		RequestID: "batch-1", SnapshotID: s.SnapshotID, SessionEpoch: s.SessionEpoch, ObserveAfter: true,
		Actions: []protocol.GUIActParams{
			{ControlRef: "c1", Action: "set_text", Text: "first"},
			{ControlRef: "c1", Action: "set_text", Text: "second"},
		},
	}
}

func TestGUIBatchSharesOneSnapshotAndCapturesOnlyOnceAtEnd(t *testing.T) {
	for _, controlsOnly := range []bool{false, true} {
		b := &batchBackend{}
		w := NewWorker(b, nil)
		defer w.shutdownUsage()
		p := newTestBatch(t, w, controlsOnly)
		out, err := w.batch(t.Context(), p)
		if err != nil {
			t.Fatal(err)
		}
		r := out.Result
		if r.Completed != 2 || len(r.Results) != 2 || !slices.Equal(b.applied, []string{"first", "second"}) ||
			r.Results[0].ObservedAfter != nil || r.Results[1].ObservedAfter != nil || r.ObservedAfter == nil ||
			r.ObservedAfter.SnapshotID == p.SnapshotID || r.ObservedAfter.ControlsOnly != controlsOnly ||
			r.ObservedAfter.Controls[0].Value != "second" {
			t.Fatalf("invalid batch response: %+v", r)
		}
		if controlsOnly && (b.captures != 0 || len(out.RawImage) != 0) || !controlsOnly && (b.captures != 2 || len(out.RawImage) == 0) {
			t.Fatalf("unexpected capture count %d or image length %d", b.captures, len(out.RawImage))
		}
	}
}

func TestGUIBatchRejectsInvalidLaterStepsBeforeActing(t *testing.T) {
	for _, step := range []protocol.GUIActParams{
		{Action: "invoke", ControlRef: "unknown"},
		{Action: "invoke", ControlRef: "c1", RequestID: "other"},
		{Action: "invoke", ControlRef: "c1", SnapshotID: "other"},
		{Action: "invoke", ControlRef: "c1", ObserveAfter: true},
		{Action: "key", Keys: "ENTER"},
		{Action: "set_text", ControlRef: "c1", AllowRealInput: true},
	} {
		b := &batchBackend{}
		w := NewWorker(b, nil)
		defer w.shutdownUsage()
		p := newTestBatch(t, w, true)
		p.Actions[1] = step
		_, err := w.batch(t.Context(), p)
		var re *protocol.RPCError
		if !errors.As(err, &re) || re.SideEffectState != protocol.SideEffectNone || re.Details["failed_index"] != 1 ||
			re.Details["completed"] != 0 || b.leaseStarts > 0 || len(b.applied) > 0 {
			t.Fatalf("incorrect preflight for %+v: %+v, submitted %v", step, err, b.applied)
		}
	}
}

func TestGUIBatchStopsOnInterruption(t *testing.T) {
	for _, mode := range []string{"moved", "resumed", "cancelled", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := &batchBackend{}
				w := NewWorker(b, nil)
				defer w.shutdownUsage()
				p := newTestBatch(t, w, false)
				p.SessionEpoch = "" // A batch must still bind the original observation.
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				p.TimeoutMs = 100
				b.onFirst = func() {
					switch mode {
					case "moved":
						b.windowMoved = true
					case "resumed":
						b.notice.toggleHold("paused")
						b.notice.toggleHold("paused")
					case "cancelled":
						cancel()
					case "deadline":
						time.Sleep(time.Second)
					}
				}
				_, err := w.batch(ctx, p)
				var re *protocol.RPCError
				if !errors.As(err, &re) || re.Retryable || re.SideEffectState != protocol.SideEffectApplied ||
					re.Details["completed"] != 1 || re.Details["failed_index"] != 1 || re.Details["partial"] != true ||
					len(re.Details["results"].([]protocol.GUIActResult)) != 1 || len(b.applied) != 1 || b.captures != 1 {
					t.Fatalf("invalid partial failure: %+v, applied %v, captures %d", re, b.applied, b.captures)
				}
			})
		})
	}
}

func TestGUIBatchSerializesActionsAndLimitsQueueTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &batchBackend{}
		w := NewWorker(b, nil)
		defer w.shutdownUsage()
		p := newTestBatch(t, w, false)
		release := make(chan struct{})
		b.onFirst = func() { <-release }
		done := make(chan error, 2)
		go func() {
			_, err := w.batch(context.Background(), p)
			done <- err
		}()
		synctest.Wait()
		go func() {
			_, _, err := w.Act(protocol.GUIActParams{SnapshotID: p.SnapshotID, ControlRef: "c1", Action: "set_text", Text: "third"})
			done <- err
		}()
		queued := p
		queued.TimeoutMs = 10
		_, err := w.batch(context.Background(), queued)
		close(release)
		var re *protocol.RPCError
		if !errors.As(err, &re) || re.Code != protocol.ErrExecTimeout || re.Details["completed"] != 0 {
			t.Fatalf("batch did not time out in the queue: %v", err)
		}
		if err := errors.Join(<-done, <-done); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(b.applied, []string{"first", "second", "third"}) {
			t.Fatalf("interleaved actions: %v", b.applied)
		}
	})
}
