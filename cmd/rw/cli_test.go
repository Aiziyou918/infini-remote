package main

import (
	"errors"
	"flag"
	"testing"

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
