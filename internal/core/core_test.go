package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
	"github.com/infini-remote/infini-remote/pkg/transport"
)

func buildTestRWD(t *testing.T) string {
	t.Helper()
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	bin := filepath.Join(t.TempDir(), "rwd"+ext)
	cmd := exec.Command("go", "build", "-o", bin, "../../cmd/rwd")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build rwd: %v\n%s", err, string(out))
	}
	return bin
}

func TestConnectOnlyRequiresIndependentRuntime(t *testing.T) {
	t.Setenv("RWD_CONNECT_ONLY", "1")
	dir := t.TempDir()
	ep, err := platform.ServeEndpoint(dir)
	if err != nil {
		t.Fatal(err)
	}
	ipc := platform.NewLocalIPC()
	// An unusable state directory also prevents spawning the test binary
	// if the connect-only guard ever regresses.
	badDir := filepath.Join(dir, "file")
	if err := os.WriteFile(badDir, nil, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := dialOrStartServe(ctx, ipc, badDir, ep, nil); err == nil || !strings.Contains(err.Error(), "managed rwd serve unavailable") {
		t.Fatalf("unexpected connect-only error: %v", err)
	}
	ln, err := ipc.Listen(ep)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		if c, err := ln.Accept(); err == nil {
			_, _ = io.Copy(io.Discard, c)
			_ = c.Close()
		}
	}()
	conn, err := dialOrStartServe(ctx, ipc, dir, ep, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
}

func TestUploadEmptyAndResumeStagedFiles(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	srv, err := NewServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	workspace := t.TempDir()
	if _, err := srv.ledger.SaveWorkspace("ws", workspace, nil, nil); err != nil {
		t.Fatal(err)
	}
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.serveConnection(ctx, serverConn)
	}()
	defer func() {
		cancel()
		<-done
	}()
	meta, br, err := transport.ReadHandshake(clientConn, protocol.DefaultMaxHandshakeNoiseBytes, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := transport.NewClientSession(&transport.BufferedRWC{BR: br, W: clientConn, Closer: clientConn}, meta)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	for _, tc := range []struct{ name, content, staged string }{
		{"empty", "", ""},
		{"partial", "hello world", "hello"},
		{"complete", "hello world", "hello world"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := filepath.Join(t.TempDir(), "input")
			content := []byte(tc.content)
			if err := os.WriteFile(local, content, 0600); err != nil {
				t.Fatal(err)
			}
			resume := tc.staged != ""
			if resume {
				var init protocol.TransferInitResult
				err := sess.Call(ctx, "transfer.upload_init", protocol.TransferInitParams{
					Workspace: "ws", Path: tc.name, RequestID: tc.name, Size: int64(len(content)), Resume: true,
				}, &init)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(srv.StateDir, "staging", init.Token+".part"), []byte(tc.staged), 0600); err != nil {
					t.Fatal(err)
				}
			}
			ack, err := transport.UploadFile(ctx, sess, "ws", tc.name, local, tc.name, resume, false)
			if err != nil || ack.Size != int64(len(content)) || ack.SHA256 != platform.SHA256Hex(content) {
				t.Fatalf("upload: %+v, %v", ack, err)
			}
			result, err := os.ReadFile(filepath.Join(workspace, tc.name))
			if err != nil || !bytes.Equal(result, content) {
				t.Fatalf("published upload: %q, %v", result, err)
			}
			download := filepath.Join(t.TempDir(), "output")
			if err := os.WriteFile(download+".rwd-part", []byte(tc.staged), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := transport.DownloadFile(ctx, sess, "ws", tc.name, download, true); err != nil {
				t.Fatalf("resume download: %v", err)
			}
			result, err = os.ReadFile(download)
			if err != nil || !bytes.Equal(result, content) {
				t.Fatalf("published download: %q, %v", result, err)
			}
		})
	}
}

func TestFailedJobLaunchReplaysTheOriginalError(t *testing.T) {
	srv, err := NewServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	srv.SelfBin = filepath.Join(srv.StateDir, "missing-rwd")
	ctx := context.Background()
	params := protocol.JobStartParams{RequestID: "failed-launch", Command: "echo hello", Cwd: srv.StateDir}
	_, first := srv.rpcJobStart(ctx, params)
	_, second := srv.rpcJobStart(ctx, params)
	if first == nil || second == nil || first.Error() != second.Error() {
		t.Fatalf("first=%v, replay=%v", first, second)
	}
}

func TestLogPagePreservesUTF8Boundaries(t *testing.T) {
	data := []byte("a中b")
	if got := string(logPage(data, 3, true)); got != "a" {
		t.Fatalf("page ended inside a rune: %q", got)
	}
	if got := string(logPage(data[1:], 1, true)); got != "中" {
		t.Fatalf("small page did not make progress: %q", got)
	}
	if got := string(logPage(data[:3], 3, false)); got != "a" {
		t.Fatalf("unfinished log rune was consumed: %q", got)
	}
}

func TestWindowsWorkspaceSetupUsesQuotedScriptPath(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("cmd.exe quoting test")
	}
	root := t.TempDir()
	path := filepath.Join(root, "setup with spaces.cmd")
	if err := os.WriteFile(path, []byte("@set RWD_TEST_SCRIPT=ready\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := CaptureWorkspaceEnv(context.Background(), root, &protocol.WorkspaceEnvConfig{
		Shell: "cmd.exe", SetupScript: `call "` + path + `"`,
	})
	if err != nil || result["RWD_TEST_SCRIPT"] != "ready" {
		t.Fatalf("workspace setup did not capture the variable from the script: %v", err)
	}
}

func dialLocalServe(t *testing.T, stateDir string) *transport.ClientSession {
	t.Helper()
	ep, err := platform.ServeEndpoint(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	ipc := platform.NewLocalIPC()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := ipc.Dial(ctx, ep)
	if err != nil {
		t.Fatalf("dial local serve %s: %v", ep, err)
	}
	meta, br, err := transport.ReadHandshake(conn, protocol.DefaultMaxHandshakeNoiseBytes, 5*time.Second)
	if err != nil {
		_ = conn.Close()
		t.Fatalf("ReadHandshake: %v", err)
	}
	rwc := &transport.BufferedRWC{BR: br, W: conn, Closer: conn}
	sess, err := transport.NewClientSession(rwc, meta)
	if err != nil {
		_ = conn.Close()
		t.Fatalf("NewClientSession: %v", err)
	}
	return sess
}

func startTestServer(t *testing.T, stateDir, rwdBin string) (*Server, context.CancelFunc, <-chan error) {
	t.Helper()
	srv, err := NewServer(stateDir)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.SelfBin = rwdBin
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ctx)
	}()
	// Wait until IPC endpoint is ready.
	ep, _ := platform.ServeEndpoint(stateDir)
	ipc := platform.NewLocalIPC()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		dctx, dcancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		c, derr := ipc.Dial(dctx, ep)
		dcancel()
		if derr == nil {
			_ = c.Close()
			return srv, cancel, errCh
		}
		time.Sleep(30 * time.Millisecond)
	}
	cancel()
	t.Fatalf("server failed to start listening on %s", ep)
	return nil, nil, nil
}

func TestIdempotencyDeduplicationMismatchAndCrashWindow(t *testing.T) {
	rwdBin := buildTestRWD(t)
	stateDir := t.TempDir()
	wsDir := t.TempDir()

	srv, cancel, errCh := startTestServer(t, stateDir, rwdBin)
	srv1Stopped := false
	defer func() {
		if !srv1Stopped {
			cancel()
			<-errCh
			_ = srv.Close()
		}
	}()

	sess := dialLocalServe(t, stateDir)
	defer sess.Close()
	ctx := context.Background()

	var wsInfo protocol.WorkspaceInfo
	if err := sess.Call(ctx, "workspace.register", protocol.WorkspaceRegisterParams{Name: "proj", RootPath: wsDir}, &wsInfo); err != nil {
		t.Fatalf("workspace.register: %v", err)
	}

	// 1. Concurrent identical job.start with same request_id -> must launch only ONCE!
	counterFile := filepath.Join(wsDir, "launches.txt")
	var cmdStr string
	if runtime.GOOS == "windows" {
		cmdStr = fmt.Sprintf(`echo hit>>"%s"`, counterFile)
	} else {
		cmdStr = fmt.Sprintf(`echo hit >> "%s"`, counterFile)
	}

	const N = 5
	var wg sync.WaitGroup
	jobIDs := make([]string, N)
	errs := make([]error, N)
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var res protocol.JobStartResult
			errs[idx] = sess.Call(ctx, "job.start", protocol.JobStartParams{
				RequestID:     "dedup-req-1",
				Workspace:     "proj",
				Command:       cmdStr,
				WaitTimeoutMs: 5000,
			}, &res)
			jobIDs[idx] = res.Job.JobID
		}(i)
	}
	wg.Wait()

	for i := 0; i < N; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if jobIDs[i] == "" || jobIDs[i] != jobIDs[0] {
			t.Fatalf("expected identical job_id across concurrent duplicates, got %v", jobIDs)
		}
	}
	// Ensure job completed and counterFile has exactly 1 line.
	var waitRes protocol.JobStartResult
	_ = sess.Call(ctx, "job.wait", protocol.JobWaitParams{JobID: jobIDs[0], WaitTimeoutMs: 5000}, &waitRes)
	rawCounter, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatalf("read counter file: %v", err)
	}
	lines := strings.Fields(string(rawCounter))
	if len(lines) != 1 {
		t.Fatalf("job launched %d times instead of 1: %q", len(lines), string(rawCounter))
	}

	// 2. Reuse same request_id with DIFFERENT command -> E_IDEMPOTENCY_MISMATCH (side_effect_state: none).
	var mismatchRes protocol.JobStartResult
	err = sess.Call(ctx, "job.start", protocol.JobStartParams{
		RequestID: "dedup-req-1",
		Workspace: "proj",
		Command:   "echo DIFFERENT",
	}, &mismatchRes)
	var re *protocol.RPCError
	if !errors.As(err, &re) || re.Code != protocol.ErrIdempotencyMismatch || re.SideEffectState != protocol.SideEffectNone {
		t.Fatalf("expected E_IDEMPOTENCY_MISMATCH, got %v", err)
	}

	// 3. Fault-injection crash window between side effect (job spawn) and ledger finalization:
	// On restart, RecoverOnStartup reconciles the pending request using the recorded job_id/exit.json!
	srv.OnBeforeJobLedgerFinish = func(jobID string) error {
		return errors.New("simulated crash before ledger commit")
	}
	var crashRes protocol.JobStartResult
	_ = sess.Call(ctx, "job.start", protocol.JobStartParams{
		RequestID: "crash-window-req",
		Workspace: "proj",
		Command:   "echo CRASH_WINDOW_OK",
	}, &crashRes)

	// Simulate unattached pending request with NO job_id -> must become E_OUTCOME_UNKNOWN after restart.
	_, _, _, _ = srv.ledger.AcquireRequest(ctx, "unknown-window-req", "fs.write", "hash-xyz")

	// Restart rwd serve.
	sess.Close()
	cancel()
	<-errCh
	_ = srv.Close()
	srv1Stopped = true

	srv2, cancel2, errCh2 := startTestServer(t, stateDir, rwdBin)
	defer func() {
		cancel2()
		<-errCh2
		_ = srv2.Close()
	}()
	sess2 := dialLocalServe(t, stateDir)
	defer sess2.Close()

	// Re-submitting crash-window-req recovers the already-created job without re-running!
	var recovRes protocol.JobStartResult
	if err := sess2.Call(ctx, "job.start", protocol.JobStartParams{
		RequestID: "crash-window-req",
		Workspace: "proj",
		Command:   "echo CRASH_WINDOW_OK",
	}, &recovRes); err != nil {
		t.Fatalf("expected crash-window recovery to succeed with existing job, got: %v", err)
	}
	if !recovRes.Deduplicated || recovRes.Job.JobID == "" {
		t.Fatalf("expected deduplicated recovered job, got %+v", recovRes)
	}

	// Unattached pending request returns E_OUTCOME_UNKNOWN.
	rec, _ := srv2.ledger.GetRequest("unknown-window-req")
	if rec == nil || rec.State != "unknown" {
		t.Fatalf("expected unknown state for unattached pending request, got %+v", rec)
	}
}

func TestJobSurvivesDisconnectAndServeRestartPlusTimeoutsAndEnvCache(t *testing.T) {
	rwdBin := buildTestRWD(t)
	stateDir := t.TempDir()
	wsDir := t.TempDir()

	srv1, cancel1, errCh1 := startTestServer(t, stateDir, rwdBin)
	sess1 := dialLocalServe(t, stateDir)
	ctx := context.Background()

	// 1. Register workspace with preloaded env setup script (verifies R4 env snapshot caching).
	setupScript := "set MY_PRELOADED_VAR=CACHED_OK"
	if runtime.GOOS != "windows" {
		setupScript = "export MY_PRELOADED_VAR=CACHED_OK"
	}
	var wsInfo protocol.WorkspaceInfo
	if err := sess1.Call(ctx, "workspace.register", protocol.WorkspaceRegisterParams{
		Name:      "envproj",
		RootPath:  wsDir,
		EnvConfig: &protocol.WorkspaceEnvConfig{SetupScript: setupScript},
	}, &wsInfo); err != nil {
		t.Fatalf("workspace.register with env: %v", err)
	}
	if wsInfo.EnvCount == 0 {
		t.Fatalf("expected cached env vars > 0")
	}

	var envCmd string
	if runtime.GOOS == "windows" {
		envCmd = "echo %MY_PRELOADED_VAR%"
	} else {
		envCmd = "echo $MY_PRELOADED_VAR"
	}
	var envJob protocol.JobStartResult
	if err := sess1.Call(ctx, "job.start", protocol.JobStartParams{
		RequestID:     "env-check-1",
		Workspace:     "envproj",
		Command:       envCmd,
		WaitTimeoutMs: 5000,
	}, &envJob); err != nil {
		t.Fatalf("env job failed: %v", err)
	}
	if !strings.Contains(envJob.StdoutTail, "CACHED_OK") {
		t.Fatalf("workspace preloaded env not injected: stdout=%q", envJob.StdoutTail)
	}
	dataDir := filepath.Join(wsDir, "data")
	if err := os.Mkdir(dataDir, 0700); err != nil {
		t.Fatal(err)
	}
	for dir, label := range map[string]string{wsDir: "ROOT", dataDir: "SUBDIR"} {
		if err := os.WriteFile(filepath.Join(dir, "cwd.txt"), []byte(label+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	showCWDAndEnv := "cat cwd.txt && " + envCmd
	mutateEnv := "export MY_PRELOADED_VAR=CHANGED"
	envName := "MY_PRELOADED_VAR"
	if runtime.GOOS == "windows" {
		showCWDAndEnv = "type cwd.txt && " + envCmd
		mutateEnv = `set "MY_PRELOADED_VAR=CHANGED"`
		envName = "my_preloaded_var"
	}
	for _, tc := range []struct {
		requestID, cwd, command, expected string
		env                               map[string]string
	}{
		{"cwd-env-override", "data", showCWDAndEnv + " && " + mutateEnv, "SUBDIR\nOVERRIDE", map[string]string{envName: "OVERRIDE"}},
		{"cwd-env-default", "", showCWDAndEnv, "ROOT\nCACHED_OK", nil},
	} {
		var job protocol.JobStartResult
		err := sess1.Call(ctx, "job.start", protocol.JobStartParams{
			RequestID: tc.requestID, Workspace: "envproj", Cwd: tc.cwd, Command: tc.command, Env: tc.env, WaitTimeoutMs: 5000,
		}, &job)
		if err != nil || job.Job.State != protocol.JobStateSucceeded || strings.TrimSpace(strings.ReplaceAll(job.StdoutTail, "\r\n", "\n")) != tc.expected {
			t.Fatalf("job %s: got state=%s output=%q err=%v, want %q", tc.requestID, job.Job.State, job.StdoutTail, err, tc.expected)
		}
	}

	// Re-registering replaces the workspace setup. Reload executes the saved setup again.
	envFile := filepath.Join(wsDir, "env.txt")
	writeEnv := func(value string) {
		t.Helper()
		if err := os.WriteFile(envFile, []byte(value+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeEnv("REGISTERED")
	newSetup := `export MY_PRELOADED_VAR="$(cat env.txt)"`
	if runtime.GOOS == "windows" {
		newSetup = `set /p MY_PRELOADED_VAR=<env.txt`
	}
	if err := sess1.Call(ctx, "workspace.register", protocol.WorkspaceRegisterParams{
		Name: "envproj", RootPath: wsDir, EnvConfig: &protocol.WorkspaceEnvConfig{SetupScript: newSetup},
	}, &wsInfo); err != nil {
		t.Fatalf("replace workspace environment: %v", err)
	}
	var list protocol.WorkspaceListResult
	if err := sess1.Call(ctx, "workspace.list", nil, &list); err != nil || len(list.Workspaces) != 1 ||
		list.Workspaces[0].EnvConfig == nil || list.Workspaces[0].EnvConfig.SetupScript != newSetup {
		t.Fatalf("query updated workspace environment: %+v, %v", list, err)
	}
	assertJobEnv := func(id, expected string) protocol.JobStartResult {
		t.Helper()
		var job protocol.JobStartResult
		if err := sess1.Call(ctx, "job.start", protocol.JobStartParams{
			RequestID: id, Workspace: "envproj", Command: envCmd, WaitTimeoutMs: 5000,
		}, &job); err != nil || job.Job.State != protocol.JobStateSucceeded || strings.TrimSpace(job.StdoutTail) != expected {
			t.Fatalf("%s: output %q, state %s, error %v, want %q", id, job.StdoutTail, job.Job.State, err, expected)
		}
		return job
	}
	original := assertJobEnv("workspace-config-updated", "REGISTERED")
	writeEnv("RELOADED")
	assertJobEnv("workspace-before-reload", "REGISTERED")
	if err := sess1.Call(ctx, "workspace.env_reload", protocol.WorkspaceEnvReloadParams{Name: "envproj"}, &wsInfo); err != nil {
		t.Fatalf("reload workspace environment: %v", err)
	}
	assertJobEnv("workspace-env-reloaded", "RELOADED")
	var replay protocol.JobStartResult
	if err := sess1.Call(ctx, "job.start", protocol.JobStartParams{
		RequestID: "workspace-config-updated", Workspace: "envproj", Command: envCmd, WaitTimeoutMs: 5000,
	}, &replay); err != nil || !replay.Deduplicated || replay.Job.JobID != original.Job.JobID {
		t.Fatalf("replaying a job after reloading the workspace environment: %+v, %v", replay, err)
	}

	// 2. Start a job that outputs incrementally over ~1.5s, hit E_WAIT_TIMEOUT, disconnect client, AND restart rwd serve!
	var streamCmd string
	if runtime.GOOS == "windows" {
		streamCmd = `echo TICK1 && ping -n 2 127.0.0.1 >nul && echo TICK2 && ping -n 2 127.0.0.1 >nul && echo TICK3`
	} else {
		streamCmd = `echo TICK1; sleep 0.6; echo TICK2; sleep 0.6; echo TICK3`
	}
	var startRes protocol.JobStartResult
	err := sess1.Call(ctx, "job.start", protocol.JobStartParams{
		RequestID:     "survive-job-1",
		Workspace:     "envproj",
		Command:       streamCmd,
		WaitTimeoutMs: 250,
	}, &startRes)
	var re *protocol.RPCError
	if !errors.As(err, &re) || re.Code != protocol.ErrWaitTimeout || re.SideEffectState != protocol.SideEffectApplied {
		t.Fatalf("expected E_WAIT_TIMEOUT (applied), got err=%v res=%+v", err, startRes)
	}
	jobID, _ := re.Details["job_id"].(string)
	if jobID == "" {
		t.Fatalf("expected job_id in E_WAIT_TIMEOUT details: %+v", re.Details)
	}

	// Disconnect client AND shut down rwd serve while job-shim keeps running!
	_ = sess1.Close()
	cancel1()
	<-errCh1
	_ = srv1.Close()

	// Start a brand new rwd serve instance against the same stateDir!
	srv2, cancel2, errCh2 := startTestServer(t, stateDir, rwdBin)
	defer func() {
		cancel2()
		<-errCh2
		_ = srv2.Close()
	}()
	sess2 := dialLocalServe(t, stateDir)
	defer sess2.Close()

	// Wait for recovered job by original jobID and incrementally read cursor logs!
	var finalRes protocol.JobStartResult
	if err := sess2.Call(ctx, "job.wait", protocol.JobWaitParams{JobID: jobID, WaitTimeoutMs: 10000}, &finalRes); err != nil {
		t.Fatalf("job.wait after serve restart failed: %v", err)
	}
	if finalRes.Job.State != protocol.JobStateSucceeded || finalRes.Job.ExitCode == nil || *finalRes.Job.ExitCode != 0 {
		t.Fatalf("recovered job unexpected state: %+v", finalRes.Job)
	}
	// Cursor-based incremental log read.
	var logBuf strings.Builder
	var cursor int64
	for {
		var lres protocol.JobLogsResult
		if err := sess2.Call(ctx, "job.logs", protocol.JobLogsParams{JobID: jobID, Stream: "stdout", Cursor: cursor, MaxBytes: 12}, &lres); err != nil {
			t.Fatalf("job.logs: %v", err)
		}
		logBuf.WriteString(lres.Data)
		cursor = lres.NextCursor
		if lres.EOF {
			if lres.Data == "" {
				t.Fatal("terminal job must report EOF on its last non-empty log page")
			}
			break
		}
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "TICK1") || !strings.Contains(logs, "TICK2") || !strings.Contains(logs, "TICK3") {
		t.Fatalf("recovered job logs missing ticks: %q", logs)
	}

	t.Run("PTY", func(t *testing.T) {
		if pty := platform.ProbeHostService().PTY; pty.State != protocol.CapAvailable {
			t.Skip(pty.Reason)
		}
		var ptyJob protocol.JobStartResult
		err := sess2.Call(ctx, "job.start", protocol.JobStartParams{
			RequestID: "pty-output", Workspace: "envproj", Command: "echo RWD_PTY_MARKER", PTY: true,
			WaitTimeoutMs: 5000, ExecutionTimeoutMs: 4000,
		}, &ptyJob)
		if err != nil || ptyJob.Job.State != protocol.JobStateSucceeded {
			t.Fatalf("PTY job: %+v, %v", ptyJob, err)
		}
		var logs protocol.JobLogsResult
		if err := sess2.Call(ctx, "job.logs", protocol.JobLogsParams{JobID: ptyJob.Job.JobID}, &logs); err != nil ||
			logs.Stream != "pty" || !strings.Contains(logs.Data, "RWD_PTY_MARKER") {
			t.Fatalf("read PTY logs: %+v, %v", logs, err)
		}
	})

	// 3. execution_timeout_ms -> E_EXEC_TIMEOUT (applied) with terminal state and tail output.
	var longCmd string
	if runtime.GOOS == "windows" {
		longCmd = `echo BEFORE_TIMEOUT && ping -n 20 127.0.0.1 >nul`
	} else {
		longCmd = `echo BEFORE_TIMEOUT; sleep 20`
	}
	var toRes protocol.JobStartResult
	err = sess2.Call(ctx, "job.start", protocol.JobStartParams{
		RequestID:          "exec-timeout-1",
		Workspace:          "envproj",
		Command:            longCmd,
		WaitTimeoutMs:      5000,
		ExecutionTimeoutMs: 400,
	}, &toRes)
	if !errors.As(err, &re) || re.Code != protocol.ErrExecTimeout || re.SideEffectState != protocol.SideEffectApplied {
		t.Fatalf("expected E_EXEC_TIMEOUT (applied), got err=%v", err)
	}
}

func TestTransferBackpressureAndCorruptedArtifactRejection(t *testing.T) {
	rwdBin := buildTestRWD(t)
	stateDir := t.TempDir()
	wsDir := t.TempDir()
	localDir := t.TempDir()

	srv, cancel, errCh := startTestServer(t, stateDir, rwdBin)
	srv1Stopped := false
	defer func() {
		if !srv1Stopped {
			cancel()
			<-errCh
			_ = srv.Close()
		}
	}()
	sess := dialLocalServe(t, stateDir)
	defer sess.Close()
	ctx := context.Background()

	var wsInfo protocol.WorkspaceInfo
	if err := sess.Call(ctx, "workspace.register", protocol.WorkspaceRegisterParams{Name: "binproj", RootPath: wsDir}, &wsInfo); err != nil {
		t.Fatal(err)
	}

	// 1. Upload 1MB binary file via yamux stream and verify on remote.
	payload := bytes.Repeat([]byte("0123456789ABCDEF"), 64*1024) // 1MB
	srcLocal := filepath.Join(localDir, "payload.bin")
	if err := os.WriteFile(srcLocal, payload, 0644); err != nil {
		t.Fatal(err)
	}
	ack, err := transport.UploadFile(ctx, sess, "binproj", "artifacts/payload.bin", srcLocal, "up-1", false, true)
	if err != nil {
		t.Fatalf("UploadFile: %v", err)
	}
	if ack.Size != int64(len(payload)) || ack.SHA256 != platform.SHA256Hex(payload) {
		t.Fatalf("upload ack mismatch: %+v", ack)
	}

	// 2. Register artifact and download it while verifying hash.
	var art protocol.ArtifactInfo
	if err := sess.Call(ctx, "artifact.register", protocol.ArtifactRegisterParams{Workspace: "binproj", Path: "artifacts/payload.bin"}, &art); err != nil {
		t.Fatalf("artifact.register: %v", err)
	}
	dstLocal := filepath.Join(localDir, "downloaded.bin")
	if _, err := transport.DownloadArtifact(ctx, sess, art.ArtifactID, dstLocal, false); err != nil {
		t.Fatalf("DownloadArtifact: %v", err)
	}
	gotBytes, err := os.ReadFile(dstLocal)
	if err != nil || !bytes.Equal(gotBytes, payload) {
		t.Fatalf("downloaded payload mismatch")
	}

	// 3. Corrupt the file on remote disk AFTER artifact registration -> download MUST fail and NOT publish local file!
	if err := os.WriteFile(filepath.Join(wsDir, "artifacts", "payload.bin"), []byte("CORRUPTED_DATA"), 0644); err != nil {
		t.Fatal(err)
	}
	corruptLocal := filepath.Join(localDir, "should-not-exist.bin")
	_, err = transport.DownloadArtifact(ctx, sess, art.ArtifactID, corruptLocal, false)
	if err == nil {
		t.Fatalf("expected corrupted artifact download to fail")
	}
	if _, serr := os.Stat(corruptLocal); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("corrupted artifact was published locally when it must not be!")
	}

	// 4. Slow download stream concurrently with job.inspect & job.cancel on control stream!
	bigFile := filepath.Join(wsDir, "artifacts", "big.bin")
	if err := os.WriteFile(bigFile, bytes.Repeat([]byte("Z"), 2*1024*1024), 0644); err != nil {
		t.Fatal(err)
	}
	var dlInit protocol.TransferInitResult
	if err := sess.Call(ctx, "transfer.download_init", protocol.TransferInitParams{Workspace: "binproj", Path: "artifacts/big.bin"}, &dlInit); err != nil {
		t.Fatal(err)
	}
	dlStream, _, err := sess.OpenDataStream(protocol.StreamHeader{Type: protocol.StreamDownload, Token: dlInit.Token})
	if err != nil {
		t.Fatal(err)
	}
	defer dlStream.Close()
	// Read 512 bytes and stall the download stream.
	_, _ = io.ReadFull(dlStream, make([]byte, 512))

	// Concurrently start, inspect, and cancel a job on the control stream while download is stalled!
	var longCmd string
	if runtime.GOOS == "windows" {
		longCmd = "ping -n 30 127.0.0.1 >nul"
	} else {
		longCmd = "sleep 30"
	}
	var jRes protocol.JobStartResult
	if err := sess.Call(ctx, "job.start", protocol.JobStartParams{RequestID: "cancel-during-dl", Workspace: "binproj", Command: longCmd}, &jRes); err != nil {
		t.Fatalf("job.start blocked during slow download: %v", err)
	}
	var insp protocol.JobInfo
	if err := sess.Call(ctx, "job.inspect", protocol.JobInspectParams{JobID: jRes.Job.JobID}, &insp); err != nil {
		t.Fatalf("job.inspect blocked during slow download: %v", err)
	}
	var cancelled protocol.JobInfo
	if err := sess.Call(ctx, "job.cancel", protocol.JobCancelParams{JobID: jRes.Job.JobID}, &cancelled); err != nil {
		t.Fatalf("job.cancel blocked during slow download: %v", err)
	}
	if cancelled.State != protocol.JobStateCancelled {
		t.Fatalf("expected cancelled state, got %s", cancelled.State)
	}
}

func TestWorkspaceReloadRejectsStaleConfiguration(t *testing.T) {
	ledger, err := OpenLedger(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	root := t.TempDir()
	previous, err := ledger.SaveWorkspace("proj", root, &protocol.WorkspaceEnvConfig{SetupScript: "original"}, map[string]string{"SETTING": "old"})
	if err != nil {
		t.Fatal(err)
	}
	current, err := ledger.SaveWorkspace("proj", root, &protocol.WorkspaceEnvConfig{SetupScript: "updated"}, map[string]string{"SETTING": "new"})
	if err != nil {
		t.Fatal(err)
	}
	if updated, err := ledger.ReloadWorkspaceEnv(context.Background(), previous, map[string]string{"SETTING": "stale"}); err != nil || updated != nil {
		t.Fatalf("stale reload wrote a snapshot: %+v, %v", updated, err)
	}
	if stored, err := ledger.GetWorkspace("proj"); err != nil || stored == nil || stored.Info.EnvConfig.SetupScript != "updated" || stored.EnvSnapshot["SETTING"] != "new" {
		t.Fatalf("latest workspace configuration was not preserved: %+v, %v", stored, err)
	}
	if err := ledger.RemoveWorkspace("proj"); err != nil {
		t.Fatal(err)
	}
	if updated, err := ledger.ReloadWorkspaceEnv(context.Background(), current, map[string]string{"SETTING": "removed"}); err != nil || updated != nil {
		t.Fatalf("stale reload restored a removed workspace: %+v, %v", updated, err)
	}
}
