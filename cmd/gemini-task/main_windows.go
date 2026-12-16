//go:build windows

// Build with -ldflags=-H=windowsgui. Task Scheduler waits on this process,
// while the console programs run without opening a console window.
package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/infini-remote/infini-remote/internal/platform"
	"golang.org/x/sys/windows"
)

// On logon the task scheduler may start both tasks at once. Wait for the
// independent runtime so the first gateway connection cannot spawn its own.
func waitForRuntime(dir string) bool {
	endpoint, err := platform.ServeEndpoint(dir)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	ipc := platform.NewLocalIPC()
	for ctx.Err() == nil {
		if conn, err := ipc.Dial(ctx, endpoint); err == nil {
			conn.Close()
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return false
}

func main() {
	self, err := os.Executable()
	if err != nil || len(os.Args) < 2 {
		os.Exit(2)
	}
	var binary string
	dir := filepath.Dir(self)
	state := filepath.Join(dir, "state", "rwd")
	args := os.Args[1:]
	mode := args[0]
	switch mode {
	case "managed-serve":
		binary = "rwd.exe"
		args = []string{"serve", "--state-dir", state}
	case "managed-gateway":
		// Stopping the gateway task must release the HTTP port, even if
		// Task Scheduler stops only the launcher. The runtime is separate.
		if !waitForRuntime(state) || platform.BindProcessTree() != nil {
			os.Exit(1)
		}
		binary = "rw.exe"
		args[0] = "mcp-http"
	case "mcp-http":
		binary = "rw.exe"
	case "tunnel":
		binary = "cloudflared.exe"
	default:
		os.Exit(2)
	}
	cmd := exec.Command(filepath.Join(dir, binary), args...)
	switch mode {
	case "managed-serve":
		// Only this dedicated scheduled task owns the runtime and job shims.
		cmd.Env = append(os.Environ(), "RWD_MANAGED_HOST=1")
	case "managed-gateway":
		// Also apply to subsequent connectors after an unexpected outage.
		cmd.Env = append(os.Environ(), "RWD_CONNECT_ONLY=1")
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	if err := cmd.Run(); err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			os.Exit(exit.ExitCode())
		}
		os.Exit(1)
	}
}
