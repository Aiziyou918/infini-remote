package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// cmdMacSession is an optional local session keeper for a Mac without a
// second Screen Sharing client. It never handles passwords, screenshots or
// keystrokes. The regular rwd worker runs inside the dedicated user's login.
func cmdMacSession(args []string) error {
	fs := flag.NewFlagSet("mac-session", flag.ContinueOnError)
	account := fs.String("user", "", "short name of the separate macOS account (required)")
	profile := fs.String("profile", "", "locally approved Agent Desktop profile (defaults to the account name)")
	helper := fs.String("helper", "agent-desktop", "path to the Agent Desktop CLI")
	if err := parseFlagsNoExtraArgs(fs, args); err != nil {
		return err
	}
	if runtime.GOOS != "darwin" {
		return errors.New("run mac-session on the Mac that hosts the separate account")
	}
	if *account == "" || strings.ContainsAny(*account, " \t\r\n:/") {
		return errors.New("--user must be the short name of a separate macOS account")
	}
	agent, err := user.Lookup(*account)
	if err != nil {
		return fmt.Errorf("look up dedicated macOS account: %w", err)
	}
	if agent.Uid == "0" || agent.Uid == fmt.Sprint(os.Geteuid()) {
		return errors.New("the agent must have an account different from the caller and root")
	}
	if *profile == "" {
		*profile = *account
	}
	if strings.HasPrefix(*profile, "-") || strings.ContainsAny(*profile, "\r\n/") {
		return errors.New("invalid Agent Desktop profile name")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	bin, err := exec.LookPath(*helper)
	if err != nil {
		return fmt.Errorf("locate agent-desktop (see docs/mac-desktop.md): %w", err)
	}
	cmd := exec.CommandContext(ctx, bin, "mcp", *profile)
	client := mcp.NewClient(&mcp.Implementation{Name: "infini-remote", Version: protocol.BuildVersion}, nil)
	setup, cancel := context.WithTimeout(ctx, 20*time.Second)
	session, err := client.Connect(setup, &mcp.CommandTransport{Command: cmd}, nil)
	cancel()
	if err != nil {
		return fmt.Errorf("start local Screen Sharing helper: %w", err)
	}
	defer session.Close()
	if info := session.InitializeResult().ServerInfo; info == nil || info.Name != "agent-desktop" {
		return errors.New("unexpected Screen Sharing helper")
	}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for first := true; ; first = false {
		probe, done := context.WithTimeout(ctx, 20*time.Second)
		result, err := session.CallTool(probe, &mcp.CallToolParams{Name: "status", Arguments: map[string]any{}})
		done()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return fmt.Errorf("checking virtual login: %w", err)
		}
		if err := verifyMacLogin(result, *account); err != nil {
			return err
		}
		if first {
			fmt.Fprintf(os.Stderr, "Screen Sharing virtual login active for %s. Connect rw to that account. Press Ctrl+C to disconnect.\n", *account)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Agent Desktop's status tool currently returns a single text block with
// one key per line. Reject changed, duplicate or missing identity fields.
func verifyMacLogin(result *mcp.CallToolResult, account string) error {
	if result == nil || result.IsError || len(result.Content) != 1 {
		return errors.New("could not verify virtual login; check Screen Sharing and the local Agent Desktop profile")
	}
	part, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		return errors.New("unexpected virtual login status format")
	}
	fields := make(map[string]string)
	for line := range strings.SplitSeq(part.Text, "\n") {
		key, value, ok := strings.Cut(line, ": ")
		if !ok {
			continue
		}
		if _, exists := fields[key]; exists {
			return errors.New("ambiguous virtual login status")
		}
		fields[key] = strings.TrimSpace(value)
	}
	if fields["backend"] != "screen-sharing" || fields["sessionType"] != "virtual" ||
		fields["username"] != account || fields["authenticatedUser"] != account {
		return errors.New("Screen Sharing did not confirm a separate virtual session for the requested account")
	}
	if fields["inputApproved"] != "true" {
		return errors.New("the local Agent Desktop profile requires approval; inspect the account's separate desktop before approving")
	}
	return nil
}
