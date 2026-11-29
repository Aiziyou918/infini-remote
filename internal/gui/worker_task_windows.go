//go:build windows

package gui

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"io"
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
	"golang.org/x/sys/windows/registry"
)

const workerLauncherScript = `var shell = WScript.CreateObject("WScript.Shell");
var command = '"' + WScript.Arguments.Item(0) + '" gui-worker --state-dir-base64 ' + WScript.Arguments.Item(1) + ' --background';
shell.Environment("Process").Item("INFINI_REMOTE_WORKER_COMMAND") = command;
WScript.Quit(shell.Run("%INFINI_REMOTE_WORKER_COMMAND%", 0, true));
`

type workerTaskAction struct {
	Command   string `xml:"Command"`
	Arguments string `xml:"Arguments"`
}

func currentWorkerTaskAction(stateDir string) (workerTaskAction, error) {
	exe, err := os.Executable()
	if err != nil {
		return workerTaskAction{}, err
	}
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return workerTaskAction{}, err
	}
	if err := checkWorkerScriptHost(); err != nil {
		return workerTaskAction{}, err
	}
	return workerTaskAction{
		Command: filepath.Join(dir, "wscript.exe"),
		Arguments: windows.ComposeCommandLine([]string{
			"//B", "//Nologo", "//E:JScript", filepath.Join(stateDir, "gui-worker-launch.js"),
			exe, base64.RawURLEncoding.EncodeToString([]byte(stateDir)),
		}),
	}, nil
}

func checkWorkerScriptHost() error {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(dir, "wscript.exe")); err != nil {
		return fmt.Errorf("Windows Script Host is unavailable: %w", err)
	}
	const settings = `SOFTWARE\Microsoft\Windows Script Host\Settings`
	for _, root := range []registry.Key{registry.CURRENT_USER, registry.LOCAL_MACHINE} {
		key, err := registry.OpenKey(root, settings, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		enabled, _, err := key.GetIntegerValue("Enabled")
		_ = key.Close()
		if err == nil && enabled == 0 {
			return fmt.Errorf("Windows Script Host is disabled; start rwd gui-worker inside the desktop session")
		}
	}
	return nil
}

// ConfigureWorkerTask registers or removes the current user's on-demand interactive worker.
func ConfigureWorkerTask(ctx context.Context, stateDir string, install bool) error {
	endpoint, err := platform.GUIWorkerEndpoint(stateDir)
	if err != nil {
		return err
	}
	name := workerTaskName(endpoint)
	if !install {
		mgr := NewManager(stateDir, nil)
		if status, err := mgr.pingWorker(ctx, endpoint); err == nil && status.Managed {
			if err := mgr.shutdownManagedWorker(ctx, endpoint); err != nil {
				return fmt.Errorf("stop scheduled GUI worker: %w", err)
			}
		}
		_ = runWorkerTaskCommand(ctx, "/End", "/TN", name)
		if err := runWorkerTaskCommand(ctx, "/Delete", "/TN", name, "/F"); err != nil {
			return err
		}
		if err := os.Remove(filepath.Join(stateDir, "gui-worker-launch.js")); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	action, err := currentWorkerTaskAction(stateDir)
	if err != nil {
		return err
	}
	return registerWorkerTask(ctx, stateDir, name, action)
}

func registerWorkerTask(ctx context.Context, stateDir, name string, action workerTaskAction) error {
	id, err := platform.CurrentUserIdentity()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(stateDir, "gui-worker-launch.js"), []byte(workerLauncherScript), 0600); err != nil {
		return err
	}
	file, err := os.CreateTemp("", "rwd-gui-task-*.xml")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	// schtasks expects a Unicode task document with a UTF-16 byte order mark.
	doc := []byte{0xff, 0xfe}
	for _, unit := range utf16.Encode([]rune(workerTaskXML(id.UserID, action))) {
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

func workerTaskXML(userSID string, action workerTaskAction) string {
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
      <Arguments>%s</Arguments>
    </Exec>
  </Actions>
</Task>`, escape(userSID), escape(action.Command), escape(action.Arguments))
}

func workerTaskName(endpoint string) string {
	return filepath.Base(endpoint)
}

func runWorkerTaskCommand(ctx context.Context, args ...string) error {
	_, err := workerTaskCommand(ctx, args...)
	return err
}

func workerTaskCommand(ctx context.Context, args ...string) ([]byte, error) {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, filepath.Join(dir, "schtasks.exe"), args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("schtasks %s: %w (%s)", args[0], err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func queryWorkerTask(ctx context.Context, name string) (workerTaskAction, error) {
	out, err := workerTaskCommand(ctx, "/Query", "/TN", name, "/XML")
	if err != nil {
		return workerTaskAction{}, err
	}
	return decodeWorkerTaskAction(out)
}

func decodeWorkerTaskAction(out []byte) (workerTaskAction, error) {
	out, hasBOM := bytes.CutPrefix(out, []byte{0xff, 0xfe})
	if hasBOM || (len(out) > 1 && out[0] == '<' && out[1] == 0) {
		units := make([]uint16, 0, len(out)/2)
		for len(out) >= 2 {
			units = append(units, binary.LittleEndian.Uint16(out))
			out = out[2:]
		}
		out = []byte(string(utf16.Decode(units)))
	}
	out = bytes.TrimPrefix(out, []byte{0xef, 0xbb, 0xbf})
	dec := xml.NewDecoder(bytes.NewReader(out))
	dec.CharsetReader = func(charset string, input io.Reader) (io.Reader, error) {
		if strings.EqualFold(charset, "utf-16") {
			return input, nil // The Windows XML stream has already been decoded above.
		}
		return nil, fmt.Errorf("unsupported task XML encoding %q", charset)
	}
	var task struct {
		Action workerTaskAction `xml:"Actions>Exec"`
	}
	if err := dec.Decode(&task); err != nil {
		return workerTaskAction{}, err
	}
	if task.Action.Command == "" {
		return workerTaskAction{}, fmt.Errorf("GUI worker task has no executable action")
	}
	return task.Action, nil
}

func workerTaskBinary(action workerTaskAction) string {
	if !strings.EqualFold(filepath.Base(action.Command), "wscript.exe") {
		return action.Command
	}
	args, err := windows.DecomposeCommandLine(action.Arguments)
	if err != nil || len(args) != 6 {
		return action.Command
	}
	return args[4]
}

func workerLaunchStatus(ctx context.Context, endpoint, _ string) string {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if action, err := queryWorkerTask(ctx, workerTaskName(endpoint)); err == nil {
		status := "on-demand task registered for " + workerTaskBinary(action)
		if strings.EqualFold(filepath.Base(action.Command), "wscript.exe") {
			if err := checkWorkerScriptHost(); err != nil {
				status += ". " + err.Error()
			}
		}
		return status
	}
	if err := checkWorkerScriptHost(); err != nil {
		return err.Error()
	}
	return "run rwd gui-worker --install to enable on-demand launch, or start rwd gui-worker from the desktop"
}

func validateWorkerRefresh(context.Context, string) error { return nil }

func launchAndDialWorker(ctx context.Context, ipc platform.LocalIPC, endpoint, stateDir string, staleWorker bool) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	name := workerTaskName(endpoint)
	registered, err := queryWorkerTask(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("query GUI worker task; check rwd gui-worker --install: %w", err)
	}
	current, err := currentWorkerTaskAction(stateDir)
	if err != nil {
		return nil, err
	}
	if staleWorker || registered != current {
		_ = runWorkerTaskCommand(ctx, "/End", "/TN", name)
		if staleWorker {
			if err := waitForWorkerExit(ctx, ipc, endpoint); err != nil {
				return nil, err
			}
		}
		if err := registerWorkerTask(ctx, stateDir, name, current); err != nil {
			return nil, fmt.Errorf("update GUI worker task: %w", err)
		}
	}
	if err := runWorkerTaskCommand(ctx, "/Run", "/TN", name); err != nil {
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
			return nil, fmt.Errorf("on-demand gui-worker did not become reachable; check gui-worker.log and whether policy allows Windows Script Host: %w", err)
		case <-time.After(75 * time.Millisecond):
		}
	}
}

func waitForWorkerExit(ctx context.Context, ipc platform.LocalIPC, endpoint string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		probe, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		conn, err := ipc.Dial(probe, endpoint)
		cancel()
		if err != nil {
			return nil
		}
		_ = conn.Close()
		select {
		case <-ctx.Done():
		case <-time.After(75 * time.Millisecond):
		}
	}
	return fmt.Errorf("the older GUI worker is still running; restart it manually if it was not started by the scheduled task")
}
