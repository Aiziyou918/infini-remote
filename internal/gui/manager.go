package gui

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// Manager is held by `rwd serve` to talk to the user's GUI session worker over LocalIPC.
type Manager struct {
	stateDir string
	ipc      platform.LocalIPC
	mu       sync.Mutex
	launchMu sync.Mutex
	images   map[string]cachedImage
	ego      *egoBrowser
}

type cachedImage struct {
	data   []byte
	mime   string
	sha256 string
	stored time.Time
}

type workerWaitResult struct {
	protocol.GUIWaitResult
	RawImage []byte `json:"raw_image,omitempty"`
}

type workerStatus struct {
	ReleaseBlocker string                     `json:"release_blocker,omitempty"`
	DesktopMode    string                     `json:"desktop_mode,omitempty"`
	Available      bool                       `json:"available"`
	SessionEpoch   string                     `json:"session_epoch"`
	Reason         string                     `json:"reason"`
	Backend        string                     `json:"backend"`
	Version        string                     `json:"rwd_version"`
	Hash           string                     `json:"rwd_hash"`
	Managed        bool                       `json:"managed"`
	CaptureOnly    bool                       `json:"capture_only,omitempty"`
	CaptureState   protocol.CapabilityState   `json:"capture_state,omitempty"`
	Input          *protocol.CapabilityStatus `json:"input,omitempty"`
	Controls       *protocol.CapabilityStatus `json:"controls,omitempty"`
	ControlsInput  *protocol.CapabilityStatus `json:"controls_input,omitempty"`
}

var captureOnlyInput = protocol.CapabilityStatus{
	State: protocol.CapUnsupported, Reason: "this desktop worker supports screenshots only",
}

func SupportsOnDemandWorker() bool {
	return runtime.GOOS == "windows" || nativeDarwinDesktop
}

func NewManager(stateDir string, ipc platform.LocalIPC) *Manager {
	if ipc == nil {
		ipc = platform.NewLocalIPC()
	}
	m := &Manager{
		stateDir: stateDir,
		ipc:      ipc,
		images:   make(map[string]cachedImage),
		ego:      newEgoBrowser(),
	}
	if SupportsOnDemandWorker() {
		m.ego.checkHold = m.checkBrowserHold
	}
	return m
}

const childPrefix = "child-"

func backgroundInputDenied() error {
	return protocol.CapabilityUnavailableError("gui_input", protocol.CapabilityStatus{
		State:  protocol.CapUnsupportedInCurrentMode,
		Reason: "Background-only mode is limited to UIA set_text on an inactive window. Main desktop keyboard, pointer and window actions require a fresh snapshot with main_control_allowed=true and an explicit allow_real_input=true. Respect local background-only mode. Never switch desktops or use shell input to bypass a refusal",
	})
}

// A snapshot or usage ID is permanently bound to the worker that issued it.
// A stopped child must never cause a retry against the console.
func childRequested(params any) (bool, error) {
	var desktop, id string
	switch p := params.(type) {
	case protocol.GUIActParams:
		id = p.SnapshotID
	case protocol.GUIBatchParams:
		id = p.SnapshotID
	case protocol.GUIObserveParams:
		desktop, id = p.Desktop, p.UsageID
	case protocol.GUIWaitParams:
		desktop, id = p.Desktop, p.UsageID
	case protocol.GUILeaseParams:
		desktop, id = p.Desktop, p.UsageID
	}
	childID := strings.HasPrefix(id, childPrefix)
	if desktop != "" && (runtime.GOOS != "windows" || (desktop != "child" && desktop != "background")) {
		return false, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "desktop must be background or child on Windows", "", nil)
	}
	if id != "" && desktop != "" && (desktop == "child") != childID {
		return false, protocol.StaleGUIRefError("desktop and usage ID do not match", nil)
	}
	return childID || desktop == "child", nil
}

func (m *Manager) checkChild(ctx context.Context, ep string) protocol.CapabilityStatus {
	unavailable := protocol.CapabilityStatus{State: protocol.CapSessionUnavailable, Reason: "Windows child idle or unavailable; a fresh desktop=child observation can start InfiniSession in auto mode"}
	status, err := m.pingWorker(ctx, ep+"-child")
	if err != nil || status.DesktopMode != "child" || status.Hash != platform.SelfBinaryHash() || status.Version != protocol.BuildVersion {
		return unavailable
	}
	if !status.Available {
		unavailable.Reason = status.Reason
		return unavailable
	}
	return protocol.CapabilityStatus{State: protocol.CapAvailable, Reason: "verified Windows child session", Details: map[string]any{"desktop_mode": "child", "session_epoch": status.SessionEpoch}}
}

// Only a fresh explicit request may create a session. Polling doctor, ending
// use or acting on a stale snapshot must never log the user in again.
func freshChildRequest(method string, params any) bool {
	switch p := params.(type) {
	case protocol.GUIObserveParams:
		return method == "gui.observe" && p.Desktop == "child" && p.UsageID == ""
	case protocol.GUIWaitParams:
		return method == "gui.wait" && p.Desktop == "child" && p.UsageID == ""
	case protocol.GUILeaseParams:
		return method == "gui.use_begin" && p.Desktop == "child" && p.UsageID == ""
	}
	return false
}

func (m *Manager) ensureChild(ctx context.Context, ep string) protocol.CapabilityStatus {
	fail := func(reason string) protocol.CapabilityStatus {
		return protocol.CapabilityStatus{State: protocol.CapSessionUnavailable, Reason: reason}
	}
	// LocalIPC verifies the server SID. The tray accepts only a wake-up,
	// never an executable, a target session ID or a request to log off.
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	dial, stop := context.WithTimeout(ctx, time.Second)
	conn, err := m.ipc.Dial(dial, ep+"-demand")
	stop()
	if err != nil {
		return fail("InfiniSession tray is not available for this state directory; check registration or start manually")
	}
	defer conn.Close()
	closeOnCancel := context.AfterFunc(ctx, func() { conn.Close() })
	defer closeOnCancel()
	_ = conn.SetDeadline(time.Now().Add(6 * time.Second))
	if _, err = conn.Write([]byte{'W'}); err != nil {
		return fail("InfiniSession wake request failed")
	}
	var reply [1]byte
	if _, err = conn.Read(reply[:]); err != nil {
		return fail("InfiniSession did not acknowledge the child request")
	}
	switch reply[0] {
	case 'A':
	case 'U':
		return fail("UU Remote may be streaming or bound to another session; child startup paused")
	case 'M':
		return fail("InfiniSession manual mode: start the child locally from the tray")
	case 'D':
		return fail("InfiniSession child desktops disabled (off)")
	case 'R':
		return fail("existing Windows child not owned by this host; inspect locally before reconnecting")
	default:
		return fail("InfiniSession cannot start a child now; check the console tray")
	}
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return fail("child did not become ready in time; check InfiniSession in the tray")
		case <-tick.C:
			if st := m.checkChild(ctx, ep); st.State == protocol.CapAvailable {
				return st
			}
		}
	}
}

// ProbeCapabilities queries the live GUI worker (if running) and reports honest desktop capabilities.
func (m *Manager) ProbeCapabilities(ctx context.Context) (observe, input, isolated protocol.CapabilityStatus, epoch string) {
	isolated = protocol.CapabilityStatus{State: protocol.CapUnsupported, Reason: "isolated desktop input is not enabled"}
	ep, err := platform.GUIWorkerEndpoint(m.stateDir)
	if err != nil {
		st := protocol.CapabilityStatus{State: protocol.CapSessionUnavailable, Reason: err.Error()}
		if nativeDarwinDesktop {
			isolated = st
		}
		return st, st, isolated, ""
	}
	if runtime.GOOS == "windows" {
		isolated = m.checkChild(ctx, ep)
	}
	pctx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	defer cancel()

	var status workerStatus
	if err := m.callWorker(pctx, ep, "worker.ping", nil, &status); err != nil {
		if !SupportsOnDemandWorker() {
			unsupported := protocol.CapabilityStatus{State: protocol.CapUnsupported, Reason: "no native desktop worker in this build"}
			return unsupported, unsupported, unsupported, ""
		}
		unavail := protocol.CapabilityStatus{
			State:  protocol.CapSessionUnavailable,
			Reason: "no interactive gui-worker connected; see the GUI worker task check in doctor",
		}
		if nativeDarwinDesktop {
			isolated = unavail
		}
		return unavail, unavail, isolated, ""
	}
	if (status.Available || nativeDarwinDesktop) && (status.Hash != platform.SelfBinaryHash() || status.Version != protocol.BuildVersion) {
		st := protocol.CapabilityStatus{State: protocol.CapSessionUnavailable, Reason: "gui-worker version differs from rwd serve; gui.observe can refresh a registered worker"}
		if nativeDarwinDesktop {
			isolated = st
		}
		return st, st, isolated, ""
	}
	observe = protocol.CapabilityStatus{
		State:   protocol.CapAvailable,
		Reason:  fmt.Sprintf("gui-worker connected (%s)", status.Backend),
		Details: map[string]any{"session_epoch": status.SessionEpoch, "rwd_version": status.Version, "rwd_hash": status.Hash},
	}
	if status.DesktopMode != "" {
		observe.Details["desktop_mode"] = status.DesktopMode
	}
	if status.Controls != nil && status.ControlsInput != nil {
		observe.Details["gui_controls"] = *status.Controls
		observe.Details["gui_controls_input"] = *status.ControlsInput
	}
	if !status.Available {
		observe.State, observe.Reason = status.CaptureState, status.Reason
		if observe.State == "" || observe.State == protocol.CapAvailable {
			observe.State = protocol.CapSessionUnavailable
		}
	}
	if status.CaptureOnly {
		return observe, captureOnlyInput, captureOnlyInput, status.SessionEpoch
	}
	input = observe
	if status.Input != nil && (status.Available || !nativeDarwinDesktop) {
		input = *status.Input
	}
	switch status.DesktopMode {
	case "background":
		if status.Available {
			input.Reason = "background UI Automation plus optional main desktop input when the local notice is in automatic mode"
		}
	case "isolated":
		isolated = input
		if input.State == protocol.CapAvailable {
			isolated.Reason = "separate macOS console verified for this worker account"
		}
	case "shared":
		isolated = protocol.CapabilityStatus{State: protocol.CapUnsupportedInCurrentMode, Reason: "worker explicitly configured for shared desktop access"}
	}
	return observe, input, isolated, status.SessionEpoch
}

// LaunchStatus reports the registered executable independently of the live worker.
func (m *Manager) LaunchStatus(ctx context.Context) string {
	endpoint, err := platform.GUIWorkerEndpoint(m.stateDir)
	if err != nil {
		return err.Error()
	}
	return workerLaunchStatus(ctx, endpoint, m.stateDir)
}

func (m *Manager) Observe(ctx context.Context, params protocol.GUIObserveParams) (*protocol.GUIObserveResult, error) {
	if err := params.ValidateControlsOnly(); err != nil {
		return nil, err
	}
	ep, err := platform.GUIWorkerEndpoint(m.stateDir)
	if err != nil {
		return nil, protocol.CapabilityUnavailableError("gui_observe", protocol.CapabilityStatus{State: protocol.CapSessionUnavailable, Reason: err.Error()})
	}
	var out struct {
		Result   protocol.GUIObserveResult `json:"result"`
		RawImage []byte                    `json:"raw_image,omitempty"`
	}
	if err := m.callWorker(ctx, ep, params.Method(), params, &out); err != nil {
		return nil, wrapWorkerConnError("gui_observe", err)
	}
	m.storeImage(&out.Result, out.RawImage)
	return &out.Result, nil
}

func (m *Manager) Act(ctx context.Context, params protocol.GUIActParams) (*protocol.GUIActResult, error) {
	ep, err := platform.GUIWorkerEndpoint(m.stateDir)
	if err != nil {
		return nil, protocol.CapabilityUnavailableError("gui_input", protocol.CapabilityStatus{State: protocol.CapSessionUnavailable, Reason: err.Error()})
	}
	var out struct {
		Result   protocol.GUIActResult `json:"result"`
		RawImage []byte                `json:"raw_image,omitempty"`
	}
	if err := m.callWorker(ctx, ep, "gui.act", params, &out); err != nil {
		return nil, wrapWorkerConnError("gui_input", err)
	}
	m.storeImage(out.Result.ObservedAfter, out.RawImage)
	return &out.Result, nil
}

func (m *Manager) Batch(ctx context.Context, params protocol.GUIBatchParams) (*protocol.GUIBatchResult, error) {
	ep, err := platform.GUIWorkerEndpoint(m.stateDir)
	if err != nil {
		return nil, wrapWorkerConnError("gui_input", err)
	}
	var out workerBatchResult
	if err := m.callWorker(ctx, ep, "gui.batch", params, &out); err != nil {
		var rpcErr *protocol.RPCError
		if errors.As(err, &rpcErr) {
			return nil, rpcErr
		}
		// The worker could have submitted a step before the connection broke.
		return nil, protocol.OutcomeUnknownError("GUI batch interrupted: "+err.Error(), map[string]any{"request_id": params.RequestID})
	}
	m.storeImage(out.Result.ObservedAfter, out.RawImage)
	return &out.Result, nil
}

func (m *Manager) Wait(ctx context.Context, params protocol.GUIWaitParams) (*protocol.GUIWaitResult, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	ep, err := platform.GUIWorkerEndpoint(m.stateDir)
	if err != nil {
		return nil, protocol.CapabilityUnavailableError("gui_observe", protocol.CapabilityStatus{State: protocol.CapSessionUnavailable, Reason: err.Error()})
	}
	var out workerWaitResult
	if err := m.callWorker(ctx, ep, params.Method(), params, &out); err != nil {
		return nil, wrapWorkerConnError("gui_observe", err)
	}
	m.storeImage(out.Snapshot, out.RawImage)
	return &out.GUIWaitResult, nil
}

func (m *Manager) AcquireLease(ctx context.Context, params protocol.GUILeaseParams) (*protocol.GUILeaseStatus, error) {
	ep, err := platform.GUIWorkerEndpoint(m.stateDir)
	if err != nil {
		return nil, protocol.CapabilityUnavailableError("gui_input", protocol.CapabilityStatus{State: protocol.CapSessionUnavailable, Reason: err.Error()})
	}
	var out protocol.GUILeaseStatus
	if err := m.callWorker(ctx, ep, "gui.lease_acquire", params, &out); err != nil {
		return nil, wrapWorkerConnError("gui_input", err)
	}
	return &out, nil
}

func (m *Manager) ReleaseLease(ctx context.Context) (*protocol.GUILeaseStatus, error) {
	return m.LeaseCommand(ctx, "gui.lease_release", protocol.GUILeaseParams{})
}

func (m *Manager) LeaseCommand(ctx context.Context, method string, params protocol.GUILeaseParams) (*protocol.GUILeaseStatus, error) {
	ep, err := platform.GUIWorkerEndpoint(m.stateDir)
	if err != nil {
		return nil, protocol.CapabilityUnavailableError("gui_input", protocol.CapabilityStatus{State: protocol.CapSessionUnavailable, Reason: err.Error()})
	}
	var out protocol.GUILeaseStatus
	if err := m.callWorker(ctx, ep, method, params, &out); err != nil {
		return nil, wrapWorkerConnError("gui_input", err)
	}
	return &out, nil
}

func (m *Manager) Status(ctx context.Context) (*protocol.GUILeaseStatus, error) {
	return m.LeaseCommand(ctx, "gui.status", protocol.GUILeaseParams{})
}

func (m *Manager) DesktopUse(ctx context.Context, begin bool, params protocol.GUILeaseParams) (*protocol.GUILeaseStatus, error) {
	ep, err := platform.GUIWorkerEndpoint(m.stateDir)
	if err != nil {
		return nil, protocol.CapabilityUnavailableError("gui_observe", protocol.CapabilityStatus{State: protocol.CapSessionUnavailable, Reason: err.Error()})
	}
	method := "gui.use_end"
	if begin {
		method = "gui.use_begin"
	}
	var out protocol.GUILeaseStatus
	if err := m.callWorker(ctx, ep, method, params, &out); err != nil {
		return nil, wrapWorkerConnError("gui_observe", err)
	}
	return &out, nil
}

func (m *Manager) storeImage(snapshot *protocol.GUIObserveResult, data []byte) {
	if snapshot == nil || snapshot.ImageToken == "" || len(data) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	const maxImages = 32
	if len(m.images) >= maxImages {
		var oldest string
		var stored time.Time
		for token, image := range m.images {
			if oldest == "" || image.stored.Before(stored) {
				oldest, stored = token, image.stored
			}
		}
		delete(m.images, oldest)
	}
	m.images[snapshot.ImageToken] = cachedImage{data: data, mime: snapshot.ImageMime, sha256: snapshot.ImageSHA256, stored: time.Now()}
}

func (m *Manager) GetImage(token string) ([]byte, string, string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	img, ok := m.images[token]
	if !ok {
		return nil, "", "", false
	}
	return img.data, img.mime, img.sha256, true
}

func (m *Manager) callWorker(ctx context.Context, endpoint, method string, params any, out any) error {
	child, err := childRequested(params)
	if err != nil {
		return err
	}
	if child {
		if runtime.GOOS != "windows" {
			return protocol.StaleGUIRefError("child references require a Windows target", nil)
		}
		st := m.checkChild(ctx, endpoint)
		if st.State != protocol.CapAvailable && freshChildRequest(method, params) && ctx.Err() == nil {
			st = m.ensureChild(ctx, endpoint)
		}
		if st.State != protocol.CapAvailable {
			return protocol.CapabilityUnavailableError("gui_isolated_input", st)
		}
		endpoint += "-child"
	} else if SupportsOnDemandWorker() && (method == "gui.act" || method == "gui.batch" || method == "gui.lease_acquire") {
		status, err := m.pingWorker(ctx, endpoint)
		if err != nil {
			return wrapWorkerConnError("gui_input", err)
		}
		if status.Hash != platform.SelfBinaryHash() || status.Version != protocol.BuildVersion ||
			(runtime.GOOS == "windows" && status.DesktopMode != "background") {
			return protocol.StaleGUIRefError("worker changed; re-observe the desktop", nil)
		}
	}
	var conn net.Conn
	observe := method == "gui.observe" || method == "gui.observe_controls" || method == "gui.wait" || method == "gui.wait_controls"
	if !child && (observe || method == "gui.use_begin" || method == "gui.browser_screen") && SupportsOnDemandWorker() {
		conn, err = m.dialWorkerForObserve(ctx, endpoint, method != "gui.browser_screen")
	} else {
		conn, err = m.dialWorker(ctx, endpoint)
	}
	if err != nil {
		if strings.HasPrefix(method, "gui.") && !SupportsOnDemandWorker() && ctx.Err() == nil {
			return protocol.CapabilityUnavailableError("gui_desktop", protocol.CapabilityStatus{
				State: protocol.CapUnsupported, Reason: "no native desktop worker in this build",
			})
		}
		// No request has reached the worker yet. Reserve unknown outcomes for
		// failures while sending a side-effecting request or receiving its reply.
		if method == "gui.batch" || method == "gui.browser_screen" {
			return wrapWorkerConnError("gui_desktop", err)
		}
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		rawParams = b
	}
	req := protocol.RPCRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("1"),
		Method:  method,
		Params:  rawParams,
	}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return err
	}
	var resp protocol.RPCResponse
	if err := json.NewDecoder(bufio.NewReader(conn)).Decode(&resp); err != nil {
		return err
	}
	if resp.Error != nil {
		return resp.Error
	}
	if out != nil && len(resp.Result) > 0 {
		return json.Unmarshal(resp.Result, out)
	}
	return nil
}

func (m *Manager) dialWorker(ctx context.Context, endpoint string) (net.Conn, error) {
	dctx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	defer cancel()
	return m.ipc.Dial(dctx, endpoint)
}

func (m *Manager) dialWorkerForObserve(ctx context.Context, endpoint string, allowRefresh bool) (net.Conn, error) {
	m.launchMu.Lock()
	defer m.launchMu.Unlock()
	isCurrent := func(status workerStatus) bool {
		return status.Hash == platform.SelfBinaryHash() && status.Version == protocol.BuildVersion
	}
	status, err := m.pingWorker(ctx, endpoint)
	if err == nil && isCurrent(status) {
		return m.dialWorker(ctx, endpoint)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if !allowRefresh && (err == nil || !errors.Is(err, os.ErrNotExist)) {
		// A browser open must never replace a live worker and its local hold.
		return nil, protocol.StaleGUIRefError("could not verify the current desktop worker", nil)
	}
	if err := validateWorkerRefresh(ctx, m.stateDir); err != nil {
		return nil, err
	}
	if err == nil && status.Managed {
		if err := m.shutdownManagedWorker(ctx, endpoint); err != nil {
			return nil, err
		}
	}
	conn, launchErr := launchAndDialWorker(ctx, m.ipc, endpoint, m.stateDir, err == nil)
	if launchErr != nil {
		return nil, launchErr
	}
	status, err = m.pingWorker(ctx, endpoint)
	if err == nil && isCurrent(status) {
		if exe, eerr := os.Executable(); eerr == nil {
			platform.CleanupOldBootstrappedBinaries(exe)
		}
		return conn, nil
	}
	_ = conn.Close()
	if err != nil {
		return nil, err
	}
	return nil, protocol.NewError(protocol.ErrVersionMismatch, false, protocol.SideEffectNone,
		"the connected GUI worker belongs to a different rwd build", "Restart a manually launched worker using the same rwd build as serve.", nil)
}

func (m *Manager) pingWorker(ctx context.Context, endpoint string) (workerStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	var status workerStatus
	err := m.callWorker(ctx, endpoint, "worker.ping", nil, &status)
	return status, err
}

func (m *Manager) shutdownManagedWorker(ctx context.Context, endpoint string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	return m.callWorker(ctx, endpoint, "worker.shutdown", nil, nil)
}

func wrapWorkerConnError(capName string, err error) error {
	var re *protocol.RPCError
	if errors.As(err, &re) {
		return re
	}
	var netErr net.Error
	if errors.As(err, &netErr) || err != nil {
		return protocol.CapabilityUnavailableError(capName, protocol.CapabilityStatus{
			State:  protocol.CapSessionUnavailable,
			Reason: fmt.Sprintf("gui-worker unreachable: %v", err),
		})
	}
	return err
}
