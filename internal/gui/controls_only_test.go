package gui

import (
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// AX read permission, input monitoring and screen recording are independent.
type controlsOnlyBackend struct {
	mockNoticeBackend
	captures            atomic.Int32
	reads               int
	denyRead, denyInput bool
	onRead              func(*CapturedSnapshot) error
}

func (*controlsOnlyBackend) captureCapability() protocol.CapabilityStatus {
	return protocol.CapabilityStatus{State: protocol.CapPermissionRequired, Reason: "no Screen Recording"}
}

func (b *controlsOnlyBackend) Observe(protocol.GUIObserveParams) (*CapturedSnapshot, error) {
	b.captures.Add(1)
	return nil, errors.New("unexpected screenshot request")
}

func (b *controlsOnlyBackend) controlsCapability(input bool) protocol.CapabilityStatus {
	if b.denyRead || (input && b.denyInput) {
		return protocol.CapabilityStatus{State: protocol.CapPermissionRequired}
	}
	return protocol.CapabilityStatus{State: protocol.CapAvailable}
}

func (b *controlsOnlyBackend) observeControls(title string) (*CapturedSnapshot, error) {
	b.reads++
	if title != "Notes" {
		return nil, protocol.NewError(protocol.ErrNotFound, false, protocol.SideEffectNone, "wrong window", "", nil)
	}
	s := &CapturedSnapshot{
		WindowHandle: 42, WindowProcessID: 37, WindowTitle: "Notes", WindowBounds: &protocol.Rect{W: 500, H: 400},
		Controls: []StoredControl{{Public: protocol.GUIControl{
			Ref: "c1", Name: "Editor", Role: "edit", Value: b.controlText, Enabled: true,
		}}},
	}
	if b.onRead != nil {
		if err := b.onRead(s); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func requireAXOnly(t *testing.T, s *protocol.GUIObserveResult, raw []byte) {
	t.Helper()
	if s == nil || !s.ControlsOnly || s.WindowTitle != "Notes" || len(s.Controls) != 1 || !s.OverlayVisible ||
		len(raw) != 0 || s.ImageToken != "" || s.ImageSHA256 != "" || s.ImageBase64 != "" || s.ImageSize != 0 ||
		s.ImageWidth != 0 || s.ImageHeight != 0 || s.ImageMime != "" {
		t.Fatalf("expected a named window with controls and no image: %+v (%d bytes)", s, len(raw))
	}
}

func TestControlsOnlyObserveWaitAndActionsWithoutScreenRecording(t *testing.T) {
	b := &controlsOnlyBackend{denyInput: true}
	w := NewWorker(b, nil)
	defer w.shutdownUsage()
	// Distinct RPC names must force the safe path, even without a JSON flag.
	request := json.RawMessage(`{"window_title":"Notes","control_name":"editor"}`)
	out, err := w.dispatch(t.Context(), "gui.observe_controls", request, false)
	if err != nil {
		t.Fatal(err)
	}
	reply := out.(map[string]any)
	s := reply["result"].(*protocol.GUIObserveResult)
	requireAXOnly(t, s, reply["raw_image"].([]byte))
	b.notice.watch(true)
	b.notice.refreshFrame(b)
	out, err = w.dispatch(t.Context(), "gui.wait_controls", request, false)
	if err != nil {
		t.Fatal(err)
	}
	wait := out.(*workerWaitResult)
	if !wait.Matched {
		t.Fatal("control wait did not match")
	}
	requireAXOnly(t, wait.Snapshot, wait.RawImage)
	p := protocol.GUIActParams{SnapshotID: s.SnapshotID, Action: "set_text", ControlRef: "c1", Text: "updated", ObserveAfter: true}
	if _, _, err := w.Act(p); err == nil || b.leaseStarts != 0 || b.controlText != "" {
		t.Fatalf("read permission allowed input: %v", err)
	}
	b.denyInput = false
	b.recentInput = true
	a, raw, err := w.Act(p)
	if err != nil || !a.Delivered || a.UsedRealInput || a.Mechanism != "control_api" || b.leaseStarts != 0 || w.Status().Active {
		t.Fatalf("expected AX without an input lease: %+v, %v", a, err)
	}
	requireAXOnly(t, a.ObservedAfter, raw)
	if a.ObservedAfter.Controls[0].Value != "updated" || a.ObservedAfter.SnapshotID == s.SnapshotID {
		t.Fatal("missing fresh control state")
	}
	p = protocol.GUIActParams{SnapshotID: a.ObservedAfter.SnapshotID, Action: "invoke", ControlRef: "c1"}
	if _, _, err := w.Act(p); err != nil || b.invocations != 1 || b.leaseStarts != 0 {
		t.Fatalf("invoke failed: %v", err)
	}
	b.notice.refreshFrame(b)
	b.notice.toggleHold("paused")
	if _, _, err := w.Act(p); err == nil || b.invocations != 1 {
		t.Fatal("paused notice allowed an AX action")
	}
	b.notice.toggleHold("paused")
	if _, _, err := w.Act(p); err == nil || b.invocations != 1 {
		t.Fatal("stale AX reference survived resume")
	}
	if b.reads != 3 || b.captures.Load() != 0 || len(b.notice.view().image) > 0 {
		t.Fatal("AX observation, action or preview requested pixels")
	}
}

func TestControlsOnlyRejectsUnsafeRequests(t *testing.T) {
	b := &controlsOnlyBackend{}
	w := NewWorker(b, nil)
	defer w.shutdownUsage()
	for _, p := range []protocol.GUIObserveParams{
		{}, {WindowTitle: "  "}, {WindowTitle: "Notes\x00Other"},
		{WindowTitle: "Notes", Desktop: "child"}, {WindowTitle: "Notes", InlineImage: true},
		{WindowTitle: "Notes", Format: "jpeg"}, {WindowTitle: "Notes", Quality: 75}, {WindowTitle: "Notes", MaxWidth: 800},
	} {
		p.ControlsOnly = true
		if _, _, err := w.Observe(p); err == nil {
			t.Fatalf("accepted %+v", p)
		}
	}
	observe := protocol.GUIObserveParams{WindowTitle: "Notes", ControlsOnly: true}
	b.denyRead = true
	if _, _, err := w.Observe(observe); err == nil || w.Status().UsageID != "" || b.reads != 0 {
		t.Fatal("invalid request or denied read started desktop use")
	}
	b.denyRead = false
	s, _, err := w.Observe(observe)
	if err != nil {
		t.Fatal(err)
	}
	x := 0
	for _, p := range []protocol.GUIActParams{
		{Action: "key", Keys: "Enter"}, {Action: "click", ControlRef: "c1"}, {Action: "type", ControlRef: "c1"},
		{Action: "focus"}, {Action: "restore"}, {Action: "maximize"}, {Action: "set_text", ControlRef: " "},
		{Action: "invoke", ControlRef: "c1", X: &x}, {Action: "invoke", ControlRef: "c1", Y: &x},
		{Action: "invoke", ControlRef: "c1", Keys: "Enter"}, {Action: "invoke", ControlRef: "c1", ScrollDelta: 1},
		{Action: "set_text", ControlRef: "c1", LeaseDurationMs: 20}, {Action: "invoke", ControlRef: "c1", AllowRealInput: true},
	} {
		p.SnapshotID = s.SnapshotID
		_, _, err := w.Act(p)
		var rpc *protocol.RPCError
		if !errors.As(err, &rpc) || rpc.Code != protocol.ErrInvalidParams || rpc.SideEffectState != protocol.SideEffectNone || b.leaseStarts != 0 {
			t.Fatalf("unsafe controls-only action %+v: %v", p, err)
		}
	}
	plain := NewWorker(&mockGUIBackend{}, nil)
	defer plain.shutdownUsage()
	if _, _, err := plain.Observe(observe); err == nil || plain.Status().UsageID != "" {
		t.Fatal("backend without AX silently fell back to screenshots")
	}
}

func TestControlsOnlyStopsExistingPreviewBeforeWindowLookup(t *testing.T) {
	b := &controlsOnlyBackend{}
	w := NewWorker(b, nil)
	defer w.shutdownUsage()
	if _, err := w.useDesktop("", true); err != nil {
		t.Fatal(err)
	}
	n := b.notice
	n.watch(true)
	n.observed(&StoredSnapshot{Captured: &CapturedSnapshot{WindowHandle: 9, ImageBytes: []byte("previous window")}})
	version := n.view().version
	b.onRead = func(*CapturedSnapshot) error {
		n.publish(version, []byte("late previous preview"))
		if len(n.view().image) != 0 {
			t.Error("previous pixels visible during AX lookup")
		}
		n.refreshFrame(b)
		return protocol.StaleGUIRefError("window disappeared", nil)
	}
	if _, _, err := w.Observe(protocol.GUIObserveParams{WindowTitle: "Notes", ControlsOnly: true}); err == nil {
		t.Fatal("expected failed lookup")
	}
	n.refreshFrame(b)
	if b.captures.Load() != 0 || len(n.view().image) != 0 {
		t.Fatal("old screenshot preview resumed after a controls-only request")
	}
}

func TestControlsOnlyFollowUpRejectsDifferentWindowOrOwner(t *testing.T) {
	for _, mutate := range []func(*CapturedSnapshot){
		func(s *CapturedSnapshot) { s.WindowHandle++ },
		func(s *CapturedSnapshot) { s.WindowProcessID++ },
		func(s *CapturedSnapshot) { s.macGeneration++ },
		func(s *CapturedSnapshot) { s.WindowMinimized = true },
		func(s *CapturedSnapshot) { s.ImageBytes = []byte("unexpected pixels") },
	} {
		b := &controlsOnlyBackend{}
		w := NewWorker(b, nil)
		s, _, err := w.Observe(protocol.GUIObserveParams{WindowTitle: "Notes", ControlsOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		b.onRead = func(s *CapturedSnapshot) error { mutate(s); return nil }
		a, raw, err := w.Act(protocol.GUIActParams{SnapshotID: s.SnapshotID, Action: "invoke", ControlRef: "c1", ObserveAfter: true})
		w.shutdownUsage()
		if err != nil || !a.Delivered || a.ObservedAfter != nil || len(raw) > 0 || a.Warning == "" || b.captures.Load() > 0 {
			t.Errorf("follow-up must fail without publishing another target: %+v, %v", a, err)
		}
	}
}

func TestControlsOnlyWorkerProbe(t *testing.T) {
	w := NewWorker(&controlsOnlyBackend{denyInput: true}, nil)
	defer w.shutdownUsage()
	m := NewManager(t.TempDir(), &screenBrowserIPC{worker: w})
	cap, _, _, epoch := m.ProbeCapabilities(t.Context())
	read, readOK := cap.Details["gui_controls"].(protocol.CapabilityStatus)
	input, inputOK := cap.Details["gui_controls_input"].(protocol.CapabilityStatus)
	if !readOK || !inputOK || read.State != protocol.CapAvailable || input.State != protocol.CapPermissionRequired ||
		cap.State != protocol.CapPermissionRequired || epoch == "" || epoch != cap.Details["session_epoch"] {
		t.Fatalf("unexpected AX/recording state: %+v", cap)
	}
}
