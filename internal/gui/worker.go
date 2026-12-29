package gui

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// CapturedSnapshot holds backend observation data before coordinate normalization and caching.
type CapturedSnapshot struct {
	ImageBytes        []byte
	ImageMime         string
	ImageWidth        int
	ImageHeight       int
	ScreenBounds      protocol.Rect
	WindowHandle      uintptr
	ForegroundWindow  uintptr
	OverlayRegions    []protocol.Rect
	WindowTitle       string
	WindowBounds      *protocol.Rect
	WindowMinimized   bool
	WindowProcessID   uint32
	DPIScale          float64
	Controls          []StoredControl
	jpegQuality       int
	macGeneration     uint64
	macWindowBounds   *protocol.Rect
	macDesktopWindows []macDesktopWindow
}

type macDesktopWindow struct {
	id, pid uint32
	bounds  protocol.Rect
	title   string
}

// StoredControl pairs public GUIControl metadata with native OS handle info.
type StoredControl struct {
	Public protocol.GUIControl
	Handle uintptr
	uiaID  []int32
	axRef  string
}

// Backend abstracts OS-specific desktop capture, control automation, input injection, and human-input monitoring.
type Backend interface {
	Name() string
	Available() (bool, string)
	Observe(params protocol.GUIObserveParams) (*CapturedSnapshot, error)
	ValidateSnapshotStillValid(snap *StoredSnapshot) error
	ValidateControl(snap *StoredSnapshot, params protocol.GUIActParams) error
	ActControl(snap *StoredSnapshot, ctrl *StoredControl, params protocol.GUIActParams, checkLease func() error) (string, error)
	ValidateInput(snap *StoredSnapshot, screenX, screenY int, params protocol.GUIActParams) error
	ActCoordinate(snap *StoredSnapshot, screenX, screenY int, params protocol.GUIActParams, progress *textInputProgress, checkLease func() error) error
	WaitForIdle(checkUse func() error) error
	StartUsage(onUserEnd func()) error
	StopUsage()
	OverlayVisible() bool
	StartLeaseMonitor(onHumanYield func(reason string), expiresAt time.Time) error
	StopLeaseMonitor() (string, bool) // Physical input observed before teardown (if any), and whether focus restoration failed.
	Close()
}

// captureBackend reports desktop observation independently of input.
type captureBackend interface {
	captureCapability() protocol.CapabilityStatus
}

type inputBackend interface {
	inputCapability() protocol.CapabilityStatus
}

func (w *Worker) desktopMode() string {
	if b, ok := w.backend.(interface{ desktopMode() string }); ok {
		return b.desktopMode()
	}
	return ""
}

func (w *Worker) captureCapability() protocol.CapabilityStatus {
	if backend, ok := w.backend.(captureBackend); ok {
		return backend.captureCapability()
	}
	available, reason := w.backend.Available()
	state := protocol.CapSessionUnavailable
	if available {
		state = protocol.CapAvailable
	}
	return protocol.CapabilityStatus{State: state, Reason: reason}
}

func (w *Worker) checkInputCapability() error {
	if backend, ok := w.backend.(inputBackend); ok {
		if status := backend.inputCapability(); status.State != protocol.CapAvailable {
			return protocol.CapabilityUnavailableError("gui_input", status)
		}
		return nil
	}
	if _, ok := w.backend.(captureBackend); ok {
		return protocol.CapabilityUnavailableError("gui_input", captureOnlyInput)
	}
	if available, reason := w.backend.Available(); !available {
		return protocol.CapabilityUnavailableError("gui_input", protocol.CapabilityStatus{
			State: protocol.CapSessionUnavailable, Reason: reason,
		})
	}
	return nil
}

type textInputProgress struct {
	leaseExpires time.Time
	injected     int
	confirmed    *int
	verification protocol.GUITextVerification
	release      func()
}

// StoredSnapshot is cached by the GUI worker until replaced, expired, or invalidated by human yield/session change.
type StoredSnapshot struct {
	ID            string
	SessionEpoch  string
	Captured      *CapturedSnapshot
	ImageToken    string
	ImageSHA256   string
	CreatedAt     time.Time
	observeParams protocol.GUIObserveParams
}

// Worker serves desktop observation, action, condition wait, and shared-desktop lease over user-private LocalIPC.
type Worker struct {
	childGate    sync.RWMutex
	retiring     bool
	draining     bool
	releaseState string
	backend      Backend
	ipc          platform.LocalIPC

	mu                 sync.Mutex
	actionGate         chan struct{}
	leaseMu            sync.Mutex
	leaseGeneration    uint64
	leaseTimer         *time.Timer
	sessionEpoch       string
	epochDone          chan struct{}
	snapshots          map[string]*StoredSnapshot
	leaseActive        bool
	leaseEpoch         string
	leaseExpiresAt     time.Time
	humanYielded       bool
	yieldReason        string
	focusRestoreFailed bool
	usageID            string
	usageBlocked       bool
	backgroundOnly     bool
	notice             *usageNotice
	usageTimer         *time.Timer
	usageDeadline      time.Time
	usageTimeout       time.Duration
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
		actionGate:   make(chan struct{}, 1),
		ipc:          ipc,
		sessionEpoch: uuid.NewString(),
		snapshots:    make(map[string]*StoredSnapshot),
		usageTimeout: desktopUsageTimeout,
	}
}

func (w *Worker) SessionEpoch() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sessionEpoch
}

// Caller holds w.mu. Wake all gui.wait callers immediately, including those
// waiting for a long poll interval on an app without AX notifications.
func (w *Worker) invalidateSnapshotsLocked() {
	w.sessionEpoch = uuid.NewString()
	clear(w.snapshots)
	if w.epochDone != nil {
		close(w.epochDone)
		w.epochDone = nil
	}
}

const humanInputCooldown = 2 * time.Second

const maxDesktopLeaseMs = 3000
const textMaxUnreadableRunes = 24
const textMaxInFlightRunes = 24

var fullscreenIdleThreshold = sync.OnceValue(func() time.Duration {
	if seconds, err := strconv.Atoi(os.Getenv("RW_GUI_FULLSCREEN_IDLE_SECONDS")); err == nil && seconds > 0 && seconds <= 86400 {
		return time.Duration(seconds) * time.Second
	}
	return 5 * time.Minute
})

const focusRestoreWarning = "The desktop did not return keyboard focus to the previous foreground window after the action"

func normalizeControlText(text string) string {
	return strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
}

// endLease serializes monitor teardown with any new acquisition. Each hook and timer
// is bound to the generation that created it.
func (w *Worker) endLease(generation uint64, humanReason string) bool {
	w.leaseMu.Lock()
	defer w.leaseMu.Unlock()
	return w.stopLease(generation, humanReason)
}

func (w *Worker) stopLease(generation uint64, humanReason string) bool {
	w.mu.Lock()
	if !w.leaseActive || (generation != 0 && w.leaseGeneration != generation) {
		w.mu.Unlock()
		return false
	}
	w.leaseActive = false
	w.leaseExpiresAt = time.Time{}
	w.leaseTimer.Stop()
	w.mu.Unlock()
	observed, focusRestoreFailed := w.backend.StopLeaseMonitor()
	if humanReason == "" {
		humanReason = observed
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	// A pause or takeover may already have fenced this lease. A delayed
	// monitor result must not invalidate fresh observations after resume.
	if w.leaseEpoch != w.sessionEpoch {
		return false
	}
	w.focusRestoreFailed = focusRestoreFailed && humanReason == ""
	if humanReason != "" {
		w.humanYielded = true
		w.yieldReason = humanReason
		w.invalidateSnapshotsLocked()
		return false
	}
	return focusRestoreFailed
}

// Serve listens on the user-private GUI worker IPC endpoint until ctx is cancelled.
// RunDesktop runs a worker in its interactive session. AppKit owns the main thread on macOS.
func (w *Worker) RunDesktop(ctx context.Context, endpoint string, managed bool) error {
	if runner, ok := w.backend.(interface{ runDesktop(func() error) error }); ok {
		return runner.runDesktop(func() error { return w.Serve(ctx, endpoint, managed) })
	}
	return w.Serve(ctx, endpoint, managed)
}

func (w *Worker) Serve(ctx context.Context, endpoint string, managed bool) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ln, err := w.ipc.Listen(endpoint)
	if err != nil {
		return err
	}
	defer ln.Close()
	defer w.backend.Close()
	defer w.endLease(0, "")
	defer w.shutdownUsage()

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
		go w.handleConn(ctx, conn, managed, cancel)
	}
}

func (w *Worker) handleConn(ctx context.Context, conn net.Conn, managed bool, shutdown context.CancelFunc) {
	defer conn.Close()
	var req protocol.RPCRequest
	if err := json.NewDecoder(bufio.NewReader(conn)).Decode(&req); err != nil {
		return
	}
	if req.Method == "worker.shutdown" && managed {
		_ = json.NewEncoder(conn).Encode(protocol.RPCResponse{JSONRPC: "2.0", ID: req.ID, Result: json.RawMessage(`{"ok":true}`)})
		shutdown()
		return
	}
	switch req.Method {
	case "gui.batch", "gui.browser_screen", "gui.wait", "gui.wait_controls", "gui.act":
		// One request per IPC connection. Stop pending input on disconnect.
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		go func() {
			_, _ = io.Copy(io.Discard, conn)
			cancel()
		}()
	}
	res, err := w.dispatch(ctx, req.Method, req.Params, managed)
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

func (w *Worker) dispatch(ctx context.Context, method string, raw json.RawMessage, managed bool) (any, error) {
	if w.desktopMode() == "child" {
		w.childGate.RLock()
		defer w.childGate.RUnlock()
		if w.retiring || (w.draining && method != "gui.use_end" && method != "gui.lease_release" && method != "gui.status" && method != "worker.ping") {
			return nil, desktopUsageEnded()
		}
	}
	switch method {
	case "worker.ping":
		capture := w.captureCapability()
		status := workerStatus{
			ReleaseBlocker: w.releaseState,
			DesktopMode:    w.desktopMode(),
			Available:      capture.State == protocol.CapAvailable, Reason: capture.Reason, Backend: w.backend.Name(), SessionEpoch: w.SessionEpoch(),
			Version: protocol.BuildVersion, Hash: platform.SelfBinaryHash(), Managed: managed,
		}
		if backend, ok := w.backend.(controlsBackend); ok {
			read := backend.controlsCapability(false)
			input := read
			if read.State == protocol.CapAvailable {
				input = backend.controlsCapability(true)
			}
			status.Controls, status.ControlsInput = &read, &input
		}
		if _, ok := w.backend.(captureBackend); ok {
			status.CaptureState = capture.State
			if backend, ok := w.backend.(inputBackend); ok {
				input := backend.inputCapability()
				status.Input = &input
			} else {
				status.CaptureOnly = true
			}
		}
		return status, nil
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
	case "gui.use_begin", "gui.use_end":
		var p protocol.GUILeaseParams
		if err := json.Unmarshal(raw, &p); len(raw) > 0 && err != nil {
			return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, err.Error(), "", nil)
		}
		if method == "gui.use_begin" {
			if _, err := w.useDesktop("", true); err != nil {
				return nil, err
			}
		} else {
			if err := w.endUsage(p.UsageID, false); err != nil {
				return nil, err
			}
		}
		return w.Status(), nil
	case "gui.observe", "gui.observe_controls":
		var p protocol.GUIObserveParams
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, err.Error(), "", nil)
			}
		}
		p.ControlsOnly = p.ControlsOnly || method == "gui.observe_controls"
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
		res, img, err := w.act(ctx, p)
		if err != nil {
			return nil, err
		}
		return map[string]any{"result": res, "raw_image": img}, nil
	case "gui.browser_screen":
		var p protocol.BrowserParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, err.Error(), "", nil)
		}
		return w.browserScreen(ctx, p)
	case "gui.batch":
		var p protocol.GUIBatchParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, err.Error(), "", nil)
		}
		return w.batch(ctx, p)
	case "gui.wait", "gui.wait_controls":
		var p protocol.GUIWaitParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, err.Error(), "", nil)
		}
		p.ControlsOnly = p.ControlsOnly || method == "gui.wait_controls"
		return w.wait(ctx, p)
	default:
		return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "unknown gui worker method: "+method, "", nil)
	}
}

func (w *Worker) Status() *protocol.GUILeaseStatus {
	w.mu.Lock()
	defer w.mu.Unlock()
	var exp *time.Time
	active := w.leaseActive && w.leaseEpoch == w.sessionEpoch
	if active && !w.leaseExpiresAt.IsZero() {
		t := w.leaseExpiresAt
		exp = &t
	}
	status := &protocol.GUILeaseStatus{
		MainControlAllowed: w.mainControlLocked(),
		DesktopMode:        w.desktopMode(),
		UsageID:            w.usageID,
		UsageEndedByUser:   w.usageBlocked,
		Active:             active,
		SessionEpoch:       w.sessionEpoch,
		ExpiresAt:          exp,
		HumanYielded:       w.humanYielded,
		YieldReason:        w.yieldReason,
		EmergencyKey:       "Move the physical mouse or press any physical key",
		OverlayVisible:     w.backend.OverlayVisible(),
		FocusRestoreFailed: w.focusRestoreFailed,
	}
	if status.DesktopMode == "isolated" {
		status.EmergencyKey = "Use the separate desktop's End button or send input in that session"
	} else if status.DesktopMode == "child" {
		status.EmergencyKey = "Close InfiniSession or use End inside the child session"
	} else if status.DesktopMode == "background" && !status.MainControlAllowed {
		status.EmergencyKey = "Use End on the desktop notice"
	}
	if status.FocusRestoreFailed {
		status.Warning = focusRestoreWarning
	}
	if w.notice != nil {
		status.NoticeMode = w.notice.view().mode()
	}
	return status
}

func (w *Worker) AcquireLease(params protocol.GUILeaseParams) (*protocol.GUILeaseStatus, error) {
	if w.desktopMode() == "background" {
		w.mu.Lock()
		allowed := w.mainControlLocked() && params.UsageID == w.usageID
		w.mu.Unlock()
		if !allowed {
			return nil, backgroundInputDenied()
		}
	}
	if err := w.checkInputCapability(); err != nil {
		return nil, err
	}
	id, err := w.useDesktop(params.UsageID, false)
	if err != nil {
		return nil, err
	}
	params.UsageID = id
	var validate func() error
	if backend, ok := w.backend.(interface{ ValidateStandaloneLease() error }); ok {
		validate = backend.ValidateStandaloneLease
		if err := validate(); err != nil {
			return nil, err
		}
	}
	_, _, err = w.acquireLease(context.Background(), params, validate)
	if err != nil {
		return nil, err
	}
	return w.Status(), nil
}

func (w *Worker) acquireLease(ctx context.Context, params protocol.GUILeaseParams, preflight func() error) (generation uint64, acquired bool, err error) {
	w.leaseMu.Lock()
	defer w.leaseMu.Unlock()
	w.mu.Lock()
	if w.desktopMode() == "background" && !w.mainControlLocked() {
		w.mu.Unlock()
		return 0, false, backgroundInputDenied()
	}
	active, current, leaseEpoch := w.leaseActive, w.leaseGeneration, w.leaseEpoch
	usageAllowed := w.usageID != "" && !w.usageBlocked && !w.heldLocked() && (params.UsageID == "" || params.UsageID == w.usageID)
	epoch := w.sessionEpoch
	w.mu.Unlock()
	if !usageAllowed {
		return 0, false, desktopUsageEnded()
	}
	if active {
		if leaseEpoch == epoch {
			return current, false, nil
		}
		// A local resume can race the previous lease's asynchronous cleanup.
		w.stopLease(current, "")
	}
	if err := w.checkInputCapability(); err != nil {
		return 0, false, err
	}
	checkUse := func() error {
		if err := checkActionContext(ctx); err != nil {
			return err
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.heldLocked() || w.sessionEpoch != epoch {
			return localHoldError()
		}
		if w.usageBlocked {
			return desktopUsageEnded()
		}
		return nil
	}
	if err := w.backend.WaitForIdle(checkUse); err != nil {
		var rpcErr *protocol.RPCError
		if errors.As(err, &rpcErr) {
			return 0, false, err
		}
		return 0, false, protocol.CapabilityUnavailableError("gui_input", protocol.CapabilityStatus{
			State: protocol.CapPermissionRequired, Reason: err.Error(),
		})
	}
	defer func() {
		if err != nil {
			w.backend.StopLeaseMonitor()
		}
	}()
	if preflight != nil {
		if err := preflight(); err != nil {
			return 0, false, err
		}
	}
	if err := checkUse(); err != nil {
		return 0, false, err
	}
	durationMs := params.DurationMs
	if durationMs <= 0 {
		durationMs = maxDesktopLeaseMs
	}
	expiresAt := time.Now().Add(time.Duration(min(durationMs, maxDesktopLeaseMs)) * time.Millisecond)
	// A monitor can enqueue a yield even if a simultaneous pause prevents
	// activation. Reserve its generation permanently before exposing callbacks.
	next := current + 1
	w.mu.Lock()
	w.leaseGeneration = next
	w.mu.Unlock()
	if err := w.backend.StartLeaseMonitor(func(reason string) { w.endLease(next, reason) }, expiresAt); err != nil {
		var rpcErr *protocol.RPCError
		if errors.As(err, &rpcErr) {
			return 0, false, err
		}
		return 0, false, protocol.CapabilityUnavailableError("gui_input", protocol.CapabilityStatus{
			State:  protocol.CapPermissionRequired,
			Reason: fmt.Sprintf("start lease monitor: %v", err),
		})
	}

	w.mu.Lock()
	if w.usageBlocked || w.heldLocked() || w.sessionEpoch != epoch {
		w.mu.Unlock()
		return 0, false, localHoldError()
	}
	w.leaseActive = true
	w.leaseEpoch = epoch
	w.leaseExpiresAt = expiresAt
	w.leaseTimer = time.AfterFunc(time.Until(expiresAt), func() { w.endLease(next, "") })
	w.humanYielded = false
	w.yieldReason = ""
	w.focusRestoreFailed = false
	w.mu.Unlock()

	return next, true, nil
}

func (w *Worker) ReleaseLease() *protocol.GUILeaseStatus {
	w.endLease(0, "")
	return w.Status()
}

func (w *Worker) Observe(params protocol.GUIObserveParams) (*protocol.GUIObserveResult, []byte, error) {
	if params.Quality < 0 || params.Quality > 100 {
		return nil, nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "JPEG quality must be between 1 and 100", "", nil)
	}
	if err := w.checkObservation(params); err != nil {
		return nil, nil, err
	}
	usageID, err := w.useDesktopFor(params.UsageID, false, params.ControlsOnly)
	if err != nil {
		return nil, nil, err
	}
	return w.captureForUsage(params, usageID, "", nil)
}

func (w *Worker) checkCaptureLocked(usageID, epoch string) error {
	if w.usageID != usageID || w.usageBlocked || w.heldLocked() {
		return desktopUsageEnded()
	}
	if w.sessionEpoch != epoch {
		return protocol.StaleGUIRefError("desktop session changed during capture", nil)
	}
	return nil
}

func (w *Worker) captureForUsage(params protocol.GUIObserveParams, usageID, epoch string, expectedWindow *CapturedSnapshot) (*protocol.GUIObserveResult, []byte, error) {
	w.mu.Lock()
	// Only a fresh observation can adopt the current epoch. Polls and action
	// follow-ups must stay in the epoch that started the request.
	if epoch == "" {
		epoch = w.sessionEpoch
	}
	err := w.checkCaptureLocked(usageID, epoch)
	w.mu.Unlock()
	if err != nil {
		return nil, nil, err
	}
	capSnap, err := w.observeTarget(params)
	if err != nil {
		return nil, nil, err
	}

	if expectedWindow != nil && (capSnap.WindowHandle != expectedWindow.WindowHandle ||
		capSnap.WindowProcessID != expectedWindow.WindowProcessID || capSnap.macGeneration != expectedWindow.macGeneration) {
		return nil, nil, protocol.StaleGUIRefError("the scoped window changed before follow-up capture", nil)
	}

	var imgToken, imgHash string
	if len(capSnap.ImageBytes) != 0 {
		imgToken = "img-" + uuid.NewString()[:8]
		imgHash = platform.SHA256Hex(capSnap.ImageBytes)
	}

	w.mu.Lock()
	if err := w.checkCaptureLocked(usageID, epoch); err != nil {
		w.mu.Unlock()
		return nil, nil, err
	}
	mainControl := w.mainControlLocked()
	leaseActive := w.leaseActive && w.leaseEpoch == epoch
	overlayVisible := w.backend.OverlayVisible()
	humanYielded := w.humanYielded

	snapID := "snap-" + uuid.NewString()[:8]
	if w.desktopMode() == "child" {
		snapID = childPrefix + snapID
	}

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
		ID:            snapID,
		SessionEpoch:  epoch,
		Captured:      capSnap,
		ImageToken:    imgToken,
		ImageSHA256:   imgHash,
		CreatedAt:     time.Now().UTC(),
		observeParams: params,
	}
	if w.notice != nil {
		w.notice.observed(w.snapshots[snapID])
	}
	w.mu.Unlock()

	pubControls := make([]protocol.GUIControl, 0, len(capSnap.Controls))
	for _, c := range capSnap.Controls {
		pubControls = append(pubControls, c.Public)
	}

	res := &protocol.GUIObserveResult{
		ControlsOnly:       params.ControlsOnly,
		MainControlAllowed: mainControl,
		DesktopMode:        w.desktopMode(),
		UsageID:            usageID,
		SnapshotID:         snapID,
		SessionEpoch:       epoch,
		ImageWidth:         capSnap.ImageWidth,
		ImageHeight:        capSnap.ImageHeight,
		ScreenBounds:       capSnap.ScreenBounds,
		WindowTitle:        capSnap.WindowTitle,
		WindowBounds:       capSnap.WindowBounds,
		WindowMinimized:    capSnap.WindowMinimized,
		DPIScale:           capSnap.DPIScale,
		ImageMime:          capSnap.ImageMime,
		ImageToken:         imgToken,
		ImageSHA256:        imgHash,
		ImageSize:          int64(len(capSnap.ImageBytes)),
		Controls:           pubControls,
		LeaseActive:        leaseActive,
		OverlayVisible:     overlayVisible,
		HumanYielded:       humanYielded,
	}
	if params.InlineImage && len(capSnap.ImageBytes) > 0 {
		res.ImageBase64 = base64.StdEncoding.EncodeToString(capSnap.ImageBytes)
	}
	return res, capSnap.ImageBytes, nil
}

func (w *Worker) Act(params protocol.GUIActParams) (*protocol.GUIActResult, []byte, error) {
	return w.act(context.Background(), params)
}

func (w *Worker) act(ctx context.Context, params protocol.GUIActParams) (*protocol.GUIActResult, []byte, error) {
	select {
	case w.actionGate <- struct{}{}:
	case <-ctx.Done():
		return nil, nil, checkActionContext(ctx)
	}
	defer func() { <-w.actionGate }()
	return w.actLocked(ctx, params)
}

func (w *Worker) actLocked(ctx context.Context, params protocol.GUIActParams) (*protocol.GUIActResult, []byte, error) {
	if err := checkActionContext(ctx); err != nil {
		return nil, nil, err
	}
	w.mu.Lock()
	epoch := w.sessionEpoch
	snap := w.snapshots[params.SnapshotID]
	usageID, blocked := w.usageID, w.usageBlocked
	mainControl := w.mainControlLocked()
	held := w.heldLocked()
	w.mu.Unlock()
	if held {
		return nil, nil, localHoldError()
	}
	if blocked {
		return nil, nil, desktopUsageEnded()
	}
	if params.SessionEpoch != "" && params.SessionEpoch != epoch {
		return nil, nil, protocol.StaleGUIRefError("session_epoch mismatch", map[string]any{
			"provided_epoch": params.SessionEpoch, "current_epoch": epoch,
		})
	}
	if snap == nil {
		return nil, nil, protocol.StaleGUIRefError("snapshot_id expired or invalidated", map[string]any{"snapshot_id": params.SnapshotID})
	}
	if snap.observeParams.ControlsOnly {
		if err := validateControlsOnlyAction(params); err != nil {
			return nil, nil, err
		}
	}
	direct := directControl(params)
	if direct {
		if err := w.checkControlCapability(); err != nil {
			return nil, nil, err
		}
	} else if err := w.checkInputCapability(); err != nil {
		return nil, nil, err
	}
	if _, err := w.useDesktop(usageID, false); err != nil {
		return nil, nil, err
	}
	if err := w.backend.ValidateSnapshotStillValid(snap); err != nil {
		return nil, nil, err
	}

	// Recheck local consent after native control lookup, immediately before
	// submission. No keyboard/mouse monitor is needed to enforce this fence.
	checkUse := func() error {
		if err := checkActionContext(ctx); err != nil {
			return err
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.usageBlocked || w.heldLocked() || usageID != w.usageID {
			return desktopUsageEnded()
		}
		if epoch != w.sessionEpoch || w.snapshots[snap.ID] != snap {
			return protocol.StaleGUIRefError("desktop or snapshot changed during control lookup", nil)
		}
		return nil
	}
	if w.desktopMode() == "background" && !mainControl {
		setter, ok := w.backend.(interface {
			SetBackgroundValue(*StoredSnapshot, protocol.GUIActParams, func() error) error
		})
		if !ok || !backgroundValueOnly(params) {
			return nil, nil, backgroundInputDenied()
		}
		if err := setter.SetBackgroundValue(snap, params, checkUse); err != nil {
			return nil, nil, err
		}
		return w.finishAct(snap, params, "ui_automation", false, usageID, textInputProgress{}, false)
	}
	if w.desktopMode() == "background" && !direct && !params.AllowRealInput {
		return nil, nil, backgroundInputDenied()
	}

	windowAction := params.Action == "restore" || params.Action == "maximize"
	if windowAction && (params.ControlRef != "" || params.X != nil || params.Y != nil || snap.Captured.WindowHandle == 0) {
		return nil, nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone,
			"restore and maximize require a window-scoped snapshot without a control or coordinates", "Observe the target window by title.", nil)
	}
	if snap.Captured.WindowMinimized && !windowAction {
		return nil, nil, protocol.StaleGUIRefError("the target window is minimized", map[string]any{"window_minimized": true})
	}
	input := params
	if params.ControlRef != "" || windowAction {
		var ctrl *StoredControl
		for i := range snap.Captured.Controls {
			if snap.Captured.Controls[i].Public.Ref == params.ControlRef {
				ctrl = &snap.Captured.Controls[i]
				break
			}
		}
		if ctrl == nil && !windowAction {
			return nil, nil, protocol.StaleGUIRefError("control_ref not found in snapshot", map[string]any{"control_ref": params.ControlRef})
		}
		if w.SessionEpoch() != epoch {
			return nil, nil, protocol.StaleGUIRefError("desktop session changed before the control action", nil)
		}
		var mechanism string
		var err error
		var focusRestoreFailed bool
		if direct {
			w.markActionWindow(snap, 0, 0, false)
			if err := checkUse(); err != nil {
				return nil, nil, err
			}
			mechanism, err = w.backend.ActControl(snap, ctrl, params, checkUse)
		} else if windowAction || params.Action == "click" || params.Action == "invoke" || params.Action == "set_text" || params.Action == "type" {
			validate := func() error { return w.backend.ValidateControl(snap, params) }
			if err := validate(); err != nil {
				return nil, nil, err
			}
			generation, acquired, checkLease, leaseErr := w.startActionLease(ctx, snap, usageID, params.LeaseDurationMs, validate)
			if leaseErr != nil {
				return nil, nil, leaseErr
			}
			w.markActionWindow(snap, 0, 0, false)
			mechanism, err = w.backend.ActControl(snap, ctrl, params, checkLease)
			if err != nil || (acquired && params.LeaseDurationMs <= 0) {
				focusRestoreFailed = w.endLease(generation, "")
			}
		} else {
			mechanism, err = w.backend.ActControl(snap, ctrl, params, nil)
		}
		if err == nil {
			return w.finishAct(snap, params, mechanism, false, usageID, textInputProgress{}, focusRestoreFailed)
		}
		var rpcErr *protocol.RPCError
		if windowAction || params.Action == "set_text" || !params.AllowRealInput || !errors.As(err, &rpcErr) ||
			rpcErr.Code != protocol.ErrCapabilityUnavailable || rpcErr.SideEffectState != protocol.SideEffectNone ||
			rpcErr.Details["state"] != protocol.CapUnsupported {
			return nil, nil, err
		}
		if err := checkUse(); err != nil {
			return nil, nil, err
		}
		if err := w.checkInputCapability(); err != nil {
			return nil, nil, err
		}
		if input.Action == "invoke" {
			input.Action = "click"
		}
		x := ctrl.Public.Bounds.X + ctrl.Public.Bounds.W/2
		y := ctrl.Public.Bounds.Y + ctrl.Public.Bounds.H/2
		input.X, input.Y = &x, &y
	}

	var screenX, screenY int
	switch {
	case input.X != nil && input.Y != nil:
		var err error
		screenX, screenY, err = MapImageToScreen(snap.Captured, *input.X, *input.Y)
		if err != nil {
			return nil, nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, err.Error(), "", nil)
		}
	case input.X != nil || input.Y != nil, input.Action != "key" && input.Action != "type" && input.Action != "focus":
		return nil, nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "either control_ref or both x and y coordinates must be provided", "", nil)
	}
	if err := w.backend.ValidateInput(snap, screenX, screenY, input); err != nil {
		return nil, nil, err
	}

	duration := params.LeaseDurationMs
	if input.Action == "focus" && duration <= 0 {
		duration = 2000 // Give the caller a short window for its follow-up action.
	}
	generation, acquired, checkLease, err := w.startActionLease(ctx, snap, usageID, duration, func() error {
		return w.backend.ValidateInput(snap, screenX, screenY, input)
	})
	if err != nil {
		return nil, nil, err
	}
	w.markActionWindow(snap, screenX, screenY, input.X != nil)
	var progress textInputProgress
	w.mu.Lock()
	progress.leaseExpires = w.leaseExpiresAt
	w.mu.Unlock()
	var focusRestoreFailed bool
	if input.Action == "type" && acquired && duration <= 0 {
		progress.release = func() {
			if w.endLease(generation, "") {
				focusRestoreFailed = true
			}
		}
	}
	if err := w.backend.ActCoordinate(snap, screenX, screenY, input, &progress, checkLease); err != nil {
		var rpcErr *protocol.RPCError
		humanYield := errors.As(err, &rpcErr) && rpcErr.Details["human_yielded"] == true
		if acquired && !humanYield {
			w.endLease(generation, "")
		}
		return nil, nil, err
	}
	mechanism := "send_input"
	if params.Action == "focus" {
		mechanism = "window_api"
	}
	if acquired && duration <= 0 {
		if w.endLease(generation, "") {
			focusRestoreFailed = true
		}
	}
	return w.finishAct(snap, params, mechanism, true, usageID, progress, focusRestoreFailed)
}

func partialGUIError(err error, description string, details map[string]any) error {
	if err == nil {
		return nil
	}
	if details == nil {
		details = make(map[string]any)
	}
	var rpcErr *protocol.RPCError
	details["partial"] = true
	if errors.As(err, &rpcErr) {
		for key, value := range rpcErr.Details {
			details[key] = value
		}
		state := rpcErr.SideEffectState
		if state == protocol.SideEffectNone {
			state = protocol.SideEffectApplied
		}
		return protocol.NewError(rpcErr.Code, false, state, description+": "+rpcErr.Message, rpcErr.RecoveryHint, details)
	}
	return protocol.OutcomeUnknownError(description+": "+err.Error(), details)
}

func (w *Worker) startActionLease(ctx context.Context, snap *StoredSnapshot, usageID string, duration int64, validate func() error) (uint64, bool, func() error, error) {
	generation, acquired, err := w.acquireLease(ctx, protocol.GUILeaseParams{DurationMs: duration, UsageID: usageID}, func() error {
		if w.SessionEpoch() != snap.SessionEpoch {
			return protocol.StaleGUIRefError("desktop session changed while waiting for the user", nil)
		}
		if err := w.backend.ValidateSnapshotStillValid(snap); err != nil {
			return err
		}
		return validate()
	})
	if err != nil {
		return 0, false, nil, err
	}
	checkLease := func() error {
		if err := checkActionContext(ctx); err != nil {
			return err
		}
		if w.desktopMode() == "child" {
			if err := w.checkInputCapability(); err != nil {
				return err
			}
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.usageBlocked || w.heldLocked() || w.usageID != usageID {
			return desktopUsageEnded()
		}
		if w.desktopMode() == "background" && !w.mainControlLocked() {
			return backgroundInputDenied()
		}
		if !w.leaseActive || w.leaseGeneration != generation || w.sessionEpoch != snap.SessionEpoch || !time.Now().Before(w.leaseExpiresAt) {
			return protocol.StaleGUIRefError("desktop lease or snapshot is no longer active for this action", nil)
		}
		return nil
	}
	return generation, acquired, checkLease, nil
}

func (w *Worker) finishAct(snap *StoredSnapshot, params protocol.GUIActParams, mech string, usedReal bool, usageID string, progress textInputProgress, focusRestoreFailed bool) (*protocol.GUIActResult, []byte, error) {
	w.mu.Lock()
	if w.notice != nil && w.usageID == usageID && w.sessionEpoch == snap.SessionEpoch {
		w.notice.action(snap, params)
	}
	yielded := w.humanYielded
	w.mu.Unlock()

	res := &protocol.GUIActResult{
		Delivered:                true,
		Mechanism:                mech,
		UsedRealInput:            usedReal,
		HumanYielded:             yielded,
		SaveVerificationRequired: !usedReal && (params.Action == "set_text" || params.Action == "type"),
	}
	if focusRestoreFailed && !yielded {
		res.FocusRestoreFailed = true
		res.Warning = focusRestoreWarning
	}
	if usedReal && params.Action == "type" {
		res.TextRunesInjected = &progress.injected
		res.TextRunesConfirmed = progress.confirmed
		res.TextRunesDelivered = progress.confirmed
		res.TextVerification = progress.verification
		res.Delivered = progress.verification == protocol.GUITextSettled &&
			progress.confirmed != nil && *progress.confirmed == utf8.RuneCountInString(normalizeControlText(params.Text))
	}
	var rawImg []byte
	if params.ObserveAfter && !yielded {
		observe := snap.observeParams
		// Inline delivery is opt-in for the original observation only.
		observe.InlineImage = false
		observe.UsageID = usageID
		observe.IncludeControls = observe.IncludeControls || params.ControlRef != ""
		var window *CapturedSnapshot
		if observe.WindowTitle != "" {
			window = snap.Captured
		}
		obs, img, err := w.captureForUsage(observe, usageID, snap.SessionEpoch, window)
		if err != nil {
			res.Warning = strings.TrimSpace(res.Warning + " Follow-up capture failed: " + err.Error())
		} else {
			res.ObservedAfter = obs
			rawImg = img
		}
	}
	return res, rawImg, nil
}

func (w *Worker) Wait(ctx context.Context, params protocol.GUIWaitParams) (*protocol.GUIWaitResult, error) {
	res, err := w.wait(ctx, params)
	if err != nil {
		return nil, err
	}
	return &res.GUIWaitResult, nil
}

func (w *Worker) wait(ctx context.Context, params protocol.GUIWaitParams) (*workerWaitResult, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w.mu.Lock()
	if w.epochDone == nil {
		w.epochDone = make(chan struct{})
	}
	epoch, interrupted := w.sessionEpoch, w.epochDone
	w.mu.Unlock()
	request := protocol.GUIObserveParams{
		Desktop: params.Desktop, UsageID: params.UsageID, WindowTitle: params.WindowTitle,
		ControlsOnly: params.ControlsOnly, IncludeControls: params.ControlsOnly || params.ControlName != "",
	}
	if err := w.checkObservation(request); err != nil {
		return nil, err
	}
	usageID, err := w.useDesktopFor(params.UsageID, false, params.ControlsOnly)
	if err != nil {
		return nil, err
	}
	timeout := time.Duration(params.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	poll := time.Duration(params.PollMs) * time.Millisecond
	if poll <= 0 {
		poll = 250 * time.Millisecond
	}
	deadline := time.Now().Add(timeout)
	watcher, canWatch := w.backend.(interface {
		watchDesktopChanges(uint32) (<-chan struct{}, func())
	})
	var changes <-chan struct{}
	var watchedPID uint32
	var stop func()
	defer func() {
		if stop != nil {
			stop()
		}
	}()

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		obs, image, err := w.captureForUsage(request, usageID, epoch, nil)
		if err != nil {
			var rpcErr *protocol.RPCError
			if !errors.As(err, &rpcErr) || rpcErr.Code != protocol.ErrNotFound {
				return nil, err
			}
		} else {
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
				return &workerWaitResult{GUIWaitResult: protocol.GUIWaitResult{Matched: true, Snapshot: obs}, RawImage: image}, nil
			}
		}
		w.mu.Lock()
		err = w.checkCaptureLocked(usageID, epoch)
		var pid uint32
		if obs != nil {
			if snap := w.snapshots[obs.SnapshotID]; snap != nil {
				pid = snap.Captured.WindowProcessID
			}
		}
		w.mu.Unlock()
		if err != nil {
			return nil, err
		}
		if !time.Now().Before(deadline) {
			return &workerWaitResult{}, nil
		}
		if canWatch && (stop == nil || pid != watchedPID) {
			if stop != nil {
				stop()
			}
			changes, stop = watcher.watchDesktopChanges(pid)
			watchedPID = pid
		}
		// Notifications only advance the next check. Coalesce bursts and
		// always re-read the condition on the same authorized desktop.
		next := time.After(min(time.Until(deadline), poll))
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-interrupted:
			return nil, protocol.StaleGUIRefError("desktop session changed during wait", nil)
		case <-changes:
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-interrupted:
				return nil, protocol.StaleGUIRefError("desktop session changed during wait", nil)
			case <-next:
			case <-time.After(35 * time.Millisecond):
			}
		case <-next:
		}
		if !time.Now().Before(deadline) {
			return &workerWaitResult{}, nil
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
