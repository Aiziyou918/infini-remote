//go:build linux || darwin

package platform

import (
	"errors"
	"os"
	"os/exec"
	"syscall"

	"github.com/creack/pty"
)

type unixPTYHandle struct {
	f *os.File
}

func (p *unixPTYHandle) Read(b []byte) (int, error)  { return p.f.Read(b) }
func (p *unixPTYHandle) Write(b []byte) (int, error) { return p.f.Write(b) }
func (p *unixPTYHandle) Close() error                { return p.f.Close() }
func (p *unixPTYHandle) Resize(cols, rows int) error {
	if cols <= 0 {
		cols = 120
	}
	if rows <= 0 {
		rows = 30
	}
	return pty.Setsize(p.f, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
}

func startUnixPTYProcess(cmd *exec.Cmd, cfg ProcessConfig) (*ManagedProcess, error) {
	cols := cfg.Cols
	rows := cfg.Rows
	if cols <= 0 {
		cols = 120
	}
	if rows <= 0 {
		rows = 30
	}
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
	if err != nil {
		return nil, err
	}
	pid := cmd.Process.Pid
	// pty.StartWithSize sets Setsid=true, making pid its own process group leader.
	handle := &unixPTYHandle{f: ptmx}

	return &ManagedProcess{
		PID: pid,
		PTY: handle,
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
		closeFn: func() error {
			return ptmx.Close()
		},
	}, nil
}
