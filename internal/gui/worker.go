package gui

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// CapturedSnapshot holds backend observation data before coordinate normalization and caching.
type CapturedSnapshot struct {
	ImageBytes   []byte
	ImageMime    string
	ImageWidth   int
	ImageHeight  int
	ScreenBounds protocol.Rect
	WindowHandle uintptr
	WindowTitle  string
	WindowBounds *protocol.Rect
	DPIScale     float64
	Controls     []StoredControl
}

// StoredControl pairs public GUIControl metadata with native OS handle info.
type StoredControl struct {
	Public protocol.GUIControl
	Handle uintptr
}

// Backend abstracts OS-specific desktop capture, control automation, input injection, and human-input monitoring.
type Backend interface {
	Name() string
	Available() (bool, string)
	Observe(params protocol.GUIObserveParams) (*CapturedSnapshot, error)
	ValidateSnapshotStillValid(snap *StoredSnapshot) error
	ActControl(snap *StoredSnapshot, ctrl *StoredControl, params protocol.GUIActParams) (mechanism string, usedRealInput bool, err error)
	ActCoordinate(snap *StoredSnapshot, screenX, screenY int, params protocol.GUIActParams) error
	StartLeaseMonitor(onHumanYield func(reason string), bannerText string) error
	StopLeaseMonitor()
}

// StoredSnapshot is cached by the GUI worker until replaced, expired, or invalidated by human yield/session change.
type StoredSnapshot struct {
	ID           string
	SessionEpoch string
	Captured     *CapturedSnapshot
	ImageToken   string
	ImageSHA256  string
	CreatedAt    time.Time
}

// Worker serves desktop observation, action, condition wait, and shared-desktop lease over user-private LocalIPC.
type Worker struct {
	backend Backend
	ipc     platform.LocalIPC

	mu             sync.Mutex
	sessionEpoch   string
	snapshots      map[string]*StoredSnapshot
	leaseActive    bool
	leaseExpiresAt time.Time
	humanYielded   bool
	yieldReason    string
	overlayVisible bool
	emergencyKey   string
}

func NewWorker(backend Backend, ipc platform.LocalIPC) *Worker {
	if backend == nil {
		backend = NewPlatformBackend()
	}
	if ipc == nil {
		ipc = platform.NewLocalIPC()
	}
	return &Worker{
		backend:      backend,
		ipc:          ipc,
		sessionEpoch: uuid.NewString(),
		snapshots:    make(map[string]*StoredSnapshot),
		emergencyKey: "Ctrl+Alt+Pause (or any physical mouse/keyboard input)",
	}
}

func (w *Worker) SessionEpoch() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sessionEpoch
}

// TriggerHumanYield immediately revokes the active lease, rotates session_epoch, and invalidates all cached snapshots.
func (w *Worker) TriggerHumanYield(reason string) {
	w.mu.Lock()
	if !w.leaseActive && w.humanYielded {
		w.mu.Unlock()
		return
	}
	w.leaseActive = false
	w.overlayVisible = false
	w.humanYielded = true
	w.yieldReason = reason
	w.sessionEpoch = uuid.NewString()
	w.snapshots = make(map[string]*StoredSnapshot)
	w.mu.Unlock()

	w.backend.StopLeaseMonitor()
}

// Serve listens on the user-private GUI worker IPC endpoint until ctx is cancelled.
func (w *Worker) Serve(ctx context.Context, endpoint string) error {
	ln, err := w.ipc.Listen(endpoint)
	if err != nil {
		return err
	}
	defer ln.Close()
	defer w.backend.StopLeaseMonitor()

	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go w.handleConn(ctx, conn)
	}
}

func (w *Worker) handleConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	var req protocol.RPCRequest
	if err := json.NewDecoder(bufio.NewReader(conn)).Decode(&req); err != nil {
		return
	}
	res, err := w.dispatch(ctx, req.Method, req.Params)
	resp := protocol.RPCResponse{JSONRPC: "2.0", ID: req.ID}
	if err != nil {
		var re *protocol.RPCError
		if errors.As(err, &re) {
			resp.Error = re
		} else {
			resp.Error = protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectUnknown, err.Error(), "", nil)
		}
	} else if res != nil {
		if raw, merr := json.Marshal(res); merr == nil {
			resp.Result = raw
		}
	}
	_ = json.NewEncoder(conn).Encode(resp)
}

func (w *Worker) dispatch(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	switch method {
	case "worker.ping":
		avail, reason := w.backend.Available()
		return map[string]any{
			"available":     avail,
			"reason":        reason,
			"backend":       w.backend.Name(),
			"session_epoch": w.SessionEpoch(),
		}, nil
	case "gui.status":
		return w.Status(), nil
	case "gui.lease_acquire":
		var p protocol.GUILeaseParams
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &p)
		}
		return w.AcquireLease(p)
	case "gui.lease_release":
		return w.ReleaseLease(), nil
	case "gui.observe":
		var p protocol.GUIObserveParams
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, err.Error(), "", nil)
			}
		}
		res, img, err := w.Observe(p)
		if err != nil {
			return nil, err
		}
		return map[string]any{"result": res, "raw_image": img}, nil
	case "gui.act":
		var p protocol.GUIActParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, err.Error(), "", nil)
		}
		res, img, err := w.Act(p)
		if err != nil {
			return nil, err
		}
		return map[string]any{"result": res, "raw_image": img}, nil
	case "gui.wait":
		var p protocol.GUIWaitParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, err.Error(), "", nil)
		}
		return w.Wait(ctx, p)
	default:
		return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "unknown gui worker method: "+method, "", nil)
	}
}

func (w *Worker) checkLeaseExpiryLocked() {
	if w.leaseActive && !w.leaseExpiresAt.IsZero() && time.Now().After(w.leaseExpiresAt) {
		w.leaseActive = false
		w.overlayVisible = false
		go w.backend.StopLeaseMonitor()
	}
}

func (w *Worker) Status() *protocol.GUILeaseStatus {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.checkLeaseExpiryLocked()
	var exp *time.Time
	if w.leaseActive && !w.leaseExpiresAt.IsZero() {
		t := w.leaseExpiresAt
		exp = &t
	}
	return &protocol.GUILeaseStatus{
		Active:         w.leaseActive,
		SessionEpoch:   w.sessionEpoch,
		ExpiresAt:      exp,
		HumanYielded:   w.humanYielded,
		YieldReason:    w.yieldReason,
		EmergencyKey:   w.emergencyKey,
		OverlayVisible: w.overlayVisible,
	}
}

func (w *Worker) AcquireLease(params protocol.GUILeaseParams) (*protocol.GUILeaseStatus, error) {
	if avail, reason := w.backend.Available(); !avail {
		return nil, protocol.CapabilityUnavailableError("gui_input", protocol.CapabilityStatus{
			State:  protocol.CapSessionUnavailable,
			Reason: reason,
		})
	}
	dur := time.Duration(params.DurationMs) * time.Millisecond
	if dur <= 0 {
		dur = 30 * time.Second
	}
	if dur > 5*time.Minute {
		dur = 5 * time.Minute
	}
	banner := fmt.Sprintf("Infini Remote AI controlling desktop (%ds) - move mouse or press any key to pause", int(dur.Seconds()))
	if params.Reason != "" {
		banner = fmt.Sprintf("Infini Remote AI: %s (%ds) - move mouse/key to pause", params.Reason, int(dur.Seconds()))
	}

	if err := w.backend.StartLeaseMonitor(w.TriggerHumanYield, banner); err != nil {
		return nil, protocol.CapabilityUnavailableError("gui_input", protocol.CapabilityStatus{
			State:  protocol.CapPermissionRequired,
			Reason: fmt.Sprintf("start lease monitor: %v", err),
		})
	}

	w.mu.Lock()
	w.leaseActive = true
	w.leaseExpiresAt = time.Now().Add(dur)
	w.humanYielded = false
	w.yieldReason = ""
	w.overlayVisible = true
	w.mu.Unlock()

	return w.Status(), nil
}

func (w *Worker) ReleaseLease() *protocol.GUILeaseStatus {
	w.mu.Lock()
	w.leaseActive = false
	w.overlayVisible = false
	w.mu.Unlock()
	w.backend.StopLeaseMonitor()
	return w.Status()
}

func (w *Worker) Observe(params protocol.GUIObserveParams) (*protocol.GUIObserveResult, []byte, error) {
	if avail, reason := w.backend.Available(); !avail {
		return nil, nil, protocol.CapabilityUnavailableError("gui_observe", protocol.CapabilityStatus{
			State:  protocol.CapSessionUnavailable,
			Reason: reason,
		})
	}
	capSnap, err := w.backend.Observe(params)
	if err != nil {
		return nil, nil, err
	}

	w.mu.Lock()
	w.checkLeaseExpiryLocked()
	epoch := w.sessionEpoch
	leaseActive := w.leaseActive
	humanYielded := w.humanYielded

	snapID := "snap-" + uuid.NewString()[:8]
	imgToken := "img-" + uuid.NewString()[:8]
	imgHash := platform.SHA256Hex(capSnap.ImageBytes)

	if len(w.snapshots) >= 16 {
		// Evict oldest snapshot.
		var oldestID string
		var oldestTime time.Time
		for id, s := range w.snapshots {
			if oldestID == "" || s.CreatedAt.Before(oldestTime) {
				oldestID = id
				oldestTime = s.CreatedAt
			}
		}
		delete(w.snapshots, oldestID)
	}
	w.snapshots[snapID] = &StoredSnapshot{
		ID:           snapID,
		SessionEpoch: epoch,
		Captured:     capSnap,
		ImageToken:   imgToken,
		ImageSHA256:  imgHash,
		CreatedAt:    time.Now().UTC(),
	}
	w.mu.Unlock()

	pubControls := make([]protocol.GUIControl, 0, len(capSnap.Controls))
	for _, c := range capSnap.Controls {
		pubControls = append(pubControls, c.Public)
	}

	res := &protocol.GUIObserveResult{
		SnapshotID:   snapID,
		SessionEpoch: epoch,
		ImageWidth:   capSnap.ImageWidth,
		ImageHeight:  capSnap.ImageHeight,
		ScreenBounds: capSnap.ScreenBounds,
		WindowTitle:  capSnap.WindowTitle,
		WindowBounds: capSnap.WindowBounds,
		DPIScale:     capSnap.DPIScale,
		ImageMime:    capSnap.ImageMime,
		ImageToken:   imgToken,
		ImageSHA256:  imgHash,
		ImageSize:    int64(len(capSnap.ImageBytes)),
		Controls:     pubControls,
		LeaseActive:  leaseActive,
		HumanYielded: humanYielded,
	}
	if params.InlineImage && len(capSnap.ImageBytes) > 0 {
		res.ImageBase64 = base64.StdEncoding.EncodeToString(capSnap.ImageBytes)
	}
	return res, capSnap.ImageBytes, nil
}

func (w *Worker) Act(params protocol.GUIActParams) (*protocol.GUIActResult, []byte, error) {
	if avail, reason := w.backend.Available(); !avail {
		return nil, nil, protocol.CapabilityUnavailableError("gui_input", protocol.CapabilityStatus{
			State:  protocol.CapSessionUnavailable,
			Reason: reason,
		})
	}

	w.mu.Lock()
	w.checkLeaseExpiryLocked()
	if w.humanYielded {
		reason := w.yieldReason
		w.mu.Unlock()
		return nil, nil, protocol.StaleGUIRefError("desktop control yielded to human ("+reason+"); re-acquire lease and call gui.observe", map[string]any{
			"human_yielded": true,
			"yield_reason":  reason,
		})
	}
	if params.SessionEpoch != "" && params.SessionEpoch != w.sessionEpoch {
		cur := w.sessionEpoch
		w.mu.Unlock()
		return nil, nil, protocol.StaleGUIRefError("session_epoch mismatch", map[string]any{
			"provided_epoch": params.SessionEpoch,
			"current_epoch":  cur,
		})
	}
	snap, ok := w.snapshots[params.SnapshotID]
	if !ok {
		w.mu.Unlock()
		return nil, nil, protocol.StaleGUIRefError("snapshot_id expired or invalidated", map[string]any{
			"snapshot_id": params.SnapshotID,
		})
	}
	leaseActive := w.leaseActive
	w.mu.Unlock()

	if err := w.backend.ValidateSnapshotStillValid(snap); err != nil {
		return nil, nil, err
	}

	// Path 1: Control-targeted action (prefers Layer 1 non-mouse/keyboard control API).
	if params.ControlRef != "" {
		var targetCtrl *StoredControl
		for i := range snap.Captured.Controls {
			if snap.Captured.Controls[i].Public.Ref == params.ControlRef {
				targetCtrl = &snap.Captured.Controls[i]
				break
			}
		}
		if targetCtrl == nil {
			return nil, nil, protocol.StaleGUIRefError("control_ref not found in snapshot", map[string]any{"control_ref": params.ControlRef})
		}

		// Ensure lease if control action may need real input.
		if params.AllowRealInput && !leaseActive && params.Action != "set_text" && params.Action != "invoke" {
			if _, err := w.AcquireLease(protocol.GUILeaseParams{DurationMs: params.LeaseDurationMs}); err != nil {
				return nil, nil, err
			}
		}

		mech, usedReal, err := w.backend.ActControl(snap, targetCtrl, params)
		if err != nil {
			return nil, nil, err
		}
		return w.finishAct(params, mech, usedReal)
	}

	// Path 2: Coordinate-targeted action (maps screenshot pixel -> screen coordinate -> requires shared-desktop lease).
	if params.X == nil || params.Y == nil {
		if params.Action == "key" || params.Action == "type" {
			if !leaseActive {
				if _, err := w.AcquireLease(protocol.GUILeaseParams{DurationMs: params.LeaseDurationMs}); err != nil {
					return nil, nil, err
				}
			}
			if err := w.backend.ActCoordinate(snap, snap.Captured.ScreenBounds.X, snap.Captured.ScreenBounds.Y, params); err != nil {
				return nil, nil, err
			}
			return w.finishAct(params, "send_input", true)
		}
		return nil, nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "either control_ref or (x, y) coordinates must be provided", "", nil)
	}

	screenX, screenY, err := MapImageToScreen(snap.Captured, *params.X, *params.Y)
	if err != nil {
		return nil, nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, err.Error(), "", nil)
	}

	if !leaseActive {
		if _, err := w.AcquireLease(protocol.GUILeaseParams{DurationMs: params.LeaseDurationMs}); err != nil {
			return nil, nil, err
		}
	}

	// Re-check human yield immediately before injecting input.
	w.mu.Lock()
	if w.humanYielded {
		w.mu.Unlock()
		return nil, nil, protocol.StaleGUIRefError("desktop control yielded to human before injection", map[string]any{"human_yielded": true})
	}
	w.mu.Unlock()

	if err := w.backend.ActCoordinate(snap, screenX, screenY, params); err != nil {
		return nil, nil, err
	}
	return w.finishAct(params, "send_input", true)
}

func (w *Worker) finishAct(params protocol.GUIActParams, mech string, usedReal bool) (*protocol.GUIActResult, []byte, error) {
	w.mu.Lock()
	yielded := w.humanYielded
	w.mu.Unlock()

	res := &protocol.GUIActResult{
		Delivered:     true,
		Mechanism:     mech,
		UsedRealInput: usedReal,
		HumanYielded:  yielded,
	}
	var rawImg []byte
	if params.ObserveAfter && !yielded {
		obs, img, err := w.Observe(protocol.GUIObserveParams{IncludeControls: params.ControlRef != ""})
		if err == nil {
			res.ObservedAfter = obs
			rawImg = img
		}
	}
	return res, rawImg, nil
}

func (w *Worker) Wait(ctx context.Context, params protocol.GUIWaitParams) (*protocol.GUIWaitResult, error) {
	timeout := time.Duration(params.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	poll := time.Duration(params.PollMs) * time.Millisecond
	if poll <= 0 {
		poll = 250 * time.Millisecond
	}
	deadline := time.Now().Add(timeout)

	for {
		obs, _, err := w.Observe(protocol.GUIObserveParams{
			WindowTitle:     params.WindowTitle,
			IncludeControls: params.ControlName != "",
		})
		if err == nil {
			matched := true
			if params.WindowTitle != "" && !strings.Contains(strings.ToLower(obs.WindowTitle), strings.ToLower(params.WindowTitle)) {
				matched = false
			}
			if matched && params.ControlName != "" {
				foundCtrl := false
				want := strings.ToLower(params.ControlName)
				for _, c := range obs.Controls {
					if strings.Contains(strings.ToLower(c.Name), want) {
						foundCtrl = true
						break
					}
				}
				matched = foundCtrl
			}
			if matched {
				return &protocol.GUIWaitResult{Matched: true, Snapshot: obs}, nil
			}
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return &protocol.GUIWaitResult{Matched: false}, nil
		}
		select {
		case <-ctx.Done():
			return &protocol.GUIWaitResult{Matched: false}, nil
		case <-time.After(poll):
		}
	}
}

// MapImageToScreen converts screenshot pixel coordinates (origin top-left of returned image)
// to physical virtual desktop screen coordinates accounting for crop offset and downscaling.
func MapImageToScreen(snap *CapturedSnapshot, imgX, imgY int) (int, int, error) {
	if snap.ImageWidth <= 0 || snap.ImageHeight <= 0 {
		return 0, 0, fmt.Errorf("invalid snapshot image dimensions")
	}
	if imgX < 0 || imgY < 0 || imgX >= snap.ImageWidth || imgY >= snap.ImageHeight {
		return 0, 0, fmt.Errorf("image coordinates (%d,%d) outside snapshot bounds (%dx%d)", imgX, imgY, snap.ImageWidth, snap.ImageHeight)
	}
	origin := snap.ScreenBounds
	if snap.WindowBounds != nil {
		origin = *snap.WindowBounds
	}
	scaleX := float64(origin.W) / float64(snap.ImageWidth)
	scaleY := float64(origin.H) / float64(snap.ImageHeight)
	sx := origin.X + int(float64(imgX)*scaleX+0.5)
	sy := origin.Y + int(float64(imgY)*scaleY+0.5)
	return sx, sy, nil
}
