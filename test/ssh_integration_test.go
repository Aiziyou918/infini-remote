package test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"

	"github.com/infini-remote/infini-remote/pkg/protocol"
	"github.com/infini-remote/infini-remote/pkg/transport"
)

// Use a separate state directory, or a deliberately registered launchd test service.
func TestMacSSHJobSurvivalAndGUI(t *testing.T) {
	host, binary, state := os.Getenv("RW_SSH_MACOS"), os.Getenv("RW_SSH_MACOS_RWD"), os.Getenv("RW_SSH_MACOS_STATE_DIR")
	if host == "" || binary == "" || state == "" {
		t.Skip("set RW_SSH_MACOS, RW_SSH_MACOS_RWD and RW_SSH_MACOS_STATE_DIR for a macOS test instance")
	}
	args := []string{"-o", "ConnectTimeout=5", "-o", "StrictHostKeyChecking=yes"}
	if cfg := os.Getenv("RW_SSH_CONFIG"); cfg != "" {
		args = append(args, "-F", cfg)
	}
	opts := transport.DialOptions{Host: host, SSHArgs: args, RemoteRWDBin: binary, StateDir: state}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	sess, err := transport.Dial(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	var doctor protocol.DoctorReport
	if err := sess.Call(ctx, "system.doctor", nil, &doctor); err != nil || doctor.Info.OS != "darwin" {
		t.Fatalf("doctor did not reach macOS: %s, %v", doctor.Info.OS, err)
	}
	if mode := os.Getenv("RW_SSH_MACOS_EXPECT_MODE"); mode != "" {
		if doctor.Info.RunMode != mode || doctor.Info.Capabilities.JobSurvival.State != protocol.CapAvailable {
			t.Fatalf("expected verified service mode %q, got %q: %+v", mode, doctor.Info.RunMode, doctor.Info.Capabilities.JobSurvival)
		}
	}
	var started protocol.JobStartResult
	if err := sess.Call(ctx, "job.start", protocol.JobStartParams{
		RequestID: uuid.NewString(), Command: "printf BEFORE_DISCONNECT; /bin/sleep 3; printf AFTER_DISCONNECT",
	}, &started); err != nil || started.Job.State != protocol.JobStateRunning {
		t.Fatalf("start background job: %+v, %v", started, err)
	}
	_ = sess.Close()
	sess, err = transport.Dial(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	var finished protocol.JobStartResult
	if err := sess.Call(ctx, "job.wait", protocol.JobWaitParams{JobID: started.Job.JobID, WaitTimeoutMs: 12000}, &finished); err != nil ||
		finished.Job.State != protocol.JobStateSucceeded || finished.Job.PID <= 0 || (started.Job.PID != 0 && finished.Job.PID != started.Job.PID) ||
		!strings.Contains(finished.StdoutTail, "BEFORE_DISCONNECTAFTER_DISCONNECT") {
		t.Fatalf("macOS job did not survive SSH disconnect: %+v, %v", finished, err)
	}
	if title := os.Getenv("RW_SSH_MACOS_WINDOW"); title != "" {
		var usage protocol.GUILeaseStatus
		if err := sess.Call(ctx, "gui.use_begin", protocol.GUILeaseParams{}, &usage); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := sess.Call(ctx, "gui.use_end", protocol.GUILeaseParams{UsageID: usage.UsageID}, nil); err != nil {
				t.Errorf("end macOS desktop use: %v", err)
			}
		}()
		var obs protocol.GUIObserveResult
		if err := sess.Call(ctx, "gui.observe", protocol.GUIObserveParams{UsageID: usage.UsageID, WindowTitle: title, Format: "png"}, &obs); err != nil {
			t.Fatalf("observe the macOS test window: %v", err)
		}
		image, hash, err := transport.DownloadGUIImage(sess, obs.ImageToken)
		if err != nil || len(image) == 0 || hash != obs.ImageSHA256 || obs.WindowBounds == nil || obs.DPIScale <= 0 || obs.ScreenBounds.W < obs.WindowBounds.W {
			t.Fatalf("invalid window capture or metadata: %+v, %v", obs, err)
		}
	}
}

// The aliases must use key authentication and a Windows account suitable for integration tests.
func TestWindowsSSHBootstrapAndJobSurvival(t *testing.T) {
	for _, tc := range []struct {
		name, hostVar, shellOutput string
	}{
		{"cmd", "RW_SSH_WINDOWS_CMD", "Windows_NT"},
		{"powershell", "RW_SSH_WINDOWS_POWERSHELL", "%OS%"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := os.Getenv(tc.hostVar)
			if host == "" {
				t.Skipf("set %s to a Windows OpenSSH test destination", tc.hostVar)
			}
			testWindowsSSH(t, host, tc.shellOutput, os.Getenv("RW_SSH_WINDOWS_GUI") == tc.name)
		})
	}
}

func testWindowsSSH(t *testing.T, host, shellOutput string, checkGUI bool) {
	t.Helper()
	tag := "rwd-ssh-test-" + uuid.NewString()
	arch := os.Getenv("RW_SSH_WINDOWS_ARCH")
	if arch == "" {
		arch = "amd64"
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "rwd-windows-"+arch+".exe")
	build := exec.Command("go", "build", "-ldflags",
		"-X github.com/infini-remote/infini-remote/pkg/protocol.BuildVersion="+tag, "-o", bin, "../cmd/rwd")
	build.Env = append(os.Environ(), "GOOS=windows", "GOARCH="+arch, "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build Windows rwd: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(raw))
	remoteBin := `.\.infini-remote\bin\rwd-` + hash[:12] + ".exe"
	sshArgs := []string{"-o", "ConnectTimeout=5"}
	if cfg := os.Getenv("RW_SSH_CONFIG"); cfg != "" {
		sshArgs = append(sshArgs, "-F", cfg)
	}
	ssh := func(ctx context.Context, command string) ([]byte, error) {
		args := append([]string{"-T", "-o", "BatchMode=yes"}, sshArgs...)
		return exec.CommandContext(ctx, "ssh", append(args, "--", host, command)...).CombinedOutput()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if out, err := ssh(ctx, "echo %OS%"); err != nil || !strings.EqualFold(strings.TrimSpace(string(out)), shellOutput) {
		t.Fatalf("expected shell probe %q, got %q (%v)", shellOutput, out, err)
	}

	opts := transport.DialOptions{
		Host: host, SSHArgs: sshArgs, StateDir: tag,
		RemoteRWDBin: tag + "-missing.exe", LocalRWDBinDir: dir, AutoBootstrap: true, BootstrapCacheDir: dir,
	}
	reconnect := opts
	reconnect.RemoteRWDBin = remoteBin
	reconnect.AutoBootstrap = false
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if sess, err := transport.Dial(ctx, reconnect); err == nil {
			_ = sess.Call(ctx, "system.shutdown", nil, nil)
			_ = sess.Close()
		}
		script := fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$root = (Get-Location).ProviderPath
$state = [IO.Path]::GetFullPath((Join-Path $root '%s'))
if ([IO.Path]::GetDirectoryName($state) -ne $root) { throw 'unexpected test state directory' }
foreach ($path in @($state, '%s')) {
    for ($i = 0; $i -lt 12 -and (Test-Path -LiteralPath $path); $i++) {
        try { Remove-Item -LiteralPath $path -Recurse -Force }
        catch { if ($i -eq 11) { throw }; Start-Sleep -Milliseconds 150 }
    }
}`, tag, remoteBin)
		var encoded []byte
		for _, unit := range utf16.Encode([]rune(script)) {
			encoded = binary.LittleEndian.AppendUint16(encoded, unit)
		}
		command := "powershell.exe -NoProfile -NonInteractive -EncodedCommand " + base64.StdEncoding.EncodeToString(encoded)
		if out, err := ssh(ctx, command); err != nil {
			t.Errorf("clean up SSH test runtime: %v (%s)", err, out)
		}
	})

	sess, err := transport.Dial(ctx, opts)
	if err != nil {
		t.Fatalf("bootstrap Windows rwd over SSH/SFTP: %v", err)
	}
	defer sess.Close()
	var doctor protocol.DoctorReport
	if err := sess.Call(ctx, "system.doctor", nil, &doctor); err != nil {
		t.Fatalf("doctor after bootstrap: %v", err)
	}
	if doctor.Info.OS != "windows" || doctor.Info.RWDVersion != tag || doctor.Info.RWDHash != hash {
		t.Fatalf("doctor did not reach the uploaded binary: %+v", doctor.Info)
	}
	var started protocol.JobStartResult
	err = sess.Call(ctx, "job.start", protocol.JobStartParams{
		RequestID: tag, Command: "echo BEFORE_DISCONNECT && ping -n 5 127.0.0.1 >nul && echo AFTER_DISCONNECT",
	}, &started)
	if err != nil || started.Job.State != protocol.JobStateRunning {
		t.Fatalf("start background job: %+v, %v", started, err)
	}
	_ = sess.Close() // Kills the SSH transport process while the remote job is running.

	sess, err = transport.Dial(ctx, opts)
	if err != nil {
		t.Fatalf("reconnect over SSH: %v", err)
	}
	defer sess.Close()
	var finished protocol.JobStartResult
	err = sess.Call(ctx, "job.wait", protocol.JobWaitParams{JobID: started.Job.JobID, WaitTimeoutMs: 15000}, &finished)
	if err != nil || finished.Job.State != protocol.JobStateSucceeded ||
		!strings.Contains(finished.StdoutTail, "BEFORE_DISCONNECT") || !strings.Contains(finished.StdoutTail, "AFTER_DISCONNECT") {
		t.Fatalf("job did not survive SSH disconnect: %+v, %v", finished, err)
	}
	if finished.Job.PID <= 0 || (started.Job.PID != 0 && started.Job.PID != finished.Job.PID) {
		t.Fatalf("child PID changed from %d to %d", started.Job.PID, finished.Job.PID)
	}
	if checkGUI {
		workerCmd := remoteBin + " gui-worker --state-dir " + tag
		if out, err := ssh(ctx, workerCmd+" --install"); err != nil {
			t.Fatalf("register interactive GUI worker over SSH: %v (%s)", err, out)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if out, err := ssh(ctx, workerCmd+" --uninstall"); err != nil {
				t.Errorf("remove GUI worker task: %v (%s)", err, out)
			}
		})
		var obs protocol.GUIObserveResult
		if err := sess.Call(ctx, "gui.observe", protocol.GUIObserveParams{Format: "png", MaxWidth: 640}, &obs); err != nil {
			t.Fatalf("launch registered worker and observe Windows desktop: %v", err)
		}
		img, hash, err := transport.DownloadGUIImage(sess, obs.ImageToken)
		if err != nil || len(img) == 0 || hash != obs.ImageSHA256 || obs.ImageWidth <= 0 || obs.ImageHeight <= 0 {
			t.Fatalf("read GUI screenshot: %dx%d, %d bytes, %v", obs.ImageWidth, obs.ImageHeight, len(img), err)
		}
	}
}
