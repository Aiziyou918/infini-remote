//go:build windows

// Build with -ldflags=-H=windowsgui. Task Scheduler waits on this process,
// while the two console programs run without opening a console window.
package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows"
)

func main() {
	self, err := os.Executable()
	if err != nil || len(os.Args) < 2 {
		os.Exit(2)
	}
	var binary string
	switch os.Args[1] {
	case "mcp-http":
		binary = "rw.exe"
	case "tunnel":
		binary = "cloudflared.exe"
	default:
		os.Exit(2)
	}
	cmd := exec.Command(filepath.Join(filepath.Dir(self), binary), os.Args[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	if err := cmd.Run(); err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			os.Exit(exit.ExitCode())
		}
		os.Exit(1)
	}
}
