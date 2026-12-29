package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/infini-remote/infini-remote/pkg/protocol"
	"github.com/infini-remote/infini-remote/pkg/transport"
)

func TestGUIControlsOnlyAndBatchFlags(t *testing.T) {
	p, file, err := parseGUIObserveFlags([]string{"--window", "Editor", "--controls-only"})
	if err != nil || p.Method() != "gui.observe_controls" || !p.IncludeControls || file != "" || p.Format != "" {
		t.Fatalf("unexpected AX flags: %+v, %s, %v", p, file, err)
	}
	b, err := parseGUIBatchFlags([]string{"--snapshot", "snap1", "--epoch", "s1", "--observe-after", "--request-id", "r1", "--actions", `[{"action":"set_text","control_ref":"c1","text":"测试"},{"action":"invoke","control_ref":"c2"}]`})
	if err != nil || len(b.Actions) != 2 || b.Actions[0].Text != "测试" || b.SessionEpoch != "s1" || b.RequestID != "r1" || !b.ObserveAfter || b.TimeoutMs != 10000 {
		t.Fatalf("unexpected batch flags: %+v %v", b, err)
	}
	for _, args := range [][]string{
		{"observe", "unused", "--controls-only"},
		{"observe", "unused", "--window", "Editor", "--controls-only", "--format", "jpeg"},
		{"observe", "unused", "--window", "Editor", "--controls-only", "--controls=false"},
		{"observe", "unused", "--window", "Editor", "--controls-only", "--out", "path"},
		{"wait", "unused", "--controls-only"},
		{"browser", "unused", "--action", "read", "--allow-real-input"},
		{"batch", "unused", "--snapshot", "snap1", "--actions", "[]"},
		{"batch", "unused", "--snapshot", "snap1", "--actions", `[{"action":"key","keys":"Enter","typo":true}]`},
		{"batch", "unused", "--snapshot", "snap1", "--actions", `[{"action":"key","keys":"Enter"}]{}`},
	} {
		var rpcErr *protocol.RPCError
		if err := cmdGUI(globalConfig{SSHBin: "never-dial"}, args); !errors.As(err, &rpcErr) || rpcErr.Code != protocol.ErrInvalidParams {
			t.Fatalf("args %v: %v", args, err)
		}
	}
}

func TestMCPInvalidControlsAndBatchBeforeDial(t *testing.T) {
	s := NewMCPServer(globalConfig{SSHBin: "never-dial"}, nil)
	defer s.Close()
	for _, tc := range []struct{ name, args string }{
		{"observe", `"controls_only":true`},
		{"observe", `"controls_only":true,"window_title":"Editor","include_controls":false`},
		{"observe", `"controls_only":true,"window_title":"Editor","include_image_base64":true`},
		{"wait", `"controls_only":true,"desktop":"child","window_title":"Editor"`},
		{"batch", `"snapshot_id":"s","actions":[]`},
		{"batch", `"snapshot_id":"s","actions":[{"action":"invoke","control_ref":"c1","foo":"bar"}]`},
		{"batch", `"snapshot_id":"s","actions":[{"action":"key","keys":"Esc","observe_after":true}]`},
		{"batch", `"snapshot_id":"s","actions":[{"action":"key","keys":"Esc"}],"timeout_ms":30001`},
	} {
		res := s.callTool(t.Context(), "remote_gui_"+tc.name, json.RawMessage(`{"host":"unused",`+tc.args+`}`))
		if !res.IsError || !strings.Contains(res.Content[0].Text, string(protocol.ErrInvalidParams)) {
			t.Fatalf("%s: %+v", tc.args, res)
		}
	}
}

func TestMCPGUIProviderAndImageDispatch(t *testing.T) {
	ax := &protocol.GUIObserveResult{SnapshotID: "ax", ControlsOnly: true}
	screen := &protocol.GUIObserveResult{SnapshotID: "screen", ImageToken: "test", ImageMime: "image/jpeg"}
	rpc := func(_ context.Context, method string, raw json.RawMessage) (any, error) {
		switch method {
		case "gui.observe_controls":
			var p protocol.GUIObserveParams
			if json.Unmarshal(raw, &p) != nil || !p.IncludeControls || !p.ControlsOnly || p.InlineImage || p.Format != "" {
				t.Errorf("wrong observation %s", raw)
			}
			return ax, nil
		case "gui.wait_controls":
			var p protocol.GUIWaitParams
			if json.Unmarshal(raw, &p) != nil || !p.ControlsOnly || p.PollMs != 900 {
				t.Errorf("wrong wait %s", raw)
			}
			return protocol.GUIWaitResult{Matched: true, Snapshot: ax}, nil
		case "gui.batch":
			var p protocol.GUIBatchParams
			if json.Unmarshal(raw, &p) != nil || p.Validate() != nil || !p.ObserveAfter || p.SnapshotID != "ax" || len(p.Actions) != 1 {
				t.Errorf("bad action batch %s", raw)
			}
			return protocol.GUIBatchResult{Completed: 1, ObservedAfter: ax}, nil
		case "gui.browser":
			var p protocol.BrowserParams
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			if p.Action == "read" {
				// Ego returns a text snapshot. Preserve that shape verbatim.
				return json.RawMessage(`{"provider":"ego","page_id":"ego-1","snapshot":"@1 button Save"}`), nil
			}
			return protocol.BrowserScreenResult{Provider: "screen", NavigationPending: true, Snapshot: screen}, nil
		}
		t.Errorf("unexpected RPC %s", method)
		return nil, errors.New("unexpected method")
	}
	stream := func(_ context.Context, h protocol.StreamHeader, s *transport.BufferedRWC) {
		if h.Type != protocol.StreamGUIImage || h.Token != "test" {
			t.Errorf("unexpected download: %+v", h)
		}
		_ = transport.WriteStreamAck(s, protocol.StreamAck{OK: true})
		_, _ = s.Write([]byte("jpeg"))
	}
	server, client := net.Pipe()
	go transport.ServeYamux(t.Context(), server, rpc, stream)
	session, err := transport.NewClientSession(client, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewMCPServer(globalConfig{}, nil)
	defer srv.Close()
	srv.sessions["local"] = session
	h := (httpProject{server: srv, host: "local", workspace: "demo", access: "full"}).handler()
	for _, tc := range []struct {
		name, args, want string
		image            bool
	}{
		{"observe", `{"controls_only":true,"window_title":"Editor"}`, `"controls_only":true`, false},
		{"wait", `{"controls_only":true,"window_title":"Editor","poll_ms":900}`, `"matched":true`, false},
		{"batch", `{"snapshot_id":"ax","actions":[{"action":"invoke","control_ref":"c1"}],"observe_after":true}`, `"completed":1`, false},
		{"browser", `{"action":"open","url":"https://example.org/"}`, `"navigation_pending":true`, true},
		{"browser", `{"action":"read","page_id":"ego-1"}`, "@1 button Save", false},
	} {
		res := rpcHTTP(t, h, `{"jsonrpc":"2.0","method":"tools/call","id":4,"params":{"name":"remote_gui_`+tc.name+`","arguments":`+tc.args+`}}`, 200)
		if res.Error != nil || res.Result.(map[string]any)["isError"] == true {
			t.Fatalf("%s: %+v", tc.name, res)
		}
		parts := res.Result.(map[string]any)["content"].([]any)
		if !strings.Contains(parts[0].(map[string]any)["text"].(string), tc.want) ||
			(!tc.image && len(parts) != 1) || (tc.image && (len(parts) != 2 || parts[1].(map[string]any)["data"] != base64.StdEncoding.EncodeToString([]byte("jpeg")))) {
			t.Fatalf("%s: %+v", tc.name, parts)
		}
	}
}
