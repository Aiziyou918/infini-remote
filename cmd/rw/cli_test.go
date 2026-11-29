package main

import (
	"context"
	"errors"
	"flag"
	"io"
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
		{"gui observe unknown flag", func() error { return cmdGUI(cfg, []string{"observe", "host", "--max-width", "800"}) }},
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
