package gui

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
)

type mockGUIBackend struct {
	windowMoved        bool
	occluded           bool
	controlText        string
	lastClickX         int
	lastClickY         int
	onHumanYield       func(string)
	leaseStopped       bool
	leaseStarts        int
	recentInput        bool
	focusRestoreFailed bool
	onUsageEnd         func()
	usageVisible       atomic.Bool
	windowMinimized    bool
	invocations        int
}

type captureOnlyTestBackend struct {
	mockGUIBackend
	capture protocol.CapabilityStatus
}

func (m *captureOnlyTestBackend) captureCapability() protocol.CapabilityStatus { return m.capture }

func TestCaptureOnlyWorkerSeparatesObservationAndInput(t *testing.T) {
	backend := &captureOnlyTestBackend{capture: protocol.CapabilityStatus{
		State: protocol.CapPermissionRequired, Reason: "Screen Recording permission required",
	}}
	worker := NewWorker(backend, nil)
	t.Cleanup(func() { worker.endUsage("", false) })

	result, err := worker.dispatch(context.Background(), "worker.ping", nil, false)
	status, ok := result.(workerStatus)
	if err != nil || !ok || status.Available || !status.CaptureOnly || status.CaptureState != protocol.CapPermissionRequired {
		t.Fatalf("worker ping did not report Screen Recording permission: %+v, %v", result, err)
	}

	assertUnavailable := func(err error, want protocol.CapabilityState) {
		t.Helper()
		var rpcErr *protocol.RPCError
		if !errors.As(err, &rpcErr) || rpcErr.Code != protocol.ErrCapabilityUnavailable || rpcErr.Details["state"] != want {
			t.Fatalf("expected unavailable capability %q, got %v", want, err)
		}
	}
	_, _, err = worker.Observe(protocol.GUIObserveParams{})
	assertUnavailable(err, protocol.CapPermissionRequired)
	if worker.Status().UsageID != "" {
		t.Fatal("permission denied observation started desktop use")
	}

	backend.capture.State = protocol.CapAvailable
	snapshot, _, err := worker.Observe(protocol.GUIObserveParams{})
	if err != nil || snapshot.ImageToken == "" || !snapshot.OverlayVisible {
		t.Fatalf("observation did not return a screenshot with a desktop notice: %+v, %v", snapshot, err)
	}
	_, _, err = worker.Act(protocol.GUIActParams{SnapshotID: snapshot.SnapshotID, Action: "key", Keys: "ENTER", AllowRealInput: true})
	assertUnavailable(err, protocol.CapUnsupported)
	_, err = worker.AcquireLease(protocol.GUILeaseParams{UsageID: snapshot.UsageID})
	assertUnavailable(err, protocol.CapUnsupported)
	if backend.leaseStarts != 0 || worker.Status().Active {
		t.Fatal("capture-only worker activated an input lease")
	}
}

func (m *mockGUIBackend) Name() string              { return "mock_gui" }
func (m *mockGUIBackend) Available() (bool, string) { return true, "mock desktop active" }
func (m *mockGUIBackend) Observe(params protocol.GUIObserveParams) (*CapturedSnapshot, error) {
	if m.windowMinimized {
		return &CapturedSnapshot{WindowHandle: 42, WindowTitle: "Notepad - Test", WindowMinimized: true}, nil
	}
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

func (m *mockGUIBackend) ValidateControl(*StoredSnapshot, protocol.GUIActParams) error { return nil }

func (m *mockGUIBackend) ActControl(snap *StoredSnapshot, ctrl *StoredControl, params protocol.GUIActParams, checkLease func() error) (string, error) {
	if checkLease != nil {
		if err := checkLease(); err != nil {
			return "", err
		}
	}
	if params.Action == "set_text" {
		m.controlText = params.Text
		return "control_api", nil
	}
	m.invocations++
	if params.Action == "restore" {
		m.windowMinimized = false
		return "window_api", nil
	}
	return "control_api", nil
}

func TestWindowAndInvokeActionsRequireQuietDesktop(t *testing.T) {
	backend := &mockGUIBackend{recentInput: true}
	worker := NewWorker(backend, nil)
	t.Cleanup(func() { worker.endUsage("", false) })
	observe := func() *protocol.GUIObserveResult {
		t.Helper()
		result, _, err := worker.Observe(protocol.GUIObserveParams{WindowTitle: "Notepad", IncludeControls: true})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	snap := observe()
	// Control writes (such as Win11 Notepad set_text) can move foreground focus and must wait for a quiet desktop.
	if _, _, err := worker.Act(protocol.GUIActParams{SnapshotID: snap.SnapshotID, ControlRef: "c1", Action: "set_text", Text: "value"}); err == nil ||
		backend.controlText != "" || backend.leaseStarts != 0 {
		t.Fatalf("busy desktop allowed control set_text: text=%q starts=%d err=%v", backend.controlText, backend.leaseStarts, err)
	}
	if _, _, err := worker.Act(protocol.GUIActParams{SnapshotID: snap.SnapshotID, ControlRef: "c1", Action: "invoke", AllowRealInput: true}); err == nil ||
		backend.invocations != 0 || backend.leaseStarts != 0 {
		t.Fatalf("busy desktop invoked a control or attempted physical fallback: %v", err)
	}
	backend.windowMinimized = true
	snap = observe()
	if !snap.WindowMinimized || snap.ImageToken != "" || snap.ImageSize != 0 {
		t.Fatalf("minimized observation did not report metadata only: %+v", snap)
	}
	if _, _, err := worker.Act(protocol.GUIActParams{SnapshotID: snap.SnapshotID, Action: "restore"}); err == nil || !backend.windowMinimized {
		t.Fatalf("busy desktop restored a minimized window: %v", err)
	}
	x, y := 0, 0
	if _, _, err := worker.Act(protocol.GUIActParams{SnapshotID: snap.SnapshotID, Action: "click", X: &x, Y: &y}); err == nil ||
		!strings.Contains(err.Error(), "minimized") {
		t.Fatalf("minimized coordinate action did not explain the window state: %v", err)
	}
	backend.recentInput = false
	backend.focusRestoreFailed = true
	if result, _, err := worker.Act(protocol.GUIActParams{SnapshotID: snap.SnapshotID, Action: "restore"}); err != nil || result.UsedRealInput ||
		result.Mechanism != "window_api" || backend.windowMinimized || worker.Status().Active || backend.leaseStarts != 1 ||
		!result.FocusRestoreFailed || result.Warning == "" {
		t.Fatalf("quiet desktop restore did not report focus restoration failure: %+v, %v", result, err)
	}
	backend.focusRestoreFailed = false
	snap = observe()
	if result, _, err := worker.Act(protocol.GUIActParams{SnapshotID: snap.SnapshotID, ControlRef: "c1", Action: "set_text", Text: "value"}); err != nil ||
		result.UsedRealInput || backend.controlText != "value" || worker.Status().Active || backend.leaseStarts != 2 || result.FocusRestoreFailed {
		t.Fatalf("quiet set_text did not use and release its protected lease: %+v, %v", result, err)
	}
	if result, _, err := worker.Act(protocol.GUIActParams{SnapshotID: snap.SnapshotID, ControlRef: "c1", Action: "invoke"}); err != nil || result.UsedRealInput ||
		worker.Status().Active || backend.leaseStarts != 3 || backend.invocations != 2 {
		t.Fatalf("quiet invocation did not use and release its protected lease: %+v, %v", result, err)
	}
}

func TestInvokesCanShareLeaseUntilRelease(t *testing.T) {
	backend := &mockGUIBackend{}
	worker := NewWorker(backend, nil)
	t.Cleanup(func() { worker.endUsage("", false) })
	snapshot, _, err := worker.Observe(protocol.GUIObserveParams{IncludeControls: true})
	if err != nil {
		t.Fatal(err)
	}
	first := protocol.GUIActParams{SnapshotID: snapshot.SnapshotID, ControlRef: "c1", Action: "invoke", LeaseDurationMs: 1500, ObserveAfter: true}
	opened, _, err := worker.Act(first)
	if err != nil || !worker.Status().Active || opened.ObservedAfter == nil || !opened.ObservedAfter.LeaseActive {
		t.Fatalf("opening a menu did not retain the lease and observe its controls: %+v, %v", opened, err)
	}
	second := protocol.GUIActParams{SnapshotID: opened.ObservedAfter.SnapshotID, ControlRef: "c1", Action: "invoke"}
	if _, _, err := worker.Act(second); err != nil || backend.leaseStarts != 1 || backend.invocations != 2 || !worker.Status().Active {
		t.Fatalf("the follow-up control did not use the same lease: %v", err)
	}
	backend.focusRestoreFailed = true
	released := worker.ReleaseLease()
	if released.Active || !backend.leaseStopped || !released.FocusRestoreFailed || released.Warning == "" {
		t.Fatalf("release did not report the focus outcome: %+v", released)
	}
}

func (m *mockGUIBackend) ValidateInput(snap *StoredSnapshot, screenX, screenY int, params protocol.GUIActParams) error {
	if m.occluded {
		return protocol.StaleGUIRefError("target coordinate is occluded by noVNC", nil)
	}
	return nil
}

func (m *mockGUIBackend) ActCoordinate(snap *StoredSnapshot, screenX, screenY int, params protocol.GUIActParams, _ *textInputProgress, checkLease func() error) error {
	if err := checkLease(); err != nil {
		return err
	}
	m.lastClickX = screenX
	m.lastClickY = screenY
	return nil
}

func (m *mockGUIBackend) WaitForIdle(checkUse func() error) error {
	if m.recentInput {
		return protocol.NewError(protocol.ErrCapabilityUnavailable, true, protocol.SideEffectNone, "desktop busy", "", nil)
	}
	return checkUse()
}

func (m *mockGUIBackend) Close() {}

func (m *mockGUIBackend) StartUsage(onEnd func()) error {
	m.onUsageEnd = onEnd
	m.usageVisible.Store(true)
	return nil
}
func (m *mockGUIBackend) StopUsage()           { m.usageVisible.Store(false) }
func (m *mockGUIBackend) OverlayVisible() bool { return m.usageVisible.Load() }

func (m *mockGUIBackend) StartLeaseMonitor(onHumanYield func(reason string), expiresAt time.Time) error {
	m.leaseStarts++
	m.onHumanYield = onHumanYield
	m.leaseStopped = false
	return nil
}

func (m *mockGUIBackend) StopLeaseMonitor() (string, bool) {
	m.leaseStopped = true
	return "", m.focusRestoreFailed
}

func TestDesktopUseCanEndAndExpireIndependentlyOfLease(t *testing.T) {
	backend := &mockGUIBackend{}
	worker := NewWorker(backend, nil)
	t.Cleanup(func() { worker.endUsage("", false) })
	obs, _, err := worker.Observe(protocol.GUIObserveParams{})
	if err != nil {
		t.Fatal(err)
	}
	if obs.UsageID == "" || !worker.Status().OverlayVisible || worker.Status().Active {
		t.Fatalf("an observation must display the notice without acquiring a lease: %+v", worker.Status())
	}
	backend.onUsageEnd()
	if status := worker.Status(); status.UsageID != "" || !status.UsageEndedByUser || status.OverlayVisible {
		t.Fatalf("the user-end signal did not stop desktop use: %+v", status)
	}
	if _, _, err := worker.Observe(protocol.GUIObserveParams{}); err == nil {
		t.Fatal("an implicit observation restarted use after the user ended it")
	}
	if _, _, err := worker.Act(protocol.GUIActParams{SnapshotID: obs.SnapshotID, ControlRef: "c1", Action: "set_text"}); err == nil {
		t.Fatal("an old control reference worked after the user ended use")
	}
	worker.usageTimeout = 100 * time.Millisecond
	restarted, err := worker.useDesktop("", true)
	if err != nil || restarted == "" || restarted == obs.UsageID {
		t.Fatalf("explicit begin failed: id=%s err=%v", restarted, err)
	}
	if _, _, err := worker.Observe(protocol.GUIObserveParams{UsageID: obs.UsageID}); err == nil {
		t.Fatal("an ended usage ID worked after a new begin")
	}
	worker.endUsage(obs.UsageID, false)
	if status := worker.Status(); status.UsageID != restarted {
		t.Fatalf("another usage ID ended the current use: %+v", status)
	}
	if _, err := worker.Wait(context.Background(), protocol.GUIWaitParams{
		UsageID: restarted, WindowTitle: "missing window", TimeoutMs: 1000, PollMs: 10,
	}); err == nil {
		t.Fatal("internal capture polling kept an inactive desktop use alive")
	}
	worker.leaseMu.Lock()
	worker.leaseMu.Unlock()
	if status := worker.Status(); status.UsageID != "" || status.OverlayVisible {
		t.Fatalf("the inactivity timer did not end use: %+v", status)
	}
}

type mockDesktop struct {
	*mockGUIBackend
	mode string
}

func (m *mockDesktop) desktopMode() string { return m.mode }

func TestGUIWorkerObserveActStaleOcclusionAndHumanYield(t *testing.T) {
	stateDir := t.TempDir()
	ep, err := platform.GUIWorkerEndpoint(stateDir)
	if err != nil {
		t.Fatal(err)
	}

	mock := &mockGUIBackend{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr := NewManager(stateDir, platform.NewLocalIPC())
	start := func(backend Backend, endpoint string) {
		t.Helper()
		worker := NewWorker(backend, platform.NewLocalIPC())
		go func() { _ = worker.Serve(ctx, endpoint, false) }()
		deadline := time.Now().Add(2 * time.Second)
		for {
			if _, err := mgr.pingWorker(ctx, endpoint); err == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("mock desktop did not start")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	var route protocol.GUILeaseParams
	wantIsolated := protocol.CapUnsupported
	if runtime.GOOS == "windows" {
		// Exercise child routing independently of the main desktop notice.
		start(&mockDesktop{&mockGUIBackend{}, "background"}, ep)
		if got := mgr.checkChild(ctx, ep); got.State != protocol.CapSessionUnavailable {
			t.Fatalf("unexpected child: %+v", got)
		}
		start(&mockDesktop{mock, "child"}, ep+"-child")
		route.Desktop = "child"
		wantIsolated = protocol.CapAvailable
	} else {
		start(mock, ep)
	}
	obsCap, inpCap, isoCap, epoch := mgr.ProbeCapabilities(ctx)
	if obsCap.State != protocol.CapAvailable || inpCap.State != protocol.CapAvailable || isoCap.State != wantIsolated || epoch == "" {
		t.Fatalf("unexpected GUI capabilities: obs=%+v inp=%+v iso=%+v epoch=%q", obsCap, inpCap, isoCap, epoch)
	}
	use, err := mgr.DesktopUse(ctx, true, route)
	if err != nil || use.UsageID == "" || use.Active || !use.OverlayVisible {
		t.Fatalf("explicit desktop use did not begin: status=%+v err=%v", use, err)
	}

	// 1. Control path (no real mouse/keyboard input).
	obs, err := mgr.Observe(ctx, protocol.GUIObserveParams{UsageID: use.UsageID, IncludeControls: true})
	if err != nil || obs.UsageID != use.UsageID {
		t.Fatalf("Observe: result=%+v err=%v", obs, err)
	}
	actRes, err := mgr.Act(ctx, protocol.GUIActParams{
		RequestID:    "gui-1",
		SnapshotID:   obs.SnapshotID,
		SessionEpoch: obs.SessionEpoch,
		Action:       "set_text",
		ControlRef:   "c1",
		Text:         "中文测试标记",
	})
	if err != nil || actRes.UsedRealInput || actRes.Mechanism != "control_api" || !actRes.SaveVerificationRequired {
		t.Fatalf("control_api action failed: res=%+v err=%v", actRes, err)
	}
	if mock.controlText != "中文测试标记" {
		t.Fatalf("control text not updated: %q", mock.controlText)
	}

	// 2. Coordinate path with 2x downscale mapping: img(50, 75) on 400x300 -> window(100,200,800x600) => screen(200, 350).
	x, y := 50, 75
	actRes2, err := mgr.Act(ctx, protocol.GUIActParams{
		RequestID:       "gui-2",
		SnapshotID:      obs.SnapshotID,
		SessionEpoch:    obs.SessionEpoch,
		Action:          "click",
		X:               &x,
		Y:               &y,
		LeaseDurationMs: 2500,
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
	st, err := mgr.LeaseCommand(ctx, "gui.status", route)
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
	end, err := mgr.DesktopUse(ctx, false, protocol.GUILeaseParams{UsageID: use.UsageID})
	if err != nil || end.UsageID != "" || end.OverlayVisible {
		t.Fatalf("explicit desktop use did not end: status=%+v err=%v", end, err)
	}
}

func TestGUILeasePreflightExpiryAndRecovery(t *testing.T) {
	backend := &mockGUIBackend{occluded: true}
	worker := NewWorker(backend, nil)
	t.Cleanup(func() { worker.endUsage("", false) })
	snapshot, _, err := worker.Observe(protocol.GUIObserveParams{})
	if err != nil {
		t.Fatal(err)
	}
	x, y := 20, 20
	click := protocol.GUIActParams{SnapshotID: snapshot.SnapshotID, Action: "click", X: &x, Y: &y}
	if _, _, err = worker.Act(click); err == nil || backend.leaseStarts != 0 {
		t.Fatalf("occluded action started a lease: %v, starts=%d", err, backend.leaseStarts)
	}
	backend.occluded = false
	if _, err := worker.AcquireLease(protocol.GUILeaseParams{DurationMs: 30}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(time.Second); ; {
		worker.leaseMu.Lock()
		stopped := backend.leaseStopped
		worker.leaseMu.Unlock()
		if stopped {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("lease did not expire without another GUI call")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if status := worker.Status(); status.Active || !status.OverlayVisible {
		t.Fatalf("the idle use notice should remain after lease expiry: %+v", status)
	}
	if _, _, err = worker.Act(click); err != nil {
		t.Fatal(err)
	}
	if worker.Status().Active {
		t.Fatal("automatic lease survived the completed action")
	}
	click.LeaseDurationMs = 2500
	if _, _, err = worker.Act(click); err != nil {
		t.Fatal(err)
	}
	backend.onHumanYield("physical_keyboard_input")
	backend.recentInput = true
	if _, err := worker.AcquireLease(protocol.GUILeaseParams{}); err == nil {
		t.Fatal("lease acquired during human-input cooldown")
	}
	current, _, err := worker.Observe(protocol.GUIObserveParams{IncludeControls: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := worker.Act(protocol.GUIActParams{SnapshotID: current.SnapshotID, Action: "set_text", ControlRef: "c1", Text: "updated"}); err == nil {
		t.Fatal("control set_text ran while the human was still active")
	}
	click.SnapshotID = current.SnapshotID
	click.LeaseDurationMs = 0
	starts := backend.leaseStarts
	if _, _, err := worker.Act(click); err == nil {
		t.Fatal("physical action acquired the lease while the human was still active")
	}
	if backend.leaseStarts != starts {
		t.Fatal("an overlay appeared before the desktop became idle")
	}
	backend.recentInput = false
	if _, _, err := worker.Act(protocol.GUIActParams{SnapshotID: current.SnapshotID, Action: "set_text", ControlRef: "c1", Text: "updated"}); err != nil || backend.controlText != "updated" {
		t.Fatalf("fresh control action after desktop became quiet: %q, %v", backend.controlText, err)
	}
	if _, _, err := worker.Act(click); err != nil {
		t.Fatalf("fresh click after the desktop became quiet: %v", err)
	}
	if status := worker.Status(); status.Active || status.HumanYielded {
		t.Fatalf("automatic lease was not released after the recovered action: %+v", status)
	}
}
