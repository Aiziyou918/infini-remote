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

type waitEventBackend struct {
	mockNoticeBackend
	pids             []uint32
	readyOn, reads   int
	notify, disabled bool
	watched, stopped []uint32
}

func (b *waitEventBackend) Observe(p protocol.GUIObserveParams) (*CapturedSnapshot, error) {
	pid := b.pids[min(b.reads, len(b.pids)-1)]
	b.reads++
	if pid == 0 {
		return nil, protocol.NewError(protocol.ErrNotFound, false, protocol.SideEffectNone, "window not visible", "", nil)
	}
	s, err := b.mockGUIBackend.Observe(p)
	s.WindowProcessID = pid
	if b.reads >= b.readyOn {
		s.Controls[0].Public.Name = "Ready"
	}
	return s, err
}

func (b *waitEventBackend) watchDesktopChanges(pid uint32) (<-chan struct{}, func()) {
	b.watched = append(b.watched, pid)
	var changes chan struct{}
	if !b.disabled {
		changes = make(chan struct{}, 1)
		if b.notify {
			changes <- struct{}{}
		}
	}
	return changes, func() { b.stopped = append(b.stopped, pid) }
}

func TestWaitEventsRecheckConditionAndRebindToNewProcess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A workspace notification reveals a window. Its process changes
		// before the requested control actually appears.
		b := &waitEventBackend{pids: []uint32{0, 42, 43, 43}, readyOn: 4, notify: true}
		w := NewWorker(b, nil)
		defer w.shutdownUsage()
		start := time.Now()
		got, err := w.wait(t.Context(), protocol.GUIWaitParams{
			WindowTitle: "Test", ControlName: "ready", TimeoutMs: 1000, PollMs: 5000,
		})
		if err != nil || !got.Matched || got.Snapshot.Controls[0].Name != "Ready" || b.reads != 4 ||
			time.Since(start) >= time.Second {
			t.Fatalf("event-driven wait: %+v, err=%v, reads=%d, elapsed=%v", got, err, b.reads, time.Since(start))
		}
		if !slices.Equal(b.watched, []uint32{0, 42, 43}) || !slices.Equal(b.stopped, b.watched) {
			t.Fatalf("listener lifecycle: watched=%v, stopped=%v", b.watched, b.stopped)
		}
	})
}

func TestWaitEventsPollWhenMissingOrSilent(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			b := &waitEventBackend{pids: []uint32{42}, readyOn: 3, disabled: disabled}
			w := NewWorker(b, nil)
			defer w.shutdownUsage()
			start := time.Now()
			got, err := w.wait(t.Context(), protocol.GUIWaitParams{ControlName: "Ready", PollMs: 100, TimeoutMs: 500})
			if err != nil || !got.Matched || time.Since(start) != 200*time.Millisecond || b.reads != 3 ||
				!slices.Equal(b.watched, []uint32{42}) || !slices.Equal(b.stopped, b.watched) {
				t.Fatalf("disabled=%v, result=%+v, err=%v, elapsed=%v, reads=%d, watched=%v, stopped=%v",
					disabled, got, err, time.Since(start), b.reads, b.watched, b.stopped)
			}
		})
	}
}

func TestWaitEventsRespectDeadlineAndInterruptions(t *testing.T) {
	for _, mode := range []string{"deadline", "cancel", "pause"} {
		t.Run(mode, func(t *testing.T) {
			for _, notify := range []bool{false, true} {
				synctest.Test(t, func(t *testing.T) {
					// A second read would match. Neither the regular poll nor
					// the event coalescing delay may outlive the request.
					b := &waitEventBackend{pids: []uint32{42}, readyOn: 2, notify: notify}
					w := NewWorker(b, nil)
					defer w.shutdownUsage()
					if _, err := w.useDesktop("", true); err != nil {
						t.Fatal(err)
					}
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					start := time.Now()
					want := 10 * time.Millisecond
					switch mode {
					case "deadline":
						want = 20 * time.Millisecond
					case "cancel":
						time.AfterFunc(want, cancel)
					case "pause":
						time.AfterFunc(want, func() { b.notice.toggleHold("paused") })
					}
					got, err := w.wait(ctx, protocol.GUIWaitParams{ControlName: "Ready", PollMs: 5000, TimeoutMs: 20})
					if time.Since(start) != want || b.reads != 1 || !slices.Equal(b.stopped, []uint32{42}) {
						t.Fatalf("notify=%v, elapsed=%v, reads=%d, stopped=%v", notify, time.Since(start), b.reads, b.stopped)
					}
					var re *protocol.RPCError
					switch mode {
					case "deadline":
						if err != nil || got.Matched || got.Snapshot != nil {
							t.Fatalf("unexpected timeout result: %+v, %v", got, err)
						}
					case "cancel":
						if !errors.Is(err, context.Canceled) {
							t.Fatalf("expected cancellation, got %v", err)
						}
					case "pause":
						if !errors.As(err, &re) || re.Code != protocol.ErrStaleGUIRef {
							t.Fatalf("expected stale reference after pause, got %v", err)
						}
					}
				})
			}
		})
	}
}
