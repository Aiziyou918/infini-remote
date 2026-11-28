package gui

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
)

type mockGUIBackend struct {
	windowMoved  bool
	occluded     bool
	controlText  string
	lastClickX   int
	lastClickY   int
	onHumanYield func(string)
	leaseStopped bool
}

func (m *mockGUIBackend) Name() string               { return "mock_gui" }
func (m *mockGUIBackend) Available() (bool, string)  { return true, "mock desktop active" }
func (m *mockGUIBackend) Observe(params protocol.GUIObserveParams) (*CapturedSnapshot, error) {
	wb := &protocol.Rect{X: 100, Y: 200, W: 800, H: 600}
	return &CapturedSnapshot{
		ImageBytes:   []byte("fake-png-bytes"),
		ImageMime:    "image/png",
		ImageWidth:   400,
		ImageHeight:  300,
		ScreenBounds: protocol.Rect{X: 0, Y: 0, W: 1920, H: 1080},
		WindowHandle: 42,
		WindowTitle:  "Notepad - Test",
		WindowBounds: wb,
		DPIScale:     1.5,
		Controls: []StoredControl{
			{
				Handle: 99,
				Public: protocol.GUIControl{
					Ref:     "c1",
					Name:    "Editor",
					Role:    "edit",
					Class:   "Edit",
					Value:   m.controlText,
					Bounds:  protocol.Rect{X: 10, Y: 20, W: 300, H: 200},
					Enabled: true,
				},
			},
		},
	}, nil
}

func (m *mockGUIBackend) ValidateSnapshotStillValid(snap *StoredSnapshot) error {
	if m.windowMoved {
		return protocol.StaleGUIRefError("target window moved since snapshot", nil)
	}
	return nil
}

func (m *mockGUIBackend) ActControl(snap *StoredSnapshot, ctrl *StoredControl, params protocol.GUIActParams) (string, bool, error) {
	if params.Action == "set_text" {
		m.controlText = params.Text
		return "control_api", false, nil
	}
	return "control_api", false, nil
}

func (m *mockGUIBackend) ActCoordinate(snap *StoredSnapshot, screenX, screenY int, params protocol.GUIActParams) error {
	if m.occluded {
		return protocol.StaleGUIRefError("target coordinate is occluded by noVNC", nil)
	}
	m.lastClickX = screenX
	m.lastClickY = screenY
	return nil
}

func (m *mockGUIBackend) StartLeaseMonitor(onHumanYield func(reason string), bannerText string) error {
	m.onHumanYield = onHumanYield
	m.leaseStopped = false
	return nil
}

func (m *mockGUIBackend) StopLeaseMonitor() {
	m.leaseStopped = true
}

func TestGUIWorkerObserveActStaleOcclusionAndHumanYield(t *testing.T) {
	stateDir := t.TempDir()
	ep, err := platform.GUIWorkerEndpoint(stateDir)
	if err != nil {
		t.Fatal(err)
	}

	mock := &mockGUIBackend{}
	worker := NewWorker(mock, platform.NewLocalIPC())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = worker.Serve(ctx, ep) }()
	time.Sleep(50 * time.Millisecond)

	mgr := NewManager(stateDir, platform.NewLocalIPC())
	obsCap, inpCap, isoCap, epoch := mgr.ProbeCapabilities(ctx)
	if obsCap.State != protocol.CapAvailable || inpCap.State != protocol.CapAvailable || isoCap.State != protocol.CapUnsupported || epoch == "" {
		t.Fatalf("unexpected GUI capabilities: obs=%+v inp=%+v iso=%+v epoch=%q", obsCap, inpCap, isoCap, epoch)
	}

	// 1. Control path (no real mouse/keyboard input).
	obs, err := mgr.Observe(ctx, protocol.GUIObserveParams{IncludeControls: true})
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	actRes, err := mgr.Act(ctx, protocol.GUIActParams{
		RequestID:    "gui-1",
		SnapshotID:   obs.SnapshotID,
		SessionEpoch: obs.SessionEpoch,
		Action:       "set_text",
		ControlRef:   "c1",
		Text:         "中文测试标记",
	})
	if err != nil || actRes.UsedRealInput || actRes.Mechanism != "control_api" {
		t.Fatalf("control_api action failed: res=%+v err=%v", actRes, err)
	}
	if mock.controlText != "中文测试标记" {
		t.Fatalf("control text not updated: %q", mock.controlText)
	}

	// 2. Coordinate path with 2x downscale mapping: img(50, 75) on 400x300 -> window(100,200,800x600) => screen(200, 350).
	x, y := 50, 75
	actRes2, err := mgr.Act(ctx, protocol.GUIActParams{
		RequestID:    "gui-2",
		SnapshotID:   obs.SnapshotID,
		SessionEpoch: obs.SessionEpoch,
		Action:       "click",
		X:            &x,
		Y:            &y,
	})
	if err != nil || !actRes2.UsedRealInput {
		t.Fatalf("coordinate click failed: res=%+v err=%v", actRes2, err)
	}
	if mock.lastClickX != 200 || mock.lastClickY != 350 {
		t.Fatalf("coordinate scaling wrong: got (%d,%d) want (200,350)", mock.lastClickX, mock.lastClickY)
	}

	// 3. Occlusion rejection (noVNC covering target).
	mock.occluded = true
	_, err = mgr.Act(ctx, protocol.GUIActParams{
		RequestID:    "gui-3",
		SnapshotID:   obs.SnapshotID,
		SessionEpoch: obs.SessionEpoch,
		Action:       "click",
		X:            &x,
		Y:            &y,
	})
	var re *protocol.RPCError
	if !errors.As(err, &re) || re.Code != protocol.ErrStaleGUIRef {
		t.Fatalf("expected E_STALE_GUI_REF on occlusion, got %v", err)
	}
	mock.occluded = false

	// 4. Window moved -> E_STALE_GUI_REF.
	mock.windowMoved = true
	_, err = mgr.Act(ctx, protocol.GUIActParams{
		RequestID:    "gui-4",
		SnapshotID:   obs.SnapshotID,
		SessionEpoch: obs.SessionEpoch,
		Action:       "click",
		X:            &x,
		Y:            &y,
	})
	if !errors.As(err, &re) || re.Code != protocol.ErrStaleGUIRef {
		t.Fatalf("expected E_STALE_GUI_REF on moved window, got %v", err)
	}
	mock.windowMoved = false

	// 5. Human physical input immediately yields lease, rotates epoch, and invalidates old snapshots!
	mock.onHumanYield("physical_mouse_movement")
	st, err := mgr.Status(ctx)
	if err != nil || st.Active || !st.HumanYielded || st.SessionEpoch == obs.SessionEpoch {
		t.Fatalf("expected yielded status with rotated epoch, got %+v err=%v", st, err)
	}
	_, err = mgr.Act(ctx, protocol.GUIActParams{
		RequestID:    "gui-5",
		SnapshotID:   obs.SnapshotID,
		SessionEpoch: obs.SessionEpoch,
		Action:       "click",
		X:            &x,
		Y:            &y,
	})
	if !errors.As(err, &re) || re.Code != protocol.ErrStaleGUIRef {
		t.Fatalf("expected E_STALE_GUI_REF after human yield, got %v", err)
	}
}
