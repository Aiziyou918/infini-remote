package core

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"sync/atomic"
	"testing"

	"github.com/infini-remote/infini-remote/internal/gui"
	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// Exercise the RPC router, ledger and worker routing without a desktop.
type batchIPC struct {
	platform.LocalIPC
	calls atomic.Int32
}

func (b *batchIPC) Dial(_ context.Context, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	go func() {
		defer server.Close()
		var req protocol.RPCRequest
		if json.NewDecoder(server).Decode(&req) != nil {
			return
		}
		resp := protocol.RPCResponse{JSONRPC: "2.0", ID: req.ID}
		switch req.Method {
		case "worker.ping":
			resp.Result, _ = json.Marshal(map[string]any{
				"rwd_version": protocol.BuildVersion, "rwd_hash": platform.SelfBinaryHash(), "desktop_mode": "background",
			})
		case "gui.batch":
			b.calls.Add(1)
			var p protocol.GUIBatchParams
			_ = json.Unmarshal(req.Params, &p)
			if p.RequestID == "interrupted" {
				resp.Error = protocol.NewError(protocol.ErrStaleGUIRef, false, protocol.SideEffectApplied,
					"target moved", "", map[string]any{"completed": 1, "failed_index": 1, "partial": true})
			} else {
				resp.Result = json.RawMessage(`{"result":{"completed":2,"results":[{"delivered":true},{"delivered":true}]}}`)
			}
		case "gui.observe_controls", "gui.wait_controls":
			var p protocol.GUIObserveParams
			if json.Unmarshal(req.Params, &p) != nil || !p.ControlsOnly {
				return
			}
			resp.Result = json.RawMessage(`{"result":{"controls_only":true},"matched":true,"snapshot":{"controls_only":true}}`)
		default:
			return
		}
		_ = json.NewEncoder(server).Encode(resp)
	}()
	return client, nil
}

func TestGUIBatchLedgerReplaysBothSuccessAndPartialFailure(t *testing.T) {
	s, err := NewServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ipc := &batchIPC{}
	s.guiMgr = gui.NewManager(s.StateDir, ipc)
	p := protocol.GUIBatchParams{RequestID: "success", SnapshotID: "snap-test", Actions: []protocol.GUIActParams{
		{Action: "set_text", ControlRef: "c1", Text: "hello"}, {Action: "invoke", ControlRef: "c2"},
	}}
	run := func() (any, error) {
		raw, _ := json.Marshal(p)
		return s.handleRPC(t.Context(), "gui.batch", raw)
	}
	for range 2 {
		out, err := run()
		if err != nil || out.(*protocol.GUIBatchResult).Completed != 2 {
			t.Fatalf("batch response: %+v, %v", out, err)
		}
	}
	p.Actions[0].Text = "changed"
	var re *protocol.RPCError
	if _, err := run(); !errors.As(err, &re) || re.Code != protocol.ErrIdempotencyMismatch {
		t.Fatalf("changed action did not conflict: %v", err)
	}
	p.RequestID = "interrupted"
	for range 2 {
		if _, err := run(); !errors.As(err, &re) || re.Code != protocol.ErrStaleGUIRef || re.Details["partial"] != true ||
			re.Details["completed"] != float64(1) || re.Details["failed_index"] != float64(1) {
			t.Fatalf("partial failure lost: %v", err)
		}
	}
	if calls := ipc.calls.Load(); calls != 2 {
		t.Fatalf("expected exactly 2 calls to the worker, got %d", calls)
	}
}

func TestGUIControlsOnlyMethodsRequireExplicitWorkerSupport(t *testing.T) {
	s := &Server{guiMgr: gui.NewManager(t.TempDir(), &batchIPC{})}
	raw := json.RawMessage(`{"window_title":"Test","controls_only":false}`)
	obs, err := s.handleRPC(t.Context(), "gui.observe_controls", raw)
	if err != nil || !obs.(*protocol.GUIObserveResult).ControlsOnly {
		t.Fatalf("controls-only observation: %v, %v", obs, err)
	}
	wait, err := s.handleRPC(t.Context(), "gui.wait_controls", raw)
	if err != nil || !wait.(*protocol.GUIWaitResult).Snapshot.ControlsOnly {
		t.Fatalf("controls-only wait: %v, %v", wait, err)
	}
}
