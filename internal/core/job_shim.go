package core

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// JobSpec is written atomically to <jobDir>/spec.json before launching `rwd job-shim`.
type JobSpec struct {
	JobID              string   `json:"job_id"`
	JobToken           string   `json:"job_token"`
	Command            string   `json:"command,omitempty"`
	Argv               []string `json:"argv,omitempty"`
	Cwd                string   `json:"cwd"`
	Env                []string `json:"env,omitempty"`
	PTY                bool     `json:"pty,omitempty"`
	Cols               int      `json:"cols,omitempty"`
	Rows               int      `json:"rows,omitempty"`
	ExecutionTimeoutMs int64    `json:"execution_timeout_ms,omitempty"`
	ControlEndpoint    string   `json:"control_endpoint"`
}

// JobExitRecord is atomically written to <jobDir>/exit.json by `rwd job-shim` on process termination.
type JobExitRecord struct {
	JobID      string            `json:"job_id"`
	JobToken   string            `json:"job_token"`
	PID        int               `json:"pid"`
	State      protocol.JobState `json:"state"`
	ExitCode   int               `json:"exit_code"`
	ExitReason string            `json:"exit_reason"`
	StartedAt  time.Time         `json:"started_at"`
	FinishedAt time.Time         `json:"finished_at"`
}

type shimControlRequest struct {
	Action string `json:"action"` // status, cancel, input, resize
	Data   string `json:"data,omitempty"`
	Cols   int    `json:"cols,omitempty"`
	Rows   int    `json:"rows,omitempty"`
}

type shimControlResponse struct {
	OK         bool              `json:"ok"`
	JobID      string            `json:"job_id"`
	JobToken   string            `json:"job_token"`
	PID        int               `json:"pid"`
	Running    bool              `json:"running"`
	State      protocol.JobState `json:"state"`
	ExitCode   *int              `json:"exit_code,omitempty"`
	ExitReason string            `json:"exit_reason,omitempty"`
	Error      string            `json:"error,omitempty"`
}

// RunJobShim executes a single supervised job inside `rwd job-shim --job-dir <dir>`.
// It drains logs continuously, manages execution_timeout_ms, serves a user-private LocalIPC control endpoint,
// and atomically persists exit.json when the child terminates.
func RunJobShim(jobDir string) error {
	specPath := filepath.Join(jobDir, "spec.json")
	raw, err := os.ReadFile(specPath)
	if err != nil {
		return fmt.Errorf("read job spec: %w", err)
	}
	var spec JobSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return fmt.Errorf("parse job spec: %w", err)
	}
	_ = os.Remove(specPath)

	startedAt := time.Now().UTC()
	var (
		mu         sync.Mutex
		running    = true
		state      = protocol.JobStateRunning
		exitReason = ""
		exitCode   *int
		cancelled  = false
		timedOut   = false
		mp         *platform.ManagedProcess
	)

	// Open append-only log files before starting child.
	var stdoutFile, stderrFile, ptyFile *os.File
	if spec.PTY {
		ptyFile, err = os.OpenFile(filepath.Join(jobDir, "pty.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return writeShimLaunchFailure(jobDir, spec, startedAt, err)
		}
		defer ptyFile.Close()
	} else {
		stdoutFile, err = os.OpenFile(filepath.Join(jobDir, "stdout.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return writeShimLaunchFailure(jobDir, spec, startedAt, err)
		}
		defer stdoutFile.Close()
		stderrFile, err = os.OpenFile(filepath.Join(jobDir, "stderr.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return writeShimLaunchFailure(jobDir, spec, startedAt, err)
		}
		defer stderrFile.Close()
	}

	// Start LocalIPC control listener so rwd serve (even after restart!) can inspect, cancel, or send PTY input.
	ipc := platform.NewLocalIPC()
	ln, err := ipc.Listen(spec.ControlEndpoint)
	if err != nil {
		return writeShimLaunchFailure(jobDir, spec, startedAt, fmt.Errorf("listen control endpoint: %w", err))
	}
	defer ln.Close()

	// Start child process.
	mp, err = platform.StartManagedProcess(platform.ProcessConfig{
		Command: spec.Command,
		Argv:    spec.Argv,
		Cwd:     spec.Cwd,
		Env:     spec.Env,
		Stdout:  stdoutFile,
		Stderr:  stderrFile,
		PTY:     spec.PTY,
		Cols:    spec.Cols,
		Rows:    spec.Rows,
	})
	if err != nil {
		return writeShimLaunchFailure(jobDir, spec, startedAt, err)
	}
	defer mp.Close()

	// Drain PTY output continuously to pty.log.
	ptyDrainDone := make(chan struct{})
	if spec.PTY && mp.PTY != nil {
		go func() {
			defer close(ptyDrainDone)
			buf := make([]byte, 16*1024)
			for {
				n, rerr := mp.PTY.Read(buf)
				if n > 0 {
					_, _ = ptyFile.Write(buf[:n])
				}
				if rerr != nil {
					return
				}
			}
		}()
	} else {
		close(ptyDrainDone)
	}

	var stopping sync.WaitGroup
	childExited := false // guarded by mu
	requestStop := func(timeout bool) {
		mu.Lock()
		defer mu.Unlock()
		if childExited || cancelled || timedOut {
			return
		}
		if timeout {
			timedOut = true
			exitReason = "exec_timeout"
		} else {
			cancelled = true
			exitReason = "cancelled"
		}
		stopping.Go(func() { _ = mp.KillTree() })
	}

	// Serve shim control requests concurrently.
	stopAccept := make(chan struct{})
	go func() {
		for {
			conn, aerr := ln.Accept()
			if aerr != nil {
				select {
				case <-stopAccept:
					return
				default:
					return
				}
			}
			go func(c net.Conn) {
				defer c.Close()
				var req shimControlRequest
				if err := json.NewDecoder(bufio.NewReader(c)).Decode(&req); err != nil {
					return
				}
				resp := shimControlResponse{
					OK:       true,
					JobID:    spec.JobID,
					JobToken: spec.JobToken,
					PID:      mp.PID,
				}
				switch req.Action {
				case "status":
					mu.Lock()
					resp.Running = running
					resp.State = state
					resp.ExitCode = exitCode
					resp.ExitReason = exitReason
					mu.Unlock()
				case "cancel":
					requestStop(false)
					mu.Lock()
					resp.Running, resp.State = running, state
					resp.ExitCode, resp.ExitReason = exitCode, exitReason
					mu.Unlock()
				case "input":
					if !spec.PTY || mp.PTY == nil {
						resp.OK = false
						resp.Error = "job is not running with PTY"
					} else {
						if req.Data != "" {
							if _, werr := mp.PTY.Write([]byte(req.Data)); werr != nil {
								resp.OK = false
								resp.Error = werr.Error()
							}
						}
						if req.Cols > 0 && req.Rows > 0 {
							_ = mp.PTY.Resize(req.Cols, req.Rows)
						}
					}
				case "resize":
					if spec.PTY && mp.PTY != nil {
						if rerr := mp.PTY.Resize(req.Cols, req.Rows); rerr != nil {
							resp.OK = false
							resp.Error = rerr.Error()
						}
					}
				default:
					resp.OK = false
					resp.Error = "unknown shim action"
				}
				_ = json.NewEncoder(c).Encode(resp)
			}(conn)
		}
	}()

	// Enforce execution_timeout_ms inside the shim so timeout still works even when SSH or rwd serve disconnects!
	var timer *time.Timer
	if spec.ExecutionTimeoutMs > 0 {
		timer = time.AfterFunc(time.Duration(spec.ExecutionTimeoutMs)*time.Millisecond, func() { requestStop(true) })
		defer timer.Stop()
	}

	code, waitErr := mp.Wait()
	mu.Lock()
	childExited = true
	mu.Unlock()
	if timer != nil {
		timer.Stop()
	}
	stopping.Wait()
	// Wait briefly for PTY drain to flush remaining output after child exit.
	select {
	case <-ptyDrainDone:
	case <-time.After(1 * time.Second):
	}
	if stdoutFile != nil {
		_ = stdoutFile.Sync()
	}
	if stderrFile != nil {
		_ = stderrFile.Sync()
	}
	if ptyFile != nil {
		_ = ptyFile.Sync()
	}

	finishedAt := time.Now().UTC()
	mu.Lock()
	running = false
	ec := code
	exitCode = &ec
	switch {
	case timedOut:
		state = protocol.JobStateTimedOut
		if exitReason == "" {
			exitReason = "exec_timeout"
		}
	case cancelled:
		state = protocol.JobStateCancelled
		if exitReason == "" {
			exitReason = "cancelled"
		}
	case waitErr == nil && code == 0:
		state = protocol.JobStateSucceeded
		exitReason = "exited"
	default:
		state = protocol.JobStateFailed
		if waitErr != nil {
			exitReason = waitErr.Error()
		} else {
			exitReason = fmt.Sprintf("exit code %d", code)
		}
	}
	rec := JobExitRecord{
		JobID:      spec.JobID,
		JobToken:   spec.JobToken,
		PID:        mp.PID,
		State:      state,
		ExitCode:   code,
		ExitReason: exitReason,
		StartedAt:  startedAt,
		FinishedAt: finishedAt,
	}
	mu.Unlock()

	// Atomically write exit.json before tearing down control endpoint.
	_ = writeAtomicJSON(filepath.Join(jobDir, "exit.json"), rec)

	close(stopAccept)
	return nil
}

func writeShimLaunchFailure(jobDir string, spec JobSpec, startedAt time.Time, err error) error {
	rec := JobExitRecord{
		JobID:      spec.JobID,
		JobToken:   spec.JobToken,
		PID:        0,
		State:      protocol.JobStateFailed,
		ExitCode:   -1,
		ExitReason: "launch failed: " + err.Error(),
		StartedAt:  startedAt,
		FinishedAt: time.Now().UTC(),
	}
	_ = writeAtomicJSON(filepath.Join(jobDir, "exit.json"), rec)
	return err
}

func writeAtomicJSON(targetPath string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmpPath := targetPath + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, targetPath)
}

func readJobExitRecord(jobDir string) (*JobExitRecord, error) {
	raw, err := os.ReadFile(filepath.Join(jobDir, "exit.json"))
	if err != nil {
		return nil, err
	}
	var rec JobExitRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func callShimControl(ctx context.Context, ipc platform.LocalIPC, endpoint string, req shimControlRequest) (*shimControlResponse, error) {
	conn, err := ipc.Dial(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return nil, err
	}
	var resp shimControlResponse
	if err := json.NewDecoder(bufio.NewReader(conn)).Decode(&resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// readLogTail reads up to maxBytes from the tail of a log file.
func readLogTail(logPath string, maxBytes int64) string {
	f, err := os.Open(logPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() == 0 {
		return ""
	}
	start := st.Size() - maxBytes
	if start < 0 {
		start = 0
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return ""
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return ""
	}
	return string(b)
}
