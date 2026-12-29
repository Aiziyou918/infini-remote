package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

func TestCLIFlagValidationAndHelp(t *testing.T) {
	cfg := globalConfig{SSHBin: "missing-ssh-never-dialed"}

	invalidCases := []struct {
		name string
		fn   func() error
	}{
		{"gui observe unknown flag", func() error { return cmdGUI(cfg, []string{"observe", "host", "--bogus", "800"}) }},
		{"gui observe invalid format", func() error { return cmdGUI(cfg, []string{"observe", "host", "--format", "bmp"}) }},
		{"gui observe negative width", func() error { return cmdGUI(cfg, []string{"observe", "host", "--max-width", "-1"}) }},
		{"gui observe zero quality", func() error { return cmdGUI(cfg, []string{"observe", "host", "--quality", "0"}) }},
		{"gui observe high quality", func() error { return cmdGUI(cfg, []string{"observe", "host", "--quality", "101"}) }},
		{"gui observe png quality", func() error { return cmdGUI(cfg, []string{"observe", "host", "--format", "png", "--quality", "80"}) }},
		{"gui observe extra positional", func() error { return cmdGUI(cfg, []string{"observe", "host", "extra"}) }},
		{"gui act unknown flag", func() error { return cmdGUI(cfg, []string{"act", "host", "--bogus", "1"}) }},
		{"gui status unknown flag", func() error { return cmdGUI(cfg, []string{"status", "host", "--bogus"}) }},
		{"job wait unknown flag", func() error { return cmdJob(cfg, []string{"wait", "host", "--bogus", "j1"}) }},
		{"job logs unknown flag", func() error { return cmdJob(cfg, []string{"logs", "host", "--bogus", "j1"}) }},
		{"upload unknown flag", func() error { return cmdUpload(cfg, []string{"--bogus", "host", "ws", "a", "b"}) }},
		{"download unknown flag", func() error { return cmdDownload(cfg, []string{"--bogus", "host", "ws", "a", "b"}) }},
		{"write trailing guard", func() error { return cmdWrite(cfg, []string{"host", "ws", "a", "--expect-absent"}) }},
		{"edit trailing option", func() error { return cmdEdit(cfg, []string{"host", "ws", "a", "--replace-all"}) }},
		{"workspace add unknown flag", func() error { return cmdWorkspace(cfg, []string{"add", "host", "--bogus", "ws", "."}) }},
		{"run unknown flag", func() error { return cmdRun(cfg, []string{"--bogus", "host", "echo", "hi"}) }},
		{"gui missing args", func() error { return cmdGUI(cfg, nil) }},
		{"gui unknown action", func() error { return cmdGUI(cfg, []string{"bogus", "host"}) }},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.fn()
			var rpcErr *protocol.RPCError
			if !errors.As(err, &rpcErr) || rpcErr.Code != protocol.ErrInvalidParams || rpcErr.SideEffectState != protocol.SideEffectNone {
				t.Fatalf("expected E_INVALID_PARAMS (none), got %v", err)
			}
		})
	}

	helpCases := []struct {
		name string
		fn   func() error
	}{
		{"run --help", func() error { return cmdRun(cfg, []string{"--help"}) }},
		{"read --help", func() error { return cmdRead(cfg, []string{"--help"}) }},
		{"edit --help", func() error { return cmdEdit(cfg, []string{"--help"}) }},
		{"write --help", func() error { return cmdWrite(cfg, []string{"--help"}) }},
		{"search --help", func() error { return cmdSearch(cfg, []string{"--help"}) }},
		{"upload --help", func() error { return cmdUpload(cfg, []string{"--help"}) }},
		{"download --help", func() error { return cmdDownload(cfg, []string{"--help"}) }},
		{"doctor --help", func() error { return cmdDoctor(cfg, []string{"--help"}) }},
		{"workspace --help", func() error { return cmdWorkspace(cfg, []string{"--help"}) }},
		{"workspace add --help", func() error { return cmdWorkspace(cfg, []string{"add", "host", "--help"}) }},
		{"job --help", func() error { return cmdJob(cfg, []string{"--help"}) }},
		{"job wait --help", func() error { return cmdJob(cfg, []string{"wait", "host", "--help"}) }},
		{"gui --help", func() error { return cmdGUI(cfg, []string{"--help"}) }},
		{"gui observe --help", func() error { return cmdGUI(cfg, []string{"observe", "--help"}) }},
		{"gui observe host --help", func() error { return cmdGUI(cfg, []string{"observe", "host", "--help"}) }},
		{"gui act --help", func() error { return cmdGUI(cfg, []string{"act", "--help"}) }},
		{"gui act observe after", func() error { return cmdGUI(cfg, []string{"act", "host", "--observe-after", "--help"}) }},
		{"mcp-serve --help", func() error { return cmdMCPServe(cfg, []string{"--help"}) }},
	}
	for _, tc := range helpCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.fn(); !errors.Is(err, flag.ErrHelp) {
				t.Fatalf("expected flag.ErrHelp, got %v", err)
			}
		})
	}
}

func TestGUIObserveFlags(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want protocol.GUIObserveParams
		file string
	}{
		{nil, protocol.GUIObserveParams{IncludeControls: true}, ""},
		{[]string{"--format", "jpeg"}, protocol.GUIObserveParams{Format: "jpeg", Quality: 75, IncludeControls: true}, ""},
		{[]string{"--quality", "63"}, protocol.GUIObserveParams{Format: "jpeg", Quality: 63, IncludeControls: true}, ""},
		{[]string{"--format", "png", "--max-width", "900"}, protocol.GUIObserveParams{Format: "png", MaxWidth: 900, IncludeControls: true}, ""},
		{[]string{"--window", "Editor", "--controls=false", "--usage-id", "u", "--format", "JPG", "--max-width", "800", "--quality", "64", "--out", "shot.jpg"},
			protocol.GUIObserveParams{WindowTitle: "Editor", UsageID: "u", Format: "jpeg", MaxWidth: 800, Quality: 64}, "shot.jpg"},
	} {
		got, file, err := parseGUIObserveFlags(tc.args)
		if err != nil || got != tc.want || file != tc.file {
			t.Errorf("args %v: got %+v, %q, %v", tc.args, got, file, err)
		}
	}
}

func TestGUIActDisplayFollowUp(t *testing.T) {
	out := protocol.GUIActResult{Delivered: true, Mechanism: "control_api"}
	if got := guiActDisplay(out, false); got != "delivered=true mechanism=control_api real_input=false" {
		t.Errorf("unexpected default output: %q", got)
	}
	out.ObservedAfter = &protocol.GUIObserveResult{SnapshotID: "fresh", SessionEpoch: "e", UsageID: "u"}
	if got := guiActDisplay(out, true); !strings.Contains(got, "snapshot=fresh epoch=e usage=u") {
		t.Errorf("missing follow-up snapshot: %q", got)
	}
	out.ObservedAfter = nil
	out.Warning = "Follow-up capture failed"
	if got := guiActDisplay(out, true); !strings.Contains(got, "[WARN] "+out.Warning) {
		t.Errorf("missing warning: %q", got)
	}
	out.Warning, out.HumanYielded = "", true
	if got := guiActDisplay(out, true); !strings.Contains(got, "human_yielded=true") || !strings.Contains(got, "[WARN]") {
		t.Errorf("missing yield status: %q", got)
	}
}

func TestMCPRejectsMalformedWriteArgumentsBeforeDial(t *testing.T) {
	mcp := NewMCPServer(globalConfig{SSHBin: "missing-ssh-never-dialed"}, nil)
	defer mcp.Close()
	result := mcp.callTool(context.Background(), "remote_write", []byte(`{"host":"host","workspace":"ws","path":"file","content":"text","expect_absent":"yes"}`))
	if !result.IsError || len(result.Content) != 1 || !strings.Contains(result.Content[0].Text, string(protocol.ErrInvalidParams)) {
		t.Fatalf("malformed write: %+v", result)
	}
}

func TestMCPRequiresAnAuthorizedDirectoryBeforeTransfer(t *testing.T) {
	mcp := NewMCPServer(globalConfig{SSHBin: "missing-ssh-never-dialed"}, nil)
	defer mcp.Close()
	result := mcp.callTool(context.Background(), "remote_transfer", []byte(`{"host":"host","action":"upload","workspace":"ws","local_path":"input","remote_path":"file"}`))
	if !result.IsError || len(result.Content) != 1 || !strings.Contains(result.Content[0].Text, string(protocol.ErrOutsideWorkspace)) {
		t.Fatalf("unconfigured transfer directory: %+v", result)
	}
}

func TestMCPRejectsAnEmptyTransferRoot(t *testing.T) {
	for _, root := range []string{"", "  "} {
		err := cmdMCPServe(globalConfig{}, []string{"--local-transfer-root", root})
		var rpcErr *protocol.RPCError
		if !errors.As(err, &rpcErr) || rpcErr.Code != protocol.ErrInvalidParams {
			t.Fatalf("root %q: %v", root, err)
		}
	}
}

func TestMCPAcceptsOptionalNullArguments(t *testing.T) {
	if err := validateMCPArgumentTypes("remote_gui_act", map[string]any{"x": nil, "y": nil}); err != nil {
		t.Fatal(err)
	}
	if err := validateMCPArgumentTypes("remote_edit", map[string]any{"expected_hash": nil}); err == nil {
		t.Fatal("a required hash accepted null")
	}
}

func TestMCPStdioEOFStopsPendingCalls(t *testing.T) {
	mcp := NewMCPServer(globalConfig{}, nil)
	mcp.dials["pending"] = &mcpDial{done: make(chan struct{}), cancel: func() {}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	input := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"remote_read","arguments":{"host":"pending","workspace":"ws","path":"file"}}}` + "\n")
	done := make(chan error, 1)
	go func() { done <- mcp.ServeStdio(ctx, input, io.Discard) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("closing stdin did not stop the MCP server")
	}
}

func TestMCPInitializeInstructionsAndToolSchemas(t *testing.T) {
	srv := NewMCPServer(globalConfig{SSHBin: "missing-ssh-never-dialed"}, nil)
	defer srv.Close()

	initResp := srv.handleMCPRequest(context.Background(), mcpRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("1"),
		Method:  "initialize",
		Params:  json.RawMessage(`{"protocolVersion":"2024-11-05"}`),
	})
	initMap, ok := initResp.Result.(map[string]any)
	if !ok {
		t.Fatalf("unexpected initialize result: %#v", initResp)
	}
	instructions, _ := initMap["instructions"].(string)
	for _, want := range []string{"remote_*", "remote_hosts", "remote_workspace", "remote_read", "remote_edit", "remote_run", "remote_gui_observe", "remote_gui_lease"} {
		if !strings.Contains(instructions, want) {
			t.Fatalf("initialize instructions missing %q: %s", want, instructions)
		}
	}

	listResp := srv.handleMCPRequest(context.Background(), mcpRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("2"),
		Method:  "tools/list",
	})
	tools := listResp.Result.(map[string]any)["tools"].([]map[string]any)
	if len(tools) != 16 {
		t.Fatalf("expected 16 MCP tools, got %d", len(tools))
	}

	wantEnums := map[string]map[string][]string{
		"remote_gui_browser": {"action": {"status", "open", "read", "click", "fill", "close"}},
		"remote_job":         {"action": {"inspect", "list", "wait", "logs", "cancel", "input"}, "stream": {"stdout", "stderr", "pty"}},
		"remote_forward":     {"action": {"open", "list", "close"}},
		"remote_gui_observe": {"format": {"png", "jpeg"}},
		"remote_gui_act":     {"action": {"click", "double_click", "right_click", "type", "set_text", "invoke", "key", "scroll", "move", "focus", "restore", "maximize"}},
	}

	for _, tool := range tools {
		name, _ := tool["name"].(string)
		if desc, _ := tool["description"].(string); strings.TrimSpace(desc) == "" {
			t.Fatalf("tool %s missing description", name)
		}
		schema := tool["inputSchema"].(map[string]any)
		props := schema["properties"].(map[string]any)
		for propName, rawSpec := range props {
			spec := rawSpec.(map[string]any)
			if spec["type"] == "array" {
				if _, hasItems := spec["items"]; !hasItems {
					t.Fatalf("tool %s array property %s missing items schema", name, propName)
				}
			}
		}
		if expectedFields, ok := wantEnums[name]; ok {
			delete(wantEnums, name)
			for field, want := range expectedFields {
				spec := props[field].(map[string]any)
				got, _ := spec["enum"].([]string)
				if !slices.Equal(got, want) {
					t.Fatalf("tool %s.%s enum = %v, want %v", name, field, got, want)
				}
			}
		}
	}
	if len(wantEnums) != 0 {
		t.Fatalf("missing tools: %v", wantEnums)
	}
}

func TestMCPDisableGUIHidesAndRejectsGUITools(t *testing.T) {
	srv := NewMCPServer(globalConfig{SSHBin: "missing-ssh-never-dialed"}, nil)
	srv.disableGUI = true
	defer srv.Close()

	initResp := srv.handleMCPRequest(context.Background(), mcpRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("1"),
		Method:  "initialize",
	})
	instructions, _ := initResp.Result.(map[string]any)["instructions"].(string)
	if strings.Contains(instructions, "remote_gui_") {
		t.Fatalf("disableGUI instructions should not mention remote_gui_*: %s", instructions)
	}

	listResp := srv.handleMCPRequest(context.Background(), mcpRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("2"),
		Method:  "tools/list",
	})
	tools := listResp.Result.(map[string]any)["tools"].([]map[string]any)
	if len(tools) != 11 {
		t.Fatalf("expected 11 non-GUI tools, got %d", len(tools))
	}
	for _, tool := range tools {
		if name, _ := tool["name"].(string); isGUIMCPTool(name) {
			t.Fatalf("GUI tool %s leaked when --disable-gui is set", name)
		}
	}

	res := srv.callTool(context.Background(), "remote_gui_observe", []byte(`{"host":"host"}`))
	if !res.IsError || len(res.Content) != 1 || !strings.Contains(res.Content[0].Text, string(protocol.ErrCapabilityUnavailable)) {
		t.Fatalf("expected E_CAPABILITY_UNAVAILABLE for disabled GUI tool, got %+v", res)
	}
}

func TestMCPEnumValidationAndUnknownTool(t *testing.T) {
	srv := NewMCPServer(globalConfig{SSHBin: "missing-ssh-never-dialed"}, nil)
	defer srv.Close()

	badCases := []struct {
		name string
		tool string
		args string
		want string
	}{
		{"invalid job action", "remote_job", `{"host":"h","action":"tail"}`, "inspect, list, wait, logs, cancel, input"},
		{"invalid job stream", "remote_job", `{"host":"h","action":"logs","stream":"all"}`, "stdout, stderr, pty"},
		{"invalid forward action", "remote_forward", `{"action":"start"}`, "open, list, close"},
		{"invalid gui action", "remote_gui_act", `{"host":"h","snapshot_id":"s1","action":"tap"}`, "click, double_click"},
		{"invalid gui format", "remote_gui_observe", `{"host":"h","format":"bmp"}`, "png, jpeg"},
		{"unknown tool", "remote_nonexistent", `{}`, "unknown tool"},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			res := srv.callTool(context.Background(), tc.tool, []byte(tc.args))
			if !res.IsError || len(res.Content) != 1 {
				t.Fatalf("expected error result, got %+v", res)
			}
			txt := res.Content[0].Text
			if !strings.Contains(txt, string(protocol.ErrInvalidParams)) || !strings.Contains(txt, tc.want) {
				t.Fatalf("unexpected error text: %s (want %s and %q)", txt, protocol.ErrInvalidParams, tc.want)
			}
		})
	}

	// Optional empty enum fields and legacy jpg alias remain valid.
	if err := validateMCPArgumentTypes("remote_hosts", map[string]any{"action": ""}); err != nil {
		t.Fatalf("empty optional remote_hosts action rejected: %v", err)
	}
	if err := validateMCPArgumentTypes("remote_job", map[string]any{"action": "logs", "stream": ""}); err != nil {
		t.Fatalf("empty optional remote_job stream rejected: %v", err)
	}
	if err := validateMCPArgumentTypes("remote_gui_observe", map[string]any{"format": "jpg"}); err != nil {
		t.Fatalf("jpg format alias rejected: %v", err)
	}
}

func TestMCPErrorTranslatesRPCMethodHints(t *testing.T) {
	orig := protocol.NewError(
		protocol.ErrInvalidParams,
		false,
		protocol.SideEffectNone,
		"expected_hash is required for fs.edit; keep file fs.read.txt and my_fs.read.go intact",
		"Read the file first with fs.read. Or register via workspace.register, inspect via job.wait, job.inspect, job.logs, or call gui.observe and gui.use_begin.",
		map[string]any{"context_snippet": "fs.read should stay untouched in snippet"},
	)

	res := mcpErr(orig)
	if !res.IsError || len(res.Content) != 1 {
		t.Fatalf("unexpected mcpErr result: %+v", res)
	}
	var payload struct {
		Error protocol.RPCError `json:"error"`
	}
	if err := json.Unmarshal([]byte(res.Content[0].Text), &payload); err != nil {
		t.Fatalf("decode error JSON: %v", err)
	}

	// Original error must not be mutated.
	if !strings.Contains(orig.Message, "fs.edit") || !strings.Contains(orig.RecoveryHint, "workspace.register") {
		t.Fatalf("original error was mutated: %+v", orig)
	}

	got := payload.Error
	if !strings.Contains(got.Message, "remote_edit") || !strings.Contains(got.Message, "fs.read.txt") || !strings.Contains(got.Message, "my_fs.read.go") {
		t.Fatalf("unexpected translated message: %q", got.Message)
	}
	for _, want := range []string{
		"remote_read.",
		`remote_workspace (action="register")`,
		`remote_job (action="wait")`,
		`remote_job (action="inspect")`,
		`remote_job (action="logs")`,
		"remote_gui_observe",
		`remote_gui_lease (action="begin_use")`,
	} {
		if !strings.Contains(got.RecoveryHint, want) {
			t.Fatalf("translated recovery_hint missing %q: %q", want, got.RecoveryHint)
		}
	}
	if got.Details["context_snippet"] != "fs.read should stay untouched in snippet" {
		t.Fatalf("Details should not be altered: %+v", got.Details)
	}
}
