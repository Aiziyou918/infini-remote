//go:build linux || darwin

package platform

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// StartManagedProcess launches a command inside its own process group (or PTY) so the entire tree can be cancelled cleanly.
func StartManagedProcess(cfg ProcessConfig) (*ManagedProcess, error) {
	cmd, err := buildUnixCommand(cfg)
	if err != nil {
		return nil, err
	}

	if cfg.PTY {
		return startUnixPTYProcess(cmd, cfg)
	}

	cmd.Stdout = cfg.Stdout
	cmd.Stderr = cfg.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		return nil, err
	}
	pid := cmd.Process.Pid

	return &ManagedProcess{
		PID: pid,
		waitFn: func() (int, error) {
			err := cmd.Wait()
			if err == nil {
				return 0, nil
			}
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok {
					if ws.Signaled() {
						return 128 + int(ws.Signal()), err
					}
					return ws.ExitStatus(), err
				}
				return exitErr.ExitCode(), err
			}
			return -1, err
		},
		killFn: func() error {
			return terminateUnixProcessGroup(pid)
		},
		closeFn: func() error { return nil },
	}, nil
}

func terminateUnixProcessGroup(pgid int) error {
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	deadline := time.Now().Add(400 * time.Millisecond)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(-pgid, 0); errors.Is(err, syscall.ESRCH) {
			return nil
		}
		time.Sleep(25 * time.Millisecond)
	}
	err := syscall.Kill(-pgid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) || (errors.Is(err, syscall.EPERM) && processGroupHasNoLiveMembers(pgid)) {
		return nil
	}
	return err
}

func buildUnixCommand(cfg ProcessConfig) (*exec.Cmd, error) {
	var cmd *exec.Cmd
	if len(cfg.Argv) > 0 {
		cmd = exec.Command(cfg.Argv[0], cfg.Argv[1:]...)
	} else if cfg.Command != "" {
		shell := os.Getenv("SHELL")
		if shell == "" {
			shell = "/bin/sh"
		}
		cmd = exec.Command(shell, "-c", cfg.Command)
	} else {
		return nil, fmt.Errorf("either command or argv must be provided")
	}
	if cfg.Cwd != "" {
		cmd.Dir = cfg.Cwd
	}
	if len(cfg.Env) > 0 {
		cmd.Env = cfg.Env
	}
	return cmd, nil
}

// SpawnDetached launches a long-lived background process detached into its own session (setsid).
func SpawnDetached(exe string, args []string, env []string, dir string, logFile string) (int, bool, error) {
	cmd := exec.Command(exe, args...)
	cmd.Dir = dir
	if len(env) > 0 {
		cmd.Env = env
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return 0, false, err
	}
	defer devNull.Close()
	cmd.Stdin = devNull

	var outF *os.File
	if logFile != "" {
		_ = os.MkdirAll(dir, 0700)
		f, ferr := OpenDiagnosticLog(logFile)
		if ferr == nil {
			outF = f
			defer outF.Close()
			cmd.Stdout = outF
			cmd.Stderr = outF
		}
	}
	if outF == nil {
		cmd.Stdout = devNull
		cmd.Stderr = devNull
	}

	if err := cmd.Start(); err != nil {
		return 0, false, err
	}
	pid := cmd.Process.Pid
	go func() { _ = cmd.Wait() }()
	return pid, true, nil
}

// IsProcessAlive checks whether a PID is currently running.
func IsProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
