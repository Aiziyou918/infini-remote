//go:build windows

package gui

import (
	"context"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/infini-remote/infini-remote/internal/platform"
	"golang.org/x/sys/windows"
)

// ConfigureWorkerTask registers or removes the current user's on-demand interactive worker.
func ConfigureWorkerTask(ctx context.Context, stateDir string, install bool) error {
	endpoint, err := platform.GUIWorkerEndpoint(stateDir)
	if err != nil {
		return err
	}
	name := workerTaskName(endpoint)
	if !install {
		_ = runWorkerTaskCommand(ctx, "/End", "/TN", name)
		return runWorkerTaskCommand(ctx, "/Delete", "/TN", name, "/F")
	}

	id, err := platform.CurrentUserIdentity()
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	file, err := os.CreateTemp("", "rwd-gui-task-*.xml")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	// schtasks expects a Unicode task document with a UTF-16 byte order mark.
	doc := []byte{0xff, 0xfe}
	for _, unit := range utf16.Encode([]rune(workerTaskXML(id.UserID, exe, stateDir))) {
		doc = binary.LittleEndian.AppendUint16(doc, unit)
	}
	_, writeErr := file.Write(doc)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return runWorkerTaskCommand(ctx, "/Create", "/TN", name, "/XML", file.Name(), "/F")
}

func workerTaskXML(userSID, exe, stateDir string) string {
	escape := func(value string) string {
		var escaped strings.Builder
		_ = xml.EscapeText(&escaped, []byte(value))
		return escaped.String()
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <Principals>
    <Principal id="Worker">
      <UserId>%s</UserId>
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>LeastPrivilege</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <AllowStartOnDemand>true</AllowStartOnDemand>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
  </Settings>
  <Actions Context="Worker">
    <Exec>
      <Command>%s</Command>
      <Arguments>gui-worker --state-dir %s</Arguments>
    </Exec>
  </Actions>
</Task>`, escape(userSID), escape(exe), escape(windows.EscapeArg(stateDir)))
}

func workerTaskName(endpoint string) string {
	return filepath.Base(endpoint)
}

func runWorkerTaskCommand(ctx context.Context, args ...string) error {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, filepath.Join(dir, "schtasks.exe"), args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("schtasks %s: %w (%s)", args[0], err, strings.TrimSpace(string(out)))
	}
	return nil
}

func workerLaunchStatus(ctx context.Context, endpoint string) string {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if runWorkerTaskCommand(ctx, "/Query", "/TN", workerTaskName(endpoint)) == nil {
		return "on-demand task registered; gui.observe can start it when the same user has an active desktop"
	}
	return "run rwd gui-worker --install to enable on-demand launch, or start rwd gui-worker from the desktop"
}

func launchAndDialWorker(ctx context.Context, ipc platform.LocalIPC, endpoint string, _ error) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	if err := runWorkerTaskCommand(ctx, "/Run", "/TN", workerTaskName(endpoint)); err != nil {
		return nil, fmt.Errorf("could not start on-demand gui-worker; check rwd gui-worker --install and the desktop session: %w", err)
	}
	for {
		dctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		conn, err := ipc.Dial(dctx, endpoint)
		cancel()
		if err == nil {
			return conn, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("on-demand gui-worker did not become reachable: %w", err)
		case <-time.After(75 * time.Millisecond):
		}
	}
}
