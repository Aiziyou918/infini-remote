//go:build windows

package platform

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

func createKillOnCloseJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("CreateJobObject: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	_, err = windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	)
	if err != nil {
		_ = windows.CloseHandle(job)
		return 0, fmt.Errorf("SetInformationJobObject: %w", err)
	}
	return job, nil
}

// BindProcessTree ties this supervisor and its future descendants to its
// lifetime. The supervisor alone owns the non-inheritable job handle. Windows
// closes it on exit even if Task Scheduler forcibly stops the supervisor.
func BindProcessTree() error {
	job, err := createKillOnCloseJob()
	if err != nil {
		return err
	}
	if err := windows.AssignProcessToJobObject(job, windows.CurrentProcess()); err != nil {
		_ = windows.CloseHandle(job)
		return err
	}
	// Keep the handle until process exit. Closing it here kills this process.
	return nil
}

// StartManagedProcess launches a command on Windows inside a Job Object with KILL_ON_JOB_CLOSE
// (or a ConPTY attached to the Job Object) so the entire child tree terminates cleanly on cancel or timeout.
func StartManagedProcess(cfg ProcessConfig) (*ManagedProcess, error) {
	job, err := createKillOnCloseJob()
	if err != nil {
		return nil, err
	}

	if cfg.PTY {
		mp, err := startWindowsConPTYProcess(cfg, job)
		if err != nil {
			_ = windows.CloseHandle(job)
			return nil, err
		}
		return mp, nil
	}

	var cmd *exec.Cmd
	if len(cfg.Argv) > 0 {
		cmd = exec.Command(cfg.Argv[0], cfg.Argv[1:]...)
		cmd.SysProcAttr = &syscall.SysProcAttr{
			HideWindow:    true,
			CreationFlags: windows.CREATE_NEW_PROCESS_GROUP,
		}
	} else if cfg.Command != "" {
		comspec := os.Getenv("COMSPEC")
		if comspec == "" {
			comspec = "cmd.exe"
		}
		cmd = exec.Command(comspec)
		cmd.SysProcAttr = &syscall.SysProcAttr{
			HideWindow:    true,
			CreationFlags: windows.CREATE_NEW_PROCESS_GROUP,
			CmdLine:       fmt.Sprintf(`"%s" /d /s /c "%s"`, comspec, cfg.Command),
		}
	} else {
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("either command or argv must be provided")
	}

	if cfg.Cwd != "" {
		cmd.Dir = cfg.Cwd
	}
	if len(cfg.Env) > 0 {
		cmd.Env = cfg.Env
	}
	cmd.Stdout = cfg.Stdout
	cmd.Stderr = cfg.Stderr

	if err := cmd.Start(); err != nil {
		_ = windows.CloseHandle(job)
		return nil, err
	}
	pid := cmd.Process.Pid

	// Attach started process to the KILL_ON_JOB_CLOSE Job Object.
	procHandle, herr := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid))
	if herr == nil {
		_ = windows.AssignProcessToJobObject(job, procHandle)
		_ = windows.CloseHandle(procHandle)
	}

	return &ManagedProcess{
		PID: pid,
		waitFn: func() (int, error) {
			err := cmd.Wait()
			if err == nil {
				return 0, nil
			}
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				return exitErr.ExitCode(), err
			}
			return -1, err
		},
		killFn: func() error {
			err := windows.TerminateJobObject(job, 1)
			if err != nil {
				_ = cmd.Process.Kill()
			}
			return err
		},
		closeFn: func() error {
			return windows.CloseHandle(job)
		},
	}, nil
}

// SpawnDetached launches a detached background process on Windows.
// It attempts CREATE_BREAKAWAY_FROM_JOB first so the child can survive parent job teardown;
// if the parent job forbids breakaway, it falls back cleanly and reports breakaway=false.
func SpawnDetached(exe string, args []string, env []string, dir string, logFile string) (int, bool, error) {
	tryStart := func(flags uint32) (int, error) {
		cmd := exec.Command(exe, args...)
		cmd.Dir = dir
		if len(env) > 0 {
			cmd.Env = env
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{
			HideWindow:    true,
			CreationFlags: flags,
		}
		if logFile != "" {
			if f, err := OpenDiagnosticLog(logFile); err == nil {
				defer f.Close()
				cmd.Stdout = f
				cmd.Stderr = f
			}
		}
		if err := cmd.Start(); err != nil {
			return 0, err
		}
		pid := cmd.Process.Pid
		_ = cmd.Process.Release()
		return pid, nil
	}

	baseFlags := uint32(windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS)
	if pid, err := tryStart(baseFlags | windows.CREATE_BREAKAWAY_FROM_JOB); err == nil {
		return pid, true, nil
	}
	pid, err := tryStart(baseFlags)
	if err != nil {
		return 0, false, err
	}
	return pid, false, nil
}

// IsProcessAlive checks whether a Windows PID is still active.
func IsProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	const stillActive = 259
	return code == stillActive
}
