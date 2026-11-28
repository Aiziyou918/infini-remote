package gui

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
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
	images   map[string]cachedImage
}

type cachedImage struct {
	data   []byte
	mime   string
	sha256 string
}

func NewManager(stateDir string, ipc platform.LocalIPC) *Manager {
	if ipc == nil {
		ipc = platform.NewLocalIPC()
	}
	return &Manager{
		stateDir: stateDir,
		ipc:      ipc,
		images:   make(map[string]cachedImage),
	}
}

// ProbeCapabilities queries the live GUI worker (if running) and reports honest desktop capabilities.
func (m *Manager) ProbeCapabilities(ctx context.Context) (observe, input, isolated protocol.CapabilityStatus, epoch string) {
	ep, err := platform.GUIWorkerEndpoint(m.stateDir)
	if err != nil {
		st := protocol.CapabilityStatus{State: protocol.CapSessionUnavailable, Reason: err.Error()}
		return st, st, protocol.CapabilityStatus{State: protocol.CapUnsupported, Reason: "isolated desktop input not configured"}, ""
	}
	pctx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	defer cancel()

	var status struct {
		Available    bool   `json:"available"`
		SessionEpoch string `json:"session_epoch"`
		Reason       string `json:"reason"`
		Backend      string `json:"backend"`
	}
	if err := m.callWorker(pctx, ep, "worker.ping", nil, &status); err != nil {
		unavail := protocol.CapabilityStatus{
			State:  protocol.CapSessionUnavailable,
			Reason: "no interactive gui-worker connected. " + workerLaunchStatus(ctx, ep),
		}
		return unavail, unavail, protocol.CapabilityStatus{
			State:  protocol.CapUnsupported,
			Reason: "isolated virtual desktop input is not enabled",
		}, ""
	}
	if !status.Available {
		st := protocol.CapabilityStatus{State: protocol.CapSessionUnavailable, Reason: status.Reason}
		return st, st, protocol.CapabilityStatus{State: protocol.CapUnsupported, Reason: "isolated input unsupported"}, status.SessionEpoch
	}
	avail := protocol.CapabilityStatus{
		State:   protocol.CapAvailable,
		Reason:  fmt.Sprintf("gui-worker connected (%s)", status.Backend),
		Details: map[string]any{"session_epoch": status.SessionEpoch},
	}
	return avail, avail, protocol.CapabilityStatus{
		State:  protocol.CapUnsupported,
		Reason: "isolated virtual desktop input requires dedicated display session (future stage)",
	}, status.SessionEpoch
}

func (m *Manager) Observe(ctx context.Context, params protocol.GUIObserveParams) (*protocol.GUIObserveResult, error) {
	ep, err := platform.GUIWorkerEndpoint(m.stateDir)
	if err != nil {
		return nil, protocol.CapabilityUnavailableError("gui_observe", protocol.CapabilityStatus{State: protocol.CapSessionUnavailable, Reason: err.Error()})
	}
	var out struct {
		Result   protocol.GUIObserveResult `json:"result"`
		RawImage []byte                    `json:"raw_image,omitempty"`
	}
	if err := m.callWorker(ctx, ep, "gui.observe", params, &out); err != nil {
		return nil, wrapWorkerConnError("gui_observe", err)
	}
	if len(out.RawImage) > 0 && out.Result.ImageToken != "" {
		m.mu.Lock()
		if len(m.images) > 16 {
			m.images = make(map[string]cachedImage)
		}
		m.images[out.Result.ImageToken] = cachedImage{
			data:   out.RawImage,
			mime:   out.Result.ImageMime,
			sha256: out.Result.ImageSHA256,
		}
		m.mu.Unlock()
	}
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
	if out.Result.ObservedAfter != nil && len(out.RawImage) > 0 && out.Result.ObservedAfter.ImageToken != "" {
		m.mu.Lock()
		m.images[out.Result.ObservedAfter.ImageToken] = cachedImage{
			data:   out.RawImage,
			mime:   out.Result.ObservedAfter.ImageMime,
			sha256: out.Result.ObservedAfter.ImageSHA256,
		}
		m.mu.Unlock()
	}
	return &out.Result, nil
}

func (m *Manager) Wait(ctx context.Context, params protocol.GUIWaitParams) (*protocol.GUIWaitResult, error) {
	ep, err := platform.GUIWorkerEndpoint(m.stateDir)
	if err != nil {
		return nil, protocol.CapabilityUnavailableError("gui_observe", protocol.CapabilityStatus{State: protocol.CapSessionUnavailable, Reason: err.Error()})
	}
	var out protocol.GUIWaitResult
	if err := m.callWorker(ctx, ep, "gui.wait", params, &out); err != nil {
		return nil, wrapWorkerConnError("gui_observe", err)
	}
	return &out, nil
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
	ep, err := platform.GUIWorkerEndpoint(m.stateDir)
	if err != nil {
		return nil, protocol.CapabilityUnavailableError("gui_input", protocol.CapabilityStatus{State: protocol.CapSessionUnavailable, Reason: err.Error()})
	}
	var out protocol.GUILeaseStatus
	if err := m.callWorker(ctx, ep, "gui.lease_release", nil, &out); err != nil {
		return nil, wrapWorkerConnError("gui_input", err)
	}
	return &out, nil
}

func (m *Manager) Status(ctx context.Context) (*protocol.GUILeaseStatus, error) {
	ep, err := platform.GUIWorkerEndpoint(m.stateDir)
	if err != nil {
		return nil, protocol.CapabilityUnavailableError("gui_observe", protocol.CapabilityStatus{State: protocol.CapSessionUnavailable, Reason: err.Error()})
	}
	var out protocol.GUILeaseStatus
	if err := m.callWorker(ctx, ep, "gui.status", nil, &out); err != nil {
		return nil, wrapWorkerConnError("gui_observe", err)
	}
	return &out, nil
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
	dctx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	conn, err := m.ipc.Dial(dctx, endpoint)
	cancel()
	if err != nil && method == "gui.observe" && ctx.Err() == nil {
		conn, err = launchAndDialWorker(ctx, m.ipc, endpoint, err)
	}
	if err != nil {
		return err
	}
	defer conn.Close()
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
